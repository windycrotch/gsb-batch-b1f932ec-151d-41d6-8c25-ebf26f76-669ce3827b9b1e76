// Package ldaptest provides an in-process LDAP directory server simulator.
//
// It speaks just enough of the LDAP wire protocol (bind, paged search,
// unbind) to exercise the plugin's reconnect, paging and cancellation
// behavior in tests, without requiring a real enterprise directory. It
// supports deterministic fault injection: connections can be dropped on
// demand or every Nth search request, simulating directory restarts and
// idle disconnects.
package ldaptest

import (
	"bufio"
	"fmt"
	"net"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
)

// pagingControlOID is the Microsoft/ RFC 2696 paged results control.
const pagingControlOID = "1.2.840.113556.1.4.319"

// LDAP application tags used by the simulator.
const (
	appBindRequest      = 0
	appBindResponse     = 1
	appUnbindRequest    = 2
	appSearchRequest    = 3
	appSearchEntry      = 4
	appSearchDone       = 5
	appExtendedRequest  = 23
	appExtendedResponse = 24
)

// Entry is a single directory entry.
type Entry struct {
	DN         string
	Attributes map[string][]string
}

// Server is a simulated LDAP directory server listening on 127.0.0.1.
type Server struct {
	ln      net.Listener
	entries []Entry

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	done  chan struct{}

	accepts  atomic.Int64
	binds    atomic.Int64
	searches atomic.Int64
	kills    atomic.Int64
	drops    atomic.Int64

	// killEvery, when > 0, drops the connection (without responding) on
	// every Nth search request, simulating a mid-pagination disconnect.
	killEvery atomic.Int64
	// pageDelayNanos adds artificial latency before each search response.
	pageDelayNanos atomic.Int64
}

// NewServer starts a simulated directory server holding the given entries.
func NewServer(entries []Entry) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{
		ln:      ln,
		entries: entries,
		conns:   make(map[net.Conn]struct{}),
		done:    make(chan struct{}),
	}
	go s.acceptLoop()
	return s, nil
}

// HostPort returns the host and port the server is listening on.
func (s *Server) HostPort() (string, string) {
	host, port, _ := net.SplitHostPort(s.ln.Addr().String())
	return host, port
}

// Close shuts the server down and drops all client connections.
func (s *Server) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	select {
	case <-s.done:
	default:
		close(s.done)
	}
}

// AcceptCount returns how many TCP connections have been accepted. The first
// accept is the initial session; every further accept is a session rebuild.
func (s *Server) AcceptCount() int64 { return s.accepts.Load() }

// ReconnectCount returns how many times clients had to re-establish a session.
func (s *Server) ReconnectCount() int64 {
	n := s.accepts.Load() - 1
	if n < 0 {
		return 0
	}
	return n
}

// SearchCount returns how many search requests the server has received.
func (s *Server) SearchCount() int64 { return s.searches.Load() }

// KillCount returns how many connection-kill events have been injected.
func (s *Server) KillCount() int64 { return s.kills.Load() }

// DropCount returns how many searches were dropped by the killEvery fault
// injection. KillCount + DropCount is the total number of injected failures.
func (s *Server) DropCount() int64 { return s.drops.Load() }

// KillConnections drops all currently open client connections, simulating a
// directory restart or an idle-timeout disconnect.
func (s *Server) KillConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.conns) == 0 {
		return
	}
	for c := range s.conns {
		_ = c.Close()
		delete(s.conns, c)
	}
	s.kills.Add(1)
}

// SetKillEvery makes the server drop the connection instead of answering
// every Nth search request (0 disables). This simulates a directory that
// dies in the middle of a paged result set.
func (s *Server) SetKillEvery(n int64) { s.killEvery.Store(n) }

// SetPageDelay adds latency before each search response is written.
func (s *Server) SetPageDelay(d time.Duration) { s.pageDelayNanos.Store(int64(d)) }

func (s *Server) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.accepts.Add(1)
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		go s.handleConn(c)
	}
}

