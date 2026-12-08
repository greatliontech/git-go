package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func seedUpstream(ctx context.Context, format object.Format) (*objmem.Store, *refmem.Store, error) {
	objs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, nil, err
	}
	sharedRefs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, nil, err
	}
	privRefs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, nil, err
	}
	idx, err := idxmem.New(format, idxmem.DefaultOptions())
	if err != nil {
		return nil, nil, err
	}

	mainBranch := reference.MustNewName("refs/heads/main")
	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = mainBranch
	wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privRefs, idx, sessOpts)
	if err != nil {
		return nil, nil, err
	}

	writeAndCommit := func(files map[string]string, msg string, sec int64) (object.ID, error) {
		for path, content := range files {
			if err := ws.WriteFile(ctx, path, strings.NewReader(content), worktree.WriteOptions{CreateParents: true}); err != nil {
				return object.ID{}, err
			}
		}
		addOpts := worktree.DefaultAddOptions()
		addOpts.All = true
		if _, err := wt.Add(ctx, addOpts); err != nil {
			return object.ID{}, err
		}
		actor := merge.ActorFromIdentity(object.Identity{
			Name:  "Upstream Builder",
			Email: "builder@example.com",
			When:  object.RecordedTime{Seconds: sec},
		})
		cOpts := worktree.DefaultCommitOptions()
		cOpts.Prepare.Author = actor
		cOpts.Prepare.Committer = actor
		cOpts.Prepare.Message = []byte(msg)
		res, err := wt.Commit(ctx, cOpts)
		if err != nil {
			return object.ID{}, err
		}
		return res.ID(), nil
	}

	if _, err := writeAndCommit(map[string]string{
		"README.md":          "# Hybrid Service\n",
		"service/handler.go": "package service\n\nfunc Handle() string { return \"ok\" }\n",
	}, "initial upstream service\n", 1700000000); err != nil {
		return nil, nil, err
	}
	tipID, err := writeAndCommit(map[string]string{
		"service/version.txt": "v1.0.0\n",
	}, "record initial version\n", 1700000060)
	if err != nil {
		return nil, nil, err
	}

	if _, err := sharedRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name:    reference.MustNewName("HEAD"),
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(mainBranch),
				NoDeref: true,
			},
			{
				Name: reference.MustNewName("refs/heads/release"),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetDirect(tipID),
			},
		},
	}); err != nil {
		return nil, nil, err
	}
	return objs, sharedRefs, nil
}

func commitFile(
	ctx context.Context,
	wt *worktree.Worktree,
	ws worktree.Workspace,
	relPath, content, message string,
	whenSec int64,
) (object.ID, error) {
	if err := ws.WriteFile(ctx, relPath, strings.NewReader(content), worktree.DefaultWriteOptions()); err != nil {
		return object.ID{}, err
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.Items = worktree.LiteralAddItems(relPath)
	if _, err := wt.Add(ctx, addOpts); err != nil {
		return object.ID{}, err
	}
	actor := merge.ActorFromIdentity(object.Identity{
		Name:  "Hybrid Operator",
		Email: "ops@example.com",
		When:  object.RecordedTime{Seconds: whenSec},
	})
	commitOpts := worktree.DefaultCommitOptions()
	commitOpts.Prepare.Author = actor
	commitOpts.Prepare.Committer = actor
	commitOpts.Prepare.Message = []byte(message)
	res, err := wt.Commit(ctx, commitOpts)
	if err != nil {
		return object.ID{}, err
	}
	return res.ID(), nil
}

func hasDotGitDir(rootDir string) (bool, error) {
	found := false
	err := filepath.WalkDir(rootDir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Name() == ".git" {
			found = true
		}
		return nil
	})
	return found, err
}

func countObjects(ctx context.Context, scanner object.Scanner) (int, error) {
	var count int
	err := scanner.Each(ctx, func(object.ID) error {
		count++
		return nil
	})
	return count, err
}

func listRefNames(ctx context.Context, refs reference.Scanner) ([]string, error) {
	var names []string
	err := refs.Each(ctx, "", func(r reference.Ref) error {
		names = append(names, r.Name)
		return nil
	})
	return names, err
}

func printHybridSummary(
	out io.Writer,
	dotGitFound bool,
	packCount, looseCount int,
	sqlRefNames []string,
	mainCommitID object.ID,
	commits []porclog.CommitRecord,
) {
	fmt.Fprintf(out, "dot_git_present=%v packs=%d loose_objects=%d sqlite_refs=%d\n",
		dotGitFound, packCount, looseCount, len(sqlRefNames))
	fmt.Fprintf(out, "main_tip=%s refs=%s\n", mainCommitID, strings.Join(sqlRefNames, ","))
	for _, rec := range commits {
		subject, _, _ := strings.Cut(string(rec.Message), "\n")
		fmt.Fprintf(out, "log commit=%s subject=%q decorations=%d\n",
			rec.ID.String()[:12], subject, len(rec.Decorations))
	}
}
