package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"keyway/internal/connection"
	"keyway/internal/flow"
	"keyway/internal/normalize"
	"keyway/internal/secret"
	"keyway/internal/tenant"
)

// seedActiveConnection stores one active connection and returns its
// assigned epoch, the same value StartLogin would capture. The tenant is
// created on first call and tolerated afterwards.
func seedActiveConnection(t *testing.T, store *SQLiteStore, id string) int64 {
	t.Helper()
	ctx := context.Background()
	// The tenant may already exist from an earlier seed in the same test.
	_ = store.CreateTenant(ctx, tenant.Tenant{ID: "acme", Name: "Acme", CreatedAt: time.Now()})
	err := store.CreateConnection(ctx, connection.Connection{
		ID: id, TenantID: "acme",
		Type:         connection.ConnectionTypeSAML,
		SAML:         &connection.SAMLConnectionConfig{MetadataXML: "<xml/>"},
		AttributeMap: connection.AttributeMap{EmailClaim: "email"},
		Status:       connection.ConnectionStatusActive, CreatedAt: time.Now()})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	conn, err := store.GetConnection(ctx, id)
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	return conn.Epoch
}

func savePending(t *testing.T, store *SQLiteStore, state, connectionID string, epoch int64) flow.AuthRequest {
	t.Helper()
	req, err := flow.NewAuthRequest(flow.NewAuthRequestParams{TenantID: "acme",
		ConnectionID: connectionID, ConnectionEpoch: epoch, Protocol: connection.ConnectionTypeSAML,
		State: state, SAMLRequestID: "req-" + state, RedirectURI: "https://app/cb", Now: time.Now()})
	if err != nil {
		t.Fatalf("NewAuthRequest: %v", err)
	}
	if err := store.SaveAuthRequest(context.Background(), req); err != nil {
		t.Fatalf("SaveAuthRequest: %v", err)
	}
	return req
}

// TestClaimAuthRequestExactlyOnce hammers one pending login with
// concurrent claims: exactly one wins, every other reports ErrNotFound.
func TestClaimAuthRequestExactlyOnce(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	epoch := seedActiveConnection(t, store, "conn-1")
	want := savePending(t, store, "state-race", "conn-1", epoch)

	const contenders = 32
	var wg sync.WaitGroup
	results := make([]flow.AuthRequest, contenders)
	errs := make([]error, contenders)
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = store.ClaimAuthRequest(ctx, "state-race",
				connection.ConnectionTypeSAML, "conn-1", time.Now().Unix())
		}(i)
	}
	wg.Wait()

	wins := 0
	for i := 0; i < contenders; i++ {
		if errs[i] == nil {
			wins++
			if results[i].ID != want.ID || results[i].ConnectionEpoch != epoch {
				t.Errorf("claimed record mismatch: %+v", results[i])
			}
		} else if errs[i] != flow.ErrNotFound {
			t.Errorf("losing claim: want ErrNotFound, got %v", errs[i])
		}
	}
	if wins != 1 {
		t.Errorf("claims won = %d, want exactly 1", wins)
	}
}

// TestClaimAuthRequestPredicates pins the gates: wrong protocol, wrong
// connection, and expired logins cannot be claimed, and a failed claim
// leaves the record for the rightful callback.
func TestClaimAuthRequestPredicates(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	epoch := seedActiveConnection(t, store, "conn-1")
	savePending(t, store, "state-1", "conn-1", epoch)
	now := time.Now().Unix()

	if _, err := store.ClaimAuthRequest(ctx, "state-1", connection.ConnectionTypeOIDC, "conn-1", now); err != flow.ErrNotFound {
		t.Errorf("wrong protocol: want ErrNotFound, got %v", err)
	}
	if _, err := store.ClaimAuthRequest(ctx, "state-1", connection.ConnectionTypeSAML, "conn-2", now); err != flow.ErrNotFound {
		t.Errorf("wrong connection: want ErrNotFound, got %v", err)
	}
	// The failed claims above must not have burned the record.
	if _, err := store.ClaimAuthRequest(ctx, "state-1", connection.ConnectionTypeSAML, "conn-1", now); err != nil {
		t.Errorf("rightful claim after failed attempts: %v", err)
	}

	expired, err := flow.NewAuthRequest(flow.NewAuthRequestParams{TenantID: "acme",
		ConnectionID: "conn-1", ConnectionEpoch: epoch, Protocol: connection.ConnectionTypeSAML,
		State: "state-old", SAMLRequestID: "req-old", RedirectURI: "https://app/cb",
		Now: time.Now().Add(-2 * flow.RequestTTL)})
	if err != nil {
		t.Fatalf("NewAuthRequest: %v", err)
	}
	if err := store.SaveAuthRequest(ctx, expired); err != nil {
		t.Fatalf("SaveAuthRequest: %v", err)
	}
	if _, err := store.ClaimAuthRequest(ctx, "state-old", connection.ConnectionTypeSAML, "conn-1", now); err != flow.ErrNotFound {
		t.Errorf("expired login: want ErrNotFound, got %v", err)
	}
}

