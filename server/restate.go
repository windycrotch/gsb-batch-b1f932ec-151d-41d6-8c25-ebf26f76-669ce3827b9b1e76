package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/internal"
	restateerrors "github.com/restatedev/sdk-go/internal/errors"
	pbinternal "github.com/restatedev/sdk-go/internal/generated"
	"github.com/restatedev/sdk-go/internal/identity"
	"github.com/restatedev/sdk-go/internal/log"
	"github.com/restatedev/sdk-go/internal/restatecontext"
	"github.com/restatedev/sdk-go/internal/statemachine"
	"go.opentelemetry.io/otel/propagation"
)

// retryableCode is the HTTP status to report for a non-terminal error from the state
// machine, defaulting to 500 when the error carries no code.
func retryableCode(err error) int {
	if re := restateerrors.AsRetryableError(err); re != nil {
		return int(re.Code())
	}
	return http.StatusInternalServerError
}

type ServiceProtocolVersion int32
type ServiceDiscoveryProtocolVersion int32

const (
	ServiceDiscoveryProtocolVersion_UNKNOWN ServiceDiscoveryProtocolVersion = 0
	ServiceDiscoveryProtocolVersion_V1      ServiceDiscoveryProtocolVersion = 1
	ServiceDiscoveryProtocolVersion_V2      ServiceDiscoveryProtocolVersion = 2
	ServiceDiscoveryProtocolVersion_V3      ServiceDiscoveryProtocolVersion = 3
	ServiceDiscoveryProtocolVersion_V4      ServiceDiscoveryProtocolVersion = 4
	// V5 adds alwaysEagerStateKeys, which this SDK doesn't use: the manifest is the same as V4.
	ServiceDiscoveryProtocolVersion_V5 ServiceDiscoveryProtocolVersion = 5
	// V6 adds preemptable.
	ServiceDiscoveryProtocolVersion_V6 ServiceDiscoveryProtocolVersion = 6
	minServiceDiscoveryProtocolVersion                                 = ServiceDiscoveryProtocolVersion_V2
	maxServiceDiscoveryProtocolVersion                                 = ServiceDiscoveryProtocolVersion_V6
	minServiceProtocolVersion                                          = 5
	maxServiceProtocolVersion                                          = 7
)

var xRestateServer = `restate-sdk-go/unknown`

var tracePropagator = propagation.TraceContext{}

func init() {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	for _, dep := range bi.Deps {
		if dep.Path == "github.com/restatedev/sdk-go" {
			xRestateServer = "restate-sdk-go/" + dep.Version
			break
		}
	}
}

// Restate represents a Restate HTTP handler to which services or virtual objects may be attached.
type Restate struct {
	logHandler     slog.Handler
	dropReplayLogs bool
	systemLog      *slog.Logger
	definitions    map[string]restate.ServiceDefinition
	keyIDs         []string
	keySet         identity.KeySetV1
	protocolMode   internal.ProtocolMode
}

// NewRestate creates a new instance of Restate server
func NewRestate() *Restate {
	handler := slog.Default().Handler()
	return &Restate{
		logHandler:     handler,
		systemLog:      slog.New(log.NewRestateContextHandler(handler)),
		dropReplayLogs: true,
		definitions:    make(map[string]restate.ServiceDefinition),
		protocolMode:   internal.ProtocolMode_BIDI_STREAM,
	}
}

// WithLogger overrides the slog handler used by the SDK (which defaults to the slog Default())
// You may specify with dropReplayLogs whether to drop logs that originated from handler code
// while the invocation was replaying. If they are not dropped, you may still determine the replay
// status in a slog.Handler using [github.com/restatedev/sdk-go/logging.LogContextFrom]
func (r *Restate) WithLogger(h slog.Handler, dropReplayLogs bool) *Restate {
	r.dropReplayLogs = dropReplayLogs
	r.systemLog = slog.New(log.NewRestateContextHandler(h))
	r.logHandler = h
	return r
}

// WithIdentityV1 attaches v1 request identity public keys to this server. All incoming requests will be validated
// against one of these keys.
func (r *Restate) WithIdentityV1(keys ...string) *Restate {
	r.keyIDs = append(r.keyIDs, keys...)
	return r
}

