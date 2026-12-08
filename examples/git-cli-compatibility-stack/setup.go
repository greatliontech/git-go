package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/worktree"
)

type stackOutcome struct {
	ConditionalTag      string
	EditedConfigComment bool
	IgnoredArtifact     bool
	UserIgnoreOrigin    bool
	UnignoredException  bool
	ResolvedAttrCount   int
	CleanedBlob         string
	SmudgedWorkspace    string
	InvalidRefRejected  bool
	UnsafeIndexRejected bool
	FsckClean           bool
	FsckFindings        []fsck.Finding
	CheckedObjects      int
	CommitOneID         object.ID
	CommitTwoID         object.ID
	ParentViaTildeID    object.ID
	ReflogZeroID        object.ID
	ReflogOneID         object.ID
	ReflogDateID        object.ID
	CanonicalAuthor     object.Identity
}

type workstationFixture struct {
	rawRootDir          string
	rootDir             string
	homeDir             string
	workDir             string
	subDir              string
	editedConfigComment bool
}

func (f *workstationFixture) cleanup() {
	if f.rawRootDir != "" {
		_ = os.RemoveAll(f.rawRootDir)
	}
}

// seedWorkstationFixture creates a temporary home directory and repository on
// refs/heads/release/v1, populates global/conditional config files, and applies
// a lossless config.EditBytesContext edit preserving existing comments.
func seedWorkstationFixture(ctx context.Context) (*workstationFixture, error) {
	rawRootDir, err := os.MkdirTemp("", "gitgo-cli-compat-*")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(rawRootDir)
		}
	}()

	// Canonicalize symlinks in the temp root so safe.directory trust matches the
	// resolved path even when TMPDIR itself is a symlink.
	rootDir, err := filepath.EvalSymlinks(rawRootDir)
	if err != nil {
		return nil, err
	}

	homeDir := filepath.Join(rootDir, "home")
	workDir := filepath.Join(rootDir, "workspace", "service")
	subDir := filepath.Join(workDir, "internal", "api")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		return nil, err
	}

	releaseBranch := reference.MustNewName("refs/heads/release/v1")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Format = object.SHA256
	initOpts.InitialBranch = releaseBranch
	seededRepo, err := gitdir.Init(ctx, workDir, initOpts)
	if err != nil {
		return nil, err
	}
	if err := seededRepo.Close(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		return nil, err
	}

	globalCfgPath := filepath.Join(homeDir, ".gitconfig")
	globalRaw := fmt.Appendf(nil, "# Global workstation defaults\n[user]\n\tname = Fallback User\n\temail = fallback@example.com\n[core]\n\tautocrlf = input\n[safe]\n\tdirectory = %s\n", filepath.ToSlash(workDir))
	if err := os.WriteFile(globalCfgPath, globalRaw, 0o644); err != nil {
		return nil, err
	}
	globalIgnoreDir := filepath.Join(homeDir, ".config", "git")
	if err := os.MkdirAll(globalIgnoreDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(globalIgnoreDir, "ignore"), []byte("*.swp\n"), 0o644); err != nil {
		return nil, err
	}

	localCfgPath := filepath.Join(workDir, ".git", "config")
	existingLocal, err := os.ReadFile(localCfgPath)
	if err != nil {
		return nil, err
	}
	localOrigin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: localCfgPath}

	releaseCfgPath := filepath.Join(homeDir, "release.gitconfig")
	releaseCfg := []byte("[release]\n\tchannel = production\n[fsck]\n\tzeroPaddedFilemode = error\n")
	if err := os.WriteFile(releaseCfgPath, releaseCfg, 0o644); err != nil {
		return nil, err
	}

	// Lossless INI edit preserving comments and section headers while appending conditional includeIf.
	withComment := append([]byte("# Local repository settings\n"), existingLocal...)
	editedLocal, err := config.EditBytesContext(ctx, withComment, localOrigin, config.EditOp{
		Kind:     config.EditSet,
		Key:      config.MustNewKey("includeIf", "onbranch:release/*", "path"),
		Value:    filepath.ToSlash(releaseCfgPath),
		Selector: config.SelectAllValues(),
	})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(localCfgPath, editedLocal, 0o644); err != nil {
		return nil, err
	}

	ok = true
	return &workstationFixture{
		rawRootDir:          rawRootDir,
		rootDir:             rootDir,
		homeDir:             homeDir,
		workDir:             workDir,
		subDir:              subDir,
		editedConfigComment: bytes.HasPrefix(editedLocal, []byte("# Local repository settings\n")),
	}, nil
}

