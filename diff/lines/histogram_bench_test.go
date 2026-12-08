package lines_test

import (
	"context"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
)

var benchHistogramResultSink lines.Result

func BenchmarkCompareHistogram(b *testing.B) {
	ctx := context.Background()
	oldBytes, newBytes := buildDiffBenchInputs()
	opts := lines.DefaultOptions()
	opts.Algorithm = lines.Histogram()

	b.SetBytes(int64(len(oldBytes) + len(newBytes)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := lines.CompareBytes(ctx, oldBytes, newBytes, opts)
		if err != nil {
			b.Fatalf("CompareBytes(Histogram): %v", err)
		}
		if len(res.Hunks) == 0 {
			b.Fatal("CompareBytes(Histogram): 0 hunks")
		}
		benchHistogramResultSink = res
	}
}