// Bidirectional is used to change the protocol mode advertised to Restate on discovery
// In bidirectional mode, Restate will keep the request body open even after we have started to respond,
// allowing for more work to be done without suspending.
// This is supported over HTTP2 and, in some cases (where there is no buffering proxy), with HTTP1.1.
// When serving over a non-bidirectional channel (eg, Cloudflare Workers), use .Bidirectional(false) otherwise your handlers may get stuck.
func (r *Restate) Bidirectional(bidi bool) *Restate {
	if bidi {
		r.protocolMode = internal.ProtocolMode_BIDI_STREAM
	} else {
		r.protocolMode = internal.ProtocolMode_REQUEST_RESPONSE
	}
	return r
}

// Bind attaches a Service Definition (a Service or Virtual Object) to this server
func (r *Restate) Bind(definition restate.ServiceDefinition) *Restate {
	if _, ok := r.definitions[definition.Name()]; ok {
		// panic because this is a programming error
		// to register multiple definitions with the same name
		panic("service definition with the same name exists")
	}

	r.definitions[definition.Name()] = definition

	return r
}

// IncompatibleOption identifies a single service or handler option that cannot be
// expressed with the negotiated discovery protocol version and cannot be safely ignored.
type IncompatibleOption struct {
	// Service is the name of the service carrying the incompatible option.
	Service string `json:"service"`
	// Handler is the name of the handler carrying the incompatible option, empty for
	// service-level options.
	Handler string `json:"handler,omitempty"`
	// Option is the manifest field name of the incompatible option.
	Option string `json:"option"`
	// RequiredDiscoveryProtocolVersion is the minimum discovery protocol version able
	// to express this option.
	RequiredDiscoveryProtocolVersion int `json:"requiredDiscoveryProtocolVersion"`
}

// IncompatibleOptionsError is returned by discover when one or more configured options
// cannot be expressed with the negotiated discovery protocol version and are not safe
// to ignore. It lists every incompatible option so operators can locate and fix all of
// them at once, instead of discovering them one failed request at a time.
type IncompatibleOptionsError struct {
	// NegotiatedDiscoveryProtocolVersion is the version that was negotiated for the
	// rejected request.
	NegotiatedDiscoveryProtocolVersion int                  `json:"negotiatedDiscoveryProtocolVersion"`
	Options                            []IncompatibleOption `json:"incompatibleOptions"`
}

func (e *IncompatibleOptionsError) Error() string {
	parts := make([]string, 0, len(e.Options))
	for _, o := range e.Options {
		location := fmt.Sprintf("service %q", o.Service)
		if o.Handler != "" {
			location = fmt.Sprintf("handler %q of service %q", o.Handler, o.Service)
		}
		parts = append(parts, fmt.Sprintf("%s: option %q requires discovery protocol version %d or higher", location, o.Option, o.RequiredDiscoveryProtocolVersion))
	}
	return fmt.Sprintf("discovery failed: %d option(s) cannot be expressed with the negotiated discovery protocol version %d: %s",
		len(e.Options), e.NegotiatedDiscoveryProtocolVersion, strings.Join(parts, "; "))
}

// MarshalJSON adds the human-readable message alongside the structured details.
func (e *IncompatibleOptionsError) MarshalJSON() ([]byte, error) {
	type alias IncompatibleOptionsError
	return json.Marshal(struct {
		Message string `json:"message"`
		alias
	}{
		Message: e.Error(),
		alias:   alias(*e),
	})
}

// droppedOptions records, per manifest option name, the locations (service or
// service/handler) where an option was silently dropped because the negotiated
// discovery protocol version cannot express it and dropping it is safe.
type droppedOptions map[string][]string

func (d droppedOptions) add(option, location string) {
	d[option] = append(d[option], location)
}

// discoveryVersionGate decides, per option, how to handle an option that is set but
// cannot be expressed with the negotiated discovery protocol version: options that are
// safe to ignore are dropped (and logged), all others are collected into an
// IncompatibleOptionsError so the request fails with an actionable response.
type discoveryVersionGate struct {
	version      ServiceDiscoveryProtocolVersion
	dropped      droppedOptions
	incompatible []IncompatibleOption
}

// optionGating describes how a single option behaves under version negotiation.
type optionGating struct {
	// name is the manifest field name of the option.
	name string
	// minVersion is the minimum discovery protocol version able to express the option.
	minVersion ServiceDiscoveryProtocolVersion
	// safeToIgnore is true only when an older server's behavior already matches every
	// value of the option (preemptable: old servers never preempt invocations) or the
	// option is a pure performance hint with no semantic effect (enableLazyState: old
	// servers simply load state eagerly). Everything else - ingress visibility,
	// lifecycle timeouts, retention guarantees, retry semantics - changes behavior the
	// user explicitly asked for and must be rejected rather than silently dropped.
	safeToIgnore bool
}

