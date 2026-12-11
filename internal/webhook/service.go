package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gjovanovicst/auth_api/pkg/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	retryWorkerPoll  = 30 * time.Second
	maxResponseBytes = 1024 // Store first 1 KB of response body
	secretPrefix     = "whsec_"

	// redeliverBatchLimit caps how many terminal failures one "retry all" call
	// inspects. Both are deliberately small: a bulk redelivery is an operator
	// action, not a replay engine.
	redeliverBatchLimit = 200
	// maxBulkRedeliveries is the hard cap on attempts a single bulk call queues.
	// Everything past it stays terminal and is simply not queued.
	maxBulkRedeliveries = 50

	// shutdownDrain is how long Shutdown waits for in-flight HTTP attempts to
	// finish. Anything still running after this is requeued to a worker-claimable
	// state, so the requirement "settled or retryable within 5 seconds" holds.
	shutdownDrain = 5 * time.Second
	// workerBatch is how many due rows one worker tick claims.
	workerBatch = 100

	// auditEventRedelivered is the activity log event type written for every
	// manual redelivery, so operators can trace who replayed what.
	auditEventRedelivered = "WEBHOOK_REDELIVERED"
	auditSeverity         = "IMPORTANT"
)

// Errors returned by the redelivery paths. Handlers map them onto HTTP statuses.
var (
	// ErrDeliveryNotFound means no delivery row carries the requested ID.
	ErrDeliveryNotFound = errors.New("delivery not found")
	// ErrEndpointNotFound means the endpoint the delivery belongs to no longer exists.
	ErrEndpointNotFound = errors.New("webhook endpoint not found")
	// ErrEndpointInactive means the endpoint was deleted or switched off.
	ErrEndpointInactive = errors.New("webhook endpoint is inactive")
	// ErrServiceStopped means a redelivery was requested while the service is
	// draining on shutdown and no longer accepts new work.
	ErrServiceStopped = errors.New("webhook service is shutting down")
)

// flight represents one in-progress enqueue for a (endpoint, payload) key.
// Concurrent redelivery requests that arrive while the leader is enqueuing block
// on done and are then reported as duplicates, so an entire click-burst coalesces
// into a single database insert regardless of how its goroutines are scheduled.
type flight struct {
	done chan struct{}
}

// coalescer serializes concurrent requests for the same key: the first caller
// (the leader) runs the work, every concurrent caller (a joiner) waits for it and
// receives joinErr instead of doing the work itself.
type coalescer struct {
	mu      sync.Mutex
	flights map[string]*flight
}

func newCoalescer() *coalescer {
	return &coalescer{flights: make(map[string]*flight)}
}

// do runs leader when the caller wins the key, otherwise waits for the in-progress
// leader and returns joinErr. A leader's own error is returned unchanged.
func (c *coalescer) do(key string, joinErr error, leader func() error) error {
	c.mu.Lock()
	if f, ok := c.flights[key]; ok {
		c.mu.Unlock()
		<-f.done
		return joinErr
	}
	f := &flight{done: make(chan struct{})}
	c.flights[key] = f
	c.mu.Unlock()

	err := leader()

	c.mu.Lock()
	delete(c.flights, key)
	c.mu.Unlock()
	close(f.done)
	return err
}

// Service manages webhook endpoint registration, event dispatching, HMAC signing,
// and the background retry worker.
type Service struct {
	repo   deliveryStore
	cipher *Cipher

	stopCh    chan struct{}
	stopOnce  sync.Once
	stopped   atomic.Bool
	wg        sync.WaitGroup
	workerRun chan struct{} // kicked to make the worker poll immediately

	// coalesce collapses concurrent redelivery/dispatch requests for the same
	// (endpoint, payload) so a click-burst performs exactly one durable insert.
	coalesce *coalescer

	// inFlight maps a running delivery's key to its cancel func so Shutdown can
	// interrupt in-flight HTTP calls. Ownership is per delivery goroutine; the
	// authoritative no-duplicate guarantee is the database unique index.
	inFlight sync.Map // map[string]context.CancelFunc

	// lifecycle makes goroutine registration mutually exclusive with shutdown.
	// dispatch holds RLock across its stopped-check and wg.Add, while Shutdown
	// takes the write lock before wg.Wait, so an Add can never land after Wait
	// has begun (the classic WaitGroup misuse race).
	lifecycle sync.RWMutex
}

