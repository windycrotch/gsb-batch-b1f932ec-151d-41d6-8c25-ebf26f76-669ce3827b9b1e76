package proxy

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/user/pggate/internal/config"
	"github.com/user/pggate/internal/logging"
	"github.com/user/pggate/internal/metrics"
	"github.com/user/pggate/internal/pool"
	"github.com/user/pggate/internal/router"
)

const (
	SSLRequestCode = 80877103

	// noDataMessage is the backend 'n' (NoData) response to a Describe.
	noDataMessage byte = 'n'
)

type Proxy struct {
	poolManager  *pool.PoolManager
	router       *router.Router
	queryTimeout time.Duration
	readTimeout  time.Duration
	writeTimeout time.Duration
	tlsConfig    *tls.Config
}

type ProxyConfig struct {
	PoolManager  *pool.PoolManager
	Router       *router.Router
	QueryTimeout time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	TLSConfig    *tls.Config
}

func NewProxy(cfg ProxyConfig) *Proxy {
	return &Proxy{
		poolManager:  cfg.PoolManager,
		router:       cfg.Router,
		queryTimeout: cfg.QueryTimeout,
		readTimeout:  cfg.ReadTimeout,
		writeTimeout: cfg.WriteTimeout,
		tlsConfig:    cfg.TLSConfig,
	}
}

// Session is the per-client-connection state machine. A Session is driven by a
// single goroutine (Run), so its fields need no locking; the pools it borrows
// from are safe for concurrent use across sessions.
type Session struct {
	ctx    context.Context
	cancel context.CancelFunc

	clientConn net.Conn

	// Owned backend connections. A slot is non-nil exactly while the session
	// has checked the connection out of its pool and has not yet released or
	// discarded it. backendROPool records which pool owns backendROConn —
	// read-only acquisition may fall back to the primary pool.
	backendRWConn net.Conn
	backendROConn net.Conn
	backendROPool *pool.Pool

	// Routing state. inTransaction is the effective pinning flag and is the
	// OR of two independent signals:
	//   - txText:   transaction intent parsed from the SQL text (BEGIN/COMMIT…),
	//               which also works against minimal mock backends that always
	//               report ReadyForQuery status 'I';
	//   - txBackend: the transaction-status byte of the backend's last
	//               ReadyForQuery ('T' in tx block, 'E' in failed tx block,
	//               'I' idle). This is authoritative for real PostgreSQL and
	//               covers the extended protocol and failed COMMIT cases.
	inTransaction       bool
	txText              bool
	txBackend           bool
	hasSessionVariables bool // sticky pin after SET/RESET for the session lifetime

	// Extended protocol sequence state.
	extendedDest  router.Destination // routing decision from the Parse SQL
	extendedSlot  router.Destination // slot actually holding the sequence conn (may be Primary on replica fallback)
	extQuery      string             // query text of the current Parse
	extLastAction byte               // last frontend extended message forwarded (for Flush draining)

	proxy     *Proxy
	requestID string
}

func generateRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// pinned reports whether the session must stay on the primary for the next
// statement: an open (or failed) transaction, or a session-variable pin.
func (s *Session) pinned() bool {
	return s.inTransaction || s.hasSessionVariables
}

// applyTxText folds SQL-level transaction intent into the effective state.
func (s *Session) applyTxText(query string) {
	switch {
	case router.IsTransactionStart(query):
		s.txText = true
	case router.IsTransactionEnd(query):
		s.txText = false
	}
	s.inTransaction = s.txText || s.txBackend
}

// applyReadyStatus folds the ReadyForQuery transaction status byte into the
// effective state. 'T' and 'E' both mean the session is still inside a
// transaction block (a failed transaction still needs ROLLBACK on primary).
func (s *Session) applyReadyStatus(status byte) {
	switch status {
	case 'T', 'E':
		s.txBackend = true
	case 'I':
		s.txBackend = false
	}
	s.inTransaction = s.txText || s.txBackend
}

