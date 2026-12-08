package config_test

import (
	"testing"

	"github.com/greatliontech/git-go/config"
)

func BenchmarkParseConfigINI(b *testing.B) {
	raw, origin := buildBenchConfigINI()

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		src, err := config.Parse(raw, origin)
		if err != nil {
			b.Fatalf("Parse: %v", err)
		}
		if len(src.Entries) == 0 {
			b.Fatal("Parse returned 0 entries")
		}
	}
}