var (
	gateAbortTimeout          = optionGating{"abortTimeout", ServiceDiscoveryProtocolVersion_V3, false}
	gateEnableLazyState       = optionGating{"enableLazyState", ServiceDiscoveryProtocolVersion_V3, true}
	gateIdempotencyRetention  = optionGating{"idempotencyRetention", ServiceDiscoveryProtocolVersion_V3, false}
	gateInactivityTimeout     = optionGating{"inactivityTimeout", ServiceDiscoveryProtocolVersion_V3, false}
	gateIngressPrivate        = optionGating{"ingressPrivate", ServiceDiscoveryProtocolVersion_V3, false}
	gateJournalRetention      = optionGating{"journalRetention", ServiceDiscoveryProtocolVersion_V3, false}
	gateWorkflowRetention     = optionGating{"workflowCompletionRetention", ServiceDiscoveryProtocolVersion_V3, false}
	gateInvocationRetryPolicy = optionGating{"invocationRetryPolicy", ServiceDiscoveryProtocolVersion_V4, false}
	gatePreemptable           = optionGating{"preemptable", ServiceDiscoveryProtocolVersion_V6, true}
)

// check applies the gating rule for one option occurrence. It returns true when the
// option may be emitted into the manifest (unset, or expressible at the negotiated
// version), and false when it must be omitted (dropped or rejected).
func (g *discoveryVersionGate) check(service, handler string, gating optionGating, set bool) bool {
	if !set || g.version >= gating.minVersion {
		return true
	}
	location := service
	if handler != "" {
		location = service + "/" + handler
	}
	if gating.safeToIgnore {
		g.dropped.add(gating.name, location)
	} else {
		g.incompatible = append(g.incompatible, IncompatibleOption{
			Service:                          service,
			Handler:                          handler,
			Option:                           gating.name,
			RequiredDiscoveryProtocolVersion: int(gating.minVersion),
		})
	}
	return false
}

// err returns the collected IncompatibleOptionsError, or nil when nothing was rejected.
func (g *discoveryVersionGate) err() error {
	if len(g.incompatible) == 0 {
		return nil
	}
	slices.SortFunc(g.incompatible, func(a, b IncompatibleOption) int {
		if c := strings.Compare(a.Service, b.Service); c != 0 {
			return c
		}
		if c := strings.Compare(a.Handler, b.Handler); c != 0 {
			return c
		}
		return strings.Compare(a.Option, b.Option)
	})
	return &IncompatibleOptionsError{
		NegotiatedDiscoveryProtocolVersion: int(g.version),
		Options:                            g.incompatible,
	}
}

