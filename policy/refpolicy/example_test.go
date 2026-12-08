package refpolicy_test

import (
	"fmt"

	"github.com/greatliontech/git-go/policy/refpolicy"
)

func ExampleParseName() {
	name, err := refpolicy.ParseName("refs/heads/main")
	if err != nil {
		panic(err)
	}
	wtID, inner, qualified := refpolicy.StripWorktreeQualification("worktrees/feature/HEAD")

	fmt.Println(name, refpolicy.IsValidRefName("refs/heads/bad..name"))
	fmt.Println(qualified, wtID, inner)
	// Output:
	// refs/heads/main false
	// true feature HEAD
}
