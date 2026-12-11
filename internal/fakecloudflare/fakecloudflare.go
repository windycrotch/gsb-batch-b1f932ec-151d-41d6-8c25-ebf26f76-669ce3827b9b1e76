// Package fakecloudflare implements a controllable in-memory Cloudflare DNS
// API server for testing record synchronization behavior.
//
// It is a test double: it implements just enough of the Cloudflare v4 DNS
// records API for the ddns-go Cloudflare provider and adds hooks for injecting
// failures, hangs, delays, and observing every write request.
package fakecloudflare

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Record is a DNS record stored by the fake API.
type Record struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Content    string    `json:"content,omitzero"`
	Proxied    bool      `json:"proxied"`
	TTL        int       `json:"ttl,omitzero"`
	Priority   uint16    `json:"priority,omitzero"`
	Data       *Data     `json:"data,omitzero"`
	Comment    string    `json:"comment,omitzero"`
	Tags       []string  `json:"tags,omitzero"`
	CreatedOn  time.Time `json:"created_on,omitzero"`
	ModifiedOn time.Time `json:"modified_on,omitzero"`
}

// Data is the structured data of a DNS record, as used by HTTPS records.
type Data struct {
	Name     string `json:"name,omitzero"`
	Target   string `json:"target,omitzero"`
	Value    string `json:"value,omitzero"`
	Priority uint16 `json:"priority,omitzero"`
	Weight   uint16 `json:"weight,omitzero"`
	Port     uint16 `json:"port,omitzero"`
}

// WriteRequest describes a DNS write request received by the fake API.
//
// A write is recorded as soon as it arrives, even if it is later abandoned,
// fails, or is still in progress. Applied reports whether the zone was
// actually modified.
type WriteRequest struct {
	Time       time.Time
	Method     string
	RecordType string
	RecordID   string
	Content    string
	Applied    bool
	Failed     bool
}

// Server is an in-memory fake of the Cloudflare DNS records API.
//
// The zero value is not usable; use [NewServer].
type Server struct {
	mu sync.Mutex

	zoneID  string
	nextID  int
	records map[string]*Record
	byKey   map[string]string // name|type -> id

	writes   []WriteRequest
	behavior Behavior
}

// NewServer creates a new fake Cloudflare API server for the given zone.
func NewServer(zoneID string) *Server {
	return &Server{
		zoneID:  zoneID,
		records: make(map[string]*Record),
		byKey:   make(map[string]string),
	}
}

func recordKey(name, typ string) string { return name + "|" + typ }

// AddRecord inserts a record that already exists in the zone and returns a
// copy of it.
func (s *Server) AddRecord(r Record) Record {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	r.ID = "record-" + itoa(s.nextID)
	now := time.Now().UTC()
	r.CreatedOn = now
	r.ModifiedOn = now
	cp := r
	s.records[r.ID] = &cp
	s.byKey[recordKey(r.Name, r.Type)] = r.ID
	return cp
}

// Records returns a copy of all records currently stored in the zone.
func (s *Server) Records() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]Record, 0, len(s.records))
	for _, r := range s.records {
		out = append(out, *r)
	}
	return out
}

// RecordByType returns a copy of the record of the given name and type,
// and whether it exists.
func (s *Server) RecordByType(name, typ string) (Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id, ok := s.byKey[recordKey(name, typ)]
	if !ok {
		return Record{}, false
	}
	return *s.records[id], true
}

// Writes returns a copy of all write requests received so far.
func (s *Server) Writes() []WriteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]WriteRequest, len(s.writes))
	copy(out, s.writes)
	return out
}

// WriteCount returns the number of write requests received so far, including
// requests that failed or were abandoned.
func (s *Server) WriteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.writes)
}

// AppliedWriteCount returns the number of write requests that modified the zone.
func (s *Server) AppliedWriteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	var n int
	for _, w := range s.writes {
		if w.Applied {
			n++
		}
	}
	return n
}

// WritesBetween returns write requests in [from, to).
func (s *Server) WritesBetween(from, to time.Time) []WriteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []WriteRequest
	for _, w := range s.writes {
		if !w.Time.Before(from) && w.Time.Before(to) {
			out = append(out, w)
		}
	}
	return out
}

// MaxWritesInWindow returns the largest number of write requests observed in
// any window of the given length.
func (s *Server) MaxWritesInWindow(window time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	best := 0
	for i := range s.writes {
		start := s.writes[i].Time
		end := start.Add(window)
		var n int
		for j := i; j < len(s.writes) && s.writes[j].Time.Before(end); j++ {
			n++
		}
		if n > best {
			best = n
		}
	}
	return best
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// Handler returns an [http.Handler] serving the fake API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/zones/", s.handleZone)
	return mux
}

