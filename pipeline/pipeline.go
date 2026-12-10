package pipeline

import (
	"context"
	"errors"
	"log/slog"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/utils/reflect"
)

// ErrPipelineTimeout is returned when the pipeline cannot finish before the
// context deadline is reached (or the context is Canceled). Its message is
// kept stable so callers and existing tests can match it by string.
var ErrPipelineTimeout = errors.New("pipeline timed out")

type Pipeline interface {
	// WithNextHandler append a handler to the end of the pipeline.
	WithNextHandler(handler handlers.Handler) Pipeline
	// Process executes the handlers in the pipeline in order.
	// If using customized handlers, please make sure next#Call is executed if it's not the last handler.
	// Process respects context.Deadline, and would return a timeout error immediately when deadline is reached.
	// The context passed to every handler is Canceled as soon as a layer observes the deadline, so
	// context-aware handlers and their downstream calls converge promptly; handlers that ignore the
	// context are still not forcibly killed (Go cannot terminate a goroutine), but the pipeline never
	// waits for them and never spawns additional work after cancellation.
	Process(ctx context.Context, in *event.Message) error
}

type pipeline struct {
	handlers []handlers.Handler
}

func New() Pipeline {
	return &pipeline{
		handlers: make([]handlers.Handler, 0),
	}
}

func (p *pipeline) WithNextHandler(handler handlers.Handler) Pipeline {
	p.handlers = append(p.handlers, handler)

	return p
}

type next func(ctx context.Context, in *event.Message) error

func (n next) Call(ctx context.Context, in *event.Message) error {
	return n(ctx, in)
}

func (p *pipeline) Process(ctx context.Context, in *event.Message) error {
	// A per-execution cancellable context. It inherits the caller's deadline
	// and is actively Canceled by the timeout branch below, which propagates
	// cancellation to every handler sharing the context and prevents further
	// cooperative work after the caller has already received the timeout.
	processCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	process := next(func(_ context.Context, _ *event.Message) error {
		return nil
	})
	for i := len(p.handlers) - 1; i >= 0; i-- {
		index := i
		processNext := process
		process = func(handlerCtx context.Context, message *event.Message) error {
			// Do not start a handler once the deadline/cancellation has already
			// fired; this avoids spawning fresh executors (and their side
			// effects) after the pipeline has timed out.
			if err := handlerCtx.Err(); err != nil {
				slog.Error("pipeline timed out before handler started", slog.Int("index", index),
					slog.String("handler", reflect.GetType(p.handlers[index])), slog.Any("cause", err))

				return ErrPipelineTimeout
			}

			errorChan := make(chan error, 1)
			go func(index int, errorChan chan error) {
				errorChan <- p.handlers[index].Process(handlerCtx, message, processNext)
			}(index, errorChan)

			select {
			case gotError := <-errorChan:
				if gotError != nil {
					slog.Error("pipeline failed with error", slog.Int("index", index),
						slog.String("handler", reflect.GetType(p.handlers[index])), slog.Any("error", gotError))
				}

				return gotError
			case <-handlerCtx.Done():
				slog.Error("pipeline timed out", slog.Int("index", index),
					slog.String("handler", reflect.GetType(p.handlers[index])))
				// Propagate cancellation to the whole execution context so
				// context-aware handlers release resources and stop producing
				// side effects as soon as possible.
				cancel()

				return ErrPipelineTimeout
			}
		}
	}

	return process(processCtx, in)
}
