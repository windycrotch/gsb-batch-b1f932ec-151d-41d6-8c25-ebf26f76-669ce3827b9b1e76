package proxy_test

// e2e_mock_test.go provides a faithful-enough PostgreSQL wire-protocol mock
// cluster (one primary + N replicas) and a minimal PostgreSQL client used by
// the end-to-end acceptance tests in e2e_acceptance_test.go.
//
// The mock records, for every Query ('Q') and Parse ('P') message, which
// backend identity received it — that is the ground truth for routing
// assertions. It speaks the v3 handshake (AuthenticationOk +
// ParameterStatus + BackendKeyData + ReadyForQuery), answers simple queries
// with a RowDescription/DataRow/CommandComplete/ReadyForQuery sequence, and
// implements the extended-protocol ack sequence (ParseComplete/BindComplete/
// CommandComplete/ReadyForQuery). It also tolerates a startup packet arriving
// on an already-handshaked connection, which is what PgGate's connection
// multiplexing produces when a recycled primary connection is used by a new
// client's Init.

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pggateRouteEvent is one observed frontend statement arriving at a mock backend.
type pggateRouteEvent struct {
	seq     int64
	backend string
	kind    byte // 'Q' or 'P'
	query   string
	at      time.Time
}

type pggateRecorder struct {
	mu     sync.Mutex
	events []pggateRouteEvent
	seq    int64
}

func (r *pggateRecorder) add(backend string, kind byte, query string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.events = append(r.events, pggateRouteEvent{
		seq:     r.seq,
		backend: backend,
		kind:    kind,
		query:   query,
		at:      time.Now(),
	})
}

func (r *pggateRecorder) snapshot() []pggateRouteEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]pggateRouteEvent, len(r.events))
	copy(out, r.events)
	return out
}

// pggateMockPG is a single simulated PostgreSQL backend.
type pggateMockPG struct {
	id      string
	ln      net.Listener
	rec     *pggateRecorder
	latency atomic.Int64 // per-query artificial latency (nanoseconds)

	liveConns  atomic.Int64
	rowCounter atomic.Int64

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed atomic.Bool
}

func pggateNewMockPG(t *testing.T, id string, rec *pggateRecorder) *pggateMockPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock %s listen: %v", id, err)
	}
	m := &pggateMockPG{
		id:    id,
		ln:    ln,
		rec:   rec,
		conns: make(map[net.Conn]struct{}),
	}
	go m.acceptLoop()
	t.Cleanup(m.close)
	return m
}

func (m *pggateMockPG) addr() string { return m.ln.Addr().String() }

func (m *pggateMockPG) setLatency(d time.Duration) {
	m.latency.Store(int64(d))
}

func (m *pggateMockPG) live() int64 { return m.liveConns.Load() }

func (m *pggateMockPG) close() {
	if !m.closed.CompareAndSwap(false, true) {
		return
	}
	_ = m.ln.Close()
	m.mu.Lock()
	for c := range m.conns {
		_ = c.Close()
	}
	m.conns = nil
	m.mu.Unlock()
}

func (m *pggateMockPG) track(c net.Conn, add bool) {
	if add {
		m.liveConns.Add(1)
		m.mu.Lock()
		if m.conns != nil {
			m.conns[c] = struct{}{}
		}
		m.mu.Unlock()
	} else {
		m.liveConns.Add(-1)
		m.mu.Lock()
		delete(m.conns, c)
		m.mu.Unlock()
	}
}

func (m *pggateMockPG) acceptLoop() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return // listener closed
		}
		m.track(c, true)
		go func(c net.Conn) {
			defer func() {
				m.track(c, false)
				_ = c.Close()
			}()
			m.handleConn(c)
		}(c)
	}
}

// pggateWriteMessage encodes a frontend/backend wire message.
func pggateWriteMessage(c net.Conn, msgType byte, body []byte) error {
	msg := make([]byte, 1+4+len(body))
	msg[0] = msgType
	binary.BigEndian.PutUint32(msg[1:5], uint32(4+len(body)))
	copy(msg[5:], body)
	_, err := c.Write(msg)
	return err
}

