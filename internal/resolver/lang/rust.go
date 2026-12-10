package lang

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/parser"
	"github.com/roshankumar0036singh/gographctx/internal/resolver"
)

// CargoInfo holds crate metadata parsed from Cargo.toml.
type CargoInfo struct {
	PackageName string // raw [package].name (e.g. "acme-orders")
	CrateIdent  string // Rust module identifier with '-' normalized to '_' ("acme_orders")
}

// ParseCargoTOML parses Cargo.toml inside repoRoot for the crate's [package].name.
func ParseCargoTOML(repoRoot string) (CargoInfo, error) {
	var info CargoInfo
	if strings.TrimSpace(repoRoot) == "" {
		return info, nil
	}
	f, err := os.Open(filepath.Join(repoRoot, "Cargo.toml"))
	if err != nil {
		if os.IsNotExist(err) {
			return info, nil
		}
		return info, err
	}
	defer f.Close()

	inPkg := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(stripTOMLComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			inPkg = section == "package"
			continue
		}
		if !inPkg {
			continue
		}
		if eq := strings.IndexByte(line, '='); eq > 0 {
			key := strings.TrimSpace(line[:eq])
			val := strings.TrimSpace(line[eq+1:])
			if key == "name" {
				val = strings.Trim(val, `"'`)
				info.PackageName = val
				info.CrateIdent = strings.ReplaceAll(val, "-", "_")
				break
			}
		}
	}
	return info, sc.Err()
}

func stripTOMLComment(s string) string {
	inQuotes := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuotes {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				inQuotes = false
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuotes = true
			quote = c
			continue
		}
		if c == '#' {
			return s[:i]
		}
	}
	return s
}

// RustResolver implements LanguageResolver for Rust crates, resolving Cargo.toml
// crate paths, use/mod trees (`crate::`, `self::`, `super::`, `mod.rs`), pub use
// re-exports, inherent/trait impl methods, and associated functions.
type RustResolver struct{}

// NewRustResolver returns a Rust LanguageResolver.
func NewRustResolver() *RustResolver {
	return &RustResolver{}
}

// Language returns "rust".
func (r *RustResolver) Language() string {
	return "rust"
}

// ResolveImports resolves Rust `use` and `mod` declarations against Cargo.toml
// and indexed crate modules.
func (r *RustResolver) ResolveImports(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext) ([]resolver.ResolvedImport, error) {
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

	cargoInfo, _ := ParseCargoTOML(rc.RepoRoot)
	curMod := rustModuleScope(file)

	out := make([]resolver.ResolvedImport, 0, len(file.Imports))
	for _, imp := range file.Imports {
		ri := resolver.ResolvedImport{
			SourceFile:    file.Path,
			ImportPath:    imp.Path,
			Alias:         imp.Alias,
			ImportedNames: append([]string(nil), imp.Names...),
			Line:          imp.Line,
			IsWildcard:    imp.IsWildcard,
			IsRelative:    imp.IsRelative || isRustRelativeImport(imp.Path),
		}
		if ri.Alias == "" && len(imp.Names) == 1 && imp.Names[0] != "*" {
			ri.Alias = imp.Names[0]
		}

		// Handle `mod foo;` (`Path == "./foo"` emitted by rust parser).
		if strings.HasPrefix(imp.Path, "./") {
			modName := strings.TrimPrefix(imp.Path, "./")
			targetMod, targetFile, found := resolveRustModDecl(rc, curMod, modName)
			if found {
				ri.TargetPackage = targetMod
				ri.TargetFile = targetFile
				ri.IsExternal = false
			} else {
				ri.IsExternal = true
			}
			out = append(out, ri)
			continue
		}

		cands := resolveRustPathCandidates(curMod, imp.Path, cargoInfo)
		var matchedPkg, matchedFile string
		for _, cand := range cands {
			if f, found := findRustModuleFileOrInline(rc, cand); found {
				matchedPkg = cand
				matchedFile = f
				break
			}
		}
		if matchedPkg == "" && (imp.Path == "super" || strings.HasPrefix(imp.Path, "super::")) && curMod != "" {
			if f, found := findRustModuleFileOrInline(rc, curMod); found {
				matchedPkg = curMod
				matchedFile = f
			}
		}
		if matchedPkg != "" {
			ri.TargetPackage = matchedPkg
			ri.TargetFile = matchedFile
			ri.IsExternal = false
		} else {
			ri.IsExternal = true
		}

		out = append(out, ri)
	}

	return out, nil
}

// InferTypes builds scoped Rust local, parameter, associated constructor, and
// factory return types with lifetime/reference normalization.
func (r *RustResolver) InferTypes(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext) (map[string]resolver.TypeInfo, error) {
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
	modScope := rustModuleScope(file)
	cargoInfo, _ := ParseCargoTOML(rc.RepoRoot)
	bindings := buildRustBindings(file, imports, rc, cargoInfo)

	localFnByQName := make(map[string]parser.ParsedFunction, len(file.Functions))
	for _, fn := range file.Functions {
		localFnByQName[fn.QName] = fn
	}
	localClassByQName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassByQName[cls.QName] = cls
	}

	// Normalize struct/enum field types (`&'static [u8]` -> `[u8]`, `*mut Shared`).
	for _, cls := range file.Classes {
		for _, field := range cls.Fields {
			if field.Name == "" || field.Type == "" {
				continue
			}
			var info resolver.TypeInfo
			if isRustRawPointerType(field.Type) {
				info = resolver.TypeInfo{
					Name:       normalizeRustRawPointerType(field.Type),
					Package:    modScope,
					Origin:     resolver.OriginField,
					Confidence: 0.97,
					Line:       field.StartLine,
				}
			} else {
				base := stripRustWrapperType(field.Type)
				if base == "" {
					continue
				}
				if clsNode, pkg, found := resolveRustSymbolType(rc, bindings, modScope, base, cargoInfo); found {
					info = resolver.TypeInfo{
						Name:        clsNode.Name,
						QName:       clsNode.QName,
						ElementType: resolver.ExtractContainerElementType(field.Type),
						Package:     pkg,
						Origin:      resolver.OriginField,
						Confidence:  0.97,
						Line:        field.StartLine,
					}
				} else {
					info = resolver.TypeInfo{
						Name:        base,
						ElementType: resolver.ExtractContainerElementType(field.Type),
						Package:     modScope,
						Origin:      resolver.OriginField,
						Confidence:  0.97,
						Line:        field.StartLine,
					}
				}
			}
			tm.SetField(cls.Name, field.Name, info)
			tm.SetField(cls.QName, field.Name, info)
			tm.Set(cls.QName, field.Name, info)
			tm.Set(cls.QName, "self."+field.Name, info)
		}
	}

	// Normalize module-level const/static types (strip lifetimes, refs).
	for _, v := range file.Variables {
		if v.Name == "" || v.Type == "" {
			continue
		}
		if isRustRawPointerType(v.Type) {
			tm.Set("", v.Name, resolver.TypeInfo{
				Name:       normalizeRustRawPointerType(v.Type),
				Package:    modScope,
				Origin:     resolver.OriginAssignment,
				Confidence: 0.96,
				Line:       v.StartLine,
			})
			continue
		}
		base := stripRustWrapperType(v.Type)
		if base == "" {
			continue
		}
		if clsNode, pkg, found := resolveRustSymbolType(rc, bindings, modScope, base, cargoInfo); found {
			tm.Set("", v.Name, resolver.TypeInfo{
				Name:        clsNode.Name,
				QName:       clsNode.QName,
				ElementType: resolver.ExtractContainerElementType(v.Type),
				Package:     pkg,
				Origin:      resolver.OriginAssignment,
				Confidence:  0.96,
				Line:        v.StartLine,
			})
		} else {
			tm.Set("", v.Name, resolver.TypeInfo{
				Name:        base,
				ElementType: resolver.ExtractContainerElementType(v.Type),
				Package:     modScope,
				Origin:      resolver.OriginAssignment,
				Confidence:  0.96,
				Line:        v.StartLine,
			})
		}
	}

	// Normalize parameter types (strip lifetimes, generics, refs) and resolve imported types.
	for _, fn := range file.Functions {
		for _, p := range fn.Params {
			if p.Name == "" || p.Type == "" {
				continue
			}
			if isRustRawPointerType(p.Type) {
				tm.Set(fn.QName, p.Name, resolver.TypeInfo{
					Name:       normalizeRustRawPointerType(p.Type),
					Package:    modScope,
					Origin:     resolver.OriginParameter,
					Confidence: 0.96,
					Line:       fn.StartLine,
				})
				continue
			}
			base := stripRustWrapperType(p.Type)
			if base == "" {
				continue
			}
			if len(base) == 1 && base >= "A" && base <= "Z" {
				if prev, ok := tm.Lookup(fn.QName, p.Name); ok && len(prev.Name) > 1 {
					continue
				}
			}
			if clsNode, pkg, found := resolveRustSymbolType(rc, bindings, modScope, base, cargoInfo); found {
				tm.Set(fn.QName, p.Name, resolver.TypeInfo{
					Name:        clsNode.Name,
					QName:       clsNode.QName,
					ElementType: resolver.ExtractContainerElementType(p.Type),
					Package:     pkg,
					Origin:      resolver.OriginParameter,
					Confidence:  0.96,
					Line:        fn.StartLine,
				})
			} else {
				tm.Set(fn.QName, p.Name, resolver.TypeInfo{
					Name:        base,
					ElementType: resolver.ExtractContainerElementType(p.Type),
					Package:     modScope,
					Origin:      resolver.OriginParameter,
					Confidence:  0.96,
					Line:        fn.StartLine,
				})
			}
		}
	}

	// Enrich LocalVars initialized via associated calls, constructors, chained calls, or aliases.
	// Use confidence 0.97 on Rust `let` bindings so idiomatic variable shadowing over parameters works.
	for _, lv := range file.LocalVars {
		if lv.ExplicitType != "" {
			if isRustRawPointerType(lv.ExplicitType) {
				tm.Set(lv.ScopeQName, lv.Name, resolver.TypeInfo{
					Name:       normalizeRustRawPointerType(lv.ExplicitType),
					Package:    modScope,
					Origin:     resolver.OriginAssignment,
					Confidence: 0.97,
					Line:       lv.Line,
				})
				continue
			}
			base := stripRustWrapperType(lv.ExplicitType)
			if clsNode, pkg, found := resolveRustSymbolType(rc, bindings, modScope, base, cargoInfo); found {
				tm.Set(lv.ScopeQName, lv.Name, resolver.TypeInfo{
					Name:        clsNode.Name,
					QName:       clsNode.QName,
					ElementType: resolver.ExtractContainerElementType(lv.ExplicitType),
					Package:     pkg,
					Origin:      resolver.OriginAssignment,
					Confidence:  0.97,
					Line:        lv.Line,
				})
			} else if base != "" {
				tm.Set(lv.ScopeQName, lv.Name, resolver.TypeInfo{
					Name:        base,
					ElementType: resolver.ExtractContainerElementType(lv.ExplicitType),
					Package:     modScope,
					Origin:      resolver.OriginAssignment,
					Confidence:  0.97,
					Line:        lv.Line,
				})
			}
			continue
		}
		if lv.InitCallee == "" {
			if lv.InitAlias != "" {
				rhsInfo, ok := resolveRustReceiverExprType(file, rc, lv.ScopeQName, lv.InitAlias, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, tm.ToFlatMap())
				if !ok {
					rhsInfo, ok = tm.Lookup(lv.ScopeQName, lv.InitAlias)
				}
				if ok {
					if lv.UnwrapElement && rhsInfo.ElementType != "" {
						elemBase := stripRustWrapperType(rhsInfo.ElementType)
						if clsNode, targetPkg, found := resolveRustSymbolType(rc, bindings, modScope, elemBase, cargoInfo); found {
							tm.Set(lv.ScopeQName, lv.Name, resolver.TypeInfo{
								Name:       clsNode.Name,
								QName:      clsNode.QName,
								Package:    targetPkg,
								Origin:     resolver.OriginAssignment,
								Confidence: 0.97,
								Line:       lv.Line,
							})
						} else if elemBase != "" {
							tm.Set(lv.ScopeQName, lv.Name, resolver.TypeInfo{
								Name:       elemBase,
								Package:    modScope,
								Origin:     resolver.OriginAssignment,
								Confidence: 0.97,
								Line:       lv.Line,
							})
						}
					} else if rhsInfo.Name != "" {
						rhsInfo.Origin = resolver.OriginAssignment
						rhsInfo.Confidence = 0.97
						rhsInfo.Line = lv.Line
						tm.Set(lv.ScopeQName, lv.Name, rhsInfo)
					}
				}
			}
			continue
		}

		typeNode, pkg, rawRet, found := resolveRustInitCallType(file, rc, lv, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, tm.ToFlatMap())
		if found && typeNode.Name != "" {
			if lv.ResultIndex > 0 || strings.HasPrefix(strings.TrimSpace(rawRet), "(") {
				if picked := resolver.PickReturnElement(rawRet, lv.ResultIndex); picked != "" {
					if isRustRawPointerType(picked) {
						typeNode = graph.Node{Name: normalizeRustRawPointerType(picked)}
					} else {
						pBase := stripRustWrapperType(picked)
						if pNode, pPkg, okP := resolveRustSymbolType(rc, bindings, modScope, pBase, cargoInfo); okP {
							typeNode = pNode
							pkg = pPkg
						} else if pBase != "" {
							typeNode = graph.Node{Name: pBase}
						}
					}
					rawRet = picked
				}
			}
			if lv.UnwrapElement && rawRet != "" {
				if inner := resolver.ExtractContainerElementType(rawRet); inner != "" {
					elemBase := stripRustWrapperType(inner)
					if uNode, uPkg, okU := resolveRustSymbolType(rc, bindings, modScope, elemBase, cargoInfo); okU {
						typeNode = uNode
						pkg = uPkg
					} else if elemBase != "" {
						typeNode = graph.Node{Name: elemBase}
					}
				}
			}
			origin := resolver.OriginReturnType
			if lv.IsConstructor {
				origin = resolver.OriginConstructor
			}
			tm.Set(lv.ScopeQName, lv.Name, resolver.TypeInfo{
				Name:        typeNode.Name,
				QName:       typeNode.QName,
				ElementType: resolver.ExtractContainerElementType(rawRet),
				Package:     pkg,
				Origin:      origin,
				Confidence:  0.97,
				Line:        lv.Line,
			})
		}
	}

	return tm.ToFlatMap(), nil
}

