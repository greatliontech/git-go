package translate_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
)

type singleBlobReader struct {
	blob object.Blob
}

func (r singleBlobReader) Format() object.Format { return r.blob.Format() }

func (r singleBlobReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if id == r.blob.ID() {
		return r.blob, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func ExampleNewTranslatingReader() {
	ctx := context.Background()
	payload := []byte("cross-hash blob\n")
	nativeBlob, err := object.NewBlob(ctx, object.SHA256, object.NewBytesContent(payload))
	if err != nil {
		panic(err)
	}
	converted, err := translate.ConvertObject(ctx, object.KindBlob, payload, object.SHA256, object.SHA1, nil)
	if err != nil {
		panic(err)
	}

	table, err := translate.NewMemoryTable(object.SHA256, "example", translate.Pair{
		StorageID: nativeBlob.ID(),
		CompatID:  converted.ID,
	})
	if err != nil {
		panic(err)
	}
	reader, err := translate.NewTranslatingReader(ctx, singleBlobReader{blob: nativeBlob}, translate.ReaderOptions{
		Table: table,
	})
	if err != nil {
		panic(err)
	}

	compatBlob, err := reader.Blob(ctx, converted.ID)
	if err != nil {
		panic(err)
	}
	data, _ := object.ReadAll(ctx, compatBlob)
	fmt.Printf("storage=%s compat=%s sameID=%v data=%q\n",
		reader.Format(), reader.CompatFormat(), compatBlob.ID() == converted.ID, string(data))
	// Output:
	// storage=sha256 compat=sha1 sameID=true data="cross-hash blob\n"
}
