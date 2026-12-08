package pathspec_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/pathspec"
)

func ExampleNew() {
	ps, err := pathspec.New(pathspec.Spec{
		Prefix:     "src",
		EmptyScope: pathspec.ScopeWholeTree,
		Items: []pathspec.ItemSpec{
			{
				Path:  "**/*.go",
				Mode:  pathspec.PatternGlob,
				Attrs: []pathspec.AttrPredicate{{Name: "text", Mode: attr.Set}},
			},
			{
				Path:    "*_test.go",
				Exclude: true,
			},
		},
	})
	if err != nil {
		panic(err)
	}

	attrs := attr.MapReader(map[string]map[string]attr.State{
		"src/pkg/main.go":      {"text": attr.SetState()},
		"src/pkg/main_test.go": {"text": attr.SetState()},
	})

	k1, _ := ps.Match(context.Background(), "src/pkg/main.go", diff.SubjectRegular, attrs)
	k2, _ := ps.Match(context.Background(), "src/pkg/main_test.go", diff.SubjectRegular, attrs)
	fmt.Println(k1, k2)
	// Output:
	// wildcard none
}

func ExamplePathspec_Match_literal() {
	ps, err := pathspec.New(pathspec.Spec{
		EmptyScope: pathspec.ScopeWholeTree,
		Items: []pathspec.ItemSpec{
			{
				Path: ":(literal)*[raw].txt",
				Mode: pathspec.PatternLiteral,
			},
		},
	})
	if err != nil {
		panic(err)
	}

	how, _ := ps.Match(context.Background(), ":(literal)*[raw].txt", diff.SubjectRegular, nil)
	fmt.Println(how)
	// Output:
	// exact
}
