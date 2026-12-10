package lang

import (
	"context"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/parser"
	"github.com/roshankumar0036singh/gographctx/internal/resolver"
)

// TSConfig holds TypeScript compilerOptions module-resolution settings parsed
// from tsconfig.json (baseUrl, path alias mappings, and customConditions).
type TSConfig struct {
	BaseURL          string              // cleaned slash path relative to repoRoot
	Paths            map[string][]string // pattern (e.g. "@/*") -> replacement targets
	CustomConditions []string            // compilerOptions.customConditions (e.g. "@zod/source")
}

// PackageJSON holds subset fields from package.json needed for Node/ESM resolution.
type PackageJSON struct {
	Name       string
	Main       string
	Module     string
	Types      string
	Exports    map[string]string // export subpath (e.g. ".", "./utils") -> target relative file
	rawExports map[string]json.RawMessage
}

// ParseTSConfig reads and parses tsconfig.json inside repoRoot, supporting JSONC
// line/block comments, trailing commas, and one level of relative "extends".
func ParseTSConfig(repoRoot string) (TSConfig, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return TSConfig{Paths: map[string][]string{}}, nil
	}
	return parseTSConfigFile(filepath.Join(repoRoot, "tsconfig.json"), repoRoot, 0)
}

func parseTSConfigFile(cfgPath, repoRoot string, depth int) (TSConfig, error) {
	out := TSConfig{Paths: make(map[string][]string)}
	if depth > 4 {
		return out, nil
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}

	cleaned := stripJSONCommentsAndTrailingCommas(raw)
	var doc struct {
		Extends         string `json:"extends"`
		CompilerOptions struct {
			BaseURL          string              `json:"baseUrl"`
			Paths            map[string][]string `json:"paths"`
			CustomConditions []string            `json:"customConditions"`
		} `json:"compilerOptions"`
	}
	if err := json.Unmarshal(cleaned, &doc); err != nil {
		return out, err
	}

	if doc.Extends != "" && (strings.HasPrefix(doc.Extends, "./") || strings.HasPrefix(doc.Extends, "../")) {
		parentPath := filepath.Join(filepath.Dir(cfgPath), doc.Extends)
		if filepath.Ext(parentPath) == "" {
			parentPath += ".json"
		}
		if baseCfg, err := parseTSConfigFile(parentPath, repoRoot, depth+1); err == nil {
			out.BaseURL = baseCfg.BaseURL
			for k, v := range baseCfg.Paths {
				out.Paths[k] = append([]string(nil), v...)
			}
			out.CustomConditions = append(out.CustomConditions, baseCfg.CustomConditions...)
		}
	}

	if doc.CompilerOptions.BaseURL != "" {
		cfgDirRel, err := filepath.Rel(repoRoot, filepath.Dir(cfgPath))
		if err != nil {
			cfgDirRel = "."
		}
		joined := path.Clean(path.Join(filepath.ToSlash(cfgDirRel), filepath.ToSlash(doc.CompilerOptions.BaseURL)))
		out.BaseURL = strings.TrimPrefix(joined, "./")
		if out.BaseURL == "." {
			out.BaseURL = ""
		}
	}
	for k, targets := range doc.CompilerOptions.Paths {
		out.Paths[k] = append([]string(nil), targets...)
	}
	if len(doc.CompilerOptions.CustomConditions) > 0 {
		out.CustomConditions = append([]string(nil), doc.CompilerOptions.CustomConditions...)
	}
	return out, nil
}

// ParsePackageJSON reads and parses a package.json file into PackageJSON.
func ParsePackageJSON(pkgPath string) (PackageJSON, error) {
	out := PackageJSON{
		Exports:    make(map[string]string),
		rawExports: make(map[string]json.RawMessage),
	}
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return out, err
	}
	var doc struct {
		Name    string          `json:"name"`
		Main    string          `json:"main"`
		Module  string          `json:"module"`
		Types   string          `json:"types"`
		Exports json.RawMessage `json:"exports"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return out, err
	}
	out.Name = doc.Name
	out.Main = strings.TrimSpace(doc.Main)
	out.Module = strings.TrimSpace(doc.Module)
	out.Types = strings.TrimSpace(doc.Types)
	parsePackageExports(doc.Exports, out.Exports, out.rawExports)
	return out, nil
}

func parsePackageExports(raw json.RawMessage, out map[string]string, rawOut map[string]json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		out["."] = s
		if rawOut != nil {
			rawOut["."] = raw
		}
		return
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return
	}
	// Conditional map at top level: {"import": "./esm/index.js", "default": "./index.js"}
	if target := pickExportTarget(obj, nil); target != "" {
		out["."] = target
		if rawOut != nil {
			rawOut["."] = raw
		}
	}
	for k, val := range obj {
		if !strings.HasPrefix(k, ".") {
			continue
		}
		if rawOut != nil {
			rawOut[k] = val
		}
		var strVal string
		if json.Unmarshal(val, &strVal) == nil && strVal != "" {
			out[k] = strVal
			continue
		}
		var sub map[string]json.RawMessage
		if json.Unmarshal(val, &sub) == nil {
			if t := pickExportTarget(sub, nil); t != "" {
				out[k] = t
			}
		}
	}
}

func pickExportTarget(obj map[string]json.RawMessage, customConditions []string) string {
	order := make([]string, 0, len(customConditions)+6)
	order = append(order, customConditions...)
	order = append(order, "import", "module", "types", "default", "require", "node")
	for _, key := range order {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) == nil {
			if t := pickExportTarget(nested, customConditions); t != "" {
				return t
			}
		}
	}
	return ""
}

func pickExportTargetFromRaw(raw json.RawMessage, customConditions []string) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		return pickExportTarget(obj, customConditions)
	}
	return ""
}

type tsWorkspacePkg struct {
	DirRel string
	Pkg    PackageJSON
}

type tsRepoMeta struct {
	tsMTime    int64
	pkgMTime   int64
	cfg        TSConfig
	workspaces map[string]tsWorkspacePkg
	pkgJSONs   sync.Map // pkgJSONPath -> PackageJSON
	statCache  sync.Map // slashPath -> bool
}

var tsRepoCache sync.Map // repoRoot -> *tsRepoMeta

func fileStamp(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return -1
	}
	return st.ModTime().UnixNano() ^ st.Size()
}

func getTSRepoMeta(repoRoot string) *tsRepoMeta {
	if strings.TrimSpace(repoRoot) == "" {
		return &tsRepoMeta{cfg: TSConfig{Paths: map[string][]string{}}}
	}
	tsStamp := fileStamp(filepath.Join(repoRoot, "tsconfig.json"))
	pkgStamp := fileStamp(filepath.Join(repoRoot, "package.json"))
	if cached, ok := tsRepoCache.Load(repoRoot); ok {
		m := cached.(*tsRepoMeta)
		if m.tsMTime == tsStamp && m.pkgMTime == pkgStamp {
			return m
		}
	}
	cfg, _ := ParseTSConfig(repoRoot)
	ws := loadTSWorkspaces(repoRoot)
	m := &tsRepoMeta{
		tsMTime:    tsStamp,
		pkgMTime:   pkgStamp,
		cfg:        cfg,
		workspaces: ws,
	}
	tsRepoCache.Store(repoRoot, m)
	return m
}

func (m *tsRepoMeta) loadPkgJSON(pkgPath string) (PackageJSON, bool) {
	if m == nil {
		pkg, err := ParsePackageJSON(pkgPath)
		return pkg, err == nil
	}
	if v, ok := m.pkgJSONs.Load(pkgPath); ok {
		pj := v.(PackageJSON)
		return pj, pj.Name != "" || pj.Main != "" || pj.Module != "" || pj.Types != "" || len(pj.Exports) > 0
	}
	pkg, err := ParsePackageJSON(pkgPath)
	if err != nil {
		m.pkgJSONs.Store(pkgPath, PackageJSON{})
		return PackageJSON{}, false
	}
	m.pkgJSONs.Store(pkgPath, pkg)
	return pkg, true
}

func loadTSWorkspaces(repoRoot string) map[string]tsWorkspacePkg {
	out := make(map[string]tsWorkspacePkg)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "package.json"))
	if err != nil {
		return out
	}
	var doc struct {
		Workspaces json.RawMessage `json:"workspaces"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.Workspaces) == 0 {
		return out
	}
	var patterns []string
	if json.Unmarshal(doc.Workspaces, &patterns) != nil {
		var obj struct {
			Packages []string `json:"packages"`
		}
		if json.Unmarshal(doc.Workspaces, &obj) == nil {
			patterns = obj.Packages
		}
	}
	for _, pat := range patterns {
		pat = strings.TrimSpace(strings.TrimPrefix(pat, "./"))
		if pat == "" || strings.HasPrefix(pat, "!") {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(repoRoot, filepath.FromSlash(pat)))
		if err != nil {
			continue
		}
		for _, dir := range matches {
			pkgPath := filepath.Join(dir, "package.json")
			pkg, err := ParsePackageJSON(pkgPath)
			if err != nil || pkg.Name == "" {
				continue
			}
			rel, err := filepath.Rel(repoRoot, dir)
			if err != nil {
				continue
			}
			relSlash := strings.TrimPrefix(path.Clean(filepath.ToSlash(rel)), "./")
			out[pkg.Name] = tsWorkspacePkg{DirRel: relSlash, Pkg: pkg}
		}
	}
	return out
}

// TypeScriptResolver implements LanguageResolver for TypeScript, TSX, and
// JavaScript modules using tsconfig path aliases, Node/ESM module resolution,
// barrel re-exports, class method resolution, and JSX component resolution.
type TypeScriptResolver struct {
	language string
}

// NewTypeScriptResolver returns a LanguageResolver for TypeScript ("typescript").
func NewTypeScriptResolver() *TypeScriptResolver {
	return &TypeScriptResolver{language: "typescript"}
}

// NewTSXResolver returns a LanguageResolver for TSX ("tsx").
func NewTSXResolver() *TypeScriptResolver {
	return &TypeScriptResolver{language: "tsx"}
}

// NewJavaScriptResolver returns a LanguageResolver for JavaScript ("javascript").
func NewJavaScriptResolver() *TypeScriptResolver {
	return &TypeScriptResolver{language: "javascript"}
}

// Language returns the resolver's canonical language identifier.
func (r *TypeScriptResolver) Language() string {
	return r.language
}

// ResolveImports resolves relative ESM, tsconfig alias/baseUrl, barrel index,
// and node_modules / external package imports.
func (r *TypeScriptResolver) ResolveImports(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext) ([]resolver.ResolvedImport, error) {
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

	meta := getTSRepoMeta(rc.RepoRoot)
	tsCfg := meta.cfg
	fileDir := path.Dir(normalizeTSPath(file.Path))
	if fileDir == "." {
		fileDir = ""
	}

	out := make([]resolver.ResolvedImport, 0, len(file.Imports))
	for _, imp := range file.Imports {
		ri := resolver.ResolvedImport{
			SourceFile:    file.Path,
			ImportPath:    imp.Path,
			Alias:         imp.Alias,
			ImportedNames: append([]string(nil), imp.Names...),
			Line:          imp.Line,
			IsWildcard:    imp.IsWildcard,
			IsTypeOnly:    imp.IsTypeOnly,
			IsRelative:    imp.IsRelative || isTSRelativeSpecifier(imp.Path),
		}
		if ri.Alias == "" && len(imp.Names) == 1 {
			ri.Alias = imp.Names[0]
		}

		resFile, resScope, isNodeMod, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, fileDir, imp.Path)
		if found {
			ri.TargetFile = resFile
			ri.TargetPackage = resScope
			ri.IsExternal = isNodeMod
		} else {
			ri.IsExternal = !ri.IsRelative
		}

		out = append(out, ri)
	}

	return out, nil
}

