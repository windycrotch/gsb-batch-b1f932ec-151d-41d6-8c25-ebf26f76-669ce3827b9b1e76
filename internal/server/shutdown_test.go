package server

import (
	"context"
	"io"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/claytono/go-unifi-mcp/internal/lifecycle"
	"github.com/claytono/go-unifi-mcp/internal/meta"
	servermocks "github.com/claytono/go-unifi-mcp/internal/server/mocks"
	"github.com/filipowm/go-unifi/unifi"
	clientpkg "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// newConnectedPipeClient wires an MCP server over in-memory stdio pipes and
// returns an initialized client.
func newConnectedPipeClient(t *testing.T, s *mcpserver.MCPServer) *clientpkg.Client {
	t.Helper()

	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	t.Cleanup(func() {
		_ = serverWrite.Close()
		_ = serverRead.Close()
	})

	go func() { _ = mcpserver.NewStdioServer(s).Listen(t.Context(), serverRead, serverWrite) }()

	c := clientpkg.NewClient(transport.NewIO(clientRead, clientWrite, io.NopCloser(strings.NewReader(""))))
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo:      mcp.Implementation{Name: "shutdown-test", Version: "1.0.0"},
		},
	})
	require.NoError(t, err)
	return c
}

// pipeStreams returns the two halves of an in-memory stdio transport for
// serveOnStreams.
func pipeStreams(t *testing.T) (stdin io.Reader, stdout io.Writer, clientIn *io.PipeWriter, clientOut *io.PipeReader) {
	t.Helper()
	serverRead, cIn := io.Pipe()
	cOut, serverWrite := io.Pipe()
	t.Cleanup(func() {
		_ = serverRead.Close()
		_ = serverWrite.Close()
	})
	return serverRead, serverWrite, cIn, cOut
}

func startServe(t *testing.T, s *mcpserver.MCPServer, lc *lifecycle.Lifecycle, stdin io.Reader, stdout io.Writer) (chan error, chan os.Signal) {
	t.Helper()
	sigChan := make(chan os.Signal, 2)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveOnStreams(s, lc, sigChan, log.New(io.Discard, "", 0), stdin, stdout)
	}()
	return serveErr, sigChan
}

func newPipeClient(t *testing.T, clientOut io.Reader, clientIn io.WriteCloser) *clientpkg.Client {
	t.Helper()
	c := clientpkg.NewClient(transport.NewIO(clientOut, clientIn, io.NopCloser(strings.NewReader(""))))
	require.NoError(t, c.Start(t.Context()))
	_, err := c.Initialize(t.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo:      mcp.Implementation{Name: "t", Version: "1"},
		},
	})
	require.NoError(t, err)
	return c
}

// stuckLifecycle returns a lifecycle holding one unit of work that never ends
// on its own, simulating a handler that ignores cancellation.
func stuckLifecycle(t *testing.T) *lifecycle.Lifecycle {
	t.Helper()
	lc := lifecycle.New()
	end, err := lc.Begin()
	require.NoError(t, err)
	t.Cleanup(end)
	return lc
}

// TestServeWithSignals_GracefulDrainOnSignal: an in-flight batch whose
// blocking sub-call honors context cancellation must let the process exit
// cleanly (nil error) inside the 5s shutdown window.
func TestServeWithSignals_GracefulDrainOnSignal(t *testing.T) {
	client := servermocks.NewClient(t)
	client.On("ListNetwork", mock.Anything, "default").
		Return(
			func(ctx context.Context, _ string) []unifi.Network {
				<-ctx.Done()
				return []unifi.Network{}
			},
			func(ctx context.Context, _ string) error {
				<-ctx.Done()
				return ctx.Err()
			},
		).Maybe()

	s, lc, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)

	stdin, stdout, clientIn, clientOut := pipeStreams(t)
	serveErr, sigChan := startServe(t, s, lc, stdin, stdout)
	c := newPipeClient(t, clientOut, clientIn)

	batchReq := mcp.CallToolRequest{}
	batchReq.Params.Name = "batch"
	batchReq.Params.Arguments = map[string]any{
		"calls": []any{
			map[string]any{"tool": "list_network", "arguments": map[string]any{}},
		},
	}
	batchDone := make(chan error, 1)
	go func() {
		_, e := c.CallTool(t.Context(), batchReq)
		batchDone <- e
	}()

	require.Eventually(t, func() bool { return lc.Active() > 0 }, time.Second, 10*time.Millisecond)

	start := time.Now()
	sigChan <- syscall.SIGTERM

	select {
	case err := <-serveErr:
		assert.NoError(t, err, "graceful drain should return nil")
	case <-time.After(ShutdownTimeout + 2*time.Second):
		t.Fatal("Serve did not return after the graceful drain window")
	}
	assert.Less(t, time.Since(start), ShutdownTimeout+time.Second)

	// New work must now be rejected.
	_, lcErr := lc.Begin()
	assert.ErrorIs(t, lcErr, lifecycle.ErrServerShuttingDown)

	// The canceled batch gets an answer, not a severed pipe.
	select {
	case <-batchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight batch did not return after shutdown")
	}
}

