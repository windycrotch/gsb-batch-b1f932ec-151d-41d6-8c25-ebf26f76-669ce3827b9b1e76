package lang

import (
	"context"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/parser"
	"github.com/roshankumar0036singh/gographctx/internal/resolver"
)

// PythonResolver implements LanguageResolver for Python modules and packages,
// handling relative imports, __init__.py packages, re-exports, wildcard imports,
// conditional imports, self/cls/super method calls, and class MRO inheritance.
type PythonResolver struct{}

// NewPythonResolver returns a Python LanguageResolver.
func NewPythonResolver() *PythonResolver {
	return &PythonResolver{}
}

// Language returns "python".
func (r *PythonResolver) Language() string {
	return "python"
}

// ResolveImports resolves Python absolute and relative imports against indexed
// project modules and __init__.py packages.
func (r *PythonResolver) ResolveImports(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext) ([]resolver.ResolvedImport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if file == nil {
		return nil, nil
	}
	if rc == nil {
		rc = &resolver.ResolutionContext{}
	}

	curMod, curPkg, _ := pythonModuleContext(file)
	_ = curMod

	out := make([]resolver.ResolvedImport, 0, len(file.Imports))
	for _, imp := range file.Imports {
		ri := resolver.ResolvedImport{
			SourceFile:    file.Path,
			ImportPath:    imp.Path,
			Alias:         imp.Alias,
			ImportedNames: append([]string(nil), imp.Names...),
			Line:          imp.Line,
			IsWildcard:    imp.IsWildcard,
			IsRelative:    imp.IsRelative || strings.HasPrefix(imp.Path, "."),
		}

		targetMod, validRel := resolvePythonImportModule(curPkg, imp.Path, ri.IsRelative)
		if !validRel {
			ri.IsExternal = true
			out = append(out, ri)
			continue
		}

		if len(imp.Names) == 0 {
			// `import a.b` or `import a.b as alias`: bind top-level or alias name.
			if ri.Alias == "" {
				ri.Alias = topSegment(imp.Path)
			}
			if canonMod, targetFile, found := resolveCanonicalPythonModuleFile(rc, targetMod); found {
				ri.TargetPackage = canonMod
				ri.TargetFile = targetFile
				ri.IsExternal = false
			} else {
				ri.IsExternal = true
			}
			out = append(out, ri)
			continue
		}

		// `from <mod> import ...`
		if ri.Alias == "" && len(imp.Names) == 1 && imp.Names[0] != "*" {
			ri.Alias = imp.Names[0]
		}
		if canonMod, targetFile, found := resolveCanonicalPythonModuleFile(rc, targetMod); found {
			ri.TargetPackage = canonMod
			ri.TargetFile = targetFile
			ri.IsExternal = false
			out = append(out, ri)
			continue
		}

		// When `from . import submodule` names a child submodule without __init__.py
		// existing at the anchor, check "<targetMod>.<name>".
		if len(imp.Names) == 1 && imp.Names[0] != "*" && targetMod != "" {
			subMod := targetMod + "." + imp.Names[0]
			if canonMod, targetFile, found := resolveCanonicalPythonModuleFile(rc, subMod); found {
				ri.TargetPackage = canonMod
				ri.TargetFile = targetFile
				ri.IsExternal = false
				out = append(out, ri)
				continue
			}
		}

		ri.IsExternal = true
		out = append(out, ri)
	}

	return out, nil
}

// InferTypes builds scoped Python variable, parameter, self/cls attribute, and
// cross-module factory/constructor types.
func (r *PythonResolver) InferTypes(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext) (map[string]resolver.TypeInfo, error) {
	if file == nil {
		return map[string]resolver.TypeInfo{}, nil
	}
	if rc == nil {
		rc = &resolver.ResolutionContext{}
	}
	tm, err := resolver.InferTypes(ctx, file, rc)
	if err != nil {
		return nil, err
	}

	imports, err := r.ResolveImports(ctx, file, rc)
	if err != nil {
		return nil, err
	}
	bindings := buildPythonBindings(file, imports, rc)
	modScope, _, _ := pythonModuleContext(file)

	// Enrich parameter types from imported symbols (e.g. `cache: Cache` where `Cache`
	// is imported as an alias for `MemoryCache`), plus @pytest.fixture parameters in tests.
	isTestFile := strings.Contains(strings.ToLower(file.Path), "test")
	for _, fn := range file.Functions {
		hasFixtureDec := false
		for _, d := range fn.Decorators {
			if strings.Contains(strings.ToLower(d), "fixture") {
				hasFixtureDec = true
				break
			}
		}
		isTestOrFixture := isTestFile || strings.HasPrefix(fn.Name, "test_") || hasFixtureDec
		for _, p := range fn.Params {
			if p.Name == "" {
				continue
			}
			if p.Type == "" {
				if isTestOrFixture && p.Name != "self" && p.Name != "cls" {
					if fixCls, fixPkg, okFix := resolvePythonPytestFixtureType(rc, file.Path, fn.QName, p.Name); okFix {
						tm.Set(fn.QName, p.Name, resolver.TypeInfo{
							Name:       fixCls.Name,
							QName:      fixCls.QName,
							Package:    fixPkg,
							Origin:     resolver.OriginParameter,
							Confidence: 0.90,
							Line:       fn.StartLine,
						})
					}
				}
				continue
			}
			base := resolver.StripTypeDecorations(p.Type)
			if clsNode, pkg, found := resolvePythonSymbolType(rc, bindings, modScope, base); found {
				tm.Set(fn.QName, p.Name, resolver.TypeInfo{
					Name:        clsNode.Name,
					QName:       clsNode.QName,
					ElementType: resolver.ExtractContainerElementType(p.Type),
					Package:     pkg,
					Origin:      resolver.OriginParameter,
					Confidence:  0.96,
					Line:        fn.StartLine,
				})
			}
		}
	}

	// Enrich LocalVars constructed from imported classes, aliases, or factory functions
	// (including self.x / cls.x attributes set inside methods).
	for pass := 0; pass < 2; pass++ {
		for _, lv := range file.LocalVars {
			if lv.ExplicitType != "" {
				// Enrich annotated imported types with their target module.
				if prev, ok := tm.Lookup(lv.ScopeQName, lv.Name); ok && (prev.Package == "" || prev.Package == file.Package) {
					base := resolver.StripTypeDecorations(prev.Name)
					if clsNode, pkg, found := resolvePythonSymbolType(rc, bindings, modScope, base); found {
						prev.Name = clsNode.Name
						prev.QName = clsNode.QName
						prev.Package = pkg
						tm.Set(lv.ScopeQName, lv.Name, prev)
						promotePythonClassAttr(tm, lv, prev)
					}
				}
				continue
			}

			var inferred resolver.TypeInfo
			var hasInferred bool

			switch {
			case lv.InitCallee != "":
				var clsNode graph.Node
				var pkg string
				var rawRet string
				var found bool
				var resolvedTarget graph.Node
				if lv.InitReceiver == "" {
					if target, ok := resolvePythonBindingCall(rc, bindings, modScope, lv.InitCallee); ok {
						resolvedTarget = target
						rawRet = target.ReturnType
						clsNode, pkg, found = inferTargetReturnOrClass(rc, target)
					}
				} else {
					if target, modPkg, isMod := resolvePythonModuleMember(rc, bindings, lv.InitReceiver, lv.InitCallee); isMod && !target.UID.IsZero() {
						resolvedTarget = target
						rawRet = target.ReturnType
						clsNode, pkg, found = inferTargetReturnOrClass(rc, target)
						if pkg == "" {
							pkg = modPkg
						}
					} else if recvInfo, ok := tm.LookupReceiver(lv.ScopeQName, lv.InitReceiver); ok {
						recvPkg := pkgOrDefault(recvInfo.Package, modScope)
						if target, _, okMethod := resolvePythonMethodOnHierarchy(rc, recvPkg, resolver.StripTypeDecorations(recvInfo.Name), lv.InitCallee, nil, bindings, modScope); okMethod {
							resolvedTarget = target
							rawRet = target.ReturnType
							clsNode, pkg, found = inferTargetReturnOrClass(rc, target)
						}
					} else if recvInfo, ok := LookupScopedReceiverType(rc, lv.ScopeQName, "", lv.InitReceiver, tm.ToFlatMap(), nil); ok {
						recvPkg := pkgOrDefault(recvInfo.Package, modScope)
						if target, _, okMethod := resolvePythonMethodOnHierarchy(rc, recvPkg, resolver.StripTypeDecorations(recvInfo.Name), lv.InitCallee, nil, bindings, modScope); okMethod {
							resolvedTarget = target
							rawRet = target.ReturnType
							clsNode, pkg, found = inferTargetReturnOrClass(rc, target)
						}
					} else if recvInfo, ok := resolvePythonImportedVarType(rc, bindings, lv.InitReceiver, 0); ok {
						recvPkg := pkgOrDefault(recvInfo.Package, modScope)
						if target, _, okMethod := resolvePythonMethodOnHierarchy(rc, recvPkg, resolver.StripTypeDecorations(recvInfo.Name), lv.InitCallee, nil, bindings, modScope); okMethod {
							resolvedTarget = target
							rawRet = target.ReturnType
							clsNode, pkg, found = inferTargetReturnOrClass(rc, target)
						}
					}
				}
				if rawRet != "" && (lv.ResultIndex > 0 || strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawRet)), "tuple[")) {
					if elem := resolver.PickReturnElement(rawRet, lv.ResultIndex); elem != "" {
						elemBase := resolver.StripTypeDecorations(elem)
						resolved := false
						if uNode, uPkg, okU := resolvePythonSymbolType(rc, bindings, pkgOrDefault(pkg, modScope), elemBase); okU {
							clsNode, pkg, found, resolved = uNode, uPkg, true, true
						}
						if !resolved && resolvedTarget.File != "" && rc != nil {
							if tf := rc.LookupFile(resolvedTarget.File); tf != nil {
								tb := buildPythonBindings(tf, nil, rc)
								if uNode, uPkg, okU := resolvePythonSymbolType(rc, tb, PackageScopePrefix(resolvedTarget.QName), elemBase); okU {
									clsNode, pkg, found, resolved = uNode, uPkg, true, true
								}
							}
						}
						if !resolved && rc != nil {
							if uNode, unique, _ := resolver.MatchUniqueNode(rc.LookupByName(elemBase), func(n graph.Node) bool {
								return n.Kind == graph.KindClass
							}); unique {
								clsNode, pkg, found = uNode, PackageScopePrefix(uNode.QName), true
							}
						}
					}
				}
				if found && clsNode.Name != "" {
					if lv.UnwrapElement {
						elemRaw := rawRet
						if elemRaw == "" {
							elemRaw = clsNode.Name
						}
						if inner := resolver.ExtractContainerElementType(elemRaw); inner != "" {
							baseInner := resolver.StripTypeDecorations(inner)
							if uNode, uPkg, okU := resolvePythonSymbolType(rc, bindings, pkgOrDefault(pkg, modScope), baseInner); okU {
								clsNode = uNode
								pkg = uPkg
							} else {
								clsNode = graph.Node{Name: baseInner}
							}
						}
					}
					origin := resolver.OriginReturnType
					conf := float32(0.90)
					if lv.IsConstructor {
						origin = resolver.OriginConstructor
						conf = 0.95
					}
					inferred = resolver.TypeInfo{
						Name:        clsNode.Name,
						QName:       clsNode.QName,
						ElementType: resolver.ExtractContainerElementType(rawRet),
						Package:     pkg,
						Origin:      origin,
						Confidence:  conf,
						Line:        lv.Line,
					}
					hasInferred = true
				}

			case lv.InitAlias != "":
				if rhsInfo, ok := tm.LookupReceiver(lv.ScopeQName, lv.InitAlias); ok && rhsInfo.Name != "" {
					if lv.UnwrapElement && rhsInfo.ElementType != "" {
						elemBase := resolver.StripTypeDecorations(rhsInfo.ElementType)
						if clsNode, pkg, found := resolvePythonSymbolType(rc, bindings, modScope, elemBase); found {
							inferred = resolver.TypeInfo{
								Name:       clsNode.Name,
								QName:      clsNode.QName,
								Package:    pkg,
								Origin:     resolver.OriginAssignment,
								Confidence: 0.84,
								Line:       lv.Line,
							}
							hasInferred = true
						}
					} else {
						rhsInfo.Line = lv.Line
						if clsNode, pkg, found := resolvePythonSymbolType(rc, bindings, modScope, resolver.StripTypeDecorations(rhsInfo.Name)); found {
							rhsInfo.Name = clsNode.Name
							rhsInfo.QName = clsNode.QName
							rhsInfo.Package = pkg
						}
						inferred = rhsInfo
						hasInferred = true
					}
				} else if fnTarget, okFn := resolvePythonBindingCall(rc, bindings, modScope, lv.InitAlias); okFn && fnTarget.Kind == graph.KindFunction {
					inferred = resolver.TypeInfo{
						Name:          fnTarget.Name,
						QName:         fnTarget.QName,
						CallableQName: fnTarget.QName,
						Package:       pkgOrDefault(PackageScopePrefix(fnTarget.QName), modScope),
						Origin:        resolver.OriginCallable,
						Confidence:    0.90,
						Line:          lv.Line,
					}
					hasInferred = true
				}
			}

			if hasInferred {
				tm.Set(lv.ScopeQName, lv.Name, inferred)
				promotePythonClassAttr(tm, lv, inferred)
			}
		}
	}

	return tm.ToFlatMap(), nil
}

