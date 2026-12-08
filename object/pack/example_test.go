package pack_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

type examplePackSource struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (s *examplePackSource) Format() object.Format { return s.format }

func (s *examplePackSource) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func ExampleOpenIndexedPack() {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("packed hello\n"))
	if err != nil {
		panic(err)
	}
	src := &examplePackSource{
		format: object.SHA1,
		objs:   map[object.ID]object.Object{blob.ID(): blob},
	}

	written, err := pack.Write(ctx, src, []object.ID{blob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		panic(err)
	}
	we := written.Entries[0]
	rawIdx, err := pack.EncodeIndexV2(object.SHA1, []pack.IndexEntry{
		{ID: we.ID, Offset: we.Offset, CRC32: we.CRC32, HasCRC32: true},
	}, written.PackChecksum)
	if err != nil {
		panic(err)
	}
	idx, err := pack.OpenIndexView(object.SHA1, rawIdx)
	if err != nil {
		panic(err)
	}
	indexed, err := pack.OpenIndexedPack(bytes.NewReader(written.PackBytes), int64(len(written.PackBytes)), idx, pack.DefaultIndexedPackOptions())
	if err != nil {
		panic(err)
	}
	defer func() { _ = indexed.Close() }()

	loaded, err := indexed.Object(ctx, blob.ID())
	if err != nil {
		panic(err)
	}
	data, _ := object.ReadAll(ctx, loaded)
	fmt.Printf("entries=%d kind=%s data=%q\n", idx.Count(), loaded.Kind(), string(data))
	// Output:
	// entries=1 kind=blob data="packed hello\n"
}