// sendErrorToClient sends a PostgreSQL ErrorResponse message to the client.
// Fields: S=severity, C=code, M=message per PG wire protocol.
func (s *Session) sendErrorToClient(severity, code, message string) {
	// ErrorResponse format: 'E' + int32(len) + fields + '\0'
	// Each field: byte(field_type) + string + '\0'
	// Terminated by '\0'
	var body []byte
	body = append(body, 'S')
	body = append(body, []byte(severity)...)
	body = append(body, 0)
	body = append(body, 'V') // non-localized severity
	body = append(body, []byte(severity)...)
	body = append(body, 0)
	body = append(body, 'C')
	body = append(body, []byte(code)...)
	body = append(body, 0)
	body = append(body, 'M')
	body = append(body, []byte(message)...)
	body = append(body, 0)
	body = append(body, 0) // terminator

	length := int32(4 + len(body))
	msg := make([]byte, 1+4+len(body))
	msg[0] = config.ErrorResponse
	binary.BigEndian.PutUint32(msg[1:5], uint32(length))
	copy(msg[5:], body)

	_, _ = s.writeClient(msg)
}

// sendReadyForQuery sends a ReadyForQuery message indicating idle state.
func (s *Session) sendReadyForQuery() {
	// ReadyForQuery: 'Z' + int32(5) + byte('I' = idle)
	msg := []byte{'Z', 0, 0, 0, 5, 'I'}
	_, _ = s.writeClient(msg)
}

// readClientFull reads exactly len(buf) bytes from the client with an idle
// read deadline renewed per call. Unlike a single deadline set at accept
// time, this never expires a long-lived idle connection after a fixed
// lifetime and never shortens an in-progress message read beyond the timeout.
func (s *Session) readClientFull(buf []byte) error {
	if s.proxy.readTimeout > 0 {
		_ = s.clientConn.SetReadDeadline(time.Now().Add(s.proxy.readTimeout))
	}
	_, err := io.ReadFull(s.clientConn, buf)
	if s.proxy.readTimeout > 0 {
		_ = s.clientConn.SetReadDeadline(time.Time{})
	}
	return err
}

// writeClient writes to the client with a per-write deadline so a stalled
// client cannot pin a session (and its backend connection) indefinitely.
func (s *Session) writeClient(data []byte) (int, error) {
	if s.proxy.writeTimeout > 0 {
		_ = s.clientConn.SetWriteDeadline(time.Now().Add(s.proxy.writeTimeout))
	}
	n, err := s.clientConn.Write(data)
	if s.proxy.writeTimeout > 0 {
		_ = s.clientConn.SetWriteDeadline(time.Time{})
	}
	return n, err
}