func promotePythonClassAttr(tm *resolver.TypeMap, lv parser.ParsedLocalVar, info resolver.TypeInfo) {
	if !strings.HasPrefix(lv.Name, "self.") && !strings.HasPrefix(lv.Name, "cls.") {
		return
	}
	clsScope := PackageScopePrefix(lv.ScopeQName)
	if lastSep := strings.LastIndex(lv.ScopeQName, "::"); lastSep > 0 {
		clsScope = lv.ScopeQName[:lastSep]
	}
	if clsScope == "" {
		return
	}
	attr := strings.TrimPrefix(strings.TrimPrefix(lv.Name, "self."), "cls.")
	tm.Set(clsScope, lv.Name, info)
	tm.Set(clsScope, attr, info)
	tm.SetField(clsScope, attr, info)
	tm.Set(clsScope, "self."+attr, info)
	tm.Set(clsScope, "cls."+attr, info)
}

// ResolveCalls resolves direct calls, imported calls, re-exports, wildcard imports,
// self/cls/super calls, inherited methods, and inferred attribute receiver calls.
func (r *PythonResolver) ResolveCalls(
	ctx context.Context,
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	imports []resolver.ResolvedImport,
	types map[string]resolver.TypeInfo,
) ([]resolver.ResolvedCall, []resolver.UnresolvedCall, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if file == nil {
		return nil, nil, nil
	}
	if rc == nil {
		rc = &resolver.ResolutionContext{}
	}

	modScope, _, _ := pythonModuleContext(file)
	bindings := buildPythonBindings(file, imports, rc)

	localClassesByName := make(map[string]parser.ParsedClass, len(file.Classes))
	localClassesByQName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassesByName[cls.Name] = cls
		localClassesByQName[cls.QName] = cls
	}

	var resolved []resolver.ResolvedCall
	var unresolved []resolver.UnresolvedCall

	for _, call := range file.Calls {
		callerUID := ResolveCallerUIDForFile(rc, file, call.CallerQName, call.Line)
		res, unres := r.resolveOneCall(file, rc, callerUID, call, modScope, bindings, localClassesByName, localClassesByQName, types)
		if res != nil {
			resolved = append(resolved, *res)
		}
		if unres != nil {
			unresolved = append(unresolved, *unres)
		}
	}

	return resolved, unresolved, nil
}