type response struct {
	Success  bool       `json:"success"`
	Errors   []apiError `json:"errors,omitzero"`
	Messages []apiError `json:"messages,omitzero"`
	Result   any        `json:"result"`
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeFailure(w http.ResponseWriter, status int, code int, msg string) {
	writeJSON(w, status, response{Success: false, Errors: []apiError{{Code: code, Message: msg}}})
}

func (s *Server) handleZone(w http.ResponseWriter, r *http.Request) {
	// Paths:
	//   /zones/{zone}/dns_records
	//   /zones/{zone}/dns_records/{id}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "zones" || parts[2] != "dns_records" {
		writeFailure(w, http.StatusNotFound, 7000, "not found")
		return
	}
	if parts[1] != s.zoneID {
		writeFailure(w, http.StatusNotFound, 7003, "zone not found")
		return
	}

	var recordID string
	if len(parts) >= 4 {
		recordID = parts[3]
	}

	switch r.Method {
	case http.MethodGet:
		s.handleList(w, r)
	case http.MethodPost:
		s.handleCreate(w, r)
	case http.MethodPatch, http.MethodPut:
		s.handleUpdate(w, r, recordID)
	case http.MethodDelete:
		s.handleDelete(w, r, recordID)
	default:
		writeFailure(w, http.StatusMethodNotAllowed, 7000, "method not allowed")
	}
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	if !s.beginList(r) {
		writeFailure(w, http.StatusInternalServerError, 9000, "simulated API failure")
		return
	}

	name := r.URL.Query().Get("name")
	typ := r.URL.Query().Get("type")

	s.mu.Lock()
	result := []Record{}
	for _, rec := range s.records {
		if name != "" && rec.Name != name {
			continue
		}
		if typ != "" && rec.Type != typ {
			continue
		}
		result = append(result, *rec)
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, response{Success: true, Result: result})
}

func readRecord(r *http.Request) (Record, error) {
	var rec Record
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		return rec, err
	}
	return rec, nil
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	rec, err := readRecord(r)
	if err != nil {
		writeFailure(w, http.StatusBadRequest, 7000, err.Error())
		return
	}

	ok := s.beginWrite(r, "POST", rec.Type, rec.Content)
	if !ok {
		return
	}

	s.mu.Lock()
	if id, exists := s.byKey[recordKey(rec.Name, rec.Type)]; exists {
		s.mu.Unlock()
		s.markFailedWrite("POST", rec.Type, rec.Content)
		_ = id
		writeFailure(w, http.StatusConflict, 81057, "record already exists")
		return
	}
	s.nextID++
	rec.ID = "record-" + itoa(s.nextID)
	now := time.Now().UTC()
	rec.CreatedOn = now
	rec.ModifiedOn = now
	cp := rec
	s.records[rec.ID] = &cp
	s.byKey[recordKey(rec.Name, rec.Type)] = rec.ID
	s.mu.Unlock()

	s.markAppliedWrite("POST", rec.Type, rec.Content, rec.ID)
	writeJSON(w, http.StatusOK, response{Success: true, Result: rec})
}

func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request, recordID string) {
	rec, err := readRecord(r)
	if err != nil {
		writeFailure(w, http.StatusBadRequest, 7000, err.Error())
		return
	}

	typ := rec.Type
	if typ == "" {
		if cur, ok := s.get(recordID); ok {
			typ = cur.Type
		}
	}

	if !s.beginWrite(r, r.Method, typ, rec.Content) {
		return
	}

	s.mu.Lock()
	cur, ok := s.records[recordID]
	if !ok {
		s.mu.Unlock()
		s.markFailedWrite(r.Method, typ, rec.Content)
		writeFailure(w, http.StatusNotFound, 81044, "record not found")
		return
	}

	// A PATCH replaces the fields supplied by the provider; the fake treats
	// omitted fields the same way the provider expects Cloudflare to: as their
	// zero values.
	updated := *cur
	delete(s.byKey, recordKey(updated.Name, updated.Type))
	updated.Name = rec.Name
	updated.Type = rec.Type
	updated.Content = rec.Content
	updated.Proxied = rec.Proxied
	updated.TTL = rec.TTL
	updated.Priority = rec.Priority
	updated.Data = rec.Data
	updated.Comment = rec.Comment
	updated.Tags = rec.Tags
	updated.ID = recordID
	updated.ModifiedOn = time.Now().UTC()
	s.records[recordID] = &updated
	s.byKey[recordKey(updated.Name, updated.Type)] = recordID
	res := updated
	s.mu.Unlock()

	s.markAppliedWrite(r.Method, typ, rec.Content, recordID)
	writeJSON(w, http.StatusOK, response{Success: true, Result: res})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request, recordID string) {
	typ := ""
	if cur, ok := s.get(recordID); ok {
		typ = cur.Type
	}

	if !s.beginWrite(r, "DELETE", typ, "") {
		return
	}

	s.mu.Lock()
	cur, ok := s.records[recordID]
	if !ok {
		s.mu.Unlock()
		s.markFailedWrite("DELETE", typ, "")
		writeFailure(w, http.StatusNotFound, 81044, "record not found")
		return
	}
	delete(s.records, recordID)
	delete(s.byKey, recordKey(cur.Name, cur.Type))
	s.mu.Unlock()

	s.markAppliedWrite("DELETE", typ, "", recordID)
	writeJSON(w, http.StatusOK, response{Success: true, Result: cur})
}

func (s *Server) get(id string) (Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return Record{}, false
	}
	return *r, true
}
