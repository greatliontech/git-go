package gitignore_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
)

func ExampleMatcher() {
	ctx := context.Background()

	userIgnore := gitignore.NewBytesSource(
		gitignore.SourceUser,
		"xdg/git/ignore",
		[]byte("*.swp\n"),
	)
	localIgnore := gitignore.NewBytesSource(
		gitignore.SourceLocal,
		"info/exclude",
		[]byte("*.bak\n!keep.swp\n"),
	)
	tree := gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
		".gitignore": {Data: []byte("build/\n*.log\n!important.log\n")},
	})

	matcher, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: tree,
		ExternalSources: gitignore.ExpandExternalEntries(
			[]gitignore.ExternalEntry{gitignore.StandardExcludes()},
			userIgnore,
			localIgnore,
		),
	})
	if err != nil {
		panic(err)
	}

	for _, path := range []string{"build/app", "logs/important.log", "notes.swp", "keep.swp"} {
		res, err := matcher.Check(ctx, path, false)
		if err != nil {
			panic(err)
		}
		fmt.Printf("%s -> ignored=%v source=%s:%d pattern=%s negative=%v\n",
			path, res.Ignored, res.Origin.Source, res.Origin.Line, res.Origin.Pattern, res.Origin.Negative)
	}
	// Output:
	// build/app -> ignored=true source=.gitignore:1 pattern=build/ negative=false
	// logs/important.log -> ignored=false source=.gitignore:3 pattern=!important.log negative=true
	// notes.swp -> ignored=true source=xdg/git/ignore:1 pattern=*.swp negative=false
	// keep.swp -> ignored=false source=info/exclude:2 pattern=!keep.swp negative=true
}

func ExampleFallbackTreeSource() {
	ctx := context.Background()

	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		panic(err)
	}

	ig, err := gitignore.NewMatcher(ctx, gitignore.Options{
		Tree: gitignore.FallbackTreeSource(
			gitignore.WorkspaceTreeSource(ws),
			gitignore.BytesTreeSource(map[string]gitignore.ByteTreeEntry{
				".gitignore": {Data: []byte("*.gen.go\n")},
			}),
		),
	})
	if err != nil {
		panic(err)
	}

	genIgnored, _ := ig.IsIgnored(ctx, "api/types.gen.go", false)
	handIgnored, _ := ig.IsIgnored(ctx, "api/types.go", false)
	fmt.Printf("gen=%v hand=%v\n", genIgnored, handIgnored)
	// Output:
	// gen=true hand=false
}