func (r *PythonResolver) resolveOneCall(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	callerUID graph.UID,
	call parser.ParsedCall,
	modScope string,
	bindings *pyBindings,
	localClassesByName map[string]parser.ParsedClass,
	localClassesByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (*resolver.ResolvedCall, *resolver.UnresolvedCall) {
	enclosingClass := FindEnclosingClass(call.CallerQName, localClassesByQName, rc)

	// 1. Direct / unqualified call: foo(...) or ClassName(...)
	if !call.IsMethodCall || call.ReceiverName == "" {
		// Nested function inside caller scope (`def outer(): def inner(): ... inner()`).
		if rc.View != nil && call.CallerQName != "" {
			nestedQName := call.CallerQName + "::" + call.CalleeName
			if target, ok, _ := FilterUniqueFunctionMatches(rc.View.GetByQName(nestedQName), false, nil); ok {
				return makePythonResolvedCall(callerUID, call, target, resolver.TierLocal, "nested local function: "+target.QName, modScope), nil
			}
		}

		// Same-file lexically in-scope function.
		if target, ok := FindSameFileFuncUID(rc, file, call.CallerQName, call.CalleeName, ""); ok {
			return makePythonResolvedCall(callerUID, call, target, resolver.TierLocal, "local function: "+target.QName, modScope), nil
		}

		// Same-file class instantiation: `MyClass(...)` or un-rebound `@classmethod`/`__new__` `cls(...)`.
		if isImplicitPythonClassmethodCls(file, enclosingClass, call.CallerQName, types) && call.CalleeName == "cls" {
			clsPkg := pkgOrDefault(PackageScopePrefix(enclosingClass.QName), modScope)
			if target, okInit := resolvePythonConstructorTarget(rc, clsPkg, enclosingClass.Name, localClassesByName, bindings, modScope); okInit {
				return makePythonResolvedCall(callerUID, call, target, resolver.TierSelf, "cls() constructor: "+target.QName, clsPkg), nil
			}
		}
		if cls, ok := localClassesByName[call.CalleeName]; ok {
			if target, okInit := resolvePythonConstructorTarget(rc, modScope, cls.Name, localClassesByName, bindings, modScope); okInit {
				return makePythonResolvedCall(callerUID, call, target, resolver.TierLocal, "local class constructor: "+target.QName, modScope), nil
			}
		}

		// Local callable alias (`fn = helper; fn()`) or instance `__call__` invocation (`obj()`).
		if target, ok := ResolveCallableAlias(rc, call.CallerQName, call.CalleeName, types); ok {
			return makePythonResolvedCall(callerUID, call, target, resolver.TierLocal, "local callable alias: "+target.QName, modScope), nil
		}
		if recvType, ok := LookupScopedReceiverType(rc, call.CallerQName, enclosingClass.QName, call.CalleeName, types, localClassesByQName); ok && recvType.Name != "" {
			typeName := resolver.StripTypeDecorations(recvType.Name)
			targetPkg := pkgOrDefault(recvType.Package, pkgOrDefault(PackageScopePrefix(recvType.QName), modScope))
			if target, _, found := resolvePythonMethodOnHierarchy(rc, targetPkg, typeName, "__call__", localClassesByName, bindings, modScope); found {
				return makePythonResolvedCall(callerUID, call, target, resolver.TierReceiverType, "callable instance __call__: "+target.QName, targetPkg), nil
			}
		}

		// Bound symbol imports (`from pkg import foo`, conditional imports, re-exports, `*`).
		if targets, extOnly, modHitPkg := resolvePythonSymbolCallTargets(rc, bindings, call.CalleeName); len(targets) > 0 {
			if len(targets) == 1 {
				return makePythonResolvedCall(callerUID, call, targets[0], resolver.TierQualifiedImport, "imported symbol: "+targets[0].QName, modHitPkg), nil
			}
			cands := make([]graph.UID, 0, len(targets))
			for _, t := range targets {
				cands = append(cands, t.UID)
			}
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", modScope, call.CalleeName),
				Candidates:  cands,
				Status:      graph.CallStatusAmbiguous,
				Tier:        resolver.TierTypeNarrowed,
				Reason:      "multiple candidate targets from conditional or wildcard imports",
			}
		} else if extOnly {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", modHitPkg, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "external Python symbol import",
			}
		}

		// Python builtins (`len`, `print`, `super`, etc.).
		if isPythonBuiltin(call.CalleeName) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", "builtins", call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "Python builtin: " + call.CalleeName,
			}
		}

		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  call.CalleeName,
			LookupKey:   resolver.BuildLookupKey("", modScope, call.CalleeName),
			Status:      graph.CallStatusUnresolved,
			Tier:        resolver.TierUnresolved,
			Reason:      "unresolved Python direct call",
		}
	}

	// 2. Attribute / qualified call: recv.method(...)
	recv := strings.TrimSpace(call.ReceiverName)

	// Tier 1: `super().method()` / `super(Cls, self).method()`
	if enclosingClass.Name != "" && isPythonSuperReceiver(recv) {
		clsPkg := pkgOrDefault(PackageScopePrefix(enclosingClass.QName), modScope)
		if target, viaBase, ok := resolvePythonSuperMethod(rc, clsPkg, enclosingClass, call.CalleeName, localClassesByName, bindings, modScope); ok {
			return makePythonResolvedCall(callerUID, call, target, resolver.TierSelf, "super() via "+viaBase+": "+call.CalleeName, clsPkg), nil
		}
	}

	// Tier 1: `self.method()` or `cls.method()`
	if enclosingClass.Name != "" && (recv == "self" || recv == "cls") {
		clsPkg := pkgOrDefault(PackageScopePrefix(enclosingClass.QName), modScope)
		if target, viaBase, ok := resolvePythonMethodOnHierarchy(rc, clsPkg, enclosingClass.Name, call.CalleeName, localClassesByName, bindings, modScope); ok {
			desc := recv + "." + call.CalleeName
			if viaBase != "" {
				desc = recv + " inherited from " + viaBase + ": " + call.CalleeName
			}
			return makePythonResolvedCall(callerUID, call, target, resolver.TierSelf, desc, clsPkg), nil
		}
	}

	// Tier 3: Imported module alias or dotted module path (`cache.get()`, `app.storage.cache.get()`)
	// Respect lexical shadowing: if topSegment(recv) has a local/parameter TypeInfo, prefer Tier 4.
	_, recvShadowedLocally := resolver.LookupFlat(types, call.CallerQName, topSegment(recv))
	if !recvShadowedLocally {
		if target, targetMod, isMod, extOnly := resolvePythonModuleCall(rc, bindings, recv, call.CalleeName); isMod {
			if !target.UID.IsZero() {
				return makePythonResolvedCall(callerUID, call, target, resolver.TierQualifiedImport, "module import call: "+target.QName, targetMod), nil
			}
			if extOnly {
				return nil, &resolver.UnresolvedCall{
					CallerUID:   callerUID,
					CallerQName: call.CallerQName,
					File:        file.Path,
					Line:        call.Line,
					Column:      uint16(call.Col),
					CalleeExpr:  recv + "." + call.CalleeName,
					LookupKey:   resolver.BuildLookupKey("", targetMod, call.CalleeName),
					Status:      graph.CallStatusExternal,
					Tier:        resolver.TierUnresolved,
					Reason:      "external Python module call: " + targetMod,
				}
			}
		}
	}

	// Tier 4: Receiver type inference (`self.repo.load()`, `svc.fetch()`, `client.save()`)
	recvType, hasRecvType := LookupScopedReceiverType(rc, call.CallerQName, enclosingClass.QName, recv, types, localClassesByQName)
	if !hasRecvType {
		recvType, hasRecvType = resolvePythonImportedVarType(rc, bindings, recv, 0)
	}
	if hasRecvType {
		typeName := resolver.StripTypeDecorations(recvType.Name)
		targetPkg := recvType.Package
		if targetPkg == "" && recvType.QName != "" {
			targetPkg = PackageScopePrefix(recvType.QName)
		}
		if targetPkg == "" {
			if _, boundPkg, found := resolvePythonSymbolType(rc, bindings, modScope, typeName); found {
				targetPkg = boundPkg
			} else {
				targetPkg = modScope
			}
		}

		if target, viaBase, found := resolvePythonMethodOnHierarchy(rc, targetPkg, typeName, call.CalleeName, localClassesByName, bindings, modScope); found {
			desc := "receiver type inferred: " + typeName + "." + call.CalleeName
			if viaBase != "" {
				desc = "receiver type inherited via " + viaBase + ": " + call.CalleeName
			}
			return makePythonResolvedCall(callerUID, call, target, resolver.TierReceiverType, desc, targetPkg), nil
		}

		if isExternalPythonPackage(targetPkg, bindings) || IsBuiltinOrExternalReceiver("python", typeName) || IsBuiltinOrExternalReceiver("python", recv) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  recv + "." + call.CalleeName,
				LookupKey:   resolver.BuildLookupKey(typeName, targetPkg, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "method on external/builtin Python type " + typeName,
			}
		}

		// Unique method name fallback constrained to receiver class name & compatible arity.
		if rc.View != nil && typeName != "" {
			if target, unique, cands := filterPythonUniqueFunctionMatches(rc.View.GetByName(call.CalleeName), func(n graph.Node) bool {
				return resolver.StripTypeDecorations(n.Receiver) == typeName && IsArityCompatible(n, call.ArgumentCount, true)
			}); unique {
				return makePythonResolvedCall(callerUID, call, target, resolver.TierReceiverType, "receiver class fallback: "+typeName+"."+call.CalleeName, targetPkg), nil
			} else if len(cands) > 1 {
				return nil, &resolver.UnresolvedCall{
					CallerUID:   callerUID,
					CallerQName: call.CallerQName,
					File:        file.Path,
					Line:        call.Line,
					Column:      uint16(call.Col),
					CalleeExpr:  recv + "." + call.CalleeName,
					LookupKey:   resolver.BuildLookupKey(typeName, targetPkg, call.CalleeName),
					Candidates:  cands,
					Status:      graph.CallStatusAmbiguous,
					Tier:        resolver.TierTypeNarrowed,
					Reason:      "multiple candidate methods on Python type " + typeName,
				}
			}
		}
	}

	return nil, &resolver.UnresolvedCall{
		CallerUID:   callerUID,
		CallerQName: call.CallerQName,
		File:        file.Path,
		Line:        call.Line,
		Column:      uint16(call.Col),
		CalleeExpr:  recv + "." + call.CalleeName,
		LookupKey:   resolver.BuildLookupKey(recv, modScope, call.CalleeName),
		Status:      graph.CallStatusUnresolved,
		Tier:        resolver.TierUnresolved,
		Reason:      "unresolved Python attribute call",
	}
}

