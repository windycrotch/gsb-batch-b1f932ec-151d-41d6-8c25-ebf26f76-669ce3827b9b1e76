// Package gateway is the library entrypoint. Embed the gateway in your own
// process with New, or run the standalone binary in cmd/gateway.
package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/inja-online/llm-gateway/config"
	"github.com/inja-online/llm-gateway/hooks"
	"github.com/inja-online/llm-gateway/hooks/jsonl"
	"github.com/inja-online/llm-gateway/hooks/webhook"
	"github.com/inja-online/llm-gateway/proxy"
)

type Option func(*options)

type options struct {
	extraHooks []hooks.Hook
}

// WithHook registers an additional in-process usage hook.
func WithHook(h hooks.Hook) Option {
	return func(o *options) { o.extraHooks = append(o.extraHooks, h) }
}

// Handler is the gateway HTTP handler plus lifecycle control.
type Handler struct {
	http.Handler
	server  *proxy.Server
	closers []io.Closer
}

// Shutdown stops accepting new requests and converges in-flight streaming
// requests into attributable usage records (estimated where the stream was
// cut), waiting for them until ctx expires. Call it before closing the
// serving http.Server so no in-flight request loses its usage record.
// Owned sinks (jsonl file) are closed afterwards so buffered state is flushed.
func (h *Handler) Shutdown(ctx context.Context) error {
	err := h.server.Shutdown(ctx)
	for _, c := range h.closers {
		_ = c.Close()
	}
	return err
}

// New builds the gateway HTTP handler from config. Hooks configured in the
// YAML (jsonl, webhook) are wired automatically; WithHook adds more.
func New(cfg *config.Config, opts ...Option) (http.Handler, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	var all hooks.Multi
	var closers []io.Closer
	if cfg.Hooks.JSONL != nil {
		sink, err := jsonl.New(cfg.Hooks.JSONL.Output)
		if err != nil {
			return nil, fmt.Errorf("hooks.jsonl: %w", err)
		}
		all = append(all, sink)
		closers = append(closers, sink)
	}
	if cfg.Hooks.Webhook != nil {
		all = append(all, webhook.New(cfg.Hooks.Webhook.URL, cfg.Hooks.Webhook.Timeout))
	}
	all = append(all, o.extraHooks...)
	srv := proxy.NewServer(cfg, all)
	return &Handler{Handler: srv.Handler(), server: srv, closers: closers}, nil
}