func (p *Proxy) HandleClient(ctx context.Context, clientConn net.Conn) {
	reqID := generateRequestID()
	ctx = logging.WithRequestID(ctx, reqID)
	log := logging.FromContext(ctx)

	if p.readTimeout > 0 {
		_ = clientConn.SetReadDeadline(time.Now().Add(p.readTimeout))
	}
	startupMsg, err := HandleHandshake(clientConn, p.tlsConfig)
	_ = clientConn.SetReadDeadline(time.Time{})
	if err != nil {
		log.Error("handshake failed", "error", err)
		metrics.IncErrors("handshake")
		return
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	session := &Session{
		ctx:        sessionCtx,
		cancel:     cancel,
		clientConn: clientConn,
		proxy:      p,
		requestID:  reqID,
	}
	defer session.Cleanup()

	if err := session.Init(startupMsg); err != nil {
		log.Error("session init failed", "error", err)
		metrics.IncErrors("session_init")
		return
	}

	metrics.AuthAttempts.WithLabelValues("success").Inc()
	session.Run()
}

func (s *Session) Init(startupMsg []byte) error {
	conn, err := s.acquireConn(router.Primary)
	if err != nil {
		return fmt.Errorf("failed to get primary connection for init: %w", err)
	}
	if _, err := conn.Write(startupMsg); err != nil {
		return fmt.Errorf("failed to forward startup message: %w", err)
	}
	return s.proxyResponse(conn)
}

func (s *Session) Run() {
	log := logging.FromContext(s.ctx)
	headerBuf := make([]byte, 5)

	for {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		if err := s.readClientFull(headerBuf[:1]); err != nil {
			if err != io.EOF {
				log.Debug("client read error", "error", err)
			}
			return
		}

		msgType := headerBuf[0]
		if err := s.readClientFull(headerBuf[1:5]); err != nil {
			log.Error("error reading message length", "error", err)
			return
		}

		length := int32(binary.BigEndian.Uint32(headerBuf[1:5]))
		if length < 4 {
			log.Error("invalid message length", "length", length)
			s.sendErrorToClient("FATAL", "08P01", "invalid message length")
			return
		}
		if length > config.MaxMessageSize {
			log.Error("message too large", "length", length, "max", config.MaxMessageSize)
			s.sendErrorToClient("FATAL", "08P01", fmt.Sprintf("message size %d exceeds maximum %d", length, config.MaxMessageSize))
			return
		}

		msgBody := make([]byte, length-4)
		if len(msgBody) > 0 {
			if err := s.readClientFull(msgBody); err != nil {
				log.Error("error reading message body", "error", err)
				return
			}
		}

		metrics.BytesTransferred.WithLabelValues("client_to_proxy").Add(float64(5 + len(msgBody)))

		fullMsg := buildMessage(msgType, headerBuf[1:5], msgBody)

		switch msgType {
		case config.QueryMessage:
			if err := s.handleSimpleQuery(fullMsg, msgBody); err != nil {
				log.Error("query handling error", "error", err)
				return
			}

		case config.ParseMessage:
			if err := s.handleParse(fullMsg, msgBody); err != nil {
				log.Error("parse handling error", "error", err)
				return
			}

		case config.BindMessage, config.ExecuteMessage,
			config.DescribeMessage, config.CloseMessage:
			if err := s.forwardExtended(fullMsg); err != nil {
				log.Error("extended protocol error", "msg_type", string(msgType), "error", err)
				return
			}

		case config.SyncMessage, config.FlushMessage:
			if err := s.handleSyncFlush(fullMsg); err != nil {
				log.Error("sync/flush error", "error", err)
				return
			}

		case config.TerminateMessage:
			log.Debug("client terminated connection")
			return

		// COPY protocol: client sends CopyData/CopyDone/CopyFail during COPY FROM
		case config.CopyData, config.CopyDone, config.CopyFail:
			if err := s.forwardCopyFromClient(fullMsg); err != nil {
				log.Error("copy protocol error", "error", err)
				return
			}

		default:
			if err := s.forwardToPrimary(fullMsg); err != nil {
				log.Error("forward to primary error", "msg_type", string(msgType), "error", err)
				return
			}
		}
	}
}

// handleSimpleQuery processes a Simple Query ('Q') message: route the SQL,
// acquire the matching backend connection, forward the message and stream the
// response back. Transaction/session state is updated from both the SQL text
// and the backend ReadyForQuery status before connections are multiplexed
// back to their pools.
func (s *Session) handleSimpleQuery(fullMsg, msgBody []byte) error {
	metrics.IncTotalQueries()
	query := string(msgBody[:len(msgBody)-1])
	log := logging.FromContext(s.ctx)
	log.Debug("query", "sql", query)

	dest := s.proxy.router.Route(query, s.pinned())
	if dest == router.Primary {
		metrics.IncPrimaryQueries()
	} else {
		metrics.IncReplicaQueries()
	}

	// Only a parser-classified read-only query on the replica path is safe to
	// retry transparently when the first connection is unusable. Writes and
	// transaction-bound statements must never be replayed.
	retryableRead := dest == router.Replica

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		conn, usedSlot, err := s.acquireForQuery(dest)
		if err != nil {
			metrics.IncErrors("backend_conn")
			s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection failed: %v", err))
			s.sendReadyForQuery()
			return nil // don't kill session — client can retry
		}

		if s.proxy.queryTimeout > 0 {
			_ = conn.SetDeadline(time.Now().Add(s.proxy.queryTimeout))
		}

		start := time.Now()
		if _, err := conn.Write(fullMsg); err != nil {
			_ = conn.SetDeadline(time.Time{})
			metrics.IncErrors("backend_write")
			s.discardConn(usedSlot)
			lastErr = fmt.Errorf("error forwarding query to backend: %w", err)
			if retryableRead && attempt == 0 {
				log.Debug("read-only query hit a dead connection, retrying once", "error", err)
				continue
			}
			return s.handleBackendFailure(usedSlot, lastErr)
		}

		respErr := s.proxyResponse(conn)
		_ = conn.SetDeadline(time.Time{})
		if respErr != nil {
			metrics.IncErrors("proxy_response")
			return s.handleBackendFailure(usedSlot, fmt.Errorf("error proxying response: %w", respErr))
		}
		metrics.ObserveQueryDuration(dest.String(), time.Since(start))

		// Fold SQL intent and the backend's ReadyForQuery status into state.
		s.applyTxText(query)
		if router.IsSessionModification(query) {
			s.hasSessionVariables = true
		}

		// Cycle completed at ReadyForQuery: return connections when the session
		// is not pinned by a transaction or session variables.
		s.releaseConnsIfSafe()
		return nil
	}

	return s.handleBackendFailure(router.Primary, lastErr)
}

