package lang

import (
	"context"
	"errors"
	"fmt"
	"go/token"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/parser"
	"github.com/roshankumar0036singh/gographctx/internal/parser/treesitter"
)

// ErrNilTreeSitterManager indicates a GoParser was constructed with a nil treesitter.Manager.
var ErrNilTreeSitterManager = errors.New("lang: nil treesitter manager")

// GoParser extracts structural symbols, types, imports, package variables,
// and call sites from Go source files using compiled-in gotreesitter grammars.
type GoParser struct {
	mgr *treesitter.Manager
}

// NewGoParser constructs a Go LanguageParser backed by mgr.
func NewGoParser(mgr *treesitter.Manager) (*GoParser, error) {
	if mgr == nil {
		return nil, ErrNilTreeSitterManager
	}
	return &GoParser{mgr: mgr}, nil
}

// Language returns the canonical language name ("go").
func (p *GoParser) Language() string {
	return treesitter.LangGo
}

// Extensions returns the file extensions handled by GoParser ([".go"]).
func (p *GoParser) Extensions() []string {
	return treesitter.ExtensionsForLanguage(treesitter.LangGo)
}

// Parse parses a Go source file in a single AST pass and returns a ParsedFile.
func (p *GoParser) Parse(ctx context.Context, path string, source []byte) (*parser.ParsedFile, error) {
	if p == nil || p.mgr == nil {
		return nil, ErrNilTreeSitterManager
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pt, err := p.mgr.ParseContext(ctx, treesitter.LangGo, source)
	if err != nil {
		return nil, err
	}
	defer pt.Release()

	root := pt.RootNode()
	lang := pt.Grammar

	out := &parser.ParsedFile{
		Path:        path,
		Language:    treesitter.LangGo,
		ContentHash: ComputeContentHash(source),
		LineCount:   CountLines(source),
	}
	if root == nil {
		return out, nil
	}

	if pt.HasError() {
		out.HasSyntaxErrors = true
		out.ParseErrors = CollectSyntaxErrors(root, lang, maxCollectedSyntaxErrors)
	}

	out.Package = extractGoPackageName(root, source, lang)
	scope := DeriveModuleScope(path, out.Package)
	pkgInitCaller := JoinQName(scope, "<package_init>")
	isTest := strings.HasSuffix(strings.ToLower(strings.TrimSpace(path)), "_test.go")

	ext := &goExtractor{
		path:          path,
		scope:         scope,
		pkgInitCaller: pkgInitCaller,
		isTestFile:    isTest,
		src:           source,
		lang:          lang,
		out:           out,
	}
	ext.walkTopLevel(root)

	return out, nil
}

type goExtractor struct {
	path          string
	scope         string
	pkgInitCaller string
	isTestFile    bool
	src           []byte
	lang          *gotreesitter.Language
	out           *parser.ParsedFile
}

func extractGoPackageName(root *gotreesitter.Node, src []byte, lang *gotreesitter.Language) string {
	count := root.NamedChildCount()
	for i := 0; i < count; i++ {
		child := root.NamedChild(i)
		if child == nil || child.Type(lang) != "package_clause" {
			continue
		}
		if nameNode := child.ChildByFieldName("name", lang); nameNode != nil {
			return strings.TrimSpace(nameNode.Text(src))
		}
		for j := 0; j < child.NamedChildCount(); j++ {
			nc := child.NamedChild(j)
			if nc != nil && nc.Type(lang) == "package_identifier" {
				return strings.TrimSpace(nc.Text(src))
			}
		}
	}
	return ""
}

func (e *goExtractor) walkTopLevel(root *gotreesitter.Node) {
	count := root.NamedChildCount()
	for i := 0; i < count; i++ {
		node := root.NamedChild(i)
		if node == nil {
			continue
		}
		switch node.Type(e.lang) {
		case "import_declaration":
			e.extractImports(node)
		case "const_declaration":
			e.extractValueDeclaration(node, true)
		case "var_declaration":
			e.extractValueDeclaration(node, false)
		case "type_declaration":
			e.extractTypeDeclaration(node)
		case "function_declaration":
			e.extractFunction(node)
		case "method_declaration":
			e.extractMethod(node)
		}
	}
}

func (e *goExtractor) extractImports(decl *gotreesitter.Node) {
	count := decl.NamedChildCount()
	for i := 0; i < count; i++ {
		child := decl.NamedChild(i)
		if child == nil {
			continue
		}
		switch child.Type(e.lang) {
		case "import_spec":
			e.extractImportSpec(child)
		case "import_spec_list":
			for j := 0; j < child.NamedChildCount(); j++ {
				spec := child.NamedChild(j)
				if spec != nil && spec.Type(e.lang) == "import_spec" {
					e.extractImportSpec(spec)
				}
			}
		}
	}
}

func (e *goExtractor) extractImportSpec(spec *gotreesitter.Node) {
	pathNode := spec.ChildByFieldName("path", e.lang)
	if pathNode == nil {
		for i := spec.NamedChildCount() - 1; i >= 0; i-- {
			nc := spec.NamedChild(i)
			if nc != nil {
				typ := nc.Type(e.lang)
				if typ == "interpreted_string_literal" || typ == "raw_string_literal" {
					pathNode = nc
					break
				}
			}
		}
	}
	if pathNode == nil {
		return
	}

	rawPath := strings.TrimSpace(pathNode.Text(e.src))
	unquoted, err := strconv.Unquote(rawPath)
	if err != nil {
		unquoted = strings.Trim(rawPath, "\"`")
	}

	var alias string
	if nameNode := spec.ChildByFieldName("name", e.lang); nameNode != nil {
		alias = strings.TrimSpace(nameNode.Text(e.src))
	} else {
		for i := 0; i < spec.NamedChildCount(); i++ {
			nc := spec.NamedChild(i)
			if nc == nil || nc == pathNode {
				continue
			}
			switch nc.Type(e.lang) {
			case "package_identifier", "dot", "blank_identifier":
				alias = strings.TrimSpace(nc.Text(e.src))
			}
			if alias != "" {
				break
			}
		}
	}

	e.out.Imports = append(e.out.Imports, parser.ParsedImport{
		Path:       unquoted,
		Alias:      alias,
		Line:       NodeStartLine(spec),
		IsWildcard: alias == ".",
		IsRelative: strings.HasPrefix(unquoted, "./") || strings.HasPrefix(unquoted, "../") || unquoted == ".",
	})
}

func (e *goExtractor) extractValueDeclaration(decl *gotreesitter.Node, isConst bool) {
	declDoc := LeadingDocComment(decl, e.src, e.lang)
	var specs []*gotreesitter.Node

	for i := 0; i < decl.NamedChildCount(); i++ {
		child := decl.NamedChild(i)
		if child == nil {
			continue
		}
		typ := child.Type(e.lang)
		switch typ {
		case "var_spec", "const_spec":
			specs = append(specs, child)
		case "var_spec_list", "const_spec_list":
			for j := 0; j < child.NamedChildCount(); j++ {
				sc := child.NamedChild(j)
				if sc != nil && (sc.Type(e.lang) == "var_spec" || sc.Type(e.lang) == "const_spec") {
					specs = append(specs, sc)
				}
			}
		}
	}

	singleSpec := len(specs) == 1
	for _, spec := range specs {
		e.extractValueSpec(spec, isConst, declDoc, singleSpec)
	}
}

func (e *goExtractor) extractValueSpec(spec *gotreesitter.Node, isConst bool, declDoc string, useDeclDoc bool) {
	doc := LeadingDocComment(spec, e.src, e.lang)
	if doc == "" && useDeclDoc {
		doc = declDoc
	}

	names := ChildrenByField(spec, "name", e.lang)
	if len(names) == 0 {
		for i := 0; i < spec.NamedChildCount(); i++ {
			nc := spec.NamedChild(i)
			if nc != nil && nc.Type(e.lang) == "identifier" {
				names = append(names, nc)
			}
		}
	}

	var typeStr string
	typeNode := spec.ChildByFieldName("type", e.lang)
	if typeNode != nil {
		typeStr = CollapseWhitespace(typeNode.Text(e.src))
	}

	var varQNames []string
	for _, id := range names {
		name := strings.TrimSpace(id.Text(e.src))
		if name == "" || name == "_" {
			continue
		}
		vq := JoinQName(e.scope, name)
		varQNames = append(varQNames, vq)
		e.out.Variables = append(e.out.Variables, parser.ParsedVariable{
			Name:      name,
			QName:     vq,
			Type:      typeStr,
			StartLine: NodeStartLine(spec),
			EndLine:   NodeEndLine(spec),
			Exported:  token.IsExported(name),
			IsConst:   isConst,
			Docstring: doc,
		})
	}
	if typeNode != nil {
		enc := e.pkgInitCaller
		if len(varQNames) == 1 {
			enc = varQNames[0]
		}
		e.collectGoTypeRefs(typeNode, enc)
	}

	if valueNode := spec.ChildByFieldName("value", e.lang); valueNode != nil {
		if !isConst {
			e.recordGoLocalVarSpec(spec, "")
		}
		e.walkGoBody(valueNode, e.pkgInitCaller, false, false)
	}
}

func (e *goExtractor) extractTypeDeclaration(decl *gotreesitter.Node) {
	declDoc := LeadingDocComment(decl, e.src, e.lang)
	var specs []*gotreesitter.Node
	for i := 0; i < decl.NamedChildCount(); i++ {
		child := decl.NamedChild(i)
		if child == nil {
			continue
		}
		typ := child.Type(e.lang)
		if typ == "type_spec" || typ == "type_alias" {
			specs = append(specs, child)
		}
	}

	singleSpec := len(specs) == 1
	for _, spec := range specs {
		doc := LeadingDocComment(spec, e.src, e.lang)
		if doc == "" && singleSpec {
			doc = declDoc
		}
		if spec.Type(e.lang) == "type_alias" {
			e.extractTypeAlias(spec, doc)
		} else {
			e.extractTypeSpec(spec, doc)
		}
	}
}

func (e *goExtractor) extractTypeAlias(spec *gotreesitter.Node, doc string) {
	nameNode := spec.ChildByFieldName("name", e.lang)
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Text(e.src))
	if name == "" {
		return
	}
	var underlying string
	typeNode := spec.ChildByFieldName("type", e.lang)
	if typeNode != nil {
		underlying = CollapseWhitespace(typeNode.Text(e.src))
	}
	qname := JoinQName(e.scope, name)
	e.out.TypeAliases = append(e.out.TypeAliases, parser.ParsedTypeAlias{
		Name:           name,
		QName:          qname,
		UnderlyingType: underlying,
		StartLine:      NodeStartLine(spec),
		EndLine:        NodeEndLine(spec),
		Exported:       token.IsExported(name),
		TypeParams:     e.extractTypeParams(spec.ChildByFieldName("type_parameters", e.lang)),
		Docstring:      doc,
	})
	if typeNode != nil {
		e.collectGoTypeRefs(typeNode, qname)
	}
}