type pySymbolBinding struct {
	TargetModule string
	OrigName     string
	IsExternal   bool
}

type pyModuleBinding struct {
	TargetModule string
	IsExternal   bool
}

type pyBindings struct {
	Symbols   map[string][]pySymbolBinding
	Modules   map[string]pyModuleBinding
	Wildcards []string
	ExtMods   map[string]struct{}
}

func buildPythonBindings(file *parser.ParsedFile, resolved []resolver.ResolvedImport, rc *resolver.ResolutionContext) *pyBindings {
	b := &pyBindings{
		Symbols: make(map[string][]pySymbolBinding),
		Modules: make(map[string]pyModuleBinding),
		ExtMods: make(map[string]struct{}),
	}
	_, curPkg, _ := pythonModuleContext(file)

	// Track resolved results aligned with file.Imports order.
	for i, imp := range file.Imports {
		var targetMod string
		var isExt bool
		if i < len(resolved) {
			ri := resolved[i]
			targetMod = ri.TargetPackage
			if targetMod == "" {
				resolvedMod, valid := resolvePythonImportModule(curPkg, imp.Path, ri.IsRelative)
				if valid {
					targetMod = resolvedMod
				} else {
					targetMod = strings.TrimLeft(imp.Path, ".")
				}
			}
			isExt = ri.IsExternal
		} else {
			resolvedMod, valid := resolvePythonImportModule(curPkg, imp.Path, imp.IsRelative || strings.HasPrefix(imp.Path, "."))
			targetMod = resolvedMod
			isExt = !valid || !hasPythonModule(rc, resolvedMod)
		}

		if isExt && targetMod != "" {
			b.ExtMods[targetMod] = struct{}{}
		}

		if len(imp.Names) == 0 {
			// `import a.b` or `import a.b as c`
			if imp.Alias != "" {
				b.Modules[imp.Alias] = pyModuleBinding{TargetModule: targetMod, IsExternal: isExt}
			} else {
				b.Modules[imp.Path] = pyModuleBinding{TargetModule: targetMod, IsExternal: isExt}
				first := topSegment(imp.Path)
				if _, exists := b.Modules[first]; !exists {
					canonFirst, _, foundFirst := resolveCanonicalPythonModuleFile(rc, first)
					b.Modules[first] = pyModuleBinding{
						TargetModule: pkgOrDefault(canonFirst, first),
						IsExternal:   !foundFirst,
					}
				}
			}
			continue
		}

		if imp.IsWildcard {
			if !isExt && targetMod != "" {
				b.Wildcards = append(b.Wildcards, targetMod)
			}
			continue
		}

		for _, orig := range imp.Names {
			if orig == "" || orig == "*" {
				continue
			}
			localName := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				localName = imp.Alias
			}
			// Check whether `from pkg import submod` targets an indexed submodule directly.
			subMod := targetMod
			if subMod != "" && targetMod != curPkg+"."+orig && !strings.HasSuffix(targetMod, "."+orig) {
				candidateSub := targetMod + "." + orig
				if hasPythonModule(rc, candidateSub) {
					b.Modules[localName] = pyModuleBinding{TargetModule: candidateSub, IsExternal: false}
					b.Symbols[localName] = append(b.Symbols[localName], pySymbolBinding{
						TargetModule: targetMod,
						OrigName:     orig,
						IsExternal:   false,
					})
					continue
				}
			}
			if isExt && hasPythonModule(rc, targetMod) {
				isExt = false
			}
			b.Symbols[localName] = append(b.Symbols[localName], pySymbolBinding{
				TargetModule: targetMod,
				OrigName:     orig,
				IsExternal:   isExt,
			})
			if !hasPythonModuleSymbol(rc, targetMod, orig) && !isExt {
				// Might also refer to submod in `from . import sub`.
				if hasPythonModule(rc, subMod+"."+orig) {
					b.Modules[localName] = pyModuleBinding{TargetModule: subMod + "." + orig, IsExternal: false}
				}
			}
		}
	}

	return b
}

func resolvePythonSymbolCallTargets(rc *resolver.ResolutionContext, b *pyBindings, callee string) (targets []graph.Node, extOnly bool, hitMod string) {
	if b == nil {
		return nil, false, ""
	}
	var anyExternal bool
	seenUID := make(map[graph.UID]struct{})

	addTarget := func(n graph.Node, mod string) {
		if n.UID.IsZero() {
			return
		}
		if _, dup := seenUID[n.UID]; dup {
			return
		}
		seenUID[n.UID] = struct{}{}
		targets = append(targets, n)
		if hitMod == "" {
			hitMod = mod
		}
	}

	if binds := b.Symbols[callee]; len(binds) > 0 {
		for _, sb := range binds {
			if sb.IsExternal {
				anyExternal = true
				if hitMod == "" {
					hitMod = sb.TargetModule
				}
				continue
			}
			visited := make(map[string]struct{})
			if n, mod, ok := resolvePythonSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, visited, 0); ok {
				addTarget(n, mod)
			}
		}
	}

	if len(targets) == 0 && !anyExternal {
		for _, wmod := range b.Wildcards {
			visited := make(map[string]struct{})
			if n, mod, ok := resolvePythonSymbolOrReexport(rc, wmod, callee, visited, 0); ok {
				addTarget(n, mod)
			}
		}
	}

	return targets, len(targets) == 0 && anyExternal, hitMod
}

func resolvePythonSymbolOrReexport(rc *resolver.ResolutionContext, modScope, symName string, visited map[string]struct{}, depth int) (graph.Node, string, bool) {
	if rc == nil || modScope == "" || symName == "" || depth > 5 {
		return graph.Node{}, "", false
	}
	if canon, _, ok := resolveCanonicalPythonModuleFile(rc, modScope); ok {
		modScope = canon
	}
	visitKey := modScope + "::" + symName
	if _, seen := visited[visitKey]; seen {
		return graph.Node{}, "", false
	}
	visited[visitKey] = struct{}{}

	if rc.View != nil {
		qname := modScope + "::" + symName
		// Direct function or module symbol.
		if fn, ok, _ := filterPythonUniqueFunctionMatches(rc.View.GetByQName(qname), nil); ok {
			return fn, modScope, true
		}
		// Direct class (prefer __init__ constructor target including cross-file base __init__, fallback to Class node).
		for _, n := range rc.View.GetByQName(qname) {
			if n.Kind == graph.KindClass {
				var targetBindings *pyBindings
				for _, fpath := range pythonModuleFiles(rc, modScope) {
					if pf := rc.LookupFile(fpath); pf != nil {
						targetBindings = buildPythonBindings(pf, nil, rc)
						break
					}
				}
				if ctor, okInit := resolvePythonConstructorTarget(rc, modScope, symName, nil, targetBindings, modScope); okInit {
					return ctor, modScope, true
				}
				return n, modScope, true
			}
		}
	}

	// Check submodule file if this package re-exports or accesses child submodule.
	subMod := modScope + "." + symName
	if hasPythonModule(rc, subMod) {
		if n, ok := findPythonClassOrCallable(rc, subMod, symName); ok {
			return n, subMod, true
		}
	}

	// Follow re-exports inside modScope's ParsedFile (`__init__.py` or module file).
	for _, fpath := range pythonModuleFiles(rc, modScope) {
		pf := rc.LookupFile(fpath)
		if pf == nil {
			continue
		}
		_, curPkg, _ := pythonModuleContext(pf)
		for _, imp := range pf.Imports {
			if imp.IsWildcard {
				if nextMod, ok := resolvePythonImportModule(curPkg, imp.Path, imp.IsRelative || strings.HasPrefix(imp.Path, ".")); ok {
					if n, resMod, found := resolvePythonSymbolOrReexport(rc, nextMod, symName, visited, depth+1); found {
						return n, resMod, true
					}
				}
				continue
			}
			for _, orig := range imp.Names {
				bound := orig
				if imp.Alias != "" && len(imp.Names) == 1 {
					bound = imp.Alias
				}
				if bound == symName {
					if nextMod, ok := resolvePythonImportModule(curPkg, imp.Path, imp.IsRelative || strings.HasPrefix(imp.Path, ".")); ok {
						if n, resMod, found := resolvePythonSymbolOrReexport(rc, nextMod, orig, visited, depth+1); found {
							return n, resMod, true
						}
					}
				}
			}
		}
	}

	return graph.Node{}, "", false
}