func (s *Session) handleParse(fullMsg, msgBody []byte) error {
	metrics.IncTotalQueries()
	query := s.extractQueryFromParse(msgBody)
	log := logging.FromContext(s.ctx)
	log.Debug("parse", "sql", query)

	s.extQuery = query
	s.extLastAction = config.ParseMessage

	dest := s.proxy.router.Route(query, s.pinned())
	s.extendedDest = dest
	if dest == router.Primary {
		metrics.IncPrimaryQueries()
	} else {
		metrics.IncReplicaQueries()
	}

	// SET/RESET in the extended protocol pins the session to the primary.
	if router.IsSessionModification(query) {
		s.hasSessionVariables = true
		s.extendedDest = router.Primary
	}

	conn, slot, err := s.acquireForQuery(s.extendedDest)
	if err != nil {
		metrics.IncErrors("backend_conn")
		s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection failed: %v", err))
		s.sendReadyForQuery()
		return nil
	}
	s.extendedSlot = slot

	if _, err := conn.Write(fullMsg); err != nil {
		metrics.IncErrors("backend_write")
		s.discardConn(s.extendedSlot)
		return s.handleBackendFailure(s.extendedSlot, fmt.Errorf("error forwarding Parse to backend: %w", err))
	}
	return nil
}

func (s *Session) forwardExtended(fullMsg []byte) error {
	msgType := fullMsg[0]
	s.extLastAction = msgType
	conn, err := s.acquireConn(s.extendedSlot)
	if err != nil {
		s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection failed: %v", err))
		s.sendReadyForQuery()
		return nil
	}
	if _, err := conn.Write(fullMsg); err != nil {
		s.discardConn(s.extendedSlot)
		return s.handleBackendFailure(s.extendedSlot, fmt.Errorf("error forwarding extended message: %w", err))
	}
	return nil
}

func (s *Session) handleSyncFlush(fullMsg []byte) error {
	msgType := fullMsg[0]
	conn, err := s.acquireConn(s.extendedSlot)
	if err != nil {
		s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection failed: %v", err))
		s.sendReadyForQuery()
		return nil
	}

	if s.proxy.queryTimeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(s.proxy.queryTimeout))
	}

	if _, err := conn.Write(fullMsg); err != nil {
		_ = conn.SetDeadline(time.Time{})
		s.discardConn(s.extendedSlot)
		return s.handleBackendFailure(s.extendedSlot, fmt.Errorf("error forwarding Sync/Flush: %w", err))
	}

	if msgType == config.SyncMessage {
		// Sync forces the backend to finish the extended sequence and send
		// ReadyForQuery. Drain the whole cycle, update routing state and only
		// then multiplex connections back.
		if err := s.proxyResponse(conn); err != nil {
			_ = conn.SetDeadline(time.Time{})
			return s.handleBackendFailure(s.extendedSlot, fmt.Errorf("error proxying Sync response: %w", err))
		}
		_ = conn.SetDeadline(time.Time{})

		s.applyTxText(s.extQuery)
		if router.IsSessionModification(s.extQuery) {
			s.hasSessionVariables = true
		}
		s.releaseConnsIfSafe()
		return nil
	}

	// Flush ('H') asks the backend to flush responses for the messages already
	// sent, but it does NOT produce ReadyForQuery. Drain exactly the response
	// batch up to the terminator of the last forwarded extended action so the
	// session loop can read the client's next message (typically Sync).
	if err := s.proxyFlushBatch(conn, s.extLastAction); err != nil {
		_ = conn.SetDeadline(time.Time{})
		return s.handleBackendFailure(s.extendedSlot, fmt.Errorf("error proxying Flush response: %w", err))
	}
	_ = conn.SetDeadline(time.Time{})
	return nil
}

