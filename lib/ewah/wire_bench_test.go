package ewah_test

import (
	"testing"

	"github.com/greatliontech/git-go/lib/ewah"
)

var (
	benchEWAHEncodedSink []byte
	benchEWAHDecodedSink *ewah.Bitmap
)

func buildBenchSparseBitmap(b *testing.B, bitCount uint32, stride uint64) *ewah.Bitmap {
	b.Helper()
	bm := ewah.New()
	for pos := uint64(0); pos < uint64(bitCount); pos += stride {
		if err := bm.Set(pos); err != nil {
			b.Fatalf("Set(%d): %v", pos, err)
		}
	}
	bm.SetBitSize(bitCount)
	return bm
}

func buildBenchDenseBitmap(b *testing.B, bitCount uint32) *ewah.Bitmap {
	b.Helper()
	wordCount := (int(bitCount) + ewah.BitsInWord - 1) / ewah.BitsInWord
	words := make([]uint64, wordCount)
	for i := range words {
		switch i % 4 {
		case 0:
			words[i] = ^uint64(0)
		case 1:
			words[i] = 0x5555555555555555 ^ uint64(i*1315423911)
		case 2:
			words[i] = ^uint64(0)
		default:
			words[i] = 0xaaaaaaaaaaaaaaaa ^ uint64(i*2654435761)
		}
	}
	return ewah.FromWords(words, bitCount)
}

func BenchmarkEncode10kSparse(b *testing.B) {
	bm := buildBenchSparseBitmap(b, 10_000, 97)
	raw := bm.Encode()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchEWAHEncodedSink = bm.Encode()
	}
}

func BenchmarkEncode10kDense(b *testing.B) {
	bm := buildBenchDenseBitmap(b, 10_000)
	raw := bm.Encode()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchEWAHEncodedSink = bm.Encode()
	}
}

func BenchmarkDecode10kSparse(b *testing.B) {
	raw := buildBenchSparseBitmap(b, 10_000, 97).Encode()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dec, n, err := ewah.Decode(raw)
		if err != nil || n != len(raw) {
			b.Fatalf("Decode: n=%d err=%v", n, err)
		}
		benchEWAHDecodedSink = dec
	}
}

func BenchmarkDecode10kDense(b *testing.B) {
	raw := buildBenchDenseBitmap(b, 10_000).Encode()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		dec, n, err := ewah.Decode(raw)
		if err != nil || n != len(raw) {
			b.Fatalf("Decode: n=%d err=%v", n, err)
		}
		benchEWAHDecodedSink = dec
	}
}
