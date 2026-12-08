package pattern_test

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/pattern"
)

func ExampleGlobCompilerFunc() {
	compiler := pattern.GlobCompilerFunc(func(expr string, opts pattern.GlobOptions) (pattern.Matcher, error) {
		if opts.CaseFold {
			expr = strings.ToLower(expr)
		}
		return pattern.Func(func(input string) bool {
			if opts.CaseFold {
				input = strings.ToLower(input)
			}
			return strings.HasPrefix(input, expr)
		}), nil
	})

	m, err := compiler.CompileGlob("refs/heads/", pattern.GlobOptions{CaseFold: true})
	if err != nil {
		panic(err)
	}
	fmt.Println(m.Match("REFS/HEADS/main"), m.Match("refs/tags/v1.0.0"))
	// Output:
	// true false
}
