package reftable

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

var (
	benchStackValueSink reference.Value
	benchStackCountSink int
)

func buildBenchReftableStack(b *testing.B, refCount int) (*StackStore, []reference.Name) {
	b.Helper()
	ctx := context.Background()
	host := newMemStackHost("/mem/bench")
	store, err := OpenStackStore(ctx, host, object.SHA1, DefaultStackOptions())
	if err != nil {
		b.Fatal(err)
	}

	names := make([]reference.Name, 0, refCount)
	batchSize := 250
	for start := 0; start < refCount; start += batchSize {
		end := min(start+batchSize, refCount)
		updates := make([]reference.Update, 0, end-start)
		for i := start; i < end; i++ {
			name := reference.MustNewName(fmt.Sprintf("refs/heads/team_%02d/branch_%04d", i/50, i))
			names = append(names, name)
			id := byteOID(object.SHA1, byte(1+(i%250)))
			updates = append(updates, reference.Update{
				Name: name,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(id),
			})
		}
		if _, err := store.Update(ctx, reference.Batch{Updates: updates}); err != nil {
			_ = store.Close()
			b.Fatal(err)
		}
	}
	return store, names
}

func BenchmarkStackStoreLookup(b *testing.B) {
	ctx := context.Background()
	store, names := buildBenchReftableStack(b, 1000)
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		val, err := store.Lookup(ctx, names[i%len(names)])
		if err != nil || !val.TargetID().IsSet() {
			b.Fatalf("Lookup: %v", err)
		}
		benchStackValueSink = val
	}
}

func BenchmarkStackStoreScanAll(b *testing.B) {
	ctx := context.Background()
	store, _ := buildBenchReftableStack(b, 1000)
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		seen := 0
		err := store.Each(ctx, "refs/heads/", func(reference.Ref) error {
			seen++
			return nil
		})
		if err != nil || seen != 1000 {
			b.Fatalf("Each: seen=%d err=%v", seen, err)
		}
		benchStackCountSink = seen
	}
}
