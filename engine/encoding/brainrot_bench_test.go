package encoding

import "testing"

var brainrotBenchSizes = []struct {
	name string
	size int
}{
	{name: "1KiB", size: 1 << 10},
	{name: "64KiB", size: 64 << 10},
	{name: "1MiB", size: 1 << 20},
}

func brainrotBenchPayload(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i*37 + i>>3) & 0xff)
	}
	return data
}

func BenchmarkBrainrotEncode(b *testing.B) {
	for _, tc := range brainrotBenchSizes {
		b.Run(tc.name, func(b *testing.B) {
			data := brainrotBenchPayload(tc.size)
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				encoded := Encode(data)
				if len(encoded) == 0 {
					b.Fatal("Encode returned empty output")
				}
			}
		})
	}
}

func BenchmarkBrainrotDecode(b *testing.B) {
	for _, tc := range brainrotBenchSizes {
		b.Run(tc.name, func(b *testing.B) {
			data := brainrotBenchPayload(tc.size)
			encoded := Encode(data)
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				decoded, err := Decode(encoded)
				if err != nil {
					b.Fatal(err)
				}
				if len(decoded) != len(data) {
					b.Fatalf("Decode returned %d bytes, want %d", len(decoded), len(data))
				}
			}
		})
	}
}
