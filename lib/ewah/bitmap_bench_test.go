package ewah_test

import (
	"testing"

	"github.com/greatliontech/git-go/lib/ewah"
)

var (
	benchEWAHBitmapSink *ewah.Bitmap
	benchEWAHUint64Sink uint64
	benchEWAHIntSink    int
	benchEWAHBoolSink   bool
)

func BenchmarkXOR10kSparse(b *testing.B) {
	left := buildBenchSparseBitmap(b, 10_000, 53)
	right := buildBenchSparseBitmap(b, 10_000, 97)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchEWAHBitmapSink = ewah.XOR(left, right)
	}
}

func BenchmarkXOR10kDense(b *testing.B) {
	left := buildBenchDenseBitmap(b, 10_000)
	right := buildBenchSparseBitmap(b, 10_000, 19)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchEWAHBitmapSink = ewah.XOR(left, right)
	}
}

func BenchmarkEachBit10kDense(b *testing.B) {
	bm := buildBenchDenseBitmap(b, 10_000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var acc uint64
		bm.EachBit(func(pos uint64) bool {
			acc += pos
			return true
		})
		benchEWAHUint64Sink = acc
	}
}

func BenchmarkPopcount10kDense(b *testing.B) {
	bm := buildBenchDenseBitmap(b, 10_000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchEWAHIntSink = bm.Popcount()
	}
}

func BenchmarkEqual10kDense(b *testing.B) {
	left := buildBenchDenseBitmap(b, 10_000)
	right := left.Clone()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchEWAHBoolSink = left.Equal(right)
	}
}

func BenchmarkWordIterator10kDense(b *testing.B) {
	bm := buildBenchDenseBitmap(b, 10_000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		it := bm.NewWordIterator()
		var acc uint64
		for {
			w, ok := it.Next()
			if !ok {
				break
			}
			acc ^= w
		}
		benchEWAHUint64Sink = acc
	}
}
