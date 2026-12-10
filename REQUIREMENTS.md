---

## Product Requirements Document

**Project type:** Distributed admission control service  
**Primary language:** Go  
**Status:** Proposed  
**Primary focus:** Concurrency, resource management and distributed coordination

---

## 1. Problem Statement

Applications running in shared environments often compete for limited resources such as database connections, worker capacity and external API quotas.

A single tenant or resource-intensive workload can consume disproportionate capacity, causing increased latency, resource exhaustion and degraded service for other tenants.

Traditional rate limiting controls how frequently requests arrive. However, it does not necessarily control how many expensive operations are executing simultaneously.

Gatekeeper provides a centralized admission control service that determines whether an operation should be allowed, wait for capacity or be rejected.

Its primary responsibility is to enforce resource limits consistently across multiple application instances.

## 2. Product Objective

Build a multi-tenant admission control service that:

- Enforces concurrent operation limits per tenant.
- Enforces global concurrency limits across multiple instances.
- Prevents capacity from being exceeded during concurrent requests.
- Supports temporary permits with expiration.
- Handles abandoned permits and duplicate release requests safely.
- Provides bounded waiting and request cancellation.
- Exposes operational metrics for understanding capacity and contention.

The system should prioritize correctness, predictable resource usage and failure handling over feature count.

## 3. Core Concepts

### Admission decisions

Every acquisition request produces one of three decisions:

| Decision | Meaning                                                                                      |
| -------- | -------------------------------------------------------------------------------------------- |
| ALLOW    | Capacity is available and a permit is granted.                                               |
| WAIT     | Capacity is temporarily unavailable and the request may wait within its configured deadline. |
| REJECT   | Capacity is unavailable or the request violates a configured policy.                         |

### Resource limits

Gatekeeper initially supports:

- Global concurrency limit.
- Per-tenant concurrency limit.
- Per-resource concurrency limit.

A request must satisfy every applicable limit before receiving a permit.

### Permits

A permit represents permission to execute one protected operation.

Every permit has:

- Unique permit ID.
- Tenant ID.
- Resource identifier.
- Creation timestamp.
- Expiration timestamp.
- Current status.

Permits must be explicitly released or eventually expire.

## 4. Functional Requirements

### FR-01: Tenant Management

- Support multiple tenants.
- Associate admission policies with individual tenants.
- Prevent one tenant from consuming capacity reserved for another tenant's limits.
- Reject requests from unknown or inactive tenants.

### FR-02: Admission Control

- Accept operation acquisition requests.
- Evaluate global, tenant and resource-level concurrency limits.
- Grant a permit only when all applicable limits allow it.
- Return a clear decision and reason when admission is denied.
- Never exceed configured concurrency limits under concurrent acquisition attempts.

### FR-03: Permit Lifecycle

- Generate a unique permit ID for every successful acquisition.
- Support explicit permit release.
- Make release operations idempotent.
- Automatically expire abandoned permits.
- Prevent a permit from being released more than once in a way that incorrectly increases available capacity.
- Support permit renewal within configured limits.

### FR-04: Bounded Waiting

- Allow requests to wait for available capacity.
- Enforce a maximum waiting duration.
- Support request cancellation through context cancellation.
- Limit the number of waiting requests.
- Reject requests when the waiting capacity is exhausted.

### FR-05: Distributed Coordination

- Support multiple Gatekeeper instances.
- Maintain shared permit accounting across instances.
- Ensure acquisition and release operations are atomic.
- Handle simultaneous acquisition attempts without exceeding global or tenant limits.
- Recover capacity when permits expire.

### FR-06: Policy Management

- Configure global and tenant-level limits.
- Update policies without restarting the service.
- Persist policy configuration.
- Define how policy changes affect existing permits.

## 5. System Requirements

### Consistency and correctness

The following invariant must hold:

**Active permits must never exceed the configured concurrency limit.**

This must remain true across multiple Gatekeeper instances, not merely within one process.

