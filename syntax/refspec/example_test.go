package refspec_test

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/syntax/refspec"
)

func ExampleParse() {
	spec, err := refspec.Parse("+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)
	if err != nil {
		panic(err)
	}
	dst, ok := spec.MapSourceToDestination("refs/heads/main")
	fmt.Println(spec.Force(), ok, dst)
	// Output:
	// true true refs/remotes/origin/main
}
