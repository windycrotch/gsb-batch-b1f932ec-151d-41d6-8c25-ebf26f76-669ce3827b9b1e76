package mcp

// ToolAnnotations describes MCP behavioral hints for a tool.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// ToolDefinition describes an MCP tool exposed via tools/list.
type ToolDefinition struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
}

func readOnlyAnnotations(title string) *ToolAnnotations {
	return &ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   false,
	}
}

func envelopeOutputSchema(dataDescription string) map[string]any {
	return map[string]any{
		"type": "object",
		"required": []string{
			"tool", "truncated", "total", "returned", "confidence_summary", "metadata", "data",
		},
		"properties": map[string]any{
			"tool": map[string]any{
				"type":        "string",
				"description": "Name of the executed tool.",
			},
			"summary": map[string]any{
				"type":        "string",
				"description": "One-line human-readable summary of the result.",
			},
			"truncated": map[string]any{
				"type":        "boolean",
				"description": "True when results were trimmed to fit token_budget or limit.",
			},
			"total": map[string]any{
				"type":        "integer",
				"description": "Total matching items before truncation.",
			},
			"returned": map[string]any{
				"type":        "integer",
				"description": "Number of items included in data.",
			},
			"confidence_summary": map[string]any{
				"type":        "object",
				"description": "Counts of certain, likely, and unresolved items with overall_label and min/max confidence.",
			},
			"metadata": map[string]any{
				"type":        "object",
				"description": "Index provenance (index_version, repo_name, resolution_coverage, token_budget, estimated_tokens).",
			},
			"data": map[string]any{
				"type":        "object",
				"description": dataDescription,
			},
		},
	}
}

