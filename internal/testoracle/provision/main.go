// Command provision prepares the pinned .ref/git upstream source checkout and,
// unless -source-only is passed, builds and validates the reproducible native
// Git oracle generation under .ref/git-oracle/.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/greatliontech/git-go/internal/testoracle"
)

type provisionRunner struct {
	repoRoot        func() (string, error)
	provisionSource func(ctx context.Context, repoRoot string) (string, error)
	provisionGit    func(ctx context.Context, repoRoot string) (string, error)
}

func defaultProvisionRunner() provisionRunner {
	return provisionRunner{
		repoRoot: testoracle.RepoRoot,
		provisionSource: func(ctx context.Context, repoRoot string) (string, error) {
			return testoracle.ProvisionSource(ctx, repoRoot, testoracle.ProvisionOptions{})
		},
		provisionGit: func(ctx context.Context, repoRoot string) (string, error) {
			admitted, err := testoracle.ProvisionGit(ctx, repoRoot, testoracle.ProvisionOptions{})
			if err != nil {
				return "", err
			}
			return admitted.Binary, nil
		},
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, r provisionRunner) int {
	fs := flag.NewFlagSet("provision", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sourceOnly := fs.Bool("source-only", false, "provision only .ref/git source checkout without building the oracle binary")
	printPath := fs.Bool("print-path", false, "print the provisioned directory or binary path to stdout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	repoRoot, err := r.repoRoot()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	if *sourceOnly {
		srcDir, err := r.provisionSource(ctx, repoRoot)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		if *printPath {
			_, _ = fmt.Fprintln(stdout, srcDir)
		}
		return 0
	}

	binPath, err := r.provisionGit(ctx, repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if *printPath {
		_, _ = fmt.Fprintln(stdout, binPath)
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr, defaultProvisionRunner()))
}