// TestServeWithSignals_ForcedExitWhenDrainExceedsTimeout: work that ignores
// cancellation cannot pin the process; after the 5s window serve returns
// ErrShutdownTimeout so main can exit 0.
func TestServeWithSignals_ForcedExitWhenDrainExceedsTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real shutdown-timeout test in short mode")
	}
	lc := stuckLifecycle(t)
	s := mcpserver.NewMCPServer("test", "1.0")

	stdin, stdout, _, _ := pipeStreams(t)
	serveErr, sigChan := startServe(t, s, lc, stdin, stdout)

	start := time.Now()
	sigChan <- syscall.SIGTERM
	select {
	case err := <-serveErr:
		assert.ErrorIs(t, err, ErrShutdownTimeout)
	case <-time.After(ShutdownTimeout + 3*time.Second):
		t.Fatal("forced-exit path did not fire after the drain timeout")
	}
	assert.GreaterOrEqual(t, time.Since(start), ShutdownTimeout-time.Second)
}

// TestServeWithSignals_SecondSignalForcesExit: a repeated signal short-circuits
// the drain immediately instead of waiting for the full timeout.
func TestServeWithSignals_SecondSignalForcesExit(t *testing.T) {
	lc := stuckLifecycle(t)
	s := mcpserver.NewMCPServer("test", "1.0")

	stdin, stdout, _, _ := pipeStreams(t)
	serveErr, sigChan := startServe(t, s, lc, stdin, stdout)

	sigChan <- syscall.SIGINT
	time.Sleep(50 * time.Millisecond)
	sigChan <- syscall.SIGINT

	select {
	case err := <-serveErr:
		assert.ErrorIs(t, err, ErrShutdownTimeout)
	case <-time.After(2 * time.Second):
		t.Fatal("second signal did not force an exit")
	}
}

// TestServeWithSignals_ClientDisconnectDrainsAndReturns: closing the client
// side ends input; the server flips the lifecycle and returns after draining.
func TestServeWithSignals_ClientDisconnectDrainsAndReturns(t *testing.T) {
	client := servermocks.NewClient(t)
	s, lc, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)

	stdin, stdout, clientIn, clientOut := pipeStreams(t)
	serveErr, _ := startServe(t, s, lc, stdin, stdout)
	c := newPipeClient(t, clientOut, clientIn)

	require.NoError(t, c.Close())
	require.NoError(t, clientIn.Close())

	select {
	case <-serveErr:
	case <-time.After(ShutdownTimeout + 2*time.Second):
		t.Fatal("serve did not return after client disconnect")
	}
	assert.True(t, lc.IsShuttingDown())
}

// TestEagerBatchCancellationOverStdio proves end-to-end that client
// cancellation reaches the handler context through the real MCP transport and
// stops the underlying call instead of letting it run to completion.
func TestEagerBatchCancellationOverStdio(t *testing.T) {
	client := servermocks.NewClient(t)
	stopped := make(chan struct{})
	var calls atomic.Int32
	client.On("ListNetwork", mock.Anything, "default").
		Return(
			func(ctx context.Context, _ string) []unifi.Network {
				calls.Add(1)
				<-ctx.Done()
				close(stopped)
				return []unifi.Network{}
			},
			func(ctx context.Context, _ string) error {
				<-ctx.Done()
				return ctx.Err()
			},
		).Maybe()

	s, _, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)
	c := newConnectedPipeClient(t, s)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	batchReq := mcp.CallToolRequest{}
	batchReq.Params.Name = "batch"
	batchReq.Params.Arguments = map[string]any{
		"calls": []any{
			map[string]any{"tool": "list_network", "arguments": map[string]any{}},
		},
	}
	_, callErr := c.CallTool(ctx, batchReq)
	require.Error(t, callErr) // client gave up waiting

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("server kept running the sub-call after client cancellation")
	}
	assert.GreaterOrEqual(t, calls.Load(), int32(1))
}

// TestShutdownRejectsNewBatchWithExplainableError: a batch submitted after
// shutdown begins returns a typed, machine-readable shutdown error.
func TestShutdownRejectsNewBatchWithExplainableError(t *testing.T) {
	client := servermocks.NewClient(t)
	client.On("ListDevice", mock.Anything, "default").Return([]unifi.Device{}, nil).Maybe()

	s, lc, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)
	c := newConnectedPipeClient(t, s)

	lc.BeginShutdown()

	batchReq := mcp.CallToolRequest{}
	batchReq.Params.Name = "batch"
	batchReq.Params.Arguments = map[string]any{
		"calls": []any{
			map[string]any{"tool": "list_device", "arguments": map[string]any{}},
		},
	}
	result, callErr := c.CallTool(t.Context(), batchReq)
	require.NoError(t, callErr)
	require.True(t, result.IsError)
	text := result.Content[0].(mcp.TextContent).Text
	assert.Contains(t, text, meta.ErrorTypeShutdown)
	assert.Contains(t, text, "not executed")
}