// InferTypes builds scoped TypeScript/JavaScript types for local variables,
// parameters, class properties, imported constructors, and async/factory returns.
func (r *TypeScriptResolver) InferTypes(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext) (map[string]resolver.TypeInfo, error) {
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
	bindings := buildTSBindings(file, imports, rc)
	modScope := tsModuleScope(file)

	// Enrich parameter types from imported classes/interfaces.
	for _, fn := range file.Functions {
		for _, p := range fn.Params {
			if p.Name == "" || p.Type == "" {
				continue
			}
			base := resolver.StripTypeDecorations(p.Type)
			if clsNode, pkg, found := resolveTSSymbolType(rc, bindings, modScope, base); found {
				tm.Set(fn.QName, p.Name, resolver.TypeInfo{
					Name:       clsNode.Name,
					QName:      clsNode.QName,
					Package:    pkg,
					Origin:     resolver.OriginParameter,
					Confidence: 0.96,
					Line:       fn.StartLine,
				})
			}
		}
	}

	// Enrich LocalVars constructed from imported classes, namespace constructors (`new ns.Client()`),
	// or cross-module factory functions, and propagate callback parameter types.
	fileBindingsCache := map[string]*tsBindings{file.Path: bindings}
	localClassesByName := make(map[string]parser.ParsedClass, len(file.Classes))
	localClassesByQName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassesByName[cls.Name] = cls
		localClassesByQName[cls.QName] = cls
	}

	resolvedLV := make([]bool, len(file.LocalVars))
	for pass := 0; pass < 2; pass++ {
		flatTypes := tm.ToFlatMap()
		setFlat := func(scope, name string, info resolver.TypeInfo) {
			tm.Set(scope, name, info)
			key := name
			if scope != "" {
				key = scope + "::" + name
			}
			flatTypes[key] = info
		}
		for lvIdx, lv := range file.LocalVars {
			if resolvedLV[lvIdx] {
				continue
			}
			if strings.HasSuffix(lv.ScopeQName, "::<export>") {
				resolvedLV[lvIdx] = true
				continue
			}
			if strings.HasSuffix(lv.ScopeQName, "::<cb>") {
				if cbInfo, ok := inferTSCallbackArgParamType(rc, file, lv, flatTypes, modScope, bindings, localClassesByName, localClassesByQName, fileBindingsCache); ok {
					realScope := strings.TrimSuffix(lv.ScopeQName, "::<cb>")
					setFlat(realScope, lv.Name, cbInfo)
					resolvedLV[lvIdx] = true
				}
				continue
			}
			if strings.HasSuffix(lv.ScopeQName, "::<retcb>") {
				if cbInfo, ok := inferTSReturnCallbackParamType(rc, file, lv, modScope, bindings, fileBindingsCache); ok {
					realScope := strings.TrimSuffix(lv.ScopeQName, "::<retcb>")
					setFlat(realScope, lv.Name, cbInfo)
					resolvedLV[lvIdx] = true
				}
				continue
			}
			if lv.ExplicitType != "" {
				if prev, ok := tm.Lookup(lv.ScopeQName, lv.Name); ok {
					if isTSArrayTypeExpr(lv.ExplicitType) {
						prev.Name = "Array"
						prev.QName = ""
						setFlat(lv.ScopeQName, lv.Name, prev)
					} else {
						base := stripTSPromiseWrapper(resolver.StripTypeDecorations(prev.Name))
						if clsNode, pkg, found := resolveTSSymbolType(rc, bindings, modScope, base); found {
							prev.Name = clsNode.Name
							prev.QName = clsNode.QName
							prev.Package = pkg
							setFlat(lv.ScopeQName, lv.Name, prev)
						}
					}
				}
				resolvedLV[lvIdx] = true
				continue
			}
			if lv.InitCallee == "" && lv.InitAlias == "" {
				resolvedLV[lvIdx] = true
				continue
			}

			var inferred resolver.TypeInfo
			var hasInferred bool

			switch {
			case lv.InitCallee != "":
				var target graph.Node
				var modPkg string
				var foundTarget bool
				var recvInfo resolver.TypeInfo
				var hasRecvInfo bool

				if lv.InitReceiver == "" {
					target, modPkg, foundTarget = resolveTSDirectBindingTarget(rc, bindings, modScope, lv.InitCallee)
				} else if targetNode, hitMod, _, okNS := resolveTSStaticOrNamespaceTarget(rc, file, lv.ScopeQName, bindings, modScope, lv.InitReceiver, lv.InitCallee, flatTypes, fileBindingsCache); okNS && !targetNode.UID.IsZero() {
					target = targetNode
					modPkg = hitMod
					foundTarget = true
				} else if rInfo, ok := lookupTSReceiverType(rc, file, lv.ScopeQName, "", lv.InitReceiver, flatTypes, localClassesByName, localClassesByQName, bindings, modScope, fileBindingsCache); ok {
					recvInfo = rInfo
					hasRecvInfo = true
					recvPkg := pkgOrDefault(recvInfo.Package, modScope)
					recvBindings := bindings
					if recvPkg != "" && recvPkg != modScope {
						if rpf := lookupTSFileByPathOrPkg(rc, recvPkg, ""); rpf != nil {
							recvBindings = resolveTSBindingsForFile(rc, rpf, fileBindingsCache)
						}
					}
					if n, _, okMeth := resolveTSMethodOnHierarchyWithCache(rc, recvPkg, resolver.StripTypeDecorations(recvInfo.Name), lv.InitCallee, localClassesByName, recvBindings, modScope, fileBindingsCache); okMeth {
						target = n
						modPkg = PackageScopePrefix(n.QName)
						foundTarget = true
					}
				}

				if foundTarget {
					if hasRecvInfo && strings.TrimSpace(target.ReturnType) == "this" && lv.DestructuredProp == "" {
						inferred = resolver.TypeInfo{
							Name:       recvInfo.Name,
							QName:      recvInfo.QName,
							Package:    recvInfo.Package,
							Origin:     resolver.OriginReturnType,
							Confidence: 0.90,
							Line:       lv.Line,
						}
						hasInferred = true
					} else if lv.DestructuredProp != "" && strings.HasPrefix(strings.TrimSpace(target.ReturnType), "{") {
						if dInfo, okD := resolveTSInlineObjectPropType(rc, target, modPkg, lv.DestructuredProp, lv.Line, bindings, fileBindingsCache); okD {
							inferred = dInfo
							hasInferred = true
						}
					} else if isTSArrayTypeExpr(target.ReturnType) && lv.DestructuredProp == "" {
						inferred = resolver.TypeInfo{Name: "Array", Origin: resolver.OriginReturnType, Confidence: 0.90, Line: lv.Line}
						hasInferred = true
					} else if clsNode, pkg, okType := inferTSTargetReturnOrClassWithCache(rc, target, modPkg, bindings, modScope, fileBindingsCache); okType {
						if lv.DestructuredProp != "" {
							inferred, hasInferred = resolveTSDestructuredMemberType(rc, clsNode, pkg, lv.DestructuredProp, lv.Line, bindings, modScope)
						} else {
							origin := resolver.OriginReturnType
							conf := float32(0.90)
							if lv.IsConstructor {
								origin = resolver.OriginConstructor
								conf = 0.95
							}
							inferred = resolver.TypeInfo{
								Name:       clsNode.Name,
								QName:      clsNode.QName,
								Package:    pkg,
								Origin:     origin,
								Confidence: conf,
								Line:       lv.Line,
							}
							hasInferred = true
						}
					}
				} else if extTag := detectTSExternalInit(rc, lv, bindings, tm); extTag != "" {
					inferred = resolver.TypeInfo{
						Name:       "external:" + extTag,
						Origin:     resolver.OriginReturnType,
						Confidence: 0.90,
						Line:       lv.Line,
					}
					hasInferred = true
				}

			case lv.InitAlias != "":
				var aliasCallableQName string
				var aliasExtPath string
				if lv.DestructuredProp == "" {
					if dot := strings.LastIndexByte(lv.InitAlias, '.'); dot > 0 && dot < len(lv.InitAlias)-1 {
						recvPart, symName := lv.InitAlias[:dot], lv.InitAlias[dot+1:]
						if symTarget, _, extPath, okNS := resolveTSStaticOrNamespaceTarget(rc, file, lv.ScopeQName, bindings, modScope, recvPart, symName, flatTypes, fileBindingsCache); okNS {
							if extPath != "" {
								aliasExtPath = extPath
							} else if !symTarget.UID.IsZero() && symTarget.Kind == graph.KindFunction {
								aliasCallableQName = symTarget.QName
							}
						}
					}
				}
				if aliasExtPath != "" {
					inferred = resolver.TypeInfo{Name: "external:" + aliasExtPath, Origin: resolver.OriginReturnType, Confidence: 0.90, Line: lv.Line}
					hasInferred = true
				} else if rhsInfo, ok := lookupTSReceiverType(rc, file, lv.ScopeQName, "", lv.InitAlias, flatTypes, localClassesByName, localClassesByQName, bindings, modScope, fileBindingsCache); ok && rhsInfo.Name != "" {
					if lv.DestructuredProp != "" {
						rhsNode := graph.Node{Name: rhsInfo.Name, QName: rhsInfo.QName}
						inferred, hasInferred = resolveTSDestructuredMemberType(rc, rhsNode, pkgOrDefault(rhsInfo.Package, modScope), lv.DestructuredProp, lv.Line, bindings, modScope)
					} else {
						inferred = rhsInfo
						if aliasCallableQName != "" && inferred.CallableQName == "" {
							inferred.CallableQName = aliasCallableQName
						}
						inferred.Line = lv.Line
						hasInferred = true
					}
				} else if lv.InitAlias == "this" {
					inferred = resolver.TypeInfo{Name: "self:this", Origin: resolver.OriginReturnType, Confidence: 0.95, Line: lv.Line}
					hasInferred = true
				} else if nb, ok := bindings.Namespaces[lv.InitAlias]; ok {
					if nb.IsExternal {
						inferred = resolver.TypeInfo{Name: "external:" + nb.ImportPath, Origin: resolver.OriginReturnType, Confidence: 0.90, Line: lv.Line}
						hasInferred = true
					} else if nb.TargetPackage != "" {
						inferred = resolver.TypeInfo{Name: "mod:" + nb.TargetPackage, Package: nb.TargetPackage, Origin: resolver.OriginReturnType, Confidence: 0.90, Line: lv.Line}
						hasInferred = true
					}
				} else if dot := strings.LastIndexByte(lv.InitAlias, '.'); dot > 0 && dot < len(lv.InitAlias)-1 {
					recvPart, symName := lv.InitAlias[:dot], lv.InitAlias[dot+1:]
					if symTarget, symModPkg, extPath, okNS := resolveTSStaticOrNamespaceTarget(rc, file, lv.ScopeQName, bindings, modScope, recvPart, symName, flatTypes, fileBindingsCache); okNS {
						if extPath != "" {
							inferred = resolver.TypeInfo{Name: "external:" + extPath, Origin: resolver.OriginReturnType, Confidence: 0.90, Line: lv.Line}
							hasInferred = true
						} else if !symTarget.UID.IsZero() {
							inferred = resolver.TypeInfo{Name: symTarget.Name, QName: symTarget.QName, CallableQName: symTarget.QName, Package: symModPkg, Origin: resolver.OriginCallable, Confidence: 0.90, Line: lv.Line}
							hasInferred = true
						}
					}
				} else if fnTarget, fnModPkg, okFn := resolveTSDirectBindingTarget(rc, bindings, modScope, lv.InitAlias); okFn && fnTarget.Kind == graph.KindFunction {
					inferred = resolver.TypeInfo{
						Name:          fnTarget.Name,
						QName:         fnTarget.QName,
						CallableQName: fnTarget.QName,
						Package:       pkgOrDefault(PackageScopePrefix(fnTarget.QName), fnModPkg),
						Origin:        resolver.OriginCallable,
						Confidence:    0.90,
						Line:          lv.Line,
					}
					hasInferred = true
				}
			}

			if hasInferred {
				setFlat(lv.ScopeQName, lv.Name, inferred)
				promoteTSFieldIfThis(tm, lv, inferred)
				resolvedLV[lvIdx] = true
			}
		}
	}

	return tm.ToFlatMap(), nil
}

func resolveTSDestructuredMemberType(
	rc *resolver.ResolutionContext,
	clsNode graph.Node,
	pkg, propName string,
	line uint32,
	bindings *tsBindings,
	modScope string,
) (resolver.TypeInfo, bool) {
	if clsNode.Name == "" || propName == "" {
		return resolver.TypeInfo{}, false
	}
	targetPkg := pkgOrDefault(pkg, pkgOrDefault(PackageScopePrefix(clsNode.QName), modScope))
	if m, _, okMeth := resolveTSMethodOnHierarchy(rc, targetPkg, clsNode.Name, propName, nil, bindings, modScope); okMeth {
		return resolver.TypeInfo{
			Name:          m.Name,
			QName:         m.QName,
			CallableQName: m.QName,
			Package:       pkgOrDefault(PackageScopePrefix(m.QName), targetPkg),
			Origin:        resolver.OriginCallable,
			Confidence:    0.90,
			Line:          line,
		}, true
	}
	if rc != nil && rc.View != nil && clsNode.QName != "" {
		for _, n := range rc.View.GetByQName(clsNode.QName + "::" + propName) {
			if ft := resolver.StripTypeDecorations(n.Type); ft != "" {
				if fieldCls, fieldPkg, okCls := resolveTSSymbolType(rc, bindings, targetPkg, ft); okCls {
					return resolver.TypeInfo{
						Name:       fieldCls.Name,
						QName:      fieldCls.QName,
						Package:    fieldPkg,
						Origin:     resolver.OriginField,
						Confidence: 0.90,
						Line:       line,
					}, true
				}
				return resolver.TypeInfo{Name: ft, Package: targetPkg, Origin: resolver.OriginField, Confidence: 0.85, Line: line}, true
			}
		}
	}
	return resolver.TypeInfo{}, false
}

// ResolveCalls resolves local, this/super, imported/barrel/alias, namespace,
// class instance method, and JSX component calls into Tier 1-8 outcomes.
func (r *TypeScriptResolver) ResolveCalls(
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

	modScope := tsModuleScope(file)
	bindings := buildTSBindings(file, imports, rc)

	localClassesByName := make(map[string]parser.ParsedClass, len(file.Classes))
	localClassesByQName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassesByName[cls.Name] = cls
		localClassesByQName[cls.QName] = cls
	}

	var resolved []resolver.ResolvedCall
	var unresolved []resolver.UnresolvedCall
	fileBindingsCache := map[string]*tsBindings{file.Path: bindings}

	for _, call := range file.Calls {
		callerUID := ResolveCallerUIDForFile(rc, file, call.CallerQName, call.Line)
		res, unres := r.resolveOneCall(file, rc, callerUID, call, modScope, bindings, localClassesByName, localClassesByQName, types, fileBindingsCache)
		if res != nil {
			resolved = append(resolved, *res)
		}
		if unres != nil {
			unresolved = append(unresolved, *unres)
		}
	}

	return resolved, unresolved, nil
}

func (r *TypeScriptResolver) resolveOneCall(
	file *parser.ParsedFile,
	rc *resolver.ResolutionContext,
	callerUID graph.UID,
	call parser.ParsedCall,
	modScope string,
	bindings *tsBindings,
	localClassesByName map[string]parser.ParsedClass,
	localClassesByQName map[string]parser.ParsedClass,
	types map[string]resolver.TypeInfo,
	fileBindingsCache map[string]*tsBindings,
) (*resolver.ResolvedCall, *resolver.UnresolvedCall) {
	enclosingClass := FindEnclosingClass(call.CallerQName, localClassesByQName, rc)

	// 1. Direct / unqualified call: fn(), new Foo(), <Component />
	if !call.IsMethodCall || call.ReceiverName == "" {
		// Same-file function or component.
		if !call.IsConstructor {
			if target, ok := FindSameFileFuncUID(rc, file, call.CallerQName, call.CalleeName, ""); ok {
				return makeTSResolvedCall(callerUID, call, target, resolver.TierLocal, "local definition: "+target.QName, modScope), nil
			}
		}

		// Local callable variable alias (`const fn = helper; fn()`).
		if !call.IsConstructor {
			if target, ok := ResolveCallableAlias(rc, call.CallerQName, call.CalleeName, types); ok {
				return makeTSResolvedCall(callerUID, call, target, resolver.TierLocal, "local callable alias: "+target.QName, modScope), nil
			}
			if modScope != "" {
				if target, ok := ResolveCallableAlias(rc, modScope+"::<module>", call.CalleeName, types); ok {
					return makeTSResolvedCall(callerUID, call, target, resolver.TierLocal, "module callable alias: "+target.QName, modScope), nil
				}
			}
		}
		if extInfo, ok := LookupScopedReceiverType(rc, call.CallerQName, enclosingClass.QName, call.CalleeName, types, localClassesByQName); ok && IsBuiltinOrExternalReceiver("typescript", extInfo.Name) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", extInfo.Name, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "external JS/TS callable alias: " + extInfo.Name,
			}
		}
		if modScope != "" {
			if extInfo, ok := resolver.LookupFlat(types, modScope+"::<module>", call.CalleeName); ok && IsBuiltinOrExternalReceiver("typescript", extInfo.Name) {
				return nil, &resolver.UnresolvedCall{
					CallerUID:   callerUID,
					CallerQName: call.CallerQName,
					File:        file.Path,
					Line:        call.Line,
					Column:      uint16(call.Col),
					CalleeExpr:  call.CalleeName,
					LookupKey:   resolver.BuildLookupKey("", extInfo.Name, call.CalleeName),
					Status:      graph.CallStatusExternal,
					Tier:        resolver.TierUnresolved,
					Reason:      "external JS/TS module callable alias: " + extInfo.Name,
				}
			}
		}

		// Same-file class instantiation (`new Foo()`) or class component (`<Foo />`).
		if cls, ok := localClassesByName[call.CalleeName]; ok {
			if target, okCtor := resolveTSConstructorOrClass(rc, modScope, cls.Name, localClassesByName, bindings, modScope); okCtor {
				return makeTSResolvedCall(callerUID, call, target, resolver.TierLocal, "local class target: "+target.QName, modScope), nil
			}
		}

		// Imported symbol (`import { fn } from ...`, `import Svc from ...`, barrel re-exports, CommonJS).
		if targets, extOnly, hitPkg := resolveTSSymbolCallTargets(rc, bindings, call.CalleeName); len(targets) > 0 {
			if len(targets) == 1 {
				return makeTSResolvedCall(callerUID, call, targets[0], resolver.TierQualifiedImport, "imported symbol: "+targets[0].QName, hitPkg), nil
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
				Reason:      "multiple candidate TS/JS import targets",
			}
		} else if extOnly {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", hitPkg, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "external JS/TS package import",
			}
		}

		// Common JS/TS builtins & module globals (`require`, `fetch`, `Promise`, `parseInt`, etc.).
		if isJSBuiltin(call.CalleeName) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", "globals", call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "JS/TS builtin or global: " + call.CalleeName,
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
			Reason:      "unresolved JS/TS call",
		}
	}

	// 2. Qualified / method / member JSX call: recv.callee(...) / <UI.Panel />
	recv := strings.TrimSpace(call.ReceiverName)

	// Tier 1: `this.method()`, `super.method()`, or `self.method()` (where `const self = this`).
	isSelfAlias := false
	if recv != "this" && recv != "super" {
		if info, ok := LookupScopedReceiverType(rc, call.CallerQName, enclosingClass.QName, recv, types, localClassesByQName); ok && info.Name == "self:this" {
			isSelfAlias = true
		}
	}
	if recv == "this" || recv == "super" || isSelfAlias {
		if enclosingClass.Name != "" {
			clsPkg := pkgOrDefault(PackageScopePrefix(enclosingClass.QName), modScope)
			if recv == "super" {
				if target, viaBase, ok := resolveTSSuperMethod(rc, clsPkg, enclosingClass, call.CalleeName, localClassesByName, bindings, modScope); ok {
					return makeTSResolvedCall(callerUID, call, target, resolver.TierSelf, "super via "+viaBase+": "+call.CalleeName, clsPkg), nil
				}
			} else if target, viaBase, ok := resolveTSMethodOnHierarchy(rc, clsPkg, enclosingClass.Name, call.CalleeName, localClassesByName, bindings, modScope); ok {
				desc := "this." + call.CalleeName
				if viaBase != "" {
					desc = "this inherited from " + viaBase + ": " + call.CalleeName
				}
				return makeTSResolvedCall(callerUID, call, target, resolver.TierSelf, desc, clsPkg), nil
			}
		} else if recv == "this" || isSelfAlias {
			if target, ok := FindSameFileFuncUID(rc, file, call.CallerQName, call.CalleeName, ""); ok {
				return makeTSResolvedCall(callerUID, call, target, resolver.TierSelf, "this."+call.CalleeName, modScope), nil
			}
			// If this module inherits from an external Node prototype (e.g. http.ServerResponse.prototype or EventEmitter),
			// standard Node methods like this.end / this.on are external calls rather than unresolved.
			if isJSNodeProtoMethod(call.CalleeName) && hasExternalProtoInherit(file, bindings) {
				return nil, &resolver.UnresolvedCall{
					CallerUID:   callerUID,
					CallerQName: call.CallerQName,
					File:        file.Path,
					Line:        call.Line,
					Column:      uint16(call.Col),
					CalleeExpr:  recv + "." + call.CalleeName,
					LookupKey:   resolver.BuildLookupKey("this", modScope, call.CalleeName),
					Status:      graph.CallStatusExternal,
					Tier:        resolver.TierUnresolved,
					Reason:      "external prototype method on this: " + call.CalleeName,
				}
			}
		}
	}

	// Tier 3: Namespace / exported namespace / static class / imported var chain (`z.string()`, `z.coerce.string()`, `util.assertEqual()`, `ZodType.init()`).
	// Check lexical local bindings first so local variables shadowing a namespace import resolve accurately.
	if target, hitMod, extPath, okNS := resolveTSStaticOrNamespaceTarget(rc, file, call.CallerQName, bindings, modScope, recv, call.CalleeName, types, fileBindingsCache); okNS {
		if extPath != "" {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  recv + "." + call.CalleeName,
				LookupKey:   resolver.BuildLookupKey("", extPath, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "external package namespace call: " + extPath,
			}
		}
		if !target.UID.IsZero() {
			return makeTSResolvedCall(callerUID, call, target, resolver.TierQualifiedImport, "namespace/static call: "+target.QName, hitMod), nil
		}
	}

	// Tier 4: Receiver type inferred (`this.repo.save()`, `z.string().min()`, `schema.parse()`, `d.write()`).
	if recvType, ok := lookupTSReceiverType(rc, file, call.CallerQName, enclosingClass.QName, recv, types, localClassesByName, localClassesByQName, bindings, modScope, fileBindingsCache); ok {
		if strings.HasPrefix(recvType.Name, "mod:") {
			modTarget := strings.TrimPrefix(recvType.Name, "mod:")
			if target, hitMod, okSym := resolveTSSymbolOrReexport(rc, modTarget, "", call.CalleeName, make(map[string]struct{}), 0); okSym {
				return makeTSResolvedCall(callerUID, call, target, resolver.TierReceiverType, "module-object receiver: "+modTarget+"."+call.CalleeName, hitMod), nil
			}
		}
		typeName := stripTSPromiseWrapper(resolver.StripTypeDecorations(recvType.Name))
		if strings.HasPrefix(recvType.Name, "external:") || IsBuiltinOrExternalReceiver("typescript", typeName) || isTSBuiltinType(typeName) {
			return nil, &resolver.UnresolvedCall{
				CallerUID:   callerUID,
				CallerQName: call.CallerQName,
				File:        file.Path,
				Line:        call.Line,
				Column:      uint16(call.Col),
				CalleeExpr:  recv + "." + call.CalleeName,
				LookupKey:   resolver.BuildLookupKey(typeName, recvType.Package, call.CalleeName),
				Status:      graph.CallStatusExternal,
				Tier:        resolver.TierUnresolved,
				Reason:      "method on builtin/external JS/TS type " + typeName,
			}
		}
		targetPkg := recvType.Package
		if targetPkg == "" && recvType.QName != "" {
			targetPkg = PackageScopePrefix(recvType.QName)
		}
		if targetPkg == "" {
			if _, boundPkg, found := resolveTSSymbolType(rc, bindings, modScope, typeName); found {
				targetPkg = boundPkg
			} else {
				targetPkg = modScope
			}
		}

		if target, viaBase, found := resolveTSMethodOnHierarchyWithCache(rc, targetPkg, typeName, call.CalleeName, localClassesByName, bindings, modScope, fileBindingsCache); found {
			desc := "receiver type inferred: " + typeName + "." + call.CalleeName
			if viaBase != "" {
				desc = "receiver type inherited via " + viaBase + ": " + call.CalleeName
			}
			return makeTSResolvedCall(callerUID, call, target, resolver.TierReceiverType, desc, targetPkg), nil
		}

		if IsBuiltinOrExternalReceiver("typescript", recv) {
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
				Reason:      "method on builtin/external JS/TS type " + typeName,
			}
		}

		if rc.View != nil && typeName != "" && targetPkg == "" {
			if target, unique, cands := FilterUniqueFunctionMatches(rc.View.GetByName(call.CalleeName), false, func(n graph.Node) bool {
				return resolver.StripTypeDecorations(n.Receiver) == typeName && IsArityCompatible(n, call.ArgumentCount, false)
			}); unique {
				return makeTSResolvedCall(callerUID, call, target, resolver.TierReceiverType, "receiver class fallback: "+typeName+"."+call.CalleeName, targetPkg), nil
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
					Reason:      "multiple candidate TS/JS methods on " + typeName,
				}
			}
		}
	}

	if extPkg, okExt := isTSExternalCallChain(recv, bindings); okExt {
		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  recv + "." + call.CalleeName,
			LookupKey:   resolver.BuildLookupKey(recv, extPkg, call.CalleeName),
			Status:      graph.CallStatusExternal,
			Tier:        resolver.TierUnresolved,
			Reason:      "chained call on external package symbol: " + extPkg,
		}
	}

	if isJSBuiltinReceiver(recv) || (isJSStdProtoMethod(call.CalleeName) && !hasRepoMethodNamed(rc.View, file.Path, call.CalleeName)) {
		return nil, &resolver.UnresolvedCall{
			CallerUID:   callerUID,
			CallerQName: call.CallerQName,
			File:        file.Path,
			Line:        call.Line,
			Column:      uint16(call.Col),
			CalleeExpr:  recv + "." + call.CalleeName,
			LookupKey:   resolver.BuildLookupKey(recv, "globals", call.CalleeName),
			Status:      graph.CallStatusExternal,
			Tier:        resolver.TierUnresolved,
			Reason:      "JS/TS runtime global call: " + recv + "." + call.CalleeName,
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
		Reason:      "unresolved JS/TS member call",
	}
}