### Failure handling

- Redis unavailability must not silently allow unlimited admissions.
- The initial implementation should fail closed when distributed permit state cannot be verified.
- Expired permits must eventually release capacity.
- Duplicate requests and releases must not corrupt permit accounting.
- Service shutdown must stop new work and handle outstanding requests predictably.

### Performance

- Keep admission decisions lightweight.
- Avoid unbounded queues and goroutine growth.
- Measure acquisition latency, contention and throughput.
- Identify bottlenecks before attempting optimization.

### Observability

Expose metrics for:

- Active permits.
- Available capacity.
- Rejected acquisitions.
- Waiting requests.
- Permit expiration.
- Permit acquisition latency.
- Permit release failures.
- Redis operation failures.

Use structured logs and distributed tracing for request-level investigation.

## 6. Proposed Architecture

**Go service**

- HTTP API.
- Admission controller.
- Policy evaluation.
- Permit lifecycle management.
- Bounded waiting.

**PostgreSQL**

- Tenant information.
- Admission policies.
- Policy change history.

**Redis**

- Shared active permit state.
- Atomic acquisition and release operations.
- Permit expiration and recovery.

**Observability**

- Prometheus metrics.
- OpenTelemetry traces.
- Structured logging.

PostgreSQL stores durable configuration. Redis manages short-lived operational state.

## 7. API Requirements

The initial service should expose a small HTTP API.

| Endpoint                        | Purpose                             |
| ------------------------------- | ----------------------------------- |
| `POST /v1/permits/acquire`      | Request admission for an operation. |
| `POST /v1/permits/{id}/release` | Release an acquired permit.         |
| `POST /v1/permits/{id}/renew`   | Extend a permit's lease.            |
| `GET /v1/permits/{id}`          | Inspect permit status.              |
| `GET /v1/policies/{tenantId}`   | Retrieve tenant admission policy.   |
| `PUT /v1/policies/{tenantId}`   | Update tenant admission policy.     |
| `GET /health`                   | Service health check.               |

The API should expose clear response codes and structured error responses.

## 8. Scope and Milestones

### Milestone 1: In-memory admission controller

- Implement acquisition and release.
- Implement global and per-tenant concurrency limits.
- Protect shared state using Go synchronization primitives.
- Implement bounded waiting and cancellation.
- Write deterministic concurrent tests.
- Run the Go race detector.

**Completion criteria:** Concurrent requests cannot violate configured limits within one process.

### Milestone 2: Distributed admission control

- Introduce Redis-backed permit accounting.
- Implement atomic acquisition and release.
- Support permit expiration and renewal.
- Run multiple Gatekeeper instances against the same Redis instance.
- Test simultaneous acquisitions across instances.
- Test duplicate releases and abandoned permits.

**Completion criteria:** The global and tenant concurrency invariants hold across multiple independent service instances.

### Milestone 3: Operational reliability

- Add persistent policy configuration in PostgreSQL.
- Implement policy updates.
- Handle Redis failures explicitly.
- Implement graceful shutdown.
- Add metrics, structured logging and tracing.
- Test resource exhaustion and recovery scenarios.

**Completion criteria:** The service exposes enough operational information to diagnose contention, failures and capacity exhaustion.

### Milestone 4: Validation

- Perform concurrent load tests.
- Compare single-instance and multi-instance behaviour.
- Test permit expiration and recovery.
- Simulate Redis unavailability.
- Profile CPU and memory usage.
- Document performance characteristics and limitations.

**Completion criteria:** Publish reproducible test results and explain the system's correctness guarantees and failure tradeoffs.

## 9. Non-Goals

The initial project will not attempt to implement:

- A general-purpose API gateway.
- A complete distributed job queue.
- A distributed locking framework.
- Weighted fair scheduling.
- Multi-region coordination.
- Kubernetes integration.
- A frontend dashboard.
- A general-purpose rate-limiting platform.
- A replacement for Redis or other infrastructure products.