func (e *goExtractor) extractTypeSpec(spec *gotreesitter.Node, doc string) {
	nameNode := spec.ChildByFieldName("name", e.lang)
	typeNode := spec.ChildByFieldName("type", e.lang)
	if nameNode == nil || typeNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Text(e.src))
	if name == "" {
		return
	}
	qname := JoinQName(e.scope, name)
	typeParams := e.extractTypeParams(spec.ChildByFieldName("type_parameters", e.lang))

	switch typeNode.Type(e.lang) {
	case "struct_type":
		cls := parser.ParsedClass{
			Name:       name,
			QName:      qname,
			Kind:       graph.KindStruct,
			StartLine:  NodeStartLine(spec),
			EndLine:    NodeEndLine(spec),
			Exported:   token.IsExported(name),
			TypeParams: typeParams,
			Docstring:  doc,
		}
		e.populateStructMembers(&cls, typeNode)
		e.out.Classes = append(e.out.Classes, cls)
		e.collectGoTypeRefs(typeNode, qname)

	case "interface_type":
		cls := parser.ParsedClass{
			Name:       name,
			QName:      qname,
			Kind:       graph.KindInterface,
			StartLine:  NodeStartLine(spec),
			EndLine:    NodeEndLine(spec),
			Exported:   token.IsExported(name),
			TypeParams: typeParams,
			Docstring:  doc,
		}
		e.populateInterfaceMembers(&cls, typeNode)
		e.out.Classes = append(e.out.Classes, cls)
		e.collectGoTypeRefs(typeNode, qname)

	default:
		e.out.TypeAliases = append(e.out.TypeAliases, parser.ParsedTypeAlias{
			Name:           name,
			QName:          qname,
			UnderlyingType: CollapseWhitespace(typeNode.Text(e.src)),
			StartLine:      NodeStartLine(spec),
			EndLine:        NodeEndLine(spec),
			Exported:       token.IsExported(name),
			TypeParams:     typeParams,
			Docstring:      doc,
		})
		e.collectGoTypeRefs(typeNode, qname)
	}
}

