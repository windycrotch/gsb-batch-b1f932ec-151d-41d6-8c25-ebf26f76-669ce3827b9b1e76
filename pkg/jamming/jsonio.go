package jamming

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Timeline files can be large (5000 snapshots x 200 channels is a few hundred
// megabytes of JSON), so they are decoded with a streaming codec instead of
// encoding/json. The codec:
//
//   - reads through a fixed-size buffer, so the file's textual size does not
//     contribute to resident memory;
//   - hands each snapshot to a visitor as soon as it is parsed, so analyzing a
//     timeline never materializes the whole document;
//   - returns every snapshot that was completely present when a truncated file
//     ends, which is what makes analysis of an interrupted write possible;
//   - accepts unknown object members so future fields can be added without
//     breaking older binaries.

const timelineReadBufferSize = 1024 * 1024

var errTimelineSyntax = errors.New("malformed timeline JSON")

// decodeOptions controls a timeline scan.
type decodeOptions struct {
	// skipPubkey skips allocating remote_pubkey strings, which analysis
	// never reads. It keeps per-snapshot allocation proportional to the
	// numeric fields only.
	skipPubkey bool
	// visit, when set, receives each complete snapshot as it is decoded and
	// suppresses accumulation of the whole timeline. The channels slice is
	// reused by the scanner, so the visitor must consume it before returning.
	visit func(channels []ChannelSample, timestamp time.Time) error
}

// scanTimeline parses a timeline from r, invoking opts.visit for each complete
// snapshot. It returns the accumulated timeline (empty when opts.visit is set)
// and whether the document was complete.
func scanTimeline(r io.Reader, opts decodeOptions) (Timeline, bool, error) {
	scanner := &timelineScanner{
		r:       r,
		buf:     make([]byte, timelineReadBufferSize),
		options: opts,
		keys:    newKeyMatcher(),
	}
	return scanner.decode()
}

type timelineScanner struct {
	r       io.Reader
	buf     []byte
	pos     int
	n       int
	eof     bool
	readErr error
	options decodeOptions
	keys    keyMatcher

	scratch    []byte
	channelScr []ChannelSample
	snapshots  []Snapshot
}

func (s *timelineScanner) readMore() bool {
	if s.eof {
		return false
	}
	n, err := s.readFull(s.buf)
	if n > 0 {
		s.pos = 0
		s.n = n
	}
	if err != nil {
		s.eof = true
		if !errors.Is(err, io.EOF) {
			s.readErr = err
		}
	}
	return n > 0
}

// readFull fills as much of buf as the reader can supply. A plain Read may
// return short, and each short read costs a syscall; filling the buffer
// amortizes that cost over more bytes.
func (s *timelineScanner) readFull(buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := s.r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			// A zero-byte read with no error is legal but yields nothing
			// useful; stop to avoid spinning.
			return total, nil
		}
	}
	return total, nil
}

// peekNonSpace returns the next non-whitespace byte without consuming it.
func (s *timelineScanner) peekNonSpace() (byte, bool) {
	for {
		if s.pos < s.n {
			c := s.buf[s.pos]
			if c != ' ' && c != '\n' && c != '\r' && c != '\t' {
				return c, true
			}
			s.pos++
			continue
		}
		if !s.readMore() {
			return 0, false
		}
	}
}