// ResolveCalls resolves Rust free functions, path/module calls, associated functions,
// trait/inherent impl methods, self methods, and macro calls.
func (r *RustResolver) ResolveCalls(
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

	modScope := rustModuleScope(file)
	cargoInfo, _ := ParseCargoTOML(rc.RepoRoot)
	bindings := buildRustBindings(file, imports, rc, cargoInfo)

	localFnByQName := make(map[string]parser.ParsedFunction, len(file.Functions))
	for _, fn := range file.Functions {
		localFnByQName[fn.QName] = fn
	}
	localClassByName := make(map[string]parser.ParsedClass, len(file.Classes))
	localClassByQName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassByName[cls.Name] = cls
		localClassByQName[cls.QName] = cls
	}

	var resolved []resolver.ResolvedCall
	var unresolved []resolver.UnresolvedCall

	for _, call := range file.Calls {
		callerUID := ResolveCallerUIDForFile(rc, file, call.CallerQName, call.Line)
		res, unres := r.resolveOneCall(file, rc, callerUID, call, modScope, cargoInfo, bindings, localFnByQName, localClassByName, localClassByQName, types)
		if res != nil {
			resolved = append(resolved, *res)
		}
		if unres != nil {
			unresolved = append(unresolved, *unres)
		}
	}

	return resolved, unresolved, nil
}

func (r *RustResolver) resolveOneCall(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	callerUID graph.UID,
	call parser.ParsedCall,
	modScope string,
	cargoInfo CargoInfo,
	bindings *rustBindings,
	localFnByQName map[string]parser.ParsedFunction,
	localClassByName map[string]parser.ParsedClass,
	localClassByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (*resolver.ResolvedCall, *resolver.UnresolvedCall) {
	callerFn, inFn := localFnByQName[call.CallerQName]
	enclosingType := ""
	enclosingPkg := modScope
	if inFn && callerFn.ReceiverType != "" {
		enclosingType = callerFn.ReceiverType
		if last := strings.LastIndex(call.CallerQName, "::"); last > 0 {
			parent := call.CallerQName[:last]
			if idx := strings.LastIndex(parent, "::"); idx > 0 {
				enclosingPkg = parent[:idx]
			}
		}
	}

	// 1. Direct / unqualified function or macro call.
	if !call.IsMethodCall || call.ReceiverName == "" {
		if strings.HasSuffix(call.CalleeName, "!") {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", "macros", call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "Rust macro invocation: " + call.CalleeName,
			}
		}

		// Nested / same-file function.
		if target, ok := FindSameFileFuncUID(rc, file, call.CallerQName, call.CalleeName, ""); ok {
			return makeRustResolvedCall(callerUID, call, target, resolver.TierLocal, "local function: "+target.QName, modScope), nil
		}

		// Imported symbol (`use crate::foo::bar`, wildcards, or pub use re-exports).
		if target, hitMod, extOnly, found := resolveRustDirectCall(rc, bindings, call.CalleeName); found {
			return makeRustResolvedCall(callerUID, call, target, resolver.TierQualifiedImport, "use import: "+target.QName, hitMod), nil
		} else if extOnly {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", hitMod, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "external crate/std function",
			}
		}

		// Local callable binding (`let fn_ref = helper; fn_ref()`).
		if target, ok := ResolveCallableAlias(rc, call.CallerQName, call.CalleeName, types); ok {
			return makeRustResolvedCall(callerUID, call, target, resolver.TierLocal, "callable alias: "+call.CalleeName+" -> "+target.QName, modScope), nil
		}

		// Rust prelude functions / constructors (`drop`, `Ok`, `Err`, `Some`, `None`).
		if isRustPreludeFunction(call.CalleeName) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", "core::prelude", call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "Rust prelude function/variant: " + call.CalleeName,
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
			Reason:      "unresolved Rust function call",
		}
	}

	recv := strings.TrimSpace(call.ReceiverName)

	// 2. Method / associated path call.
	// Tier 1: `self.method()` or `Self::assoc()`.
	if enclosingType != "" && (recv == "self" || recv == "Self") {
		if target, viaTrait, ok := resolveRustTypeMethodWithContext(rc, enclosingPkg, enclosingType, call.CalleeName, bindings, call.CallerQName, call.Qualifier, file); ok {
			desc := recv + "::" + call.CalleeName
			if viaTrait != "" {
				desc = recv + " via trait " + viaTrait + ": " + call.CalleeName
			}
			return makeRustResolvedCall(callerUID, call, target, resolver.TierSelf, desc, enclosingPkg), nil
		}
		if isRustExternalType(enclosingType, bindings) || isRustExternalPath(enclosingType, bindings) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  recv + "." + call.CalleeName,
				LookupKey:   resolver.BuildLookupKey(enclosingType, enclosingPkg, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "method on external/primitive Rust impl target " + enclosingType,
			}
		}
	}

	// Literal range / string / byte-slice / array receivers (`(0..10).map(...)`, `"x".as_bytes()`, `b"x".take(1)`).
	if isRustRangeOrStrLiteralExpr(recv) {
		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  recv + "." + call.CalleeName,
			LookupKey:   resolver.BuildLookupKey("primitive", "core", call.CalleeName),
			Status:      graph.CallStatusExternal,
			Tier:        resolver.TierUnresolved,
			Reason:      "method on Rust literal/range expression",
		}
	}
	if isRustByteSliceOrArrayLiteralExpr(recv) {
		if target, viaTrait, ok := resolveRustTypeMethodWithContext(rc, modScope, "[u8]", call.CalleeName, bindings, call.CallerQName, call.Qualifier, file); ok {
			desc := "slice literal via " + viaTrait + ": " + call.CalleeName
			return makeRustResolvedCall(callerUID, call, target, resolver.TierReceiverType, desc, modScope), nil
		}
		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  recv + "." + call.CalleeName,
			LookupKey:   resolver.BuildLookupKey("[u8]", "core::slice", call.CalleeName),
			Status:      graph.CallStatusExternal,
			Tier:        resolver.TierUnresolved,
			Reason:      "method on Rust byte/array literal",
		}
	}

	// Tier 3 / 4: Scoped path (`store::Client::new`, `Client::new`, `crate::util::helper`, `std::mem::drop`, `crate::abort`).
	// Respect lexical shadowing: if single-segment lowercase `recv` (such as a local variable `slice` or `cmp`)
	// is bound in `types`, route through Tier 4 receiver inference instead of treating it as a module path.
	_, recvShadowedLocally := resolver.LookupFlat(types, call.CallerQName, recv)
	if !recvShadowedLocally && isRustExternalPathOrBinding(recv, bindings, localClassByName, localFnByQName, modScope) {
		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  recv + "::" + call.CalleeName,
			LookupKey:   resolver.BuildLookupKey("", recv, call.CalleeName),
			Status:      graph.CallStatusExternal,
			Tier:        resolver.TierUnresolved,
			Reason:      "external Rust crate/std call",
		}
	}
	if call.Qualifier != "" && isRustStdTraitName(call.Qualifier) && isRustExternalType(recv, bindings) {
		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  recv + " as " + call.Qualifier + "::" + call.CalleeName,
			LookupKey:   resolver.BuildLookupKey(recv, call.Qualifier, call.CalleeName),
			Status:      graph.CallStatusExternal,
			Tier:        resolver.TierUnresolved,
			Reason:      "std trait call on external/primitive type",
		}
	}
	if (!recvShadowedLocally || strings.Contains(recv, "::") || isUpperStart(recv)) && isRustScopedPathCandidate(recv, bindings) {
		if target, hitPkg, ok := resolveRustAssociatedTargetWithContext(rc, bindings, modScope, call.CallerQName, recv, call.CalleeName, cargoInfo, call.Qualifier, file); ok {
			tier := resolver.TierQualifiedImport
			if hitPkg == modScope && !hasRustModuleAlias(bindings, recv) {
				if _, localType := localClassByName[recv]; localType {
					tier = resolver.TierLocal
				}
			}
			return makeRustResolvedCall(callerUID, call, target, tier, "associated/module path: "+target.QName, hitPkg), nil
		}
		if isRustExternalType(recv, bindings) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  recv + "::" + call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", recv, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "associated call on Rust std/external type " + recv,
			}
		}
	}

	// Tier 4: Value method call via inferred receiver type (`svc.fetch()`, `self.repo.load()`, `(&mut abcd).take(2)`, `(*shared).is_unique()`).
	if recvType, ok := resolveRustReceiverExprType(file, rc, call.CallerQName, recv, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, types); ok {
		if isRustRawPointerType(recvType.Name) && isRustRawPointerMethod(call.CalleeName) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  recv + "." + call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("raw_ptr", "core::ptr", call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "Rust raw pointer method " + call.CalleeName,
			}
		}
		typeName := stripRustWrapperType(recvType.Name)
		targetPkg := recvType.Package
		if targetPkg == "" && recvType.QName != "" {
			targetPkg = PackageScopePrefix(recvType.QName)
		}
		if targetPkg == "" {
			if _, boundPkg, found := resolveRustSymbolType(rc, bindings, modScope, typeName, cargoInfo); found {
				targetPkg = boundPkg
			} else {
				targetPkg = modScope
			}
		}

		// Handle Deref-target method forwarding only AFTER checking inherent/trait methods on typeName itself.
		if target, viaTrait, found := resolveRustTypeMethodWithContext(rc, targetPkg, typeName, call.CalleeName, bindings, call.CallerQName, call.Qualifier, file); found {
			desc := "receiver type inferred: " + typeName + "::" + call.CalleeName
			if viaTrait != "" {
				desc = "trait method " + viaTrait + " on " + typeName + ": " + call.CalleeName
			}
			return makeRustResolvedCall(callerUID, call, target, resolver.TierReceiverType, desc, targetPkg), nil
		}

		// Check trait bound on generic type parameter (e.g. `self.a: T` where `T: Buf`).
		if inFn && typeName != "" {
			if traitBound := findRustGenericParamBound(callerFn, typeName); traitBound != "" {
				if target, viaTrait, found := resolveRustTypeMethodWithContext(rc, modScope, traitBound, call.CalleeName, bindings, call.CallerQName, call.Qualifier, file); found {
					return makeRustResolvedCall(callerUID, call, target, resolver.TierReceiverType, "generic bound "+typeName+": "+viaTrait+"::"+call.CalleeName, modScope), nil
				}
				if isRustStdTraitName(traitBound) {
					return nil, &resolver.UnresolvedCall{
						CallerUID:   callerUID,
						CallerQName: call.CallerQName,
						File:        file.Path,
						Line:        call.Line,
						Column:      uint16(call.Col),
						CalleeExpr:  recv + "." + call.CalleeName,
						LookupKey:   resolver.BuildLookupKey(traitBound, "core", call.CalleeName),
						Status:      graph.CallStatusExternal,
						Tier:        resolver.TierUnresolved,
						Reason:      "method on std trait bound " + traitBound,
					}
				}
			}
		}

		if isRustExternalPathOrBinding(targetPkg, bindings, localClassByName, localFnByQName, modScope) ||
			isRustExternalType(typeName, bindings) ||
			IsBuiltinOrExternalReceiver("rust", typeName) ||
			IsBuiltinOrExternalReceiver("rust", recv) ||
			isRustExternalDerefTargetMethod(rc, targetPkg, typeName, call.CalleeName, bindings) {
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
				Reason:      "method on external/std Rust type " + typeName,
			}
		}

		// Graph-wide unique fallback constrained by Receiver == typeName & compatible arity.
		if rc.View != nil && typeName != "" {
			if target, unique, cands := FilterUniqueFunctionMatches(rc.View.GetByName(call.CalleeName), false, func(n graph.Node) bool {
				return stripRustWrapperType(n.Receiver) == typeName && IsArityCompatible(n, call.ArgumentCount, true)
			}); unique {
				return makeRustResolvedCall(callerUID, call, target, resolver.TierReceiverType, "receiver type fallback: "+typeName+"::"+call.CalleeName, targetPkg), nil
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
					Reason:      "multiple candidate Rust trait/inherent methods on " + typeName,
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
		Reason:      "unresolved Rust method or path call",
	}
}

