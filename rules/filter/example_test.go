package filter_test

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleConverter() {
	ctx := context.Background()

	attrs, err := attr.NewRuleSet(ctx, attr.Options{
		LocalSources: []attr.Source{
			attr.NewBytesSource(
				attr.SourceLocal,
				"info/attributes",
				[]byte("*.txt text eol=crlf ident\n"),
			),
		},
	})
	if err != nil {
		panic(err)
	}

	conv := filter.NewConverter(filter.Options{
		Attrs:    attrs,
		Format:   object.SHA1,
		EOL:      filter.DefaultEOLOptions(),
		Encoding: filter.DefaultUnicodeConverter(),
	})

	cleanStream, err := conv.ConvertStream(ctx, filter.Request{
		Path:      "readme.txt",
		Direction: worktree.FilterClean,
	}, strings.NewReader("title\r\n$Id: stale $\r\n"))
	if err != nil {
		panic(err)
	}
	cleaned, err := io.ReadAll(cleanStream)
	if err != nil {
		panic(err)
	}
	_ = cleanStream.Close()
	fmt.Printf("clean: %q\n", string(cleaned))

	smudgeStream, err := conv.ConvertStream(ctx, filter.Request{
		Path:      "readme.txt",
		Direction: worktree.FilterSmudge,
	}, strings.NewReader(string(cleaned)))
	if err != nil {
		panic(err)
	}
	smudged, err := io.ReadAll(smudgeStream)
	if err != nil {
		panic(err)
	}
	_ = smudgeStream.Close()
	fmt.Printf("smudge: %q\n", string(smudged))

	// Output:
	// clean: "title\n$Id$\n"
	// smudge: "title\r\n$Id: 17b74f58654a2ac440cd5ac27bb8b87e6f67c105 $\r\n"
}
