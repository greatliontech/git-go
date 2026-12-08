package objmidx_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/midx"
)

func ExampleOpen() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "objmidx-example-*")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	mem, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		panic(err)
	}
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("midx payload\n"))
	if err != nil {
		panic(err)
	}
	if err := mem.Persist(ctx, blob); err != nil {
		panic(err)
	}

	wRes, err := pack.Write(ctx, mem, []object.ID{blob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		panic(err)
	}
	idxEntries := []pack.IndexEntry{{
		ID:       wRes.Entries[0].ID,
		Offset:   wRes.Entries[0].Offset,
		CRC32:    wRes.Entries[0].CRC32,
		HasCRC32: true,
	}}
	idxBytes, err := pack.EncodeIndexV2(object.SHA1, idxEntries, wRes.PackChecksum)
	if err != nil {
		panic(err)
	}
	stem := "pack-" + wRes.PackChecksum.String()
	if err := os.WriteFile(filepath.Join(dir, stem+".pack"), wRes.PackBytes, 0o644); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stem+".idx"), idxBytes, 0o644); err != nil {
		panic(err)
	}

	store, err := objmidx.Open(ctx, dir, object.SHA1, nil, objmidx.DefaultOptions())
	if err != nil {
		panic(err)
	}
	res, err := store.WriteCandidates(ctx, []midx.PackCandidate{{
		IdxName: stem + ".idx",
		Entries: idxEntries,
	}}, midx.CandidateWriteOptions{}, 2, 8)
	if err != nil {
		panic(err)
	}
	report, err := store.VerifyPhysical(ctx)
	if err != nil {
		panic(err)
	}
	uncov, err := store.MeasureUncoveredDir(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Printf("objects=%d findings=%d uncovered=%d\n", res.ObjectCount, len(report.Findings), uncov.Count)
	// Output:
	// objects=1 findings=0 uncovered=0
}
