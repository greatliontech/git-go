package bundle_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/bundle"
)

func ExampleWriteHeader() {
	ctx := context.Background()
	baseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("base\n"))
	if err != nil {
		panic(err)
	}
	tipBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("tip\n"))
	if err != nil {
		panic(err)
	}

	hdr := bundle.Header{
		Version:    bundle.VersionAuto,
		Format:     object.SHA1,
		FilterSpec: "blob:none",
		Prerequisites: []bundle.Prerequisite{
			{ID: baseBlob.ID(), Comment: "base commit"},
		},
		Heads: []bundle.Head{
			{ID: tipBlob.ID(), Name: "refs/heads/main"},
		},
	}

	var buf bytes.Buffer
	if _, err := bundle.WriteHeader(ctx, &buf, hdr, object.SHA1); err != nil {
		panic(err)
	}

	parsed, err := bundle.ReadHeader(ctx, &buf, bundle.DefaultReadHeaderOptions())
	if err != nil {
		panic(err)
	}
	fmt.Printf("version=%s format=%s filter=%s prereqs=%d heads=%d head=%s\n",
		parsed.Version,
		parsed.Format,
		parsed.FilterSpec,
		len(parsed.Prerequisites),
		len(parsed.Heads),
		parsed.Heads[0].Name,
	)
	// Output:
	// version=v3 format=sha1 filter=blob:none prereqs=1 heads=1 head=refs/heads/main
}