type rustSymbolBinding struct {
	TargetModule string
	OrigName     string
	IsExternal   bool
	RawPath      string
}

type rustBindings struct {
	Symbols   map[string][]rustSymbolBinding
	Modules   map[string]rustSymbolBinding
	Wildcards []string
	ExtPaths  map[string]struct{}
}

func buildRustBindings(file *parser.ParsedFile, resolved []resolver.ResolvedImport, rc *resolver.ResolutionContext, cargoInfo CargoInfo) *rustBindings {
	b := &rustBindings{
		Symbols:  make(map[string][]rustSymbolBinding),
		Modules:  make(map[string]rustSymbolBinding),
		ExtPaths: make(map[string]struct{}),
	}
	curMod := rustModuleScope(file)

	for i, imp := range file.Imports {
		var targetMod string
		var isExt bool
		if i < len(resolved) {
			targetMod = resolved[i].TargetPackage
			isExt = resolved[i].IsExternal
		} else {
			cands := resolveRustPathCandidates(curMod, imp.Path, cargoInfo)
			isExt = true
			for _, c := range cands {
				if _, ok := findRustModuleFileOrInline(rc, c); ok {
					targetMod = c
					isExt = false
					break
				}
			}
			if isExt && (imp.Path == "super" || strings.HasPrefix(imp.Path, "super::")) && curMod != "" {
				if _, ok := findRustModuleFileOrInline(rc, curMod); ok {
					targetMod = curMod
					isExt = false
				}
			}
		}

		if isExt {
			b.ExtPaths[imp.Path] = struct{}{}
		}

		// Whole-module import (`use crate::store;`, `use crate::store as s;`, or `mod store;`).
		if len(imp.Names) == 0 {
			localAlias := imp.Alias
			if localAlias == "" {
				if strings.HasPrefix(imp.Path, "./") {
					localAlias = strings.TrimPrefix(imp.Path, "./")
				} else {
					segs := strings.Split(imp.Path, "::")
					localAlias = segs[len(segs)-1]
				}
			}
			if localAlias != "" && localAlias != "self" && localAlias != "super" && localAlias != "crate" {
				b.Modules[localAlias] = rustSymbolBinding{
					TargetModule: targetMod,
					IsExternal:   isExt,
					RawPath:      imp.Path,
				}
			}
			continue
		}

		if imp.IsWildcard {
			if !isExt && targetMod != "" {
				b.Wildcards = append(b.Wildcards, targetMod)
			} else if isExt && imp.Path == "super" && curMod != "" {
				b.Wildcards = append(b.Wildcards, curMod)
			}
			continue
		}

		for _, orig := range imp.Names {
			if orig == "" || orig == "*" {
				continue
			}
			if orig == "self" {
				// `use crate::store::{self};` binds `store`.
				localAlias := imp.Alias
				if localAlias == "" {
					segs := strings.Split(imp.Path, "::")
					localAlias = segs[len(segs)-1]
				}
				b.Modules[localAlias] = rustSymbolBinding{
					TargetModule: targetMod,
					IsExternal:   isExt,
					RawPath:      imp.Path,
				}
				continue
			}
			localName := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				localName = imp.Alias
			}
			sb := rustSymbolBinding{
				TargetModule: targetMod,
				OrigName:     orig,
				IsExternal:   isExt,
				RawPath:      imp.Path + "::" + orig,
			}
			b.Symbols[localName] = append(b.Symbols[localName], sb)

			// A `use crate::store;` form emits Path="crate", Names=["store"] when parsed from scoped_identifier!
			// Check whether `targetMod::orig` (or resolved child module) is itself a module!
			for _, subCand := range resolveRustPathCandidates(curMod, imp.Path+"::"+orig, cargoInfo) {
				if _, ok := findRustModuleFileOrInline(rc, subCand); ok {
					b.Modules[localName] = rustSymbolBinding{
						TargetModule: subCand,
						IsExternal:   false,
						RawPath:      imp.Path + "::" + orig,
					}
					break
				}
			}
		}
	}

	return b
}

func resolveRustDirectCall(rc *resolver.ResolutionContext, b *rustBindings, callee string) (target graph.Node, hitMod string, extOnly bool, found bool) {
	if b == nil {
		return graph.Node{}, "", false, false
	}
	var anyExt bool
	for _, sb := range b.Symbols[callee] {
		if sb.IsExternal {
			anyExt = true
			if hitMod == "" {
				hitMod = sb.RawPath
			}
			continue
		}
		if n, mod, ok := resolveRustSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, make(map[string]struct{}), 0); ok {
			return n, mod, false, true
		}
	}
	for _, wmod := range b.Wildcards {
		if n, mod, ok := resolveRustSymbolOrReexport(rc, wmod, callee, make(map[string]struct{}), 0); ok {
			return n, mod, false, true
		}
	}
	return graph.Node{}, hitMod, anyExt, false
}

func resolveRustSymbolOrReexport(rc *resolver.ResolutionContext, modScope, symName string, visited map[string]struct{}, depth int) (graph.Node, string, bool) {
	if rc == nil || modScope == "" || symName == "" || depth > 5 {
		return graph.Node{}, "", false
	}
	vKey := modScope + "::" + symName
	if _, seen := visited[vKey]; seen {
		return graph.Node{}, "", false
	}
	visited[vKey] = struct{}{}

	if rc.View != nil {
		qname := modScope + "::" + symName
		if fn, ok, _ := pickRustFunctionMatch(rc.View.GetByQName(qname), "", nil, "", false); ok {
			return fn, modScope, true
		}
		for _, n := range rc.View.GetByQName(qname) {
			if n.Kind == graph.KindStruct || n.Kind == graph.KindClass || n.Kind == graph.KindInterface || n.Kind == graph.KindTypeAlias || n.Kind == graph.KindEnum {
				return n, modScope, true
			}
		}
	}

	// Follow `pub use` re-exports inside modScope's ParsedFile.
	cargoInfo, _ := ParseCargoTOML(rc.RepoRoot)
	for _, fpath := range rustModuleFiles(rc, modScope) {
		pf := rc.LookupFile(fpath)
		if pf == nil {
			continue
		}
		pfMod := rustModuleScope(pf)
		for _, imp := range pf.Imports {
			if !imp.Exported {
				continue
			}
			if imp.IsWildcard {
				for _, cand := range resolveRustPathCandidates(pfMod, imp.Path, cargoInfo) {
					if _, ok := findRustModuleFileOrInline(rc, cand); ok {
						if n, hitMod, found := resolveRustSymbolOrReexport(rc, cand, symName, visited, depth+1); found {
							return n, hitMod, true
						}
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
					for _, cand := range resolveRustPathCandidates(pfMod, imp.Path, cargoInfo) {
						if _, ok := findRustModuleFileOrInline(rc, cand); ok {
							if n, hitMod, found := resolveRustSymbolOrReexport(rc, cand, orig, visited, depth+1); found {
								return n, hitMod, true
							}
						}
					}
				}
			}
		}
	}

	return graph.Node{}, "", false
}

func resolveRustAssociatedTargetWithContext(
	rc *resolver.ResolutionContext,
	b *rustBindings,
	modScope, callerQName, recvPath, callee string,
	cargoInfo CargoInfo,
	qualifier string,
	file *parser.ParsedFile,
) (graph.Node, string, bool) {
	if rc == nil || rc.View == nil {
		return graph.Node{}, "", false
	}

	// Case A: Single-segment receiver (`Type::assoc_fn`, `crate::fn`, `self::fn`, `super::fn`, `mod_alias::fn`).
	if !strings.Contains(recvPath, "::") {
		if recvPath == "crate" || recvPath == "self" || recvPath == "super" {
			for _, cand := range resolveRustPathCandidates(modScope, recvPath, cargoInfo) {
				if n, hitMod, ok := resolveRustSymbolOrReexport(rc, cand, callee, make(map[string]struct{}), 0); ok {
					return n, hitMod, true
				}
			}
			if recvPath == "super" && modScope != "" {
				if n, hitMod, ok := resolveRustSymbolOrReexport(rc, modScope, callee, make(map[string]struct{}), 0); ok {
					return n, hitMod, true
				}
			}
			return graph.Node{}, "", false
		}
		if n, _, ok := resolveRustTypeMethodWithContext(rc, modScope, recvPath, callee, b, callerQName, qualifier, file); ok {
			return n, modScope, true
		}
		// Check nested/enclosing function or inline module scope (e.g. `struct Special` inside `fn` or `mod`).
		if callerQName != "" {
			cur := callerQName
			for cur != "" && cur != modScope {
				if n, _, ok := resolveRustTypeMethodWithContext(rc, cur, recvPath, callee, b, callerQName, qualifier, file); ok {
					return n, cur, true
				}
				idx := strings.LastIndex(cur, "::")
				if idx <= 0 {
					break
				}
				cur = cur[:idx]
			}
		}
		if b != nil {
			for _, sb := range b.Symbols[recvPath] {
				if sb.IsExternal {
					continue
				}
				if typeNode, hitMod, ok := resolveRustSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, make(map[string]struct{}), 0); ok {
					if m, _, okM := resolveRustTypeMethodWithContext(rc, hitMod, typeNode.Name, callee, b, callerQName, qualifier, file); okM {
						return m, hitMod, true
					}
				}
			}
			if mb, ok := b.Modules[recvPath]; ok && !mb.IsExternal {
				if n, hitMod, okS := resolveRustSymbolOrReexport(rc, mb.TargetModule, callee, make(map[string]struct{}), 0); okS {
					return n, hitMod, true
				}
			}
			for _, wmod := range b.Wildcards {
				if typeNode, hitMod, ok := resolveRustSymbolOrReexport(rc, wmod, recvPath, make(map[string]struct{}), 0); ok {
					if m, _, okM := resolveRustTypeMethodWithContext(rc, hitMod, typeNode.Name, callee, b, callerQName, qualifier, file); okM {
						return m, hitMod, true
					}
				}
			}
		}
		return graph.Node{}, "", false
	}

	// Case B: Multi-segment path `crate::store::MemoryRepo::new` or `store::helper`.
	// B1. Direct module path -> free function.
	for _, cand := range resolveRustPathCandidates(modScope, recvPath, cargoInfo) {
		if n, hitMod, ok := resolveRustSymbolOrReexport(rc, cand, callee, make(map[string]struct{}), 0); ok {
			return n, hitMod, true
		}
	}
	// B2. Module alias prefix: `store::MemoryRepo::new` or `buf::Limit::limit`.
	segs := strings.Split(recvPath, "::")
	if b != nil && len(segs) >= 2 {
		if mb, ok := b.Modules[segs[0]]; ok && !mb.IsExternal && mb.TargetModule != "" {
			if len(segs) == 2 {
				if typeNode, hitMod, okT := resolveRustSymbolOrReexport(rc, mb.TargetModule, segs[1], make(map[string]struct{}), 0); okT {
					if m, _, okM := resolveRustTypeMethodWithContext(rc, hitMod, typeNode.Name, callee, b, callerQName, qualifier, file); okM {
						return m, hitMod, true
					}
				}
				if m, _, okM := resolveRustTypeMethodWithContext(rc, mb.TargetModule, segs[1], callee, b, callerQName, qualifier, file); okM {
					return m, mb.TargetModule, true
				}
			} else {
				subMod := mb.TargetModule + "::" + strings.Join(segs[1:len(segs)-1], "::")
				typeName := segs[len(segs)-1]
				if typeNode, hitMod, okT := resolveRustSymbolOrReexport(rc, subMod, typeName, make(map[string]struct{}), 0); okT {
					if m, _, okM := resolveRustTypeMethodWithContext(rc, hitMod, typeNode.Name, callee, b, callerQName, qualifier, file); okM {
						return m, hitMod, true
					}
				}
			}
		}
	}
	// B3. Full path terminating in Type: `crate::store::MemoryRepo` + `new` or `bytes::Bytes` + `from`.
	if len(segs) >= 2 {
		typeName := segs[len(segs)-1]
		modRaw := strings.Join(segs[:len(segs)-1], "::")
		for _, modCand := range resolveRustPathCandidates(modScope, modRaw, cargoInfo) {
			if typeNode, hitMod, okT := resolveRustSymbolOrReexport(rc, modCand, typeName, make(map[string]struct{}), 0); okT {
				if m, _, okM := resolveRustTypeMethodWithContext(rc, hitMod, typeNode.Name, callee, b, callerQName, qualifier, file); okM {
					return m, hitMod, true
				}
			}
			if m, _, okM := resolveRustTypeMethodWithContext(rc, modCand, typeName, callee, b, callerQName, qualifier, file); okM {
				return m, modCand, true
			}
		}
	}

	return graph.Node{}, "", false
}

