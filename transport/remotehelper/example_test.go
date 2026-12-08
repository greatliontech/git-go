package remotehelper_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
)

func ExampleReadCapabilities() {
	ctx := context.Background()
	addr := transport.MustParseAddress("demo::https://git.example/repo.git")
	prog, args, short, err := remotehelper.HelperInvocationArgs("origin", addr)
	if err != nil {
		panic(err)
	}

	rawCaps := "import\nexport\noption\nrefspec refs/heads/*:refs/demo/origin/heads/*\n\n"
	caps, err := remotehelper.ReadCapabilities(ctx, strings.NewReader(rawCaps), short, remotehelper.DefaultControlBounds())
	if err != nil {
		panic(err)
	}
	optLine, err := remotehelper.FormatOptionCommand("verbosity", "1", false)
	if err != nil {
		panic(err)
	}
	privRef, mapped := remotehelper.MapHelperRefspecs(caps.Refspecs, "refs/heads/main", false)

	fmt.Printf("prog=%s args=%q import=%v export=%v option=%q mapped=%v priv=%s\n",
		prog,
		args,
		caps.Import,
		caps.Export,
		strings.TrimSpace(string(optLine)),
		mapped,
		privRef,
	)
	// Output:
	// prog=git-remote-demo args=["origin" "https://git.example/repo.git"] import=true export=true option="option verbosity 1" mapped=true priv=refs/demo/origin/heads/main
}