type tsSymbolBinding struct {
	TargetPackage string
	TargetFile    string
	ImportPath    string
	OrigName      string
	IsExternal    bool
}

type tsNamespaceBinding struct {
	TargetPackage string
	TargetFile    string
	ImportPath    string
	IsExternal    bool
}

type tsBindings struct {
	Symbols    map[string][]tsSymbolBinding
	Namespaces map[string]tsNamespaceBinding
}

func buildTSBindings(file *parser.ParsedFile, resolved []resolver.ResolvedImport, rc *resolver.ResolutionContext) *tsBindings {
	b := &tsBindings{
		Symbols:    make(map[string][]tsSymbolBinding),
		Namespaces: make(map[string]tsNamespaceBinding),
	}
	for i, imp := range file.Imports {
		if imp.Exported {
			// Re-exports (`export { ... } from`) do not create local scope bindings in the barrel file itself.
			continue
		}
		var targetPkg, targetFile string
		var isExt bool
		if i < len(resolved) {
			targetPkg = resolved[i].TargetPackage
			targetFile = resolved[i].TargetFile
			isExt = resolved[i].IsExternal
		} else {
			isExt = !imp.IsRelative && !isTSRelativeSpecifier(imp.Path)
		}

		if imp.IsWildcard && imp.Alias != "" {
			b.Namespaces[imp.Alias] = tsNamespaceBinding{
				TargetPackage: targetPkg,
				TargetFile:    targetFile,
				ImportPath:    imp.Path,
				IsExternal:    isExt,
			}
			continue
		}

		// CommonJS whole-module import (`const mod = require("./mod")`): Alias set, Names empty.
		if len(imp.Names) == 0 && imp.Alias != "" {
			b.Namespaces[imp.Alias] = tsNamespaceBinding{
				TargetPackage: targetPkg,
				TargetFile:    targetFile,
				ImportPath:    imp.Path,
				IsExternal:    isExt,
			}
			b.Symbols[imp.Alias] = append(b.Symbols[imp.Alias], tsSymbolBinding{
				TargetPackage: targetPkg,
				TargetFile:    targetFile,
				ImportPath:    imp.Path,
				OrigName:      "default",
				IsExternal:    isExt,
			})
			continue
		}

		for _, orig := range imp.Names {
			if orig == "" {
				continue
			}
			localName := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				localName = imp.Alias
			}
			b.Symbols[localName] = append(b.Symbols[localName], tsSymbolBinding{
				TargetPackage: targetPkg,
				TargetFile:    targetFile,
				ImportPath:    imp.Path,
				OrigName:      orig,
				IsExternal:    isExt,
			})
		}
	}
	_ = rc
	return b
}

func resolveTSSymbolCallTargets(rc *resolver.ResolutionContext, b *tsBindings, callee string) (targets []graph.Node, extOnly bool, hitPkg string) {
	if b == nil {
		return nil, false, ""
	}
	var anyExt bool
	seen := make(map[graph.UID]struct{})

	for _, sb := range b.Symbols[callee] {
		if sb.IsExternal {
			anyExt = true
			if hitPkg == "" {
				hitPkg = sb.ImportPath
			}
			continue
		}
		if n, mod, ok := resolveTSSymbolOrReexport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); ok {
			if _, dup := seen[n.UID]; !dup {
				seen[n.UID] = struct{}{}
				targets = append(targets, n)
			}
			if hitPkg == "" {
				hitPkg = mod
			}
		}
	}

	return targets, len(targets) == 0 && anyExt, hitPkg
}

func resolveTSSymbolOrReexport(rc *resolver.ResolutionContext, targetPkg, targetFile, sym string, visited map[string]struct{}, depth int) (graph.Node, string, bool) {
	if rc == nil || (targetPkg == "" && targetFile == "") || sym == "" || depth > 12 {
		return graph.Node{}, "", false
	}
	if targetPkg == "" && targetFile != "" {
		targetPkg = stripTSExt(normalizeTSPath(targetFile))
	}
	vKey := targetPkg + "::" + sym
	if _, seen := visited[vKey]; seen {
		return graph.Node{}, "", false
	}
	visited[vKey] = struct{}{}

	if sym == "default" {
		if n, ok := resolveTSDefaultExport(rc, targetPkg, targetFile); ok {
			return n, targetPkg, true
		}
	}

	if rc.View != nil && targetPkg != "" {
		qname := targetPkg + "::" + sym
		if fn, ok, _ := FilterUniqueFunctionMatches(rc.View.GetByQName(qname), false, nil); ok {
			return fn, targetPkg, true
		}
		var varNode, ifaceNode graph.Node
		for _, n := range rc.View.GetByQName(qname) {
			switch n.Kind {
			case graph.KindClass:
				if ctor, _, okCtor := resolveTSMethodOnHierarchy(rc, targetPkg, n.Name, "constructor", nil, nil, targetPkg); okCtor {
					return ctor, targetPkg, true
				}
				return n, targetPkg, true
			case graph.KindVariable:
				if varNode.UID.IsZero() {
					varNode = n
				}
			case graph.KindInterface:
				if ifaceNode.UID.IsZero() {
					ifaceNode = n
				}
			}
		}
		if !varNode.UID.IsZero() {
			if varNode.Type != "" {
				return varNode, targetPkg, true
			}
			if pf := lookupTSFileByPathOrPkg(rc, targetPkg, targetFile); pf != nil {
				modScope := targetPkg + "::<module>"
				for _, lv := range pf.LocalVars {
					if lv.ScopeQName == modScope && lv.Name == sym && lv.InitAlias != "" {
						if dot := strings.LastIndexByte(lv.InitAlias, '.'); dot > 0 && dot < len(lv.InitAlias)-1 {
							clsPart, methPart := lv.InitAlias[:dot], lv.InitAlias[dot+1:]
							if m, _, okM := resolveTSMethodOnHierarchy(rc, targetPkg, clsPart, methPart, nil, nil, targetPkg); okM {
								return m, PackageScopePrefix(m.QName), true
							}
						} else if n, hitPkg, ok := resolveTSSymbolOrReexport(rc, targetPkg, pf.Path, lv.InitAlias, visited, depth+1); ok {
							return n, hitPkg, true
						}
					}
				}
			}
			return varNode, targetPkg, true
		}
		if !ifaceNode.UID.IsZero() {
			return ifaceNode, targetPkg, true
		}
	}

	// Follow barrel re-exports in targetFile (`export { a as b } from ...`, `export * from ...`).
	pf := lookupTSFileByPathOrPkg(rc, targetPkg, targetFile)
	if pf == nil {
		return graph.Node{}, "", false
	}

	// Check local export aliases (`export { stringType as string }`) and module aliases (`const stringType = ZodString.create`).
	exportScope := targetPkg + "::<export>"
	modScope := targetPkg + "::<module>"
	for _, lv := range pf.LocalVars {
		if (lv.ScopeQName == exportScope || lv.ScopeQName == modScope) && lv.Name == sym && lv.InitAlias != "" {
			if dot := strings.LastIndexByte(lv.InitAlias, '.'); dot > 0 && dot < len(lv.InitAlias)-1 {
				clsPart, methPart := lv.InitAlias[:dot], lv.InitAlias[dot+1:]
				if m, _, okM := resolveTSMethodOnHierarchy(rc, targetPkg, clsPart, methPart, nil, nil, targetPkg); okM {
					return m, PackageScopePrefix(m.QName), true
				}
			} else if n, hitPkg, ok := resolveTSSymbolOrReexport(rc, targetPkg, pf.Path, lv.InitAlias, visited, depth+1); ok {
				return n, hitPkg, true
			}
		}
	}

	meta := getTSRepoMeta(rc.RepoRoot)
	tsCfg := meta.cfg
	pfDir := path.Dir(normalizeTSPath(pf.Path))
	if pfDir == "." {
		pfDir = ""
	}

	for _, imp := range pf.Imports {
		if !imp.Exported {
			continue
		}
		if imp.IsWildcard {
			if imp.Alias != "" {
				// `export * as ns from ...` exports a namespace object named imp.Alias, not its members at top level.
				continue
			}
			nextFile, nextPkg, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
			if found && !isExt {
				if n, hitPkg, ok := resolveTSSymbolOrReexport(rc, nextPkg, nextFile, sym, visited, depth+1); ok {
					return n, hitPkg, true
				}
			}
			continue
		}
		for _, orig := range imp.Names {
			exportedAs := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				exportedAs = imp.Alias
			}
			if exportedAs == sym {
				nextFile, nextPkg, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
				if found && !isExt {
					if n, hitPkg, ok := resolveTSSymbolOrReexport(rc, nextPkg, nextFile, orig, visited, depth+1); ok {
						return n, hitPkg, true
					}
				}
			}
		}
	}

	return graph.Node{}, "", false
}

func resolveTSDefaultExport(rc *resolver.ResolutionContext, targetPkg, targetFile string) (graph.Node, bool) {
	if rc == nil || rc.View == nil {
		return graph.Node{}, false
	}
	pf := rc.LookupFile(targetFile)
	if pf != nil {
		for _, cls := range pf.Classes {
			if cls.Exported {
				if ctor, ok := resolveTSConstructorOrClass(rc, targetPkg, cls.Name, nil, nil, targetPkg); ok {
					return ctor, true
				}
			}
		}
		for _, fn := range pf.Functions {
			if fn.Exported && !fn.IsMethod {
				if n, ok, _ := FilterUniqueFunctionMatches(rc.View.GetByQName(fn.QName), false, nil); ok {
					return n, true
				}
			}
		}
	}
	if targetFile != "" {
		var fallback []graph.Node
		for _, n := range rc.View.GetByFile(targetFile) {
			if n.Exported && (n.Kind == graph.KindClass || (n.Kind == graph.KindFunction && n.Receiver == "")) {
				fallback = append(fallback, n)
			}
		}
		if len(fallback) == 1 {
			n := fallback[0]
			if n.Kind == graph.KindClass {
				if ctor, ok := resolveTSConstructorOrClass(rc, targetPkg, n.Name, nil, nil, targetPkg); ok {
					return ctor, true
				}
			}
			return n, true
		}
	}
	return graph.Node{}, false
}

func resolveTSDirectBindingTarget(rc *resolver.ResolutionContext, b *tsBindings, modScope, name string) (graph.Node, string, bool) {
	if rc != nil && rc.View != nil && modScope != "" {
		qname := modScope + "::" + name
		if fn, ok, _ := FilterUniqueFunctionMatches(rc.View.GetByQName(qname), false, nil); ok {
			return fn, modScope, true
		}
		for _, n := range rc.View.GetByQName(qname) {
			if n.Kind == graph.KindClass {
				return n, modScope, true
			}
		}
	}
	targets, _, hitPkg := resolveTSSymbolCallTargets(rc, b, name)
	if len(targets) == 1 {
		return targets[0], hitPkg, true
	}
	return graph.Node{}, "", false
}