func resolveRustTypeMethodWithContext(
	rc *resolver.ResolutionContext,
	modScope, typeName, methodName string,
	b *rustBindings,
	callerQName string,
	qualifier string,
	file *parser.ParsedFile,
) (node graph.Node, viaTrait string, ok bool) {
	if rc == nil || rc.View == nil || typeName == "" || methodName == "" {
		return graph.Node{}, "", false
	}

	isLoomCaller := file != nil && strings.Contains(strings.ToLower(file.Path), "loom")
	qualTrait := stripRustWrapperType(qualifier)

	// 1. Direct lookup on `modScope::typeName::methodName` (inherent or same-module trait impl).
	if modScope != "" {
		qname := modScope + "::" + typeName + "::" + methodName
		if fn, found, trait := pickRustFunctionMatch(rc.View.GetByQName(qname), qualTrait, b, callerQName, isLoomCaller); found {
			return fn, trait, true
		}
	}

	// 2. Cross-module `impl` lookup in `rc.View.GetByName(methodName)` where `Receiver == typeName`
	// (e.g., `impl From<Bytes> for BytesMut` in `src/bytes.rs`, `impl BufMut for Vec<u8>` in `src/buf/buf_mut.rs`,
	// or `impl BufMut for Special` in enclosing function scope).
	var crossCands []graph.Node
	isExtOrPrimType := isRustExternalType(typeName, b) || IsBuiltinOrExternalReceiver("rust", typeName)
	for _, n := range rc.View.GetByName(methodName) {
		if n.Kind != graph.KindFunction {
			continue
		}
		if stripRustWrapperType(n.Receiver) != typeName {
			continue
		}
		// Never let a crate's `impl From<X> for Vec` hijack `Vec::from(&[u8])` or `Vec::new`.
		// Only allow crate trait impls on external/primitive types when the trait is a crate trait
		// (or explicitly imported/qualified in the caller), not std `From`/`PartialOrd`/`PartialEq`.
		if isExtOrPrimType {
			tr := rustImplTraitOf(n)
			if tr == "" || (isRustStdTraitName(tr) && qualTrait == "") {
				continue
			}
			if b != nil && !isRustTraitInScope(tr, b, modScope) {
				continue
			}
		}
		crossCands = append(crossCands, n)
	}
	if len(crossCands) > 0 {
		if fn, found, trait := pickRustFunctionMatch(crossCands, qualTrait, b, callerQName, isLoomCaller); found {
			return fn, trait, true
		}
	}

	// 3. Default trait methods on traits implemented by `typeName` (across modules!).
	traits := collectRustImplementedTraits(rc, modScope, typeName)
	for _, tr := range traits {
		if qualTrait != "" && tr != qualTrait {
			continue
		}
		if fn, found := resolveRustTraitDefaultMethod(rc, modScope, typeName, tr, methodName, b); found {
			return fn, tr, true
		}
	}

	// 4. If `typeName` itself is a trait (e.g., `dyn BufMut`, `impl Buf`, `T: Buf`), check `trait::methodName` and supertraits.
	if traitFn, found := resolveRustTraitDefaultMethod(rc, modScope, "", typeName, methodName, b); found {
		return traitFn, typeName, true
	}

	return graph.Node{}, "", false
}

func resolveRustUnqualifiedSymbol(rc *resolver.ResolutionContext, file *parser.ParsedFile, b *rustBindings, modScope, callerQName, name string) (graph.Node, string, bool) {
	if fn, ok := FindSameFileFuncUID(rc, file, callerQName, name, ""); ok {
		return fn, modScope, true
	}
	if fn, hitMod, _, found := resolveRustDirectCall(rc, b, name); found {
		return fn, hitMod, true
	}
	return graph.Node{}, "", false
}

func resolveRustSymbolType(rc *resolver.ResolutionContext, b *rustBindings, modScope, name string, cargoInfo CargoInfo) (graph.Node, string, bool) {
	clean := stripRustWrapperType(name)
	if clean == "" {
		return graph.Node{}, "", false
	}
	if strings.Contains(clean, "::") {
		segs := strings.Split(clean, "::")
		typeName := segs[len(segs)-1]
		modRaw := strings.Join(segs[:len(segs)-1], "::")
		for _, cand := range resolveRustPathCandidates(modScope, modRaw, cargoInfo) {
			if n, hitMod, ok := resolveRustSymbolOrReexport(rc, cand, typeName, make(map[string]struct{}), 0); ok {
				return n, hitMod, true
			}
		}
	}
	if rc != nil && rc.View != nil && modScope != "" {
		for _, n := range rc.View.GetByQName(modScope + "::" + clean) {
			if n.Kind == graph.KindStruct || n.Kind == graph.KindClass || n.Kind == graph.KindInterface || n.Kind == graph.KindTypeAlias {
				return n, modScope, true
			}
		}
	}
	if b != nil {
		for _, sb := range b.Symbols[clean] {
			if sb.IsExternal {
				continue
			}
			if n, hitMod, ok := resolveRustSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, make(map[string]struct{}), 0); ok {
				return n, hitMod, true
			}
		}
	}
	return graph.Node{}, "", false
}

func inferRustReturnOrType(rc *resolver.ResolutionContext, fn graph.Node, modPkg string, bindings *rustBindings, modScope string, cargoInfo CargoInfo) (graph.Node, string, bool) {
	if fn.UID.IsZero() {
		return graph.Node{}, "", false
	}
	pkg := pkgOrDefault(PackageScopePrefix(fn.QName), modPkg)
	ret := stripRustWrapperType(fn.ReturnType)
	if ret == "" || ret == "Self" {
		// Extract owning struct from `<pkg>::<Struct>::new`.
		withoutFn := strings.TrimSuffix(fn.QName, "::"+fn.Name)
		if withoutFn != "" && withoutFn != fn.QName && rc != nil && rc.View != nil {
			for _, n := range rc.View.GetByQName(withoutFn) {
				if n.Kind == graph.KindStruct || n.Kind == graph.KindClass {
					return n, pkg, true
				}
			}
		}
		if fn.Receiver != "" {
			rName := stripRustWrapperType(fn.Receiver)
			return graph.Node{Name: rName, QName: pkg + "::" + rName, Kind: graph.KindStruct}, pkg, true
		}
		return graph.Node{}, "", false
	}
	if clsNode, hitPkg, ok := resolveRustSymbolType(rc, bindings, pkg, ret, cargoInfo); ok {
		return clsNode, hitPkg, true
	}
	if clsNode, hitPkg, ok := resolveRustSymbolType(rc, bindings, modScope, ret, cargoInfo); ok {
		return clsNode, hitPkg, true
	}
	return graph.Node{Name: ret, QName: pkg + "::" + ret, Kind: graph.KindStruct}, pkg, true
}

func resolveRustModDecl(rc *resolver.ResolutionContext, curMod, modName string) (string, string, bool) {
	var cands []string
	if curMod == "src::lib" || curMod == "src::main" || curMod == "crate" {
		cands = append(cands, "src::"+modName)
	}
	if curMod != "" {
		cands = append(cands, curMod+"::"+modName)
	}
	for _, c := range cands {
		if f, ok := findRustModuleFile(rc, c); ok {
			return c, f, true
		}
	}
	return "", "", false
}

func resolveRustPathCandidates(curMod, rawPath string, cargoInfo CargoInfo) []string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return nil
	}
	crateRoot := rustCrateRoot(curMod)
	var out []string
	add := func(s string) {
		if s == "" {
			return
		}
		for _, existing := range out {
			if existing == s {
				return
			}
		}
		out = append(out, s)
	}

	switch {
	case trimmed == "crate":
		add(crateRoot + "::lib")
		add(crateRoot + "::main")
		add(crateRoot)
	case strings.HasPrefix(trimmed, "crate::"):
		rest := strings.TrimPrefix(trimmed, "crate::")
		add(crateRoot + "::" + rest)
		add(crateRoot + "::lib::" + rest)
		add(crateRoot + "::main::" + rest)
		if curMod != "" && crateRoot == "crate" {
			add(curMod + "::" + rest)
		}
	case cargoInfo.CrateIdent != "" && trimmed == cargoInfo.CrateIdent:
		add("src::lib")
		add("src::main")
		add("src")
		add("lib")
		add("main")
		if crateRoot != "src" {
			add(crateRoot + "::lib")
			add(crateRoot + "::main")
		}
	case cargoInfo.CrateIdent != "" && strings.HasPrefix(trimmed, cargoInfo.CrateIdent+"::"):
		rest := strings.TrimPrefix(trimmed, cargoInfo.CrateIdent+"::")
		add("src::" + rest)
		add("src::lib::" + rest)
		add("src::main::" + rest)
		add(rest)
		add("lib::" + rest)
		add("main::" + rest)
		if crateRoot != "src" {
			add(crateRoot + "::" + rest)
		}
	case trimmed == "self":
		add(curMod)
	case strings.HasPrefix(trimmed, "self::"):
		rest := strings.TrimPrefix(trimmed, "self::")
		base := curMod
		if base == "src::lib" || base == "src::main" {
			add("src::" + rest)
		}
		if base != "" {
			add(base + "::" + rest)
		}
	case trimmed == "super" || strings.HasPrefix(trimmed, "super::"):
		segs := strings.Split(curMod, "::")
		if len(segs) > 0 && (segs[len(segs)-1] == "lib" || segs[len(segs)-1] == "main") {
			segs = segs[:len(segs)-1]
		}
		rest := strings.TrimPrefix(trimmed, "super")
		rest = strings.TrimPrefix(rest, "::")
		climbs := 1
		for strings.HasPrefix(rest, "super::") || rest == "super" {
			climbs++
			rest = strings.TrimPrefix(rest, "super")
			rest = strings.TrimPrefix(rest, "::")
		}
		if climbs < len(segs) {
			parent := strings.Join(segs[:len(segs)-climbs], "::")
			if rest != "" {
				add(parent + "::" + rest)
				if parent == "src" {
					add("src::lib::" + rest)
					add("src::main::" + rest)
				}
			} else {
				add(parent)
				if parent == "src" {
					add("src::lib")
					add("src::main")
				}
			}
		}
	default:
		add(trimmed)
		if curMod != "" {
			add(curMod + "::" + trimmed)
		}
	}

	return out
}