// TestExecuteCancellationOverStdio mirrors the batch case for the single
// execute entry point.
func TestExecuteCancellationOverStdio(t *testing.T) {
	client := servermocks.NewClient(t)
	stopped := make(chan struct{})
	client.On("ListNetwork", mock.Anything, "default").
		Return(
			func(ctx context.Context, _ string) []unifi.Network {
				<-ctx.Done()
				close(stopped)
				return []unifi.Network{}
			},
			func(ctx context.Context, _ string) error {
				<-ctx.Done()
				return ctx.Err()
			},
		).Maybe()

	s, _, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)
	c := newConnectedPipeClient(t, s)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	executeReq := mcp.CallToolRequest{}
	executeReq.Params.Name = "execute"
	executeReq.Params.Arguments = map[string]any{
		"tool":      "list_network",
		"arguments": map[string]any{},
	}
	_, callErr := c.CallTool(ctx, executeReq)
	require.Error(t, callErr)

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("underlying execute call kept running after cancellation")
	}
}

// withProcessStreams temporarily swaps the process-level stdio streams so the
// real Serve/ServeWithSignals entry points can run over in-memory pipes.
func withProcessStreams(t *testing.T, stdin io.Reader, stdout io.Writer) {
	t.Helper()
	prevIn, prevOut := processStdin, processStdout
	processStdin, processStdout = stdin, stdout
	t.Cleanup(func() {
		processStdin, processStdout = prevIn, prevOut
	})
}

// TestServeWithSignals_UsesProcessStreamsAndDrains covers the
// ServeWithSignals entry point itself: it must bind to the process streams and
// converge cleanly when a signal arrives.
func TestServeWithSignals_UsesProcessStreamsAndDrains(t *testing.T) {
	client := servermocks.NewClient(t)
	s, lc, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)

	serverRead, clientIn := io.Pipe()
	clientOut, serverWrite := io.Pipe()
	t.Cleanup(func() {
		_ = serverRead.Close()
		_ = serverWrite.Close()
		_ = clientIn.Close()
		_ = clientOut.Close()
	})
	withProcessStreams(t, serverRead, serverWrite)

	sigChan := make(chan os.Signal, 2)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- ServeWithSignals(s, lc, sigChan, log.New(io.Discard, "", 0))
	}()

	sigChan <- syscall.SIGTERM
	select {
	case err := <-serveErr:
		assert.NoError(t, err)
	case <-time.After(ShutdownTimeout + time.Second):
		t.Fatal("ServeWithSignals did not return after signal")
	}
	assert.True(t, lc.IsShuttingDown())
}

// TestServe_ReturnsOnEOF covers the Serve entry point (default signal setup)
// via the client-disconnect/EOF path, including its signal.Stop cleanup.
func TestServe_ReturnsOnEOF(t *testing.T) {
	client := servermocks.NewClient(t)
	s, lc, err := New(Options{Client: client, Mode: ModeLazy})
	require.NoError(t, err)

	serverRead, clientIn := io.Pipe()
	_, serverWrite := io.Pipe()
	t.Cleanup(func() {
		_ = serverRead.Close()
		_ = serverWrite.Close()
	})
	withProcessStreams(t, serverRead, serverWrite)

	serveErr := make(chan error, 1)
	go func() { serveErr <- Serve(s, lc) }()

	// Closing the client's write half produces EOF on the server's stdin.
	require.NoError(t, clientIn.Close())
	select {
	case err := <-serveErr:
		assert.NoError(t, err)
	case <-time.After(ShutdownTimeout + time.Second):
		t.Fatal("Serve did not return after stdin EOF")
	}
	assert.True(t, lc.IsShuttingDown())
}

// TestServeOnStreams_DrainTimeoutAfterClientDisconnect covers the EOF branch's
// drain-timeout path: the client disconnects while work that ignores
// cancellation is in flight, so the drain exceeds its window and returns
// ErrShutdownTimeout.
func TestServeOnStreams_DrainTimeoutAfterClientDisconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real shutdown-timeout test in short mode")
	}
	lc := stuckLifecycle(t)
	s := mcpserver.NewMCPServer("test", "1.0")

	serverRead, clientIn := io.Pipe()
	clientOut, serverWrite := io.Pipe()

	sigChan := make(chan os.Signal, 2)
	serveErr := make(chan error, 1)
	logger := log.New(io.Discard, "", 0)
	go func() {
		serveErr <- serveOnStreams(s, lc, sigChan, logger, serverRead, serverWrite)
	}()

	// Give the listener a moment to start reading, then close the client side
	// to produce EOF on the server's stdin.
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, clientIn.Close())
	require.NoError(t, clientOut.Close())

	select {
	case err := <-serveErr:
		assert.ErrorIs(t, err, ErrShutdownTimeout)
	case <-time.After(ShutdownTimeout + 3*time.Second):
		t.Fatal("EOF path did not time out the drain as expected")
	}
}

// TestNew_ReusesProvidedLifecycle covers the Options.Lifecycle injection path.
func TestNew_ReusesProvidedLifecycle(t *testing.T) {
	client := servermocks.NewClient(t)
	lc := lifecycle.New()

	s, returned, err := New(Options{Client: client, Lifecycle: lc})
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Same(t, lc, returned)
}