func resolveTSSymbolType(rc *resolver.ResolutionContext, b *tsBindings, modScope, name string) (graph.Node, string, bool) {
	if name == "" {
		return graph.Node{}, "", false
	}
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && dot < len(name)-1 {
		nsPart, symPart := name[:dot], name[dot+1:]
		if b != nil {
			if nb, ok := b.Namespaces[nsPart]; ok && !nb.IsExternal {
				if n, hitMod, okSym := resolveTSSymbolTypeOrReexport(rc, nb.TargetPackage, nb.TargetFile, symPart, make(map[string]struct{}), 0); okSym {
					return n, hitMod, true
				}
			}
			for _, sb := range b.Symbols[nsPart] {
				if sb.IsExternal {
					continue
				}
				if nextPkg, nextFile, isExt, _, okNS := resolveTSNamespaceExport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); okNS && !isExt {
					if n, hitMod, okSym := resolveTSSymbolTypeOrReexport(rc, nextPkg, nextFile, symPart, make(map[string]struct{}), 0); okSym {
						return n, hitMod, true
					}
				}
			}
		}
	}
	if rc != nil && rc.View != nil && modScope != "" {
		for _, n := range rc.View.GetByQName(modScope + "::" + name) {
			if n.Kind == graph.KindClass || n.Kind == graph.KindInterface || n.Kind == graph.KindTypeAlias {
				return n, modScope, true
			}
		}
	}
	if b != nil {
		for _, sb := range b.Symbols[name] {
			if sb.IsExternal {
				continue
			}
			if n, hitMod, ok := resolveTSSymbolTypeOrReexport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); ok {
				return n, hitMod, true
			}
		}
	}
	return graph.Node{}, "", false
}

func resolveTSSymbolTypeOrReexport(rc *resolver.ResolutionContext, targetPkg, targetFile, sym string, visited map[string]struct{}, depth int) (graph.Node, string, bool) {
	if rc == nil || (targetPkg == "" && targetFile == "") || sym == "" || depth > 12 {
		return graph.Node{}, "", false
	}
	if targetPkg == "" && targetFile != "" {
		targetPkg = stripTSExt(normalizeTSPath(targetFile))
	}
	vKey := targetPkg + "::type::" + sym
	if _, seen := visited[vKey]; seen {
		return graph.Node{}, "", false
	}
	visited[vKey] = struct{}{}

	if rc.View != nil && targetPkg != "" {
		var aliasNode graph.Node
		for _, n := range rc.View.GetByQName(targetPkg + "::" + sym) {
			if n.Kind == graph.KindClass || n.Kind == graph.KindInterface {
				return n, targetPkg, true
			}
			if n.Kind == graph.KindTypeAlias && aliasNode.UID.IsZero() {
				aliasNode = n
			}
		}
		if !aliasNode.UID.IsZero() {
			return aliasNode, targetPkg, true
		}
	}

	pf := lookupTSFileByPathOrPkg(rc, targetPkg, targetFile)
	if pf == nil {
		return graph.Node{}, "", false
	}
	meta := getTSRepoMeta(rc.RepoRoot)
	tsCfg := meta.cfg
	pfDir := path.Dir(normalizeTSPath(pf.Path))
	if pfDir == "." {
		pfDir = ""
	}
	for _, imp := range pf.Imports {
		if !imp.Exported {
			continue
		}
		if imp.IsWildcard {
			if imp.Alias != "" {
				continue
			}
			nextFile, nextPkg, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
			if found && !isExt {
				if n, hitPkg, ok := resolveTSSymbolTypeOrReexport(rc, nextPkg, nextFile, sym, visited, depth+1); ok {
					return n, hitPkg, true
				}
			}
			continue
		}
		for _, orig := range imp.Names {
			exportedAs := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				exportedAs = imp.Alias
			}
			if exportedAs == sym {
				nextFile, nextPkg, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
				if found && !isExt {
					if n, hitPkg, ok := resolveTSSymbolTypeOrReexport(rc, nextPkg, nextFile, orig, visited, depth+1); ok {
						return n, hitPkg, true
					}
				}
			}
		}
	}
	return graph.Node{}, "", false
}

func inferTSTargetReturnOrClassWithCache(rc *resolver.ResolutionContext, target graph.Node, modPkg string, bindings *tsBindings, modScope string, cache map[string]*tsBindings) (graph.Node, string, bool) {
	if target.UID.IsZero() {
		return graph.Node{}, "", false
	}
	pkg := pkgOrDefault(PackageScopePrefix(target.QName), modPkg)
	if target.Kind == graph.KindClass || target.Kind == graph.KindInterface || target.Kind == graph.KindTypeAlias {
		return target, pkg, true
	}
	if target.Name == "constructor" {
		clsQName := strings.TrimSuffix(target.QName, "::constructor")
		if rc != nil && rc.View != nil {
			for _, n := range rc.View.GetByQName(clsQName) {
				if n.Kind == graph.KindClass {
					return n, PackageScopePrefix(n.QName), true
				}
			}
		}
		return graph.Node{Name: path.Base(strings.ReplaceAll(clsQName, "::", "/")), QName: clsQName, Kind: graph.KindClass}, pkg, true
	}
	rawRet := target.ReturnType
	if rawRet == "" {
		rawRet = InferUnannotatedReturnType(rc, target, 0)
	}
	if strings.HasPrefix(rawRet, "mod:") {
		modTarget := strings.TrimPrefix(rawRet, "mod:")
		return graph.Node{Name: rawRet, QName: modTarget, Kind: graph.KindModule}, modTarget, true
	}
	ret := stripTSPromiseWrapper(resolver.StripTypeDecorations(rawRet))
	if ret != "" {
		if rc != nil && target.File != "" {
			if pf := rc.LookupFile(target.File); pf != nil {
				targetBindings := resolveTSBindingsForFile(rc, pf, cache)
				if clsNode, boundPkg, ok := resolveTSSymbolType(rc, targetBindings, pkg, ret); ok {
					return clsNode, boundPkg, true
				}
			}
		}
		if rc != nil && rc.View != nil && pkg != "" && !strings.Contains(ret, ".") {
			for _, n := range rc.View.GetByQName(pkg + "::" + ret) {
				if n.Kind == graph.KindClass || n.Kind == graph.KindInterface || n.Kind == graph.KindTypeAlias {
					return n, pkg, true
				}
			}
		}
		if clsNode, boundPkg, ok := resolveTSSymbolType(rc, bindings, modScope, ret); ok {
			return clsNode, boundPkg, true
		}
		if rc != nil && !strings.Contains(ret, ".") {
			if clsNode, unique, _ := resolver.MatchUniqueNode(rc.LookupByName(ret), func(n graph.Node) bool {
				return n.Kind == graph.KindClass || n.Kind == graph.KindInterface
			}); unique {
				return clsNode, PackageScopePrefix(clsNode.QName), true
			}
		}
		return graph.Node{Name: ret, QName: pkg + "::" + ret, Kind: graph.KindClass}, pkg, true
	}
	return graph.Node{}, "", false
}

func resolveTSConstructorOrClass(
	rc *resolver.ResolutionContext,
	pkgScope, className string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *tsBindings,
	fallbackMod string,
) (graph.Node, bool) {
	if ctor, _, ok := resolveTSMethodOnHierarchy(rc, pkgScope, className, "constructor", localClassesByName, bindings, fallbackMod); ok {
		return ctor, true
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

func resolveTSSuperMethod(
	rc *resolver.ResolutionContext,
	pkgScope string,
	cls parser.ParsedClass,
	methodName string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *tsBindings,
	fallbackMod string,
) (graph.Node, string, bool) {
	for _, base := range cls.Bases {
		basePkg, baseName := resolveTSBaseRef(rc, pkgScope, base, localClassesByName, bindings, fallbackMod)
		if n, via, ok := resolveTSMethodOnHierarchy(rc, basePkg, baseName, methodName, localClassesByName, bindings, fallbackMod); ok {
			if via == "" {
				via = baseName
			}
			return n, via, true
		}
	}
	return graph.Node{}, "", false
}

func resolveTSMethodOnHierarchy(
	rc *resolver.ResolutionContext,
	pkgScope, className, methodName string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *tsBindings,
	fallbackMod string,
) (node graph.Node, viaBase string, ok bool) {
	return resolveTSMethodOnHierarchyWithCache(rc, pkgScope, className, methodName, localClassesByName, bindings, fallbackMod, nil)
}

func resolveTSMethodOnHierarchyWithCache(
	rc *resolver.ResolutionContext,
	pkgScope, className, methodName string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *tsBindings,
	fallbackMod string,
	cache map[string]*tsBindings,
) (node graph.Node, viaBase string, ok bool) {
	if className == "" || methodName == "" {
		return graph.Node{}, "", false
	}
	type item struct {
		pkg string
		cls string
		via string
	}
	visited := make(map[string]struct{})
	queue := []item{{pkg: pkgScope, cls: className}}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		key := cur.pkg + "::" + cur.cls
		if _, seen := visited[key]; seen {
			continue
		}
		visited[key] = struct{}{}

		if rc != nil && rc.View != nil && cur.pkg != "" {
			qname := cur.pkg + "::" + cur.cls + "::" + methodName
			if n, found := matchTSMethodNode(rc.View.GetByQName(qname)); found {
				return n, cur.via, true
			}
		}

		bases := lookupTSBases(rc, cur.pkg, cur.cls, localClassesByName)
		if len(bases) == 0 && rc != nil && cur.pkg != "" {
			if defNode, defPkg, okDef := resolveTSSymbolTypeOrReexport(rc, cur.pkg, "", cur.cls, make(map[string]struct{}), 0); okDef && defPkg != "" && (defPkg != cur.pkg || defNode.Name != cur.cls) {
				queue = append(queue, item{pkg: defPkg, cls: defNode.Name, via: cur.via})
				continue
			}
		}

		curBindings := bindings
		if rc != nil && cur.pkg != "" && cur.pkg != fallbackMod {
			if pf := lookupTSFileByPathOrPkg(rc, cur.pkg, ""); pf != nil {
				curBindings = resolveTSBindingsForFile(rc, pf, cache)
			}
		}

		for _, base := range bases {
			basePkg, baseName := resolveTSBaseRef(rc, cur.pkg, base, localClassesByName, curBindings, fallbackMod)
			if baseName == "" {
				continue
			}
			via := baseName
			if cur.via != "" {
				via = cur.via + " -> " + baseName
			}
			queue = append(queue, item{pkg: basePkg, cls: baseName, via: via})
		}
	}
	return graph.Node{}, "", false
}

func lookupTSBases(rc *resolver.ResolutionContext, pkgScope, clsName string, localClassesByName map[string]parser.ParsedClass) []string {
	if localClassesByName != nil {
		if cls, ok := localClassesByName[clsName]; ok {
			return cls.Bases
		}
	}
	if rc != nil && rc.View != nil && pkgScope != "" {
		for _, n := range rc.View.GetByQName(pkgScope + "::" + clsName) {
			if (n.Kind == graph.KindClass || n.Kind == graph.KindInterface) && len(n.Bases) > 0 {
				return n.Bases
			}
		}
	}
	return nil
}

func resolveTSBaseRef(
	rc *resolver.ResolutionContext,
	curPkg, rawBase string,
	localClassesByName map[string]parser.ParsedClass,
	bindings *tsBindings,
	fallbackMod string,
) (pkg, name string) {
	clean := resolver.StripTypeDecorations(strings.TrimSpace(rawBase))
	if clean == "" {
		return "", ""
	}
	if idx := strings.LastIndexByte(clean, '.'); idx >= 0 {
		ns := clean[:idx]
		sym := clean[idx+1:]
		if bindings != nil {
			if nb, ok := bindings.Namespaces[ns]; ok && !nb.IsExternal {
				if n, hitMod, okSym := resolveTSSymbolTypeOrReexport(rc, nb.TargetPackage, nb.TargetFile, sym, make(map[string]struct{}), 0); okSym {
					return hitMod, n.Name
				}
				return nb.TargetPackage, sym
			}
			for _, sb := range bindings.Symbols[ns] {
				if !sb.IsExternal {
					if nextPkg, nextFile, isExt, _, okNS := resolveTSNamespaceExport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); okNS && !isExt {
						if n, hitMod, okSym := resolveTSSymbolTypeOrReexport(rc, nextPkg, nextFile, sym, make(map[string]struct{}), 0); okSym {
							return hitMod, n.Name
						}
						return nextPkg, sym
					}
				}
			}
		}
		return curPkg, sym
	}
	if localClassesByName != nil {
		if _, ok := localClassesByName[clean]; ok && fallbackMod != "" {
			return fallbackMod, clean
		}
	}
	if rc != nil && rc.View != nil && curPkg != "" && len(rc.View.GetByQName(curPkg+"::"+clean)) > 0 {
		return curPkg, clean
	}
	if bindings != nil {
		for _, sb := range bindings.Symbols[clean] {
			if !sb.IsExternal {
				if n, hitMod, ok := resolveTSSymbolTypeOrReexport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); ok {
					return hitMod, n.Name
				}
				return sb.TargetPackage, sb.OrigName
			}
		}
	}
	return curPkg, clean
}

func resolveTSImportTargetWithMeta(rc *resolver.ResolutionContext, meta *tsRepoMeta, cfg TSConfig, fileDir, spec string) (targetFile, targetScope string, isNodeModules, found bool) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return "", "", false, false
	}

	// 1. Relative ESM / CommonJS import.
	if isTSRelativeSpecifier(trimmed) {
		base := path.Clean(path.Join(fileDir, trimmed))
		if f, s, ok := probeTSPathWithMeta(rc, meta, base); ok {
			return f, s, false, true
		}
		return "", "", false, false
	}

	// 2. tsconfig.json `paths` aliases (e.g. "@/*" -> ["src/*"]).
	if len(cfg.Paths) > 0 {
		for _, cand := range expandTSConfigPaths(cfg, trimmed) {
			if f, s, ok := probeTSPathWithMeta(rc, meta, cand); ok {
				return f, s, false, true
			}
		}
	}

	// 3. tsconfig.json `baseUrl` non-relative lookup (`services/auth` -> `src/services/auth`).
	if cfg.BaseURL != "" {
		baseCand := path.Clean(path.Join(cfg.BaseURL, trimmed))
		if f, s, ok := probeTSPathWithMeta(rc, meta, baseCand); ok {
			return f, s, false, true
		}
	}

	// 4. Monorepo workspace package resolution (`"workspaces"` in root package.json).
	if f, s, ok := resolveWorkspaceImport(rc, meta, cfg, trimmed); ok {
		return f, s, false, true
	}

	// 5. Node.js `node_modules` resolution (scoped `@scope/pkg` or unscoped `pkg`).
	if f, s, ok := resolveNodeModulesImportWithMeta(rc, meta, cfg, fileDir, trimmed); ok {
		return f, s, true, true
	}

	return "", "", false, false
}

func resolveWorkspaceImport(rc *resolver.ResolutionContext, meta *tsRepoMeta, cfg TSConfig, spec string) (targetFile, targetScope string, found bool) {
	if meta == nil || len(meta.workspaces) == 0 {
		return "", "", false
	}
	pkgName, subPath := splitNodePackageSpecifier(spec)
	if pkgName == "" {
		return "", "", false
	}
	ws, ok := meta.workspaces[pkgName]
	if !ok {
		return "", "", false
	}
	subKey := "."
	if subPath != "" {
		subKey = "./" + subPath
	}
	if entry := pickPackageEntryWithConditions(ws.Pkg, subKey, cfg.CustomConditions); entry != "" {
		if f, s, ok := probeTSPathWithMeta(rc, meta, path.Join(ws.DirRel, entry)); ok {
			return f, s, true
		}
	}
	if len(ws.Pkg.Exports) == 0 && len(ws.Pkg.rawExports) == 0 {
		directTarget := ws.DirRel
		if subPath != "" {
			directTarget = path.Join(ws.DirRel, subPath)
		}
		if f, s, ok := probeTSPathWithMeta(rc, meta, directTarget); ok {
			return f, s, true
		}
	}
	return "", "", false
}

func expandTSConfigPaths(cfg TSConfig, spec string) []string {
	var out []string
	// Exact matches first, then wildcard matches preferring longest prefix.
	bestPrefixLen := -1
	var wildcardMatches []string

	for pattern, targets := range cfg.Paths {
		star := strings.IndexByte(pattern, '*')
		if star < 0 {
			if pattern == spec {
				for _, t := range targets {
					out = append(out, applyTSBaseURL(cfg.BaseURL, t))
				}
			}
			continue
		}
		prefix := pattern[:star]
		suffix := pattern[star+1:]
		if strings.HasPrefix(spec, prefix) && strings.HasSuffix(spec, suffix) && len(spec) >= len(prefix)+len(suffix) {
			matched := spec[len(prefix) : len(spec)-len(suffix)]
			if len(prefix) >= bestPrefixLen {
				var cands []string
				for _, t := range targets {
					replaced := strings.Replace(t, "*", matched, 1)
					cands = append(cands, applyTSBaseURL(cfg.BaseURL, replaced))
				}
				if len(prefix) > bestPrefixLen {
					bestPrefixLen = len(prefix)
					wildcardMatches = cands
				} else {
					wildcardMatches = append(wildcardMatches, cands...)
				}
			}
		}
	}

	out = append(out, wildcardMatches...)
	return out
}

