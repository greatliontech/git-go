package regex_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/regex"
)

func ExampleNewRouter() {
	ctx := context.Background()
	router := regex.NewRouter(map[regex.Dialect]regex.Compiler{
		regex.DialectFixed: regex.NewFixedCompiler(),
	}, nil)

	m, err := router.Compile(ctx, "todo", regex.CompileOptions{
		Dialect:         regex.DialectFixed,
		CaseInsensitive: true,
	})
	if err != nil {
		panic(err)
	}
	res, err := m.Search(ctx, regex.NewIntervalRequest("skip TODO: ship", 5, 15))
	if err != nil {
		panic(err)
	}
	_, unavailErr := router.Compile(ctx, "a+", regex.CompileOptions{Dialect: regex.DialectPerl})
	fmt.Printf("matched=%v span=[%d,%d) perlUnavailable=%v\n",
		res.Matched, res.Range.Start, res.Range.End,
		errors.Is(unavailErr, regex.ErrCapabilityUnavailable),
	)
	// Output:
	// matched=true span=[5,9) perlUnavailable=true
}