These features should not be introduced unless a demonstrated requirement justifies them.

## 10. Engineering Questions to Resolve

The implementation should explicitly investigate:

1. How can permit acquisition be atomic across multiple instances?
2. How should permit expiration work when a process crashes?
3. What happens when a permit expires but the original operation is still executing?
4. How should duplicate acquisition and release requests behave?
5. What happens when Redis becomes unavailable?
6. How should policy changes interact with already-active permits?
7. How can waiting requests avoid unbounded memory and goroutine consumption?
8. How can tenant isolation be maintained under contention?

These questions are central to the project. They should drive design decisions and experiments rather than being treated as implementation details.

## 11. Success Criteria

Gatekeeper is successful when it demonstrates:

- Correct concurrency enforcement within one process.
- Correct distributed concurrency enforcement across multiple instances.
- Safe permit lifecycle management.
- Bounded resource consumption.
- Predictable behaviour during dependency failures.
- Measurable performance under concurrent workloads.
- Useful observability for diagnosing system behaviour.

**The project's success is measured by correctness under concurrency and failure, not by the number of features or technologies used.**

**Project 2: Config propagation**

_Distributed configuration control plane_

Demonstrates:

- Control plane and agent architecture
- Long-lived connections
- Configuration versioning
- Event propagation and acknowledgements
- Reconnection and eventual consistency
- Reconciliation after missed updates

**Best aligned with:** Platform engineering, infrastructure software and distributed systems.

V2

Gatekeeper
Product Requirements Document
Project type: Internal distributed admission control service
Primary language: Go
Status: Proposed
Primary focus: Concurrency, resource management, distributed
coordination and service integration

1. Problem Statement
   Applications running in shared environments compete for finite resources
   such as database connections, worker capacity and external API quotas.

A tenant or resource-intensive workload can consume disproportionate
capacity, increasing latency and degrading service for other tenants.

Traditional rate limiting controls how frequently requests arrive. It
does not necessarily control how many expensive operations are executing
simultaneously.

Gatekeeper is an independently deployed internal infrastructure service
that decides whether a product application may begin a protected
operation, should wait for capacity or must be rejected.

Gatekeeper centralizes admission decisions and permit accounting across
multiple application instances and, eventually, multiple products.
Product applications remain responsible for executing the admitted
operation and releasing its permit.

Gatekeeper is not initially an API gateway, reverse proxy, public
developer platform or general-purpose rate-limiting product. 2. Product Objectives
Build a multi-product, multi-tenant admission control service that:

- Enforces global, product-level, tenant-level and resource-level
  concurrency limits.
- Coordinates limits consistently across multiple Gatekeeper
  instances.
- Grants temporary permits before protected work begins.
- Supports explicit, idempotent permit release.
- Recovers capacity from abandoned permits through expiration.
- Supports bounded waiting and request cancellation.
- Keeps tenant provisioning separate from admission-policy management.
- Allows different products to retain ownership of their tenant and
  business data.
- Exposes operational metrics for capacity, contention and failures.
- Keeps the admission engine independent of HTTP so a future gateway
  or proxy can reuse it.
  The system prioritizes correctness, predictable resource usage and
  failure handling over feature count.

3. Architectural Principles and Boundaries
   3.1 Gatekeeper is an internal service
   Product backends communicate with Gatekeeper over an authenticated
   internal service-to-service API.

End users and external product clients do not call Gatekeeper directly,
configure its policies or need to know its internal implementation.

Product teams integrate Gatekeeper at the point where protected work is
about to start. The product backend supplies trusted context such as
product identity, tenant identity and resource identity.

The initial project does not require a publicly distributed SDK. A thin
internal integration helper may be added for a product's own backend if
it reduces repetitive HTTP handling, but it must not own policy
decisions or permit accounting.
3.2 Control plane and data plane
Control plane responsibilities: - Register and deactivate product
applications and tenants. - Manage admission policies and their
versions. - Validate policy changes. - Persist configuration and policy
history. - Provide administrative APIs for trusted operators or
provisioning systems.