func (e *goExtractor) populateStructMembers(cls *parser.ParsedClass, structNode *gotreesitter.Node) {
	for i := 0; i < structNode.NamedChildCount(); i++ {
		listNode := structNode.NamedChild(i)
		if listNode == nil || listNode.Type(e.lang) != "field_declaration_list" {
			continue
		}
		for j := 0; j < listNode.NamedChildCount(); j++ {
			fd := listNode.NamedChild(j)
			if fd == nil || fd.Type(e.lang) != "field_declaration" {
				continue
			}
			fieldNames := ChildrenByField(fd, "name", e.lang)
			typeNode := fd.ChildByFieldName("type", e.lang)
			if len(fieldNames) == 0 {
				// Embedded struct field (e.g. Base, *alias.Client, Box[T]).
				if typeNode != nil {
					if base := normalizeGoEmbeddedType(typeNode.Text(e.src)); base != "" {
						cls.Bases = append(cls.Bases, base)
					}
				}
				continue
			}

			var typeStr string
			if typeNode != nil {
				typeStr = CollapseWhitespace(typeNode.Text(e.src))
			}
			doc := LeadingDocComment(fd, e.src, e.lang)
			var tagDecorators []string
			if tagNode := fd.ChildByFieldName("tag", e.lang); tagNode != nil {
				tagDecorators = append(tagDecorators, strings.TrimSpace(tagNode.Text(e.src)))
			}

			for _, fn := range fieldNames {
				fname := strings.TrimSpace(fn.Text(e.src))
				if fname == "" {
					continue
				}
				cls.Fields = append(cls.Fields, parser.ParsedField{
					Name:       fname,
					QName:      JoinQName(cls.QName, fname),
					Type:       typeStr,
					StartLine:  NodeStartLine(fd),
					EndLine:    NodeEndLine(fd),
					Exported:   token.IsExported(fname),
					Decorators: append([]string(nil), tagDecorators...),
					Docstring:  doc,
				})
			}
		}
	}
}

func (e *goExtractor) populateInterfaceMembers(cls *parser.ParsedClass, ifaceNode *gotreesitter.Node) {
	for i := 0; i < ifaceNode.NamedChildCount(); i++ {
		elem := ifaceNode.NamedChild(i)
		if elem == nil {
			continue
		}
		switch elem.Type(e.lang) {
		case "type_elem", "constraint_elem":
			// Single non-negated type references represent embedded interfaces;
			// multi-term unions and approximation constraints (~T) are preserved as
			// constraints so Bases stays limited to embedded interface types.
			if elem.NamedChildCount() == 1 {
				child := elem.NamedChild(0)
				if child != nil {
					switch child.Type(e.lang) {
					case "type_identifier", "qualified_type", "generic_type":
						if base := normalizeGoEmbeddedType(child.Text(e.src)); base != "" {
							cls.Bases = append(cls.Bases, base)
						}
						continue
					}
				}
			}
			if constraint := CollapseWhitespace(elem.Text(e.src)); constraint != "" {
				cls.Decorators = append(cls.Decorators, "go:constraint:"+constraint)
			}

		case "method_elem":
			nameNode := elem.ChildByFieldName("name", e.lang)
			if nameNode == nil {
				continue
			}
			mname := strings.TrimSpace(nameNode.Text(e.src))
			if mname == "" {
				continue
			}
			params := e.extractParameters(elem.ChildByFieldName("parameters", e.lang))
			retType := e.extractReturnType(elem.ChildByFieldName("result", e.lang))
			e.out.Functions = append(e.out.Functions, parser.ParsedFunction{
				Name:         mname,
				QName:        JoinQName(cls.QName, mname),
				Kind:         graph.KindFunction,
				Receiver:     cls.Name,
				ReceiverType: cls.Name,
				StartLine:    NodeStartLine(elem),
				EndLine:      NodeEndLine(elem),
				Params:       params,
				ReturnType:   retType,
				Signature:    formatGoSignature("", mname, params, retType),
				Exported:     token.IsExported(mname),
				IsMethod:     true,
				Decorators:   []string{"go:interface_method"},
				Docstring:    LeadingDocComment(elem, e.src, e.lang),
			})
		}
	}
}

func (e *goExtractor) extractFunction(fnNode *gotreesitter.Node) {
	nameNode := fnNode.ChildByFieldName("name", e.lang)
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Text(e.src))
	if name == "" {
		return
	}

	params := e.extractParameters(fnNode.ChildByFieldName("parameters", e.lang))
	retType := e.extractReturnType(fnNode.ChildByFieldName("result", e.lang))
	typeParams := e.extractTypeParams(fnNode.ChildByFieldName("type_parameters", e.lang))
	qname := JoinQName(e.scope, name)
	body := fnNode.ChildByFieldName("body", e.lang)

	var decorators []string
	if name == "init" {
		decorators = append(decorators, "go:init")
	}
	if e.isTestFile {
		if testTag := goTestKindDecorator(name); testTag != "" {
			decorators = append(decorators, testTag)
		}
	}

	e.out.Functions = append(e.out.Functions, parser.ParsedFunction{
		Name:       name,
		QName:      qname,
		Kind:       graph.KindFunction,
		StartLine:  NodeStartLine(fnNode),
		EndLine:    NodeEndLine(fnNode),
		Params:     params,
		ReturnType: retType,
		Signature:  formatGoSignature("", name, params, retType),
		TypeParams: typeParams,
		Exported:   token.IsExported(name),
		Decorators: decorators,
		Docstring:  LeadingDocComment(fnNode, e.src, e.lang),
		Complexity: computeGoComplexity(body, e.lang, e.src),
	})

	e.collectGoTypeRefs(fnNode.ChildByFieldName("type_parameters", e.lang), qname)
	e.collectGoTypeRefs(fnNode.ChildByFieldName("parameters", e.lang), qname)
	e.collectGoTypeRefs(fnNode.ChildByFieldName("result", e.lang), qname)

	if body != nil {
		e.collectCalls(body, qname)
	}
}