func pggateAppendCString(buf []byte, s string) []byte {
	buf = append(buf, s...)
	buf = append(buf, 0)
	return buf
}

// sendHandshake performs the PostgreSQL v3 authentication/parameter exchange.
func (m *pggateMockPG) sendHandshake(c net.Conn) error {
	// AuthenticationOk: 'R' + len(8) + authType 0
	authOK := make([]byte, 4)
	binary.BigEndian.PutUint32(authOK, 0)
	if err := pggateWriteMessage(c, 'R', authOK); err != nil {
		return err
	}
	// ParameterStatus: 'S' name\0 value\0
	for _, kv := range [][2]string{
		{"server_version", "16.0 (mock)"},
		{"client_encoding", "UTF8"},
		{"integer_datetimes", "on"},
	} {
		body := make([]byte, 0, len(kv[0])+len(kv[1])+2)
		body = pggateAppendCString(body, kv[0])
		body = pggateAppendCString(body, kv[1])
		if err := pggateWriteMessage(c, 'S', body); err != nil {
			return err
		}
	}
	// BackendKeyData: 'K' + len(12) + pid + key
	keyBody := make([]byte, 8)
	binary.BigEndian.PutUint32(keyBody[0:4], 4242)
	binary.BigEndian.PutUint32(keyBody[4:8], 7)
	if err := pggateWriteMessage(c, 'K', keyBody); err != nil {
		return err
	}
	// ReadyForQuery: 'Z' + len(5) + status 'I'
	return pggateWriteMessage(c, 'Z', []byte{'I'})
}

// pggateReadFrontendPacket reads one frontend packet from a mock backend
// connection. It distinguishes a StartupMessage (4-byte length prefix whose
// high byte is 0x00) from a typed frontend message (first byte is the message
// type ASCII). It returns msgType=0 and startup=true for a startup packet.
// Exact ReadFull framing is used instead of Peek so a short trailing message
// such as Sync (5 bytes) never blocks waiting for a full peek window.
func pggateReadFrontendPacket(br *bufio.Reader) (msgType byte, body []byte, startup bool, err error) {
	prefix := make([]byte, 4)
	if _, err = io.ReadFull(br, prefix); err != nil {
		return 0, nil, false, err
	}
	if prefix[0] == 0x00 {
		length := int(binary.BigEndian.Uint32(prefix))
		if length < 8 || length > 64*1024*1024 {
			return 0, nil, false, fmt.Errorf("invalid startup length %d", length)
		}
		rest := make([]byte, length-4)
		if _, err = io.ReadFull(br, rest); err != nil {
			return 0, nil, false, err
		}
		code := binary.BigEndian.Uint32(rest[0:4])
		if code != 196608 && code != 80877103 {
			return 0, nil, false, fmt.Errorf("unexpected startup protocol code %d", code)
		}
		return 0, rest, true, nil
	}

	msgType = prefix[0]
	last := make([]byte, 1)
	if _, err = io.ReadFull(br, last); err != nil {
		return msgType, nil, false, err
	}
	length := int(binary.BigEndian.Uint32(append(prefix[1:4], last[0])))
	if length < 4 || length > 64*1024*1024 {
		return msgType, nil, false, fmt.Errorf("invalid message length %d for type %q", length, msgType)
	}
	body = make([]byte, length-4)
	if len(body) > 0 {
		if _, err = io.ReadFull(br, body); err != nil {
			return msgType, body, false, err
		}
	}
	return msgType, body, false, nil
}

// pggateExtractParseQuery mirrors the proxy's Parse body layout:
// statement name\0 query\0 ...
func pggateExtractParseQuery(body []byte) string {
	i := 0
	for i < len(body) && body[i] != 0 {
		i++
	}
	i++
	j := i
	for j < len(body) && body[j] != 0 {
		j++
	}
	if i >= len(body) {
		return ""
	}
	return string(body[i:j])
}

