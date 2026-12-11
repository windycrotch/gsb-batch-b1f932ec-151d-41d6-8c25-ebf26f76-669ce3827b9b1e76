// Package socketioclient provides a minimal but REAL Socket.IO v2 /
// Engine.IO v3 client over a WebSocket transport (the protocol generation
// spoken by github.com/googollee/go-socket.io v1.4.4). It is used by the
// repository's acceptance tests and the local demo client so that every
// verification run crosses a genuine socket.io connection (TCP + WebSocket +
// Socket.IO framing + acknowledgements) against the real go-socket.io
// server. It is not a mock or an in-process fake.
package socketioclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// DefaultAckTimeout is the maximum wait for an acknowledgement.
const DefaultAckTimeout = 15 * time.Second

// Event is a server-pushed Socket.IO event.
type Event struct {
	Name string
	// Args is the decoded argument array after the event name.
	Args []json.RawMessage
}

// Envelope is the JSON acknowledgement envelope produced by fab.io
// controller/gateway handlers.
type Envelope struct {
	Status   string          `json:"status"`
	Response json.RawMessage `json:"response,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// Client is a single Socket.IO connection to one namespace.
type Client struct {
	ws      *websocket.Conn
	nsp     string
	sid     string
	ackWait time.Duration

	writeMu sync.Mutex

	closeCh chan struct{}
	closed  atomic.Bool

	connectMu sync.Mutex
	nsConnect chan struct{}

	ackMu   sync.Mutex
	acks    map[uint64]chan string
	nextAck uint64

	eventMu  sync.Mutex
	events   chan Event
	handlers []func(Event)

	readErrOnce sync.Once
	ReadErr     error
}

// Dial connects to an Engine.IO WebSocket endpoint, e.g.
// ws://127.0.0.1:8080/socket.io/?EIO=3&transport=websocket
func Dial(rawURL string) (*Client, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	ws, _, err := dialer.Dial(rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("socketioclient dial: %w", err)
	}

	client := &Client{
		ws:      ws,
		ackWait: DefaultAckTimeout,
		closeCh: make(chan struct{}),
		acks:    make(map[uint64]chan string),
		events:  make(chan Event, 512),
	}

	// The server sends the Engine.IO OPEN frame first.
	_, frame, err := ws.ReadMessage()
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("socketioclient read open: %w", err)
	}

	if len(frame) == 0 || frame[0] != '0' {
		_ = ws.Close()
		return nil, fmt.Errorf("socketioclient expected engine open frame, got %q", string(frame))
	}

	var open struct {
		SID          string `json:"sid"`
		PingInterval int    `json:"pingInterval"`
	}
	_ = json.Unmarshal(frame[1:], &open)

	client.sid = open.SID

	go client.readLoop()
	go client.pingLoop(time.Duration(open.PingInterval) * time.Millisecond)

	return client, nil
}

// SID returns the Engine.IO session id assigned by the server. In
// go-socket.io this equals the server-side Conn.ID() used by handlers.
func (c *Client) SID() string { return c.sid }

// pingLoop sends Engine.IO PING frames ("2") at the interval advertised in
// the OPEN frame. This go-socket.io revision speaks Engine.IO v3, where the
// client initiates pings and the server answers PONG ("3").
func (c *Client) pingLoop(interval time.Duration) {
	if interval <= 0 {
		interval = 20 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.closeCh:
			return
		case <-ticker.C:
			if err := c.writeText("2"); err != nil {
				return
			}
		}
	}
}

// ConnectNamespace performs the Socket.IO namespace CONNECT handshake and
// waits for the server's matching connect acknowledgement frame.
func (c *Client) ConnectNamespace(nsp string) error {
	c.nsp = nsp

	connected := make(chan struct{}, 1)

	c.connectMu.Lock()
	c.nsConnect = connected
	c.connectMu.Unlock()

	packet := "40" + nsp
	if nsp == "" || nsp == "/" {
		packet = "40"
	}

	if err := c.writeText(packet); err != nil {
		return err
	}

	select {
	case <-connected:
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("socketioclient: namespace connect timeout")
	case <-c.closeCh:
		return errors.New("socketioclient: connection closed before namespace connect")
	}
}

// signalNamespaceConnect completes a pending ConnectNamespace when a CONNECT
// frame for the requested namespace arrives. The server also sends a
// proactive root CONNECT frame; it does not match a "/game" request.
func (c *Client) signalNamespaceConnect(frameNsp string) {
	c.connectMu.Lock()
	connected := c.nsConnect
	want := c.nsp
	c.connectMu.Unlock()

	if connected == nil {
		return
	}

	normalize := func(nsp string) string {
		if nsp == "/" {
			return ""
		}
		return nsp
	}

	if normalize(frameNsp) == normalize(want) {
		select {
		case connected <- struct{}{}:
		default:
		}
	}
}

// OnEvent registers a callback for server-pushed events. Callbacks run from
// the read loop; keep them fast or hand off to a channel.
func (c *Client) OnEvent(handler func(Event)) {
	c.eventMu.Lock()
	c.handlers = append(c.handlers, handler)
	c.eventMu.Unlock()
}

// Events returns the buffered server-event channel.
func (c *Client) Events() <-chan Event { return c.events }

// SetAckTimeout overrides the acknowledgement wait.
func (c *Client) SetAckTimeout(timeout time.Duration) {
	c.ackWait = timeout
}

// Emit sends an event without requesting an acknowledgement. The payload is
// encoded as a single JSON string argument, matching the fab.io controller
// convention (handlers receive `message string`).
func (c *Client) Emit(name string, payload interface{}) error {
	arg, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	args, err := json.Marshal([]interface{}{name, string(arg)})
	if err != nil {
		return err
	}

	return c.writeText("42" + c.nspPrefix() + string(args))
}

// EmitAck sends an event with an acknowledgement id and waits for the
// server's ack envelope JSON string.
func (c *Client) EmitAck(name string, payload interface{}) (string, error) {
	arg, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	args, err := json.Marshal([]interface{}{name, string(arg)})
	if err != nil {
		return "", err
	}

	c.ackMu.Lock()
	c.nextAck++
	id := c.nextAck
	ackCh := make(chan string, 1)
	c.acks[id] = ackCh
	c.ackMu.Unlock()

	defer func() {
		c.ackMu.Lock()
		delete(c.acks, id)
		c.ackMu.Unlock()
	}()

	packet := fmt.Sprintf("42%s%d%s", c.nspPrefix(), id, string(args))
	if err := c.writeText(packet); err != nil {
		return "", err
	}

	timeout := c.ackWait
	if timeout <= 0 {
		timeout = DefaultAckTimeout
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case ackJSON := <-ackCh:
		return ackJSON, nil
	case <-timer.C:
		return "", fmt.Errorf("socketioclient: ack timeout for event %q", name)
	case <-c.closeCh:
		return "", errors.New("socketioclient: connection closed while waiting ack")
	}
}

// EmitEnvelope is EmitAck plus decoding of the fab.io result envelope.
func (c *Client) EmitEnvelope(name string, payload interface{}) (*Envelope, error) {
	raw, err := c.EmitAck(name, payload)
	if err != nil {
		return nil, err
	}

	// The server ack argument is a JSON array containing one JSON string
	// (the serialized envelope). EmitAck delivers the raw array text;
	// decode defensively for both shapes.
	var envelope Envelope

	var asArray []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &asArray); err == nil && len(asArray) == 1 {
		var inner string
		if err := json.Unmarshal(asArray[0], &inner); err == nil {
			if err := json.Unmarshal([]byte(inner), &envelope); err != nil {
				return nil, fmt.Errorf("decode envelope: %w (raw=%s)", err, inner)
			}
			return &envelope, nil
		}
	}

	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		return nil, fmt.Errorf("decode envelope: %w (raw=%s)", err, raw)
	}

	return &envelope, nil
}

// Close gracefully leaves the namespace/engine and closes the WebSocket.
func (c *Client) Close() error {
	if c.closed.Swap(true) {
		return nil
	}

	// Best-effort graceful goodbye frames; the WebSocket close itself is
	// sufficient for the server to fire OnDisconnect.
	c.writeRaw("41" + c.nspName())
	_ = c.writeRaw("1")

	return c.ws.Close()
}

// Closed reports whether the client has been closed.
func (c *Client) Closed() bool { return c.closed.Load() }

// nsp returns the namespace prefix used inside Socket.IO packets, including
// the trailing comma separator when a payload/ack id follows.
func (c *Client) nspPrefix() string {
	if c.nsp == "" || c.nsp == "/" {
		return ""
	}
	return c.nsp + ","
}

// nspName returns the bare namespace (for control packets without a payload).
func (c *Client) nspName() string {
	if c.nsp == "" || c.nsp == "/" {
		return ""
	}
	return c.nsp
}

func (c *Client) writeText(frame string) error {
	if c.closed.Load() {
		return errors.New("socketioclient: client closed")
	}

	return c.writeRaw(frame)
}

func (c *Client) writeRaw(frame string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	return c.ws.WriteMessage(websocket.TextMessage, []byte(frame))
}

func (c *Client) readLoop() {
	defer func() {
		c.closed.Store(true)
		c.readErrOnce.Do(func() { c.ReadErr = errors.New("socketioclient: read loop exited") })
		close(c.closeCh)
		_ = c.ws.Close()
	}()

	for {
		_, frame, err := c.ws.ReadMessage()
		if err != nil {
			c.readErrOnce.Do(func() { c.ReadErr = err })
			return
		}

		if len(frame) == 0 {
			continue
		}

		if err := c.handleFrame(string(frame)); err != nil {
			c.readErrOnce.Do(func() { c.ReadErr = err })
			return
		}
	}
}

func (c *Client) handleFrame(frame string) error {
	// Engine.IO packet type is the first digit.
	engineType := frame[0]
	body := frame[1:]

	switch engineType {
	case '0': // OPEN (usually consumed in Dial)
		return nil
	case '1': // CLOSE
		return websocket.ErrCloseSent
	case '2': // PING -> reply PONG
		return c.writeText("3")
	case '3': // PONG
		return nil
	case '4': // MESSAGE -> Socket.IO packet
		return c.handleSocketPacket(body)
	default:
		// Ignore unknown engine frames (e.g. upgrade probes).
		return nil
	}
}

func (c *Client) handleSocketPacket(packet string) error {
	if len(packet) == 0 {
		return nil
	}

	socketType := packet[0]
	rest := packet[1:]

	nsp, rest := parseNamespace(rest)

	switch socketType {
	case '0': // CONNECT acknowledgement
		c.signalNamespaceConnect(nsp)
		return nil
	case '1': // DISCONNECT
		return nil
	case '2': // EVENT
		name, args, err := parseEventPayload(rest)
		if err != nil {
			return err
		}

		event := Event{Name: name, Args: args}

		c.eventMu.Lock()
		handlers := make([]func(Event), len(c.handlers))
		copy(handlers, c.handlers)
		c.eventMu.Unlock()

		for _, handler := range handlers {
			handler(event)
		}

		select {
		case c.events <- event:
		default:
			// Buffer full: drop only the observable copy; registered
			// handlers still run.
		}

		return nil
	case '3': // ACK
		id, payload, ok := parseAck(rest)
		if !ok {
			return nil
		}

		c.ackMu.Lock()
		ackCh := c.acks[id]
		c.ackMu.Unlock()

		if ackCh != nil {
			select {
			case ackCh <- payload:
			default:
			}
		}

		return nil
	default:
		return nil
	}
}

// parseNamespace extracts an optional leading "/namespace," prefix. The
// remainder starts at the ack id digits or the JSON array.
func parseNamespace(rest string) (string, string) {
	if strings.HasPrefix(rest, "/") {
		if idx := strings.IndexByte(rest, ','); idx >= 0 {
			return rest[:idx], rest[idx+1:]
		}

		// Namespace-only control packet such as a connect acknowledgement.
		if idx := strings.IndexByte(rest, '['); idx >= 0 {
			return rest[:idx], rest[idx:]
		}

		return rest, ""
	}

	return "", rest
}

// parseAck extracts the numeric acknowledgement id and the raw JSON array
// that follows it.
func parseAck(rest string) (uint64, string, bool) {
	i := 0
	var id uint64
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		id = id*10 + uint64(rest[i]-'0')
		i++
	}

	if i >= len(rest) || rest[i] != '[' {
		return 0, "", false
	}

	return id, rest[i:], true
}

func parseEventPayload(rest string) (string, []json.RawMessage, error) {
	// Event frames may carry an ack id before the JSON array (server rarely
	// does this for pushed events, but be tolerant).
	if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i < len(rest) && rest[i] == '[' {
			rest = rest[i:]
		}
	}

	if !strings.HasPrefix(rest, "[") {
		return "", nil, fmt.Errorf("socketioclient: malformed event payload %q", rest)
	}

	var args []json.RawMessage
	if err := json.Unmarshal([]byte(rest), &args); err != nil {
		return "", nil, fmt.Errorf("socketioclient: decode event args: %w", err)
	}

	if len(args) == 0 {
		return "", nil, nil
	}

	var name string
	if err := json.Unmarshal(args[0], &name); err != nil {
		return "", nil, fmt.Errorf("socketioclient: decode event name: %w", err)
	}

	return name, args[1:], nil
}