func (r *Restate) discover(protocolVersion ServiceDiscoveryProtocolVersion) (resource *internal.Endpoint, err error) {
	resource = &internal.Endpoint{
		ProtocolMode:       r.protocolMode,
		MinProtocolVersion: minServiceProtocolVersion,
		MaxProtocolVersion: maxServiceProtocolVersion,
		Services:           make([]internal.Service, 0, len(r.definitions)),
	}
	// Servers older than the version an option was introduced in reject unknown manifest
	// fields, so every version-gated option goes through the gate: safely ignorable
	// options are dropped (and logged below), the rest fail discovery with an
	// IncompatibleOptionsError naming the exact service/handler and option.
	gate := discoveryVersionGate{version: protocolVersion, dropped: droppedOptions{}}

	for serviceName, definition := range r.definitions {
		var metadata map[string]string
		var documentation string
		var abortTimeout *int
		var enableLazyState *bool
		var idempotencyRetention *int
		var inactivityTimeout *int
		var ingressPrivate *bool
		var preemptable *bool
		var journalRetention *int
		var retryPolicyInitialInterval, retryPolicyMaxInterval, retryPolicyMaxAttempts *int
		var retryPolicyFactor *float64
		var retryPolicyOnMaxAttempts *string

		// Check if there's options to apply
		if definition.GetOptions() != nil {
			opts := definition.GetOptions()

			metadata = opts.Metadata
			documentation = opts.Documentation
			if gate.check(serviceName, "", gateAbortTimeout, opts.AbortTimeout != nil) && opts.AbortTimeout != nil {
				abortTimeoutMs := int(opts.AbortTimeout.Milliseconds())
				abortTimeout = &abortTimeoutMs
			}
			if gate.check(serviceName, "", gateEnableLazyState, opts.EnableLazyState != nil) {
				enableLazyState = opts.EnableLazyState
			}
			if gate.check(serviceName, "", gateIdempotencyRetention, opts.IdempotencyRetention != nil) && opts.IdempotencyRetention != nil {
				idempotencyRetentionMs := int(opts.IdempotencyRetention.Milliseconds())
				idempotencyRetention = &idempotencyRetentionMs
			}
			if gate.check(serviceName, "", gateInactivityTimeout, opts.InactivityTimeout != nil) && opts.InactivityTimeout != nil {
				inactivityTimeoutMs := int(opts.InactivityTimeout.Milliseconds())
				inactivityTimeout = &inactivityTimeoutMs
			}
			if gate.check(serviceName, "", gateIngressPrivate, opts.IngressPrivate != nil) {
				ingressPrivate = opts.IngressPrivate
			}
			if gate.check(serviceName, "", gatePreemptable, opts.Preemptable != nil) {
				preemptable = opts.Preemptable
			}
			if gate.check(serviceName, "", gateJournalRetention, opts.JournalRetention != nil) && opts.JournalRetention != nil {
				journalRetentionMs := int(opts.JournalRetention.Milliseconds())
				journalRetention = &journalRetentionMs
			}
			if gate.check(serviceName, "", gateInvocationRetryPolicy, opts.InvocationRetryPolicy != nil) && opts.InvocationRetryPolicy != nil {
				p := opts.InvocationRetryPolicy
				if p.InitialInterval != nil {
					v := int(p.InitialInterval.Milliseconds())
					retryPolicyInitialInterval = &v
				}
				if p.MaxInterval != nil {
					v := int(p.MaxInterval.Milliseconds())
					retryPolicyMaxInterval = &v
				}
				if p.ExponentiationFactor != nil {
					v := float64(*p.ExponentiationFactor)
					retryPolicyFactor = &v
				}
				if p.MaxAttempts != nil {
					v := int(*p.MaxAttempts)
					retryPolicyMaxAttempts = &v
				}
				if p.OnMaxAttempts != nil {
					v := string(*p.OnMaxAttempts)
					retryPolicyOnMaxAttempts = &v
				}
			}
		}
		service := internal.Service{
			Name:                            serviceName,
			Ty:                              definition.Type(),
			Handlers:                        make([]internal.Handler, 0, len(definition.Handlers())),
			Metadata:                        metadata,
			Documentation:                   &documentation,
			AbortTimeout:                    abortTimeout,
			EnableLazyState:                 enableLazyState,
			IdempotencyRetention:            idempotencyRetention,
			InactivityTimeout:               inactivityTimeout,
			IngressPrivate:                  ingressPrivate,
			Preemptable:                     preemptable,
			RetryPolicyInitialInterval:      retryPolicyInitialInterval,
			RetryPolicyMaxInterval:          retryPolicyMaxInterval,
			RetryPolicyMaxAttempts:          retryPolicyMaxAttempts,
			RetryPolicyExponentiationFactor: retryPolicyFactor,
			RetryPolicyOnMaxAttempts:        retryPolicyOnMaxAttempts,
			JournalRetention:                journalRetention,
		}

		for handlerName, handler := range definition.Handlers() {
			var metadata map[string]string
			var documentation string
			var abortTimeout *int
			var enableLazyState *bool
			var idempotencyRetention *int
			var inactivityTimeout *int
			var ingressPrivate *bool
			var preemptable *bool
			var journalRetention *int
			var workflowCompletionRetention *int
			var handlerRetryPolicyInitialInterval, handlerRetryPolicyMaxInterval, handlerRetryPolicyMaxAttempts *int
			var handlerRetryPolicyFactor *float64
			var handlerRetryPolicyOnMaxAttempts *string

			// Check if there's options to apply
			if handler.GetOptions() != nil {
				opts := handler.GetOptions()

				metadata = opts.Metadata
				documentation = opts.Documentation
				if gate.check(serviceName, handlerName, gateAbortTimeout, opts.AbortTimeout != nil) && opts.AbortTimeout != nil {
					abortTimeoutMs := int(opts.AbortTimeout.Milliseconds())
					abortTimeout = &abortTimeoutMs
				}
				if gate.check(serviceName, handlerName, gateEnableLazyState, opts.EnableLazyState != nil) {
					enableLazyState = opts.EnableLazyState
				}
				if gate.check(serviceName, handlerName, gateIdempotencyRetention, opts.IdempotencyRetention != nil) && opts.IdempotencyRetention != nil {
					idempotencyRetentionMs := int(opts.IdempotencyRetention.Milliseconds())
					idempotencyRetention = &idempotencyRetentionMs
				}
				if gate.check(serviceName, handlerName, gateInactivityTimeout, opts.InactivityTimeout != nil) && opts.InactivityTimeout != nil {
					inactivityTimeoutMs := int(opts.InactivityTimeout.Milliseconds())
					inactivityTimeout = &inactivityTimeoutMs
				}
				if gate.check(serviceName, handlerName, gateIngressPrivate, opts.IngressPrivate != nil) {
					ingressPrivate = opts.IngressPrivate
				}
				if gate.check(serviceName, handlerName, gatePreemptable, opts.Preemptable != nil) {
					preemptable = opts.Preemptable
				}
				if gate.check(serviceName, handlerName, gateJournalRetention, opts.JournalRetention != nil) && opts.JournalRetention != nil {
					journalRetentionMs := int(opts.JournalRetention.Milliseconds())
					journalRetention = &journalRetentionMs
				}
				serviceWorkflowRetention := definition.GetOptions() != nil && definition.GetOptions().WorkflowRetention != nil
				if gate.check(serviceName, handlerName, gateWorkflowRetention, serviceWorkflowRetention || opts.WorkflowRetention != nil) {
					if serviceWorkflowRetention && *handler.HandlerType() == internal.ServiceHandlerType_WORKFLOW {
						// Apply service level configuration here
						workflowCompletionRetentionMs := int(definition.GetOptions().WorkflowRetention.Milliseconds())
						workflowCompletionRetention = &workflowCompletionRetentionMs
					}
					if opts.WorkflowRetention != nil {
						workflowCompletionRetentionMs := int(opts.WorkflowRetention.Milliseconds())
						workflowCompletionRetention = &workflowCompletionRetentionMs
					}
				}
				if gate.check(serviceName, handlerName, gateInvocationRetryPolicy, opts.InvocationRetryPolicy != nil) && opts.InvocationRetryPolicy != nil {
					p := opts.InvocationRetryPolicy
					if p.InitialInterval != nil {
						v := int(p.InitialInterval.Milliseconds())
						handlerRetryPolicyInitialInterval = &v
					}
					if p.MaxInterval != nil {
						v := int(p.MaxInterval.Milliseconds())
						handlerRetryPolicyMaxInterval = &v
					}
					if p.ExponentiationFactor != nil {
						v := float64(*p.ExponentiationFactor)
						handlerRetryPolicyFactor = &v
					}
					if p.MaxAttempts != nil {
						v := int(*p.MaxAttempts)
						handlerRetryPolicyMaxAttempts = &v
					}
					if p.OnMaxAttempts != nil {
						v := string(*p.OnMaxAttempts)
						handlerRetryPolicyOnMaxAttempts = &v
					}
				}
			}
			service.Handlers = append(service.Handlers, internal.Handler{
				Name:                            handlerName,
				Input:                           handler.InputPayload(),
				Output:                          handler.OutputPayload(),
				Ty:                              handler.HandlerType(),
				Metadata:                        metadata,
				Documentation:                   &documentation,
				AbortTimeout:                    abortTimeout,
				EnableLazyState:                 enableLazyState,
				IdempotencyRetention:            idempotencyRetention,
				InactivityTimeout:               inactivityTimeout,
				IngressPrivate:                  ingressPrivate,
				Preemptable:                     preemptable,
				RetryPolicyInitialInterval:      handlerRetryPolicyInitialInterval,
				RetryPolicyMaxInterval:          handlerRetryPolicyMaxInterval,
				RetryPolicyMaxAttempts:          handlerRetryPolicyMaxAttempts,
				RetryPolicyExponentiationFactor: handlerRetryPolicyFactor,
				RetryPolicyOnMaxAttempts:        handlerRetryPolicyOnMaxAttempts,
				JournalRetention:                journalRetention,
				WorkflowCompletionRetention:     workflowCompletionRetention,
			})
		}
		slices.SortFunc(service.Handlers, func(a, b internal.Handler) int {
			return cmp.Compare(a.Name, b.Name)
		})
		resource.Services = append(resource.Services, service)
	}
	slices.SortFunc(resource.Services, func(a, b internal.Service) int {
		return cmp.Compare(a.Name, b.Name)
	})

	// Reject the request if any option cannot be expressed at the negotiated version and
	// is not safe to ignore. All incompatible options are reported at once.
	if err := gate.err(); err != nil {
		return nil, err
	}

	// Warn about safely ignored options; the services still register, without those fields.
	for _, option := range slices.Sorted(maps.Keys(gate.dropped)) {
		locations := gate.dropped[option]
		slices.Sort(locations)
		r.systemLog.Warn(
			fmt.Sprintf("The '%s' option is set, but the Restate server doesn't support it (requires a newer discovery protocol version). The option will be ignored.", option),
			slog.Any("usedIn", locations),
		)
	}

	return
}

