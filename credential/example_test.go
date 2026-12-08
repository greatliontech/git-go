package credential_test

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/credential"
)

func ExampleSelect() {
	ctx := context.Background()
	dest, _ := credential.NewDestination("https", "example.com", "org/repo.git")
	src, _ := credential.NewFixedTokenSource(dest, "s3cr3t-token", credential.FixedTokenOptions{
		Username: "alice",
	})

	ans, ok, err := credential.Select(ctx, credential.Request{Destination: dest}, true, src)
	if err != nil {
		panic(err)
	}
	fmt.Println(ok, ans.Credential())
	// Output:
	// true Credential{kind=basic, dest=https://example.com/org/repo.git, user="alice", secret=<redacted>}
}
