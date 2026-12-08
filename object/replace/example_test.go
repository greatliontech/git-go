package replace_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
)

type exampleObjectReader struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func (r *exampleObjectReader) Format() object.Format { return r.format }

func (r *exampleObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	if obj, ok := r.objs[id]; ok {
		return obj, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}

func ExampleNewReader() {
	ctx := context.Background()
	orig, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("old\n"))
	repl, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("new\n"))
	store := &exampleObjectReader{
		format: object.SHA1,
		objs:   map[object.ID]object.Object{orig.ID(): orig, repl.ID(): repl},
	}

	mapping, _ := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: orig.ID(),
		TargetID:   repl.ID(),
	})
	reader, _ := replace.NewReader(store, mapping)

	obj, _ := reader.Object(ctx, orig.ID())
	data, _ := object.ReadAll(ctx, obj)
	reqID, selID, replaced := replace.Provenance(obj)
	fmt.Printf("%s replaced=%v sameReq=%v selectedTarget=%v\n", strings.TrimSpace(string(data)), replaced, reqID == orig.ID(), selID == repl.ID())
	// Output:
	// new replaced=true sameReq=true selectedTarget=true
}
