package opt_test

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/opt"
)

func ExampleToggle() {
	var inherited opt.Toggle
	explicitOff := opt.ToggleFalse
	explicitOn := opt.ToggleOf(true)

	fmt.Println(inherited.Resolve(true), explicitOff.Resolve(true), explicitOn.Resolve(false))
	// Output:
	// true false true
}

func ExampleVal() {
	unsetDepth := opt.Unset[int]()
	rootOnly := opt.Of(0)

	fmt.Println(unsetDepth.ValueOr(-1), rootOnly.ValueOr(-1), rootOnly.IsSet())
	// Output:
	// -1 0 true
}

func ExampleSlice() {
	unsetIDs := opt.UnsetSlice[int]()
	emptyIDs := opt.SliceOf([]int{})

	fmt.Println(unsetIDs.IsSet(), emptyIDs.IsSet(), emptyIDs.Len())
	// Output:
	// false true 0
}
