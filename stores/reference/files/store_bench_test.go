package reffiles_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/files"
)

var (
	benchFilesRefValueSink reference.Value
	benchFilesRefCountSink int
)

func buildBenchFilesRefStore(b *testing.B, packedCount, looseCount int) (*reffiles.Store, []reference.Name, []reference.Name) {
	b.Helper()
	ctx := context.Background()
	store, err := reffiles.Open(ctx, b.TempDir(), object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		b.Fatal(err)
	}

	packedNames := make([]reference.Name, 0, packedCount)
	packedUpdates := make([]reference.Update, 0, packedCount)
	for i := range packedCount {
		n := reference.MustNewName(fmt.Sprintf("refs/heads/team_%02d/branch_%04d", i/50, i))
		packedNames = append(packedNames, n)
		packedUpdates = append(packedUpdates, reference.Update{
			Name: n,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(oid(b, object.SHA1, 'a'+byte(i%6))),
		})
	}
	if len(packedUpdates) > 0 {
		if _, err := store.Update(ctx, reference.Batch{Updates: packedUpdates}); err != nil {
			b.Fatal(err)
		}
		packOpts := reffiles.DefaultPackOptions()
		packOpts.Prune = true
		if _, err := store.PackRefs(ctx, packOpts); err != nil {
			b.Fatal(err)
		}
	}

	looseNames := make([]reference.Name, 0, looseCount)
	looseUpdates := make([]reference.Update, 0, looseCount)
	for i := packedCount; i < packedCount+looseCount; i++ {
		n := reference.MustNewName(fmt.Sprintf("refs/heads/team_%02d/branch_%04d", i/50, i))
		looseNames = append(looseNames, n)
		looseUpdates = append(looseUpdates, reference.Update{
			Name: n,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(oid(b, object.SHA1, '1'+byte(i%6))),
		})
	}
	if len(looseUpdates) > 0 {
		if _, err := store.Update(ctx, reference.Batch{Updates: looseUpdates}); err != nil {
			b.Fatal(err)
		}
	}
	return store, packedNames, looseNames
}

func BenchmarkFilesStoreLookupPacked(b *testing.B) {
	ctx := context.Background()
	store, packedNames, _ := buildBenchFilesRefStore(b, 950, 50)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		val, err := store.Lookup(ctx, packedNames[i%len(packedNames)])
		if err != nil || !val.TargetID().IsSet() {
			b.Fatalf("Lookup(packed): %v", err)
		}
		benchFilesRefValueSink = val
	}
}

func BenchmarkFilesStoreLookupLoose(b *testing.B) {
	ctx := context.Background()
	store, _, looseNames := buildBenchFilesRefStore(b, 950, 50)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		val, err := store.Lookup(ctx, looseNames[i%len(looseNames)])
		if err != nil || !val.TargetID().IsSet() {
			b.Fatalf("Lookup(loose): %v", err)
		}
		benchFilesRefValueSink = val
	}
}

func BenchmarkFilesStoreScanPackedAndLoose(b *testing.B) {
	ctx := context.Background()
	store, _, _ := buildBenchFilesRefStore(b, 950, 50)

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
		benchFilesRefCountSink = seen
	}
}
