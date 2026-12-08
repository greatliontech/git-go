package attr_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/rules/attr"
)

func ExampleNewRuleSet() {
	ctx := context.Background()

	set, err := attr.NewRuleSet(ctx, attr.Options{
		Tree: attr.BytesTreeSource(map[string]attr.ByteTreeEntry{
			".gitattributes": {
				Data: []byte("[attr]generated binary -linguist-vendored\n*.pb.go generated\n*.go text eol=lf\n"),
			},
		}),
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("api/service.pb.go diff=golang\n")),
		},
	})
	if err != nil {
		panic(err)
	}

	all, err := set.QueryAll(ctx, "api/service.pb.go", attr.SubjectFile)
	if err != nil {
		panic(err)
	}
	for _, a := range all.Answers {
		fmt.Printf("%s: %s (%s:%d)\n", a.Name, a.State, a.Origin.Source, a.Origin.Line)
	}

	// Output:
	// binary: set (.gitattributes:2)
	// diff: value("golang") (info/attributes:1)
	// eol: value("lf") (.gitattributes:3)
	// generated: set (.gitattributes:2)
	// linguist-vendored: unset (.gitattributes:2)
	// merge: unset (.gitattributes:2)
	// text: set (.gitattributes:3)
}