func (r *Restate) handleHealthRequest(writer http.ResponseWriter) {
	writer.Header().Set("Content-Type", "text/plain")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte("ok"))
}

func (r *Restate) handleDiscoveryRequest(writer http.ResponseWriter, req *http.Request) {
	r.systemLog.DebugContext(req.Context(), "Processing discovery request")

	acceptVersionsString := req.Header.Get("accept")
	if acceptVersionsString == "" {
		writer.WriteHeader(http.StatusUnsupportedMediaType)
		writer.Write([]byte("missing accept header"))

		return
	}

	serviceDiscoveryProtocolVersion := selectSupportedServiceDiscoveryProtocolVersion(acceptVersionsString)

	if serviceDiscoveryProtocolVersion == ServiceDiscoveryProtocolVersion_UNKNOWN {
		writer.WriteHeader(http.StatusUnsupportedMediaType)
		writer.Write([]byte(fmt.Sprintf("Unsupported service discovery protocol version '%s'", acceptVersionsString)))
		return
	}

	response, err := r.discover(serviceDiscoveryProtocolVersion)
	if err != nil {
		var incompatibleErr *IncompatibleOptionsError
		if errors.As(err, &incompatibleErr) {
			// Report every incompatible option with its service/handler location so the
			// caller can pinpoint exactly what the negotiated version cannot express.
			body, marshalErr := json.Marshal(incompatibleErr)
			if marshalErr != nil {
				writer.WriteHeader(http.StatusInternalServerError)
				writer.Write([]byte(marshalErr.Error()))
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusInternalServerError)
			writer.Write(body)
			return
		}
		writer.WriteHeader(http.StatusInternalServerError)
		writer.Write([]byte(err.Error()))

		return
	}

	bytes, err := json.Marshal(response)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)
		writer.Write([]byte(err.Error()))

		return
	}

	writer.Header().Add("Content-Type", serviceDiscoveryProtocolVersionToHeaderValue(serviceDiscoveryProtocolVersion))
	if _, err := writer.Write(bytes); err != nil {
		r.systemLog.LogAttrs(req.Context(), slog.LevelError, "Failed to write discovery information", log.Error(err))
	}
}

