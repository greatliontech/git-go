package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/grep"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

type pcreShowcaseOutcome struct {
	DirectMatchText    string
	GrepMatchedPath    string
	GrepExtractedToken string
	FilteredCommitIDs  []object.ID
	PickaxeCommitIDs   []object.ID
	DiffPickaxePaths   []string
	AuthCommitID       object.ID
	RotateCommitID     object.ID
}

type seededRepo struct {
	repo   *repository.Repository
	objs   *objmem.Store
	c1ID   object.ID
	c2ID   object.ID
	c3ID   object.ID
	c1Tree object.Tree
	c3Tree object.Tree
}

// seedSecurityRepo builds an in-memory repository with three commits touching
// legacy config, bearer credentials, and automatic key rotation.
func seedSecurityRepo(ctx context.Context) (*seededRepo, error) {
	objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	sharedRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	privRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	idx, err := idxmem.New(object.SHA256, idxmem.DefaultOptions())
	if err != nil {
		return nil, err
	}

	mainBranch := reference.MustNewName("refs/heads/main")
	sessOpts := worktree.DefaultTreeSessionOptions()
	sessOpts.Branch = mainBranch
	wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privRefs, idx, sessOpts)
	if err != nil {
		return nil, err
	}

	commitStep := func(ts int64, msg string, files map[string]string) (object.ID, error) {
		for path, body := range files {
			if err := ws.WriteFile(ctx, path, strings.NewReader(body), worktree.WriteOptions{CreateParents: true}); err != nil {
				return object.ID{}, err
			}
		}
		addOpts := worktree.DefaultAddOptions()
		addOpts.All = true
		if _, err := wt.Add(ctx, addOpts); err != nil {
			return object.ID{}, err
		}
		actor := merge.ActorFromIdentity(object.Identity{
			Name:  "Security Team",
			Email: "sec@example.com",
			When:  object.RecordedTime{Seconds: ts},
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

	c1ID, err := commitStep(1_700_000_100, "feat(legacy): import static config loader\n", map[string]string{
		"config/auth.yaml":  "env: staging\napi_key: \"legacy_001\"\n",
		"internal/vault.go": "package internal\n\nfunc initVault() string { return \"v1\" }\n",
	})
	if err != nil {
		return nil, err
	}

	c2ID, err := commitStep(1_700_000_200, "feat(auth): issue live bearer credentials\n", map[string]string{
		"config/auth.yaml": "env: production\n" +
			"api_token: \"live_k9x2m7\"\n" +
			"test_token: \"test_skip00\"\n",
	})
	if err != nil {
		return nil, err
	}

	c3ID, err := commitStep(1_700_000_300, "chore(ops): wire automatic key rotation\n", map[string]string{
		"internal/vault.go": "package internal\n\n" +
			"func initVault() string { return rotateSecret(primaryVaultKey) }\n",
	})
	if err != nil {
		return nil, err
	}

	repo, err := repository.New(objs, sharedRefs, repository.DefaultOptions())
	if err != nil {
		return nil, err
	}

	c1Tree, err := loadBoundCommitTree(ctx, objs, c1ID)
	if err != nil {
		_ = repo.Close()
		return nil, err
	}
	c3Tree, err := loadBoundCommitTree(ctx, objs, c3ID)
	if err != nil {
		_ = repo.Close()
		return nil, err
	}

	return &seededRepo{
		repo:   repo,
		objs:   objs,
		c1ID:   c1ID,
		c2ID:   c2ID,
		c3ID:   c3ID,
		c1Tree: c1Tree,
		c3Tree: c3Tree,
	}, nil
}

func loadBoundCommitTree(ctx context.Context, objs object.Reader, commitID object.ID) (object.Tree, error) {
	obj, err := objs.Object(ctx, commitID)
	if err != nil {
		return nil, err
	}
	tree, err := obj.(object.Commit).Tree(ctx)
	if err != nil {
		return nil, err
	}
	return object.BindReader(tree, objs).(object.Tree), nil
}

func firstGrepMatch(res grep.Result) (path, token string) {
	if len(res.Files) == 0 || len(res.Files[0].Lines) == 0 {
		return "", ""
	}
	fr := res.Files[0]
	ln := fr.Lines[0]
	if len(ln.Ranges) == 0 {
		return fr.Path, ""
	}
	return fr.Path, string(ln.Bytes[ln.Ranges[0].Start:ln.Ranges[0].End])
}

func commitIDs(commits []porclog.CommitRecord) []object.ID {
	ids := make([]object.ID, len(commits))
	for i, rec := range commits {
		ids[i] = rec.ID
	}
	return ids
}

func diffPaths(diffs []diff.TreeDifference) []string {
	paths := make([]string, len(diffs))
	for i, d := range diffs {
		paths[i] = d.Path
	}
	return paths
}

func printPCREShowcase(out io.Writer, utf8 bool, outcome pcreShowcaseOutcome) {
	fmt.Fprintf(out, "regex.NewRouter + pcre-go match: %q (UTF8=%v)\n", outcome.DirectMatchText, utf8)
	fmt.Fprintf(out, "porcelain/grep lookaround hit: %s -> %q\n", outcome.GrepMatchedPath, outcome.GrepExtractedToken)
	fmt.Fprintf(out, "revision.PatternPCRE commits (excluding legacy): %d (%s)\n",
		len(outcome.FilteredCommitIDs), outcome.AuthCommitID.String()[:12])
	fmt.Fprintf(out, "pickaxe history (porcelain/log + diff/content): commits=%d paths=%v\n",
		len(outcome.PickaxeCommitIDs), outcome.DiffPickaxePaths)
}