// pggateUpdateTx tracks the mock connection's transaction block from SQL text,
// mirroring the router's transaction detection.
func pggateUpdateTx(inTx bool, query string) bool {
	q := strings.TrimSpace(strings.ToUpper(query))
	switch {
	case strings.HasPrefix(q, "BEGIN") || strings.HasPrefix(q, "START TRANSACTION"):
		return true
	case strings.HasPrefix(q, "COMMIT") || strings.HasPrefix(q, "ROLLBACK") || strings.HasPrefix(q, "ABORT"):
		return false
	}
	return inTx
}

func pggateIsReadQuery(q string) bool {
	u := strings.TrimSpace(strings.ToUpper(q))
	return strings.HasPrefix(u, "SELECT") || strings.HasPrefix(u, "SHOW") ||
		strings.HasPrefix(u, "WITH") || strings.HasPrefix(u, "VALUES")
}

func pggateCommandTag(q string) string {
	u := strings.TrimSpace(strings.ToUpper(q))
	switch {
	case strings.HasPrefix(u, "BEGIN") || strings.HasPrefix(u, "START TRANSACTION"):
		return "BEGIN"
	case strings.HasPrefix(u, "COMMIT"):
		return "COMMIT"
	case strings.HasPrefix(u, "ROLLBACK"):
		return "ROLLBACK"
	case strings.HasPrefix(u, "INSERT"):
		return "INSERT 0 1"
	case strings.HasPrefix(u, "UPDATE"):
		return "UPDATE 1"
	case strings.HasPrefix(u, "DELETE"):
		return "DELETE 1"
	case strings.HasPrefix(u, "SET") || strings.HasPrefix(u, "RESET"):
		return "SET"
	default:
		return "SELECT 1"
	}
}

// pggateRowDescriptionOneText builds a RowDescription ('T') for one text
// column named "result".
func pggateRowDescriptionOneText() []byte {
	rd := make([]byte, 0, 40)
	rd = append(rd, 0, 1) // field count
	rd = pggateAppendCString(rd, "result")
	rd = append(rd, 0, 0, 0, 0)             // table OID
	rd = append(rd, 0, 0)                   // column attribute
	rd = append(rd, 0, 0, 0, 25)            // type OID (text)
	rd = append(rd, 0xFF, 0xFF)             // type size = -1 (variable)
	rd = append(rd, 0xFF, 0xFF, 0xFF, 0xFF) // type modifier = -1
	rd = append(rd, 0, 0)                   // format: text
	return rd
}

// sendQueryResult sends a minimal result set for a simple query.
func (m *pggateMockPG) sendQueryResult(c net.Conn, q string, inTx bool) error {
	if pggateIsReadQuery(q) {
		if err := pggateWriteMessage(c, 'T', pggateRowDescriptionOneText()); err != nil {
			return err
		}

		// DataRow: one text column value "<backend>#<n>".
		n := m.rowCounter.Add(1)
		val := fmt.Sprintf("%s#%d", m.id, n)
		dr := make([]byte, 0, len(val)+6)
		dr = append(dr, 0, 1) // column count
		lb := make([]byte, 4)
		binary.BigEndian.PutUint32(lb, uint32(len(val)))
		dr = append(dr, lb...)
		dr = append(dr, val...)
		if err := pggateWriteMessage(c, 'D', dr); err != nil {
			return err
		}
	}

	// CommandComplete.
	tag := pggateCommandTag(q)
	if err := pggateWriteMessage(c, 'C', append([]byte(tag), 0)); err != nil {
		return err
	}

	// ReadyForQuery with the transaction status byte.
	status := byte('I')
	if inTx {
		status = 'T'
	}
	return pggateWriteMessage(c, 'Z', []byte{status})
}