func (s *Session) forwardToPrimary(fullMsg []byte) error {
	conn, err := s.acquireConn(router.Primary)
	if err != nil {
		s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection failed: %v", err))
		s.sendReadyForQuery()
		return nil
	}
	if _, err := conn.Write(fullMsg); err != nil {
		s.discardConn(router.Primary)
		return s.handleBackendFailure(router.Primary, fmt.Errorf("error forwarding message to RW backend: %w", err))
	}
	if err := s.proxyResponse(conn); err != nil {
		return s.handleBackendFailure(router.Primary, fmt.Errorf("error proxying response: %w", err))
	}
	s.releaseConnsIfSafe()
	return nil
}

// forwardCopyFromClient forwards COPY data messages (CopyData, CopyDone, CopyFail)
// from the client to the backend during a COPY FROM STDIN operation.
func (s *Session) forwardCopyFromClient(fullMsg []byte) error {
	// COPY always goes to primary (it's a write operation)
	conn, err := s.acquireConn(router.Primary)
	if err != nil {
		s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection failed: %v", err))
		s.sendReadyForQuery()
		return nil
	}
	if _, err := conn.Write(fullMsg); err != nil {
		s.discardConn(router.Primary)
		return s.handleBackendFailure(router.Primary, fmt.Errorf("error forwarding COPY data: %w", err))
	}

	// After CopyDone or CopyFail, the backend sends CommandComplete + ReadyForQuery
	// (or ErrorResponse + ReadyForQuery). We need to proxy that response.
	msgType := fullMsg[0]
	if msgType == config.CopyDone || msgType == config.CopyFail {
		if err := s.proxyResponse(conn); err != nil {
			return s.handleBackendFailure(router.Primary, fmt.Errorf("error proxying COPY response: %w", err))
		}
		s.releaseConnsIfSafe()
	}
	return nil
}

// proxyCopyToClient handles COPY TO STDOUT: streams CopyData messages from backend
// to client until CopyDone or ErrorResponse is received.
func (s *Session) proxyCopyToClient(backendConn net.Conn) error {
	headerBuf := make([]byte, 5)
	for {
		if _, err := io.ReadFull(backendConn, headerBuf[:1]); err != nil {
			return err
		}
		msgType := headerBuf[0]

		if _, err := io.ReadFull(backendConn, headerBuf[1:5]); err != nil {
			return err
		}
		length := int32(binary.BigEndian.Uint32(headerBuf[1:5]))

		body := make([]byte, length-4)
		if len(body) > 0 {
			if _, err := io.ReadFull(backendConn, body); err != nil {
				return err
			}
		}

		resp := buildMessage(msgType, headerBuf[1:5], body)
		if _, err := s.writeClient(resp); err != nil {
			return err
		}
		metrics.BytesTransferred.WithLabelValues("proxy_to_client").Add(float64(len(resp)))

		// CopyDone or ErrorResponse ends the COPY stream.
		// After that, backend sends CommandComplete + ReadyForQuery via normal proxyResponse.
		if msgType == config.CopyDone || msgType == config.ErrorResponse {
			return nil
		}
	}
}