func (e *goExtractor) extractMethod(mNode *gotreesitter.Node) {
	nameNode := mNode.ChildByFieldName("name", e.lang)
	if nameNode == nil {
		return
	}
	name := strings.TrimSpace(nameNode.Text(e.src))
	if name == "" {
		return
	}

	recvRaw, recvBase, recvVar := e.extractReceiver(mNode.ChildByFieldName("receiver", e.lang))
	params := e.extractParameters(mNode.ChildByFieldName("parameters", e.lang))
	retType := e.extractReturnType(mNode.ChildByFieldName("result", e.lang))
	qname := JoinQName(e.scope, recvBase, name)
	body := mNode.ChildByFieldName("body", e.lang)

	if recvVar != "" && recvRaw != "" {
		e.out.LocalVars = append(e.out.LocalVars, parser.ParsedLocalVar{
			ScopeQName:   qname,
			Name:         recvVar,
			ExplicitType: recvRaw,
			Line:         NodeStartLine(mNode),
		})
	}

	e.out.Functions = append(e.out.Functions, parser.ParsedFunction{
		Name:         name,
		QName:        qname,
		Kind:         graph.KindFunction,
		Receiver:     recvRaw,
		ReceiverType: recvBase,
		StartLine:    NodeStartLine(mNode),
		EndLine:      NodeEndLine(mNode),
		Params:       params,
		ReturnType:   retType,
		Signature:    formatGoSignature(recvRaw, name, params, retType),
		Exported:     token.IsExported(name),
		IsMethod:     true,
		Docstring:    LeadingDocComment(mNode, e.src, e.lang),
		Complexity:   computeGoComplexity(body, e.lang, e.src),
	})

	e.collectGoTypeRefs(mNode.ChildByFieldName("receiver", e.lang), qname)
	e.collectGoTypeRefs(mNode.ChildByFieldName("parameters", e.lang), qname)
	e.collectGoTypeRefs(mNode.ChildByFieldName("result", e.lang), qname)

	if body != nil {
		e.collectCalls(body, qname)
	}
}

func (e *goExtractor) extractReceiver(recvList *gotreesitter.Node) (rawType, baseType, varName string) {
	if recvList == nil {
		return "", "", ""
	}
	for i := 0; i < recvList.NamedChildCount(); i++ {
		pd := recvList.NamedChild(i)
		if pd == nil || pd.Type(e.lang) != "parameter_declaration" {
			continue
		}
		typeNode := pd.ChildByFieldName("type", e.lang)
		if typeNode == nil {
			continue
		}
		if nameNode := pd.ChildByFieldName("name", e.lang); nameNode != nil {
			varName = strings.TrimSpace(nameNode.Text(e.src))
		}
		rawType = CollapseWhitespace(typeNode.Text(e.src))
		baseType = stripGoReceiverType(rawType)
		return rawType, baseType, varName
	}
	return "", "", ""
}

func (e *goExtractor) extractParameters(paramList *gotreesitter.Node) []graph.Param {
	if paramList == nil {
		return nil
	}
	var out []graph.Param
	for i := 0; i < paramList.NamedChildCount(); i++ {
		pd := paramList.NamedChild(i)
		if pd == nil {
			continue
		}
		switch pd.Type(e.lang) {
		case "parameter_declaration":
			typeNode := pd.ChildByFieldName("type", e.lang)
			var typeStr string
			if typeNode != nil {
				typeStr = CollapseWhitespace(typeNode.Text(e.src))
			}
			names := ChildrenByField(pd, "name", e.lang)
			if len(names) == 0 {
				if typeStr != "" {
					out = append(out, graph.Param{Type: typeStr})
				}
				continue
			}
			for _, id := range names {
				out = append(out, graph.Param{
					Name: strings.TrimSpace(id.Text(e.src)),
					Type: typeStr,
				})
			}

		case "variadic_parameter_declaration":
			typeNode := pd.ChildByFieldName("type", e.lang)
			var typeStr string
			if typeNode != nil {
				typeStr = "..." + CollapseWhitespace(typeNode.Text(e.src))
			}
			nameNode := pd.ChildByFieldName("name", e.lang)
			var pName string
			if nameNode != nil {
				pName = strings.TrimSpace(nameNode.Text(e.src))
			}
			out = append(out, graph.Param{
				Name: pName,
				Type: typeStr,
			})
		}
	}
	return out
}

func (e *goExtractor) extractReturnType(resultNode *gotreesitter.Node) string {
	if resultNode == nil {
		return ""
	}
	return CollapseWhitespace(resultNode.Text(e.src))
}

func (e *goExtractor) extractTypeParams(tpList *gotreesitter.Node) []string {
	if tpList == nil {
		return nil
	}
	var params []string
	for i := 0; i < tpList.NamedChildCount(); i++ {
		decl := tpList.NamedChild(i)
		if decl == nil || decl.Type(e.lang) != "type_parameter_declaration" {
			continue
		}
		var constraint string
		if cNode := decl.ChildByFieldName("type", e.lang); cNode != nil {
			constraint = CollapseWhitespace(cNode.Text(e.src))
		}
		names := ChildrenByField(decl, "name", e.lang)
		for _, id := range names {
			n := strings.TrimSpace(id.Text(e.src))
			if constraint != "" {
				params = append(params, n+" "+constraint)
			} else {
				params = append(params, n)
			}
		}
	}
	return params
}

func (e *goExtractor) collectCalls(node *gotreesitter.Node, callerQName string) {
	e.walkGoBody(node, callerQName, false, false)
}

