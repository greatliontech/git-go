package reftable_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference/reftable"
)

func ExampleWriteTable() {
	ctx := context.Background()
	commitID, _ := object.ParseID(object.SHA1, "5555555555555555555555555555555555555555")

	raw, err := reftable.WriteTable(object.SHA1, 1, 1, []reftable.RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: reftable.RefTypeSymbolic, Target: "refs/heads/main"},
		{Name: "refs/heads/main", UpdateIndex: 1, Type: reftable.RefTypeDirect, ID: commitID},
	}, nil, reftable.DefaultWriterOptions())
	if err != nil {
		panic(err)
	}

	tr, err := reftable.OpenTable(bytes.NewReader(raw), int64(len(raw)), object.SHA1)
	if err != nil {
		panic(err)
	}
	headRec, ok, _ := tr.LookupRefRecord(ctx, "HEAD")
	mainRec, _, _ := tr.LookupRefRecord(ctx, "refs/heads/main")
	fmt.Printf("found=%v headTarget=%s mainID=%s\n", ok, headRec.Target, mainRec.ID)
	// Output:
	// found=true headTarget=refs/heads/main mainID=5555555555555555555555555555555555555555
}