func rustCrateRoot(curMod string) string {
	if strings.HasPrefix(curMod, "src::") || curMod == "src" {
		return "src"
	}
	return "crate"
}

func rustModuleScope(file *parser.ParsedFile) string {
	if file == nil {
		return ""
	}
	if file.Package != "" {
		return file.Package
	}
	return ""
}

func findRustModuleFile(rc *resolver.ResolutionContext, modScope string) (string, bool) {
	files := rustModuleFiles(rc, modScope)
	if len(files) == 0 {
		return "", false
	}
	return files[0], true
}

// findRustModuleFileOrInline matches either a standalone module file (`src::foo`) or
// an inline `mod bar { ... }` declared inside an existing ancestor file (`src::foo::bar`).
func findRustModuleFileOrInline(rc *resolver.ResolutionContext, modScope string) (string, bool) {
	if f, ok := findRustModuleFile(rc, modScope); ok {
		return f, true
	}
	if rc == nil || modScope == "" || !strings.Contains(modScope, "::") {
		return "", false
	}
	cur := modScope
	for {
		idx := strings.LastIndex(cur, "::")
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
		files := rustModuleFiles(rc, cur)
		if len(files) == 0 {
			continue
		}
		prefix := modScope + "::"
		for _, fpath := range files {
			pf := rc.LookupFile(fpath)
			if pf == nil {
				continue
			}
			for _, fn := range pf.Functions {
				if strings.HasPrefix(fn.QName, prefix) {
					return fpath, true
				}
			}
			for _, cls := range pf.Classes {
				if strings.HasPrefix(cls.QName, prefix) {
					return fpath, true
				}
			}
			for _, v := range pf.Variables {
				if strings.HasPrefix(v.QName, prefix) {
					return fpath, true
				}
			}
		}
		break
	}
	return "", false
}

func rustModuleFiles(rc *resolver.ResolutionContext, modScope string) []string {
	if rc == nil || modScope == "" {
		return nil
	}
	if rc.NameIndex != nil {
		if files := rc.NameIndex.FilesForPackage(modScope); len(files) > 0 {
			return files
		}
	}
	if len(rc.Files) > 0 {
		var out []string
		for _, pf := range rc.Files {
			if pf != nil && pf.Package == modScope {
				out = append(out, pf.Path)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func isRustRelativeImport(p string) bool {
	return p == "crate" || strings.HasPrefix(p, "crate::") ||
		p == "self" || strings.HasPrefix(p, "self::") ||
		p == "super" || strings.HasPrefix(p, "super::") ||
		strings.HasPrefix(p, "./")
}

func isRustExternalPath(recv string, b *rustBindings) bool {
	top := strings.SplitN(recv, "::", 2)[0]
	switch top {
	case "std", "core", "alloc", "proc_macro", "test":
		return true
	}
	if b != nil {
		if mb, ok := b.Modules[top]; ok && mb.IsExternal {
			return true
		}
	}
	return false
}

func isRustExternalPathOrBinding(
	recv string,
	b *rustBindings,
	localClassByName map[string]parser.ParsedClass,
	localFnByQName map[string]parser.ParsedFunction,
	modScope string,
) bool {
	if isRustExternalPath(recv, b) {
		return true
	}
	top := strings.SplitN(recv, "::", 2)[0]
	if top == "" || top == "crate" || top == "self" || top == "super" {
		return false
	}
	if localClassByName != nil {
		if _, isLocal := localClassByName[top]; isLocal {
			return false
		}
	}
	if localFnByQName != nil && modScope != "" {
		if _, isLocalFn := localFnByQName[modScope+"::"+top]; isLocalFn {
			return false
		}
	}
	if b != nil {
		if sbs := b.Symbols[top]; len(sbs) > 0 {
			allExt := true
			for _, sb := range sbs {
				if !sb.IsExternal {
					allExt = false
					break
				}
			}
			if allExt {
				return true
			}
		}
	}
	return false
}

func isRustScopedPathCandidate(recv string, b *rustBindings) bool {
	if recv == "crate" || recv == "self" || recv == "super" || strings.Contains(recv, "::") || isUpperStart(recv) || hasRustModuleAlias(b, recv) {
		return true
	}
	// Primitive / std module namespaces imported or used directly (`slice::from_raw_parts`, `cmp::min`, `u8::...`).
	switch recv {
	case "slice", "cmp", "mem", "ptr", "io", "fmt", "str", "u8", "u16", "u32", "u64", "u128", "usize",
		"i8", "i16", "i32", "i64", "i128", "isize", "f32", "f64", "bool", "char", "[u8]":
		return true
	}
	return false
}

func isRustPreludeFunction(name string) bool {
	switch name {
	case "drop", "Ok", "Err", "Some", "None":
		return true
	}
	return false
}

func isRustStdTraitName(name string) bool {
	base := stripRustWrapperType(name)
	if idx := strings.LastIndex(base, "::"); idx >= 0 {
		base = base[idx+2:]
	}
	switch base {
	case "From", "Into", "TryFrom", "TryInto", "PartialEq", "Eq", "PartialOrd", "Ord",
		"Clone", "Copy", "Debug", "Display", "Default", "Drop", "Hash", "Deref", "DerefMut",
		"AsRef", "AsMut", "Borrow", "BorrowMut", "Iterator", "IntoIterator", "FromIterator",
		"Extend", "Index", "IndexMut", "Write", "Read", "Seek", "BufRead", "Send", "Sync", "Unpin",
		"RangeBounds", "Fn", "FnMut", "FnOnce":
		return true
	}
	return false
}

func isRustExternalType(name string, b *rustBindings) bool {
	if isRustRawPointerType(name) {
		return true
	}
	s := strings.TrimSpace(name)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return true
	}
	clean := stripRustWrapperType(s)
	if clean == "" {
		return false
	}
	if strings.HasPrefix(clean, "[") && strings.HasSuffix(clean, "]") {
		return true
	}
	if isRustExternalPath(clean, b) {
		return true
	}
	if b != nil {
		if sbs := b.Symbols[clean]; len(sbs) > 0 {
			allExt := true
			for _, sb := range sbs {
				if !sb.IsExternal {
					allExt = false
					break
				}
			}
			if allExt {
				return true
			}
		}
	}
	switch clean {
	case "bool", "char", "str",
		"i8", "i16", "i32", "i64", "i128", "isize",
		"u8", "u16", "u32", "u64", "u128", "usize",
		"f32", "f64",
		"Vec", "String", "Option", "Result", "Box", "Rc", "Arc",
		"VecDeque", "HashMap", "HashSet", "BTreeMap", "BTreeSet",
		"Cow", "ManuallyDrop", "MaybeUninit", "NonNull",
		"AtomicPtr", "AtomicUsize", "AtomicBool", "AtomicU8", "AtomicU16", "AtomicU32", "AtomicU64", "AtomicIsize",
		"Ordering", "IoSlice", "IoSliceMut", "Cursor", "Layout", "System", "Barrier",
		"Mutex", "RwLock", "RefCell", "Cell", "Pin", "PhantomData", "Instant", "Duration",
		"Path", "PathBuf", "OsStr", "OsString", "Bencher", "Default", "DebugStruct", "Formatter",
		"Iterator", "JoinHandle", "Thread", "Range", "RangeInclusive",
		"slice", "cmp", "mem", "ptr", "io", "fmt", "thread", "test", "loom":
		return true
	}
	return false
}

func isRustRawPointerType(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "*mut ") || strings.HasPrefix(s, "*const ")
}

func normalizeRustRawPointerType(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "*mut ") {
		return "*mut " + stripRustWrapperType(strings.TrimPrefix(s, "*mut "))
	}
	if strings.HasPrefix(s, "*const ") {
		return "*const " + stripRustWrapperType(strings.TrimPrefix(s, "*const "))
	}
	return s
}

func stripRustRawPointerPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	for strings.HasPrefix(s, "*mut ") || strings.HasPrefix(s, "*const ") {
		if strings.HasPrefix(s, "*mut ") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "*mut "))
		} else {
			s = strings.TrimSpace(strings.TrimPrefix(s, "*const "))
		}
	}
	return s
}

func isRustRawPointerMethod(name string) bool {
	switch name {
	case "cast", "add", "sub", "offset", "offset_from", "wrapping_add", "wrapping_sub",
		"wrapping_offset", "is_null", "as_ref", "as_mut", "read", "write", "write_bytes",
		"copy_to", "copy_from", "copy_to_nonoverlapping", "copy_from_nonoverlapping",
		"addr", "with_addr", "map_addr", "align_offset", "drop_in_place":
		return true
	}
	return false
}

func isRustRangeOrStrLiteralExpr(recv string) bool {
	s := strings.TrimSpace(recv)
	for strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && len(s) >= 2 {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if strings.HasPrefix(s, "\"") && strings.HasSuffix(s, "\"") {
		return true
	}
	if strings.Contains(s, "..") && !strings.Contains(s, "[") && !strings.Contains(s, "::") {
		return true
	}
	return false
}

func isRustByteSliceOrArrayLiteralExpr(recv string) bool {
	s := strings.TrimSpace(recv)
	for strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && len(s) >= 2 {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "&mut "))
	s = strings.TrimSpace(strings.TrimPrefix(s, "&"))
	if strings.HasPrefix(s, "b\"") {
		return true
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return true
	}
	return false
}

func hasRustModuleAlias(b *rustBindings, recv string) bool {
	if b == nil {
		return false
	}
	top := strings.SplitN(recv, "::", 2)[0]
	_, ok := b.Modules[top]
	return ok
}

func stripRustWrapperType(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		prev := s
		// Strip references & lifetimes: `&'a mut Foo` / `&mut Foo` / `&Foo`
		for strings.HasPrefix(s, "&") {
			s = strings.TrimSpace(s[1:])
			if strings.HasPrefix(s, "'") {
				if sp := strings.IndexByte(s, ' '); sp > 0 {
					s = strings.TrimSpace(s[sp+1:])
				}
			}
			if strings.HasPrefix(s, "mut ") {
				s = strings.TrimSpace(strings.TrimPrefix(s, "mut "))
			}
		}
		// Unwrap smart-pointer / Result / Option / ManuallyDrop wrappers.
		for _, wrap := range []string{"Box<", "Arc<", "Rc<", "RefCell<", "Mutex<", "Option<", "Result<", "ManuallyDrop<"} {
			if strings.HasPrefix(s, wrap) && strings.HasSuffix(s, ">") {
				inner := s[len(wrap) : len(s)-1]
				if wrap == "Result<" {
					if comma := topLevelCommaIndex(inner); comma > 0 {
						inner = inner[:comma]
					}
				}
				s = strings.TrimSpace(inner)
			}
		}
		s = strings.TrimSpace(strings.TrimPrefix(s, "dyn "))
		s = strings.TrimSpace(strings.TrimPrefix(s, "impl "))
		if s == prev {
			break
		}
	}
	if !strings.HasPrefix(s, "[") {
		if idx := strings.IndexByte(s, '<'); idx > 0 {
			s = s[:idx]
		}
	} else if idx := strings.IndexByte(s, '<'); idx > 0 {
		// Strip generic/lifetime parameters inside slice `[IoSlice<'_>]` -> `[IoSlice]`.
		var b strings.Builder
		depth := 0
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '<':
				depth++
			case '>':
				if depth > 0 {
					depth--
				}
			default:
				if depth == 0 {
					b.WriteByte(s[i])
				}
			}
		}
		s = b.String()
	}
	s = strings.TrimSpace(s)
	// Normalize fixed-size arrays `[u8; 10]` to slice `[u8]`.
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		if semi := strings.IndexByte(s, ';'); semi > 1 {
			elem := strings.TrimSpace(s[1:semi])
			if elem != "" {
				s = "[" + elem + "]"
			}
		}
	}
	return s
}