func (e *goExtractor) walkGoBody(node *gotreesitter.Node, callerQName string, inWrite, isCallFunc bool) {
	if node == nil {
		return
	}
	switch node.Type(e.lang) {
	case "short_var_declaration":
		if callerQName != e.pkgInitCaller {
			e.recordGoLocalAssign(node, callerQName)
		}
		if right := node.ChildByFieldName("right", e.lang); right != nil {
			e.walkGoBody(right, callerQName, false, false)
		}
		return

	case "assignment_statement":
		if callerQName != e.pkgInitCaller {
			e.recordGoLocalAssign(node, callerQName)
		}
		if left := node.ChildByFieldName("left", e.lang); left != nil {
			e.walkGoBody(left, callerQName, true, false)
		}
		if right := node.ChildByFieldName("right", e.lang); right != nil {
			e.walkGoBody(right, callerQName, false, false)
		}
		return

	case "inc_statement", "dec_statement":
		for i := 0; i < node.NamedChildCount(); i++ {
			e.walkGoBody(node.NamedChild(i), callerQName, true, false)
		}
		return

	case "var_declaration":
		if callerQName != e.pkgInitCaller {
			e.recordGoLocalVarDecl(node, callerQName)
		}
		e.walkGoVarDeclRefs(node, callerQName)
		return

	case "range_clause":
		if callerQName != e.pkgInitCaller {
			e.recordGoRangeClause(node, callerQName)
		}
		if right := node.ChildByFieldName("right", e.lang); right != nil {
			e.walkGoBody(right, callerQName, false, false)
		}
		return

	case "type_switch_statement":
		if callerQName != e.pkgInitCaller {
			e.recordGoTypeSwitchCases(node, callerQName)
		}

	case "parameter_declaration", "variadic_parameter_declaration":
		e.collectGoTypeRefs(node.ChildByFieldName("type", e.lang), callerQName)
		return

	case "composite_literal":
		e.recordGoCompositeLiteralRefs(node, callerQName)
		return

	case "call_expression":
		e.recordCallExpression(node, callerQName)
		if fnNode := node.ChildByFieldName("function", e.lang); fnNode != nil {
			e.walkGoBody(fnNode, callerQName, false, true)
		}
		if argsNode := node.ChildByFieldName("arguments", e.lang); argsNode != nil {
			e.walkGoBody(argsNode, callerQName, false, false)
		}
		return

	case "type_conversion_expression":
		// tree-sitter-go parses single-argument generic calls (e.g. pkg.Decode[T](x))
		// as type_conversion_expression wrapping a generic_type.
		if typeNode := node.ChildByFieldName("type", e.lang); typeNode != nil && typeNode.Type(e.lang) == "generic_type" {
			e.recordGenericConversionCall(node, typeNode, callerQName)
		}
		e.collectGoTypeRefs(node.ChildByFieldName("type", e.lang), callerQName)
		if op := node.ChildByFieldName("operand", e.lang); op != nil {
			e.walkGoBody(op, callerQName, false, false)
		}
		return

	case "qualified_type", "type_identifier":
		e.collectGoTypeRefs(node, callerQName)
		return

	case "selector_expression":
		op := node.ChildByFieldName("operand", e.lang)
		field := node.ChildByFieldName("field", e.lang)
		if !isCallFunc && op != nil && field != nil {
			recv := CollapseWhitespace(op.Text(e.src))
			name := strings.TrimSpace(field.Text(e.src))
			if recv != "" && name != "" {
				kind := "field_read"
				if inWrite {
					kind = "field_write"
				}
				e.out.References = append(e.out.References, parser.ParsedReference{
					EnclosingQName: callerQName,
					Name:           name,
					ReceiverName:   recv,
					RefKind:        kind,
					Line:           NodeStartLine(node),
					Col:            NodeStartCol(node),
				})
			}
		}
		if op != nil {
			e.walkGoBody(op, callerQName, false, false)
		}
		return

	case "identifier":
		if !isCallFunc {
			name := strings.TrimSpace(node.Text(e.src))
			if name != "" && !isGoIgnoredValueIdent(name) {
				kind := "value_read"
				if inWrite {
					kind = "value_write"
				}
				e.out.References = append(e.out.References, parser.ParsedReference{
					EnclosingQName: callerQName,
					Name:           name,
					RefKind:        kind,
					Line:           NodeStartLine(node),
					Col:            NodeStartCol(node),
				})
			}
		}
		return
	}

	count := node.NamedChildCount()
	for i := 0; i < count; i++ {
		e.walkGoBody(node.NamedChild(i), callerQName, false, false)
	}
}

func (e *goExtractor) walkGoVarDeclRefs(decl *gotreesitter.Node, callerQName string) {
	walkSpec := func(spec *gotreesitter.Node) {
		if spec == nil {
			return
		}
		e.collectGoTypeRefs(spec.ChildByFieldName("type", e.lang), callerQName)
		if val := spec.ChildByFieldName("value", e.lang); val != nil {
			e.walkGoBody(val, callerQName, false, false)
		}
	}
	for i := 0; i < decl.NamedChildCount(); i++ {
		c := decl.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type(e.lang) {
		case "var_spec":
			walkSpec(c)
		case "var_spec_list":
			for j := 0; j < c.NamedChildCount(); j++ {
				if sc := c.NamedChild(j); sc != nil && sc.Type(e.lang) == "var_spec" {
					walkSpec(sc)
				}
			}
		}
	}
}

