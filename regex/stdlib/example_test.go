package stdlib_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
)

func ExampleNewCompiler() {
	ctx := context.Background()
	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	m, err := compiler.Compile(ctx, `^func ([A-Za-z0-9_]+)\(`, regex.CompileOptions{
		Dialect: regex.DialectERE,
		Newline: true,
	})
	if err != nil {
		panic(err)
	}
	subject := "package p\nfunc ParseHeader(b []byte) error {\n"
	req := regex.NewRequest(subject)
	req.MaxGroups = -1
	res, err := m.Search(ctx, req)
	if err != nil {
		panic(err)
	}
	fmt.Printf("matched=%v ident=%s\n", res.Matched, subject[res.Groups[1].Start:res.Groups[1].End])
	// Output:
	// matched=true ident=ParseHeader
}