func applyTSBaseURL(baseURL, target string) string {
	cleaned := strings.TrimPrefix(path.Clean(filepath.ToSlash(target)), "./")
	if baseURL == "" || strings.HasPrefix(cleaned, baseURL+"/") || cleaned == baseURL {
		return cleaned
	}
	return path.Clean(path.Join(baseURL, cleaned))
}

func probeTSPathWithMeta(rc *resolver.ResolutionContext, meta *tsRepoMeta, cand string) (targetFile, targetScope string, found bool) {
	cleaned := strings.TrimPrefix(path.Clean(cand), "./")
	if cleaned == "" {
		cleaned = "."
	}
	if strings.HasPrefix(cleaned, "..") {
		return "", "", false
	}

	tsExts := []string{".ts", ".tsx", ".mts", ".cts", ".d.ts", ".js", ".jsx", ".mjs", ".cjs"}
	var probes []string

	if cleaned == "." {
		for _, ext := range tsExts {
			probes = append(probes, "index"+ext)
		}
	} else {
		stem := stripJSSpecifierExt(cleaned)

		// Exact extension if caller supplied one (unless ESM .js -> .ts remapping).
		if ext := path.Ext(cleaned); ext != "" {
			probes = append(probes, cleaned)
		}
		for _, ext := range tsExts {
			probes = append(probes, stem+ext)
		}
		for _, ext := range tsExts {
			probes = append(probes, path.Join(stem, "index"+ext))
		}
	}

	// Check package.json inside directory (`main`, `module`, `exports["."]`).
	if rc != nil && rc.RepoRoot != "" {
		if meta == nil {
			meta = getTSRepoMeta(rc.RepoRoot)
		}
		dirRel := filepath.FromSlash(cleaned)
		if cleaned == "." {
			dirRel = ""
		}
		pkgJSONPath := filepath.Join(rc.RepoRoot, dirRel, "package.json")
		if pkgInfo, ok := meta.loadPkgJSON(pkgJSONPath); ok {
			if entry := pickPackageEntryWithConditions(pkgInfo, ".", meta.cfg.CustomConditions); entry != "" {
				entryRel := path.Clean(path.Join(cleaned, entry))
				probes = append([]string{entryRel}, probes...)
			}
		}
	}

	seen := make(map[string]struct{}, len(probes))
	normProbes := make([]string, 0, len(probes))
	for _, p := range probes {
		norm := strings.TrimPrefix(path.Clean(p), "./")
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		if tsFileInMemoryExists(rc, norm) {
			return norm, stripTSExt(norm), true
		}
		normProbes = append(normProbes, norm)
	}
	if rc != nil && rc.RepoRoot != "" {
		if meta == nil {
			meta = getTSRepoMeta(rc.RepoRoot)
		}
		for _, norm := range normProbes {
			if meta.statFileExists(rc.RepoRoot, norm) {
				return norm, stripTSExt(norm), true
			}
		}
	}

	return "", "", false
}

func (m *tsRepoMeta) statFileExists(repoRoot, slashPath string) bool {
	if v, ok := m.statCache.Load(slashPath); ok {
		return v.(bool)
	}
	st, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(slashPath)))
	exists := err == nil && !st.IsDir()
	m.statCache.Store(slashPath, exists)
	return exists
}

func tsFileInMemoryExists(rc *resolver.ResolutionContext, slashPath string) bool {
	if rc == nil || slashPath == "" {
		return false
	}
	if rc.LookupFile(slashPath) != nil {
		return true
	}
	if rc.View != nil && len(rc.View.GetByFile(slashPath)) > 0 {
		return true
	}
	if rc.NameIndex != nil {
		scope := stripTSExt(slashPath)
		if files := rc.NameIndex.FilesForPackage(scope); len(files) > 0 {
			for _, f := range files {
				if normalizeTSPath(f) == slashPath {
					return true
				}
			}
		}
	}
	return false
}

func resolveNodeModulesImportWithMeta(rc *resolver.ResolutionContext, meta *tsRepoMeta, cfg TSConfig, startDir, spec string) (targetFile, targetScope string, found bool) {
	pkgName, subPath := splitNodePackageSpecifier(spec)
	if pkgName == "" {
		return "", "", false
	}

	// Walk ancestor directories looking for node_modules/<pkgName>.
	dir := startDir
	for {
		nmBase := "node_modules/" + pkgName
		if dir != "" && dir != "." {
			nmBase = dir + "/node_modules/" + pkgName
		}

		subKey := "."
		if subPath != "" {
			subKey = "./" + subPath
		}

		if rc != nil && rc.RepoRoot != "" {
			pkgJSONPath := filepath.Join(rc.RepoRoot, filepath.FromSlash(nmBase), "package.json")
			if pkgInfo, ok := meta.loadPkgJSON(pkgJSONPath); ok {
				if entry := pickPackageEntryWithConditions(pkgInfo, subKey, cfg.CustomConditions); entry != "" {
					if f, s, ok := probeTSPathWithMeta(rc, meta, path.Join(nmBase, entry)); ok {
						return f, s, true
					}
				}
			}
		}

		directTarget := nmBase
		if subPath != "" {
			directTarget = nmBase + "/" + subPath
		}
		if f, s, ok := probeTSPathWithMeta(rc, meta, directTarget); ok {
			return f, s, true
		}

		if dir == "" || dir == "." {
			break
		}
		parent := path.Dir(dir)
		if parent == dir || parent == "." {
			dir = ""
		} else {
			dir = parent
		}
	}

	return "", "", false
}

func pickPackageEntryWithConditions(pkg PackageJSON, subKey string, conditions []string) string {
	if len(conditions) > 0 && len(pkg.rawExports) > 0 {
		if raw, ok := pkg.rawExports[subKey]; ok {
			if t := pickExportTargetFromRaw(raw, conditions); t != "" {
				return t
			}
		}
	}
	if t, ok := pkg.Exports[subKey]; ok && t != "" {
		return t
	}
	// Wildcard export subpath matching (e.g. "./v4/locales/*" matching "./v4/locales/en").
	bestPrefixLen := -1
	var bestTarget string
	for pattern, raw := range pkg.rawExports {
		star := strings.IndexByte(pattern, '*')
		if star < 0 {
			continue
		}
		prefix := pattern[:star]
		suffix := pattern[star+1:]
		if strings.HasPrefix(subKey, prefix) && strings.HasSuffix(subKey, suffix) && len(subKey) >= len(prefix)+len(suffix) {
			if len(prefix) > bestPrefixLen {
				if tmpl := pickExportTargetFromRaw(raw, conditions); tmpl != "" {
					matched := subKey[len(prefix) : len(subKey)-len(suffix)]
					bestPrefixLen = len(prefix)
					bestTarget = strings.Replace(tmpl, "*", matched, 1)
				}
			}
		}
	}
	if bestTarget != "" {
		return bestTarget
	}
	if subKey == "." {
		if pkg.Module != "" {
			return pkg.Module
		}
		if pkg.Main != "" {
			return pkg.Main
		}
		if pkg.Types != "" {
			return pkg.Types
		}
	}
	return ""
}

func splitNodePackageSpecifier(spec string) (pkgName, subPath string) {
	parts := strings.Split(spec, "/")
	if len(parts) == 0 {
		return "", ""
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) < 2 {
			return spec, ""
		}
		pkgName = parts[0] + "/" + parts[1]
		if len(parts) > 2 {
			subPath = strings.Join(parts[2:], "/")
		}
		return pkgName, subPath
	}
	pkgName = parts[0]
	if len(parts) > 1 {
		subPath = strings.Join(parts[1:], "/")
	}
	return pkgName, subPath
}

func tsModuleScope(file *parser.ParsedFile) string {
	if file == nil {
		return ""
	}
	if file.Package != "" {
		return file.Package
	}
	return stripTSExt(normalizeTSPath(file.Path))
}

func normalizeTSPath(p string) string {
	s := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	s = strings.TrimPrefix(s, "./")
	return path.Clean(s)
}

func isTSRelativeSpecifier(spec string) bool {
	return strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") || spec == "." || spec == ".."
}

func stripTSExt(slashPath string) string {
	if strings.HasSuffix(slashPath, ".d.ts") {
		return strings.TrimSuffix(slashPath, ".d.ts")
	}
	return strings.TrimSuffix(slashPath, path.Ext(slashPath))
}

func stripJSSpecifierExt(slashPath string) string {
	for _, ext := range []string{".d.ts", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"} {
		if strings.HasSuffix(slashPath, ext) {
			return strings.TrimSuffix(slashPath, ext)
		}
	}
	return slashPath
}

func stripTSPromiseWrapper(t string) string {
	trimmed := strings.TrimSpace(t)
	if strings.HasPrefix(trimmed, "Promise<") && strings.HasSuffix(trimmed, ">") {
		return resolver.StripTypeDecorations(trimmed[len("Promise<") : len(trimmed)-1])
	}
	return trimmed
}

func promoteTSFieldIfThis(tm *resolver.TypeMap, lv parser.ParsedLocalVar, info resolver.TypeInfo) {
	if !strings.HasPrefix(lv.Name, "this.") {
		return
	}
	clsScope := PackageScopePrefix(lv.ScopeQName)
	if lastSep := strings.LastIndex(lv.ScopeQName, "::"); lastSep > 0 {
		clsScope = lv.ScopeQName[:lastSep]
	}
	if clsScope == "" {
		return
	}
	attr := strings.TrimPrefix(lv.Name, "this.")
	tm.Set(clsScope, lv.Name, info)
	tm.Set(clsScope, attr, info)
	tm.SetField(clsScope, attr, info)
	tm.Set(clsScope, "this."+attr, info)
	if !strings.HasSuffix(clsScope, "::<module>") {
		modScope := clsScope + "::<module>"
		tm.Set(modScope, lv.Name, info)
		tm.Set(modScope, "this."+attr, info)
	}
}

func makeTSResolvedCall(callerUID graph.UID, call parser.ParsedCall, target graph.Node, tier graph.ResolutionTier, methodDesc, pkgScope string) *resolver.ResolvedCall {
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

func stripJSONCommentsAndTrailingCommas(src []byte) []byte {
	var noComments []byte
	inStr := false
	escaped := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			noComments = append(noComments, c)
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) {
					noComments = append(noComments, '\n')
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				closed := false
				for i+1 < len(src) {
					if src[i] == '*' && src[i+1] == '/' {
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					break
				}
				continue
			}
		}
		noComments = append(noComments, c)
	}

	// Remove trailing commas before } or ] outside strings.
	var out []byte
	inStr = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inStr {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\n' || noComments[j] == '\r') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func detectTSExternalInit(rc *resolver.ResolutionContext, lv parser.ParsedLocalVar, bindings *tsBindings, tm *resolver.TypeMap) string {
	if lv.InitReceiver != "" {
		top := topSegment(lv.InitReceiver)
		if paren := strings.IndexByte(top, '('); paren >= 0 {
			top = top[:paren]
		}
		if bindings != nil {
			if nb, ok := bindings.Namespaces[top]; ok {
				if nb.IsExternal {
					return nb.ImportPath
				}
				if lv.InitCallee != "" {
					if extPath, okExt := isTSReexportedExternal(rc, nb.TargetPackage, nb.TargetFile, lv.InitCallee, make(map[string]struct{}), 0); okExt {
						return extPath
					}
				}
			}
		}
		if isJSBuiltinReceiver(top) {
			return top
		}
		if tm != nil {
			if recvInfo, ok := tm.LookupReceiver(lv.ScopeQName, top); ok && IsBuiltinOrExternalReceiver("typescript", recvInfo.Name) {
				return recvInfo.Name
			}
		}
	}
	if lv.InitCallee != "" {
		if tm != nil {
			if cInfo, ok := LookupScopedReceiverType(rc, lv.ScopeQName, "", lv.InitCallee, tm.ToFlatMap(), nil); ok && IsBuiltinOrExternalReceiver("typescript", cInfo.Name) {
				return cInfo.Name
			}
		}
		if bindings != nil {
			if nb, ok := bindings.Namespaces[lv.InitCallee]; ok && nb.IsExternal {
				return nb.ImportPath
			}
			for _, sb := range bindings.Symbols[lv.InitCallee] {
				if sb.IsExternal {
					return sb.ImportPath
				}
			}
		}
		if isJSBuiltin(lv.InitCallee) {
			return lv.InitCallee
		}
	}
	return ""
}

func isTSReexportedExternal(rc *resolver.ResolutionContext, targetPkg, targetFile, sym string, visited map[string]struct{}, depth int) (string, bool) {
	if rc == nil || (targetPkg == "" && targetFile == "") || sym == "" || depth > 12 {
		return "", false
	}
	if targetPkg == "" && targetFile != "" {
		targetPkg = stripTSExt(normalizeTSPath(targetFile))
	}
	vKey := targetPkg + "::ext::" + sym
	if _, seen := visited[vKey]; seen {
		return "", false
	}
	visited[vKey] = struct{}{}

	pf := lookupTSFileByPathOrPkg(rc, targetPkg, targetFile)
	if pf == nil {
		return "", false
	}
	meta := getTSRepoMeta(rc.RepoRoot)
	tsCfg := meta.cfg
	pfDir := path.Dir(normalizeTSPath(pf.Path))
	if pfDir == "." {
		pfDir = ""
	}
	for _, imp := range pf.Imports {
		if !imp.Exported {
			continue
		}
		if imp.IsWildcard {
			if imp.Alias != "" {
				if imp.Alias == sym {
					_, _, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
					if !found || isExt {
						return imp.Path, true
					}
				}
				continue
			}
			nextFile, nextPkg, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
			if found && !isExt {
				if extPath, ok := isTSReexportedExternal(rc, nextPkg, nextFile, sym, visited, depth+1); ok {
					return extPath, true
				}
			}
			continue
		}
		if len(imp.Names) == 0 && imp.Alias == sym {
			_, _, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
			if !found || isExt {
				return imp.Path, true
			}
		}
	}
	return "", false
}

func isJSBuiltin(name string) bool {
	switch name {
	case "require", "fetch", "setTimeout", "clearTimeout", "setInterval", "clearInterval",
		"setImmediate", "clearImmediate", "queueMicrotask",
		"parseInt", "parseFloat", "isNaN", "isFinite", "encodeURI", "decodeURI",
		"encodeURIComponent", "decodeURIComponent", "Promise", "Error", "TypeError",
		"RangeError", "SyntaxError", "ReferenceError", "EvalError", "URIError",
		"Map", "Set", "WeakMap", "WeakSet", "Array", "Object", "Function",
		"String", "Number", "Boolean", "Symbol", "BigInt", "Date", "RegExp", "Buffer",
		"File", "Blob", "FormData", "Event", "EventTarget", "CustomEvent", "DOMException", "Performance",
		"ReadableStream", "WritableStream", "TransformStream", "AbortSignal",
		"Uint8Array", "Int8Array", "Uint16Array", "Int16Array", "Uint32Array", "Int32Array",
		"Float32Array", "Float64Array", "BigInt64Array", "BigUint64Array", "ArrayBuffer", "DataView",
		"URL", "URLSearchParams", "TextEncoder", "TextDecoder", "AbortController", "Headers", "Request", "Response",
		"structuredClone", "atob", "btoa", "eval",
		"describe", "it", "test", "suite", "before", "after", "beforeEach", "afterEach", "beforeAll", "afterAll",
		"expect", "expectTypeOf", "assertType", "assert", "vi", "jest":
		return true
	default:
		return false
	}
}

func isTSBuiltinType(typeName string) bool {
	switch strings.ToLower(strings.TrimSpace(resolver.StripTypeDecorations(typeName))) {
	case "bigint", "unknown", "any", "never", "void", "undefined", "null", "record", "partial",
		"required", "readonly", "pick", "omit", "readonlyarray", "uint8array", "int8array",
		"uint16array", "int16array", "uint32array", "int32array", "float32array", "float64array",
		"arraybuffer", "dataview", "textencoder", "textdecoder", "url", "urlsearchparams",
		"file", "blob", "formdata", "headers", "request", "response", "readablestream", "writablestream",
		"propertykey", "error", "typeerror", "rangeerror", "syntaxerror", "referenceerror":
		return true
	default:
		return false
	}
}

