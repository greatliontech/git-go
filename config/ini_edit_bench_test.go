package config_test

import (
	"testing"

	"github.com/greatliontech/git-go/config"
)

func BenchmarkEditConfigINI(b *testing.B) {
	raw, origin := buildBenchConfigINI()
	key, err := config.NewKey("remote", "origin-20", "url")
	if err != nil {
		b.Fatal(err)
	}
	op := config.EditOp{
		Kind:  config.EditSet,
		Key:   key,
		Value: "https://example.com/org/updated-20.git",
	}

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		edited, err := config.EditBytes(raw, origin, op)
		if err != nil {
			b.Fatalf("EditBytes: %v", err)
		}
		if len(edited) == 0 {
			b.Fatal("EditBytes returned empty output")
		}
	}
}