func (m *pggateMockPG) handleConn(c net.Conn) {
	br := bufio.NewReader(c)
	inTx := false
	lastParseQuery := ""

	for {
		msgType, body, isStartup, err := pggateReadFrontendPacket(br)
		if err != nil {
			return
		}
		if isStartup {
			if err := m.sendHandshake(c); err != nil {
				return
			}
			inTx = false
			continue
		}

		switch msgType {
		case 'Q':
			q := strings.TrimRight(string(body), "\x00")
			m.rec.add(m.id, 'Q', q)
			if d := time.Duration(m.latency.Load()); d > 0 {
				time.Sleep(d)
			}
			inTx = pggateUpdateTx(inTx, q)
			if err := m.sendQueryResult(c, q, inTx); err != nil {
				return
			}

		case 'P': // Parse
			q := pggateExtractParseQuery(body)
			lastParseQuery = q
			m.rec.add(m.id, 'P', q)
			inTx = pggateUpdateTx(inTx, q)
			if err := pggateWriteMessage(c, '1', nil); err != nil { // ParseComplete
				return
			}

		case 'B': // Bind
			if err := pggateWriteMessage(c, '2', nil); err != nil { // BindComplete
				return
			}

		case 'E': // Execute
			tag := pggateCommandTag(lastParseQuery)
			if pggateIsReadQuery(lastParseQuery) {
				if err := pggateWriteMessage(c, 'T', pggateRowDescriptionOneText()); err != nil {
					return
				}
				dr := []byte{0, 1, 0, 0, 0, 1, 'x'}
				if err := pggateWriteMessage(c, 'D', dr); err != nil {
					return
				}
			}
			if err := pggateWriteMessage(c, 'C', append([]byte(tag), 0)); err != nil {
				return
			}

		case 'S': // Sync → ReadyForQuery
			status := byte('I')
			if inTx {
				status = 'T'
			}
			if err := pggateWriteMessage(c, 'Z', []byte{status}); err != nil {
				return
			}

		case 'H': // Flush: nothing pending beyond what E/B/P already wrote
		case 'X': // Terminate
			return
		default:
			// Close ('C'), Describe ('D') and other messages need no response
			// for the routing tests; the proxy only forwards bytes.
		}
	}
}

// ---------------------------------------------------------------------------
// Minimal PostgreSQL client for the tests.
// ---------------------------------------------------------------------------

type pggatePGClient struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