func rustImplTraitOf(n graph.Node) string {
	for _, dec := range n.Decorators {
		if strings.HasPrefix(dec, "rust:impl_trait:") {
			return strings.TrimPrefix(dec, "rust:impl_trait:")
		}
	}
	return ""
}

func isRustCfgLoomOnly(n graph.Node) bool {
	for _, dec := range n.Decorators {
		if strings.Contains(dec, "loom") && !strings.Contains(dec, "not(") {
			return true
		}
	}
	return false
}

func isRustTraitInScope(traitName string, b *rustBindings, modScope string) bool {
	if traitName == "" || b == nil {
		return true
	}
	if _, ok := b.Symbols[traitName]; ok {
		return true
	}
	for _, wmod := range b.Wildcards {
		if wmod == modScope {
			return true
		}
	}
	return false
}

func pickRustFunctionMatch(nodes []graph.Node, qualTrait string, b *rustBindings, callerQName string, isLoomCaller bool) (graph.Node, bool, string) {
	var funcs []graph.Node
	for _, n := range nodes {
		if n.Kind == graph.KindFunction {
			funcs = append(funcs, n)
		}
	}
	if len(funcs) == 0 {
		return graph.Node{}, false, ""
	}
	if qualTrait != "" {
		var qualFiltered []graph.Node
		for _, n := range funcs {
			if rustImplTraitOf(n) == qualTrait {
				qualFiltered = append(qualFiltered, n)
			}
		}
		if len(qualFiltered) > 0 {
			funcs = qualFiltered
		}
	}
	if !isLoomCaller {
		var nonLoom []graph.Node
		for _, n := range funcs {
			if !isRustCfgLoomOnly(n) {
				nonLoom = append(nonLoom, n)
			}
		}
		if len(nonLoom) > 0 {
			funcs = nonLoom
		}
	}
	if len(funcs) == 1 {
		return funcs[0], true, rustImplTraitOf(funcs[0])
	}

	// If callerQName is set, prefer methods in closest enclosing/same module scope.
	if callerQName != "" {
		var sameScope []graph.Node
		for _, n := range funcs {
			if strings.HasPrefix(callerQName, PackageScopePrefix(n.QName)) {
				sameScope = append(sameScope, n)
			}
		}
		if len(sameScope) == 1 {
			return sameScope[0], true, rustImplTraitOf(sameScope[0])
		}
		if len(sameScope) > 1 {
			funcs = sameScope
		}
	}

	// If all candidates share the same QName and trait (e.g. `#[cfg]` variants or multiple `impl From<T> for Bytes`
	// or multiple `impl Extend<T> for BytesMut`), pick the first deterministically.
	firstQName := funcs[0].QName
	firstTrait := rustImplTraitOf(funcs[0])
	sameTraitAndQName := true
	for _, n := range funcs[1:] {
		if n.QName != firstQName || rustImplTraitOf(n) != firstTrait {
			sameTraitAndQName = false
			break
		}
	}
	if sameTraitAndQName {
		return funcs[0], true, firstTrait
	}

	// If multiple traits exist (e.g. `From<Bytes>` in bytes.rs vs `From<&[u8]>` in bytes_mut.rs),
	// check if all share the exact same trait name (`From`, `Extend`, `PartialEq`)!
	sameTraitOnly := firstTrait != ""
	for _, n := range funcs[1:] {
		if rustImplTraitOf(n) != firstTrait {
			sameTraitOnly = false
			break
		}
	}
	if sameTraitOnly {
		return funcs[0], true, firstTrait
	}

	// Disambiguate different traits by checking which trait is imported in `b`.
	if b != nil {
		var inScope []graph.Node
		for _, n := range funcs {
			tr := rustImplTraitOf(n)
			if tr == "" || isRustTraitInScope(tr, b, PackageScopePrefix(n.QName)) {
				inScope = append(inScope, n)
			}
		}
		if len(inScope) == 1 {
			return inScope[0], true, rustImplTraitOf(inScope[0])
		}
	}

	return graph.Node{}, false, ""
}

func collectRustImplementedTraits(rc *resolver.ResolutionContext, modScope, typeName string) []string {
	if rc == nil || rc.View == nil || typeName == "" {
		return nil
	}
	var traits []string
	addTrait := func(tr string) {
		if tr == "" {
			return
		}
		for _, ex := range traits {
			if ex == tr {
				return
			}
		}
		traits = append(traits, tr)
	}
	if modScope != "" {
		for _, tn := range rc.View.GetByQName(modScope + "::" + typeName) {
			if pf := rc.LookupFile(tn.File); pf != nil {
				for _, pc := range pf.Classes {
					if pc.QName == tn.QName {
						for _, tr := range pc.Implements {
							addTrait(tr)
						}
					}
				}
			}
		}
	}
	for _, fn := range rc.View.GetByName("remaining") {
		if stripRustWrapperType(fn.Receiver) == typeName {
			addTrait(rustImplTraitOf(fn))
		}
	}
	for _, fn := range rc.View.GetByName("remaining_mut") {
		if stripRustWrapperType(fn.Receiver) == typeName {
			addTrait(rustImplTraitOf(fn))
		}
	}
	for _, fn := range rc.View.GetByName("chunk") {
		if stripRustWrapperType(fn.Receiver) == typeName {
			addTrait(rustImplTraitOf(fn))
		}
	}
	for _, fn := range rc.View.GetByName("chunk_mut") {
		if stripRustWrapperType(fn.Receiver) == typeName {
			addTrait(rustImplTraitOf(fn))
		}
	}
	// Also scan `ParsedClass.Implements` in any file referencing `typeName` when `modScope` differs.
	for _, n := range rc.View.GetByName(typeName) {
		if pf := rc.LookupFile(n.File); pf != nil {
			for _, pc := range pf.Classes {
				if pc.Name == typeName {
					for _, tr := range pc.Implements {
						addTrait(tr)
					}
				}
			}
		}
	}
	return traits
}

func resolveRustTraitDefaultMethod(rc *resolver.ResolutionContext, modScope, typeName, traitName, methodName string, b *rustBindings) (graph.Node, bool) {
	if rc == nil || rc.View == nil || traitName == "" || methodName == "" {
		return graph.Node{}, false
	}
	// 1. Direct lookup in modScope.
	if modScope != "" {
		if fn, ok, _ := pickRustFunctionMatch(rc.View.GetByQName(modScope+"::"+traitName+"::"+methodName), "", b, "", false); ok {
			return fn, true
		}
	}
	// 2. Resolve trait via bindings (`use bytes::Buf;`).
	if b != nil {
		for _, sb := range b.Symbols[traitName] {
			if sb.IsExternal {
				continue
			}
			if trNode, hitMod, ok := resolveRustSymbolOrReexport(rc, sb.TargetModule, sb.OrigName, make(map[string]struct{}), 0); ok && trNode.Kind == graph.KindInterface {
				if fn, okF, _ := pickRustFunctionMatch(rc.View.GetByQName(hitMod+"::"+trNode.Name+"::"+methodName), "", b, "", false); okF {
					return fn, true
				}
			}
		}
	}
	// 3. Unique trait node in the crate matching traitName (`KindInterface`) defining `methodName`.
	var traitNodes []graph.Node
	for _, n := range rc.View.GetByName(traitName) {
		if n.Kind == graph.KindInterface {
			traitNodes = append(traitNodes, n)
		}
	}
	if len(traitNodes) == 1 {
		if fn, ok, _ := pickRustFunctionMatch(rc.View.GetByQName(traitNodes[0].QName+"::"+methodName), "", b, "", false); ok {
			return fn, true
		}
	}
	return graph.Node{}, false
}

func findRustGenericParamBound(fn parser.ParsedFunction, paramType string) string {
	prefix := "rust:bound:" + paramType + ":"
	for _, dec := range fn.Decorators {
		if strings.HasPrefix(dec, prefix) {
			bound := strings.TrimPrefix(dec, prefix)
			if sep := strings.LastIndex(bound, "::"); sep >= 0 {
				bound = bound[sep+2:]
			}
			return bound
		}
	}
	return ""
}

func isRustExternalDerefTargetMethod(rc *resolver.ResolutionContext, modScope, typeName, methodName string, b *rustBindings) bool {
	if rc == nil || rc.View == nil || typeName == "" {
		return false
	}
	var derefTarget string
	checkDecorators := func(decs []string) {
		for _, d := range decs {
			if strings.HasPrefix(d, "rust:deref_target:") {
				derefTarget = strings.TrimPrefix(d, "rust:deref_target:")
				return
			}
		}
	}
	if modScope != "" {
		for _, n := range rc.View.GetByQName(modScope + "::" + typeName) {
			checkDecorators(n.Decorators)
		}
	}
	if derefTarget == "" {
		for _, n := range rc.View.GetByName(typeName) {
			if n.Kind == graph.KindStruct || n.Kind == graph.KindClass {
				checkDecorators(n.Decorators)
				if derefTarget != "" {
					break
				}
			}
		}
	}
	if derefTarget == "" {
		return false
	}
	if isRustExternalType(derefTarget, b) {
		// Verify it isn't a crate-defined method on derefTarget first.
		if _, _, ok := resolveRustTypeMethodWithContext(rc, modScope, derefTarget, methodName, b, "", "", nil); ok {
			return false
		}
		return true
	}
	return false
}

