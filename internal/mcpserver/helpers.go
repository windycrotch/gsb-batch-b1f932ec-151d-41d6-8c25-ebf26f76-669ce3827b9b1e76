package mcpserver

import (
	"context"

	"github.com/attisvalentin/supacraft/internal/envref"
	"github.com/attisvalentin/supacraft/internal/project"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// lookupEnv reads one variable from the project's environment (.env
// merged with the process environment).
func lookupEnv(p *project.Project, name string) string {
	if p == nil {
		return ""
	}
	return p.Env()[name]
}

// checkSecrets lists the "${NAME}" references the project makes and which
// are resolvable. It returns names only — values never pass through MCP.
func (s *server) checkSecrets(ctx context.Context) (*mcp.CallToolResult, any, error) {
	p, err := project.Load(s.opts.Dir)
	if err != nil {
		return nil, nil, err
	}

	// The referenced names live in the api_settings part of the raw
	// config document.
	settings, _ := p.Raw["api_settings"]
	names := envref.Names(settings)

	env := p.Env()
	central := env["SUPACRAFT_SERVER"]

	set, missing := []string{}, []string{}
	for _, n := range names {
		if _, ok := env[n]; ok {
			set = append(set, n)
		} else {
			missing = append(missing, n)
		}
	}

	out := map[string]any{
		"referenced": names,
		"set":        set,
		"missing":    missing,
	}
	if central != "" {
		out["mode"] = "central"
		out["server"] = central
		out["hint"] = "set a missing secret with: supacraft secrets set <NAME> --server=" + central
	} else {
		out["mode"] = "local"
		out["hint"] = "add missing names to the project's .env file"
	}
	return jsonResult(out), nil, nil
}
