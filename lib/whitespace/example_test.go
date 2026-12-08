package whitespace_test

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/whitespace"
)

func ExampleFixLine() {
	rule, err := whitespace.ParseRule("trailing-space,space-before-tab,tabwidth=4")
	if err != nil {
		panic(err)
	}
	line := " \tvalue  \n"
	flags, spans := whitespace.CheckLine(line, rule)
	fixed, changed := whitespace.FixLine(line, rule)

	fmt.Printf("space-before-tab=%v blank-at-eol=%v spans=%d\n",
		flags&whitespace.SpaceBeforeTab != 0,
		flags&whitespace.BlankAtEOL != 0,
		len(spans),
	)
	fmt.Printf("changed=%v fixed=%q\n", changed, fixed)
	// Output:
	// space-before-tab=true blank-at-eol=true spans=2
	// changed=true fixed="\tvalue\n"
}