// NewService creates a new webhook service and starts the background retry worker.
// secretCipher may be nil when WEBHOOK_SECRET_ENCRYPTION_KEY is not configured; the
// service then refuses to create or sign endpoints (see EnsureKeyMaterial).
func NewService(repo *Repository, secretCipher *Cipher) *Service {
	s := newService(repo, secretCipher)
	go s.retryWorker()
	return s
}

// newService builds a Service without starting the worker, which lets tests drive
// the worker loop deterministically.
func newService(repo deliveryStore, secretCipher *Cipher) *Service {
	return &Service{
		repo:      repo,
		cipher:    secretCipher,
		stopCh:    make(chan struct{}),
		workerRun: make(chan struct{}, 1),
		coalesce:  newCoalescer(),
	}
}

// Shutdown stops accepting new redeliveries, cancels in-flight HTTP attempts,
// waits up to shutdownDrain for them to settle, and requeues anything still
// running so the next process's worker picks it up. It is safe to call twice.
func (s *Service) Shutdown() {
	s.stopOnce.Do(func() {
		// Take the write lock before flipping the flag: any dispatch still
		// registering a goroutine finishes its wg.Add first. Once this lock is
		// held, no new goroutine can register, so wg.Wait below is complete.
		s.lifecycle.Lock()
		s.stopped.Store(true)
		close(s.stopCh)

		// Stop every running HTTP attempt at the transport layer so the drain
		// window is spent finishing persistence, not waiting on slow receivers.
		s.inFlight.Range(func(_, value any) bool {
			if cancel, ok := value.(context.CancelFunc); ok && cancel != nil {
				cancel()
			}
			return true
		})

		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		drained := true
		select {
		case <-done:
		case <-time.After(shutdownDrain):
			drained = false
			log.Printf("[webhook] shutdown drain exceeded %s; requeuing unfinished attempts", shutdownDrain)
		}
		// Release the write lock before touching the database: an attempt that is
		// still finishing (drained == false) must be able to run its completion
		// path, and no new goroutine can register now that stopped is set.
		s.lifecycle.Unlock()

		if !drained {
			// Anything still in flight after the drain is made retryable in the
			// DB. Rows that finished normally already left in_flight, so this only
			// touches genuinely interrupted attempts — no record is ever lost.
			if n, err := s.repo.RequeueInFlight(); err != nil {
				log.Printf("[webhook] failed to requeue in-flight deliveries on shutdown: %v", err)
			} else if n > 0 {
				log.Printf("[webhook] requeued %d in-flight delivery attempt(s) for the next start", n)
			}
		}
	})
}

// accept checks that a new redelivery may still be enqueued.
func (s *Service) accept() error {
	if s.stopped.Load() {
		return ErrServiceStopped
	}
	return nil
}

// ============================================================================
// Endpoint management
// ============================================================================

// RegisterEndpoint creates a new webhook endpoint.
// Returns the created endpoint AND the plaintext secret (shown only once).
// The secret is persisted encrypted; the plaintext is never stored.
func (s *Service) RegisterEndpoint(appID uuid.UUID, eventType, url string, policy RetryPolicy) (*models.WebhookEndpoint, string, error) {
	// Validate event type
	if !isValidEventType(eventType) {
		return nil, "", fmt.Errorf("unsupported event type: %s", eventType)
	}

	policy = policy.WithDefaults()
	if validationErr := ValidateRetryPolicy(policy); validationErr != nil {
		return nil, "", validationErr
	}

	plaintextSecret, err := generateSecret()
	if err != nil {
		return nil, "", err
	}

	encryptedSecret, keyVersion, err := s.cipher.Encrypt(plaintextSecret)
	if err != nil {
		return nil, "", fmt.Errorf("failed to encrypt webhook secret: %w", err)
	}

	ep := &models.WebhookEndpoint{
		AppID:                 appID,
		EventType:             eventType,
		URL:                   url,
		SecretEnc:             encryptedSecret,
		SecretKeyVersion:      keyVersion,
		MaxAttempts:           policy.MaxAttempts,
		RequestTimeoutSeconds: policy.RequestTimeoutSeconds,
		Backoff:               policy.Backoff,
		RetryDisabled:         policy.Disabled,
		IsActive:              true,
	}

	if err := s.repo.CreateEndpoint(ep); err != nil {
		return nil, "", fmt.Errorf("failed to create webhook endpoint: %w", err)
	}

	return ep, plaintextSecret, nil
}

// GetEndpoint returns a single webhook endpoint by ID.
func (s *Service) GetEndpoint(id uuid.UUID) (*models.WebhookEndpoint, error) {
	return s.repo.GetEndpointByID(id)
}