func selectSupportedServiceDiscoveryProtocolVersion(accept string) ServiceDiscoveryProtocolVersion {
	maxVersion := ServiceDiscoveryProtocolVersion_UNKNOWN

	for _, versionString := range strings.Split(accept, ",") {
		version := parseServiceDiscoveryProtocolVersion(versionString)
		if isServiceDiscoveryProtocolVersionSupported(version) && version > maxVersion {
			maxVersion = version
		}
	}

	return maxVersion
}

func parseServiceDiscoveryProtocolVersion(versionString string) ServiceDiscoveryProtocolVersion {
	if strings.TrimSpace(versionString) == "application/vnd.restate.endpointmanifest.v1+json" {
		return ServiceDiscoveryProtocolVersion_V1
	}
	if strings.TrimSpace(versionString) == "application/vnd.restate.endpointmanifest.v2+json" {
		return ServiceDiscoveryProtocolVersion_V2
	}
	if strings.TrimSpace(versionString) == "application/vnd.restate.endpointmanifest.v3+json" {
		return ServiceDiscoveryProtocolVersion_V3
	}
	if strings.TrimSpace(versionString) == "application/vnd.restate.endpointmanifest.v4+json" {
		return ServiceDiscoveryProtocolVersion_V4
	}
	if strings.TrimSpace(versionString) == "application/vnd.restate.endpointmanifest.v5+json" {
		return ServiceDiscoveryProtocolVersion_V5
	}
	if strings.TrimSpace(versionString) == "application/vnd.restate.endpointmanifest.v6+json" {
		return ServiceDiscoveryProtocolVersion_V6
	}

	return ServiceDiscoveryProtocolVersion_UNKNOWN
}

func isServiceDiscoveryProtocolVersionSupported(version ServiceDiscoveryProtocolVersion) bool {
	return version >= minServiceDiscoveryProtocolVersion && version <= maxServiceDiscoveryProtocolVersion
}