func isJSBuiltinReceiver(recv string) bool {
	trimmed := strings.TrimSpace(recv)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "\"") || strings.HasPrefix(trimmed, "'") || strings.HasPrefix(trimmed, "`") {
		return true
	}
	if strings.HasPrefix(trimmed, "/") && len(trimmed) > 1 && !strings.HasPrefix(trimmed, "//") {
		return true
	}
	if strings.HasPrefix(trimmed, "new ") {
		ctorExpr := strings.TrimSpace(strings.TrimPrefix(trimmed, "new "))
		ctorName := stripTSCallAndTypeArgs(topSegment(ctorExpr))
		if isJSBuiltin(ctorName) {
			return true
		}
	}
	top := stripTSCallAndTypeArgs(topSegment(trimmed))
	switch top {
	case "console", "Math", "JSON", "Object", "Array", "ArrayBuffer", "Uint8Array", "DataView",
		"Promise", "Reflect", "Intl", "process", "Buffer", "TextEncoder", "TextDecoder",
		"String", "Number", "Boolean", "Symbol", "BigInt", "Error", "TypeError", "Date", "RegExp",
		"File", "Blob", "FormData", "Headers", "Request", "Response", "ReadableStream", "WritableStream",
		"Map", "Set", "WeakMap", "WeakSet", "URL", "URLSearchParams",
		"window", "document", "global", "globalThis", "navigator",
		"assert", "expect", "expectTypeOf", "assertType", "should", "sinon", "chai", "mocha", "jest", "vi", "supertest", "request":
		return true
	default:
		return false
	}
}

func hasRepoMethodNamed(v *graph.ReadView, currentFile, name string) bool {
	if v == nil || name == "" {
		return false
	}
	for _, n := range v.GetByName(name) {
		if n.Kind == graph.KindFunction && (n.Receiver != "" || n.File == currentFile) {
			return true
		}
	}
	return false
}

func isJSNodeProtoMethod(name string) bool {
	switch name {
	case "on", "once", "off", "emit", "addListener", "removeListener", "removeAllListeners",
		"end", "write", "destroy", "pipe", "setHeader", "getHeader", "removeHeader", "writeHead", "flushHeaders":
		return true
	default:
		return false
	}
}

func hasExternalProtoInherit(file *parser.ParsedFile, bindings *tsBindings) bool {
	if file == nil || bindings == nil {
		return false
	}
	for _, lv := range file.LocalVars {
		if lv.InitReceiver == "Object" && lv.InitCallee == "create" {
			return true
		}
		if lv.InitCallee == "mixin" {
			return true
		}
	}
	for _, imp := range file.Imports {
		if imp.Path == "node:http" || imp.Path == "http" || imp.Path == "node:events" || imp.Path == "events" || imp.Path == "merge-descriptors" {
			return true
		}
	}
	return false
}

func isJSStdProtoMethod(name string) bool {
	switch name {
	case "toLowerCase", "toUpperCase", "trim", "trimStart", "trimEnd", "trimLeft", "trimRight",
		"indexOf", "lastIndexOf", "substring", "substr", "charAt", "charCodeAt", "codePointAt",
		"split", "replace", "replaceAll", "startsWith", "endsWith", "padStart", "padEnd", "repeat",
		"match", "matchAll", "localeCompare",
		"slice", "concat", "join", "push", "pop", "shift", "unshift", "reverse", "splice", "sort",
		"forEach", "map", "filter", "reduce", "reduceRight", "some", "every", "find", "findIndex", "findLast", "findLastIndex", "at", "flat", "flatMap",
		"entries", "keys", "values", "fill", "copyWithin",
		"toFixed", "toPrecision", "toExponential",
		"toISOString", "toDateString", "toTimeString", "toUTCString", "toJSON",
		"getTime", "getFullYear", "getMonth", "getDate", "getHours", "getMinutes", "getSeconds", "getMilliseconds", "setTime",
		"bind", "apply", "call", "hasOwnProperty", "isPrototypeOf",
		"setHeader", "getHeader", "removeHeader", "isView", "isBuffer":
		return true
	default:
		return false
	}
}

// ResolveLinks resolves TypeScript/JavaScript inheritance (extends -> INHERITS),
// interface implementation (implements -> IMPLEMENTS), and decorator (DECORATED_BY) edges.
func (r *TypeScriptResolver) ResolveLinks(ctx context.Context, file *parser.ParsedFile, rc *resolver.ResolutionContext, imports []resolver.ResolvedImport) ([]resolver.ResolvedLink, error) {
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

	modScope := tsModuleScope(file)
	bindings := buildTSBindings(file, imports, rc)
	localClassesByName := make(map[string]parser.ParsedClass, len(file.Classes))
	for _, cls := range file.Classes {
		localClassesByName[cls.Name] = cls
	}

	var links []resolver.ResolvedLink
	for _, cls := range file.Classes {
		srcUID := ResolveClassOrSymbolUID(rc, cls.EffectiveKind(), cls.QName)
		for _, base := range cls.Bases {
			basePkg, baseName := resolveTSBaseRef(rc, modScope, base, localClassesByName, bindings, modScope)
			if basePkg == "" || baseName == "" {
				continue
			}
			if targetNode, ok := lookupTSClassOrInterfaceNode(rc, basePkg+"::"+baseName); ok {
				tier := resolver.TierQualifiedImport
				if basePkg == modScope {
					tier = resolver.TierLocal
				}
				links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, graph.EdgeInherits, tier, cls.StartLine, "extends: "+base))
			}
		}
		for _, iface := range cls.Implements {
			if targetNode, hitPkg, ok := resolveTSSymbolType(rc, bindings, modScope, resolver.StripTypeDecorations(iface)); ok {
				tier := resolver.TierQualifiedImport
				if hitPkg == modScope {
					tier = resolver.TierLocal
				}
				links = append(links, MakeResolvedLink(srcUID, cls.QName, targetNode, graph.EdgeImplements, tier, cls.StartLine, "implements: "+iface))
			}
		}
		for _, dec := range cls.Decorators {
			if targetNode, tier, ok := resolveTSDecoratorTarget(rc, modScope, bindings, dec); ok {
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
			if targetNode, tier, ok := resolveTSDecoratorTarget(rc, modScope, bindings, dec); ok {
				links = append(links, MakeResolvedLink(srcUID, fn.QName, targetNode, graph.EdgeDecoratedBy, tier, fn.StartLine, "decorator: "+dec))
			}
		}
	}

	return DedupeResolvedLinks(links), nil
}

func lookupTSClassOrInterfaceNode(rc *resolver.ResolutionContext, qname string) (graph.Node, bool) {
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

func resolveTSDecoratorTarget(rc *resolver.ResolutionContext, modScope string, bindings *tsBindings, rawDec string) (graph.Node, graph.ResolutionTier, bool) {
	expr := NormalizeDecoratorTarget(rawDec)
	if expr == "" || rc == nil || rc.View == nil {
		return graph.Node{}, 0, false
	}
	if !strings.Contains(expr, ".") {
		if n, _, ok := resolveTSDirectBindingTarget(rc, bindings, modScope, expr); ok {
			tier := resolver.TierQualifiedImport
			if PackageScopePrefix(n.QName) == modScope {
				tier = resolver.TierLocal
			}
			return n, tier, true
		}
		return graph.Node{}, 0, false
	}
	idx := strings.LastIndexByte(expr, '.')
	ns := expr[:idx]
	sym := expr[idx+1:]
	if nb, ok := bindings.Namespaces[ns]; ok && !nb.IsExternal {
		if n, _, found := resolveTSSymbolOrReexport(rc, nb.TargetPackage, nb.TargetFile, sym, make(map[string]struct{}), 0); found {
			return n, resolver.TierQualifiedImport, true
		}
	}
	return graph.Node{}, 0, false
}

// ResolveReferences resolves non-call TypeScript/TSX/JavaScript symbol references
// (type annotations, member accesses, and module variable/callable references).
func (r *TypeScriptResolver) ResolveReferences(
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

func lookupTSFileByPathOrPkg(rc *resolver.ResolutionContext, targetPkg, targetFile string) *parser.ParsedFile {
	if rc == nil {
		return nil
	}
	if targetFile != "" {
		if pf := rc.LookupFile(targetFile); pf != nil {
			return pf
		}
	}
	if rc.NameIndex != nil && targetPkg != "" {
		if files := rc.NameIndex.FilesForPackage(targetPkg); len(files) > 0 {
			return rc.LookupFile(files[0])
		}
	}
	return nil
}

func resolveTSBindingsForFile(rc *resolver.ResolutionContext, pf *parser.ParsedFile, cache map[string]*tsBindings) *tsBindings {
	if pf == nil {
		return nil
	}
	if cache != nil {
		if b, ok := cache[pf.Path]; ok {
			return b
		}
	}
	var repoRoot string
	if rc != nil {
		repoRoot = rc.RepoRoot
	}
	meta := getTSRepoMeta(repoRoot)
	tsCfg := meta.cfg
	fileDir := path.Dir(normalizeTSPath(pf.Path))
	if fileDir == "." {
		fileDir = ""
	}
	resolved := make([]resolver.ResolvedImport, len(pf.Imports))
	for i, imp := range pf.Imports {
		ri := resolver.ResolvedImport{
			SourceFile:    pf.Path,
			ImportPath:    imp.Path,
			Alias:         imp.Alias,
			ImportedNames: imp.Names,
			Line:          imp.Line,
			IsWildcard:    imp.IsWildcard,
			IsTypeOnly:    imp.IsTypeOnly,
			IsRelative:    imp.IsRelative || isTSRelativeSpecifier(imp.Path),
		}
		if resFile, resScope, isNodeMod, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, fileDir, imp.Path); found {
			ri.TargetFile = resFile
			ri.TargetPackage = resScope
			ri.IsExternal = isNodeMod
		} else {
			ri.IsExternal = !ri.IsRelative
		}
		resolved[i] = ri
	}
	b := buildTSBindings(pf, resolved, rc)
	if cache != nil {
		cache[pf.Path] = b
	}
	return b
}

func resolveTSNamespaceExport(rc *resolver.ResolutionContext, targetPkg, targetFile, sym string, visited map[string]struct{}, depth int) (nextPkg, nextFile string, isExt bool, extPath string, ok bool) {
	if rc == nil || (targetPkg == "" && targetFile == "") || sym == "" || depth > 12 {
		return "", "", false, "", false
	}
	if targetPkg == "" && targetFile != "" {
		targetPkg = stripTSExt(normalizeTSPath(targetFile))
	}
	vKey := targetPkg + "::ns::" + sym
	if _, seen := visited[vKey]; seen {
		return "", "", false, "", false
	}
	visited[vKey] = struct{}{}

	pf := lookupTSFileByPathOrPkg(rc, targetPkg, targetFile)
	if pf == nil {
		return "", "", false, "", false
	}

	exportScope := targetPkg + "::<export>"
	for _, lv := range pf.LocalVars {
		if lv.ScopeQName == exportScope && lv.Name == sym && lv.InitAlias != "" {
			if p, f, e, ep, ok2 := resolveTSNamespaceExport(rc, targetPkg, pf.Path, lv.InitAlias, visited, depth+1); ok2 {
				return p, f, e, ep, true
			}
		}
	}

	meta := getTSRepoMeta(rc.RepoRoot)
	tsCfg := meta.cfg
	pfDir := path.Dir(normalizeTSPath(pf.Path))
	if pfDir == "." {
		pfDir = ""
	}

	for _, imp := range pf.Imports {
		if !imp.Exported {
			continue
		}
		if imp.IsWildcard && imp.Alias != "" {
			if imp.Alias == sym {
				nf, np, isNodeMod, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
				if found {
					return np, nf, isNodeMod, imp.Path, true
				}
				return "", "", !isTSRelativeSpecifier(imp.Path), imp.Path, !isTSRelativeSpecifier(imp.Path)
			}
			continue
		}
		if imp.IsWildcard && imp.Alias == "" {
			nf, np, isNodeMod, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
			if found && !isNodeMod {
				if p, f, e, ep, ok2 := resolveTSNamespaceExport(rc, np, nf, sym, visited, depth+1); ok2 {
					return p, f, e, ep, true
				}
			}
			continue
		}
		for _, orig := range imp.Names {
			exportedAs := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				exportedAs = imp.Alias
			}
			if exportedAs == sym {
				nf, np, isNodeMod, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
				if found && !isNodeMod {
					if p, f, e, ep, ok2 := resolveTSNamespaceExport(rc, np, nf, orig, visited, depth+1); ok2 {
						return p, f, e, ep, true
					}
				} else if !found && !isTSRelativeSpecifier(imp.Path) {
					return "", "", true, imp.Path, true
				}
			}
		}
	}
	return "", "", false, "", false
}

func resolveTSNamespaceInBarrel(rc *resolver.ResolutionContext, targetPkg, targetFile, nsName string, visited map[string]struct{}, depth int) (string, bool) {
	if rc == nil || (targetPkg == "" && targetFile == "") || nsName == "" || depth > 12 {
		return "", false
	}
	if targetPkg == "" && targetFile != "" {
		targetPkg = stripTSExt(normalizeTSPath(targetFile))
	}
	vKey := targetPkg + "::tsns::" + nsName
	if _, seen := visited[vKey]; seen {
		return "", false
	}
	visited[vKey] = struct{}{}

	if hasTSNamespacePrefix(rc, targetPkg+"::"+nsName) {
		return targetPkg + "::" + nsName, true
	}
	pf := lookupTSFileByPathOrPkg(rc, targetPkg, targetFile)
	if pf == nil {
		return "", false
	}
	meta := getTSRepoMeta(rc.RepoRoot)
	tsCfg := meta.cfg
	pfDir := path.Dir(normalizeTSPath(pf.Path))
	if pfDir == "." {
		pfDir = ""
	}
	for _, imp := range pf.Imports {
		if !imp.Exported {
			continue
		}
		if imp.IsWildcard && imp.Alias == "" {
			nf, np, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
			if found && !isExt {
				if q, ok := resolveTSNamespaceInBarrel(rc, np, nf, nsName, visited, depth+1); ok {
					return q, true
				}
			}
			continue
		}
		for _, orig := range imp.Names {
			exportedAs := orig
			if imp.Alias != "" && len(imp.Names) == 1 {
				exportedAs = imp.Alias
			}
			if exportedAs == nsName {
				nf, np, isExt, found := resolveTSImportTargetWithMeta(rc, meta, tsCfg, pfDir, imp.Path)
				if found && !isExt {
					if q, ok := resolveTSNamespaceInBarrel(rc, np, nf, orig, visited, depth+1); ok {
						return q, true
					}
				}
			}
		}
	}
	return "", false
}

func hasTSNamespacePrefix(rc *resolver.ResolutionContext, nsQNamePrefix string) bool {
	if rc == nil || rc.View == nil || nsQNamePrefix == "" {
		return false
	}
	pf := lookupTSFileByPathOrPkg(rc, PackageScopePrefix(nsQNamePrefix), "")
	if pf == nil {
		return false
	}
	prefix := nsQNamePrefix + "::"
	for _, fn := range pf.Functions {
		if strings.HasPrefix(fn.QName, prefix) {
			return true
		}
	}
	for _, cls := range pf.Classes {
		if strings.HasPrefix(cls.QName, prefix) {
			return true
		}
	}
	return false
}