// consumeColon consumes the name/value separator. Canonical timeline JSON has
// no space before it, so the common case is a single byte check.
func (s *timelineScanner) consumeColon() error {
	if s.pos < s.n && s.buf[s.pos] == ':' {
		s.pos++
		return nil
	}
	return s.expect(':')
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func (s *timelineScanner) syntaxf(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", errTimelineSyntax, fmt.Sprintf(format, args...))
}

func (s *timelineScanner) unexpectedEOF() error {
	if s.readErr != nil {
		return s.readErr
	}
	return io.ErrUnexpectedEOF
}

// expect consumes the next non-whitespace byte, requiring it to equal want.
func (s *timelineScanner) expect(want byte) error {
	c, ok := s.peekNonSpace()
	if !ok {
		return s.unexpectedEOF()
	}
	if c != want {
		return s.syntaxf("expected %q, found %q", want, c)
	}
	s.pos++
	return nil
}

func (s *timelineScanner) decode() (Timeline, bool, error) {
	c, ok := s.peekNonSpace()
	if !ok {
		if s.readErr != nil {
			return Timeline{}, false, s.readErr
		}
		// An empty (or whitespace-only) file is a timeline with no
		// snapshots, not a syntax error. This is the state a collector
		// leaves behind if it is killed before its first commit.
		return Timeline{}, true, nil
	}

	var (
		timeline Timeline
		err      error
	)
	switch c {
	case '{':
		timeline, err = s.decodeRootObject()
	case '[':
		// Tolerate a bare array of snapshots.
		err = s.decodeSnapshotArray()
		timeline = Timeline{Snapshots: s.snapshots}
	default:
		return Timeline{}, false, s.syntaxf("expected timeline object, found %q", c)
	}
	if err != nil {
		return Timeline{Snapshots: timeline.Snapshots}, false, err
	}

	if _, ok := s.peekNonSpace(); ok {
		return timeline, false, s.syntaxf("unexpected trailing data after timeline")
	}
	return timeline, true, nil
}

func (s *timelineScanner) decodeRootObject() (Timeline, error) {
	if err := s.expect('{'); err != nil {
		return Timeline{}, err
	}

	empty := true
	for {
		c, ok := s.peekNonSpace()
		if !ok {
			return Timeline{Snapshots: s.snapshots}, s.unexpectedEOF()
		}
		if c == '}' {
			s.pos++
			break
		}
		if !empty {
			if c != ',' {
				return Timeline{Snapshots: s.snapshots}, s.syntaxf("expected ',' or '}', found %q", c)
			}
			s.pos++
			if c, ok = s.peekNonSpace(); !ok {
				return Timeline{Snapshots: s.snapshots}, s.unexpectedEOF()
			}
			if c == '}' {
				s.pos++
				break
			}
		}
		empty = false

		key, err := s.decodeKey()
		if err != nil {
			return Timeline{Snapshots: s.snapshots}, err
		}
		if err := s.consumeColon(); err != nil {
			return Timeline{Snapshots: s.snapshots}, err
		}

		if key == keySnapshots {
			if err := s.decodeSnapshotArray(); err != nil {
				return Timeline{Snapshots: s.snapshots}, err
			}
			continue
		}
		if err := s.skipValue(1); err != nil {
			return Timeline{Snapshots: s.snapshots}, err
		}
	}
	return Timeline{Snapshots: s.snapshots}, nil
}

func (s *timelineScanner) decodeSnapshotArray() error {
	c, ok := s.peekNonSpace()
	if !ok {
		return s.unexpectedEOF()
	}
	if c == 'n' { // null
		return s.consumeLiteral("null")
	}
	if err := s.expect('['); err != nil {
		return err
	}

	empty := true
	for {
		c, ok := s.peekNonSpace()
		if !ok {
			return s.unexpectedEOF()
		}
		if c == ']' {
			s.pos++
			return nil
		}
		if !empty {
			if c != ',' {
				return s.syntaxf("expected ',' or ']', found %q", c)
			}
			s.pos++
			if c, ok = s.peekNonSpace(); !ok {
				return s.unexpectedEOF()
			}
			if c == ']' {
				s.pos++
				return nil
			}
		}
		empty = false

		snapshot, err := s.decodeSnapshot()
		if err != nil {
			return err
		}
		if s.options.visit != nil {
			if err := s.options.visit(snapshot.Channels, snapshot.Timestamp); err != nil {
				return err
			}
		} else {
			s.snapshots = append(s.snapshots, snapshot)
		}
	}
}

func (s *timelineScanner) decodeSnapshot() (Snapshot, error) {
	if err := s.expect('{'); err != nil {
		return Snapshot{}, err
	}

	var snapshot Snapshot
	s.channelScr = s.channelScr[:0]
	empty := true

	for {
		c, ok := s.peekNonSpace()
		if !ok {
			return Snapshot{}, s.unexpectedEOF()
		}
		if c == '}' {
			s.pos++
			break
		}
		if !empty {
			if c != ',' {
				return Snapshot{}, s.syntaxf("expected ',' or '}', found %q", c)
			}
			s.pos++
			if c, ok = s.peekNonSpace(); !ok {
				return Snapshot{}, s.unexpectedEOF()
			}
			if c == '}' {
				s.pos++
				break
			}
		}
		empty = false

		key, err := s.decodeKey()
		if err != nil {
			return Snapshot{}, err
		}
		if err := s.consumeColon(); err != nil {
			return Snapshot{}, err
		}

		switch key {
		case keyTimestamp:
			raw, err := s.decodeString()
			if err != nil {
				return Snapshot{}, err
			}
			parsed, err := parseTimelineTime(raw)
			if err != nil {
				return Snapshot{}, s.syntaxf("invalid snapshot timestamp %q: %v", raw, err)
			}
			snapshot.Timestamp = parsed
		case keyChannels:
			if err := s.decodeChannelArray(); err != nil {
				return Snapshot{}, err
			}
		default:
			if err := s.skipValue(1); err != nil {
				return Snapshot{}, err
			}
		}
	}

	// When a visitor consumes each snapshot immediately, hand it the shared
	// channel buffer instead of copying. Without a visitor the snapshot must
	// outlive the scanner, so the channels are copied out.
	if s.options.visit != nil {
		snapshot.Channels = s.channelScr
	} else if len(s.channelScr) > 0 {
		channels := make([]ChannelSample, len(s.channelScr))
		copy(channels, s.channelScr)
		snapshot.Channels = channels
	} else {
		snapshot.Channels = []ChannelSample{}
	}
	return snapshot, nil
}

func (s *timelineScanner) decodeChannelArray() error {
	c, ok := s.peekNonSpace()
	if !ok {
		return s.unexpectedEOF()
	}
	if c == 'n' { // null
		return s.consumeLiteral("null")
	}
	if err := s.expect('['); err != nil {
		return err
	}

	empty := true
	for {
		c, ok := s.peekNonSpace()
		if !ok {
			return s.unexpectedEOF()
		}
		if c == ']' {
			s.pos++
			return nil
		}
		if !empty {
			if c != ',' {
				return s.syntaxf("expected ',' or ']', found %q", c)
			}
			s.pos++
			if c, ok = s.peekNonSpace(); !ok {
				return s.unexpectedEOF()
			}
			if c == ']' {
				s.pos++
				return nil
			}
		}
		empty = false

		channel, err := s.decodeChannel()
		if err != nil {
			return err
		}
		s.channelScr = append(s.channelScr, channel)
	}
}

func (s *timelineScanner) decodeChannel() (ChannelSample, error) {
	if err := s.expect('{'); err != nil {
		return ChannelSample{}, err
	}

	var channel ChannelSample
	empty := true
	for {
		c, ok := s.peekNonSpace()
		if !ok {
			return ChannelSample{}, s.unexpectedEOF()
		}
		if c == '}' {
			s.pos++
			return channel, nil
		}
		if !empty {
			if c != ',' {
				return ChannelSample{}, s.syntaxf("expected ',' or '}', found %q", c)
			}
			s.pos++
			if c, ok = s.peekNonSpace(); !ok {
				return ChannelSample{}, s.unexpectedEOF()
			}
			if c == '}' {
				s.pos++
				return channel, nil
			}
		}
		empty = false

		key, err := s.decodeKey()
		if err != nil {
			return ChannelSample{}, err
		}
		if err := s.consumeColon(); err != nil {
			return ChannelSample{}, err
		}

		switch key {
		case keyChanID:
			value, err := s.decodeUint64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.ChanID = value
		case keyRemotePubkey:
			if s.options.skipPubkey {
				if err := s.skipString(); err != nil {
					return ChannelSample{}, err
				}
				continue
			}
			value, err := s.decodeString()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.RemotePubkey = value
		case keyCapacitySat:
			value, err := s.decodeInt64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.CapacitySat = value
		case keyLocalBalanceSat:
			value, err := s.decodeInt64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.LocalBalanceSat = value
		case keyRemoteBalanceSat:
			value, err := s.decodeInt64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.RemoteBalanceSat = value
		case keyPendingHTLCCount:
			value, err := s.decodeInt64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.PendingHTLCCount = int(value)
		case keyPendingHTLCValueSat:
			value, err := s.decodeInt64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.PendingHTLCValueSat = value
		case keyRemoteMaxHTLCs:
			value, err := s.decodeUint64()
			if err != nil {
				return ChannelSample{}, err
			}
			channel.RemoteMaxHTLCs = uint32(value)
		default:
			if err := s.skipValue(1); err != nil {
				return ChannelSample{}, err
			}
		}
	}
}

// keyID identifies a known object key. Matching happens while the key's bytes
// are still valid in the read buffer, because consuming the following ':' may
// refill that buffer and invalidate a view into it.
type keyID uint8

const (
	keyUnknown keyID = iota
	keySnapshots
	keyTimestamp
	keyChannels
	keyChanID
	keyRemotePubkey
	keyCapacitySat
	keyLocalBalanceSat
	keyRemoteBalanceSat
	keyPendingHTLCCount
	keyPendingHTLCValueSat
	keyRemoteMaxHTLCs
)

// keyMatcher maps the fixed set of timeline keys to keyIDs without allocating.
type keyMatcher struct{}

func newKeyMatcher() keyMatcher {
	return keyMatcher{}
}

func (m *keyMatcher) match(raw []byte) keyID {
	// Dispatch on the first byte, then confirm with a length check and a
	// byte compare. Timeline keys are fixed and known, so this avoids a loop
	// over every literal for every key (millions of keys on a large file).
	if len(raw) == 0 {
		return keyUnknown
	}
	switch raw[0] {
	case 'c':
		switch len(raw) {
		case 8: // channels
			if equalASCII(raw, "channels") {
				return keyChannels
			}
		case 12: // capacity_sat
			if equalASCII(raw, "capacity_sat") {
				return keyCapacitySat
			}
		case 7: // chan_id
			if equalASCII(raw, "chan_id") {
				return keyChanID
			}
		}
	case 's':
		if equalASCII(raw, "snapshots") {
			return keySnapshots
		}
	case 't':
		if equalASCII(raw, "timestamp") {
			return keyTimestamp
		}
	case 'r':
		switch len(raw) {
		case 13: // remote_pubkey
			if equalASCII(raw, "remote_pubkey") {
				return keyRemotePubkey
			}
		case 16: // remote_max_htlcs
			if equalASCII(raw, "remote_max_htlcs") {
				return keyRemoteMaxHTLCs
			}
		case 18: // remote_balance_sat
			if equalASCII(raw, "remote_balance_sat") {
				return keyRemoteBalanceSat
			}
		}
	case 'l':
		if equalASCII(raw, "local_balance_sat") {
			return keyLocalBalanceSat
		}
	case 'p':
		switch len(raw) {
		case 18: // pending_htlc_count
			if equalASCII(raw, "pending_htlc_count") {
				return keyPendingHTLCCount
			}
		case 22: // pending_htlc_value_sat
			if equalASCII(raw, "pending_htlc_value_sat") {
				return keyPendingHTLCValueSat
			}
		}
	}
	return keyUnknown
}

func equalASCII(raw []byte, literal string) bool {
	// Comparing a byte slice converted to string against a string constant is
	// recognized by the compiler and becomes a length check plus memequal,
	// with no allocation. That is faster than a byte-at-a-time loop.
	return string(raw) == literal
}

// decodeKey reads an object key and classifies it. Keys in timelines are plain
// ASCII, so the common path matches directly against the read buffer.
func (s *timelineScanner) decodeKey() (keyID, error) {
	c, ok := s.peekNonSpace()
	if !ok {
		return keyUnknown, s.unexpectedEOF()
	}
	if c != '"' {
		return keyUnknown, s.syntaxf("expected object key, found %q", c)
	}
	s.pos++

	// Fast path: the whole key is inside the current buffer and has no
	// escapes. Keys are matched immediately, while their bytes are valid.
	for {
		if s.pos >= s.n {
			if err := s.skipStringBody(); err != nil {
				return keyUnknown, err
			}
			return keyUnknown, nil
		}
		rest := s.buf[s.pos:s.n]
		index := bytes.IndexByte(rest, '"')
		if index < 0 {
			if bytes.IndexByte(rest, '\\') >= 0 {
				return keyUnknown, s.skipStringBody()
			}
			s.pos = s.n
			continue
		}
		end := s.pos + index
		if bytes.IndexByte(s.buf[s.pos:end], '\\') < 0 {
			id := s.keys.match(s.buf[s.pos:end])
			s.pos = end + 1
			return id, nil
		}
		// Escaped key: decode it to compare properly.
		if err := s.skipStringBody(); err != nil {
			return keyUnknown, err
		}
		return keyUnknown, nil
	}
}

// decodeString reads a JSON string value. It fast-paths the common case where
// the string is fully contained in the buffer and contains no escapes.
func (s *timelineScanner) decodeString() (string, error) {
	if _, ok := s.peekNonSpace(); !ok {
		return "", s.unexpectedEOF()
	}
	c := s.buf[s.pos]
	if c == 'n' {
		if err := s.consumeLiteral("null"); err != nil {
			return "", err
		}
		return "", nil
	}
	if c != '"' {
		return "", s.syntaxf("expected string, found %q", c)
	}
	s.pos++

	// Fast path: a string fully inside the buffer with no escapes. IndexByte
	// lets the runtime scan for the closing quote with SIMD instructions.
	if index := bytes.IndexByte(s.buf[s.pos:s.n], '"'); index >= 0 {
		end := s.pos + index
		if bytes.IndexByte(s.buf[s.pos:end], '\\') < 0 {
			value := string(s.buf[s.pos:end])
			s.pos = end + 1
			return value, nil
		}
		s.pos-- // reset to the opening quote for the general path
		return s.decodeStringSlow()
	}

	// String spans a buffer boundary: continue in the general path.
	s.pos--
	return s.decodeStringSlow()
}

func (s *timelineScanner) decodeStringSlow() (string, error) {
	// s.pos points at the opening quote.
	if s.pos >= s.n && !s.readMore() {
		return "", s.unexpectedEOF()
	}
	s.pos++ // consume opening quote

	s.scratch = s.scratch[:0]
	for {
		c, ok := s.nextByte()
		if !ok {
			return "", s.unexpectedEOF()
		}
		switch {
		case c == '"':
			return string(s.scratch), nil
		case c == '\\':
			if err := s.decodeEscape(); err != nil {
				return "", err
			}
		case c < 0x20:
			return "", s.syntaxf("invalid control character in string")
		default:
			s.scratch = append(s.scratch, c)
		}
	}
}

// skipString validates and discards a string without allocating it.
func (s *timelineScanner) skipString() error {
	if _, ok := s.peekNonSpace(); !ok {
		return s.unexpectedEOF()
	}
	if s.buf[s.pos] == 'n' {
		return s.consumeLiteral("null")
	}
	if s.buf[s.pos] != '"' {
		return s.syntaxf("expected string, found %q", s.buf[s.pos])
	}
	s.pos++
	return s.skipStringBody()
}

// skipStringBody discards the remainder of a string whose opening quote has
// already been consumed.
func (s *timelineScanner) skipStringBody() error {
	// Fast path: scan within the buffer for the closing quote and check for
	// escapes, both with SIMD-backed byte searches.
	for {
		if s.pos >= s.n {
			if !s.readMore() {
				return s.unexpectedEOF()
			}
		}
		rest := s.buf[s.pos:s.n]
		index := bytes.IndexByte(rest, '"')
		if index < 0 {
			if bytes.IndexByte(rest, '\\') >= 0 {
				return s.skipStringSlow()
			}
			s.pos = s.n
			continue
		}
		end := s.pos + index
		if bytes.IndexByte(s.buf[s.pos:end], '\\') < 0 {
			s.pos = end + 1
			return nil
		}
		return s.skipStringSlow()
	}
}

// skipStringSlow discards a string that contains escapes or spans a buffer
// boundary, validating control characters as it goes.
func (s *timelineScanner) skipStringSlow() error {
	// s.pos points just past the opening quote (or the start of unvalidated
	// content).
	for {
		if s.pos >= s.n {
			if !s.readMore() {
				return s.unexpectedEOF()
			}
		}
		ch := s.buf[s.pos]
		s.pos++
		switch {
		case ch == '"':
			return nil
		case ch == '\\':
			if s.pos >= s.n {
				if !s.readMore() {
					return s.unexpectedEOF()
				}
			}
			s.pos++ // skip the escaped character
		case ch < 0x20:
			return s.syntaxf("invalid control character in string")
		}
	}
}

func (s *timelineScanner) nextByte() (byte, bool) {
	if s.pos >= s.n {
		if !s.readMore() {
			return 0, false
		}
	}
	c := s.buf[s.pos]
	s.pos++
	return c, true
}

func (s *timelineScanner) decodeEscape() error {
	c, ok := s.nextByte()
	if !ok {
		return s.unexpectedEOF()
	}
	switch c {
	case '"', '\\', '/':
		s.scratch = append(s.scratch, c)
	case 'b':
		s.scratch = append(s.scratch, '\b')
	case 'f':
		s.scratch = append(s.scratch, '\f')
	case 'n':
		s.scratch = append(s.scratch, '\n')
	case 'r':
		s.scratch = append(s.scratch, '\r')
	case 't':
		s.scratch = append(s.scratch, '\t')
	case 'u':
		r, err := s.decodeHexRune()
		if err != nil {
			return err
		}
		if utf16.IsSurrogate(r) {
			// Expect a low surrogate escape immediately after a high one.
			next, ok := s.nextByte()
			if !ok {
				return s.unexpectedEOF()
			}
			if next != '\\' {
				return s.syntaxf("unpaired surrogate escape")
			}
			next, ok = s.nextByte()
			if !ok {
				return s.unexpectedEOF()
			}
			if next != 'u' {
				return s.syntaxf("unpaired surrogate escape")
			}
			low, err := s.decodeHexRune()
			if err != nil {
				return err
			}
			combined := utf16.DecodeRune(r, low)
			if combined == utf8.RuneError {
				return s.syntaxf("invalid surrogate pair")
			}
			s.scratch = utf8.AppendRune(s.scratch, combined)
			return nil
		}
		s.scratch = utf8.AppendRune(s.scratch, r)
	default:
		return s.syntaxf("invalid escape sequence \\%c", c)
	}
	return nil
}

func (s *timelineScanner) decodeHexRune() (rune, error) {
	var value rune
	for i := 0; i < 4; i++ {
		c, ok := s.nextByte()
		if !ok {
			return 0, s.unexpectedEOF()
		}
		digit, ok := hexDigit(c)
		if !ok {
			return 0, s.syntaxf("invalid \\u escape digit %q", c)
		}
		value = value<<4 | rune(digit)
	}
	return value, nil
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// numberToken returns the raw bytes of the next numeric token, located either
// in the current buffer (no copy) or copied into scratch when it spans reads.
func (s *timelineScanner) numberToken() ([]byte, error) {
	if _, ok := s.peekNonSpace(); !ok {
		return nil, s.unexpectedEOF()
	}

	start := s.pos
	for s.pos < s.n && isNumberByte(s.buf[s.pos]) {
		s.pos++
	}
	if s.pos < s.n {
		if s.pos == start {
			return nil, s.syntaxf("expected number, found %q", s.buf[s.pos])
		}
		return s.buf[start:s.pos], nil
	}

	// Either the number ends exactly at the buffer end (common) or it
	// continues into the next read. Collect into scratch to be safe.
	s.scratch = append(s.scratch[:0], s.buf[start:s.pos]...)
	for {
		if !s.readMore() {
			break
		}
		consumed := 0
		for consumed < s.n && isNumberByte(s.buf[consumed]) {
			consumed++
		}
		s.scratch = append(s.scratch, s.buf[:consumed]...)
		s.pos = consumed
		if consumed < s.n {
			break
		}
	}
	if len(s.scratch) == 0 {
		return nil, s.syntaxf("expected number")
	}
	return s.scratch, nil
}

func isNumberByte(c byte) bool {
	return (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

func (s *timelineScanner) decodeInt64() (int64, error) {
	token, err := s.numberToken()
	if err != nil {
		return 0, err
	}
	if value, ok := parseDecimalInt64(token); ok {
		return value, nil
	}
	value, err := strconv.ParseInt(bytesAsString(token), 10, 64)
	if err == nil {
		return value, nil
	}
	asFloat, floatErr := strconv.ParseFloat(bytesAsString(token), 64)
	if floatErr != nil {
		return 0, s.syntaxf("invalid integer %q", token)
	}
	return int64(asFloat), nil
}

func (s *timelineScanner) decodeUint64() (uint64, error) {
	token, err := s.numberToken()
	if err != nil {
		return 0, err
	}
	if value, ok := parseDecimalUint64(token); ok {
		return value, nil
	}
	value, err := strconv.ParseUint(bytesAsString(token), 10, 64)
	if err == nil {
		return value, nil
	}
	asFloat, floatErr := strconv.ParseFloat(bytesAsString(token), 64)
	if floatErr != nil || asFloat < 0 {
		return 0, s.syntaxf("invalid unsigned integer %q", token)
	}
	return uint64(asFloat), nil
}

// parseDecimalInt64 parses a plain base-10 integer without allocating. It
// reports false for anything that needs the slower general parser (signs in
// unusual positions, exponents, overflow).
func parseDecimalInt64(raw []byte) (int64, bool) {
	if len(raw) == 0 || len(raw) > 18 {
		return 0, false
	}
	negative := false
	index := 0
	if raw[0] == '-' {
		negative = true
		index = 1
		if len(raw) == 1 {
			return 0, false
		}
	}
	var value int64
	for ; index < len(raw); index++ {
		c := raw[index]
		if c < '0' || c > '9' {
			return 0, false
		}
		value = value*10 + int64(c-'0')
	}
	if negative {
		value = -value
	}
	return value, true
}

// parseDecimalUint64 parses a plain base-10 unsigned integer without
// allocating.
func parseDecimalUint64(raw []byte) (uint64, bool) {
	if len(raw) == 0 || len(raw) > 19 {
		return 0, false
	}
	var value uint64
	for index := 0; index < len(raw); index++ {
		c := raw[index]
		if c < '0' || c > '9' {
			return 0, false
		}
		value = value*10 + uint64(c-'0')
	}
	return value, true
}

func (s *timelineScanner) consumeLiteral(literal string) error {
	index := 0
	for index < len(literal) {
		c, ok := s.nextByte()
		if !ok {
			return s.unexpectedEOF()
		}
		if c != literal[index] {
			return s.syntaxf("expected %q", literal)
		}
		index++
	}
	return nil
}

// skipValue discards one JSON value, descending into containers. It is used
// for unknown object members so newer timeline files stay readable.
func (s *timelineScanner) skipValue(depth int) error {
	if depth > 64 {
		return s.syntaxf("nesting too deep")
	}
	c, ok := s.peekNonSpace()
	if !ok {
		return s.unexpectedEOF()
	}

	switch c {
	case '"':
		return s.skipString()
	case '{':
		s.pos++
		empty := true
		for {
			c, ok := s.peekNonSpace()
			if !ok {
				return s.unexpectedEOF()
			}
			if c == '}' {
				s.pos++
				return nil
			}
			if !empty {
				if c != ',' {
					return s.syntaxf("expected ',' or '}'")
				}
				s.pos++
				if c, ok = s.peekNonSpace(); !ok {
					return s.unexpectedEOF()
				}
				if c == '}' {
					s.pos++
					return nil
				}
			}
			empty = false
			if err := s.skipString(); err != nil {
				return err
			}
			if err := s.consumeColon(); err != nil {
				return err
			}
			if err := s.skipValue(depth + 1); err != nil {
				return err
			}
		}
	case '[':
		s.pos++
		empty := true
		for {
			c, ok := s.peekNonSpace()
			if !ok {
				return s.unexpectedEOF()
			}
			if c == ']' {
				s.pos++
				return nil
			}
			if !empty {
				if c != ',' {
					return s.syntaxf("expected ',' or ']'")
				}
				s.pos++
				if c, ok = s.peekNonSpace(); !ok {
					return s.unexpectedEOF()
				}
				if c == ']' {
					s.pos++
					return nil
				}
			}
			empty = false
			if err := s.skipValue(depth + 1); err != nil {
				return err
			}
		}
	default:
		// Scalar literal (number, true, false, null).
		for {
			if s.pos >= s.n && !s.readMore() {
				return nil
			}
			c := s.buf[s.pos]
			if isJSONSpace(c) || c == ',' || c == '}' || c == ']' {
				return nil
			}
			s.pos++
		}
	}
}

// parseTimelineTime parses the RFC 3339 timestamps used in timelines.
func parseTimelineTime(raw string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, raw)
}

func bytesAsString(raw []byte) string {
	// strconv accepts a string; converting a byte slice allocates. Number
	// tokens are short, so the allocation is small and the compiler keeps it
	// on the stack for the ParseXxx call in practice.
	return string(raw)
}

// encodeTimeline writes a timeline in the same layout as
// json.MarshalIndent(timeline, "", "  ") followed by a newline.
func encodeTimeline(w io.Writer, timeline Timeline) error {
	buffered := &timelineWriter{w: w, buf: make([]byte, 0, timelineReadBufferSize)}

	buffered.writeString("{\n  \"snapshots\": ")
	if len(timeline.Snapshots) == 0 {
		buffered.writeString("[]\n}\n")
		return buffered.flush()
	}
	buffered.writeString("[\n")

	var numberScratch [32]byte
	for i, snapshot := range timeline.Snapshots {
		buffered.writeString("    {\n      \"timestamp\": ")
		buffered.writeString(encodeJSONString(snapshot.Timestamp.Format(time.RFC3339Nano)))
		buffered.writeString(",\n      \"channels\": ")
		if len(snapshot.Channels) == 0 {
			buffered.writeString("[]")
		} else {
			buffered.writeString("[\n")
			for j, channel := range snapshot.Channels {
				buffered.writeString("        {\n")
				buffered.writeString("          \"chan_id\": ")
				buffered.write(strconv.AppendUint(numberScratch[:0], channel.ChanID, 10))
				buffered.writeString(",\n          \"remote_pubkey\": ")
				buffered.writeString(encodeJSONString(channel.RemotePubkey))
				buffered.writeString(",\n          \"capacity_sat\": ")
				buffered.write(strconv.AppendInt(numberScratch[:0], channel.CapacitySat, 10))
				buffered.writeString(",\n          \"local_balance_sat\": ")
				buffered.write(strconv.AppendInt(numberScratch[:0], channel.LocalBalanceSat, 10))
				buffered.writeString(",\n          \"remote_balance_sat\": ")
				buffered.write(strconv.AppendInt(numberScratch[:0], channel.RemoteBalanceSat, 10))
				buffered.writeString(",\n          \"pending_htlc_count\": ")
				buffered.write(strconv.AppendInt(numberScratch[:0], int64(channel.PendingHTLCCount), 10))
				buffered.writeString(",\n          \"pending_htlc_value_sat\": ")
				buffered.write(strconv.AppendInt(numberScratch[:0], channel.PendingHTLCValueSat, 10))
				buffered.writeString(",\n          \"remote_max_htlcs\": ")
				buffered.write(strconv.AppendUint(numberScratch[:0], uint64(channel.RemoteMaxHTLCs), 10))
				buffered.writeString("\n        }")
				if j < len(snapshot.Channels)-1 {
					buffered.writeByte(',')
				}
				buffered.writeByte('\n')
			}
			buffered.writeString("      ]")
		}
		buffered.writeString("\n    }")
		if i < len(timeline.Snapshots)-1 {
			buffered.writeByte(',')
		}
		buffered.writeByte('\n')
	}
	buffered.writeString("  ]\n}\n")
	return buffered.flush()
}

// timelineWriter batches writes into a fixed buffer.
type timelineWriter struct {
	w   io.Writer
	buf []byte
	err error
}

func (t *timelineWriter) writeString(value string) {
	if t.err != nil {
		return
	}
	t.buf = append(t.buf, value...)
	if len(t.buf) >= timelineReadBufferSize {
		t.stage()
	}
}

func (t *timelineWriter) write(raw []byte) {
	if t.err != nil {
		return
	}
	t.buf = append(t.buf, raw...)
	if len(t.buf) >= timelineReadBufferSize {
		t.stage()
	}
}

func (t *timelineWriter) writeByte(value byte) {
	if t.err != nil {
		return
	}
	t.buf = append(t.buf, value)
	if len(t.buf) >= timelineReadBufferSize {
		t.stage()
	}
}

func (t *timelineWriter) stage() {
	if t.err != nil || len(t.buf) == 0 {
		return
	}
	if _, err := t.w.Write(t.buf); err != nil {
		t.err = err
	}
	t.buf = t.buf[:0]
}

func (t *timelineWriter) flush() error {
	t.stage()
	return t.err
}

func encodeJSONString(value string) string {
	needsEscape := false
	for i := 0; i < len(value); i++ {
		if jsonEscapeNeeded(value[i]) {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return `"` + value + `"`
	}

	buf := make([]byte, 0, len(value)+8)
	buf = append(buf, '"')
	for i := 0; i < len(value); {
		c := value[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				buf = append(buf, '\\', '"')
			case '\\':
				buf = append(buf, '\\', '\\')
			case '\n':
				buf = append(buf, '\\', 'n')
			case '\r':
				buf = append(buf, '\\', 'r')
			case '\t':
				buf = append(buf, '\\', 't')
			default:
				if c < 0x20 {
					buf = append(buf, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
				} else {
					buf = append(buf, c)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(value[i:])
		if r == utf8.RuneError && size == 1 {
			buf = append(buf, "�"...)
			i++
			continue
		}
		buf = append(buf, value[i:i+size]...)
		i += size
	}
	buf = append(buf, '"')
	return string(buf)
}

const hexDigits = "0123456789abcdef"

func jsonEscapeNeeded(c byte) bool {
	return c == '"' || c == '\\' || c < 0x20
}