func (e *goExtractor) recordGoCompositeLiteralRefs(lit *gotreesitter.Node, callerQName string) {
	typeNode := lit.ChildByFieldName("type", e.lang)
	var typeName string
	if typeNode != nil {
		e.collectGoTypeRefs(typeNode, callerQName)
		typeName = CollapseWhitespace(typeNode.Text(e.src))
	}
	body := lit.ChildByFieldName("body", e.lang)
	if body == nil {
		return
	}
	for i := 0; i < body.NamedChildCount(); i++ {
		el := body.NamedChild(i)
		if el == nil {
			continue
		}
		if el.Type(e.lang) != "keyed_element" {
			e.walkGoBody(el, callerQName, false, false)
			continue
		}
		keyNode := el.ChildByFieldName("key", e.lang)
		valNode := el.ChildByFieldName("value", e.lang)
		if keyNode == nil && el.NamedChildCount() >= 2 {
			keyNode = el.NamedChild(0)
			valNode = el.NamedChild(1)
		}
		recordedField := false
		if keyNode != nil && typeName != "" {
			var fieldName string
			switch keyNode.Type(e.lang) {
			case "identifier":
				fieldName = strings.TrimSpace(keyNode.Text(e.src))
			case "literal_element":
				if keyNode.NamedChildCount() == 1 {
					if ch := keyNode.NamedChild(0); ch != nil && ch.Type(e.lang) == "identifier" {
						fieldName = strings.TrimSpace(ch.Text(e.src))
					}
				}
			}
			if fieldName != "" {
				recordedField = true
				e.out.References = append(e.out.References, parser.ParsedReference{
					EnclosingQName: callerQName,
					Name:           fieldName,
					ReceiverName:   typeName,
					RefKind:        "composite_field",
					Line:           NodeStartLine(keyNode),
					Col:            NodeStartCol(keyNode),
				})
			}
		}
		if !recordedField && keyNode != nil {
			e.walkGoBody(keyNode, callerQName, false, false)
		}
		if valNode != nil {
			e.walkGoBody(valNode, callerQName, false, false)
		}
	}
}

func (e *goExtractor) collectGoTypeRefs(node *gotreesitter.Node, enclosingQName string) {
	if node == nil || enclosingQName == "" {
		return
	}
	switch node.Type(e.lang) {
	case "qualified_type":
		var pkg, name string
		if pNode := node.ChildByFieldName("package", e.lang); pNode != nil {
			pkg = strings.TrimSpace(pNode.Text(e.src))
		}
		if nNode := node.ChildByFieldName("name", e.lang); nNode != nil {
			name = strings.TrimSpace(nNode.Text(e.src))
		}
		if pkg == "" && node.NamedChildCount() >= 2 {
			pkg = strings.TrimSpace(node.NamedChild(0).Text(e.src))
			name = strings.TrimSpace(node.NamedChild(1).Text(e.src))
		}
		if name != "" {
			e.out.References = append(e.out.References, parser.ParsedReference{
				EnclosingQName: enclosingQName,
				Name:           name,
				ReceiverName:   pkg,
				RefKind:        "type_use",
				Line:           NodeStartLine(node),
				Col:            NodeStartCol(node),
			})
		}
		return
	case "type_identifier":
		name := strings.TrimSpace(node.Text(e.src))
		if name != "" && !isGoBuiltinType(name) {
			e.out.References = append(e.out.References, parser.ParsedReference{
				EnclosingQName: enclosingQName,
				Name:           name,
				RefKind:        "type_use",
				Line:           NodeStartLine(node),
				Col:            NodeStartCol(node),
			})
		}
		return
	}
	count := node.NamedChildCount()
	for i := 0; i < count; i++ {
		e.collectGoTypeRefs(node.NamedChild(i), enclosingQName)
	}
}

func isGoBuiltinType(name string) bool {
	switch name {
	case "bool", "byte", "complex64", "complex128", "error", "float32", "float64",
		"int", "int8", "int16", "int32", "int64", "rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "any", "comparable":
		return true
	}
	return false
}

func isGoIgnoredValueIdent(name string) bool {
	if isGoBuiltinType(name) {
		return true
	}
	switch name {
	case "_", "true", "false", "nil", "iota":
		return true
	}
	return false
}

func (e *goExtractor) recordGoLocalVarDecl(decl *gotreesitter.Node, scopeQName string) {
	for i := 0; i < decl.NamedChildCount(); i++ {
		c := decl.NamedChild(i)
		if c == nil {
			continue
		}
		switch c.Type(e.lang) {
		case "var_spec":
			e.recordGoLocalVarSpec(c, scopeQName)
		case "var_spec_list":
			for j := 0; j < c.NamedChildCount(); j++ {
				if sc := c.NamedChild(j); sc != nil && sc.Type(e.lang) == "var_spec" {
					e.recordGoLocalVarSpec(sc, scopeQName)
				}
			}
		}
	}
}

func (e *goExtractor) recordGoLocalVarSpec(spec *gotreesitter.Node, scopeQName string) {
	names := ChildrenByField(spec, "name", e.lang)
	if len(names) == 0 {
		for i := 0; i < spec.NamedChildCount(); i++ {
			if c := spec.NamedChild(i); c != nil && c.Type(e.lang) == "identifier" {
				names = append(names, c)
			}
		}
	}
	var explicitType string
	if tNode := spec.ChildByFieldName("type", e.lang); tNode != nil {
		explicitType = CollapseWhitespace(tNode.Text(e.src))
	}
	var rhsExprs []*gotreesitter.Node
	if valNode := spec.ChildByFieldName("value", e.lang); valNode != nil {
		rhsExprs = collectExprList(valNode, e.lang)
	}
	e.emitGoLocalBindings(scopeQName, NodeStartLine(spec), names, explicitType, rhsExprs)
}

func (e *goExtractor) recordGoLocalAssign(stmt *gotreesitter.Node, scopeQName string) {
	leftNode := stmt.ChildByFieldName("left", e.lang)
	rightNode := stmt.ChildByFieldName("right", e.lang)
	if leftNode == nil || rightNode == nil {
		return
	}
	lhsNodes := collectExprList(leftNode, e.lang)
	rhsNodes := collectExprList(rightNode, e.lang)
	e.emitGoLocalBindings(scopeQName, NodeStartLine(stmt), lhsNodes, "", rhsNodes)
}

func (e *goExtractor) recordGoRangeClause(clause *gotreesitter.Node, scopeQName string) {
	if clause == nil {
		return
	}
	leftNode := clause.ChildByFieldName("left", e.lang)
	rightNode := clause.ChildByFieldName("right", e.lang)
	if leftNode == nil || rightNode == nil {
		return
	}
	lhs := collectExprList(leftNode, e.lang)
	// For `for _, v := range items`, bind value variable v (index 1) to container element type.
	if len(lhs) < 2 || lhs[1] == nil || lhs[1].Type(e.lang) != "identifier" {
		return
	}
	name := strings.TrimSpace(lhs[1].Text(e.src))
	if name == "" || name == "_" {
		return
	}
	lv := parser.ParsedLocalVar{
		ScopeQName:    scopeQName,
		Name:          name,
		UnwrapElement: true,
		Line:          NodeStartLine(clause),
	}
	e.populateGoLocalRHS(&lv, rightNode)
	if lv.ExplicitType != "" || lv.InitCallee != "" || lv.InitAlias != "" {
		e.out.LocalVars = append(e.out.LocalVars, lv)
	}
}