func resolveTSStaticOrNamespaceTarget(
	rc *resolver.ResolutionContext,
	file *parser.ParsedFile,
	callerQName string,
	bindings *tsBindings,
	modScope, recv, callee string,
	types map[string]resolver.TypeInfo,
	cache map[string]*tsBindings,
) (target graph.Node, hitMod string, extPath string, ok bool) {
	if rc == nil || recv == "" || callee == "" {
		return graph.Node{}, "", "", false
	}
	if strings.ContainsAny(recv, "()[]{}\"'`/") {
		return graph.Node{}, "", "", false
	}
	segs := strings.Split(recv, ".")
	for i := range segs {
		segs[i] = strings.TrimSpace(segs[i])
		if segs[i] == "" {
			return graph.Node{}, "", "", false
		}
	}
	if segs[0] == "this" || segs[0] == "super" {
		return graph.Node{}, "", "", false
	}
	// Respect lexical shadowing: if segs[0] is a local/parameter in types (not module var), let Tier 4 handle it.
	if info, shadowed := resolver.LookupFlat(types, callerQName, segs[0]); shadowed {
		if info.Origin != resolver.OriginAssignment || info.Name == "self:this" || !strings.HasSuffix(callerQName, "::<module>") {
			// If it's a module-level KindVariable like `ZodType: core.$constructor<ZodType>`,
			// check if `types` already resolved it cleanly to a non-trivial type; if so, Tier 4 handles it,
			// EXCEPT when segs[0] is a namespace shadowed check (variables never shadow imports at module top level unless declared locally).
			return graph.Node{}, "", "", false
		}
	}

	const (
		stateNone = iota
		stateModule
		stateTSNS
		stateType
		stateVar
	)
	state := stateNone
	var curPkg, curFile, nsPrefix, clsPkg, clsName string
	var varNode graph.Node

	// Resolve root segs[0].
	root := segs[0]
	if bindings != nil {
		if nb, isNS := bindings.Namespaces[root]; isNS {
			if nb.IsExternal {
				return graph.Node{}, "", nb.ImportPath, true
			}
			state = stateModule
			curPkg = nb.TargetPackage
			curFile = nb.TargetFile
		} else if sbs := bindings.Symbols[root]; len(sbs) > 0 {
			for _, sb := range sbs {
				if sb.IsExternal {
					return graph.Node{}, "", sb.ImportPath, true
				}
				if np, nf, isExt, ep, okNS := resolveTSNamespaceExport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); okNS {
					if isExt {
						return graph.Node{}, "", ep, true
					}
					state = stateModule
					curPkg = np
					curFile = nf
					break
				}
				if tsNS, okTSNS := resolveTSNamespaceInBarrel(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); okTSNS {
					state = stateTSNS
					nsPrefix = tsNS
					break
				}
				if n, hit, okSym := resolveTSSymbolOrReexport(rc, sb.TargetPackage, sb.TargetFile, sb.OrigName, make(map[string]struct{}), 0); okSym {
					switch n.Kind {
					case graph.KindVariable:
						state = stateVar
						varNode = n
					case graph.KindClass, graph.KindInterface:
						state = stateType
						clsPkg = hit
						clsName = n.Name
					default:
						if n.Name == "constructor" {
							state = stateType
							clsPkg = hit
							clsName = strings.TrimSuffix(path.Base(strings.ReplaceAll(strings.TrimSuffix(n.QName, "::constructor"), "::", "/")), "")
						}
					}
					if state != stateNone {
						break
					}
				}
			}
		}
	}

	if state == stateNone && modScope != "" {
		if hasTSNamespacePrefix(rc, modScope+"::"+root) {
			state = stateTSNS
			nsPrefix = modScope + "::" + root
		} else if rc.View != nil {
			for _, n := range rc.View.GetByQName(modScope + "::" + root) {
				if n.Kind == graph.KindVariable {
					state = stateVar
					varNode = n
					break
				}
				if n.Kind == graph.KindClass || n.Kind == graph.KindInterface {
					state = stateType
					clsPkg = modScope
					clsName = n.Name
					break
				}
			}
		}
	}

	if state == stateNone {
		return graph.Node{}, "", "", false
	}

	// Walk remaining segments segs[1:].
	for _, seg := range segs[1:] {
		switch state {
		case stateModule:
			if np, nf, isExt, ep, okNS := resolveTSNamespaceExport(rc, curPkg, curFile, seg, make(map[string]struct{}), 0); okNS {
				if isExt {
					return graph.Node{}, "", ep, true
				}
				curPkg = np
				curFile = nf
				continue
			}
			if tsNS, okTSNS := resolveTSNamespaceInBarrel(rc, curPkg, curFile, seg, make(map[string]struct{}), 0); okTSNS {
				state = stateTSNS
				nsPrefix = tsNS
				continue
			}
			if extPath, okExt := isTSReexportedExternal(rc, curPkg, curFile, seg, make(map[string]struct{}), 0); okExt {
				return graph.Node{}, "", extPath, true
			}
			if n, hit, okSym := resolveTSSymbolOrReexport(rc, curPkg, curFile, seg, make(map[string]struct{}), 0); okSym {
				if n.Kind == graph.KindVariable {
					state = stateVar
					varNode = n
					continue
				}
				if n.Kind == graph.KindClass || n.Kind == graph.KindInterface {
					state = stateType
					clsPkg = hit
					clsName = n.Name
					continue
				}
				if n.Name == "constructor" {
					clsQ := strings.TrimSuffix(n.QName, "::constructor")
					state = stateType
					clsPkg = PackageScopePrefix(clsQ)
					if sep := strings.LastIndex(clsQ, "::"); sep >= 0 {
						clsName = clsQ[sep+2:]
					}
					continue
				}
			}
			return graph.Node{}, "", "", false

		case stateTSNS:
			if hasTSNamespacePrefix(rc, nsPrefix+"::"+seg) {
				nsPrefix = nsPrefix + "::" + seg
				continue
			}
			if rc.View != nil {
				for _, n := range rc.View.GetByQName(nsPrefix + "::" + seg) {
					if n.Kind == graph.KindVariable {
						state = stateVar
						varNode = n
						break
					}
					if n.Kind == graph.KindClass || n.Kind == graph.KindInterface {
						state = stateType
						clsPkg = PackageScopePrefix(n.QName)
						clsName = n.Name
						break
					}
				}
				if state != stateTSNS {
					continue
				}
			}
			return graph.Node{}, "", "", false

		default:
			return graph.Node{}, "", "", false
		}
	}

	// Resolve final callee on the resulting state.
	switch state {
	case stateModule:
		if t, hitMod, okSym := resolveTSSymbolOrReexport(rc, curPkg, curFile, callee, make(map[string]struct{}), 0); okSym {
			return t, hitMod, "", true
		}
		if ep, okExt := isTSReexportedExternal(rc, curPkg, curFile, callee, make(map[string]struct{}), 0); okExt {
			return graph.Node{}, "", ep, true
		}
		if file != nil && curFile == "" && curPkg == "" {
			return graph.Node{}, "", "", false
		}

	case stateTSNS:
		if rc.View != nil {
			qname := nsPrefix + "::" + callee
			if fn, okFn, _ := FilterUniqueFunctionMatches(rc.View.GetByQName(qname), false, nil); okFn {
				return fn, PackageScopePrefix(fn.QName), "", true
			}
			for _, n := range rc.View.GetByQName(qname) {
				if n.Kind == graph.KindClass {
					if ctor, _, okCtor := resolveTSMethodOnHierarchyWithCache(rc, PackageScopePrefix(n.QName), n.Name, "constructor", nil, bindings, modScope, cache); okCtor {
						return ctor, PackageScopePrefix(ctor.QName), "", true
					}
					return n, PackageScopePrefix(n.QName), "", true
				}
				if n.Kind == graph.KindVariable {
					return n, PackageScopePrefix(n.QName), "", true
				}
			}
		}

	case stateVar:
		if varNode.Type != "" {
			varPkg := PackageScopePrefix(varNode.QName)
			varBindings := bindings
			if varNode.File != "" {
				if vpf := rc.LookupFile(varNode.File); vpf != nil {
					varBindings = resolveTSBindingsForFile(rc, vpf, cache)
				}
			}
			vt := stripTSPromiseWrapper(resolver.StripTypeDecorations(varNode.Type))
			if clsNode, hitPkg, okCls := resolveTSSymbolType(rc, varBindings, varPkg, vt); okCls {
				if m, _, okM := resolveTSMethodOnHierarchyWithCache(rc, hitPkg, clsNode.Name, callee, nil, varBindings, varPkg, cache); okM {
					return m, PackageScopePrefix(m.QName), "", true
				}
			}
		}

	case stateType:
		if m, _, okM := resolveTSMethodOnHierarchyWithCache(rc, clsPkg, clsName, callee, nil, bindings, modScope, cache); okM {
			return m, PackageScopePrefix(m.QName), "", true
		}
	}
	return graph.Node{}, "", "", false
}

func lookupTSReceiverType(
	rc *resolver.ResolutionContext,
	file *parser.ParsedFile,
	callerQName, enclosingClsQName, recv string,
	types map[string]resolver.TypeInfo,
	localClassesByName map[string]parser.ParsedClass,
	localClassesByQName map[string]parser.ParsedClass,
	bindings *tsBindings,
	modScope string,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	if info, ok := LookupScopedReceiverType(rc, callerQName, enclosingClsQName, recv, types, localClassesByQName); ok && info.Name != "" {
		if info.QName == "" && !strings.HasPrefix(info.Name, "external:") && !strings.HasPrefix(info.Name, "mod:") && !strings.HasPrefix(info.Name, "self:") {
			base := stripTSPromiseWrapper(resolver.StripTypeDecorations(info.Name))
			if clsNode, pkg, found := resolveTSSymbolType(rc, bindings, modScope, base); found {
				info.Name = clsNode.Name
				info.QName = clsNode.QName
				info.Package = pkg
			}
		}
		return info, true
	}

	parts := splitTSReceiverChain(recv)
	if len(parts) == 0 {
		return resolver.TypeInfo{}, false
	}

	var cur resolver.TypeInfo
	var ok bool
	startIdx := 1

	first := strings.TrimSpace(parts[0])
	if strings.HasPrefix(first, "new ") {
		ctorExpr := strings.TrimSpace(strings.TrimPrefix(first, "new "))
		ctorName := stripTSCallAndTypeArgs(ctorExpr)
		if isJSBuiltin(ctorName) {
			cur = resolver.TypeInfo{Name: "external:" + ctorName}
			ok = true
		} else if cls, isLocal := localClassesByName[ctorName]; isLocal {
			cur = resolver.TypeInfo{Name: cls.Name, QName: cls.QName, Package: modScope}
			ok = true
		} else if clsNode, pkg, found := resolveTSSymbolType(rc, bindings, modScope, ctorName); found {
			cur = resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg}
			ok = true
		}
	} else if rawCall, isCall := stripCallSuffix(first); isCall {
		fnName := stripTSCallAndTypeArgs(rawCall)
		if isJSBuiltin(fnName) {
			cur = resolver.TypeInfo{Name: "external:" + fnName}
			ok = true
		} else if extPkg, isExt := isTSExternalSymbol(bindings, fnName); isExt {
			cur = resolver.TypeInfo{Name: "external:" + extPkg}
			ok = true
		} else if target, hitMod, found := resolveTSDirectBindingTarget(rc, bindings, modScope, fnName); found {
			if clsNode, pkg, okType := inferTSTargetReturnOrClassWithCache(rc, target, hitMod, bindings, modScope, cache); okType {
				cur = resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg}
				ok = true
			}
		} else if target, found := FindSameFileFuncUID(rc, file, callerQName, fnName, ""); found {
			if clsNode, pkg, okType := inferTSTargetReturnOrClassWithCache(rc, target, modScope, bindings, modScope, cache); okType {
				cur = resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg}
				ok = true
			}
		}
	} else {
		// Check if parts[0..k] starts with a namespace / static chain followed by a call (e.g. `z.string()`, `z.coerce.string()`, `ZodString.create()`).
		for i := 1; i < len(parts); i++ {
			if rawCall, isCall := stripCallSuffix(strings.TrimSpace(parts[i])); isCall {
				prefixRecv := strings.Join(parts[:i], ".")
				fnName := stripTSCallAndTypeArgs(rawCall)
				if target, hitMod, extPath, okNS := resolveTSStaticOrNamespaceTarget(rc, file, callerQName, bindings, modScope, prefixRecv, fnName, types, cache); okNS {
					if extPath != "" {
						cur = resolver.TypeInfo{Name: "external:" + extPath}
						ok = true
						startIdx = i + 1
						break
					}
					if clsNode, pkg, okType := inferTSTargetReturnOrClassWithCache(rc, target, hitMod, bindings, modScope, cache); okType {
						cur = resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: pkg}
						ok = true
						startIdx = i + 1
						break
					}
				}
				break
			}
		}
		if !ok {
			if first == "this" || first == "super" {
				enclosing := FindEnclosingClass(callerQName, localClassesByQName, rc)
				if enclosing.Name != "" {
					cur = resolver.TypeInfo{Name: enclosing.Name, QName: enclosing.QName, Package: pkgOrDefault(PackageScopePrefix(enclosing.QName), modScope)}
					ok = true
				}
			} else if info, found := resolver.LookupFlat(types, callerQName, first); found {
				cur = info
				ok = true
			} else if enclosingClsQName != "" {
				if info, found := resolver.LookupFlat(types, enclosingClsQName, first); found {
					cur = info
					ok = true
				}
			}
			if !ok && modScope != "" {
				if info, found := resolver.LookupFlat(types, modScope+"::<module>", first); found {
					cur = info
					ok = true
				}
			}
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
		if strings.HasPrefix(cur.Name, "external:") || IsBuiltinOrExternalReceiver("typescript", cur.Name) || isTSBuiltinType(cur.Name) {
			return cur, true
		}

		curPkg := pkgOrDefault(cur.Package, PackageScopePrefix(cur.QName))
		if curPkg == "" {
			curPkg = modScope
		}
		curBindings := bindings
		if rc != nil && curPkg != "" && curPkg != modScope {
			if pf := lookupTSFileByPathOrPkg(rc, curPkg, ""); pf != nil {
				curBindings = resolveTSBindingsForFile(rc, pf, cache)
			}
		}

		if rawCall, isCall := stripCallSuffix(fieldOrCall); isCall {
			methodName := stripTSCallAndTypeArgs(rawCall)
			typeName := stripTSPromiseWrapper(resolver.StripTypeDecorations(cur.Name))
			m, _, found := resolveTSMethodOnHierarchyWithCache(rc, curPkg, typeName, methodName, localClassesByName, curBindings, curPkg, cache)
			if !found {
				return resolver.TypeInfo{}, false
			}
			if strings.TrimSpace(m.ReturnType) == "this" {
				continue
			}
			mPkg := pkgOrDefault(PackageScopePrefix(m.QName), curPkg)
			nextCls, nextPkg, okType := inferTSTargetReturnOrClassWithCache(rc, m, mPkg, curBindings, mPkg, cache)
			if !okType {
				return resolver.TypeInfo{}, false
			}
			cur = resolver.TypeInfo{Name: nextCls.Name, QName: nextCls.QName, Package: nextPkg}
			continue
		}

		// Field / property access.
		if nextInfo, okFld := lookupTSFieldOnTypeOrAlias(rc, cur, curPkg, fieldOrCall, localClassesByQName, curBindings, cache); okFld {
			cur = nextInfo
			continue
		}
		return resolver.TypeInfo{}, false
	}

	return cur, true
}

func lookupTSFieldOnTypeOrAlias(
	rc *resolver.ResolutionContext,
	cur resolver.TypeInfo,
	curPkg, fieldName string,
	localClassesByQName map[string]parser.ParsedClass,
	bindings *tsBindings,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	typeName := stripTSPromiseWrapper(resolver.StripTypeDecorations(cur.Name))
	if localClassesByQName != nil {
		if cls, ok := localClassesByQName[cur.QName]; ok {
			for _, f := range cls.Fields {
				if f.Name == fieldName && f.Type != "" {
					return resolveTSFieldTypeInfo(rc, curPkg, f.Type, bindings), true
				}
			}
		}
	}
	if rc != nil && rc.View != nil && curPkg != "" && typeName != "" {
		// Check direct field and inherited bases via BFS.
		visited := make(map[string]struct{})
		queue := [][2]string{{curPkg, typeName}}
		for len(queue) > 0 {
			item := queue[0]
			queue = queue[1:]
			key := item[0] + "::" + item[1]
			if _, seen := visited[key]; seen {
				continue
			}
			visited[key] = struct{}{}
			for _, n := range rc.View.GetByQName(key + "::" + fieldName) {
				if n.Type != "" {
					return resolveTSFieldTypeInfo(rc, item[0], n.Type, bindings), true
				}
			}
			itemBindings := bindings
			if item[0] != "" && item[0] != curPkg {
				if pf := lookupTSFileByPathOrPkg(rc, item[0], ""); pf != nil {
					itemBindings = resolveTSBindingsForFile(rc, pf, cache)
				}
			}
			for _, base := range lookupTSBases(rc, item[0], item[1], nil) {
				bPkg, bName := resolveTSBaseRef(rc, item[0], base, nil, itemBindings, item[0])
				if bName != "" {
					queue = append(queue, [2]string{bPkg, bName})
				}
			}
		}

		// If cur is a TypeAlias (e.g. `$ZodRawIssue` -> `$ZodIssue` union of issue interfaces),
		// walk referenced type alias/interface members bounded to depth 4.
		if info, ok := lookupTSFieldAcrossTypeAlias(rc, curPkg, typeName, fieldName, bindings, cache); ok {
			return info, true
		}
	}
	return resolver.TypeInfo{}, false
}