// ListEndpointsByApp returns paginated endpoints for an application.
func (s *Service) ListEndpointsByApp(appID uuid.UUID, page, pageSize int) ([]models.WebhookEndpoint, int64, error) {
	page, pageSize = normalizePage(page, pageSize)
	return s.repo.ListEndpointsByApp(appID, page, pageSize)
}

// ListAllEndpoints returns paginated endpoints across all apps (admin use).
func (s *Service) ListAllEndpoints(page, pageSize int) ([]models.WebhookEndpoint, int64, error) {
	page, pageSize = normalizePage(page, pageSize)
	return s.repo.ListAllEndpoints(page, pageSize)
}

// SetEndpointActive enables or disables a webhook endpoint.
func (s *Service) SetEndpointActive(id uuid.UUID, isActive bool) error {
	return s.repo.UpdateEndpointActive(id, isActive)
}

// DeleteEndpoint soft-deletes a webhook endpoint.
func (s *Service) DeleteEndpoint(id uuid.UUID) error {
	return s.repo.SoftDeleteEndpoint(id)
}

// RotateEndpointSecret generates a new signing secret for an endpoint, stores it
// encrypted and returns the plaintext exactly once. In-flight deliveries keep using
// the secret loaded when they started.
func (s *Service) RotateEndpointSecret(id uuid.UUID) (*models.WebhookEndpoint, string, error) {
	ep, err := s.repo.GetEndpointByID(id)
	if err != nil {
		return nil, "", err
	}

	plaintextSecret, err := generateSecret()
	if err != nil {
		return nil, "", err
	}

	encryptedSecret, keyVersion, err := s.cipher.Encrypt(plaintextSecret)
	if err != nil {
		return nil, "", fmt.Errorf("failed to encrypt webhook secret: %w", err)
	}

	if err := s.repo.SetEndpointSecret(ep.ID, encryptedSecret, keyVersion); err != nil {
		return nil, "", fmt.Errorf("failed to store rotated webhook secret: %w", err)
	}

	ep.SecretEnc = encryptedSecret
	ep.SecretKeyVersion = keyVersion
	ep.Secret = ""

	return ep, plaintextSecret, nil
}

// BackfillPlaintextSecrets encrypts every legacy plaintext secret and clears the
// plaintext column. It is idempotent and runs once at startup. An installation with
// no legacy rows starts normally without a key; the failure only fires when there is
// actually plaintext to encrypt.
func (s *Service) BackfillPlaintextSecrets() (int, error) {
	endpoints, err := s.repo.ListEndpointsWithPlaintextSecret()
	if err != nil {
		return 0, fmt.Errorf("failed to list webhook endpoints with a plaintext secret: %w", err)
	}
	if len(endpoints) == 0 {
		return 0, nil
	}
	if s.cipher == nil {
		return 0, fmt.Errorf("%w: %d endpoint(s) still store a plaintext secret", ErrEncryptionKeyMissing, len(endpoints))
	}

	migrated := 0
	for i := range endpoints {
		encryptedSecret, keyVersion, encryptErr := s.cipher.Encrypt(endpoints[i].Secret)
		if encryptErr != nil {
			return migrated, fmt.Errorf("failed to encrypt secret of endpoint %s: %w", endpoints[i].ID, encryptErr)
		}
		if storeErr := s.repo.SetEndpointSecret(endpoints[i].ID, encryptedSecret, keyVersion); storeErr != nil {
			return migrated, fmt.Errorf("failed to store encrypted secret for endpoint %s: %w", endpoints[i].ID, storeErr)
		}
		migrated++
	}

	return migrated, nil
}

// EnsureKeyMaterial fails when the encryption key is missing but rows already depend
// on it, or when legacy plaintext secrets are waiting for a backfill. Call it before
// BackfillPlaintextSecrets so a misconfigured instance never serves traffic.
func (s *Service) EnsureKeyMaterial() error {
	encrypted, err := s.repo.CountEncryptedEndpoints()
	if err != nil {
		return fmt.Errorf("failed to count encrypted webhook secrets: %w", err)
	}

	if s.cipher == nil {
		plaintext, countErr := s.repo.CountPlaintextEndpoints()
		if countErr != nil {
			return fmt.Errorf("failed to count plaintext webhook secrets: %w", countErr)
		}
		if encrypted > 0 {
			return fmt.Errorf("%w: %d endpoint(s) store an encrypted secret that cannot be read", ErrEncryptionKeyMissing, encrypted)
		}
		if plaintext > 0 {
			return fmt.Errorf("%w: %d endpoint(s) still store a plaintext secret", ErrEncryptionKeyMissing, plaintext)
		}
	}

	return nil
}