// recordGoTypeSwitchCases captures guarded variable bindings (`switch c := x.(type) { case *Client: }`)
// when a single concrete type case is unambiguous inside the function scope.
func (e *goExtractor) recordGoTypeSwitchCases(sw *gotreesitter.Node, scopeQName string) {
	if sw == nil {
		return
	}
	var guardVar string
	var caseTypes []string
	var caseLine uint32
	for i := 0; i < sw.NamedChildCount(); i++ {
		ch := sw.NamedChild(i)
		if ch == nil {
			continue
		}
		switch ch.Type(e.lang) {
		case "type_switch_guard":
			if lhs := ch.ChildByFieldName("name", e.lang); lhs != nil {
				guardVar = strings.TrimSpace(lhs.Text(e.src))
			} else if ch.NamedChildCount() >= 2 && ch.NamedChild(0).Type(e.lang) == "expression_list" {
				if id := ch.NamedChild(0).NamedChild(0); id != nil && id.Type(e.lang) == "identifier" {
					guardVar = strings.TrimSpace(id.Text(e.src))
				}
			}
		case "type_case":
			if tNode := ch.ChildByFieldName("type", e.lang); tNode != nil {
				txt := CollapseWhitespace(tNode.Text(e.src))
				if txt != "" {
					caseTypes = append(caseTypes, txt)
					caseLine = NodeStartLine(ch)
				}
			}
		}
	}
	if guardVar != "" && guardVar != "_" && len(caseTypes) == 1 {
		e.out.LocalVars = append(e.out.LocalVars, parser.ParsedLocalVar{
			ScopeQName:   scopeQName,
			Name:         guardVar,
			ExplicitType: caseTypes[0],
			Line:         caseLine,
		})
	}
}

func (e *goExtractor) emitGoLocalBindings(scopeQName string, line uint32, lhs []*gotreesitter.Node, explicitType string, rhs []*gotreesitter.Node) {
	multiReturn := len(lhs) > 1 && len(rhs) == 1
	for i, lNode := range lhs {
		if lNode == nil {
			continue
		}
		var name string
		switch lNode.Type(e.lang) {
		case "identifier", "selector_expression":
			name = CollapseWhitespace(lNode.Text(e.src))
		}
		if name == "" || name == "_" {
			continue
		}
		lv := parser.ParsedLocalVar{
			ScopeQName:   scopeQName,
			Name:         name,
			ExplicitType: explicitType,
			Line:         line,
		}
		if explicitType == "" && len(rhs) > 0 {
			var rNode *gotreesitter.Node
			if multiReturn {
				rNode = rhs[0]
				if i <= 255 {
					lv.ResultIndex = uint8(i)
				}
			} else if i < len(rhs) {
				rNode = rhs[i]
			}
			e.populateGoLocalRHS(&lv, rNode)
		}
		if lv.ExplicitType != "" || lv.InitCallee != "" || lv.InitAlias != "" {
			e.out.LocalVars = append(e.out.LocalVars, lv)
		}
	}
}

func (e *goExtractor) populateGoLocalRHS(lv *parser.ParsedLocalVar, rhs *gotreesitter.Node) {
	if rhs == nil {
		return
	}
	for rhs != nil && rhs.Type(e.lang) == "parenthesized_expression" {
		rhs = rhs.NamedChild(0)
	}
	if rhs == nil {
		return
	}
	switch rhs.Type(e.lang) {
	case "composite_literal":
		if t := rhs.ChildByFieldName("type", e.lang); t != nil {
			lv.ExplicitType = CollapseWhitespace(t.Text(e.src))
			lv.IsConstructor = true
		}
	case "unary_expression":
		if op := rhs.ChildByFieldName("operand", e.lang); op != nil && op.Type(e.lang) == "composite_literal" {
			if t := op.ChildByFieldName("type", e.lang); t != nil {
				lv.ExplicitType = "*" + CollapseWhitespace(t.Text(e.src))
				lv.IsConstructor = true
			}
		}
	case "call_expression":
		if fn := rhs.ChildByFieldName("function", e.lang); fn != nil {
			for fn != nil && fn.Type(e.lang) == "parenthesized_expression" {
				fn = fn.NamedChild(0)
			}
			if fn != nil {
				switch fn.Type(e.lang) {
				case "identifier":
					lv.InitCallee = strings.TrimSpace(fn.Text(e.src))
				case "selector_expression":
					if op := fn.ChildByFieldName("operand", e.lang); op != nil {
						lv.InitReceiver = CollapseWhitespace(op.Text(e.src))
					}
					if f := fn.ChildByFieldName("field", e.lang); f != nil {
						lv.InitCallee = strings.TrimSpace(f.Text(e.src))
					}
				}
			}
		}
	case "type_assertion_expression":
		if t := rhs.ChildByFieldName("type", e.lang); t != nil {
			lv.ExplicitType = CollapseWhitespace(t.Text(e.src))
		}
	case "identifier", "selector_expression":
		lv.InitAlias = CollapseWhitespace(rhs.Text(e.src))
	}
}

func collectExprList(node *gotreesitter.Node, lang *gotreesitter.Language) []*gotreesitter.Node {
	if node == nil {
		return nil
	}
	if node.Type(lang) != "expression_list" {
		return []*gotreesitter.Node{node}
	}
	out := make([]*gotreesitter.Node, 0, node.NamedChildCount())
	for i := 0; i < node.NamedChildCount(); i++ {
		if c := node.NamedChild(i); c != nil {
			out = append(out, c)
		}
	}
	return out
}

