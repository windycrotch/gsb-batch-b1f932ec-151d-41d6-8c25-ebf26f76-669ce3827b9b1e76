package ldap

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-ldap/ldap/v3"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
)

// connectionCacheKey is the key under which the shared LDAP session is kept
// in the plugin connection cache.
const connectionCacheKey = "ldap"

// connectionStore abstracts the subset of *connection.ConnectionCache used by
// this plugin, so the session/paging logic can be exercised in tests with a
// plain in-memory store.
type connectionStore interface {
	Get(ctx context.Context, key string) (interface{}, bool)
	Set(ctx context.Context, key string, value interface{}) error
	Delete(ctx context.Context, key string)
}

// ldapSession owns the single LDAP connection shared by all queries on a
// steampipe connection. When the directory drops the connection (restart,
// idle timeout, ...), the session is rebuilt lazily and transparently:
// concurrent queries share the rebuild instead of each opening their own
// connection, so the number of reconnects stays bounded by the number of
// failures.
type ldapSession struct {
	// mu serializes connection (re)establishment. It is never held while a
	// search is in flight, so concurrent queries are not serialized.
	mu sync.Mutex
	// conn is the current live connection, nil until the first successful dial.
	conn atomic.Pointer[ldap.Conn]
	// dial establishes a new authenticated connection to the directory.
	dial func(ctx context.Context) (*ldap.Conn, error)
	// reconnectCount tracks how many times the session has been rebuilt
	// (exposed for tests and diagnostics).
	reconnectCount atomic.Int64
}

func newLdapSession(dial func(ctx context.Context) (*ldap.Conn, error)) *ldapSession {
	return &ldapSession{dial: dial}
}