// TestIssueCodeRequiresActiveEpoch walks the connection lifecycle: codes
// issue only while the connection is active on the login's epoch, and
// disable, re-enable, delete, and delete-recreate each close the door
// for good.
func TestIssueCodeRequiresActiveEpoch(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	epoch := seedActiveConnection(t, store, "conn-1")
	now := time.Now()

	issue := func(connID string, ep int64) error {
		code, err := flow.NewAuthCode("acme", normalize.Identity{Email: "ada@example.com"}, "https://app/cb", now)
		if err != nil {
			t.Fatalf("NewAuthCode: %v", err)
		}
		return store.IssueCodeForActiveConnection(ctx, code, connID, ep)
	}

	if err := issue("conn-1", epoch); err != nil {
		t.Fatalf("active connection, matching epoch: %v", err)
	}
	if err := issue("conn-1", epoch+1); err != flow.ErrConnectionInactive {
		t.Errorf("wrong epoch: want ErrConnectionInactive, got %v", err)
	}

	if err := store.UpdateConnectionStatus(ctx, "conn-1", connection.ConnectionStatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := issue("conn-1", epoch); err != flow.ErrConnectionInactive {
		t.Errorf("disabled connection: want ErrConnectionInactive, got %v", err)
	}

	// Re-enable: the old epoch must stay dead even though the connection
	// serves logins again.
	if err := store.UpdateConnectionStatus(ctx, "conn-1", connection.ConnectionStatusActive); err != nil {
		t.Fatalf("re-activate: %v", err)
	}
	if err := issue("conn-1", epoch); err != flow.ErrConnectionInactive {
		t.Errorf("re-enabled, old epoch: want ErrConnectionInactive, got %v", err)
	}
	reborn, err := store.GetConnection(ctx, "conn-1")
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	if reborn.Epoch == epoch {
		t.Fatalf("disable must bump the epoch, still %d", epoch)
	}
	if err := issue("conn-1", reborn.Epoch); err != nil {
		t.Errorf("re-enabled, new epoch: %v", err)
	}

	// Delete closes the door; recreating under the same ID must not
	// resurrect the old epoch either.
	if err := store.DeleteConnection(ctx, "conn-1"); err != nil {
		t.Fatalf("DeleteConnection: %v", err)
	}
	if err := issue("conn-1", reborn.Epoch); err != flow.ErrConnectionInactive {
		t.Errorf("deleted connection: want ErrConnectionInactive, got %v", err)
	}
	newEpoch := seedActiveConnection(t, store, "conn-1")
	if newEpoch == reborn.Epoch {
		t.Fatalf("recreated connection reused epoch %d", newEpoch)
	}
	if err := issue("conn-1", reborn.Epoch); err != flow.ErrConnectionInactive {
		t.Errorf("recreated connection, old epoch: want ErrConnectionInactive, got %v", err)
	}
}

// TestLifecyclePurgesPendingLogins pins the atomic cleanup: disabling or
// deleting a connection retires its unfinished logins in the same unit of
// work, so they can never be claimed afterwards.
func TestLifecyclePurgesPendingLogins(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	epoch := seedActiveConnection(t, store, "conn-1")
	now := time.Now().Unix()

	disabled := savePending(t, store, "state-disable", "conn-1", epoch)
	if err := store.UpdateConnectionStatus(ctx, "conn-1", connection.ConnectionStatusDisabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := store.GetAuthRequest(ctx, disabled.ID); err != flow.ErrNotFound {
		t.Errorf("pending login after disable: want ErrNotFound, got %v", err)
	}
	if _, err := store.ClaimAuthRequest(ctx, "state-disable", connection.ConnectionTypeSAML, "conn-1", now); err != flow.ErrNotFound {
		t.Errorf("claim after disable: want ErrNotFound, got %v", err)
	}

	if err := store.UpdateConnectionStatus(ctx, "conn-1", connection.ConnectionStatusActive); err != nil {
		t.Fatalf("re-activate: %v", err)
	}
	deleted := savePending(t, store, "state-delete", "conn-1", epoch+1)
	if err := store.DeleteConnection(ctx, "conn-1"); err != nil {
		t.Fatalf("DeleteConnection: %v", err)
	}
	if _, err := store.GetAuthRequest(ctx, deleted.ID); err != flow.ErrNotFound {
		t.Errorf("pending login after delete: want ErrNotFound, got %v", err)
	}
}

// TestRestartKeepsRules reopens the same database file and checks that
// live records keep their rules and dead records stay dead across the
// restart.
func TestRestartKeepsRules(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	epoch := seedActiveConnection(t, store, "conn-1")
	pending := savePending(t, store, "state-restart", "conn-1", epoch)

	now := time.Now()
	live, err := flow.NewAuthCode("acme", normalize.Identity{Email: "ada@example.com"}, "https://app/cb", now)
	if err != nil {
		t.Fatalf("NewAuthCode: %v", err)
	}
	if err := store.IssueCode(ctx, live); err != nil {
		t.Fatalf("IssueCode: %v", err)
	}
	spent, err := flow.NewAuthCode("acme", normalize.Identity{Email: "ada@example.com"}, "https://app/cb", now)
	if err != nil {
		t.Fatalf("NewAuthCode: %v", err)
	}
	if err := store.IssueCode(ctx, spent); err != nil {
		t.Fatalf("IssueCode: %v", err)
	}
	if _, err := store.ConsumeCode(ctx, spent.Code, now.Unix()); err != nil {
		t.Fatalf("ConsumeCode: %v", err)
	}

	// Reopen the same file through the same constructor: the migration
	// must be idempotent and the records untouched.
	path := storePath(t, store)
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened := reopenTestStore(t, path)
	conn, err := reopened.GetConnection(ctx, "conn-1")
	if err != nil {
		t.Fatalf("GetConnection after restart: %v", err)
	}
	if conn.Epoch != epoch {
		t.Errorf("epoch changed across restart: %d -> %d", epoch, conn.Epoch)
	}
	claimed, err := reopened.ClaimAuthRequest(ctx, "state-restart", connection.ConnectionTypeSAML, "conn-1", time.Now().Unix())
	if err != nil {
		t.Fatalf("claim pending login after restart: %v", err)
	}
	if claimed.ID != pending.ID || claimed.ConnectionEpoch != epoch {
		t.Errorf("claimed record mismatch after restart: %+v", claimed)
	}
	if _, err := reopened.ConsumeCode(ctx, live.Code, time.Now().Unix()); err != nil {
		t.Errorf("unredeemed code after restart: %v", err)
	}
	if _, err := reopened.ConsumeCode(ctx, spent.Code, time.Now().Unix()); err != flow.ErrNotFound {
		t.Errorf("consumed code resurrected by restart: want ErrNotFound, got %v", err)
	}
}

// TestMigratesV1Database builds a database with the pre-epoch schema,
// then opens it through the constructor: the migration must add the epoch
// columns, and logins already in flight at upgrade time must keep working
// under their original rules (both sides migrate to epoch 0).
func TestMigratesV1Database(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v1.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(schemaV1); err != nil {
		t.Fatalf("apply v1 schema: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatalf("set v1 version: %v", err)
	}
	now := time.Now().Unix()
	if _, err := raw.Exec(`INSERT INTO tenants(id, name, created_at) VALUES('acme', 'Acme', ?)`, now); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO connections(id, tenant_id, type, status, attr_email, created_at)
		VALUES('conn-1', 'acme', 'saml', 'active', 'email', ?)`, now); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO auth_requests(id, tenant_id, connection_id, protocol, state,
		saml_request_id, redirect_uri, expires_at, created_at)
		VALUES('req-1', 'acme', 'conn-1', 'saml', 'state-v1', 'saml-1', 'https://app/cb', ?, ?)`,
		now+600, now); err != nil {
		t.Fatalf("seed pending login: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO auth_codes(code, tenant_id, identity_json, redirect_uri, expires_at, created_at)
		VALUES('code-v1', 'acme', '{"email":"ada@example.com"}', 'https://app/cb', ?, ?)`,
		now+60, now); err != nil {
		t.Fatalf("seed code: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	store := reopenTestStore(t, path)
	conn, err := store.GetConnection(ctx, "conn-1")
	if err != nil {
		t.Fatalf("GetConnection after migration: %v", err)
	}
	if conn.Epoch != 0 {
		t.Errorf("migrated connection epoch = %d, want 0", conn.Epoch)
	}
	claimed, err := store.ClaimAuthRequest(ctx, "state-v1", connection.ConnectionTypeSAML, "conn-1", now+1)
	if err != nil {
		t.Fatalf("claim v1 pending login: %v", err)
	}
	if claimed.ConnectionEpoch != 0 {
		t.Errorf("migrated login epoch = %d, want 0", claimed.ConnectionEpoch)
	}
	code, err := flow.NewAuthCode("acme", normalize.Identity{Email: "ada@example.com"}, "https://app/cb", time.Now())
	if err != nil {
		t.Fatalf("NewAuthCode: %v", err)
	}
	if err := store.IssueCodeForActiveConnection(ctx, code, "conn-1", claimed.ConnectionEpoch); err != nil {
		t.Errorf("issue code for migrated login: %v", err)
	}
	if _, err := store.ConsumeCode(ctx, "code-v1", now+1); err != nil {
		t.Errorf("redeem v1 code: %v", err)
	}
}

// storePath recovers the database path of a test store opened via
// newTestStore: the file sits alone in its temp dir.
func storePath(t *testing.T, store *SQLiteStore) string {
	t.Helper()
	var path string
	if err := store.db.QueryRow(`PRAGMA database_list`).Scan(new(int), new(string), &path); err != nil {
		t.Fatalf("read database path: %v", err)
	}
	return path
}

// reopenTestStore opens a second store on an existing database file with
// a fresh random master key (sealed secrets are not read in these tests).
func reopenTestStore(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	key := make([]byte, secret.KeyLength)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	box, err := secret.NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}
	store, err := NewSQLiteStore(path, box)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
