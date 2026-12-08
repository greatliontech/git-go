package objpolicy_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

func ExampleValidate() {
	ctx := context.Background()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello\n"))
	if err != nil {
		panic(err)
	}

	validErr := objpolicy.Validate(ctx, blob, objpolicy.GitDefaultOptions())
	hfsDotgit := objpolicy.MatchHFSSpelling(".g\u200cit", ".git")
	fmt.Println(validErr == nil, hfsDotgit)
	// Output:
	// true true
}