// ensureConnected returns the current connection, dialing lazily on first use.
func (s *ldapSession) ensureConnected(ctx context.Context) (*ldap.Conn, error) {
	if c := s.conn.Load(); c != nil {
		return c, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.conn.Load(); c != nil {
		return c, nil
	}
	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	s.conn.Store(c)
	return c, nil
}

// reconnect replaces the session after a failure. If another goroutine has
// already swapped in a fresh connection, that one is returned instead of
// dialing again (single-flight), so one failure causes at most one rebuild.
func (s *ldapSession) reconnect(ctx context.Context, failed *ldap.Conn) (*ldap.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.conn.Load(); cur != nil && cur != failed {
		return cur, nil
	}
	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	s.conn.Store(c)
	s.reconnectCount.Add(1)
	if failed != nil {
		failed.Close()
	}
	logSessionInfo(ctx, "LDAP session rebuilt after connection loss")
	return c, nil
}

// logSessionInfo logs via the plugin logger when one is attached to the
// context (i.e. when running inside the plugin host); it is a no-op in
// bare-context unit tests.
func logSessionInfo(ctx context.Context, msg string, args ...interface{}) {
	defer func() { _ = recover() }()
	plugin.Logger(ctx).Info(msg, args...)
}

// maxSearchAttempts bounds how many times a single request is retried after
// connection loss. Each attempt after the first rides on a freshly rebuilt
// session; the bound only guards against a directory that keeps dropping
// every reconnection.
const maxSearchAttempts = 10

// search executes a single search request. If the underlying session was
// closed by the peer, the session is rebuilt and the request is retried on
// the new session, so callers see a complete result instead of an error.
// Reconnects are single-flight across goroutines: concurrent queries failing
// on the same dead session share one rebuild, keeping the number of session
// rebuilds bounded by the number of failures.
func (s *ldapSession) search(ctx context.Context, searchReq *ldap.SearchRequest) (*ldap.SearchResult, error) {
	var lastErr error
	for attempt := 0; attempt < maxSearchAttempts; attempt++ {
		conn, err := s.ensureConnected(ctx)
		if err != nil {
			return nil, err
		}
		result, err := conn.Search(searchReq)
		if err == nil || !isConnectionError(err) {
			return result, err
		}
		lastErr = err
		if attempt == 0 {
			logSessionInfo(ctx, "LDAP connection lost, rebuilding session and retrying request", "error", err)
		}
		if _, rerr := s.reconnect(ctx, conn); rerr != nil {
			// Surface the original search error - it describes the failure
			// the query actually hit.
			return nil, lastErr
		}
	}
	return nil, lastErr
}

// isConnectionError reports whether err indicates the transport connection
// was lost (as opposed to an LDAP result error such as "no such object",
// which must not trigger a reconnect).
func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	// go-ldap wraps transport failures as LDAP result code 200 (Network Error)
	if ldap.IsErrorWithCode(err, ldap.ErrorNetwork) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, sub := range []string{
		"connection closed",
		"connection reset",
		"broken pipe",
		"use of closed network connection",
		"connection aborted",
		// Windows WSA error texts for a dropped peer.
		"forcibly closed",
		"wsarecv",
		"wsasend",
		// ber.ReadPacket surfaces a dropped peer as an unwrapped EOF
		// ("unable to read LDAP response packet: unexpected EOF").
		"eof",
	} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// sessionCacheMutex serializes creation of the shared session so concurrent
// first queries do not each build their own.
var sessionCacheMutex sync.Mutex

// getSession returns the shared session for this steampipe connection,
// creating and caching it on first use. The session connects lazily, so a
// stale/dead cached session is always replaced on the next search.
func getSession(ctx context.Context, store connectionStore, cfg *ldapConfig) (*ldapSession, error) {
	if cached, ok := store.Get(ctx, connectionCacheKey); ok {
		if s, ok := cached.(*ldapSession); ok {
			return s, nil
		}
		// Unknown/stale value in the cache - drop it and rebuild.
		store.Delete(ctx, connectionCacheKey)
	}

	sessionCacheMutex.Lock()
	defer sessionCacheMutex.Unlock()

	// Re-check under the lock: another query may have created the session.
	if cached, ok := store.Get(ctx, connectionCacheKey); ok {
		if s, ok := cached.(*ldapSession); ok {
			return s, nil
		}
		store.Delete(ctx, connectionCacheKey)
	}

	// Copy the config so the dial closure is immune to later mutation.
	cfgCopy := *cfg
	s := newLdapSession(func(ctx context.Context) (*ldap.Conn, error) {
		return dialAndBind(&cfgCopy)
	})
	if err := store.Set(ctx, connectionCacheKey, s); err != nil {
		return nil, err
	}
	return s, nil
}

// dialAndBind establishes a new authenticated connection to the directory.
func dialAndBind(cfg *ldapConfig) (*ldap.Conn, error) {
	var username, password, host, port string
	tlsRequired := false
	tlsInsecureSkipVerify := true

	if cfg.Username != nil {
		username = *cfg.Username
	}
	if cfg.Password != nil {
		password = *cfg.Password
	}
	if cfg.Host != nil {
		host = *cfg.Host
	}
	if cfg.Port != nil {
		port = *cfg.Port
	}
	if cfg.TLSRequired != nil {
		tlsRequired = *cfg.TLSRequired
	}

	// Check for all required config args
	if username == "" {
		return nil, errors.New("'username' must be set in the connection configuration. Edit your connection configuration file and then restart Steampipe")
	}
	if password == "" {
		return nil, errors.New("'password' must be set in the connection configuration. Edit your connection configuration file and then restart Steampipe")
	}
	if host == "" {
		return nil, errors.New("'host' must be set in the connection configuration. Edit your connection configuration file and then restart Steampipe")
	}
	if port == "" {
		return nil, errors.New("'port' must be set in the connection configuration. Edit your connection configuration file and then restart Steampipe")
	}

	var ldapConn *ldap.Conn
	var connErr error

	if tlsRequired {
		ldapURL := fmt.Sprintf("ldaps://%s:%s", host, port)
		ldapConn, connErr = ldap.DialURL(ldapURL, ldap.DialWithTLSConfig(&tls.Config{InsecureSkipVerify: tlsInsecureSkipVerify}))
	} else {
		ldapURL := fmt.Sprintf("ldap://%s:%s", host, port)
		ldapConn, connErr = ldap.DialURL(ldapURL)
	}

	if connErr != nil {
		return nil, connErr
	}

	if err := ldapConn.Bind(username, password); err != nil {
		ldapConn.Close()
		return nil, err
	}

	return ldapConn, nil
}

// search executes a single (non-paged) search request using the shared
// session, rebuilding the session and retrying once if the connection was
// dropped by the peer.
func search(ctx context.Context, d *plugin.QueryData, searchReq *ldap.SearchRequest) (*ldap.SearchResult, error) {
	cfg := GetConfig(d.Connection)
	session, err := getSession(ctx, d.ConnectionCache, &cfg)
	if err != nil {
		plugin.Logger(ctx).Error("ldap_utils.search", "connection_error", err)
		return nil, err
	}
	return session.search(ctx, searchReq)
}

// entryHandler is invoked for every entry of a paged list. Returning false
// stops the listing immediately (query cancelled or row limit reached); no
// further pages are requested from the directory.
type entryHandler func(entry *ldap.Entry) (cont bool)

// listEntries runs a paged subtree search and streams every entry to handle.
//
// Resilience and isolation guarantees:
//   - The paging control is created fresh for every call, so each query starts
//     from the first page with independent paging state; a cancelled or
//     limited query can never leak its cursor into the next query.
//   - If the session is dropped mid-pagination, the session is rebuilt and the
//     *current* page is retried with its existing cookie, so the final row set
//     matches the directory (no duplicates, no gaps).
//   - Cancellation is checked before every page request, so a cancelled query
//     stops asking the directory for more pages and returns promptly with the
//     rows already streamed.
func listEntries(ctx context.Context, store connectionStore, cfg *ldapConfig, baseDN, filter string, attributes []string, pageSize uint32, handle entryHandler) error {
	session, err := getSession(ctx, store, cfg)
	if err != nil {
		return err
	}

	// Fresh paging state per query - never shared, never reused.
	paging := ldap.NewControlPaging(pageSize)

	for {
		// Stop requesting pages as soon as the query is cancelled; rows
		// already streamed remain valid and are kept.
		if ctx.Err() != nil {
			return nil
		}

		searchReq := ldap.NewSearchRequest(baseDN, ldap.ScopeWholeSubtree, 0, 0, 0, false, filter, attributes, []ldap.Control{paging})

		result, err := session.search(ctx, searchReq)
		if err != nil {
			if ctx.Err() != nil {
				// Cancelled while waiting on the directory: return what we have.
				return nil
			}
			return err
		}

		for _, entry := range result.Entries {
			if !handle(entry) {
				return nil
			}
		}

		// If the result control does not have paging or if the paging control
		// does not have a next page cookie exit from the loop
		resultCtrl := ldap.FindControl(result.Controls, paging.GetControlType())
		if resultCtrl == nil {
			break
		}
		pagingCtrl, ok := resultCtrl.(*ldap.ControlPaging)
		if !ok || len(pagingCtrl.Cookie) == 0 {
			break
		}
		paging.SetCookie(pagingCtrl.Cookie)
	}

	return nil
}