// handleBackendFailure deals with a backend connection error on a checked-out
// slot. The broken/dirty connection is always discarded through pool accounting
// (closed, never reused). Inside a transaction the session cannot continue
// because transaction state lived on that backend connection, so a FATAL is
// sent and the Run loop exits; otherwise an ERROR+ReadyForQuery lets the client
// retry on a fresh connection.
func (s *Session) handleBackendFailure(dest router.Destination, originalErr error) error {
	log := logging.FromContext(s.ctx)
	log.Warn("backend failure", "destination", dest.String(), "in_transaction", s.inTransaction, "error", originalErr)

	s.discardConn(dest)

	if s.inTransaction {
		// Transaction state is lost — must kill session
		s.sendErrorToClient("FATAL", "08006", fmt.Sprintf("backend disconnected during transaction: %v", originalErr))
		return originalErr
	}

	s.sendErrorToClient("ERROR", "08006", fmt.Sprintf("backend connection lost: %v", originalErr))
	s.sendReadyForQuery()
	return nil // session survives
}

func buildMessage(msgType byte, lengthBytes, body []byte) []byte {
	msg := make([]byte, 1+4+len(body))
	msg[0] = msgType
	copy(msg[1:5], lengthBytes)
	copy(msg[5:], body)
	return msg
}

// acquireConn returns the cached backend connection for dest, checking one
// out of the pool on first use. The session owns the returned connection until
// releaseConn (clean cycle) or discardConn (failure/teardown).
func (s *Session) acquireConn(dest router.Destination) (net.Conn, error) {
	if dest == router.Primary {
		if s.backendRWConn == nil {
			conn, err := s.proxy.poolManager.GetRW(s.ctx)
			if err != nil {
				return nil, err
			}
			s.backendRWConn = conn
		}
		return s.backendRWConn, nil
	}

	if s.backendROConn == nil {
		conn, pool, err := s.proxy.poolManager.GetRO(s.ctx)
		if err != nil {
			return nil, err
		}
		s.backendROConn = conn
		s.backendROPool = pool
	}
	return s.backendROConn, nil
}

// acquireForQuery resolves the connection for a query with routing decision
// dest and reports the slot that actually owns it. A Replica decision first
// tries a healthy replica pool; when no replica is available it falls back to
// the session's primary slot — usually the Init connection already checked
// out for this session. Reusing that slot (instead of checking a second
// primary connection from the pool) gives the fast primary fallback required
// when replicas are down and avoids a circular pool wait during a concurrent
// handshake storm.
func (s *Session) acquireForQuery(dest router.Destination) (net.Conn, router.Destination, error) {
	if dest == router.Primary {
		conn, err := s.acquireConn(router.Primary)
		return conn, router.Primary, err
	}

	conn, pool, ok, err := s.proxy.poolManager.GetReplicaRO(s.ctx)
	if err != nil {
		return nil, router.Replica, err
	}
	if ok {
		s.backendROConn = conn
		s.backendROPool = pool
		return conn, router.Replica, nil
	}

	// No replica available: pin this read to the session primary slot.
	primaryConn, err := s.acquireConn(router.Primary)
	return primaryConn, router.Primary, err
}

// releaseConn returns a clean connection to its owning pool and clears the
// session slot.
func (s *Session) releaseConn(dest router.Destination) {
	if dest == router.Primary {
		if s.backendRWConn != nil {
			s.proxy.poolManager.PutRW(s.backendRWConn)
			s.backendRWConn = nil
		}
		return
	}
	if s.backendROConn != nil {
		s.proxy.poolManager.PutRO(s.backendROConn, s.backendROPool)
		s.backendROConn = nil
		s.backendROPool = nil
	}
}

// discardConn closes a broken or protocol-dirty connection via its pool so the
// pool's active accounting and backend socket counts stay correct.
func (s *Session) discardConn(dest router.Destination) {
	if dest == router.Primary {
		if s.backendRWConn != nil {
			s.proxy.poolManager.DiscardRW(s.backendRWConn)
			s.backendRWConn = nil
		}
		return
	}
	if s.backendROConn != nil {
		s.proxy.poolManager.DiscardRO(s.backendROConn, s.backendROPool)
		s.backendROConn = nil
		s.backendROPool = nil
	}
}