Data plane responsibilities: - Authenticate internal callers. -
Validate acquisition context. - Evaluate applicable policies. -
Atomically acquire and release permits. - Enforce leases, bounded
waiting and cancellation. - Return a clear admission decision.

The initial implementation may deploy these responsibilities as one Go
service. Keep their packages and interfaces logically separated so they
can be scaled or deployed separately if a demonstrated need emerges.
3.3 Ownership of data
Each product remains authoritative for its own tenant and business
records. Gatekeeper must not connect directly to every product database
or become the owner of product-specific tenant data.

Gatekeeper maintains a minimal local registry needed for admission
decisions, such as: - Product/application identifier. - Product tenant
identifier. - Active/inactive status. - Optional external reference or
metadata needed for administration.

Gatekeeper owns its admission policies and policy history in its
PostgreSQL database.

Redis stores short-lived operational state such as active permits and
coordination data.

A product can provision or synchronize tenant registration through a
trusted administrative API or an event-driven integration. The initial
implementation should choose one simple provisioning path and keep the
boundary replaceable.

Source-of-truth rule: - Product database: tenant identity and
business lifecycle. - Gatekeeper PostgreSQL: admission policy and
Gatekeeper-side registration state. - Gatekeeper Redis: active permit
state and temporary coordination data.

Do not independently edit the same authoritative tenant attributes in
both systems. Gatekeeper's local registry is a projection/reference for
enforcement, not a replacement for the product's tenant database.
3.4 Future gateway direction
The admission core must not depend on HTTP request objects,
reverse-proxy types or a specific product.

In the future, a gateway or reverse proxy may: 1. Authenticate an
incoming request. 2. Resolve the product, tenant and protected resource. 3. invoke the same admission core. 4. Forward, delay or reject the
request based on the result. 5. Release the permit when the proxied
operation completes.

This is an evolution path, not part of the initial scope. Do not build
proxy routing, traffic management or gateway configuration now. 4. Core Concepts
4.1 Product/application
A product is an internal application registered with Gatekeeper. It
provides a namespace for tenant identifiers and resource policies.

The product identifier is established through trusted service
authentication/configuration. It must not be trusted solely because an
external caller supplied it in an HTTP body.
4.2 Tenant
A tenant belongs to a product. Tenant identifiers are scoped by product,
so two products may use the same tenant identifier without sharing
admission state or policy accidentally.

Unknown or inactive product/tenant registrations are rejected.
4.3 Resource
A resource identifies the protected capacity within a product, for
example: - report-generation - payment-processing -
document-export - external-provider-x

Resource identifiers should be stable, product-defined names. Gatekeeper
does not need to understand the business implementation behind a
resource.
4.4 Admission decisions
Each acquisition attempt produces one of three outcomes:
Decision Meaning
ALLOW Capacity is available and a permit
has been granted.

WAIT Capacity is unavailable, but the
request may wait within configured
bounds.
REJECT The request cannot be admitted or
violates a policy or service
constraint.
For an HTTP acquisition API, a completed wait may ultimately return
ALLOW or REJECT; WAIT can also represent an explicit non-blocking
decision if that mode is supported. The API contract must distinguish a
decision to wait from a permit already being granted.
4.5 Limits
Initial limit dimensions: - Global limit across Gatekeeper. -
Product-level limit. - Per-tenant limit within a product. - Per-resource
limit, scoped to the product and optionally tenant.

A request must satisfy every applicable limit before a permit is
granted.

The product-level dimension is included to prevent one integrated
product from consuming all shared capacity. Policy precedence and
whether limits are hierarchical must be specified and tested.
4.6 Permits
A permit is a temporary authorization to execute one protected
operation. It is not a distributed lock and does not guarantee that the
underlying operation itself is safe to repeat.