func (e *goExtractor) recordGenericConversionCall(convNode, genericType *gotreesitter.Node, callerQName string) {
	var target *gotreesitter.Node
	for i := 0; i < genericType.NamedChildCount(); i++ {
		child := genericType.NamedChild(i)
		if child == nil {
			continue
		}
		typ := child.Type(e.lang)
		if typ == "qualified_type" || typ == "type_identifier" {
			target = child
			break
		}
	}
	if target == nil {
		return
	}

	call := parser.ParsedCall{
		CallerQName:   callerQName,
		Line:          NodeStartLine(convNode),
		Col:           NodeStartCol(convNode),
		ArgumentCount: 1,
	}
	switch target.Type(e.lang) {
	case "type_identifier":
		call.CalleeName = strings.TrimSpace(target.Text(e.src))
	case "qualified_type":
		call.IsMethodCall = true
		if pkgNode := target.ChildByFieldName("package", e.lang); pkgNode != nil {
			call.ReceiverName = strings.TrimSpace(pkgNode.Text(e.src))
		} else if target.NamedChildCount() >= 1 {
			call.ReceiverName = strings.TrimSpace(target.NamedChild(0).Text(e.src))
		}
		if nameNode := target.ChildByFieldName("name", e.lang); nameNode != nil {
			call.CalleeName = strings.TrimSpace(nameNode.Text(e.src))
		} else if target.NamedChildCount() >= 2 {
			call.CalleeName = strings.TrimSpace(target.NamedChild(1).Text(e.src))
		}
	}
	if call.CalleeName != "" {
		e.out.Calls = append(e.out.Calls, call)
	}
}

func (e *goExtractor) recordCallExpression(callNode *gotreesitter.Node, callerQName string) {
	fnNode := callNode.ChildByFieldName("function", e.lang)
	if fnNode == nil {
		return
	}
	argsNode := callNode.ChildByFieldName("arguments", e.lang)
	argCount := countGoArguments(argsNode)

	call := parser.ParsedCall{
		CallerQName:   callerQName,
		Line:          NodeStartLine(callNode),
		Col:           NodeStartCol(callNode),
		ArgumentCount: argCount,
	}

	for fnNode != nil && fnNode.Type(e.lang) == "parenthesized_expression" {
		fnNode = fnNode.NamedChild(0)
	}
	if fnNode == nil {
		return
	}

	switch fnNode.Type(e.lang) {
	case "identifier":
		call.CalleeName = strings.TrimSpace(fnNode.Text(e.src))
	case "selector_expression":
		call.IsMethodCall = true
		if op := fnNode.ChildByFieldName("operand", e.lang); op != nil {
			call.ReceiverName = CollapseWhitespace(op.Text(e.src))
		}
		if field := fnNode.ChildByFieldName("field", e.lang); field != nil {
			call.CalleeName = strings.TrimSpace(field.Text(e.src))
		}
	case "func_literal":
		call.IsDynamic = true
		call.CalleeName = "<anonymous>"
	default:
		call.IsDynamic = true
		call.CalleeName = CollapseWhitespace(fnNode.Text(e.src))
	}

	if call.CalleeName != "" {
		e.out.Calls = append(e.out.Calls, call)
	}
}

func countGoArguments(argsNode *gotreesitter.Node) uint16 {
	if argsNode == nil {
		return 0
	}
	n := argsNode.NamedChildCount()
	if n > 0xffff {
		return 0xffff
	}
	return uint16(n)
}

// computeGoComplexity computes cyclomatic complexity starting at 1.
// In gotreesitter's Go grammar, "for ... range" parses as a for_statement
// wrapping a range_clause, so counting for_statement counts both classic and
// range loops once. Branches inside nested func_literal closures roll into the
// enclosing function because Go closures do not emit standalone function nodes.
func computeGoComplexity(body *gotreesitter.Node, lang *gotreesitter.Language, src []byte) uint16 {
	if body == nil {
		return 1
	}
	complexity := uint32(1)
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "if_statement", "for_statement", "expression_case", "type_case", "communication_case":
			complexity++
		case "binary_expression":
			if op := n.ChildByFieldName("operator", lang); op != nil {
				opTxt := strings.TrimSpace(op.Text(src))
				if opTxt == "&&" || opTxt == "||" {
					complexity++
				}
			}
		}
		count := n.NamedChildCount()
		for i := 0; i < count; i++ {
			walk(n.NamedChild(i))
		}
	}
	walk(body)
	if complexity > 0xffff {
		return 0xffff
	}
	return uint16(complexity)
}

func stripGoReceiverType(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "*")
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '['); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func normalizeGoEmbeddedType(raw string) string {
	s := CollapseWhitespace(raw)
	s = strings.TrimPrefix(s, "~")
	s = strings.TrimLeft(s, "*")
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '['); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func formatGoSignature(recv, name string, params []graph.Param, ret string) string {
	var b strings.Builder
	b.WriteString("func ")
	if recv != "" {
		b.WriteByte('(')
		b.WriteString(recv)
		b.WriteString(") ")
	}
	b.WriteString(name)
	b.WriteByte('(')
	for i, p := range params {
		if i > 0 {
			b.WriteString(", ")
		}
		if p.Name != "" && p.Type != "" {
			b.WriteString(p.Name)
			b.WriteByte(' ')
			b.WriteString(p.Type)
		} else if p.Name != "" {
			b.WriteString(p.Name)
		} else {
			b.WriteString(p.Type)
		}
	}
	b.WriteByte(')')
	if ret != "" {
		b.WriteByte(' ')
		b.WriteString(ret)
	}
	return b.String()
}

func goTestKindDecorator(name string) string {
	switch {
	case isGoTestName(name, "Test"):
		return "go:test"
	case isGoTestName(name, "Benchmark"):
		return "go:benchmark"
	case isGoTestName(name, "Fuzz"):
		return "go:fuzz"
	case isGoTestName(name, "Example"):
		return "go:example"
	default:
		return ""
	}
}

func isGoTestName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

// RegisterGo creates a GoParser backed by mgr and registers it into reg.
func RegisterGo(reg *parser.Registry, mgr *treesitter.Manager) (*GoParser, error) {
	if reg == nil {
		return nil, fmt.Errorf("%w: nil registry", parser.ErrInvalidParser)
	}
	gp, err := NewGoParser(mgr)
	if err != nil {
		return nil, err
	}
	if err := reg.Register(gp); err != nil {
		return nil, err
	}
	return gp, nil
}
