# Cookbook

Short, single-concept recipes for everyday Git tasks. Each snippet assumes `ctx := context.Background()`, an open `*repository.Repository` (`repo`), and where working-tree access is needed, `wt, err := repo.RequireWorktree(ctx, "op")`.

For complete runnable programs, see the four starter modules in [`examples/`](../examples/README.md#0-start-here-basics--everyday-workflows).

---

## 1. Open vs. Discover a Repository

Use `git.Open` when you have the exact `.git` path (or bare repo directory). Use `git.Discover` when starting from a working-tree root or any nested subdirectory:

```go
// Exact .git directory, .git pointer file, or bare repo:
repo, err := git.Open(ctx, "/path/to/repo/.git", git.DefaultOpenOptions())
if err != nil {
	return err
}
defer repo.Close()

// Walk upward from any subdirectory inside a working tree:
layout, err := git.Discover(ctx, "/path/to/repo/cmd/api", git.DefaultDiscoverOptions())
if err != nil {
	return err
}
discovered, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
if err != nil {
	return err
}
defer discovered.Close()
```

---

## 2. Read a File from Any Revision

Use `porcelain/log.Show` to read a blob directly by revision expression (`"HEAD:README.md"`, `"v1.0:go.mod"`, `"main~2:cmd/app/main.go"`):

```go
target, err := gitlog.ForRepository(repo)
if err != nil {
	return err
}
opts := gitlog.DefaultShowOptions()
opts.Operands = []string{"HEAD:README.md"}

res, err := gitlog.Show(ctx, target, opts)
if err != nil {
	return err
}
if len(res.Records) == 0 || res.Records[0].Blob == nil {
	return fmt.Errorf("HEAD:README.md is not a blob")
}
fmt.Print(string(res.Records[0].Blob.Bytes))
```

If you already hold an `object.Tree` (for example in a bare server), look up a path directly without revision parsing via `revision.LookupTreePath(ctx, tree, "docs/guide.md")`.

---

## 3. Walk Commit History (`git log`)

```go
target, err := gitlog.ForRepository(repo)
if err != nil {
	return err
}
opts := gitlog.DefaultOptions()
opts.MaxCount = 20
opts.Operands = []string{"main"} // omit to start from HEAD

res, err := gitlog.Log(ctx, target, opts)
if err != nil {
	return err
}
for _, c := range res.Commits {
	subject, _, _ := strings.Cut(string(c.Message), "\n")
	fmt.Printf("%s %s <%s> %s\n", c.ID.String()[:7], c.Author.Name, c.Author.Email, subject)
}
```

For very large histories, call `stream, err := gitlog.OpenStream(ctx, target, opts)` and iterate commit by commit instead of buffering `res.Commits`.

---

## 4. Check Working-Tree Status (`git status`)

```go
report, err := wt.Status(ctx, worktree.DefaultStatusOptions())
if err != nil {
	return err
}
if report.IsClean() {
	fmt.Println("working tree clean")
}
for _, s := range report.Staged {
	fmt.Printf("staged:   %s %s\n", s.Status, s.Path)
}
for _, u := range report.Unstaged {
	fmt.Printf("unstaged: %s %s\n", u.Status, u.Path)
}
for _, unt := range report.Untracked {
	fmt.Printf("untracked: %s\n", unt.Path)
}
```

*(Pass a `worktree.Ignore` via `opts.Ignore`—such as `rules/gitignore.NewMatcher`—when you want `.gitignore` rules applied; see [Compatibility & Policy](compatibility-and-policy.md).)*

---

## 5. Stage and Commit Files

```go
writeOpts := worktree.DefaultWriteOptions()
writeOpts.CreateParents = true
if err := wt.Workspace().WriteFile(ctx, "hello.txt", strings.NewReader("hello\n"), writeOpts); err != nil {
	return err
}

addOpts := worktree.DefaultAddOptions()
addOpts.Items = worktree.LiteralAddItems("hello.txt") // or addOpts.All = true
if _, err := wt.Add(ctx, addOpts); err != nil {
	return err
}

author := &merge.Actor{Name: "Ada Lovelace", Email: "ada@example.com"}
commitOpts := worktree.DefaultCommitOptions()
commitOpts.Prepare.Author = author
commitOpts.Prepare.Committer = author
commitOpts.Prepare.Clock = object.SystemClock()
commitOpts.Prepare.Message = []byte("add hello.txt\n")

res, err := wt.Commit(ctx, commitOpts)
if err != nil {
	return err
}
fmt.Println("committed:", res.ID())
```

Runnable module: [`examples/basic-init-commit-log`](../examples/basic-init-commit-log/).

---

## 6. Create, Switch, List, and Delete Branches

Use `porcelain/worktree.Switch` to create/switch branches in a working tree, and `porcelain/refs` to create, list, rename, or delete branches on any repository:

```go
// Create and check out a new branch in wt:
wtTarget, err := gitwt.ForWorktree(wt)
if err != nil {
	return err
}
swOpts := gitwt.DefaultSwitchOptions()
swOpts.Target = gitwt.SwitchCreateBranch("feature") // or gitwt.SwitchTo("main")
swOpts.Committer = &merge.Actor{Name: "Ada Lovelace", Email: "ada@example.com"}
swOpts.Clock = object.SystemClock()
if _, err := gitwt.Switch(ctx, wtTarget, swOpts); err != nil {
	return err
}

// List local branches:
refTarget, err := gitrefs.ForRepository(repo)
if err != nil {
	return err
}
listOpts := gitrefs.DefaultListReferencesOptions()
listOpts.Namespace = gitrefs.ListNamespaceBranches
branches, err := gitrefs.ListReferences(ctx, refTarget, listOpts)
if err != nil {
	return err
}
for _, b := range branches.Records {
	fmt.Println(b.ShortName, b.TargetID.String()[:7])
}
```

---

## 7. Create an Annotated Tag

```go
refTarget, err := gitrefs.ForRepository(repo)
if err != nil {
	return err
}
tagOpts := gitrefs.DefaultCreateTagOptions()
tagOpts.Name = "v1.0.0"
tagOpts.Annotated = true // omit for a lightweight tag
tagOpts.Tagger = &merge.Actor{Name: "Ada Lovelace", Email: "ada@example.com"}
tagOpts.Clock = object.SystemClock()
tagOpts.Message = []byte("release v1.0.0\n")

tagRes, err := gitrefs.CreateTag(ctx, refTarget, tagOpts)
if err != nil {
	return err
}
fmt.Println("tagged:", tagRes.TagResult.Ref, tagRes.TagResult.RefTargetID())
```

---

## 8. Diff Commits, Branches, or the Working Tree

```go
// For commit/branch diffs, ForRepository suffices; use gitdiff.ForWorktree(wt)
// when diffing the index (`Cached: true`) or unstaged working-tree edits.
diffTarget, err := gitdiff.ForRepository(repo)
if err != nil {
	return err
}
opts := gitdiff.DefaultOptions()
opts.Operands = []string{"main", "feature"}
opts.IncludeStat = true
opts.IncludePatch = true

res, err := gitdiff.Diff(ctx, diffTarget, opts)
if err != nil {
	return err
}
fmt.Printf("%d files changed\n%s", res.Stat.FilesChanged, string(res.PatchBytes))
```

Runnable module: [`examples/basic-branches-diff-merge`](../examples/basic-branches-diff-merge/).

---

## 9. Merge a Branch

```go
featureVal, err := reference.Resolve(ctx, repo.References(), reference.MustNewName("refs/heads/feature"))
if err != nil {
	return err
}
author := &merge.Actor{Name: "Ada Lovelace", Email: "ada@example.com"}
mergeOpts := worktree.DefaultMergeOptions()
mergeOpts.Heads = []object.ID{featureVal.ID}
mergeOpts.Prepare.Author = author
mergeOpts.Prepare.Committer = author
mergeOpts.Prepare.Clock = object.SystemClock()
mergeOpts.Prepare.Message = []byte("merge feature into main\n")

mergeRes, err := wt.Merge(ctx, mergeOpts)
if err != nil {
	return err
}
if !mergeRes.Clean {
	return fmt.Errorf("merge stopped with %d conflict(s)", len(mergeRes.Conflicts))
}
fmt.Println("merged:", mergeRes.CommitID)
```

For zero-worktree server-side merges directly over bare trees, call `merge.Trees` (see [Building a Git Forge](building-a-git-forge.md#4-bare-store-pull-request-merge-engine)).

---

## 10. Stash and Pop Local Changes

```go
stashTarget, err := gitstash.ForWorktree(wt)
if err != nil {
	return err
}
actor := &merge.Actor{Name: "Ada Lovelace", Email: "ada@example.com"}

pushOpts := gitstash.DefaultPushOptions()
pushOpts.Message = "wip before switching"
pushOpts.Author = actor
pushOpts.Committer = actor
pushOpts.Clock = object.SystemClock()
if _, err := gitstash.Push(ctx, stashTarget, pushOpts); err != nil {
	return err
}

// Later, restore and drop the top stash entry:
if _, err := gitstash.Pop(ctx, stashTarget, gitstash.DefaultApplyOptions()); err != nil {
	return err
}
```

---

## 11. Search Code (`git grep`) & Blame a File (`git blame`)

```go
// Search a commit tree with boolean AND/NOT expressions:
head, err := reference.Resolve(ctx, repo.References(), reference.MustNewName("HEAD"))
if err != nil {
	return err
}
cmObj, err := repo.Objects().Object(ctx, head.ID)
if err != nil {
	return err
}
tree, err := cmObj.(object.Commit).Tree(ctx)
if err != nil {
	return err
}

grepOpts := grep.DefaultOptions()
grepOpts.Source = grep.Source{
	Kind:  grep.SourceTree,
	Trees: []grep.TreeOperand{{Tree: tree, Name: "HEAD"}},
}
grepOpts.Expr = grep.And{
	Left:  grep.Atom{Pattern: "ServeHTTP"},
	Right: grep.Not{Child: grep.Atom{Pattern: "deprecated"}},
}
matches, err := grep.Search(ctx, grepOpts)
if err != nil {
	return err
}
for _, f := range matches.Files {
	for _, ln := range f.Lines {
		fmt.Printf("%s:%d:%s\n", f.Path, ln.Line, ln.Bytes)
	}
}
```

```go
// Attribute every line of a file in a worktree (including uncommitted edits):
blameTarget, err := gitblame.ForWorktree(wt)
if err != nil {
	return err
}
blameRes, err := gitblame.Worktree(ctx, blameTarget, gitblame.WorktreeRequest{
	Path:    "cmd/app/main.go",
	Options: gitblame.DefaultWorktreeOptions(),
})
if err != nil {
	return err
}
for _, r := range blameRes.Ranges {
	fmt.Printf("lines %d..%d -> %s (uncommitted=%v)\n",
		r.FinalStart, r.FinalStart+r.LineCount-1, r.CommitID, r.Uncommitted)
}
```

---

## 12. Clone, Push, and Fetch

```go
// Clone from HTTPS, git://, or a local bare repository:
cloned, err := git.Clone(ctx, "https://example.com/org/repo.git", "/tmp/repo", git.DefaultCloneOptions())
if err != nil {
	return err
}
defer cloned.Repository.Close()

// Push a single branch to a remote URL or local bare directory with git.Copy:
spec, err := refspec.Parse("refs/heads/main:refs/heads/main", refspec.ModePush, cloned.Repository.Format())
if err != nil {
	return err
}
copyOpts := git.DefaultCopyOptions()
copyOpts.Specs = []refspec.Spec{spec}
if _, err := git.Copy(ctx,
	remote.FromStores(cloned.Repository.Objects(), cloned.Repository.References()),
	remote.ToDir("/srv/origin.git"),
	copyOpts,
); err != nil {
	return err
}
```

For full clone, push, and `porcelain/remotesync.Fetch` wiring (including SSH/HTTP auth), see [`examples/basic-clone-fetch-push`](../examples/basic-clone-fetch-push/) and [Transport & Replication](transport-and-replication.md).