func resolvePythonModuleCall(rc *resolver.ResolutionContext, b *pyBindings, recv, callee string) (target graph.Node, modPath string, isMod bool, extOnly bool) {
	if b == nil || recv == "" {
		return graph.Node{}, "", false, false
	}
	if mb, ok := b.Modules[recv]; ok {
		if mb.IsExternal {
			return graph.Node{}, mb.TargetModule, true, true
		}
		if n, hitMod, found := resolvePythonSymbolOrReexport(rc, mb.TargetModule, callee, make(map[string]struct{}), 0); found {
			return n, hitMod, true, false
		}
		return graph.Node{}, mb.TargetModule, true, false
	}

	// Support dotted module path (`import app.storage.cache` -> `app.storage.cache.make()`).
	parts := strings.Split(recv, ".")
	if len(parts) > 1 {
		if mb, ok := b.Modules[parts[0]]; ok {
			candidateMod := recv
			if mb.TargetModule != parts[0] && mb.TargetModule != "" {
				candidateMod = mb.TargetModule + "." + strings.Join(parts[1:], ".")
			}
			if hasPythonModule(rc, candidateMod) {
				if n, hitMod, found := resolvePythonSymbolOrReexport(rc, candidateMod, callee, make(map[string]struct{}), 0); found {
					return n, hitMod, true, false
				}
			}
			if mb.IsExternal {
				return graph.Node{}, candidateMod, true, true
			}
		}
	}

	return graph.Node{}, "", false, false
}

func resolvePythonModuleMember(rc *resolver.ResolutionContext, b *pyBindings, recv, member string) (graph.Node, string, bool) {
	t, mod, isMod, ext := resolvePythonModuleCall(rc, b, recv, member)
	if !isMod || ext {
		return graph.Node{}, mod, isMod
	}
	return t, mod, true
}

func resolvePythonBindingCall(rc *resolver.ResolutionContext, b *pyBindings, modScope, name string) (graph.Node, bool) {
	if rc != nil && rc.View != nil && modScope != "" {
		if n, ok, _ := filterPythonUniqueFunctionMatches(rc.View.GetByQName(modScope+"::"+name), nil); ok {
			return n, true
		}
		for _, n := range rc.View.GetByQName(modScope + "::" + name) {
			if n.Kind == graph.KindClass {
				return n, true
			}
		}
	}
	targets, _, _ := resolvePythonSymbolCallTargets(rc, b, name)
	if len(targets) == 1 {
		return targets[0], true
	}
	return graph.Node{}, false
}

// resolvePythonImportedVarType infers the concrete class type of an imported
// module-level variable (e.g. `from miniapp.views import app` where `app = Flask(...)`).
func resolvePythonImportedVarType(rc *resolver.ResolutionContext, b *pyBindings, expr string, depth int) (resolver.TypeInfo, bool) {
	if rc == nil || b == nil || expr == "" || depth > 3 {
		return resolver.TypeInfo{}, false
	}
	parts := splitReceiverChain(expr)
	if len(parts) == 0 {
		return resolver.TypeInfo{}, false
	}
	root := strings.TrimSpace(parts[0])
	binds := b.Symbols[root]
	if len(binds) == 0 {
		return resolver.TypeInfo{}, false
	}

	var rootInfo resolver.TypeInfo
	var matched bool
	for _, sb := range binds {
		if sb.IsExternal {
			continue
		}
		targetMod := sb.TargetModule
		if canon, _, ok := resolveCanonicalPythonModuleFile(rc, targetMod); ok {
			targetMod = canon
		}
		for _, fpath := range pythonModuleFiles(rc, targetMod) {
			pf := rc.LookupFile(fpath)
			if pf == nil {
				continue
			}
			for _, lv := range pf.LocalVars {
				if lv.ScopeQName != "" || lv.Name != sb.OrigName {
					continue
				}
				targetBindings := buildPythonBindings(pf, nil, rc)
				if lv.ExplicitType != "" {
					base := resolver.StripTypeDecorations(lv.ExplicitType)
					if clsNode, pkg, ok := resolvePythonSymbolType(rc, targetBindings, targetMod, base); ok {
						rootInfo = resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg, Origin: resolver.OriginAssignment, Confidence: 0.90, Line: lv.Line}
						matched = true
						break
					}
				}
				if lv.InitCallee != "" {
					var clsNode graph.Node
					var pkg string
					var ok bool
					if lv.InitReceiver == "" {
						if target, found := resolvePythonBindingCall(rc, targetBindings, targetMod, lv.InitCallee); found {
							clsNode, pkg, ok = inferTargetReturnOrClass(rc, target)
						}
					} else if target, modPkg, isMod := resolvePythonModuleMember(rc, targetBindings, lv.InitReceiver, lv.InitCallee); isMod && !target.UID.IsZero() {
						clsNode, pkg, ok = inferTargetReturnOrClass(rc, target)
						if pkg == "" {
							pkg = modPkg
						}
					} else if recvInfo, found := resolvePythonImportedVarType(rc, targetBindings, lv.InitReceiver, depth+1); found {
						recvPkg := pkgOrDefault(recvInfo.Package, targetMod)
						if target, _, okMeth := resolvePythonMethodOnHierarchy(rc, recvPkg, resolver.StripTypeDecorations(recvInfo.Name), lv.InitCallee, nil, targetBindings, targetMod); okMeth {
							clsNode, pkg, ok = inferTargetReturnOrClass(rc, target)
						}
					}
					if ok && clsNode.Name != "" {
						rootInfo = resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg, Origin: resolver.OriginConstructor, Confidence: 0.88, Line: lv.Line}
						matched = true
						break
					}
				}
				if lv.InitAlias != "" {
					if aliasInfo, found := resolvePythonImportedVarType(rc, targetBindings, lv.InitAlias, depth+1); found {
						rootInfo = aliasInfo
						matched = true
						break
					}
				}
			}
			if matched {
				break
			}
		}
		if matched {
			break
		}
	}
	if !matched {
		return resolver.TypeInfo{}, false
	}
	if len(parts) == 1 {
		return rootInfo, true
	}
	tmpTypes := map[string]resolver.TypeInfo{root: rootInfo}
	return LookupScopedReceiverType(rc, "", "", expr, tmpTypes, nil)
}

func resolvePythonSymbolType(rc *resolver.ResolutionContext, b *pyBindings, modScope, name string) (graph.Node, string, bool) {
	if name == "" {
		return graph.Node{}, "", false
	}
	if idx := strings.LastIndexByte(name, '.'); idx > 0 && b != nil {
		modExpr := strings.TrimSpace(name[:idx])
		sym := strings.TrimSpace(name[idx+1:])
		if n, hitMod, isMod := resolvePythonModuleMember(rc, b, modExpr, sym); isMod && !n.UID.IsZero() {
			if clsNode, pkg, ok := inferTargetReturnOrClass(rc, n); ok {
				return clsNode, pkgOrDefault(pkg, hitMod), true
			}
		}
	}
	if rc != nil && rc.View != nil && modScope != "" {
		for _, n := range rc.View.GetByQName(modScope + "::" + name) {
			if n.Kind == graph.KindClass {
				return n, modScope, true
			}
		}
	}
	if b != nil {
		for _, sb := range b.Symbols[name] {
			if sb.IsExternal {
				continue
			}
			if n, hitMod, ok := resolvePythonSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, make(map[string]struct{}), 0); ok {
				if n.Kind == graph.KindClass {
					return n, hitMod, true
				}
				if n.Name == "__init__" || n.Name == "__new__" {
					clsQName := strings.TrimSuffix(n.QName, "::"+n.Name)
					for _, cn := range rc.View.GetByQName(clsQName) {
						if cn.Kind == graph.KindClass {
							return cn, PackageScopePrefix(cn.QName), true
						}
					}
				}
			}
		}
	}
	return graph.Node{}, "", false
}

