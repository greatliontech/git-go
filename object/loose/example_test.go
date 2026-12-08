package loose_test

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
)

func ExampleEncodeBytes() {
	ctx := context.Background()
	payload := []byte("hello loose object\n")
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(payload))
	if err != nil {
		panic(err)
	}

	encoded, err := loose.EncodeBytes(object.KindBlob, payload)
	if err != nil {
		panic(err)
	}
	relPath, err := loose.RelativePath(blob.ID())
	if err != nil {
		panic(err)
	}

	kind, size, err := loose.ReadHeaderFrom(bytes.NewReader(encoded), blob.ID(), relPath)
	if err != nil {
		panic(err)
	}
	var report object.VerifyReport
	if err := loose.VerifyLooseStream(ctx, object.SHA1, bytes.NewReader(encoded), relPath, blob.ID(), &report); err != nil {
		panic(err)
	}
	rc, err := loose.OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(encoded)), blob.ID(), relPath, kind, size)
	if err != nil {
		panic(err)
	}
	decoded, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		panic(err)
	}
	fmt.Printf("kind=%s size=%d findings=%d text=%q\n", kind, size, len(report.Findings), string(decoded))
	// Output:
	// kind=blob size=19 findings=0 text="hello loose object\n"
}