Every permit includes: - Unique permit ID. - Product/application ID. -
Tenant ID. - Resource identifier. - Optional operation/request
reference. - Creation timestamp. - Expiration timestamp. - Lease
duration or renewal information. - Current status.

A permit is acquired before protected work starts and released after the
work finishes. It must be explicitly released or eventually expire. 5. Primary Integration and Permit Lifecycle
5.1 Expected product integration
The product backend owns the business request lifecycle. It decides
which internal operation requires admission and supplies trusted
identity and resource context to Gatekeeper.

Typical flow:

1. An incoming request reaches a product backend.
2. The backend authenticates the caller and resolves the tenant from
   trusted application context.
3. The backend identifies the protected resource/operation.
4. The backend calls Gatekeeper's internal acquire API.
5. Gatekeeper authenticates the product service, validates the product
   and tenant registration, loads applicable policies and attempts an
   atomic acquisition.
6. If admitted, Gatekeeper returns a permit ID and lease expiry.
7. The product backend executes the protected operation.
8. The backend releases the permit in a finally/deferred cleanup
   path.
9. If the backend crashes or cannot release, the permit expires and
   Gatekeeper reclaims capacity.
   The end user never needs to call Gatekeeper or know the configured
   limits.
   5.2 Acquire request context
   The acquisition contract should carry enough information to evaluate
   policy without exposing policy configuration to the product caller.

Conceptual request:
{
"tenant_id": "tenant-123",
"resource": "report-generation",
"request_id": "operation-456",
"wait_timeout_ms": 0
}
The authenticated service identity determines the product/application.
Do not allow a caller to impersonate another product by changing a body
field.

request_id or an explicit idempotency key should let Gatekeeper
recognize safe retries after network timeouts. Define whether repeated
acquisition with the same key returns the original permit, its current
state or a conflict. A retry must not silently consume a second permit.

The product caller should not send arbitrary limits, current capacity or
policy overrides. Those are owned by Gatekeeper's control plane.
5.3 Acquisition response
An allowed response should include: - Decision. - Permit ID. - Lease
expiry or lease duration. - Relevant policy/version reference where
useful for diagnostics.

A denied response should include: - Decision. - Stable machine-readable
reason code. - Whether retrying may be useful. - Optional retry
guidance, without promising capacity will be available at that time.

Do not expose sensitive tenant or global operational details
unnecessarily.
5.4 Release
The product backend releases a permit by ID using its authenticated
service identity.

Release must be idempotent: - First valid release transitions the permit
to released. - Repeated release does not increase capacity again. - A
product must not be able to release another product's permit. - Unknown,
expired and already-released permits have defined responses.

Use defer or equivalent guaranteed cleanup in the product's request
lifecycle, while treating lease expiration as the crash-recovery safety
net.
5.5 Lease expiration and renewal
Permits have a bounded lease. Expiration recovers capacity when a
product process crashes or loses the ability to release.

Renewal may extend a permit only within configured limits and while it
is valid. Renewal must be authenticated and idempotent where retries are
possible.

Important limitation: expiration does not stop the original
operation. If a permit expires while work is still running, Gatekeeper
may admit replacement work and the real resource can become
oversubscribed. The design must therefore: - Choose lease durations
appropriate to protected operations. - Support renewal for legitimately
long-running operations. - Expose expiration metrics and logs. -
Document that clients must stop or safely handle work if they lose their
lease, where the product can enforce that. - Consider fencing tokens for
resources that need protection against stale permit holders before
claiming stronger guarantees.

A lease alone cannot guarantee that a crashed or partitioned client has
stopped executing.
5.6 Waiting
Waiting is an optional admission behavior, not an unbounded queue.

- Enforce a maximum wait duration.
- Support request cancellation through context cancellation.
- Limit waiting requests globally and by applicable scope.
- Reject when waiting capacity is exhausted.
- Avoid unbounded goroutine creation.
- Ensure cancellation removes or invalidates the waiter safely.
- Define fairness behavior; do not promise strict fairness unless
  implemented and tested.
  The initial product integration can use immediate acquisition
  (wait_timeout_ms = 0) while bounded waiting is implemented and
  validated as a separate capability.

