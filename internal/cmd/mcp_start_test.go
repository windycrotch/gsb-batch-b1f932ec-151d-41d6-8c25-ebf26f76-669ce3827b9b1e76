package cmd

import (
	"context"
	"testing"
)

// TestMCPStartCmd covers the stdio transport, which `tiger mcp start` runs both
// by default and under the explicit `stdio` subcommand.
//
// Every case runs under an already-cancelled context (see withContext), so the
// server starts, registers its capabilities, and unwinds instead of blocking
// on stdin for the length of the test. Cancellation is the normal way the
// server stops, so the command must still exit successfully.
//
// The "server ..." lines come from the MCP SDK rather than from us: they are
// asserted because they land on the same stream as our own (see CLAUDE.md's
// "Logging Architecture"), so a change in what an operator sees is a change
// worth noticing.
func TestMCPStartCmd(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	// The docs proxy connects before any tools are registered.
	const docsDisabledLog = `INFO Docs MCP proxy is disabled
`
	const stdioLog = `INFO server run start
INFO server connecting
INFO server session connected session_id=""
INFO server session disconnected session_id=""
ERROR server run cancelled error="context canceled"
`

	runCmdTests(t, []cmdTest{
		{
			name:       "start defaults to stdio",
			args:       []string{"mcp", "start"},
			opts:       append(noDocsProxy(nil), withContext(cancelled)),
			wantStderr: matchLog(docsDisabledLog + stdioLog),
		},
		{
			name:       "stdio subcommand",
			args:       []string{"mcp", "start", "stdio"},
			opts:       append(noDocsProxy(nil), withContext(cancelled)),
			wantStderr: matchLog(docsDisabledLog + stdioLog),
		},
		{
			name:    "start rejects positional args",
			args:    []string{"mcp", "start", "bogus"},
			wantErr: `unknown command "bogus" for "tiger mcp start"`,
		},
		{
			name:    "stdio rejects positional args",
			args:    []string{"mcp", "start", "stdio", "bogus"},
			wantErr: `unknown command "bogus" for "tiger mcp start stdio"`,
		},
		{
			// Read-only mode no longer changes what startup logs: the full
			// tool set is always registered, and the policy middleware hides
			// the write tools per request instead.
			name:       "read-only mode starts like read-write",
			args:       []string{"mcp", "start"},
			opts:       append(noDocsProxy(map[string]any{"read_only": true}), withContext(cancelled)),
			wantStderr: matchLog(docsDisabledLog + stdioLog),
		},
	})
}