func inferTargetReturnOrClass(rc *resolver.ResolutionContext, target graph.Node) (clsNode graph.Node, pkg string, ok bool) {
	if target.UID.IsZero() {
		return graph.Node{}, "", false
	}
	targetPkg := PackageScopePrefix(target.QName)
	if target.Kind == graph.KindClass {
		return target, targetPkg, true
	}
	if target.Name == "__init__" || target.Name == "__new__" {
		clsQName := strings.TrimSuffix(target.QName, "::"+target.Name)
		if rc != nil && rc.View != nil {
			for _, n := range rc.View.GetByQName(clsQName) {
				if n.Kind == graph.KindClass {
					return n, PackageScopePrefix(n.QName), true
				}
			}
		}
		return graph.Node{Name: path.Base(strings.ReplaceAll(clsQName, "::", "/")), QName: clsQName, Kind: graph.KindClass}, targetPkg, true
	}
	rawRet := target.ReturnType
	if rawRet == "" {
		rawRet = InferUnannotatedReturnType(rc, target, 0)
	}
	if ret := resolver.StripTypeDecorations(rawRet); ret != "" && rc != nil && rc.View != nil {
		for _, n := range rc.View.GetByQName(targetPkg + "::" + ret) {
			if n.Kind == graph.KindClass {
				return n, targetPkg, true
			}
		}
		if target.File != "" {
			if pf := rc.LookupFile(target.File); pf != nil {
				targetBindings := buildPythonBindings(pf, nil, rc)
				if clsNode, boundPkg, found := resolvePythonSymbolType(rc, targetBindings, targetPkg, ret); found {
					return clsNode, boundPkg, true
				}
			}
		}
		if clsNode, unique, _ := resolver.MatchUniqueNode(rc.LookupByName(ret), func(n graph.Node) bool {
			return n.Kind == graph.KindClass
		}); unique {
			return clsNode, PackageScopePrefix(clsNode.QName), true
		}
		if clsNode, unique, _ := resolver.MatchUniqueNode(rc.LookupByName(ret), func(n graph.Node) bool {
			return n.Kind == graph.KindClass && strings.Count(n.QName, "::") == 1 && !strings.Contains(strings.ToLower(n.File), "test")
		}); unique {
			return clsNode, PackageScopePrefix(clsNode.QName), true
		}
		return graph.Node{Name: ret, QName: targetPkg + "::" + ret, Kind: graph.KindClass}, targetPkg, true
	}
	return graph.Node{}, "", false
}

// resolvePythonPytestFixtureType resolves an untyped test parameter (such as `app`
// or `client` in `def test_home(app, client):`) to the inferred return class of a scoped `@pytest.fixture`.
func resolvePythonPytestFixtureType(rc *resolver.ResolutionContext, callerFilePath, callerQName, fixtureName string) (graph.Node, string, bool) {
	matchFn, ok := FindPytestFixtureNode(rc, callerFilePath, callerQName, fixtureName)
	if !ok {
		return graph.Node{}, "", false
	}
	return inferTargetReturnOrClass(rc, matchFn)
}

func resolvePythonConstructorTarget(
	rc *resolver.ResolutionContext,
	pkgScope, className string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *pyBindings,
	fallbackMod string,
) (graph.Node, bool) {
	if initFn, _, ok := resolvePythonMethodOnHierarchy(rc, pkgScope, className, "__init__", localClassesByName, bindings, fallbackMod); ok {
		return initFn, true
	}
	if rc != nil && rc.View != nil && pkgScope != "" {
		for _, n := range rc.View.GetByQName(pkgScope + "::" + className) {
			if n.Kind == graph.KindClass {
				return n, true
			}
		}
	}
	return graph.Node{}, false
}

func resolvePythonSuperMethod(
	rc *resolver.ResolutionContext,
	pkgScope string,
	cls parser.ParsedClass,
	methodName string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *pyBindings,
	fallbackMod string,
) (graph.Node, string, bool) {
	for _, base := range cls.Bases {
		basePkg, baseName := resolvePythonBaseRef(rc, pkgScope, base, localClassesByName, bindings, fallbackMod)
		if n, via, ok := resolvePythonMethodOnHierarchy(rc, basePkg, baseName, methodName, localClassesByName, bindings, fallbackMod); ok {
			if via == "" {
				via = baseName
			}
			return n, via, true
		}
	}
	return graph.Node{}, "", false
}

func resolvePythonMethodOnHierarchy(
	rc *resolver.ResolutionContext,
	pkgScope, className, methodName string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *pyBindings,
	fallbackMod string,
) (node graph.Node, viaBase string, ok bool) {
	if className == "" || methodName == "" {
		return graph.Node{}, "", false
	}
	// Traverse bases left-to-right depth-first (matching Python's base resolution order
	// for mixins and inheritance chains) while tracking visited classes to prevent cycles.
	type item struct {
		pkg string
		cls string
		via string
	}
	visited := make(map[string]struct{})
	bindingsCache := make(map[string]*pyBindings)
	stack := []item{{pkg: pkgScope, cls: className}}

	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		key := cur.pkg + "::" + cur.cls
		if _, seen := visited[key]; seen {
			continue
		}
		visited[key] = struct{}{}

		if rc != nil && rc.View != nil && cur.pkg != "" {
			qname := cur.pkg + "::" + cur.cls + "::" + methodName
			if n, found, _ := filterPythonUniqueFunctionMatches(rc.View.GetByQName(qname), nil); found {
				return n, cur.via, true
			}
		}

		curBindings := bindingsForPythonClass(rc, cur.pkg, cur.cls, bindings, fallbackMod, bindingsCache)
		bases := lookupPythonBases(rc, cur.pkg, cur.cls, localClassesByName, fallbackMod)
		for i := len(bases) - 1; i >= 0; i-- {
			basePkg, baseName := resolvePythonBaseRef(rc, cur.pkg, bases[i], localClassesByName, curBindings, fallbackMod)
			if baseName == "" {
				continue
			}
			via := baseName
			if cur.via != "" {
				via = cur.via + " -> " + baseName
			}
			stack = append(stack, item{pkg: basePkg, cls: baseName, via: via})
		}
	}

	return graph.Node{}, "", false
}

func isPythonOverloadNode(n graph.Node) bool {
	for _, d := range n.Decorators {
		clean := strings.TrimSpace(d)
		if idx := strings.IndexByte(clean, '('); idx >= 0 {
			clean = clean[:idx]
		}
		if clean == "overload" || strings.HasSuffix(clean, ".overload") {
			return true
		}
	}
	return false
}

// filterPythonUniqueFunctionMatches mirrors FilterUniqueFunctionMatches while preferring
// runtime implementations over `@typing.overload` / `@t.overload` stub definitions.
func filterPythonUniqueFunctionMatches(nodes []graph.Node, pred func(graph.Node) bool) (graph.Node, bool, []graph.UID) {
	if n, ok, cands := FilterUniqueFunctionMatches(nodes, false, func(cand graph.Node) bool {
		if isPythonOverloadNode(cand) {
			return false
		}
		return pred == nil || pred(cand)
	}); ok || len(cands) > 1 {
		return n, ok, cands
	}
	return FilterUniqueFunctionMatches(nodes, false, pred)
}

func bindingsForPythonClass(
	rc *resolver.ResolutionContext,
	pkgScope, clsName string,
	fallbackBindings *pyBindings,
	fallbackMod string,
	cache map[string]*pyBindings,
) *pyBindings {
	if pkgScope != "" && pkgScope == fallbackMod && fallbackBindings != nil {
		return fallbackBindings
	}
	if rc == nil {
		return fallbackBindings
	}
	key := pkgScope + "::" + clsName
	if cache != nil {
		if b, ok := cache[key]; ok {
			return b
		}
	}
	var resolved *pyBindings
	if rc.View != nil && pkgScope != "" && clsName != "" {
		for _, n := range rc.View.GetByQName(key) {
			if n.Kind == graph.KindClass && n.File != "" {
				if pf := rc.LookupFile(n.File); pf != nil {
					resolved = buildPythonBindings(pf, nil, rc)
					break
				}
			}
		}
	}
	if resolved == nil && pkgScope != "" {
		for _, fpath := range pythonModuleFiles(rc, pkgScope) {
			if pf := rc.LookupFile(fpath); pf != nil {
				resolved = buildPythonBindings(pf, nil, rc)
				break
			}
		}
	}
	if resolved == nil {
		resolved = fallbackBindings
	}
	if cache != nil {
		cache[key] = resolved
	}
	return resolved
}