6. Functional Requirements
   FR-01: Product and Tenant Registration

- Support multiple registered products/applications.
- Support multiple tenants within each product.
- Scope tenant identity by product.
- Associate active/inactive status with product and tenant
  registrations.
- Reject unknown or inactive products and tenants.
- Provide a trusted provisioning/synchronization mechanism.
- Keep product-specific business and tenant records in the product's
  own database.
- Do not require Gatekeeper to connect directly to each product
  database.
  FR-02: Policy Management
- Configure global, product, tenant and resource-level limits.
- Persist policies in Gatekeeper PostgreSQL.
- Update policies without restarting the service.
- Record policy changes and versions.
- Define policy precedence and how changes affect existing permits.
- Prevent product callers from supplying or overriding policy values.
- Provide authenticated administrative operations separate from the
  acquisition API.
  FR-03: Admission Control
- Accept internal acquisition requests.
- Derive product identity from authenticated service identity.
- Evaluate all applicable limits.
- Grant a permit only when all limits allow it.
- Return clear decisions and machine-readable reasons.
- Never exceed configured concurrency limits under concurrent
  acquisition attempts.
- Support retry-safe acquisition semantics through an
  idempotency/request key.
  FR-04: Permit Lifecycle
- Generate a unique permit ID for each successful acquisition.
- Bind permits to product, tenant and resource.
- Support explicit permit release.
- Make release idempotent.
- Automatically expire abandoned permits.
- Support bounded renewal.
- Prevent duplicate release from incorrectly increasing available
  capacity.
- Define behavior for retries, expired permits and stale permit
  holders.
  FR-05: Bounded Waiting
- Allow acquisition requests to wait within configured bounds.
- Enforce maximum waiting duration.
- Support cancellation.
- Limit waiting requests.
- Reject when waiting capacity is exhausted.
- Avoid unbounded queues and goroutine growth.
  FR-06: Distributed Coordination
- Support multiple Gatekeeper instances.
- Maintain shared permit accounting.
- Ensure acquisition, release and renewal are atomic.
- Handle simultaneous acquisitions without exceeding global, product,
  tenant or resource limits.
- Recover capacity when permits expire.
- Ensure idempotency state and permit state remain consistent.
  FR-07: Internal Service Security
- Authenticate product services using a service-to-service mechanism.
- Authorize each service for its registered product and permitted
  operations.
- Derive product identity from authenticated credentials, not an
  untrusted request field.
- Validate tenant membership within the authenticated product.
- Prevent cross-product permit inspection, release or policy access.
- Keep administrative policy and provisioning endpoints restricted to
  trusted operators/services.
- Avoid exposing the internal API publicly.
  FR-08: Operational Visibility
  Expose metrics for: - Active permits by permitted dimensions. -
  Available capacity where meaningful. - Rejected acquisitions by
  reason. - Waiting requests and wait duration. - Permit expiration. -
  Permit acquisition latency. - Permit release failures. -
  Duplicate/idempotent requests. - Redis operation failures. - Policy
  lookup and provisioning failures.

Use structured logs and distributed tracing for request-level
investigation. Avoid high-cardinality metric labels such as arbitrary
tenant IDs unless carefully bounded. 7. System Architecture
7.1 Go service
Logical components: - Internal HTTP API and authentication. -
Product/tenant registry. - Admission controller. - Policy evaluation. -
Permit lifecycle manager. - Bounded waiting coordinator. -
Administrative policy/provisioning API. - Metrics, tracing and
structured logging.

Keep the admission controller transport-independent. HTTP handlers
translate API requests into domain inputs and domain decisions into HTTP
responses.
7.2 PostgreSQL
Stores durable control-plane data: - Product/application
registrations. - Gatekeeper-side tenant registrations or projections. -
Admission policies. - Policy versions and change history. -
Provisioning/synchronization metadata where required.

