# Getting Started

This guide walks through installing `git-go`, opening or creating a repository, running your first operations, and the four API conventions shared across every package.

```sh
go get github.com/greatliontech/git-go
```

---

## 1. Acquire a Repository (`package git`)

Root `package git` (`github.com/greatliontech/git-go`) gives you six hermetic entry points with pure-Go HTTP(S), Git TCP, FTP(S), and local repository transports wired out of the box:

- **`git.Init(ctx, dir, opts)`** — Create a new repository on disk and return `*repository.Repository`.
- **`git.Open(ctx, path, opts)`** — Open an **exact** `.git` directory, `.git` pointer file, or bare repository directory without walking parent folders.
- **`git.Discover(ctx, startDir, opts)`** — Walk upward from a working directory or subdirectory to locate `.git`, returning a `gitdir.Layout`; call `layout.Open(ctx, gitdir.DefaultOpenOptions())` to open it.
- **`git.Clone(ctx, src, dstDir, opts)`** — Clone a remote URL or local path into a new directory.
- **`git.CloneInto(ctx, src, target, opts)`** — Populate an already-assembled in-memory or custom-store target without touching `.git` on disk.
- **`git.Copy(ctx, src, dst, opts)`** — Mirror refs and objects between any pair of stores, directories, or remote peers (including `SHA-1 <-> SHA-256` translation).

All six functions are **hermetic by default**: they never read `~/.gitconfig`, `/etc/gitconfig`, ambient `GIT_*` variables, or run external binaries unless you opt in (see [Compatibility & Policy](compatibility-and-policy.md)).

---

## 2. Commit a File and Inspect History

Once you hold a `*repository.Repository`:
- Call `repo.RequireWorktree(ctx, "op")` to work with files, staging, commits, merges, and rebases (`worktree`).
- Pass `repo` (or `wt`) to `porcelain/*` packages (`porcelain/log`, `porcelain/diff`, `porcelain/refs`, `porcelain/worktree`, `porcelain/stash`, `porcelain/grep`, `porcelain/blame`) for high-level operations.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	gitlog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
)

func main() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "gitgo-start-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	initOpts := git.DefaultInitOptions()
	initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	repo, err := git.Init(ctx, dir, initOpts)
	if err != nil {
		log.Fatal(err)
	}
	defer repo.Close()

	wt, err := repo.RequireWorktree(ctx, "commit")
	if err != nil {
		log.Fatal(err)
	}

	// Write, stage, and commit a file through the confined workspace.
	if err := wt.Workspace().WriteFile(ctx, "README.md", strings.NewReader("# Hello\n"), worktree.DefaultWriteOptions()); err != nil {
		log.Fatal(err)
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.Items = worktree.LiteralAddItems("README.md")
	if _, err := wt.Add(ctx, addOpts); err != nil {
		log.Fatal(err)
	}
	author := merge.ActorFromIdentity(object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000},
	})
	commitOpts := worktree.DefaultCommitOptions()
	commitOpts.Prepare.Author = author
	commitOpts.Prepare.Committer = author
	commitOpts.Prepare.Message = []byte("initial commit\n")
	if _, err := wt.Commit(ctx, commitOpts); err != nil {
		log.Fatal(err)
	}

	// Walk commit history with porcelain/log.
	target, err := gitlog.ForRepository(repo)
	if err != nil {
		log.Fatal(err)
	}
	history, err := gitlog.Log(ctx, target, gitlog.DefaultOptions())
	if err != nil {
		log.Fatal(err)
	}
	for _, c := range history.Commits {
		subject, _, _ := strings.Cut(string(c.Message), "\n")
		fmt.Printf("%s %s\n", c.ID.String()[:7], subject)
	}
}
```

See the full runnable version (including reopening via `git.Open` and reading `HEAD:README.md` with `porcelain/log.Show`) in [`examples/basic-init-commit-log`](../examples/basic-init-commit-log/).

---

## 3. Running Completely in Memory (Zero Filesystem)

Every core engine and `porcelain/*` package works identically without touching disk. Swap `.git` on disk for the in-memory store bricks (`stores/object/mem`, `stores/reference/mem`, `stores/index/mem`) and `worktree.OpenTreeSession`:

```go
objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
if err != nil {
	return err
}
sharedRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions()) // branches & tags
if err != nil {
	return err
}
privateRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions()) // HEAD & session state
if err != nil {
	return err
}
idx, err := idxmem.New(object.SHA256, idxmem.DefaultOptions())
if err != nil {
	return err
}

sessOpts := worktree.DefaultTreeSessionOptions()
sessOpts.Branch = reference.MustNewName("refs/heads/main")
wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privateRefs, idx, sessOpts)
if err != nil {
	return err
}
```

Why two reference stores? Keeping `HEAD` and operation state in `privateRefs` lets multiple concurrent sessions share one repository (`objs` + `sharedRefs`) without racing on each other's `HEAD`. For a complete runnable in-memory commit, log, and diff example, see [`examples/basic-in-memory-repo`](../examples/basic-in-memory-repo/).

---

## 4. Four Conventions Used Everywhere

Every package in `git-go` follows four uniform patterns:

1. **Plain-value `Options` + `Default*Options()` + `lib/opt`:**
   Options structs contain plain value-copied fields—never `*bool`/`*int` pointers. Start from `<pkg>.Default*Options()` and mutate the fields you care about. On the few fields where an explicit `false` or `0` differs from "unset", `lib/opt` provides comparable `opt.Toggle` (`opt.ToggleFalse`, `opt.ToggleTrue`, `opt.ToggleOf(b)`) and `opt.Val[T]` (`opt.Of(0)`, `opt.Unset[int]()`).
2. **Structured errors (`errors.Is` + `errors.As`):**
   Every package defines typed `ErrorKind` string constants (`object.ErrNotFound`, `reference.ErrWrongOldValue`, `repository.ErrCheckedOutBranch`, `worktree.ErrCheckoutConflict`) paired with structured error structs:
   ```go
   if errors.Is(err, object.ErrNotFound) {
   	var missing *object.MissingObjectError
   	if errors.As(err, &missing) {
   		fmt.Println("missing:", missing.ID)
   	}
   }
   ```
3. **Lifecycle & `context.Context`:**
   Always `defer repo.Close()` on directory-backed repositories (`Close` is idempotent and releases pack, reftable, and worktree handles). Always pass a non-nil `context.Context`; a `nil` context panics immediately.
4. **Explicit `SHA-1` vs. `SHA-256` (`object.Format`):**
   Every `object.ID`, store, index, and repository carries an `object.Format` (`object.SHA1` with collision-detecting SHA-1DC, or `object.SHA256`). Mixing formats without an explicit `object/translate` table fails immediately with `object.ErrFormatMismatch` or `repository.ErrInconsistentParts`.

---

## Next Steps

- **[Choosing Packages](choosing-packages.md)** — Understand how `git`, `porcelain/*`, core engines, stores, and opt-in compatibility fit together, and which overlapping package to import.
- **[Cookbook](cookbook.md)** — Copy-pasteable 10–25 line recipes for everyday Git tasks.
- **[Runnable Examples](../examples/README.md)** — 4 starter modules and 22 production showcases.
