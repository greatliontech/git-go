# git-go

[![Go Reference](https://pkg.go.dev/badge/github.com/greatliontech/git-go.svg)](https://pkg.go.dev/github.com/greatliontech/git-go)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

`git-go` is a pure-Go Git library built from small, composable packages.

Use the high-level APIs (`git` + `porcelain/*` + `worktree`) to open, clone, commit, diff, branch, and walk history on disk—or swap in lower-level engines, wire codecs, and storage bricks to run Git completely in memory, over SQL/object storage, or inside a multi-protocol Git and LFS forge. First-class `SHA-1` (collision-detecting SHA-1DC) and `SHA-256` support everywhere, with hermetic defaults (no implicit `~/.gitconfig`, `GIT_*` env reads, or external subprocesses unless you explicitly opt in).

## Install

```sh
go get github.com/greatliontech/git-go
```

## Quick Example

Open a local repository and print the latest five commits:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/greatliontech/git-go"
	gitlog "github.com/greatliontech/git-go/porcelain/log"
)

func main() {
	ctx := context.Background()

	// git.Open takes an exact .git path or bare repository;
	// use git.Discover to search upward from a subdirectory.
	repo, err := git.Open(ctx, ".git", git.DefaultOpenOptions())
	if err != nil {
		log.Fatal(err)
	}
	defer repo.Close()

	target, err := gitlog.ForRepository(repo)
	if err != nil {
		log.Fatal(err)
	}
	opts := gitlog.DefaultOptions()
	opts.MaxCount = 5
	history, err := gitlog.Log(ctx, target, opts)
	if err != nil {
		log.Fatal(err)
	}
	for _, c := range history.Commits {
		subject, _, _ := strings.Cut(string(c.Message), "\n")
		fmt.Printf("%s %s\n", c.ID.String()[:7], subject)
	}
}
```

Want zero-filesystem in-memory execution instead? See [`examples/basic-in-memory-repo`](examples/basic-in-memory-repo/).

## Start Here by Goal

| What you want to build | Start with |
| :--- | :--- |
| **Use a Git repo in Go** (open, commit, log, diff, branches, clone) | [Getting Started](docs/getting-started.md) → [Choosing Packages](docs/choosing-packages.md) → [Cookbook](docs/cookbook.md) |
| **Run in memory or on custom SQL/KV storage** | [In-Memory & Custom Stores](docs/in-memory-and-custom-stores.md) & [`examples/basic-in-memory-repo`](examples/basic-in-memory-repo/) |
| **Build a Git / LFS server or forge** (HTTP, SSH, push quarantine, PR merges) | [Building a Git Forge](docs/building-a-git-forge.md) & [Transport & Replication](docs/transport-and-replication.md) |
| **Manage on-disk `.git` layouts** (linked worktrees, `reftable`, commit-graphs) | [On-Disk Repositories](docs/on-disk-repositories.md) |
| **Wire `.gitconfig`, `fsck`, `.gitignore`/`.gitattributes`, or host env** | [Compatibility & Policy](docs/compatibility-and-policy.md) |

## Reference & Examples

- **[Architecture](docs/architecture.md)** — Five-tier dependency DAG, store bricks vs. decorators, `UnwrapAs`, and wire-compatible extensions.
- **[Package Directory](docs/packages.md)** — Task-grouped directory of all 129 public packages.
- **[Runnable Examples (`examples/`)](examples/README.md)** — 4 short starter modules plus 22 production showcases, each with its own `README.md`.
- **[API Reference (`pkg.go.dev`)](https://pkg.go.dev/github.com/greatliontech/git-go)** — Package docs and runnable `go test` examples.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
