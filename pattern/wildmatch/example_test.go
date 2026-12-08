package wildmatch_test

import (
	"fmt"

	"github.com/greatliontech/git-go/pattern/wildmatch"
)

func ExampleCompile() {
	pat := wildmatch.Compile("cmd/**/main.go", wildmatch.Options{Pathname: true})
	fmt.Println(pat.Match("cmd/git/main.go"))
	fmt.Println(pat.CanMatchInSubtree("cmd/"), pat.CanMatchInSubtree("docs/"))

	list := wildmatch.ParsePathPatterns([]byte("*.log\n!keep.log\n"), wildmatch.DefaultPathPatternOptions())
	fmt.Println(list.Match("app.log", false), list.Match("keep.log", false))
	// Output:
	// true
	// true false
	// include exclude
}