// ============================================================================
// Delivery log queries
// ============================================================================

// ListDeliveriesByEndpoint returns paginated delivery history for an endpoint.
// The EndpointID of the filter is always taken from the argument, so a caller
// cannot widen the query through a query parameter. An AppID already present in
// the filter is kept: it only narrows the result further.
func (s *Service) ListDeliveriesByEndpoint(endpointID uuid.UUID, filter DeliveryFilter, page, pageSize int) ([]models.WebhookDelivery, int64, error) {
	filter.EndpointID = &endpointID
	page, pageSize = normalizePage(page, pageSize)
	return s.repo.ListDeliveries(filter, page, pageSize)
}

// ListDeliveriesByApp returns paginated delivery history across all endpoints for an app.
func (s *Service) ListDeliveriesByApp(appID uuid.UUID, filter DeliveryFilter, page, pageSize int) ([]models.WebhookDelivery, int64, error) {
	filter.AppID = &appID
	page, pageSize = normalizePage(page, pageSize)
	return s.repo.ListDeliveries(filter, page, pageSize)
}

// CountTerminalFailures reports how many attempts of an endpoint will not run again.
func (s *Service) CountTerminalFailures(endpointID uuid.UUID) (int64, error) {
	return s.repo.CountTerminalFailures(endpointID)
}

func normalizePage(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	return page, pageSize
}

// ============================================================================
// Manual redelivery
// ============================================================================

// QueuedDelivery is the result of a manual redelivery: the source attempt that
// was replayed and the fresh, persisted attempt that was queued for it.
type QueuedDelivery struct {
	Source  models.WebhookDelivery
	Attempt models.WebhookDelivery
}

// Redeliver re-sends the stored payload of a delivery as a new attempt.
//
// The new attempt is persisted in the queued state before any HTTP work starts,
// starts a fresh retry budget (attempt number 1) and is deduplicated on
// (endpoint, payload): if an equivalent attempt is already active the call
// returns ErrDuplicateActiveDelivery without writing a second row or audit
// entry. The source row is left untouched; the audit trail records both IDs.
func (s *Service) Redeliver(deliveryID uuid.UUID, actor string) (*QueuedDelivery, error) {
	if err := s.accept(); err != nil {
		return nil, err
	}

	source, err := s.repo.GetDeliveryByID(deliveryID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrDeliveryNotFound
		}
		return nil, err
	}

	ep, err := s.activeEndpoint(source.EndpointID)
	if err != nil {
		return nil, err
	}

	attempt := newAttempt(*source)
	if err := s.enqueue(ep, &attempt, *source, actor, false); err != nil {
		return nil, err
	}
	return &QueuedDelivery{Source: *source, Attempt: attempt}, nil
}

// RedeliverAllFailed queues one new attempt for every event of an endpoint whose
// last attempt failed permanently. Attempts of the same event share a payload, so
// only the newest failure per payload is replayed — otherwise one broken event
// with five attempts would produce five deliveries.
//
// At most maxBulkRedeliveries attempts are queued; the rest are inspected but not
// enqueued. The returned count is the number of rows actually inserted, and an
// audit entry is written for exactly those rows. Duplicate clicks collapse:
// payloads that already have an active attempt contribute nothing.
func (s *Service) RedeliverAllFailed(endpointID uuid.UUID, actor string) (int, error) {
	if err := s.accept(); err != nil {
		return 0, err
	}

	ep, err := s.activeEndpoint(endpointID)
	if err != nil {
		return 0, err
	}

	failures, err := s.repo.ListTerminalFailures(endpointID, redeliverBatchLimit)
	if err != nil {
		return 0, err
	}

	seen := make(map[string]struct{}, len(failures))
	queued := 0
	for i := range failures {
		if queued >= maxBulkRedeliveries {
			break
		}
		source := failures[i]
		if _, duplicate := seen[source.Payload]; duplicate {
			continue
		}
		seen[source.Payload] = struct{}{}

		attempt := newAttempt(source)
		// enqueue returns ErrDuplicateActiveDelivery when an equivalent attempt
		// is already active. That is an expected, benign outcome of a repeated
		// click: skip it without counting it and without writing an audit row.
		if err := s.enqueue(ep, &attempt, source, actor, true); err != nil {
			if errors.Is(err, ErrDuplicateActiveDelivery) {
				continue
			}
			return queued, err
		}
		queued++
	}

	return queued, nil
}

