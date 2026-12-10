// Package encoding provides the version-one Brainrot wire encoding.
// Encoding is reversible presentation, not encryption.
package encoding

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Each byte becomes two words (high nibble, then low nibble).
// This vocabulary and its ordering are part of the V1 file format.
var words = [...]string{
	"rizz", "skibidi", "gyatt", "sigma",
	"ohio", "aura", "delulu", "bussin",
	"yeet", "sus", "based", "slay",
	"drip", "mewing", "goated", "bet",
}

// encodePairs holds the joined two word token for every byte value,
// high nibble first. Precomputed once at package load.
var encodePairs = buildEncodePairs()

// decodeTable maps each vocabulary word to its nibble value, grouped
// by word length so a lookup is a few short string comparisons instead
// of a hashed map access. It is built once at package load; Decode
// never rebuilds it.
var decodeTable = buildDecodeTable()

type decodeEntry struct {
	word  string
	value byte
}

func buildEncodePairs() [256]string {
	var pairs [256]string
	for b := 0; b < 256; b++ {
		pairs[b] = words[b>>4] + " " + words[b&15]
	}
	return pairs
}

func buildDecodeTable() [8][]decodeEntry {
	var table [8][]decodeEntry
	for i, word := range words {
		table[len(word)] = append(table[len(word)], decodeEntry{word, byte(i)})
	}
	return table
}

// nibbleValue returns the nibble value of a vocabulary word.
func nibbleValue(token string) (byte, bool) {
	if len(token) >= len(decodeTable) {
		return 0, false
	}
	for _, entry := range decodeTable[len(token)] {
		if token == entry.word {
			return entry.value, true
		}
	}
	return 0, false
}

func Encode(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	// Exact output size: the pair tokens plus one space between them.
	size := len(data) - 1
	for _, b := range data {
		size += len(encodePairs[b])
	}
	var sb strings.Builder
	sb.Grow(size)
	for i, b := range data {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(encodePairs[b])
	}
	return sb.String()
}

func Decode(text string) ([]byte, error) {
	// Fast path for the canonical form Encode produces: vocabulary
	// words joined by single spaces, nothing else. Any deviation bails
	// out to the general path below, which reproduces the original
	// strings.Fields behaviour exactly, so the fast path can only ever
	// turn a certain success into a success.
	if data, ok := decodeCanonical(text); ok {
		return data, nil
	}
	// Count first so the pair check fires before any word validation,
	// exactly as the original strings.Fields based implementation did.
	count := countTokens(text)
	if count%2 != 0 {
		return nil, fmt.Errorf("brainrot: expected pairs of words")
	}
	data := make([]byte, count/2)
	sc := tokenScanner{s: text}
	for i := 0; i < count; i += 2 {
		hiToken, _ := sc.next()
		hi, ok := nibbleValue(hiToken)
		if !ok {
			return nil, fmt.Errorf("brainrot: invalid word at token %d", i)
		}
		loToken, _ := sc.next()
		lo, ok := nibbleValue(loToken)
		if !ok {
			return nil, fmt.Errorf("brainrot: invalid word at token %d", i+1)
		}
		data[i/2] = hi<<4 | lo
	}
	return data, nil
}

// decodeCanonical decodes text that consists solely of vocabulary
// words separated by single spaces. It reports false on any deviation
// (other whitespace, empty or unknown tokens, a trailing separator, an
// odd token count) without judging which error applies; the general
// path in Decode makes that call.
func decodeCanonical(text string) ([]byte, bool) {
	n := len(text)
	if n == 0 {
		return nil, false
	}
	// Upper bound on the output: a token needs at least three letters
	// plus one separator, so there are at most (n+1)/4 tokens.
	out := make([]byte, 0, (n+1)/8)
	i := 0
	var hi byte
	haveHi := false
	for {
		j := i
		for j < n && text[j] != ' ' {
			j++
		}
		value, ok := nibbleValue(text[i:j])
		if !ok {
			return nil, false
		}
		if haveHi {
			out = append(out, hi<<4|value)
			haveHi = false
		} else {
			hi = value
			haveHi = true
		}
		if j >= n {
			break
		}
		i = j + 1
		if i >= n || text[i] == ' ' {
			return nil, false
		}
	}
	if haveHi {
		return nil, false
	}
	return out, true
}

// countTokens counts the whitespace separated tokens in text with the
// same splitting semantics as strings.Fields.
func countTokens(text string) int {
	sc := tokenScanner{s: text}
	n := 0
	for {
		if _, ok := sc.next(); !ok {
			return n
		}
		n++
	}
}

// asciiSpace marks the ASCII whitespace bytes, the only Unicode
// space characters below U+0080.
var asciiSpace = [256]bool{
	' ': true, '\t': true, '\n': true, '\v': true, '\f': true, '\r': true,
}

// tokenScanner splits a string into whitespace separated tokens using
// unicode.IsSpace, matching strings.Fields, without allocating a
// token slice. The ASCII fast path is inlined byte checks; non ASCII
// runes fall back to utf8 decoding. Invalid UTF-8 bytes decode to
// utf8.RuneError with width 1 and are never whitespace, exactly as
// strings.Fields treats them.
type tokenScanner struct {
	s string
	i int
}

func (sc *tokenScanner) next() (string, bool) {
	s := sc.s
	i := sc.i
	for i < len(s) {
		if c := s[i]; c < utf8.RuneSelf {
			if !asciiSpace[c] {
				break
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
	}
	if i >= len(s) {
		sc.i = i
		return "", false
	}
	start := i
	for i < len(s) {
		if c := s[i]; c < utf8.RuneSelf {
			if asciiSpace[c] {
				break
			}
			i++
		} else {
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
	}
	sc.i = i
	return s[start:i], true
}