func writeRuleFixtures(ctx context.Context, ws worktree.Workspace) error {
	ruleFiles := map[string]string{
		".gitignore":     "dist/\n*.gen.go\n!keep.gen.go\n",
		".gitattributes": "*.txt text eol=lf ident\n*.go text eol=lf\n",
		".mailmap":       "Ada Lovelace <ada@example.com> <ada@laptop.local>\n",
		"notes.txt":      "release line 1\r\nId header: $Id: stale $\r\n",
		"keep.gen.go":    "package service\n",
		"drop.gen.go":    "package ignored\n",
		"editor.swp":     "swap\n",
	}
	for rel, content := range ruleFiles {
		if err := ws.WriteFile(ctx, rel, strings.NewReader(content), worktree.WriteOptions{CreateParents: true}); err != nil {
			return err
		}
	}
	return nil
}

func commitAll(
	ctx context.Context,
	wt *worktree.Worktree,
	histMode reflog.HistoryMode,
	author, committer object.Identity,
	message string,
) (object.ID, error) {
	addOpts := worktree.DefaultAddOptions()
	addOpts.All = true
	if _, err := wt.Add(ctx, addOpts); err != nil {
		return object.ID{}, err
	}
	cOpts := worktree.DefaultCommitOptions()
	cOpts.HistoryMode = histMode
	cOpts.Prepare.Author = merge.ActorFromIdentity(author)
	cOpts.Prepare.Committer = merge.ActorFromIdentity(committer)
	cOpts.Prepare.Message = []byte(message)
	res, err := wt.Commit(ctx, cOpts)
	if err != nil {
		return object.ID{}, err
	}
	return res.ID(), nil
}

func printOutcome(
	out io.Writer,
	gitDir string,
	ignDrop, ignKeep, ignSwap gitignore.Result,
	rawAuthor object.Identity,
	outcome stackOutcome,
) {
	fmt.Fprintf(out, "discovered gitdir: %s (release.channel=%s)\n", gitDir, outcome.ConditionalTag)
	fmt.Fprintf(out, "ignore rules: drop.gen.go=%v (%s:%d), keep.gen.go=%v, editor.swp=%v\n",
		ignDrop.Ignored, ignDrop.Origin.Source, ignDrop.Origin.Line, ignKeep.Ignored, ignSwap.Ignored)
	fmt.Fprintf(out, "clean filter normalized CRLF & collapsed $Id$: %q\n", outcome.CleanedBlob)
	fmt.Fprintf(out, "smudge filter expanded $Id$: %q\n", outcome.SmudgedWorkspace)
	fmt.Fprintf(out, "admission & fsck: badRefRejected=%v badIndexRejected=%v fsckClean=%v checked=%d\n",
		outcome.InvalidRefRejected, outcome.UnsafeIndexRejected, outcome.FsckClean, outcome.CheckedObjects)
	fmt.Fprintf(out, "revparse: HEAD@{0}=%s HEAD~1=%s HEAD@{1}=%s HEAD@{date}=%s\n",
		outcome.ReflogZeroID.String()[:12], outcome.ParentViaTildeID.String()[:12],
		outcome.ReflogOneID.String()[:12], outcome.ReflogDateID.String()[:12])
	fmt.Fprintf(out, "mailmap: %s <%s> -> %s <%s>\n",
		rawAuthor.Name, rawAuthor.Email, outcome.CanonicalAuthor.Name, outcome.CanonicalAuthor.Email)
}