// activeEndpoint loads an endpoint and enforces the redelivery precondition: it
// must exist, not be soft-deleted and still be active.
func (s *Service) activeEndpoint(endpointID uuid.UUID) (*models.WebhookEndpoint, error) {
	ep, err := s.repo.GetEndpointByID(endpointID)
	if err != nil || ep == nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrEndpointNotFound
		}
		return nil, err
	}
	if ep.DeletedAt != nil || !ep.IsActive {
		return nil, ErrEndpointInactive
	}
	return ep, nil
}

// enqueue persists one queued attempt, writes its audit entry only when the row
// was really created, and hands it to an immediate dispatch. All concurrency
// guarantees funnel through here.
func (s *Service) enqueue(ep *models.WebhookEndpoint, attempt *models.WebhookDelivery, source models.WebhookDelivery, actor string, bulk bool) error {
	// Re-check at the moment of enqueue: a shutdown may have started while a bulk
	// loop was iterating. Such a request must not create new rows.
	if err := s.accept(); err != nil {
		return err
	}

	attempt.DedupKey = payloadDedupKey(attempt.Payload)
	attempt.Status = models.DeliveryStateQueued
	key := inFlightKey(attempt.EndpointID, attempt.DedupKey)

	// Blocking coalesce: the first concurrent request for this key performs the
	// durable insert; every other request in the same click-burst waits and is
	// reported as a duplicate rather than racing the insert. The database unique
	// index remains the authoritative, cross-process backstop inside the leader.
	return s.coalesce.do(key, ErrDuplicateActiveDelivery, func() error {
		if err := s.accept(); err != nil {
			return err
		}
		if err := s.repo.InsertQueuedDelivery(attempt); err != nil {
			return err // incl. ErrDuplicateActiveDelivery from another process
		}

		// The row exists durably before we do anything else, so a crash here only
		// delays the attempt — the worker claims the queued row on the next tick.
		s.auditRedelivery(*ep, source, *attempt, actor, bulk)
		s.dispatch(ep, *attempt)
		return nil
	})
}

// newAttempt builds the delivery row for a manual replay. It is a fresh row with
// a fresh retry budget, so a replay is not immediately dead-lettered by the
// budget the original attempt already spent.
func newAttempt(source models.WebhookDelivery) models.WebhookDelivery {
	return models.WebhookDelivery{
		ID:         uuid.New(),
		EndpointID: source.EndpointID,
		AppID:      source.AppID,
		EventType:  source.EventType,
		Payload:    source.Payload,
		Attempt:    1,
		DedupKey:   payloadDedupKey(source.Payload),
		Status:     models.DeliveryStateQueued,
	}
}