PostgreSQL is not the active permit counter.
7.3 Redis
Stores short-lived operational state: - Active permits. - Atomic
counters or equivalent permit accounting. - Lease/expiration data. -
Idempotency records with bounded retention. - Waiting coordination
state, if required by the selected design.

Acquisition must atomically check and reserve every applicable limit. A
sequence of independent non-atomic reads and writes is not sufficient.

Redis scripts or another carefully justified atomic mechanism should
enforce the invariant across all relevant dimensions.
7.4 Observability

- Prometheus metrics.
- OpenTelemetry traces.
- Structured logs.
  Trace acquisition and release across the product service and Gatekeeper
  using correlation/trace context. Do not use tracing as a substitute for
  durable idempotency.
  7.5 Logical request flow
  Product Backend
  |
  | authenticated acquire(product identity from service credentials,
  | tenant ID, resource, request/idempotency key)
  v
  Gatekeeper Internal API
  |
  v
  Admission Controller
  |---- Product/Tenant Registry and Policy Repository (PostgreSQL)
  |
  v
  Atomic Permit Store (Redis)
  |
  +---- ALLOW: return permit ID and lease expiry
  +---- WAIT: wait within configured bounds, or return wait outcome
  +---- REJECT: return reason code

Product Backend
|
+---- execute protected operation
|
+---- release permit in cleanup path 8. Initial API Requirements
The first API is an internal service-to-service interface, not a public
API for end users.
Endpoint Purpose
POST /internal/v1/permits/acquire Request admission for a protected
operation.

POST /internal/v1/permits/{id}/release Release an acquired permit.

POST /internal/v1/permits/{id}/renew Extend a valid permit lease.

GET /internal/v1/permits/{id} Inspect permit status within
authorized scope.

POST /internal/v1/products Register a product/application
through a trusted provisioning
path.

PUT /internal/v1/products/{productId}/tenants/{tenantId} Register or update a tenant
projection/status.

GET /internal/v1/policies/{productId}/{tenantId} Retrieve policy for authorized
administrative/integration use
where needed.

PUT /internal/v1/policies/{productId}/{tenantId} Update policy through an authorized
control-plane caller.
GET /health Liveness/readiness health checks.
The exact route layout may change. Keep data-plane acquisition/release
endpoints distinct in authorization and responsibility from
control-plane provisioning/policy endpoints.

Define structured errors and stable reason codes. Do not expose
administrative policy mutation to ordinary product runtime credentials. 9. Non-Goals
The initial project will not implement: - A general-purpose API
gateway. - Reverse proxying or request forwarding. - Public SDK
distribution or end-user integration. - A general-purpose rate-limiting
platform. - A distributed job queue. - A distributed locking
framework. - Weighted fair scheduling. - Multi-region coordination. -
Kubernetes integration. - A frontend dashboard. - Direct database
integrations with every product. - Product-specific business logic or
tenant lifecycle ownership. - Automatic discovery of protected
operations inside product applications.

These should not be introduced without a demonstrated requirement. 10. Engineering Questions to Resolve

1. How can acquisition atomically reserve global, product, tenant and
   resource capacity?
2. How is product identity securely derived from service
   authentication?
3. How are tenant registrations provisioned and reconciled when the
   product database changes?
4. What is the idempotency contract when an acquire request times out
   after Gatekeeper has granted a permit?
5. How should permit expiration work when a product process crashes?
6. What happens when a permit expires but the original operation is
   still executing?
7. When are fencing tokens necessary to prevent stale permit holders
   from affecting protected resources?
8. How should duplicate releases and renewals behave?
9. What happens when Redis becomes unavailable?
10. How do policy changes interact with already-active permits?
11. How can waiting requests avoid unbounded memory and goroutine
    consumption?
12. How is tenant isolation maintained under contention?
13. What happens if tenant provisioning is delayed or a tenant is
    deactivated while permits are active?