func lookupPythonBases(rc *resolver.ResolutionContext, pkgScope, clsName string, localClassesByName map[string]parser.ParsedClass, fallbackMod string) []string {
	if localClassesByName != nil && pkgScope == fallbackMod && fallbackMod != "" {
		if cls, ok := localClassesByName[clsName]; ok {
			return cls.Bases
		}
	}
	if rc != nil && rc.View != nil && pkgScope != "" {
		for _, n := range rc.View.GetByQName(pkgScope + "::" + clsName) {
			if n.Kind == graph.KindClass && len(n.Bases) > 0 {
				return n.Bases
			}
		}
	}
	return nil
}

func resolvePythonBaseRef(
	rc *resolver.ResolutionContext,
	curPkg, rawBase string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *pyBindings,
	fallbackMod string,
) (pkg, name string) {
	clean := resolver.StripTypeDecorations(strings.TrimSpace(rawBase))
	if clean == "" || clean == "object" || clean == "ABC" || clean == "Protocol" {
		return "", ""
	}
	if idx := strings.LastIndexByte(clean, '.'); idx >= 0 {
		modAlias := clean[:idx]
		sym := clean[idx+1:]
		if bindings != nil {
			if n, hitMod, isMod := resolvePythonModuleMember(rc, bindings, modAlias, sym); isMod && !n.UID.IsZero() {
				if clsNode, pkg, ok := inferTargetReturnOrClass(rc, n); ok {
					return pkgOrDefault(pkg, hitMod), clsNode.Name
				}
			}
			if mb, ok := bindings.Modules[modAlias]; ok && !mb.IsExternal {
				return mb.TargetModule, sym
			}
		}
		return modAlias, sym
	}
	if localClassesByName != nil && curPkg == fallbackMod && fallbackMod != "" {
		if _, ok := localClassesByName[clean]; ok {
			return fallbackMod, clean
		}
	}
	if rc != nil && rc.View != nil && curPkg != "" {
		if len(rc.View.GetByQName(curPkg+"::"+clean)) > 0 {
			return curPkg, clean
		}
	}
	if bindings != nil {
		for _, sb := range bindings.Symbols[clean] {
			if sb.IsExternal {
				continue
			}
			if n, hitMod, ok := resolvePythonSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, make(map[string]struct{}), 0); ok {
				if clsNode, pkg, okCls := inferTargetReturnOrClass(rc, n); okCls && clsNode.Name != "" {
					return pkgOrDefault(pkg, hitMod), clsNode.Name
				}
			}
			return sb.TargetModule, sb.OrigName
		}
	}
	return curPkg, clean
}

func pythonModuleContext(file *parser.ParsedFile) (modName, pkgName string, isInit bool) {
	if file == nil {
		return "", "", false
	}
	slash := strings.ReplaceAll(strings.TrimSpace(file.Path), "\\", "/")
	base := path.Base(slash)
	isInit = base == "__init__.py" || base == "__init__.pyi"
	modName = file.Package
	if modName == "" {
		noExt := strings.TrimPrefix(strings.TrimSuffix(slash, path.Ext(slash)), "./")
		if isInit {
			dir := path.Dir(noExt)
			if dir == "." || dir == "" {
				modName = "__init__"
			} else {
				modName = strings.ReplaceAll(dir, "/", ".")
			}
		} else {
			modName = strings.ReplaceAll(noExt, "/", ".")
		}
	}
	if isInit {
		if modName == "__init__" {
			pkgName = ""
		} else {
			pkgName = modName
		}
	} else {
		if idx := strings.LastIndexByte(modName, '.'); idx >= 0 {
			pkgName = modName[:idx]
		}
	}
	return modName, pkgName, isInit
}

func resolvePythonImportModule(curPkg, impPath string, isRel bool) (targetMod string, valid bool) {
	trimmed := strings.TrimSpace(impPath)
	if trimmed == "" {
		return "", false
	}
	if !isRel && !strings.HasPrefix(trimmed, ".") {
		return trimmed, true
	}

	dots := 0
	for dots < len(trimmed) && trimmed[dots] == '.' {
		dots++
	}
	sub := strings.TrimPrefix(trimmed[dots:], ".")

	parts := []string(nil)
	if curPkg != "" {
		parts = strings.Split(curPkg, ".")
	}
	climb := dots - 1
	if climb > len(parts) {
		return "", false
	}
	baseParts := parts[:len(parts)-climb]
	if sub != "" {
		baseParts = append(baseParts, sub)
	}
	if len(baseParts) == 0 {
		return "", false
	}
	return strings.Join(baseParts, "."), true
}

func resolveCanonicalPythonModuleFile(rc *resolver.ResolutionContext, modName string) (canonMod string, filePath string, ok bool) {
	for _, cand := range pythonModuleCandidates(modName) {
		if files := exactPythonModuleFiles(rc, cand); len(files) > 0 {
			return cand, files[0], true
		}
	}
	return "", "", false
}

func hasPythonModule(rc *resolver.ResolutionContext, modName string) bool {
	return len(pythonModuleFiles(rc, modName)) > 0
}

func pythonModuleCandidates(modName string) []string {
	if modName == "" {
		return nil
	}
	return []string{modName, "src." + modName, "lib." + modName}
}

func exactPythonModuleFiles(rc *resolver.ResolutionContext, modName string) []string {
	if rc == nil || modName == "" {
		return nil
	}
	if rc.NameIndex != nil {
		if files := rc.NameIndex.FilesForPackage(modName); len(files) > 0 {
			return files
		}
	}
	if len(rc.Files) > 0 {
		var matches []string
		for _, pf := range rc.Files {
			if pf != nil && pf.Package == modName {
				matches = append(matches, pf.Path)
			}
		}
		if len(matches) > 0 {
			return matches
		}
	}
	return nil
}

func pythonModuleFiles(rc *resolver.ResolutionContext, modName string) []string {
	for _, cand := range pythonModuleCandidates(modName) {
		if files := exactPythonModuleFiles(rc, cand); len(files) > 0 {
			return files
		}
	}
	return nil
}

func hasPythonModuleSymbol(rc *resolver.ResolutionContext, modName, sym string) bool {
	if rc == nil || rc.View == nil || modName == "" || sym == "" {
		return false
	}
	return len(rc.View.GetByQName(modName+"::"+sym)) > 0
}

func findPythonClassOrCallable(rc *resolver.ResolutionContext, modScope, sym string) (graph.Node, bool) {
	if rc == nil || rc.View == nil || modScope == "" || sym == "" {
		return graph.Node{}, false
	}
	qname := modScope + "::" + sym
	if n, ok, _ := FilterUniqueFunctionMatches(rc.View.GetByQName(qname), false, nil); ok {
		return n, true
	}
	for _, n := range rc.View.GetByQName(qname) {
		if n.Kind == graph.KindClass {
			return n, true
		}
	}
	return graph.Node{}, false
}

func makePythonResolvedCall(callerUID graph.UID, call parser.ParsedCall, target graph.Node, tier graph.ResolutionTier, methodDesc, pkgScope string) *resolver.ResolvedCall {
	return &resolver.ResolvedCall{
		CallerUID:   callerUID,
		CallerQName: call.CallerQName,
		TargetUID:   target.UID,
		TargetQName: target.QName,
		Tier:        tier,
		EdgeKind:    graph.EdgeCalls,
		Line:        call.Line,
		Column:      uint16(call.Col),
		Method:      methodDesc,
		LookupKey:   resolver.BuildLookupKey(call.ReceiverName, pkgScope, call.CalleeName),
	}
}

func isPythonSuperReceiver(recv string) bool {
	return recv == "super()" || strings.HasPrefix(recv, "super(")
}