func resolveRustInitCallType(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	lv parser.ParsedLocalVar,
	bindings *rustBindings,
	modScope string,
	cargoInfo CargoInfo,
	localFnByQName map[string]parser.ParsedFunction,
	localClassByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (graph.Node, string, string, bool) {
	if lv.InitReceiver == "" {
		if fn, modPkg, ok := resolveRustUnqualifiedSymbol(rc, file, bindings, modScope, lv.ScopeQName, lv.InitCallee); ok {
			n, p, okRet := inferRustReturnOrType(rc, fn, modPkg, bindings, modScope, cargoInfo)
			return n, p, fn.ReturnType, okRet
		}
		if tNode, pkg, okStd := inferRustStdCallReturn(lv.InitReceiver, lv.InitCallee, "", nil); okStd {
			return tNode, pkg, tNode.Name, true
		}
		return graph.Node{}, "", "", false
	}

	if lv.InitReceiver == "self" || lv.InitReceiver == "Self" {
		if fn, inFn := localFnByQName[lv.ScopeQName]; inFn && fn.ReceiverType != "" {
			recvPkg := pkgOrDefault(PackageScopePrefix(strings.TrimSuffix(lv.ScopeQName, "::"+fn.Name)), modScope)
			if fnNode, _, ok := resolveRustTypeMethodWithContext(rc, recvPkg, fn.ReceiverType, lv.InitCallee, bindings, lv.ScopeQName, "", file); ok {
				n, p, okRet := inferRustReturnOrType(rc, fnNode, recvPkg, bindings, modScope, cargoInfo)
				return n, p, fnNode.ReturnType, okRet
			}
			if tNode, pkg, okStd := inferRustStdCallReturn(fn.ReceiverType, lv.InitCallee, "", nil); okStd {
				return tNode, pkg, tNode.Name, true
			}
		}
	}

	recvClean := stripRustWrapperType(lv.InitReceiver)
	if !strings.ContainsAny(lv.InitReceiver, ".()") {
		if fn, modPkg, ok := resolveRustAssociatedTargetWithContext(rc, bindings, modScope, lv.ScopeQName, recvClean, lv.InitCallee, cargoInfo, "", file); ok {
			n, p, okRet := inferRustReturnOrType(rc, fn, modPkg, bindings, modScope, cargoInfo)
			return n, p, fn.ReturnType, okRet
		}
	}

	if recvType, okRecv := resolveRustReceiverExprType(file, rc, lv.ScopeQName, lv.InitReceiver, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, types); okRecv {
		if lv.InitCallee == "unwrap" || lv.InitCallee == "expect" {
			unwrapped := stripRustWrapperType(recvType.Name)
			if clsNode, targetPkg, okCls := resolveRustSymbolType(rc, bindings, modScope, unwrapped, cargoInfo); okCls {
				return clsNode, targetPkg, unwrapped, true
			}
			if unwrapped != "" {
				return graph.Node{Name: unwrapped, QName: recvType.QName}, recvType.Package, unwrapped, true
			}
		}
		recvTypeName := stripRustWrapperType(recvType.Name)
		recvPkg := pkgOrDefault(recvType.Package, PackageScopePrefix(recvType.QName))
		if fnNode, _, okMeth := resolveRustTypeMethodWithContext(rc, pkgOrDefault(recvPkg, modScope), recvTypeName, lv.InitCallee, bindings, lv.ScopeQName, "", file); okMeth {
			n, p, okRet := inferRustReturnOrType(rc, fnNode, pkgOrDefault(recvPkg, modScope), bindings, modScope, cargoInfo)
			return n, p, fnNode.ReturnType, okRet
		}
		if fn, inFn := localFnByQName[lv.ScopeQName]; inFn && recvTypeName != "" {
			if bound := findRustGenericParamBound(fn, recvTypeName); bound != "" {
				if fnNode, _, okMeth := resolveRustTypeMethodWithContext(rc, modScope, bound, lv.InitCallee, bindings, lv.ScopeQName, "", file); okMeth {
					n, p, okRet := inferRustReturnOrType(rc, fnNode, modScope, bindings, modScope, cargoInfo)
					return n, p, fnNode.ReturnType, okRet
				}
			}
		}
		if tNode, pkg, okStd := inferRustStdCallReturn(recvTypeName, lv.InitCallee, recvType.ElementType, nil); okStd {
			return tNode, pkg, tNode.Name, true
		}
	}

	if tNode, pkg, okStd := inferRustStdCallReturn(recvClean, lv.InitCallee, "", nil); okStd {
		return tNode, pkg, tNode.Name, true
	}
	return graph.Node{}, "", "", false
}

func resolveRustReceiverExprType(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	callerQName, recv string,
	bindings *rustBindings,
	modScope string,
	cargoInfo CargoInfo,
	localFnByQName map[string]parser.ParsedFunction,
	localClassByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (resolver.TypeInfo, bool) {
	s := strings.TrimSpace(recv)
	if s == "" {
		return resolver.TypeInfo{}, false
	}
	// Macro receivers: `vec![...]`, `format!(...)`, `write!(...)`.
	if strings.HasPrefix(s, "vec!") {
		return resolver.TypeInfo{Name: "Vec", Package: "alloc::vec"}, true
	}
	if strings.HasPrefix(s, "format!") {
		return resolver.TypeInfo{Name: "String", Package: "alloc::string"}, true
	}
	if strings.HasPrefix(s, "write!") || strings.HasPrefix(s, "writeln!") {
		return resolver.TypeInfo{Name: "Result", Package: "core::fmt"}, true
	}
	if strings.HasPrefix(s, "unsafe {") {
		return resolver.TypeInfo{Name: "Option", Package: "core"}, true
	}
	// Strip outer parentheses, `&`, `&mut`, and track `*` dereferences.
	derefCount := 0
	for {
		prev := s
		for strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && isBalancedOuterParens(s) {
			s = strings.TrimSpace(s[1 : len(s)-1])
		}
		if strings.HasPrefix(s, "&mut ") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "&mut "))
		} else if strings.HasPrefix(s, "&") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "&"))
		} else if strings.HasPrefix(s, "*") {
			derefCount++
			s = strings.TrimSpace(strings.TrimPrefix(s, "*"))
		}
		if s == prev {
			break
		}
	}

	// Handle explicit cast `(x as &mut dyn BufMut)` or `(Box::new(Special) as Box<dyn BufMut>)`.
	if idx := topLevelAsIndex(s); idx > 0 {
		castTarget := stripRustWrapperType(s[idx+4:])
		if castTarget != "" {
			if clsNode, pkg, ok := resolveRustSymbolType(rc, bindings, modScope, castTarget, cargoInfo); ok {
				return resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg}, true
			}
			return resolver.TypeInfo{Name: castTarget, Package: modScope}, true
		}
	}

	// Direct lookup in scoped types map (after unwrapping `(&mut x)` / `(*x)`).
	if info, ok := resolver.LookupFlat(types, callerQName, s); ok {
		if derefCount > 0 && isRustRawPointerType(info.Name) {
			info.Name = stripRustRawPointerPrefix(info.Name)
		}
		return info, true
	}

	// If `(*expr)` was dereferenced, evaluate `expr` and unwrap raw pointer prefix.
	parts := splitReceiverChain(s)
	if len(parts) == 0 {
		return resolver.TypeInfo{}, false
	}

	var cur resolver.TypeInfo
	var ok bool
	startIdx := 1
	first := strings.TrimSpace(parts[0])
	firstNoIdx, hadIndex := stripTrailingRustIndex(first)

	if callName, isCall := stripCallSuffix(first); isCall {
		cur, ok = resolveRustSegmentCallType(file, rc, callerQName, callName, first, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, types)
	} else {
		cur, ok = resolveRustSegmentIdentType(file, rc, callerQName, firstNoIdx, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, types)
		if ok && hadIndex && !strings.HasSuffix(first, "[..]") {
			if cur.ElementType != "" {
				cur = resolver.TypeInfo{Name: stripRustWrapperType(cur.ElementType), Package: cur.Package}
			}
		} else if ok && strings.HasSuffix(first, "[..]") {
			cur = resolver.TypeInfo{Name: "[u8]", Package: "core::slice"}
		}
	}
	if !ok {
		enclosingCls := ""
		if fn, inFn := localFnByQName[callerQName]; inFn && fn.ReceiverType != "" {
			enclosingCls = modScope + "::" + fn.ReceiverType
		}
		if res, okC := LookupScopedReceiverType(rc, callerQName, enclosingCls, s, types, localClassByQName); okC {
			cur = res
			ok = true
			startIdx = len(parts)
		}
	}
	if !ok {
		return resolver.TypeInfo{}, false
	}

	for _, seg := range parts[startIdx:] {
		fieldOrCall := strings.TrimSpace(seg)
		if fieldOrCall == "" {
			return resolver.TypeInfo{}, false
		}
		cleanedSeg := strings.TrimRight(fieldOrCall, "?!")
		if cleanedSeg == "await" {
			continue
		}
		if methodName, isCall := stripCallSuffix(fieldOrCall); isCall {
			if methodName == "clone" || methodName == "as_ref" || methodName == "as_mut" {
				continue
			}
			if methodName == "unwrap" || methodName == "expect" || methodName == "unwrap_err" {
				inner := stripRustWrapperType(cur.Name)
				if inner != "" && inner != "Result" && inner != "Option" {
					cur.Name = inner
				} else {
					cur = resolver.TypeInfo{Name: "Option", Package: "core"}
				}
				continue
			}
			// Check turbofish on `.cast::<Shared>()`:
			if strings.HasPrefix(methodName, "cast") {
				if tf := extractRustTurbofishArg(fieldOrCall); tf != "" {
					cur = resolver.TypeInfo{Name: "*mut " + stripRustWrapperType(tf), Package: modScope}
					continue
				}
			}
			curTypeName := stripRustWrapperType(cur.Name)
			curPkg := pkgOrDefault(cur.Package, PackageScopePrefix(cur.QName))
			if fnNode, _, okM := resolveRustTypeMethodWithContext(rc, pkgOrDefault(curPkg, modScope), curTypeName, methodName, bindings, callerQName, "", file); okM {
				tNode, retPkg, okRet := inferRustReturnOrType(rc, fnNode, pkgOrDefault(curPkg, modScope), bindings, modScope, cargoInfo)
				if okRet && tNode.Name != "" {
					cur = resolver.TypeInfo{Name: tNode.Name, QName: tNode.QName, Package: retPkg}
					continue
				}
			}
			if fn, inFn := localFnByQName[callerQName]; inFn && curTypeName != "" {
				if bound := findRustGenericParamBound(fn, curTypeName); bound != "" {
					if fnNode, _, okM := resolveRustTypeMethodWithContext(rc, modScope, bound, methodName, bindings, callerQName, "", file); okM {
						tNode, retPkg, okRet := inferRustReturnOrType(rc, fnNode, modScope, bindings, modScope, cargoInfo)
						if okRet && tNode.Name != "" {
							cur = resolver.TypeInfo{Name: tNode.Name, QName: tNode.QName, Package: retPkg}
							continue
						}
					}
				}
			}
			if stdNode, stdPkg, okStd := inferRustStdCallReturn(curTypeName, methodName, cur.ElementType, nil); okStd {
				cur = resolver.TypeInfo{Name: stdNode.Name, Package: stdPkg}
				continue
			}
			return resolver.TypeInfo{}, false
		}

		// Field access segment (`self.ptr`, `self.a`, `self.inner`).
		fieldNoIdx, fHadIdx := stripTrailingRustIndex(fieldOrCall)
		next, okF := lookupRustFieldType(rc, cur, fieldNoIdx, modScope, localClassByQName, types)
		if !okF {
			return resolver.TypeInfo{}, false
		}
		if fHadIdx && strings.HasSuffix(fieldOrCall, "[..]") {
			next = resolver.TypeInfo{Name: "[u8]", Package: "core::slice"}
		}
		cur = next
	}

	if derefCount > 0 && isRustRawPointerType(cur.Name) {
		cur.Name = stripRustRawPointerPrefix(cur.Name)
	}
	return cur, true
}

