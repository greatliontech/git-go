package delta_test

import (
	"fmt"

	"github.com/greatliontech/git-go/object/delta"
)

func ExampleDiff() {
	base := []byte("alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n")
	target := []byte("alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\niota\nkappa\n")

	prog := delta.Diff(base, target, 0)
	baseSize, resultSize, err := delta.ValidateWithoutBase(prog, 0)
	if err != nil {
		panic(err)
	}

	reconstructed, err := delta.Apply(base, prog, 0, 0)
	if err != nil {
		panic(err)
	}
	fmt.Printf("base=%d result=%d match=%v\n", baseSize, resultSize, string(reconstructed) == string(target))
	// Output:
	// base=46 result=47 match=true
}