// payloadDedupKey returns the stable sha256 hex identity of a payload within an
// endpoint. Hashing keeps the unique index fixed-size regardless of payload size.
func payloadDedupKey(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// inFlightKey scopes a payload identity to one endpoint.
func inFlightKey(endpointID uuid.UUID, dedupKey string) string {
	return endpointID.String() + ":" + dedupKey
}

// dispatch runs a queued/due row in its own goroutine. Duplicate prevention is
// handled upstream — the blocking coalescer for manual requests and the
// conditional ClaimDelivery (backed by the unique index) at the persistence
// layer — so this function only registers the goroutine for cancellation, claims
// the row, and runs it. A lost claim leaves the row active for the worker.
func (s *Service) dispatch(ep *models.WebhookEndpoint, d models.WebhookDelivery) {
	key := inFlightKey(d.EndpointID, d.DedupKey)

	// RLock blocks while Shutdown holds the write lock, so the whole registration
	// (stopped-check + wg.Add) either completes before shutdown starts or is
	// rejected. It is released before the HTTP work runs.
	s.lifecycle.RLock()
	if s.stopped.Load() {
		s.lifecycle.RUnlock()
		return // row stays queued; the next process's worker claims it
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, loaded := s.inFlight.LoadOrStore(key, cancel); loaded {
		// A goroutine for this key is already running in this process. The DB
		// claim below would fail anyway; avoid spawning a redundant goroutine.
		s.lifecycle.RUnlock()
		cancel()
		return
	}

	s.wg.Add(1)
	s.lifecycle.RUnlock()

	go func() {
		defer s.wg.Done()
		defer cancel()
		defer s.inFlight.Delete(key)
		s.runDelivery(ctx, *ep, d)
	}()
}

// kickWorker wakes the poller so a newly queued/requeued row is claimed promptly
// instead of waiting up to retryWorkerPoll.
func (s *Service) kickWorker() {
	select {
	case s.workerRun <- struct{}{}:
	default:
	}
}

// auditRedelivery records a WEBHOOK_REDELIVERED activity log entry. It is called
// strictly after a queued row has been inserted, so audit entries and real
// attempts stay 1:1. Audit failures never fail the redelivery itself.
func (s *Service) auditRedelivery(ep models.WebhookEndpoint, source, attempt models.WebhookDelivery, actor string, bulk bool) {
	if actor == "" {
		actor = "unknown"
	}
	details, err := json.Marshal(map[string]interface{}{
		"endpoint_id":         ep.ID.String(),
		"event_type":          ep.EventType,
		"delivery_id":         source.ID.String(),
		"new_delivery_id":     attempt.ID.String(),
		"source_attempt":      source.Attempt,
		"redelivered_attempt": attempt.Attempt,
		"bulk":                bulk,
		"actor":               actor,
	})
	if err != nil {
		log.Printf("[webhook] failed to marshal redelivery audit details for delivery %s: %v", source.ID, err)
		return
	}

	entry := &models.ActivityLog{
		AppID:     ep.AppID,
		EventType: auditEventRedelivered,
		Timestamp: time.Now().UTC(),
		Severity:  auditSeverity,
		Details:   details,
	}
	if actorID, parseErr := uuid.Parse(actor); parseErr == nil {
		entry.UserID = actorID
	}

	if err := s.repo.CreateActivityLog(entry); err != nil {
		log.Printf("[webhook] failed to record redelivery audit for delivery %s: %v", source.ID, err)
	}
}

// ============================================================================
// Event dispatch
// ============================================================================

// Payload is the body sent to webhook consumers.
type Payload struct {
	EventType string          `json:"event_type"`
	AppID     string          `json:"app_id"`
	Timestamp string          `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// Dispatch sends event payloads to all active endpoints registered for (appID, eventType).
// Each delivery is fire-and-forget in a goroutine — the call returns immediately.
func (s *Service) Dispatch(appID uuid.UUID, eventType string, data interface{}) {
	log.Printf("[webhook] Dispatch called: appID=%s eventType=%s", appID, eventType)
	endpoints, err := s.repo.GetActiveEndpointsForEvent(appID, eventType)
	if err != nil {
		log.Printf("[webhook] failed to fetch endpoints for %s/%s: %v", appID, eventType, err)
		return
	}
	if len(endpoints) == 0 {
		log.Printf("[webhook] no active endpoints for %s/%s", appID, eventType)
		return
	}

	dataJSON, err := json.Marshal(data)
	if err != nil {
		log.Printf("[webhook] failed to marshal payload data for %s/%s: %v", appID, eventType, err)
		return
	}

	payload := Payload{
		EventType: eventType,
		AppID:     appID.String(),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Data:      dataJSON,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[webhook] failed to marshal full payload for %s/%s: %v", appID, eventType, err)
		return
	}

	log.Printf("[webhook] dispatching %s/%s to %d endpoint(s)", appID, eventType, len(endpoints))

	for i := range endpoints {
		ep := endpoints[i] // copy for goroutine
		payloadText := string(payloadBytes)
		d := &models.WebhookDelivery{
			ID:         uuid.New(),
			EndpointID: ep.ID,
			AppID:      appID,
			EventType:  eventType,
			Payload:    payloadText,
			Attempt:    1,
			DedupKey:   payloadDedupKey(payloadText),
			Status:     models.DeliveryStateQueued,
		}
		key := inFlightKey(ep.ID, d.DedupKey)

		// Coalesce concurrent event dispatches and manual redeliveries of the same
		// event. The leader persists durably (the unique index is the cross-process
		// backstop); joiners are skipped without creating a duplicate row.
		err := s.coalesce.do(key, ErrDuplicateActiveDelivery, func() error {
			if err := s.repo.InsertQueuedDelivery(d); err != nil {
				return err
			}
			s.dispatch(&ep, *d)
			return nil
		})
		if err != nil && !errors.Is(err, ErrDuplicateActiveDelivery) {
			log.Printf("[webhook] failed to persist dispatch for endpoint %s: %v", ep.ID, err)
		}
	}
}

// runDelivery claims a queued/due row, performs one HTTP attempt and persists the
// outcome. It returns the resulting lifecycle state, which dispatch uses to decide
// whether to keep the single-flight slot across a backoff. The claim is
// conditional in the database, so even if the registry missed a duplicate (e.g.
// across processes), only one goroutine proceeds.
func (s *Service) runDelivery(ctx context.Context, ep models.WebhookEndpoint, queued models.WebhookDelivery) string {
	// Re-read the endpoint right before the attempt. A disable or soft-delete
	// between queue time and run time must stop this delivery: in-flight work is
	// allowed to finish only when it was already underway, and no further retry
	// may be scheduled afterwards.
	current, err := s.repo.GetEndpointByID(ep.ID)
	if err != nil || current == nil || current.DeletedAt != nil || !current.IsActive {
		s.abandonInactive(queued)
		return models.DeliveryStateDead
	}
	ep = *current

	// Authoritative single-flight check at the persistence layer. If another
	// worker already claimed this row, there is nothing for us to do.
	claimed, err := s.repo.ClaimDelivery(queued.ID)
	if err != nil {
		log.Printf("[webhook] failed to claim delivery %s: %v", queued.ID, err)
		return queued.Status
	}
	if !claimed {
		// Another goroutine owns the row (or it reached a terminal state); keep the
		// caller from deleting a slot it does not own.
		return queued.Status
	}

	d := queued
	s.deliver(ctx, ep, &d)
	return d.Status
}

// abandonInactive retires a row whose endpoint is now inactive or deleted. It
// becomes a dead letter with no further retries, rather than being silently
// dropped. The row may still be queued or already in_flight, so the update is
// conditional on either active state.
func (s *Service) abandonInactive(d models.WebhookDelivery) {
	d.Success = false
	d.DeadLetter = true
	d.NextRetryAt = nil
	d.Status = models.DeliveryStateDead
	d.ErrorMessage = "endpoint became inactive before the attempt ran"
	d.UpdatedAt = time.Now().UTC()
	if err := s.repo.AbandonDelivery(&d); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		log.Printf("[webhook] failed to retire delivery %s for inactive endpoint: %v", d.ID, err)
	}
}

// deliver performs the actual HTTP POST and persists the delivery record.
// A failure schedules the next attempt according to the endpoint's retry policy,
// or marks the delivery as dead-letter when no attempt remains. It returns the
// resulting lifecycle state.
func (s *Service) deliver(ctx context.Context, ep models.WebhookEndpoint, d *models.WebhookDelivery) string {
	log.Printf("[webhook] delivering endpoint=%s url=%s attempt=%d", ep.ID, ep.URL, d.Attempt)

	secret, secretErr := s.endpointSecret(ep)
	if secretErr != nil {
		// Without the key we cannot produce a signature, so retrying would only repeat
		// the same failure. Record it as a dead letter and stop.
		d.ErrorMessage = fmt.Sprintf("cannot sign payload: %v", secretErr)
		d.DeadLetter = true
		d.NextRetryAt = nil
		state := s.finish(ep, d)
		log.Printf("[webhook] refusing to deliver endpoint=%s: %v", ep.ID, secretErr)
		return state
	}
	sig := signPayload(secret, []byte(d.Payload))

	policy := endpointPolicy(ep)
	reqCtx, cancel := context.WithTimeout(ctx, policy.Timeout())
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ep.URL, bytes.NewReader([]byte(d.Payload)))
	if err != nil {
		d.ErrorMessage = fmt.Sprintf("failed to build request: %v", err)
		applyRetryPolicy(d, policy)
		return s.finish(ep, d)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Webhook-Signature", "sha256="+sig)
	req.Header.Set("X-Webhook-Event", ep.EventType)
	req.Header.Set("X-Webhook-App-ID", ep.AppID.String())

	start := time.Now()
	// #nosec G107 -- URL is user-supplied but validated at endpoint creation
	resp, err := http.DefaultClient.Do(req)
	d.LatencyMs = time.Since(start).Milliseconds()

	if err != nil {
		d.ErrorMessage = fmt.Sprintf("delivery error: %v", err)
		applyRetryPolicy(d, policy)
		return s.finish(ep, d)
	}
	defer resp.Body.Close()

	d.StatusCode = resp.StatusCode
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	d.ResponseBody = string(body)
	d.Success = resp.StatusCode >= 200 && resp.StatusCode < 300

	if !d.Success {
		applyRetryPolicy(d, policy)
	}

	return s.finish(ep, d)
}

// finish persists the attempt outcome and returns the resulting lifecycle state.
// If shutdown requeued the row while the HTTP call was in flight
// (CompleteDelivery reports no rows), the requeued copy is authoritative and this
// late result is discarded rather than resurrecting a duplicate in-flight
// delivery; it reports queued so dispatch releases its slot without clobbering it.
func (s *Service) finish(ep models.WebhookEndpoint, d *models.WebhookDelivery) string {
	// The endpoint may have been disabled or soft-deleted while this attempt was
	// in flight. The in-flight attempt is still allowed to finish, but a failed one
	// must not schedule a subsequent retry: retire it as a dead letter instead.
	if !d.Success && d.NextRetryAt != nil {
		if cur, err := s.repo.GetEndpointByID(ep.ID); err != nil || cur == nil || cur.DeletedAt != nil || !cur.IsActive {
			d.NextRetryAt = nil
			d.DeadLetter = true
		}
	}

	// Compute the target lifecycle state here so every store (PostgreSQL or the
	// in-memory test double) applies the same transitions.
	switch {
	case d.Success:
		d.Status = models.DeliveryStateSucceeded
	case d.NextRetryAt != nil:
		d.Status = models.DeliveryStateScheduled
	default:
		d.Status = models.DeliveryStateDead
		d.DeadLetter = true
	}

	if err := s.repo.CompleteDelivery(d); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("[webhook] delivery %s was requeued during shutdown; discarding late result", d.ID)
			return models.DeliveryStateQueued
		}
		log.Printf("[webhook] failed to persist delivery record for endpoint %s (attempt %d): %v", ep.ID, d.Attempt, err)
		return models.DeliveryStateQueued
	}
	log.Printf("[webhook] saved delivery %s for endpoint %s (attempt %d, status=%d, success=%v, state=%s)",
		d.ID, ep.ID, d.Attempt, d.StatusCode, d.Success, d.Status)

	// A scheduled retry should be picked up promptly by the worker.
	if d.Status == models.DeliveryStateScheduled {
		s.kickWorker()
	}
	return d.Status
}

// ============================================================================
// Background retry worker
// ============================================================================

// RecoverInterrupted requeues rows left in_flight by a previous process. It must
// run once at startup, before the worker starts, so no event is ever lost to a
// hard crash.
func (s *Service) RecoverInterrupted() error {
	n, err := s.repo.RequeueInFlight()
	if err != nil {
		return fmt.Errorf("recover interrupted webhook deliveries: %w", err)
	}
	if n > 0 {
		log.Printf("[webhook] recovered %d delivery attempt(s) interrupted by a previous shutdown", n)
		s.kickWorker()
	}
	return nil
}

// retryWorker polls the DB for due rows and also reacts to explicit kicks.
func (s *Service) retryWorker() {
	ticker := time.NewTicker(retryWorkerPoll)
	defer ticker.Stop()

	// Poll once shortly after start so a backlog does not wait a full interval.
	s.kickWorker()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.processRetries()
		case <-s.workerRun:
			s.processRetries()
		}
	}
}

func (s *Service) processRetries() {
	if s.stopped.Load() {
		return
	}

	due, err := s.repo.ListDueDeliveries(time.Now().UTC(), workerBatch)
	if err != nil {
		log.Printf("[webhook] retry worker: failed to list due deliveries: %v", err)
		return
	}

	for i := range due {
		d := due[i]
		ep, err := s.repo.GetEndpointByID(d.EndpointID)
		if err != nil || ep == nil || ep.DeletedAt != nil || !ep.IsActive {
			// Endpoint gone or disabled while the row was queued/scheduled: retire
			// it without sending and never schedule a further retry.
			s.abandonInactive(d)
			continue
		}
		// dispatch registers the goroutine for shutdown cancellation, and
		// runDelivery's conditional ClaimDelivery is the authoritative no-duplicate
		// check, so a row another goroutine is already running becomes a no-op.
		s.dispatch(ep, d)
	}
}

// ============================================================================
// Helpers
// ============================================================================

// generateSecret returns a new random signing secret with the whsec_ prefix.
func generateSecret() (string, error) {
	rawSecret := make([]byte, 32)
	if _, err := rand.Read(rawSecret); err != nil {
		return "", fmt.Errorf("failed to generate webhook secret: %w", err)
	}
	return secretPrefix + hex.EncodeToString(rawSecret), nil
}

// endpointSecret decrypts the signing secret stored for an endpoint.
func (s *Service) endpointSecret(ep models.WebhookEndpoint) (string, error) {
	if len(ep.SecretEnc) == 0 {
		return "", fmt.Errorf("endpoint %s has no encrypted signing secret", ep.ID)
	}
	return s.cipher.Decrypt(ep.SecretEnc, ep.SecretKeyVersion)
}

// signPayload returns the HMAC-SHA256 hex signature of payload using the endpoint secret.
func signPayload(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// isValidEventType checks whether the given event type is in the supported list.
func isValidEventType(eventType string) bool {
	for _, v := range models.ValidEventTypes {
		if v == eventType {
			return true
		}
	}
	return false
}