14. What are the consistency and recovery guarantees if Redis restarts
    or loses data?
    These questions should drive design decisions and experiments rather
    than being treated as implementation details.
15. Scope and Milestones
    Milestone 1: In-memory admission core

- Define transport-independent admission and permit interfaces.
- Implement global and per-tenant limits; include product scoping in
  identifiers and policy model.
- Implement acquisition and release.
- Protect shared state using Go synchronization primitives.
- Define retry/idempotency behavior for the in-memory implementation.
- Implement bounded waiting and cancellation.
- Write deterministic concurrent tests.
- Run the Go race detector.
  Completion criteria: Concurrent requests cannot violate configured
  limits within one process, and product/tenant namespaces cannot collide.
  Milestone 2: Internal service integration
- Add authenticated internal HTTP acquire and release endpoints.
- Add product and tenant registration sufficient for admission.
- Add a minimal internal provisioning path.
- Integrate a sample product backend through service-to-service calls.
- Verify that product identity is derived from authenticated service
  credentials.
- Test acquire timeouts, retries, duplicate releases and cleanup
  behavior.
  Completion criteria: A product backend can acquire before work and
  release after work without exposing Gatekeeper to end users or allowing
  callers to configure policies.
  Milestone 3: Distributed admission control
- Introduce Redis-backed permit accounting.
- Implement atomic acquisition and release across all applicable limit
  dimensions.
- Add permit expiration and renewal.
- Add bounded idempotency records.
- Run multiple Gatekeeper instances against the same Redis instance.
- Test simultaneous acquisitions across instances.
- Test duplicate releases, retries and abandoned permits.
  Completion criteria: Global, product and tenant concurrency
  invariants hold across independent Gatekeeper instances.
  Milestone 4: Control-plane persistence and reliability
- Persist product/tenant registry projections and policies in
  PostgreSQL.
- Implement policy updates and versioning.
- Define and test policy-change behavior for active permits.
- Implement tenant deactivation and provisioning reconciliation
  behavior.
- Handle Redis failures explicitly and fail closed when permit state
  cannot be verified.
- Implement graceful shutdown.
- Add metrics, structured logging and tracing.
  Completion criteria: Policy and registration state survive restarts,
  failures are explicit, and operators can diagnose contention and
  capacity issues.
  Milestone 5: Validation
- Perform concurrent load tests.
- Compare single-instance and multi-instance behavior.
- Test permit expiration and recovery.
- Simulate Redis unavailability and recovery.
- Test product/tenant isolation.
- Test acquire retries after simulated network timeouts.
- Profile CPU and memory usage.
- Document performance characteristics, correctness guarantees and
  limitations.
  Completion criteria: Publish reproducible test results and explain
  the system's correctness guarantees and failure tradeoffs.

12. Success Criteria
    Gatekeeper is successful when it demonstrates: - Correct concurrency
    enforcement within one process. - Correct distributed enforcement across
    multiple instances. - Isolation between products and their tenants. -
    Secure internal service-to-service integration. - Clear separation
    between product-owned tenant data and Gatekeeper-owned admission
    policies. - Safe permit acquisition, release, renewal and expiration. -
    Bounded resource consumption. - Predictable behavior during dependency
    failures. - Measurable performance under concurrent workloads. - Useful
    observability for diagnosing contention and failures. - An admission
    core that can be reused by a future gateway without redesigning the core
    logic.

The project's success is measured by correctness under concurrency and
failure, not by the number of features or technologies used.
Appendix A: Future Gateway Evolution
A future gateway may add: - Reverse proxy and upstream routing. -
Authentication integration and request identity resolution. -
Product/tenant/resource mapping rules. - Admission checks before
forwarding. - Permit release after upstream completion or
cancellation. - Gateway-specific configuration and operational controls.

The gateway should call the same admission domain interface used by the
initial internal HTTP API. It should not create a second implementation
of concurrency accounting.

This appendix is a design constraint for the current architecture, not a
commitment to implement gateway functionality in the initial project.