func serviceDiscoveryProtocolVersionToHeaderValue(serviceDiscoveryProtocolVersion ServiceDiscoveryProtocolVersion) string {
	switch serviceDiscoveryProtocolVersion {
	case ServiceDiscoveryProtocolVersion_V1:
		return "application/vnd.restate.endpointmanifest.v1+json"
	case ServiceDiscoveryProtocolVersion_V2:
		return "application/vnd.restate.endpointmanifest.v2+json"
	case ServiceDiscoveryProtocolVersion_V3:
		return "application/vnd.restate.endpointmanifest.v3+json"
	case ServiceDiscoveryProtocolVersion_V4:
		return "application/vnd.restate.endpointmanifest.v4+json"
	case ServiceDiscoveryProtocolVersion_V5:
		return "application/vnd.restate.endpointmanifest.v5+json"
	case ServiceDiscoveryProtocolVersion_V6:
		return "application/vnd.restate.endpointmanifest.v6+json"
	}
	panic(fmt.Sprintf("unexpected service discovery protocol version %d", serviceDiscoveryProtocolVersion))
}

// takes care of function call
func (r *Restate) handleInvokeRequest(service, method string, writer http.ResponseWriter, request *http.Request) {
	// Make Request context cancellable, we'll need this to unblock reads later on
	ctx, cancel := context.WithCancel(request.Context())
	request = request.WithContext(ctx)

	// Create new connection. cancel will be invoked when the connection is closed.
	stream := newStream(writer, request)

	serviceMethod := fmt.Sprintf("%s/%s", service, method)
	logger := r.systemLog.With("method", slog.StringValue(serviceMethod))

	defer func() {
		cancel()

		if err := stream.Drain(); err != nil {
			logger.WarnContext(ctx, "Failed to drain request stream", log.Error(err))
		}
	}()

	definition, ok := r.definitions[service]
	if !ok {
		logger.WarnContext(ctx, "Service not found")
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	handler, ok := definition.Handlers()[method]
	if !ok {
		logger.WarnContext(ctx, "Method not found on service")
		writer.WriteHeader(http.StatusNotFound)
	}

	// Instantiate vm
	core, err := statemachine.NewCore(ctx)
	if err != nil {
		return
	}
	var headers []*pbinternal.Header
	for k, v := range request.Header {
		header := pbinternal.Header{}
		header.SetKey(k)
		header.SetValue(v[0])
		headers = append(headers, &header)
	}
	stateMachine, err := core.NewStateMachine(ctx, headers)
	if err != nil {
		logger.WarnContext(ctx, "Error when instantiating the state machine", slog.Any("err", err))
		writer.WriteHeader(retryableCode(err))
		return
	}

	// Free state machine at the end of the request
	defer func() {
		if err = stateMachine.Free(ctx); err != nil {
			logger.WarnContext(ctx, "Error when freeing the state machine", slog.Any("err", err))
		}
		if err = core.Close(ctx); err != nil {
			logger.WarnContext(ctx, "Error when closing the core", slog.Any("err", err))
		}
	}()

	// Write response headers
	responseHeaders, err := stateMachine.GetResponseHead(ctx)
	if err != nil {
		logger.WarnContext(ctx, "Error when getting response head from the state machine", slog.Any("err", err))
		writer.WriteHeader(retryableCode(err))
		return
	}
	for _, h := range responseHeaders.GetHeaders() {
		writer.Header().Add(h.GetKey(), h.GetValue())
	}

	// Now buffer input entries until the state machine is ready to execute
	buf := restatecontext.BufPool.Get().([]byte)
	for {
		isReadyToExecute, err := stateMachine.IsReadyToExecute(ctx)
		if err != nil {
			logger.WarnContext(ctx, "Error when preparing the state machine", slog.Any("err", err))
			writer.WriteHeader(retryableCode(err))
			return
		}
		if isReadyToExecute {
			break
		}
		read, err := stream.Read(buf)
		// from the io.Reader docs:
		// Callers should always process the n > 0 bytes returned before considering the error err.
		// Doing so correctly handles I/O errors that happen after reading some bytes and also both of the allowed EOF behaviors.
		if read > 0 {
			if _, err = stateMachine.NotifyInput(ctx, buf[0:read]); err != nil {
				logger.WarnContext(ctx, "Error when notifying input to the state machine", slog.Any("err", err))
				writer.WriteHeader(retryableCode(err))
				return
			}
		}
		if err == io.EOF {
			if err = stateMachine.NotifyInputClosed(ctx); err != nil {
				logger.WarnContext(ctx, "Error when notifying input closed to the state machine", slog.Any("err", err))
				writer.WriteHeader(http.StatusInternalServerError)
				return
			}
		} else if err != nil {
			logger.WarnContext(ctx, "Error when reading the input stream", slog.Any("err", err))
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
	}

	// From this point on, we're good,
	// let's send back 200 and start processing
	writer.WriteHeader(200)

	logHandler := r.logHandler.WithAttrs([]slog.Attr{
		slog.String("method", serviceMethod),
	})

	restatecontext.BufPool.Put(buf)

	// Run the handler
	if err := restatecontext.ExecuteInvocation(ctx, logger, stateMachine, stream, handler, r.dropReplayLogs, logHandler, request.Header); err != nil {
		r.systemLog.LogAttrs(ctx, slog.LevelError, "Failed to handle invocation", log.Error(err))
	}
}

func (r *Restate) handler(writer http.ResponseWriter, request *http.Request) {
	ctx := tracePropagator.Extract(request.Context(), propagation.HeaderCarrier(request.Header))
	request = request.WithContext(ctx)

	writer.Header().Add("x-restate-server", xRestateServer)

	if request.RequestURI == "/health" {
		r.handleHealthRequest(writer)
		return
	}

	if r.keySet != nil {
		if err := identity.ValidateRequestIdentity(r.keySet, request.RequestURI, request.Header); err != nil {
			r.systemLog.LogAttrs(request.Context(), slog.LevelError, "Rejecting request as its JWT did not validate", log.Error(err))

			writer.WriteHeader(http.StatusUnauthorized)
			writer.Write([]byte("Unauthorized"))

			return
		}
	}

	if request.RequestURI == "/discover" {
		r.handleDiscoveryRequest(writer, request)
		return
	}

	if r.protocolMode == internal.ProtocolMode_BIDI_STREAM && !request.ProtoAtLeast(2, 0) {
		// bidi http1.1 requires enabling full duplex
		rc := http.NewResponseController(writer)
		if err := rc.EnableFullDuplex(); err != nil {
			r.systemLog.LogAttrs(request.Context(), slog.LevelError, "Could not enable full duplex mode on the underlying HTTP1 transport, server must be created with .Bidirectional(false)", log.Error(err))

			writer.WriteHeader(http.StatusInternalServerError)
			writer.Write([]byte("BIDI_STREAM not supported"))

			return
		}
	}

	serviceProtocolVersionString := request.Header.Get("content-type")
	if serviceProtocolVersionString == "" {
		r.systemLog.ErrorContext(request.Context(), "Missing content-type header")

		writer.WriteHeader(http.StatusUnsupportedMediaType)
		writer.Write([]byte("missing content-type header"))

		return
	}

	// we expecting the uri to be something like `/invoke/{service}/{method}`
	// so
	if !strings.HasPrefix(request.RequestURI, "/invoke/") {
		r.systemLog.LogAttrs(request.Context(), slog.LevelError, "Invalid request path", slog.String("path", request.RequestURI))
		writer.WriteHeader(http.StatusNotFound)
		return
	}

	parts := strings.Split(strings.TrimPrefix(request.RequestURI, "/invoke/"), "/")
	if len(parts) != 2 {
		r.systemLog.LogAttrs(request.Context(), slog.LevelError, "Invalid request path", slog.String("path", request.RequestURI))
		writer.WriteHeader(http.StatusNotFound)

		return
	}

	r.handleInvokeRequest(parts[0], parts[1], writer, request)
}

// Handler obtains a [http.HandlerFunc] representing the bound services which can be passed to other types of server.
// Ensure that .Bidirectional(false) is set when serving over a channel that doesn't support full-duplex request and response.
func (r *Restate) Handler() (http.HandlerFunc, error) {
	if r.keyIDs == nil {
		r.systemLog.Warn("Accepting requests without validating request signatures; handler access must be restricted")
	} else {
		ks, err := identity.ParseKeySetV1(r.keyIDs)
		if err != nil {
			return nil, fmt.Errorf("invalid request identity keys: %w", err)
		}
		r.keySet = ks
		r.systemLog.Info("Validating requests using signing keys", "keys", r.keyIDs)
	}

	return http.HandlerFunc(r.handler), nil
}

// Start starts a HTTP2 server serving the bound services
func (r *Restate) Start(ctx context.Context, address string) error {
	handler, err := r.Handler()
	if err != nil {
		return err
	}

	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)

	server := &http.Server{
		Handler:           handler,
		Protocols:         &protocols,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if err := server.Shutdown(shutdownCtx); err != nil {
			r.systemLog.Error("Server shutdown error", "error", err)
		}
	}()

	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("failed to listen on address %s: %w", address, err)
	}

	r.systemLog.Info(fmt.Sprintf("Restate SDK started listening on %s", listener.Addr()))

	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("server error: %w", err)
	}

	return nil
}