// AllToolDefinitions returns the canonical, deterministically ordered definitions
// and JSON schemas for all GoGraphCtx MCP tools.
func AllToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "find_symbol",
			Title:       "Find Code Symbols",
			Description: "Find indexed code symbols by name pattern, kind, file, or language, ordered by file and start line. Plain-text name matches case-insensitive substring while * and ? act as globs; returns empty results if unmatched and truncates under token budget (truncated=true). Use for quick symbol lookup; use search_code for complexity/offset filtering or file_outline for a whole file's structure.",
			Annotations: readOnlyAnnotations("Find Code Symbols"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Symbol name or glob pattern (supports * and ?; plain text matches case-insensitive substring).",
					},
					"kind": map[string]any{
						"type":        "string",
						"description": "Optional symbol kind filter (Function, Class, Struct, Interface, Enum, Variable, TypeAlias, Property).",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path or glob pattern.",
					},
					"language": map[string]any{
						"type":        "string",
						"description": "Optional canonical language filter (go, python, typescript, tsx, javascript, rust, java).",
					},
					"exported_only": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "When true, return only exported/public symbols (default false).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum symbols to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object containing symbols array (uid, kind, name, qualified_name, file, start_line, end_line, language, exported)."),
		},
		{
			Name:        "get_callers",
			Title:       "Get Direct Callers",
			Description: "Return direct 1-hop callers of a target function or method with confidence tiers and call-site line numbers. Returns found=false if missing, ambiguous=true with candidates if short name matches multiple symbols (pass file to disambiguate), and excludes Tier 7 LIKELY_CALLS when include_likely=false. Use for immediate callers; use get_impact for transitive blast radius or find_references for non-call uses.",
			Annotations: readOnlyAnnotations("Get Direct Callers"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"symbol"},
				"properties": map[string]any{
					"symbol": map[string]any{
						"type":        "string",
						"description": "Target symbol name, qualified_name (e.g. pkg::Type::Method), or 32-char UID hex.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate common short names.",
					},
					"include_likely": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include Tier 7 LIKELY_CALLS candidates (default true).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum caller edges to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, target symbol, and callers array (symbol, edge_kind, tier, confidence, confidence_label, sites)."),
		},
		{
			Name:        "get_callees",
			Title:       "Get Direct Callees",
			Description: "Return functions and methods directly called by a source function (1-hop outgoing) with confidence tiers and call-site line numbers. Returns found=false if missing, ambiguous=true with candidates if short name matches multiple symbols (pass file to disambiguate), and excludes Tier 7 LIKELY_CALLS when include_likely=false. Use for immediate outgoing calls; use trace_path to find paths to a specific target.",
			Annotations: readOnlyAnnotations("Get Direct Callees"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"symbol"},
				"properties": map[string]any{
					"symbol": map[string]any{
						"type":        "string",
						"description": "Caller symbol name, qualified_name, or 32-char UID hex.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate common short names.",
					},
					"include_likely": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include Tier 7 LIKELY_CALLS candidates (default true).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum callee edges to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, source symbol, and callees array (symbol, edge_kind, tier, confidence, confidence_label, sites)."),
		},
		{
			Name:        "get_impact",
			Title:       "Compute Impact Blast Radius",
			Description: "Compute transitive reverse-dependency blast radius for a symbol up to max_depth hops, ordered by hop depth and separated by certain vs likely edges. Returns found=false if missing, ambiguous=true with candidates if short name is ambiguous, and truncates under token budget. Use before refactoring to assess downstream risk; use get_callers for 1-hop callers only.",
			Annotations: readOnlyAnnotations("Compute Impact Blast Radius"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"symbol"},
				"properties": map[string]any{
					"symbol": map[string]any{
						"type":        "string",
						"description": "Target symbol name, qualified_name, or 32-char UID hex.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate common short names.",
					},
					"max_depth": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     10,
						"default":     3,
						"description": "Maximum transitive caller traversal depth (default 3).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum impacted nodes to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, target symbol, and impacted array (symbol, depth, tier, confidence, confidence_label)."),
		},
		{
			Name:        "file_outline",
			Title:       "File Symbol Outline",
			Description: "Return the structured symbol outline of a single indexed source file, ordered by source line (symbols) and alphabetically (imports). Suppresses unexported symbols when include_private=false while preserving module and imports; returns found=false if unindexed and truncates symbols under token budget (truncated=true). Use to map one file's structure; use find_symbol to locate symbols across files or repo_overview for repo-wide stats.",
			Annotations: readOnlyAnnotations("File Symbol Outline"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"file"},
				"properties": map[string]any{
					"file": map[string]any{
						"type":        "string",
						"description": "Repository-relative file path (e.g. internal/service/orders.go).",
					},
					"include_private": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include unexported/private symbols (default true).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, file, language, module, imports array, and symbols array ordered by start_line."),
		},
		{
			Name:        "search_code",
			Title:       "Multi-Criteria Symbol Search",
			Description: "Search indexed symbols with combined filters for name_pattern, qname_pattern, kinds, languages, file_pattern, exported_only, and cyclomatic complexity, supporting offset pagination. Returns empty results if unmatched and truncates under token budget (truncated=true); max_complexity=0 means unbounded. Use for complex filtered queries or complexity hotspots; use find_symbol for simple name lookups.",
			Annotations: readOnlyAnnotations("Multi-Criteria Symbol Search"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"name_pattern": map[string]any{
						"type":        "string",
						"description": "Symbol name pattern (* / ? / substring).",
					},
					"qname_pattern": map[string]any{
						"type":        "string",
						"description": "Qualified name pattern (* / ? / substring).",
					},
					"kinds": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "List of node kinds (Function, Class, Struct, Interface, etc.).",
					},
					"languages": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "List of languages to include.",
					},
					"file_pattern": map[string]any{
						"type":        "string",
						"description": "File path pattern (* / ? / substring).",
					},
					"exported_only": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "When true, match only exported symbols (default false).",
					},
					"min_complexity": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"default":     0,
						"description": "Minimum cyclomatic complexity filter (default 0).",
					},
					"max_complexity": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"default":     0,
						"description": "Maximum cyclomatic complexity filter (0 means unbounded).",
					},
					"offset": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"default":     0,
						"description": "Pagination offset (default 0).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum results to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object containing symbols array matching all specified criteria."),
		},
		{
			Name:        "repo_overview",
			Title:       "Repository Overview",
			Description: "Return aggregate repository statistics: file counts, symbol/edge breakdowns, language distribution, resolution coverage, and optional top-complex functions. Set include_top_complex=false to omit the complexity list or adjust limit (default 10). Use once at session start to orient yourself; use file_outline or search_code to inspect specific files or symbols.",
			Annotations: readOnlyAnnotations("Repository Overview"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"include_top_complex": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include highest-complexity functions list (default true).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     50,
						"default":     10,
						"description": "Maximum top complex functions to include (default 10).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with total_files, total_nodes, total_edges, resolution_coverage, languages, node_kinds, edge_kinds, and top_complex."),
		},
		{
			Name:        "get_hierarchy",
			Title:       "Type & Method Hierarchy",
			Description: "Return inheritance/interface hierarchy (ancestors and descendants) for a class, struct, or interface, or overridden/implementing methods for a method. Returns found=false if missing and ambiguous=true with candidates if short name is ambiguous (pass file to disambiguate). Use for type/override relationships; use find_references for all non-hierarchy uses of a type.",
			Annotations: readOnlyAnnotations("Type & Method Hierarchy"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"symbol"},
				"properties": map[string]any{
					"symbol": map[string]any{
						"type":        "string",
						"description": "Target type or method name, qualified_name (e.g. pkg::Type or pkg::Type::Method), or 32-char UID hex.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate common short names.",
					},
					"direction": map[string]any{
						"type":        "string",
						"enum":        []string{"both", "ancestors", "descendants"},
						"default":     "both",
						"description": "Hierarchy traversal direction (default both).",
					},
					"max_depth": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     10,
						"default":     5,
						"description": "Maximum traversal depth (default 5).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum entries to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, target symbol, ancestors array, descendants array, and method overrides/implementations."),
		},
		{
			Name:        "trace_path",
			Title:       "Trace Call / Dependency Path",
			Description: "Trace shortest directed paths between from_symbol and to_symbol with hop-by-hop line sites and confidence tiers. Returns found=false if either symbol is missing, empty paths if unreachable within max_depth, and supports edge_scope='calls' (default) or 'all'. Use to see how two specific symbols connect; use get_callees or get_impact for open-ended traversal.",
			Annotations: readOnlyAnnotations("Trace Call / Dependency Path"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"from_symbol", "to_symbol"},
				"properties": map[string]any{
					"from_symbol": map[string]any{
						"type":        "string",
						"description": "Source symbol name, qualified_name, or 32-char UID hex.",
					},
					"to_symbol": map[string]any{
						"type":        "string",
						"description": "Target symbol name, qualified_name, or 32-char UID hex.",
					},
					"from_file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate from_symbol.",
					},
					"to_file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate to_symbol.",
					},
					"max_depth": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     12,
						"default":     6,
						"description": "Maximum hops between from_symbol and to_symbol (default 6).",
					},
					"max_paths": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     20,
						"default":     5,
						"description": "Maximum paths to return (default 5).",
					},
					"include_likely": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include Tier 7 LIKELY_CALLS edges (default true).",
					},
					"edge_scope": map[string]any{
						"type":        "string",
						"enum":        []string{"calls", "all"},
						"default":     "calls",
						"description": "Edge scope to traverse: 'calls' (CALLS/LIKELY_CALLS, default) or 'all' (all dependency edges).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, from, to, and paths array (each containing hops with edge_kind, tier, confidence, and sites)."),
		},
		{
			Name:        "find_references",
			Title:       "Find All Symbol References",
			Description: "Find all references to a symbol across calls, type annotations, field reads/writes, variable uses, and inheritance, filterable by kind_filter. Returns found=false if missing, ambiguous=true with candidates if short name is ambiguous (pass file to disambiguate), and excludes Tier 7 likely/type-narrowed edges when include_likely=false. Use for complete usage analysis; use get_callers for call sites only.",
			Annotations: readOnlyAnnotations("Find All Symbol References"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"symbol"},
				"properties": map[string]any{
					"symbol": map[string]any{
						"type":        "string",
						"description": "Target symbol name, qualified_name (e.g. pkg::Type, pkg::Type::Field, pkg::Func), or 32-char UID hex.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate common short names.",
					},
					"kind_filter": map[string]any{
						"type":        "string",
						"enum":        []string{"all", "calls", "references", "types", "fields", "hierarchy"},
						"default":     "all",
						"description": "Reference category filter (default all).",
					},
					"include_likely": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include Tier 7 LIKELY_CALLS and type-narrowed references (default true).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum references to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, target symbol, and references array (symbol, edge_kind, category, tier, confidence, sites)."),
		},
		{
			Name:        "find_dead_code",
			Title:       "Find Potentially Unused Code",
			Description: "Find indexed symbols with zero incoming calls, references, or inheritance/interface edges, ordered by file and start line. Excludes exported symbols (exclude_exported=true default) and entrypoints/tests/decorators unless include_entrypoints=true, and truncates under token budget (truncated=true). Use for dead-code cleanup; use find_references to inspect callers/uses of a specific symbol.",
			Annotations: readOnlyAnnotations("Find Potentially Unused Code"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"file_pattern": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path or glob pattern (* / ? / substring).",
					},
					"kinds": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of node kinds to inspect (Function, Class, Struct, Interface, Enum, TypeAlias, Variable).",
					},
					"exclude_exported": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "When true, skip exported/public symbols to avoid flagging public APIs (default true).",
					},
					"include_entrypoints": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "When true, include entrypoints, tests, and decorated handlers (default false).",
					},
					"include_likely": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Treat Tier 7 LIKELY_CALLS edges as live references (default true).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum unused symbols to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object containing symbols array of unreferenced SymbolSummary entries."),
		},
		{
			Name:        "get_dependencies",
			Title:       "File & Package Dependencies",
			Description: "Return incoming and outgoing file/package IMPORTS edges for a file path, directory prefix, or '*' (repo-wide), plus optional import cycle detection. Returns found=false if target matches no indexed files, filters external packages when include_external=false, and truncates under limit/token budget. Use for module boundaries and circular imports; use file_outline for symbols in one file or get_impact for symbol call chains.",
			Annotations: readOnlyAnnotations("File & Package Dependencies"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"default":     "*",
						"description": "Repo-relative file path, directory/package prefix, or '*' for all files (default '*').",
					},
					"direction": map[string]any{
						"type":        "string",
						"enum":        []string{"both", "imports", "importers"},
						"default":     "both",
						"description": "Dependency direction: outgoing imports, incoming importers, or both (default both).",
					},
					"include_external": map[string]any{
						"type":        "boolean",
						"default":     true,
						"description": "Include external/stdlib/third-party package imports (default true).",
					},
					"detect_cycles": map[string]any{
						"type":        "boolean",
						"default":     false,
						"description": "Detect internal circular import chains (defaults to true when target is '*').",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     200,
						"default":     50,
						"description": "Maximum dependency edges to return (default 50).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, target, matched_files, imports, importers, and optional cycles array."),
		},
		{
			Name:        "get_symbol_source",
			Title:       "Read Symbol Source Slice",
			Description: "Read only the source code lines [start_line, end_line] (plus optional context_lines) for a specific indexed symbol from disk. Returns found=false if symbol or file is missing, ambiguous=true with candidates if short name matches multiple symbols (pass file to disambiguate), and caps output at max_lines (truncated=true). Use to inspect one function or type without reading the whole file; use file_outline for a file's symbol map.",
			Annotations: readOnlyAnnotations("Read Symbol Source Slice"),
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"symbol"},
				"properties": map[string]any{
					"symbol": map[string]any{
						"type":        "string",
						"description": "Target symbol name, qualified_name (e.g. pkg::Type::Method), or 32-char UID hex.",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional repo-relative file path to disambiguate common short names.",
					},
					"context_lines": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"maximum":     50,
						"default":     0,
						"description": "Extra lines to include before start_line and after end_line (default 0).",
					},
					"max_lines": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     500,
						"default":     200,
						"description": "Maximum source lines to return (default 200).",
					},
				},
			},
			OutputSchema: envelopeOutputSchema("Object with found, symbol, file, start_line, end_line, source text, and numbered lines array."),
		},
	}
}