func isImplicitPythonClassmethodCls(
	file *parser.ParsedFile,
	enclosingClass parser.ParsedClass,
	callerQName string,
	types map[string]resolver.TypeInfo,
) bool {
	if file == nil || enclosingClass.Name == "" || enclosingClass.QName == "" {
		return false
	}
	prefix := enclosingClass.QName + "::"
	if !strings.HasPrefix(callerQName, prefix) {
		return false
	}
	rest := strings.TrimPrefix(callerQName, prefix)
	methodName, _, _ := strings.Cut(rest, "::")
	if methodName == "" {
		return false
	}
	methodQName := prefix + methodName

	var methodFn *parser.ParsedFunction
	for i := range file.Functions {
		if file.Functions[i].QName == methodQName {
			methodFn = &file.Functions[i]
			break
		}
	}
	if methodFn == nil || !methodFn.IsMethod || len(methodFn.Params) == 0 {
		return false
	}
	if strings.TrimSpace(methodFn.Params[0].Name) != "cls" {
		return false
	}
	if methodFn.Name != "__new__" && !hasPythonClassmethodDecorator(methodFn.Decorators) {
		return false
	}

	// Reject when `cls` is reassigned, imported locally, shadowed by a nested parameter,
	// or overridden in inferred types in any enclosing function scope down to callerQName.
	// Note that InferTypes seeds `cls` with OriginParameter=enclosingClass.Name on every method.
	for scope := callerQName; scope != "" && strings.HasPrefix(scope, methodQName); {
		if info, rebound := resolver.LookupFlat(types, scope, "cls"); rebound {
			if info.Origin != resolver.OriginParameter || resolver.StripTypeDecorations(info.Name) != enclosingClass.Name {
				return false
			}
		}
		for _, lv := range file.LocalVars {
			if lv.ScopeQName == scope && lv.Name == "cls" {
				return false
			}
		}
		if scope != methodQName {
			for i := range file.Functions {
				if file.Functions[i].QName != scope {
					continue
				}
				for _, p := range file.Functions[i].Params {
					if strings.TrimSpace(p.Name) == "cls" {
						return false
					}
				}
			}
		}
		if scope == methodQName {
			break
		}
		idx := strings.LastIndex(scope, "::")
		if idx <= 0 {
			break
		}
		scope = scope[:idx]
	}
	return true
}

func hasPythonClassmethodDecorator(decs []string) bool {
	for _, d := range decs {
		clean := strings.TrimSpace(d)
		if idx := strings.IndexByte(clean, '('); idx >= 0 {
			clean = clean[:idx]
		}
		if clean == "classmethod" || strings.HasSuffix(clean, ".classmethod") ||
			clean == "abstractclassmethod" || strings.HasSuffix(clean, ".abstractclassmethod") {
			return true
		}
	}
	return false
}

func isExternalPythonPackage(pkg string, b *pyBindings) bool {
	if pkg == "" || b == nil {
		return false
	}
	_, ok := b.ExtMods[pkg]
	return ok
}

func pkgOrDefault(pkg, def string) string {
	if pkg != "" {
		return pkg
	}
	return def
}

func topSegment(dotted string) string {
	if idx := strings.IndexByte(dotted, '.'); idx >= 0 {
		return dotted[:idx]
	}
	return dotted
}

func isPythonBuiltin(name string) bool {
	switch name {
	case "abs", "all", "any", "ascii", "bin", "bool", "breakpoint", "bytearray", "bytes",
		"callable", "chr", "classmethod", "compile", "complex", "delattr", "dict", "dir",
		"divmod", "enumerate", "eval", "exec", "filter", "float", "format", "frozenset",
		"getattr", "globals", "hasattr", "hash", "help", "hex", "id", "input", "int",
		"isinstance", "issubclass", "iter", "len", "list", "locals", "map", "max",
		"memoryview", "min", "next", "object", "oct", "open", "ord", "pow", "print",
		"property", "range", "repr", "reversed", "round", "set", "setattr", "slice",
		"sorted", "staticmethod", "str", "sum", "super", "tuple", "type", "vars", "zip",
		"__import__":
		return true
	default:
		return false
	}
}

func isUpperStart(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsUpper(r)
}

var _ = isUpperStart

// ResolveLinks resolves Python class inheritance (INHERITS), Protocol/ABC
// interface implementation (IMPLEMENTS), and decorator (DECORATED_BY) edges.
func (r *PythonResolver) ResolveLinks(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext, imports []resolver.ResolvedImport) ([]resolver.ResolvedLink, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if file == nil {
		return nil, nil
	}
	if rc == nil {
		rc = &resolver.ResolutionContext{}
	}

	modScope, _, _ := pythonModuleContext(file)
	bindings := buildPythonBindings(file, imports, rc)
	localClassesByName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassesByName[cls.Name] = cls
	}

	var links []resolver.ResolvedLink
	for _, cls := range file.Classes {
		srcUID := ResolveClassOrSymbolUID(rc, cls.EffectiveKind(), cls.QName)
		for _, base := range cls.Bases {
			basePkg, baseName := resolvePythonBaseRef(rc, modScope, base, localClassesByName, bindings, modScope)
			if baseName == "" || basePkg == "" {
				continue
			}
			if targetNode, ok := lookupPythonClassNode(rc, basePkg+"::"+baseName); ok {
				kind := graph.EdgeInherits
				method := "inherits: " + baseName
				if isPythonProtocolOrABCClass(rc, targetNode) {
					kind = graph.EdgeImplements
					method = "implements: " + baseName
				}
				tier := resolver.TierQualifiedImport
				if basePkg == modScope {
					tier = resolver.TierLocal
				}
				links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, kind, tier, cls.StartLine, method))
			}
		}

		for _, dec := range cls.Decorators {
			if targetNode, tier, ok := resolvePythonDecoratorTarget(rc, modScope, bindings, dec); ok {
				links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, graph.EdgeDecoratedBy, tier, cls.StartLine, "decorator: "+dec))
			}
		}
	}

	for _, fn := range file.Functions {
		if len(fn.Decorators) == 0 {
			continue
		}
		srcUID := ResolveCallerUID(rc, fn.QName, fn.StartLine)
		for _, dec := range fn.Decorators {
			if targetNode, tier, ok := resolvePythonDecoratorTarget(rc, modScope, bindings, dec); ok {
				links = append(links, MakeResolvedLink(srcUID, fn.QName, targetNode, graph.EdgeDecoratedBy, tier, fn.StartLine, "decorator: "+dec))
			}
		}
	}

	return DedupeResolvedLinks(links), nil
}

func lookupPythonClassNode(rc *resolver.ResolutionContext, qname string) (graph.Node, bool) {
	if rc == nil || rc.View == nil || qname == "" {
		return graph.Node{}, false
	}
	for _, n := range rc.View.GetByQName(qname) {
		if n.Kind == graph.KindClass || n.Kind == graph.KindInterface {
			return n, true
		}
	}
	return graph.Node{}, false
}

func isPythonProtocolOrABCClass(rc *resolver.ResolutionContext, clsNode graph.Node) bool {
	if clsNode.Kind == graph.KindInterface {
		return true
	}
	for _, b := range clsNode.Bases {
		if b == "Protocol" || strings.HasSuffix(b, ".Protocol") || b == "ABC" || strings.HasSuffix(b, ".ABC") {
			return true
		}
	}
	_ = rc
	return false
}

func resolvePythonDecoratorTarget(rc *resolver.ResolutionContext, modScope string, bindings *pyBindings, rawDec string) (graph.Node, graph.ResolutionTier, bool) {
	targetExpr := NormalizeDecoratorTarget(rawDec)
	if targetExpr == "" || rc == nil || rc.View == nil {
		return graph.Node{}, 0, false
	}
	if !strings.Contains(targetExpr, ".") {
		if n, ok := findPythonClassOrCallable(rc, modScope, targetExpr); ok {
			return n, resolver.TierLocal, true
		}
		if targets, _, _ := resolvePythonSymbolCallTargets(rc, bindings, targetExpr); len(targets) == 1 {
			return targets[0], resolver.TierQualifiedImport, true
		}
		return graph.Node{}, 0, false
	}
	idx := strings.LastIndexByte(targetExpr, '.')
	recv := targetExpr[:idx]
	member := targetExpr[idx+1:]
	if n, _, isMod, ext := resolvePythonModuleCall(rc, bindings, recv, member); isMod && !ext && !n.UID.IsZero() {
		return n, resolver.TierQualifiedImport, true
	}
	return graph.Node{}, 0, false
}

// ResolveReferences resolves non-call Python symbol references (type annotations,
// attribute reads/writes, and module variable/callable value references).
func (r *PythonResolver) ResolveReferences(
	ctx context.Context,
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	imports []resolver.ResolvedImport,
	types map[string]resolver.TypeInfo,
) ([]resolver.ResolvedReference, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return ResolveFileReferences(file, rc, imports, types), nil
}