// releaseConnsIfSafe returns both slots to their pools when the session is not
// pinned. This is the connection-multiplexing path that keeps active backend
// connections bounded by pool sizes under high client concurrency.
func (s *Session) releaseConnsIfSafe() {
	if s.pinned() {
		return
	}
	s.releaseConn(router.Primary)
	s.releaseConn(router.Replica)
}

func (s *Session) extractQueryFromParse(msgBody []byte) string {
	var i int
	for i = 0; i < len(msgBody); i++ {
		if msgBody[i] == 0 {
			break
		}
	}
	i++

	if i >= len(msgBody) {
		return ""
	}

	var j int
	for j = i; j < len(msgBody); j++ {
		if msgBody[j] == 0 {
			break
		}
	}

	return string(msgBody[i:j])
}

// flushBatchTerminators returns the backend message types that end the
// response batch produced by the last forwarded extended-protocol action.
func flushBatchTerminators(lastAction byte) map[byte]bool {
	switch lastAction {
	case config.ParseMessage:
		return map[byte]bool{'1': true, config.ErrorResponse: true} // ParseComplete / ErrorResponse
	case config.BindMessage:
		return map[byte]bool{'2': true, config.ErrorResponse: true} // BindComplete / ErrorResponse
	case config.ExecuteMessage:
		return map[byte]bool{config.CommandComplete: true, config.EmptyQuery: true, config.ErrorResponse: true}
	case config.DescribeMessage:
		return map[byte]bool{config.RowDescription: true, noDataMessage: true, config.ErrorResponse: true}
	case config.CloseMessage:
		return map[byte]bool{'3': true, config.ErrorResponse: true} // CloseComplete / ErrorResponse
	default:
		// Unknown action: fall back to draining until ReadyForQuery.
		return map[byte]bool{config.ReadyForQuery: true}
	}
}

// proxyFlushBatch forwards backend messages until the terminator of the
// current Flush response batch. It mirrors proxyResponse's framing and
// metrics but stops at the batch boundary instead of waiting for Z.
func (s *Session) proxyFlushBatch(backendConn net.Conn, lastAction byte) error {
	headerBuf := make([]byte, 5)
	terminators := flushBatchTerminators(lastAction)

	for {
		if _, err := io.ReadFull(backendConn, headerBuf[:1]); err != nil {
			return err
		}
		msgType := headerBuf[0]

		if _, err := io.ReadFull(backendConn, headerBuf[1:5]); err != nil {
			return err
		}
		length := int32(binary.BigEndian.Uint32(headerBuf[1:5]))
		if length < 4 || length > config.MaxMessageSize {
			return fmt.Errorf("invalid backend message length %d", length)
		}

		body := make([]byte, length-4)
		if len(body) > 0 {
			if _, err := io.ReadFull(backendConn, body); err != nil {
				return err
			}
		}

		resp := buildMessage(msgType, headerBuf[1:5], body)
		if _, err := s.writeClient(resp); err != nil {
			return err
		}
		metrics.BytesTransferred.WithLabelValues("proxy_to_client").Add(float64(len(resp)))

		if terminators[msgType] {
			return nil
		}
	}
}