func resolveTSFieldTypeInfo(rc *resolver.ResolutionContext, pkg, rawType string, bindings *tsBindings) resolver.TypeInfo {
	if isTSArrayTypeExpr(rawType) {
		return resolver.TypeInfo{Name: "Array", Package: pkg, Origin: resolver.OriginField, Confidence: 0.90}
	}
	base := stripTSPromiseWrapper(resolver.StripTypeDecorations(rawType))
	if clsNode, hitPkg, ok := resolveTSSymbolType(rc, bindings, pkg, base); ok {
		return resolver.TypeInfo{Name: clsNode.Name, QName: clsNode.QName, Package: hitPkg, Origin: resolver.OriginField, Confidence: 0.90}
	}
	return resolver.TypeInfo{Name: base, Package: pkg, Origin: resolver.OriginField, Confidence: 0.85}
}

func isTSArrayTypeExpr(rawType string) bool {
	s := strings.TrimSpace(rawType)
	s = strings.TrimPrefix(s, "readonly ")
	s = strings.TrimSpace(s)
	return strings.HasSuffix(s, "[]") || strings.HasPrefix(s, "Array<") || strings.HasPrefix(s, "ReadonlyArray<")
}

func matchTSMethodNode(nodes []graph.Node) (graph.Node, bool) {
	if len(nodes) == 0 {
		return graph.Node{}, false
	}
	if fn, ok, _ := FilterUniqueFunctionMatches(nodes, true, nil); ok {
		return fn, true
	}
	if fn, ok, _ := FilterUniqueFunctionMatches(nodes, false, nil); ok {
		return fn, true
	}
	var bestIface graph.Node
	for _, n := range nodes {
		if n.Kind != graph.KindFunction {
			continue
		}
		if !hasInterfaceMethodDecorator(n.Decorators) {
			return n, true
		}
		if bestIface.UID.IsZero() || (bestIface.ReturnType == "" && n.ReturnType != "") {
			bestIface = n
		}
	}
	if !bestIface.UID.IsZero() {
		return bestIface, true
	}
	return graph.Node{}, false
}

func resolveTSInlineObjectPropType(
	rc *resolver.ResolutionContext,
	target graph.Node,
	modPkg, propName string,
	line uint32,
	bindings *tsBindings,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	ret := strings.TrimSpace(target.ReturnType)
	if !strings.HasPrefix(ret, "{") || !strings.HasSuffix(ret, "}") {
		return resolver.TypeInfo{}, false
	}
	inner := ret[1 : len(ret)-1]
	depth := 0
	start := 0
	var fields []string
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(', '[', '<', '{':
			depth++
		case ')', ']', '>', '}':
			if depth > 0 {
				depth--
			}
		case ';', ',':
			if depth == 0 {
				fields = append(fields, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(inner[start:]); tail != "" {
		fields = append(fields, tail)
	}
	targetBindings := bindings
	if target.File != "" {
		if pf := rc.LookupFile(target.File); pf != nil {
			targetBindings = resolveTSBindingsForFile(rc, pf, cache)
		}
	}
	pkg := pkgOrDefault(PackageScopePrefix(target.QName), modPkg)
	for _, fld := range fields {
		colon := strings.IndexByte(fld, ':')
		if colon <= 0 {
			continue
		}
		k := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(fld[:colon]), "?"))
		if k == propName {
			valType := strings.TrimSpace(fld[colon+1:])
			info := resolveTSFieldTypeInfo(rc, pkg, valType, targetBindings)
			info.Line = line
			return info, true
		}
	}
	return resolver.TypeInfo{}, false
}

func lookupTSFieldAcrossTypeAlias(
	rc *resolver.ResolutionContext,
	startPkg, startName, fieldName string,
	bindings *tsBindings,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	if rc == nil || rc.View == nil || startName == "" {
		return resolver.TypeInfo{}, false
	}
	var isAlias bool
	for _, n := range rc.View.GetByQName(startPkg + "::" + startName) {
		if n.Kind == graph.KindTypeAlias {
			isAlias = true
			break
		}
	}
	if !isAlias {
		return resolver.TypeInfo{}, false
	}
	type item struct {
		pkg   string
		name  string
		depth int
	}
	visited := make(map[string]struct{})
	queue := []item{{pkg: startPkg, name: startName, depth: 0}}
	var matchedTypes []resolver.TypeInfo

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > 4 {
			continue
		}
		key := cur.pkg + "::" + cur.name
		if _, seen := visited[key]; seen {
			continue
		}
		visited[key] = struct{}{}

		// Check if this is an interface/class with the field.
		for _, n := range rc.View.GetByQName(key + "::" + fieldName) {
			if n.Type != "" {
				matchedTypes = append(matchedTypes, resolveTSFieldTypeInfo(rc, cur.pkg, n.Type, bindings))
			}
		}

		// Expand TypeAlias underlying text and TypeParams defaults.
		var aliasTexts []string
		for _, n := range rc.View.GetByQName(key) {
			if n.Kind == graph.KindTypeAlias && n.Type != "" {
				aliasTexts = append(aliasTexts, n.Type)
			}
		}
		if pf := lookupTSFileByPathOrPkg(rc, cur.pkg, ""); pf != nil {
			for _, ta := range pf.TypeAliases {
				if ta.Name == cur.name {
					aliasTexts = append(aliasTexts, ta.TypeParams...)
				}
			}
		}
		for _, txt := range aliasTexts {
			for _, tok := range extractTSIdentTokens(txt) {
				if tok == cur.name || isJSBuiltin(tok) {
					continue
				}
				switch tok {
				case "string", "number", "boolean", "bigint", "symbol", "void", "never", "unknown", "any", "null", "undefined", "object", "extends", "infer", "keyof", "typeof", "readonly":
					continue
				}
				if _, seen := visited[cur.pkg+"::"+tok]; !seen {
					queue = append(queue, item{pkg: cur.pkg, name: tok, depth: cur.depth + 1})
				}
			}
		}
	}

	if len(matchedTypes) == 0 {
		return resolver.TypeInfo{}, false
	}
	first := matchedTypes[0]
	for _, mt := range matchedTypes[1:] {
		if mt.Name != first.Name {
			return resolver.TypeInfo{}, false
		}
	}
	return first, true
}

func extractTSIdentTokens(s string) []string {
	var out []string
	start := -1
	for i := 0; i <= len(s); i++ {
		var isIdent bool
		if i < len(s) {
			c := s[i]
			isIdent = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$' || (start >= 0 && c >= '0' && c <= '9')
		}
		if isIdent {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out = append(out, s[start:i])
			start = -1
		}
	}
	return out
}

func inferTSCallbackArgParamType(
	rc *resolver.ResolutionContext,
	file *parser.ParsedFile,
	lv parser.ParsedLocalVar,
	flatTypes map[string]resolver.TypeInfo,
	modScope string,
	bindings *tsBindings,
	localClassesByName map[string]parser.ParsedClass,
	localClassesByQName map[string]parser.ParsedClass,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	if rc == nil || lv.InitCallee == "" {
		return resolver.TypeInfo{}, false
	}
	realScope := strings.TrimSuffix(lv.ScopeQName, "::<cb>")
	argIdx := int(lv.ResultIndex / 16)
	pIdx := int(lv.ResultIndex % 16)

	var targetFn graph.Node
	var found bool
	if lv.InitReceiver == "" {
		if t, ok := FindSameFileFuncUID(rc, file, realScope, lv.InitCallee, ""); ok {
			targetFn = t
			found = true
		} else if t, _, ok := resolveTSDirectBindingTarget(rc, bindings, modScope, lv.InitCallee); ok {
			targetFn = t
			found = true
		}
	} else if t, _, _, okNS := resolveTSStaticOrNamespaceTarget(rc, file, realScope, bindings, modScope, lv.InitReceiver, lv.InitCallee, flatTypes, cache); okNS && !t.UID.IsZero() {
		targetFn = t
		found = true
	} else if recvInfo, okRecv := lookupTSReceiverType(rc, file, realScope, "", lv.InitReceiver, flatTypes, localClassesByName, localClassesByQName, bindings, modScope, cache); okRecv {
		recvPkg := pkgOrDefault(recvInfo.Package, modScope)
		recvType := stripTSPromiseWrapper(resolver.StripTypeDecorations(recvInfo.Name))
		if m, _, okM := resolveTSMethodOnHierarchyWithCache(rc, recvPkg, recvType, lv.InitCallee, localClassesByName, bindings, modScope, cache); okM {
			targetFn = m
			found = true
		}
	}
	if !found || argIdx >= len(targetFn.Params) {
		return resolver.TypeInfo{}, false
	}
	cbTypeExpr := strings.TrimSpace(targetFn.Params[argIdx].Type)
	if cbTypeExpr == "" {
		return resolver.TypeInfo{}, false
	}
	fnPkg := pkgOrDefault(PackageScopePrefix(targetFn.QName), modScope)
	fnBindings := bindings
	if targetFn.File != "" {
		if pf := rc.LookupFile(targetFn.File); pf != nil {
			fnBindings = resolveTSBindingsForFile(rc, pf, cache)
		}
	}
	if lv.DestructuredProp != "" {
		if paramType := extractTSInlineFnParamType(cbTypeExpr, pIdx); paramType != "" {
			if p := lookupTSTargetFirstTypeParam(rc, targetFn); p != "" && strings.TrimSpace(paramType) == p {
				return resolveTSTypeExprToInfo(rc, lv.DestructuredProp, modScope, bindings, lv.Line)
			}
		}
	}
	return resolveTSCallbackParamAtIndex(rc, cbTypeExpr, pIdx, fnPkg, fnBindings, lv.Line, cache)
}

func lookupTSTargetFirstTypeParam(rc *resolver.ResolutionContext, targetFn graph.Node) string {
	if rc == nil || targetFn.File == "" {
		return ""
	}
	pf := rc.LookupFile(targetFn.File)
	if pf == nil {
		return ""
	}
	for _, fn := range pf.Functions {
		if fn.QName == targetFn.QName && len(fn.TypeParams) > 0 {
			fields := strings.Fields(fn.TypeParams[0])
			if len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return ""
}

func inferTSReturnCallbackParamType(
	rc *resolver.ResolutionContext,
	file *parser.ParsedFile,
	lv parser.ParsedLocalVar,
	modScope string,
	bindings *tsBindings,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	realScope := strings.TrimSuffix(lv.ScopeQName, "::<retcb>")
	pIdx := int(lv.ResultIndex)
	for _, fn := range file.Functions {
		if fn.QName == realScope && fn.ReturnType != "" {
			return resolveTSCallbackParamAtIndex(rc, fn.ReturnType, pIdx, modScope, bindings, lv.Line, cache)
		}
	}
	return resolver.TypeInfo{}, false
}

func resolveTSCallbackParamAtIndex(
	rc *resolver.ResolutionContext,
	fnTypeExpr string,
	pIdx int,
	pkg string,
	bindings *tsBindings,
	line uint32,
	cache map[string]*tsBindings,
) (resolver.TypeInfo, bool) {
	// 1. Inline function type: `(arg: Foo, ctx: Bar) => Baz`
	if paramType := extractTSInlineFnParamType(fnTypeExpr, pIdx); paramType != "" {
		return resolveTSTypeExprToInfo(rc, paramType, pkg, bindings, line)
	}
	// 2. Named interface with `<call>` signature or type alias: e.g. `errors.$ZodErrorMap` or `ModeWriter`
	cleanType := stripTSPromiseWrapper(resolver.StripTypeDecorations(fnTypeExpr))
	if clsNode, hitPkg, ok := resolveTSSymbolType(rc, bindings, pkg, cleanType); ok {
		typeBindings := bindings
		if clsNode.File != "" {
			if pf := rc.LookupFile(clsNode.File); pf != nil {
				typeBindings = resolveTSBindingsForFile(rc, pf, cache)
			}
		}
		if clsNode.Kind == graph.KindInterface && rc != nil && rc.View != nil {
			for _, n := range rc.View.GetByQName(clsNode.QName + "::<call>") {
				if pIdx < len(n.Params) && n.Params[pIdx].Type != "" {
					return resolveTSTypeExprToInfo(rc, n.Params[pIdx].Type, hitPkg, typeBindings, line)
				}
			}
		}
		if clsNode.Kind == graph.KindTypeAlias && clsNode.Type != "" {
			if paramType := extractTSInlineFnParamType(clsNode.Type, pIdx); paramType != "" {
				return resolveTSTypeExprToInfo(rc, paramType, hitPkg, typeBindings, line)
			}
		}
	}
	return resolver.TypeInfo{}, false
}

func resolveTSTypeExprToInfo(rc *resolver.ResolutionContext, typeExpr, pkg string, bindings *tsBindings, line uint32) (resolver.TypeInfo, bool) {
	base := stripTSPromiseWrapper(resolver.StripTypeDecorations(typeExpr))
	if base == "" {
		return resolver.TypeInfo{}, false
	}
	if clsNode, hitPkg, ok := resolveTSSymbolType(rc, bindings, pkg, base); ok {
		return resolver.TypeInfo{
			Name:       clsNode.Name,
			QName:      clsNode.QName,
			Package:    hitPkg,
			Origin:     resolver.OriginParameter,
			Confidence: 0.94,
			Line:       line,
		}, true
	}
	if IsBuiltinOrExternalReceiver("typescript", base) || isTSBuiltinType(base) {
		return resolver.TypeInfo{
			Name:       base,
			Package:    pkg,
			Origin:     resolver.OriginParameter,
			Confidence: 0.90,
			Line:       line,
		}, true
	}
	return resolver.TypeInfo{}, false
}

func extractTSInlineFnParamType(sig string, pIdx int) string {
	s := strings.TrimSpace(sig)
	if !strings.HasPrefix(s, "(") {
		return ""
	}
	depth := 0
	closeIdx := -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 || !strings.HasPrefix(strings.TrimSpace(s[closeIdx+1:]), "=>") {
		return ""
	}
	paramSection := strings.TrimSpace(s[1:closeIdx])
	if paramSection == "" {
		return ""
	}
	var params []string
	var cur strings.Builder
	pDepth := 0
	for i := 0; i < len(paramSection); i++ {
		c := paramSection[i]
		switch c {
		case '(', '[', '<', '{':
			pDepth++
		case ')', ']', '>', '}':
			if pDepth > 0 {
				pDepth--
			}
		case ',':
			if pDepth == 0 {
				params = append(params, strings.TrimSpace(cur.String()))
				cur.Reset()
				continue
			}
		}
		cur.WriteByte(c)
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		params = append(params, tail)
	}
	if pIdx < 0 || pIdx >= len(params) {
		return ""
	}
	p := params[pIdx]
	colon := -1
	cDepth := 0
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '(', '[', '<', '{':
			cDepth++
		case ')', ']', '>', '}':
			if cDepth > 0 {
				cDepth--
			}
		case ':':
			if cDepth == 0 {
				colon = i
			}
		}
		if colon >= 0 {
			break
		}
	}
	if colon < 0 {
		return ""
	}
	return strings.TrimSpace(p[colon+1:])
}

func isTSExternalSymbol(bindings *tsBindings, name string) (string, bool) {
	if bindings == nil || name == "" {
		return "", false
	}
	if nb, ok := bindings.Namespaces[name]; ok && nb.IsExternal {
		return nb.ImportPath, true
	}
	sbs := bindings.Symbols[name]
	if len(sbs) == 0 {
		return "", false
	}
	var extPath string
	for _, sb := range sbs {
		if !sb.IsExternal {
			return "", false
		}
		if extPath == "" {
			extPath = sb.ImportPath
		}
	}
	return extPath, extPath != ""
}

func isTSExternalCallChain(recv string, bindings *tsBindings) (string, bool) {
	if bindings == nil || recv == "" {
		return "", false
	}
	top := stripTSCallAndTypeArgs(topSegment(strings.TrimSpace(recv)))
	if top == "" {
		return "", false
	}
	return isTSExternalSymbol(bindings, top)
}

func stripTSCallAndTypeArgs(seg string) string {
	s := strings.TrimSpace(strings.TrimRight(seg, "?!"))
	if paren := strings.IndexByte(s, '('); paren >= 0 {
		s = strings.TrimSpace(s[:paren])
	}
	if lt := strings.IndexByte(s, '<'); lt >= 0 {
		s = strings.TrimSpace(s[:lt])
	}
	return s
}

func splitTSReceiverChain(recv string) []string {
	s := strings.TrimSpace(recv)
	if s == "" {
		return nil
	}
	var parts []string
	paren, bracket, angle := 0, 0, 0
	var quote byte
	escaped := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			quote = c
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '[':
			bracket++
		case ']':
			if bracket > 0 {
				bracket--
			}
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '.':
			if paren == 0 && bracket == 0 && angle == 0 {
				if seg := strings.TrimSpace(s[start:i]); seg != "" {
					parts = append(parts, seg)
				}
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}
