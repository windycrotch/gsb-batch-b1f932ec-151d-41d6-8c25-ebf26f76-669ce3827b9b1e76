package encoding

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// oracleEncode and oracleDecode are verbatim copies of the original
// Brainrot implementation, kept as a differential oracle. The optimized
// implementation in brainrot.go must match them exactly: same outputs,
// same error values, same acceptance behaviour.

func oracleEncode(data []byte) string {
	tokens := make([]string, 0, len(data)*2)
	for _, b := range data {
		tokens = append(tokens, words[b>>4], words[b&15])
	}
	return strings.Join(tokens, " ")
}

func oracleDecode(text string) ([]byte, error) {
	tokens := strings.Fields(text)
	if len(tokens)%2 != 0 {
		return nil, fmt.Errorf("brainrot: expected pairs of words")
	}
	lookup := make(map[string]byte, len(words))
	for i, word := range words {
		lookup[word] = byte(i)
	}
	data := make([]byte, len(tokens)/2)
	for i := 0; i < len(tokens); i += 2 {
		hi, ok := lookup[tokens[i]]
		if !ok {
			return nil, fmt.Errorf("brainrot: invalid word at token %d", i)
		}
		lo, ok := lookup[tokens[i+1]]
		if !ok {
			return nil, fmt.Errorf("brainrot: invalid word at token %d", i+1)
		}
		data[i/2] = hi<<4 | lo
	}
	return data, nil
}

func assertDecodeMatches(t *testing.T, text string) {
	t.Helper()
	gotData, gotErr := Decode(text)
	wantData, wantErr := oracleDecode(text)
	if (gotErr == nil) != (wantErr == nil) {
		t.Fatalf("Decode(%q): err = %v, oracle err = %v", text, gotErr, wantErr)
	}
	if gotErr != nil && gotErr.Error() != wantErr.Error() {
		t.Fatalf("Decode(%q): err = %q, oracle err = %q", text, gotErr, wantErr)
	}
	if gotErr == nil && !bytes.Equal(gotData, wantData) {
		t.Fatalf("Decode(%q): data = %v, oracle data = %v", text, gotData, wantData)
	}
	if gotErr == nil && (gotData == nil) != (wantData == nil) {
		t.Fatalf("Decode(%q): data nil = %v, oracle nil = %v", text, gotData == nil, wantData == nil)
	}
}

func TestDifferentialEncodeRandomPayloads(t *testing.T) {
	rng := rand.New(rand.NewSource(20261202))
	sizes := []int{0, 1, 2, 3, 15, 16, 17, 100, 255, 256, 257, 1024, 4097, 65536}
	for _, size := range sizes {
		for trial := 0; trial < 4; trial++ {
			data := make([]byte, size)
			rng.Read(data)
			if got, want := Encode(data), oracleEncode(data); got != want {
				t.Fatalf("Encode(%d bytes, trial %d): output differs from oracle", size, trial)
			}
			assertDecodeMatches(t, Encode(data))
		}
	}
	// Random sizes as well as fixed ones.
	for trial := 0; trial < 64; trial++ {
		data := make([]byte, rng.Intn(2048))
		rng.Read(data)
		if got, want := Encode(data), oracleEncode(data); got != want {
			t.Fatalf("Encode(random %d bytes): output differs from oracle", len(data))
		}
	}
}

func TestDifferentialEverySingleByte(t *testing.T) {
	for v := 0; v < 256; v++ {
		data := []byte{byte(v)}
		if got, want := Encode(data), oracleEncode(data); got != want {
			t.Fatalf("Encode([%d]) = %q, oracle %q", v, got, want)
		}
		assertDecodeMatches(t, Encode(data))
	}
}

func TestDifferentialDecodeMalformed(t *testing.T) {
	cases := []string{
		"",
		" ",
		"   \t\n\r\v\f ",
		"rizz",
		"nope",
		"nope nope nope",
		"rizz nope",
		"nope rizz",
		"rizz skibidi gyatt",
		"rizz skibidi nope yeet",
		"rizz skibidi yeet nope",
		"rizz skibidi yeet sus extra",
		"  rizz   skibidi  ",
		"\trizz\nskibidi\r\n",
		"rizz\u00a0skibidi",   // non-breaking space separator
		"rizz\u2003skibidi",   // em space separator
		"rizz\u0085skibidi",   // next line separator
		"rizz\u3000skibidi",   // ideographic space separator
		"RIZZ skibidi",        // vocabulary is case sensitive
		"rizz SKIBIDI",
		"rizz skibidi ",       // trailing space
		" rizz skibidi",       // leading space
		"rizz  skibidi",       // double space
		"rizz\xff skibidi",    // invalid UTF-8 inside a token
		"\xff\xfe rizz",       // invalid UTF-8 token
		"rizz skibidi\xc2",    // truncated UTF-8 at end of token
		"bet bet bet bet bet", // odd count of valid words
		"bet bet bet bet",     // even count of valid words
	}
	for _, text := range cases {
		assertDecodeMatches(t, text)
	}
}

func TestDifferentialDecodeRandomText(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	fragments := []string{
		"rizz", "skibidi", "gyatt", "sigma", "ohio", "aura", "delulu",
		"bussin", "yeet", "sus", "based", "slay", "drip", "mewing",
		"goated", "bet", "nope", "RIZZ", "riz", "skib", "", "x",
	}
	separators := []string{" ", "  ", "\t", "\n", "\r\n", "\u00a0", "\u2003", " \t "}
	for trial := 0; trial < 512; trial++ {
		var sb strings.Builder
		n := rng.Intn(12)
		for i := 0; i < n; i++ {
			if i > 0 || rng.Intn(4) == 0 {
				sb.WriteString(separators[rng.Intn(len(separators))])
			}
			sb.WriteString(fragments[rng.Intn(len(fragments))])
		}
		if rng.Intn(4) == 0 {
			sb.WriteString(separators[rng.Intn(len(separators))])
		}
		assertDecodeMatches(t, sb.String())
	}
}
