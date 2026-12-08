package refreftable_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	refreftable "github.com/greatliontech/git-go/stores/reference/reftable"
)

var (
	benchReftableValueSink   reference.Value
	benchReftableCountSink   int
	benchReftableCompactSink reftable.CompactResult
)

func makeBenchRefID(index int) object.ID {
	var raw [20]byte
	binary.BigEndian.PutUint64(raw[0:8], uint64(index+1)*0x9e3779b97f4a7c15)
	binary.BigEndian.PutUint64(raw[8:16], uint64(index+1)*0xbf58476d1ce4e5b9)
	id, err := object.IDFromRawBytes(object.SHA1, raw[:])
	if err != nil {
		panic(err)
	}
	return id
}

func buildBenchReftableStore1000Refs(b *testing.B, stackDir string, numTables int) (*refreftable.Store, []reference.Name) {
	b.Helper()
	ctx := context.Background()
	opts := refreftable.DefaultOptions()
	if numTables > 1 {
		opts.CompactionFactor = 0
	}
	store, err := refreftable.Open(ctx, stackDir, object.SHA1, opts)
	if err != nil {
		b.Fatalf("refreftable.Open: %v", err)
	}

	names := make([]reference.Name, 1000)
	perTable := 1000 / numTables
	for tIdx := range numTables {
		start := tIdx * perTable
		end := start + perTable
		if tIdx == numTables-1 {
			end = 1000
		}
		updates := make([]reference.Update, 0, end-start)
		for i := start; i < end; i++ {
			name := reference.MustNewName(fmt.Sprintf("refs/heads/branch_%04d", i))
			names[i] = name
			updates = append(updates, reference.Update{
				Name: name,
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(makeBenchRefID(i)),
			})
		}
		if _, err := store.Update(ctx, reference.Batch{Updates: updates}); err != nil {
			_ = store.Close()
			b.Fatalf("store.Update: %v", err)
		}
	}
	return store, names
}

func BenchmarkStoreLookup1000Refs(b *testing.B) {
	ctx := context.Background()
	store, names := buildBenchReftableStore1000Refs(b, b.TempDir(), 4)
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		val, err := store.Lookup(ctx, names[i%len(names)])
		if err != nil {
			b.Fatalf("Lookup: %v", err)
		}
		benchReftableValueSink = val
	}
}

func BenchmarkStoreEach1000Refs(b *testing.B) {
	ctx := context.Background()
	store, _ := buildBenchReftableStore1000Refs(b, b.TempDir(), 4)
	defer func() {
		if err := store.Close(); err != nil {
			b.Fatalf("Close: %v", err)
		}
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		count := 0
		err := store.Each(ctx, "", func(reference.Ref) error {
			count++
			return nil
		})
		if err != nil || count != 1000 {
			b.Fatalf("Each: count=%d err=%v", count, err)
		}
		benchReftableCountSink = count
	}
}

type cachedStackFile struct {
	name string
	data []byte
}

func BenchmarkStoreOpenAndCompact1000Refs8Tables(b *testing.B) {
	ctx := context.Background()
	templateDir := filepath.Join(b.TempDir(), "template")
	if err := os.MkdirAll(templateDir, 0o755); err != nil {
		b.Fatalf("MkdirAll(template): %v", err)
	}
	tmplStore, _ := buildBenchReftableStore1000Refs(b, templateDir, 8)
	if err := tmplStore.Close(); err != nil {
		b.Fatalf("Close(template): %v", err)
	}

	dirEntries, err := os.ReadDir(templateDir)
	if err != nil {
		b.Fatalf("ReadDir(template): %v", err)
	}
	templateFiles := make([]cachedStackFile, 0, len(dirEntries))
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(templateDir, de.Name()))
		if rErr != nil {
			b.Fatalf("ReadFile(%s): %v", de.Name(), rErr)
		}
		templateFiles = append(templateFiles, cachedStackFile{name: de.Name(), data: raw})
	}

	runsRoot := filepath.Join(b.TempDir(), "runs")
	stackDirs := make([]string, b.N)
	for i := range b.N {
		dir := filepath.Join(runsRoot, strconv.Itoa(i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("MkdirAll: %v", err)
		}
		for _, tf := range templateFiles {
			if err := os.WriteFile(filepath.Join(dir, tf.name), tf.data, 0o644); err != nil {
				b.Fatalf("WriteFile(%s): %v", tf.name, err)
			}
		}
		stackDirs[i] = dir
	}

	cOpts := reftable.DefaultCompactOptions()
	openOpts := refreftable.DefaultOptions()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		st, err := refreftable.Open(ctx, stackDirs[i], object.SHA1, openOpts)
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		res, compErr := st.Compact(ctx, cOpts)
		closeErr := st.Close()
		if compErr != nil || closeErr != nil {
			b.Fatalf("Compact=%v Close=%v", compErr, closeErr)
		}
		benchReftableCompactSink = res
	}
}
