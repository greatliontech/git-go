package base85_test

import (
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/base85"
)

func ExampleFormatLines() {
	raw := []byte("hello git binary patch")
	formatted := base85.FormatLines(raw)
	lines := strings.Split(strings.TrimSuffix(formatted, "\n"), "\n")

	decoded, err := base85.ParseLines(lines)
	if err != nil {
		panic(err)
	}
	fmt.Print(formatted)
	fmt.Println(string(decoded))
	// Output:
	// VXk~0{Zy;xBbRc4BZeenHAaG%HV`u;X
	// hello git binary patch
}