func pggateDial(t *testing.T, addr string) *pggatePGClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", addr, err)
	}
	c := &pggatePGClient{t: t, conn: conn, br: bufio.NewReader(conn)}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := c.sendStartup(); err != nil {
		t.Fatalf("send startup: %v", err)
	}
	if _, err := c.readUntilReady(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	_ = conn.SetDeadline(time.Time{})
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

// pggateDialErr is like pggateDial but returns the client/error instead of
// calling t.Fatal, for use inside spawned goroutines.
func pggateDialErr(addr string) (*pggatePGClient, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	c := &pggatePGClient{conn: conn, br: bufio.NewReader(conn)}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := c.sendStartup(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err := c.readUntilReady(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

func (c *pggatePGClient) sendStartup() error {
	kv := "user\x00postgres\x00database\x00pggate_e2e\x00\x00"
	pkt := make([]byte, 8, 8+len(kv))
	binary.BigEndian.PutUint32(pkt[0:4], uint32(len(pkt)+len(kv)))
	binary.BigEndian.PutUint32(pkt[4:8], 196608)
	pkt = append(pkt, kv...)
	_, err := c.conn.Write(pkt)
	return err
}

func (c *pggatePGClient) writeMsg(msgType byte, body []byte) error {
	return pggateWriteMessage(c.conn, msgType, body)
}

func (c *pggatePGClient) readMsg() (byte, []byte, error) {
	hdr := make([]byte, 5)
	if _, err := io.ReadFull(c.br, hdr); err != nil {
		return 0, nil, err
	}
	mt := hdr[0]
	length := int(binary.BigEndian.Uint32(hdr[1:5]))
	if length < 4 || length > 64*1024*1024 {
		return 0, nil, fmt.Errorf("invalid message length %d", length)
	}
	body := make([]byte, length-4)
	if len(body) > 0 {
		if _, err := io.ReadFull(c.br, body); err != nil {
			return mt, body, err
		}
	}
	return mt, body, nil
}

// readUntilReady consumes messages until ReadyForQuery and returns any error.
func (c *pggatePGClient) readUntilReady() ([]pggateWireMsg, error) {
	var msgs []pggateWireMsg
	for {
		mt, body, err := c.readMsg()
		if err != nil {
			return msgs, err
		}
		msgs = append(msgs, pggateWireMsg{Type: mt, Body: body})
		if mt == 'E' {
			return msgs, pggateParseError(body)
		}
		if mt == 'Z' {
			return msgs, nil
		}
	}
}

type pggateWireMsg struct {
	Type byte
	Body []byte
}

func pggateParseError(body []byte) error {
	var code, msg string
	for i := 0; i < len(body); {
		ft := body[i]
		i++
		if ft == 0 {
			break
		}
		end := i
		for end < len(body) && body[end] != 0 {
			end++
		}
		val := string(body[i:end])
		switch ft {
		case 'C':
			code = val
		case 'M':
			msg = val
		}
		i = end + 1
	}
	return fmt.Errorf("postgres error %s: %s", code, msg)
}

// Query runs a simple query and returns the first-column values of DataRows.
func (c *pggatePGClient) Query(sql string) ([]string, error) {
	_ = c.conn.SetDeadline(time.Now().Add(20 * time.Second))
	defer c.conn.SetDeadline(time.Time{})

	if err := c.writeMsg('Q', append([]byte(sql), 0)); err != nil {
		return nil, err
	}
	var rows []string
	for {
		mt, body, err := c.readMsg()
		if err != nil {
			return rows, err
		}
		switch mt {
		case 'D':
			if v, ok := pggateFirstDataRowColumn(body); ok {
				rows = append(rows, v)
			}
		case 'E':
			return rows, pggateParseError(body)
		case 'Z':
			return rows, nil
		}
	}
}

// SendQuery writes a simple query without reading the response (used for the
// mid-query disconnect test).
func (c *pggatePGClient) SendQuery(sql string) error {
	return c.writeMsg('Q', append([]byte(sql), 0))
}

func (c *pggatePGClient) CloseHard() { _ = c.conn.Close() }

// Extended runs a full Parse/Bind/Execute/Sync cycle and returns the backend
// error, if any.
func (c *pggatePGClient) Extended(sql string) error {
	_ = c.conn.SetDeadline(time.Now().Add(20 * time.Second))
	defer c.conn.SetDeadline(time.Time{})

	// Parse: empty statement name + query + zero parameter type OIDs.
	pbody := []byte{0}
	pbody = append(pbody, sql...)
	pbody = append(pbody, 0)
	pbody = append(pbody, 0, 0)
	if err := c.writeMsg('P', pbody); err != nil {
		return err
	}
	// Bind: empty portal + empty statement + zero format/value arrays.
	bbody := []byte{0, 0, 0, 0, 0, 0, 0, 0}
	if err := c.writeMsg('B', bbody); err != nil {
		return err
	}
	// Execute: empty portal + max rows 0.
	ebody := []byte{0, 0, 0, 0, 0}
	if err := c.writeMsg('E', ebody); err != nil {
		return err
	}
	if err := c.writeMsg('S', nil); err != nil {
		return err
	}
	_, err := c.readUntilReady()
	return err
}

func pggateFirstDataRowColumn(body []byte) (string, bool) {
	if len(body) < 2 {
		return "", false
	}
	nf := int(binary.BigEndian.Uint16(body[:2]))
	if nf < 1 {
		return "", false
	}
	off := 2
	if off+4 > len(body) {
		return "", false
	}
	colLen := int32(binary.BigEndian.Uint32(body[off : off+4]))
	off += 4
	if colLen < 0 {
		return "", false
	}
	if off+int(colLen) > len(body) {
		return "", false
	}
	return string(body[off : off+int(colLen)]), true
}

// pggateWaitFor polls fn until it returns true or the timeout elapses.
func pggateWaitFor(t *testing.T, timeout, interval time.Duration, fn func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(interval)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// pggatePercentile computes the p-th percentile (0..100) of durations using
// the nearest-rank method on a sorted copy.
func pggatePercentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := int(float64(len(sorted))*p/100.0 + 0.999999)
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}
