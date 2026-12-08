package island_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/regex"
)

type examplePrefixMatcher struct {
	prefix string
}

func (m examplePrefixMatcher) Capabilities() regex.Capabilities {
	return regex.Capabilities{Ranges: true, Captures: true, UTF8: true, ConcurrentSafe: true}
}

func (m examplePrefixMatcher) Search(_ context.Context, req regex.Request) (regex.Match, error) {
	if !strings.HasPrefix(req.Subject, m.prefix) {
		return regex.Match{}, nil
	}
	whole := regex.Span{Start: 0, End: len(req.Subject), Matched: true}
	sub := regex.Span{Start: len(m.prefix), End: len(req.Subject), Matched: true}
	return regex.Match{Matched: true, Range: whole, Groups: []regex.Span{whole, sub}}, nil
}

func ExampleCompile() {
	ctx := context.Background()
	prefixCompiler := regex.CompilerFunc(func(_ context.Context, pattern string, _ regex.CompileOptions) (regex.Matcher, error) {
		return examplePrefixMatcher{prefix: pattern}, nil
	})

	classifier, err := island.Compile(ctx, prefixCompiler, []island.Rule{
		{Prefix: "fork", Pattern: "refs/remotes/"},
	}, island.DefaultOptions())
	if err != nil {
		panic(err)
	}

	forkIslands, _ := classifier.ClassifyRef(ctx, "refs/remotes/upstream")
	headIslands, _ := classifier.ClassifyRef(ctx, "refs/heads/main")
	fmt.Printf("fork=%v heads=%v\n", forkIslands, headIslands)
	// Output:
	// fork=[fork-upstream] heads=[]
}