func resolveRustSegmentIdentType(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	callerQName, ident string,
	bindings *rustBindings,
	modScope string,
	cargoInfo CargoInfo,
	localFnByQName map[string]parser.ParsedFunction,
	localClassByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (resolver.TypeInfo, bool) {
	if ident == "self" {
		if fn, inFn := localFnByQName[callerQName]; inFn && fn.ReceiverType != "" {
			pkg := pkgOrDefault(PackageScopePrefix(strings.TrimSuffix(callerQName, "::"+fn.Name)), modScope)
			return resolver.TypeInfo{Name: fn.ReceiverType, QName: pkg + "::" + fn.ReceiverType, Package: pkg}, true
		}
	}
	if info, ok := resolver.LookupFlat(types, callerQName, ident); ok {
		return info, true
	}
	if isRustByteSliceOrArrayLiteralExpr(ident) {
		return resolver.TypeInfo{Name: "[u8]", Package: "core::slice"}, true
	}
	for _, cls := range localClassByQName {
		if cls.Name == ident {
			return resolver.TypeInfo{Name: cls.Name, QName: cls.QName, Package: modScope}, true
		}
	}
	if bindings != nil {
		if tNode, hitMod, ok := resolveRustSymbolType(rc, bindings, modScope, ident, cargoInfo); ok {
			return resolver.TypeInfo{Name: tNode.Name, QName: tNode.QName, Package: hitMod}, true
		}
	}
	return resolver.TypeInfo{}, false
}

func resolveRustSegmentCallType(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	callerQName, callName, rawSeg string,
	bindings *rustBindings,
	modScope string,
	cargoInfo CargoInfo,
	localFnByQName map[string]parser.ParsedFunction,
	localClassByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (resolver.TypeInfo, bool) {
	if callName == "test::black_box" || callName == "black_box" ||
		callName == "ManuallyDrop::into_inner" || callName == "ManuallyDrop::new" ||
		callName == "Box::new" {
		if arg := extractSingleCallArg(rawSeg); arg != "" {
			if inner, ok := resolveRustReceiverExprType(file, rc, callerQName, arg, bindings, modScope, cargoInfo, localFnByQName, localClassByQName, types); ok {
				return inner, true
			}
		}
	}
	if idx := strings.LastIndex(callName, "::"); idx > 0 {
		recvPath := stripRustWrapperType(callName[:idx])
		fnName := callName[idx+2:]
		if fn, hitPkg, ok := resolveRustAssociatedTargetWithContext(rc, bindings, modScope, callerQName, recvPath, fnName, cargoInfo, "", file); ok {
			if tNode, retPkg, okRet := inferRustReturnOrType(rc, fn, hitPkg, bindings, modScope, cargoInfo); okRet && tNode.Name != "" {
				return resolver.TypeInfo{Name: tNode.Name, QName: tNode.QName, Package: retPkg}, true
			}
		}
		if stdNode, stdPkg, okStd := inferRustStdCallReturn(recvPath, fnName, "", nil); okStd {
			return resolver.TypeInfo{Name: stdNode.Name, Package: stdPkg}, true
		}
	} else {
		if fn, hitPkg, ok := resolveRustUnqualifiedSymbol(rc, file, bindings, modScope, callerQName, callName); ok {
			if tNode, retPkg, okRet := inferRustReturnOrType(rc, fn, hitPkg, bindings, modScope, cargoInfo); okRet && tNode.Name != "" {
				return resolver.TypeInfo{Name: tNode.Name, QName: tNode.QName, Package: retPkg}, true
			}
		}
	}
	return resolver.TypeInfo{}, false
}

func inferRustStdCallReturn(recvType, methodName, elemType string, _ []string) (graph.Node, string, bool) {
	cleanRecv := stripRustWrapperType(recvType)
	switch {
	case cleanRecv == "AtomicPtr" && methodName == "load":
		return graph.Node{Name: "*mut ()"}, "core::sync::atomic", true
	case cleanRecv == "AtomicUsize" && (methodName == "load" || methodName == "fetch_add" || methodName == "fetch_sub"):
		return graph.Node{Name: "usize"}, "core::sync::atomic", true
	case cleanRecv == "NonNull" && methodName == "as_ptr":
		return graph.Node{Name: "*mut u8"}, "core::ptr", true
	case cleanRecv == "NonNull" && methodName == "dangling":
		return graph.Node{Name: "NonNull"}, "core::ptr", true
	case cleanRecv == "NonNull" && methodName == "new":
		return graph.Node{Name: "Option<NonNull>"}, "core::ptr", true
	case cleanRecv == "Layout" && methodName == "from_size_align":
		return graph.Node{Name: "Result<Layout>"}, "core::alloc", true
	case cleanRecv == "Vec" && (methodName == "new" || methodName == "with_capacity" || methodName == "from" || methodName == "from_raw_parts" || methodName == "from_iter"):
		return graph.Node{Name: "Vec"}, "alloc::vec", true
	case cleanRecv == "String" && (methodName == "new" || methodName == "from" || methodName == "from_iter"):
		return graph.Node{Name: "String"}, "alloc::string", true
	case cleanRecv == "Cursor" && methodName == "new":
		return graph.Node{Name: "Cursor"}, "std::io", true
	case cleanRecv == "VecDeque" && methodName == "new":
		return graph.Node{Name: "VecDeque"}, "alloc::collections", true
	case cleanRecv == "slice" && (methodName == "from_raw_parts" || methodName == "from_raw_parts_mut"):
		return graph.Node{Name: "[u8]"}, "core::slice", true
	case cleanRecv == "ptr" && (methodName == "null_mut" || methodName == "null"):
		return graph.Node{Name: "*mut ()"}, "core::ptr", true
	case cleanRecv == "mem" && methodName == "size_of_val":
		return graph.Node{Name: "usize"}, "core::mem", true
	case cleanRecv == "[u8]" && methodName == "split_at":
		return graph.Node{Name: "(&[u8], &[u8])"}, "core::slice", true
	case methodName == "as_bytes" || methodName == "as_slice" || methodName == "as_slice_mut":
		return graph.Node{Name: "[u8]"}, "core::slice", true
	case methodName == "as_ptr" || methodName == "as_mut_ptr" || methodName == "cast":
		return graph.Node{Name: "*mut u8"}, "core::ptr", true
	case methodName == "to_vec":
		return graph.Node{Name: "Vec"}, "alloc::vec", true
	case methodName == "len" || methodName == "capacity" || methodName == "checked_add" || methodName == "checked_sub" ||
		methodName == "saturating_add" || methodName == "saturating_sub" || methodName == "wrapping_add" || methodName == "wrapping_sub" ||
		methodName == "leading_zeros" || methodName == "checked_shl" || methodName == "checked_shr":
		return graph.Node{Name: "usize"}, "core", true
	case methodName == "iter" || methodName == "iter_mut" || methodName == "map" || methodName == "zip" ||
		methodName == "enumerate" || methodName == "flat_map" || methodName == "copied" || methodName == "cloned" || methodName == "filter" ||
		methodName == "into_iter" || methodName == "get":
		return graph.Node{Name: "Iterator"}, "core::iter", true
	case methodName == "debug_struct" || methodName == "field":
		return graph.Node{Name: "DebugStruct"}, "core::fmt", true
	case methodName == "compare_exchange" || methodName == "read_line" || methodName == "write_all" || methodName == "join":
		return graph.Node{Name: "Result"}, "core::result", true
	case methodName == "unwrap_or" || methodName == "unwrap_or_else" || methodName == "is_ok" || methodName == "is_err" || methodName == "is_some" || methodName == "is_none":
		return graph.Node{Name: "usize"}, "core", true
	}
	return graph.Node{}, "", false
}

func lookupRustFieldType(
	rc *resolver.ResolutionContext,
	cur resolver.TypeInfo,
	fieldName, modScope string,
	localClassByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
) (resolver.TypeInfo, bool) {
	if cur.QName != "" {
		if info, ok := resolver.LookupFlat(types, cur.QName, fieldName); ok {
			return info, true
		}
		if cls, ok := localClassByQName[cur.QName]; ok {
			for _, f := range cls.Fields {
				if f.Name == fieldName && f.Type != "" {
					if isRustRawPointerType(f.Type) {
						return resolver.TypeInfo{Name: normalizeRustRawPointerType(f.Type), Package: modScope}, true
					}
					return resolver.TypeInfo{Name: stripRustWrapperType(f.Type), ElementType: resolver.ExtractContainerElementType(f.Type), Package: modScope}, true
				}
			}
		}
	}
	if rc != nil && rc.View != nil && cur.QName != "" {
		for _, n := range rc.View.GetByQName(cur.QName) {
			if pf := rc.LookupFile(n.File); pf != nil {
				pkg := pkgOrDefault(pf.Package, PackageScopePrefix(n.QName))
				for _, pc := range pf.Classes {
					if pc.QName != n.QName {
						continue
					}
					for _, f := range pc.Fields {
						if f.Name == fieldName && f.Type != "" {
							if isRustRawPointerType(f.Type) {
								return resolver.TypeInfo{Name: normalizeRustRawPointerType(f.Type), Package: pkg}, true
							}
							return resolver.TypeInfo{Name: stripRustWrapperType(f.Type), ElementType: resolver.ExtractContainerElementType(f.Type), Package: pkg}, true
						}
					}
				}
			}
		}
	}
	return resolver.TypeInfo{}, false
}

func isBalancedOuterParens(s string) bool {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return false
	}
	depth := 0
	for i := 0; i < len(s)-1; i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return false
			}
		}
	}
	return depth == 1
}

func topLevelAsIndex(s string) int {
	depth := 0
	for i := 0; i+4 <= len(s); i++ {
		switch s[i] {
		case '(', '[', '<', '{':
			depth++
		case ')', ']', '>', '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && strings.HasPrefix(s[i:], " as ") {
				return i
			}
		}
	}
	return -1
}

func stripTrailingRustIndex(seg string) (string, bool) {
	s := strings.TrimSpace(seg)
	if !strings.HasSuffix(s, "]") {
		return s, false
	}
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case ']':
			depth++
		case '[':
			depth--
			if depth == 0 {
				base := strings.TrimSpace(s[:i])
				if base == "" {
					return s, false
				}
				return base, true
			}
		}
	}
	return s, false
}

func extractRustTurbofishArg(seg string) string {
	idx := strings.Index(seg, "::<")
	if idx < 0 {
		return ""
	}
	rest := seg[idx+3:]
	depth := 1
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				return strings.TrimSpace(rest[:i])
			}
		}
	}
	return ""
}

func extractSingleCallArg(seg string) string {
	open := strings.IndexByte(seg, '(')
	close := strings.LastIndexByte(seg, ')')
	if open < 0 || close <= open+1 {
		return ""
	}
	inner := strings.TrimSpace(seg[open+1 : close])
	if topLevelCommaIndex(inner) >= 0 {
		return ""
	}
	return inner
}

func topLevelCommaIndex(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<', '(', '[', '{':
			depth++
		case '>', ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func makeRustResolvedCall(callerUID graph.UID, call parser.ParsedCall, target graph.Node, tier graph.ResolutionTier, methodDesc, pkgScope string) *resolver.ResolvedCall {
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

// ResolveLinks resolves Rust trait super-bounds (INHERITS), `impl Trait for Struct`
// relationships (IMPLEMENTS), and attribute/decorator references (DECORATED_BY).
func (r *RustResolver) ResolveLinks(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext, imports []resolver.ResolvedImport) ([]resolver.ResolvedLink, error) {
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

	modScope := rustModuleScope(file)
	cargoInfo, _ := ParseCargoTOML(rc.RepoRoot)
	bindings := buildRustBindings(file, imports, rc, cargoInfo)

	var links []resolver.ResolvedLink
	for _, cls := range file.Classes {
		srcUID := ResolveClassOrSymbolUID(rc, cls.EffectiveKind(), cls.QName)
		for _, base := range cls.Bases {
			if targetNode, hitPkg, ok := resolveRustSymbolType(rc, bindings, modScope, base, cargoInfo); ok {
				tier := resolver.TierQualifiedImport
				if hitPkg == modScope {
					tier = resolver.TierLocal
				}
				links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, graph.EdgeInherits, tier, cls.StartLine, "trait bound: "+base))
			}
		}
		for _, trait := range cls.Implements {
			if targetNode, hitPkg, ok := resolveRustSymbolType(rc, bindings, modScope, trait, cargoInfo); ok {
				tier := resolver.TierQualifiedImport
				if hitPkg == modScope {
					tier = resolver.TierLocal
				}
				links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, graph.EdgeImplements, tier, cls.StartLine, "impl trait: "+trait))
			}
		}
		for _, dec := range cls.Decorators {
			if sym := NormalizeDecoratorTarget(dec); sym != "" {
				if targetNode, hitPkg, ok := resolveRustUnqualifiedSymbol(rc, file, bindings, modScope, cls.QName, sym); ok {
					tier := resolver.TierQualifiedImport
					if hitPkg == modScope {
						tier = resolver.TierLocal
					}
					links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, graph.EdgeDecoratedBy, tier, cls.StartLine, "attribute: "+dec))
				}
			}
		}
	}

	// Capture `impl Trait for RemoteStruct` defined in a file separate from RemoteStruct's definition.
	for _, fn := range file.Functions {
		if fn.ReceiverType == "" {
			continue
		}
		for _, dec := range fn.Decorators {
			if !strings.HasPrefix(dec, "rust:impl_trait:") {
				continue
			}
			traitName := strings.TrimPrefix(dec, "rust:impl_trait:")
			if structNode, _, okStruct := resolveRustSymbolType(rc, bindings, modScope, fn.ReceiverType, cargoInfo); okStruct {
				if traitNode, hitPkg, okTrait := resolveRustSymbolType(rc, bindings, modScope, traitName, cargoInfo); okTrait {
					tier := resolver.TierQualifiedImport
					if hitPkg == modScope {
						tier = resolver.TierLocal
					}
					links = append(links, MakeResolvedLink(structNode.UID, structNode.QName, traitNode, graph.EdgeImplements, tier, fn.StartLine, "impl "+traitName+" for "+structNode.Name))
				}
			}
		}
	}

	return DedupeResolvedLinks(links), nil
}

// ResolveReferences resolves non-call Rust symbol references (type uses, struct/enum
// field accesses, struct literal fields, and static/const references).
func (r *RustResolver) ResolveReferences(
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