// proxyResponse reads a complete backend response cycle, forwards every
// message to the client and returns when ReadyForQuery is received.
func (s *Session) proxyResponse(backendConn net.Conn) error {
	headerBuf := make([]byte, 5)
	for {
		if _, err := io.ReadFull(backendConn, headerBuf[:1]); err != nil {
			return err
		}
		msgType := headerBuf[0]

		if _, err := io.ReadFull(backendConn, headerBuf[1:5]); err != nil {
			return err
		}
		length := int32(binary.BigEndian.Uint32(headerBuf[1:5]))
		if length < 4 || length > config.MaxMessageSize {
			return fmt.Errorf("invalid backend message length %d", length)
		}

		body := make([]byte, length-4)
		if len(body) > 0 {
			if _, err := io.ReadFull(backendConn, body); err != nil {
				return err
			}
		}

		resp := buildMessage(msgType, headerBuf[1:5], body)
		if _, err := s.writeClient(resp); err != nil {
			return err
		}

		metrics.BytesTransferred.WithLabelValues("proxy_to_client").Add(float64(len(resp)))

		// Handle Authentication Request
		if msgType == config.Authentification {
			if len(body) >= 4 {
				authType := binary.BigEndian.Uint32(body[:4])
				if authType != 0 {
					if err := s.handleAuthResponse(backendConn); err != nil {
						return err
					}
					continue
				}
			}
		}

		// COPY TO STDOUT: backend sends CopyOutResponse, then streams CopyData
		if msgType == config.CopyOutResponse {
			if err := s.proxyCopyToClient(backendConn); err != nil {
				return err
			}
			// After CopyDone, backend sends CommandComplete + ReadyForQuery
			// which will be caught by the next iteration
			continue
		}

		// COPY FROM STDIN: backend sends CopyInResponse, then waits for client data
		if msgType == config.CopyInResponse {
			// Return control to Run() — client will send CopyData/CopyDone/CopyFail
			// which are handled by the CopyData/CopyDone/CopyFail case in Run()
			return nil
		}

		if msgType == config.ReadyForQuery {
			if len(body) >= 1 {
				s.applyReadyStatus(body[0])
			}
			return nil
		}
	}
}

func (s *Session) handleAuthResponse(backendConn net.Conn) error {
	headerBuf := make([]byte, 5)
	if err := s.readClientFull(headerBuf[:1]); err != nil {
		return err
	}
	msgType := headerBuf[0]

	if err := s.readClientFull(headerBuf[1:5]); err != nil {
		return err
	}
	length := int32(binary.BigEndian.Uint32(headerBuf[1:5]))

	body := make([]byte, length-4)
	if len(body) > 0 {
		if err := s.readClientFull(body); err != nil {
			return err
		}
	}

	msg := buildMessage(msgType, headerBuf[1:5], body)
	if _, err := backendConn.Write(msg); err != nil {
		return err
	}

	return nil
}

// Cleanup releases every resource still owned by the session. Any backend
// connection still held at this point is in an uncertain protocol state
// (client disconnected mid-cycle, transaction aborted, or init failed), so it
// is closed through pool accounting rather than returned to the idle pool:
// this guarantees no connection/accounting leak and prevents a dirty
// connection from being reused by another session.
func (s *Session) Cleanup() {
	s.cancel()
	s.discardConn(router.Primary)
	s.discardConn(router.Replica)
}

func HandleHandshake(clientConn net.Conn, tlsConfig *tls.Config) ([]byte, error) {
	buf := make([]byte, 8)
	if _, err := io.ReadFull(clientConn, buf[:4]); err != nil {
		return nil, fmt.Errorf("failed to read packet length: %w", err)
	}
	length := int32(binary.BigEndian.Uint32(buf[:4]))
	if length < 8 {
		return nil, fmt.Errorf("packet too short: %d", length)
	}
	if length > config.MaxMessageSize {
		return nil, fmt.Errorf("startup message too large: %d", length)
	}
	if _, err := io.ReadFull(clientConn, buf[4:8]); err != nil {
		return nil, fmt.Errorf("failed to read protocol code: %w", err)
	}
	code := int32(binary.BigEndian.Uint32(buf[4:8]))
	if code == SSLRequestCode {
		if tlsConfig != nil {
			if _, err := clientConn.Write([]byte("S")); err != nil {
				return nil, fmt.Errorf("failed to write SSL accept: %w", err)
			}
			tlsConn := tls.Server(clientConn, tlsConfig)
			if err := tlsConn.Handshake(); err != nil {
				return nil, fmt.Errorf("TLS handshake failed: %w", err)
			}
			return HandleHandshake(tlsConn, nil)
		}
		if _, err := clientConn.Write([]byte("N")); err != nil {
			return nil, fmt.Errorf("failed to write SSL response: %w", err)
		}
		return HandleHandshake(clientConn, tlsConfig)
	}

	rest := make([]byte, length-8)
	if _, err := io.ReadFull(clientConn, rest); err != nil {
		return nil, fmt.Errorf("failed to read rest of StartupMessage: %w", err)
	}

	startupMsg := append(buf[:8], rest...)
	return startupMsg, nil
}