func (s *Server) removeConn(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

func (s *Server) handleConn(c net.Conn) {
	defer func() {
		s.removeConn(c)
		_ = c.Close()
	}()
	r := bufio.NewReader(c)
	for {
		packet, err := ber.ReadPacket(r)
		if err != nil {
			return
		}
		if len(packet.Children) < 2 {
			return
		}
		msgID, _ := packet.Children[0].Value.(int64)
		op := packet.Children[1]
		if op.ClassType != ber.ClassApplication {
			return
		}
		switch op.Tag {
		case appBindRequest:
			s.binds.Add(1)
			if !s.write(c, resultPacket(msgID, appBindResponse, "Bind Response")) {
				return
			}
		case appUnbindRequest:
			return
		case appSearchRequest:
			n := s.searches.Add(1)
			if k := s.killEvery.Load(); k > 0 && n%k == 0 {
				// Drop the connection mid-request without responding.
				s.drops.Add(1)
				return
			}
			if d := s.pageDelayNanos.Load(); d > 0 {
				time.Sleep(time.Duration(d))
			}
			var controls *ber.Packet
			if len(packet.Children) > 2 {
				controls = packet.Children[2]
			}
			if !s.handleSearch(c, msgID, op, controls) {
				return
			}
		case appExtendedRequest:
			// e.g. "whoami" / StartTLS attempts - reply with an empty success.
			if !s.write(c, resultPacket(msgID, appExtendedResponse, "Extended Response")) {
				return
			}
		default:
			// Ignore anything else (abandon, etc.)
		}
	}
}

func (s *Server) write(c net.Conn, p *ber.Packet) bool {
	_, err := c.Write(p.Bytes())
	return err == nil
}

// handleSearch answers a search request. Filters are not evaluated - the
// simulator always matches its full data set (scope baseObject restricts to
// the exact DN). Paging is honored when the request carries the paged
// results control; the cookie simply encodes the offset of the next page and
// is valid across sessions, mirroring directories whose cookies survive a
// reconnect.
func (s *Server) handleSearch(c net.Conn, msgID int64, op *ber.Packet, controls *ber.Packet) bool {
	base, _ := op.Children[0].Value.(string)
	scope, _ := op.Children[1].Value.(int64)

	matched := s.entries
	if scope == 0 { // baseObject
		matched = nil
		for _, e := range s.entries {
			if e.DN == base {
				matched = append(matched, e)
			}
		}
	}

	pageSize, cookie, paged := parsePagingControl(controls)
	if !paged {
		for _, e := range matched {
			if !s.write(c, entryPacket(msgID, e)) {
				return false
			}
		}
		return s.write(c, resultPacket(msgID, appSearchDone, "Search Result Done"))
	}

	offset := 0
	if len(cookie) > 0 {
		offset, _ = strconv.Atoi(string(cookie))
	}
	if offset > len(matched) {
		offset = len(matched)
	}
	end := len(matched)
	if pageSize > 0 && offset+int(pageSize) < end {
		end = offset + int(pageSize)
	}
	for _, e := range matched[offset:end] {
		if !s.write(c, entryPacket(msgID, e)) {
			return false
		}
	}
	var nextCookie []byte
	if end < len(matched) {
		nextCookie = []byte(strconv.Itoa(end))
	}
	return s.write(c, pagedDonePacket(msgID, pageSize, nextCookie))
}

// parsePagingControl extracts the paged results control from the request
// controls, if present.
func parsePagingControl(controls *ber.Packet) (size uint32, cookie []byte, ok bool) {
	if controls == nil {
		return 0, nil, false
	}
	for _, ctrl := range controls.Children {
		if len(ctrl.Children) == 0 {
			continue
		}
		oid, _ := ctrl.Children[0].Value.(string)
		if oid != pagingControlOID {
			continue
		}
		valPkt := ctrl.Children[len(ctrl.Children)-1]
		inner, err := ber.DecodePacketErr(valPkt.Data.Bytes())
		if err != nil || len(inner.Children) < 2 {
			return 0, nil, false
		}
		sz, _ := inner.Children[0].Value.(int64)
		return uint32(sz), inner.Children[1].Data.Bytes(), true
	}
	return 0, nil, false
}

func envelope(msgID int64) *ber.Packet {
	p := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAP Message")
	p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, msgID, "Message ID"))
	return p
}

// resultPacket builds a success LDAPResult response (bind response, search
// done, extended response, ...).
func resultPacket(msgID int64, appTag ber.Tag, desc string) *ber.Packet {
	p := envelope(msgID)
	resp := ber.Encode(ber.ClassApplication, ber.TypeConstructed, appTag, nil, desc)
	resp.AppendChild(ber.Encode(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, int64(0), "resultCode"))
	resp.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	resp.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "diagnosticMessage"))
	p.AppendChild(resp)
	return p
}

// pagedDonePacket builds a SearchResultDone carrying the paged results
// control with the cookie for the next page (empty cookie = last page).
func pagedDonePacket(msgID int64, pageSize uint32, cookie []byte) *ber.Packet {
	p := resultPacket(msgID, appSearchDone, "Search Result Done")

	ctrls := ber.Encode(ber.ClassContext, ber.TypeConstructed, 0, nil, "Controls")
	ctrl := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "Control")
	ctrl.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, pagingControlOID, "Control Type (Paging)"))

	val := ber.Encode(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, nil, "Control Value (Paging)")
	seq := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "Search Control Value")
	seq.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, int64(pageSize), "Paging Size"))
	ck := ber.Encode(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, nil, "Cookie")
	ck.Value = cookie
	ck.Data.Write(cookie)
	seq.AppendChild(ck)
	val.AppendChild(seq)

	ctrl.AppendChild(val)
	ctrls.AppendChild(ctrl)
	p.AppendChild(ctrls)
	return p
}

func entryPacket(msgID int64, e Entry) *ber.Packet {
	p := envelope(msgID)
	entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, appSearchEntry, nil, "Search Result Entry")
	entry.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, e.DN, "Object Name"))
	attrs := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "Attributes")

	names := make([]string, 0, len(e.Attributes))
	for name := range e.Attributes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		attr := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "Attribute")
		attr.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, name, "Attribute Name"))
		vals := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "Attribute Values")
		for _, v := range e.Attributes[name] {
			vals.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "Attribute Value"))
		}
		attr.AppendChild(vals)
		attrs.AppendChild(attr)
	}
	entry.AppendChild(attrs)
	p.AppendChild(entry)
	return p
}

// MakeEntries builds a directory of n synthetic entries under baseDN.
func MakeEntries(baseDN string, n int) []Entry {
	entries := make([]Entry, 0, n)
	for i := 0; i < n; i++ {
		entries = append(entries, Entry{
			DN: fmt.Sprintf("CN=user%05d,OU=users,%s", i, baseDN),
			Attributes: map[string][]string{
				"cn":             {fmt.Sprintf("user%05d", i)},
				"sn":             {fmt.Sprintf("surname%05d", i)},
				"mail":           {fmt.Sprintf("user%05d@example.com", i)},
				"objectClass":    {"top", "person", "user"},
				"sAMAccountName": {fmt.Sprintf("user%05d", i)},
				"whenCreated":    {"20240101000000.000Z"},
				"whenChanged":    {"20240102000000.000Z"},
			},
		})
	}
	return entries
}
