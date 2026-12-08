package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/revision"
)

// ExternalStrategyOptions configures [NewExternalStrategy].
type ExternalStrategyOptions struct {
	Name            string
	StrategyOptions []string
	Origin          config.Origin
	Authorizer      host.ProgramAuthorizer
	Runner          host.ProgramRunner
	GitDir          string
	ObjectDirs      []string
	Env             []string
	ScratchRoot     string
}

// DefaultExternalStrategyOptions returns baseline zero-value [ExternalStrategyOptions].
func DefaultExternalStrategyOptions() ExternalStrategyOptions {
	return ExternalStrategyOptions{}
}

// BuildExternalStrategyArgs formats the subprocess argument vector passed to
// `git-merge-<name>`: ordered `--<opt>` strategy options, base commit hex IDs
// (or empty-tree hex for nil bases), `"--"`, headLabel, and remote head hex
// IDs.
func BuildExternalStrategyArgs(
	format object.Format,
	strategyOptions []string,
	bases []object.Commit,
	headLabel string,
	remotes []object.Commit,
) ([]string, error) {
	if !format.Valid() {
		format = object.SHA1
	}
	emptyTree, err := object.NewTree(context.Background(), format, nil)
	if err != nil {
		return nil, err
	}
	emptyHex := strings.ToLower(emptyTree.ID().String())

	args := make([]string, 0, len(strategyOptions)+len(bases)+2+len(remotes))
	for _, opt := range strategyOptions {
		trimmed := strings.TrimPrefix(opt, "--")
		args = append(args, "--"+trimmed)
	}
	for _, b := range bases {
		if b == nil {
			args = append(args, emptyHex)
		} else {
			args = append(args, strings.ToLower(b.ID().String()))
		}
	}
	args = append(args, "--")
	if headLabel == "" {
		headLabel = "HEAD"
	}
	args = append(args, headLabel)
	for _, r := range remotes {
		if r == nil {
			args = append(args, emptyHex)
		} else {
			args = append(args, strings.ToLower(r.ID().String()))
		}
	}
	return args, nil
}

type externalStrategy struct {
	opts ExternalStrategyOptions
}

// NewExternalStrategy constructs a [merge.Strategy] invoking an external
// `git-merge-<name>` program inside a private operation-owned scratch index,
// worktree, and loose-object overlay so the caller's live index, worktree, and
// object store remain unmodified.
func NewExternalStrategy(opts ExternalStrategyOptions) merge.Strategy {
	cp := opts
	cp.StrategyOptions = slices.Clone(opts.StrategyOptions)
	cp.ObjectDirs = slices.Clone(opts.ObjectDirs)
	cp.Env = slices.Clone(opts.Env)
	return externalStrategy{opts: cp}
}

func (s externalStrategy) Name() string { return s.opts.Name }

func (s externalStrategy) Merge(ctx context.Context, objs object.Reader, req merge.StrategyRequest) (merge.StrategyResult, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in ExternalStrategy.Merge is misuse")
	}
	if s.opts.Name == "" || strings.IndexByte(s.opts.Name, '/') >= 0 || strings.IndexByte(s.opts.Name, 0) >= 0 {
		return merge.StrategyResult{}, &merge.InvalidMergeOptionsError{
			Option: "Strategy",
			Value:  s.opts.Name,
			Reason: "external merge strategy name must be non-empty and slash/NUL-free",
		}
	}
	if req.Ours == nil {
		return merge.StrategyResult{}, &merge.InvalidMergeOptionsError{
			Option: "Ours",
			Reason: "ours commit must not be nil",
		}
	}
	format := req.Ours.Format()
	if !format.Valid() {
		return merge.StrategyResult{}, &object.InvalidIDError{Format: format}
	}
	for i, h := range req.Heads {
		if h == nil {
			return merge.StrategyResult{}, &merge.InvalidMergeOptionsError{
				Option: fmt.Sprintf("Heads[%d]", i),
				Reason: "remote head commit must not be nil",
			}
		}
		if h.Format() != format {
			return merge.StrategyResult{}, &object.FormatMismatchError{Expected: format, Actual: h.Format(), ID: h.ID()}
		}
	}
	if err := ctx.Err(); err != nil {
		return merge.StrategyResult{}, err
	}

	progName := "git-merge-" + s.opts.Name

	// Resolve common merge bases when req.Options.Bases was omitted and a single
	// remote head is supplied.
	bases := slices.Clone(req.Options.Bases)
	if len(bases) == 0 && len(req.Heads) == 1 && objs != nil {
		oursBound := object.BindReader(req.Ours, objs).(object.Commit)
		theirsBound := object.BindReader(req.Heads[0], objs).(object.Commit)
		foundBases, bErr := revision.MergeBases(ctx, oursBound, theirsBound)
		if bErr != nil {
			return merge.StrategyResult{}, bErr
		}
		bases = foundBases.Bases
	}

	headLabel := req.Options.Tree.OursLabel
	if headLabel == "" || s.opts.GitDir == "" {
		headLabel = "HEAD"
	}
	args, err := BuildExternalStrategyArgs(format, s.opts.StrategyOptions, bases, headLabel, req.Heads)
	if err != nil {
		return merge.StrategyResult{}, err
	}

	// Verify external program permission BEFORE creating scratch directories.
	authProbe := host.ProgramRequest{
		Program: progName,
		Role:    host.RoleMergeStrategy,
		Args:    slices.Clone(args),
		Env:     slices.Clone(s.opts.Env),
		Origin:  s.opts.Origin,
	}
	if err := checkMergeProgramAuth(ctx, authProbe, s.opts.Authorizer, s.opts.Runner, ""); err != nil {
		return merge.StrategyResult{}, err
	}

	// Obtain candidate starting tree from ScratchContext or Ours.Tree.
	var startTree object.Tree
	if req.ScratchContext != nil {
		cand, cErr := req.ScratchContext.CandidateTree(ctx)
		if cErr != nil {
			return merge.StrategyResult{}, cErr
		}
		startTree = cand
	} else {
		oursBound := req.Ours
		if objs != nil {
			oursBound = object.BindReader(req.Ours, objs).(object.Commit)
		}
		ot, tErr := oursBound.Tree(ctx)
		if tErr != nil {
			return merge.StrategyResult{}, tErr
		}
		startTree = ot
	}
	if startTree != nil && objs != nil && object.BoundReader(startTree) == nil {
		startTree = object.BindReader(startTree, objs).(object.Tree)
	}

	effScratchRoot := resolveIsolatedTempDir(s.opts.ScratchRoot, s.opts.GitDir, s.opts.Env)
	if effScratchRoot == "" {
		return merge.StrategyResult{}, &merge.StorageFailureError{
			Operation: "create-scratch",
			Cause:     errors.New("no isolated ScratchRoot, GitDir, or TMPDIR/TMP/TEMP in Env configured"),
		}
	}
	scratchDir, err := os.MkdirTemp(effScratchRoot, ".gitgo_strategy_*")
	if err != nil {
		return merge.StrategyResult{}, &merge.StorageFailureError{
			Operation: "create-scratch",
			Cause:     err,
		}
	}
	cleanupScratch := func() error {
		if rmErr := fsio.RemoveTreeNoFollow(context.Background(), scratchDir, nil); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return &merge.StorageFailureError{
				Operation:     "cleanup-scratch",
				RetainedPaths: []string{scratchDir},
				Cause:         rmErr,
			}
		}
		return nil
	}

	cleanupAndRetained := func() []string {
		if cleanupScratch() != nil {
			return []string{scratchDir}
		}
		return nil
	}

	workDir := filepath.Join(scratchDir, "work")
	indexFile := filepath.Join(scratchDir, "index")
	scratchObjectsDir := filepath.Join(scratchDir, "objects")
	for _, sub := range []string{workDir, filepath.Join(scratchObjectsDir, "info"), filepath.Join(scratchObjectsDir, "pack")} {
		if mErr := os.MkdirAll(sub, 0o755); mErr != nil {
			return merge.StrategyResult{}, &merge.StorageFailureError{
				Operation:     "mkdir-scratch",
				RetainedPaths: cleanupAndRetained(),
				Cause:         mErr,
			}
		}
	}
	var altDirs []string
	if s.opts.GitDir != "" {
		if absGitDir, absErr := filepath.Abs(s.opts.GitDir); absErr == nil {
			altDirs = append(altDirs, filepath.Join(absGitDir, "objects"))
		}
	}
	for _, od := range s.opts.ObjectDirs {
		if od == "" {
			continue
		}
		if absOD, absErr := filepath.Abs(od); absErr == nil {
			altDirs = append(altDirs, absOD)
		} else {
			altDirs = append(altDirs, od)
		}
	}
	if s.opts.GitDir == "" {
		if gErr := initScratchGitSkeleton(scratchDir, format, req.Ours.ID()); gErr != nil {
			var sf *merge.StorageFailureError
			if errors.As(gErr, &sf) && sf != nil {
				sf.RetainedPaths = cleanupAndRetained()
			} else {
				_ = cleanupScratch()
			}
			return merge.StrategyResult{}, gErr
		}
	}
	if len(altDirs) > 0 {
		altPath := filepath.Join(scratchObjectsDir, "info", "alternates")
		if wErr := fsio.WriteFileNoFollow(altPath, []byte(strings.Join(altDirs, "\n")+"\n"), 0o644); wErr != nil {
			return merge.StrategyResult{}, &merge.StorageFailureError{
				Operation:     "write-scratch-alternates",
				RetainedPaths: cleanupAndRetained(),
				Cause:         wErr,
			}
		}
	} else {
		if mErr := materializeScratchObjects(ctx, format, objs, scratchDir, scratchObjectsDir, bases, req.Ours, req.Heads, startTree); mErr != nil {
			var sf *merge.StorageFailureError
			if errors.As(mErr, &sf) && sf != nil {
				sf.RetainedPaths = cleanupAndRetained()
			} else {
				_ = cleanupScratch()
			}
			return merge.StrategyResult{}, mErr
		}
	}

	if err := materializeScratchContext(ctx, format, startTree, indexFile, workDir); err != nil {
		var sf *merge.StorageFailureError
		if errors.As(err, &sf) && sf != nil {
			sf.RetainedPaths = cleanupAndRetained()
		} else {
			_ = cleanupScratch()
		}
		return merge.StrategyResult{}, err
	}

	envVars := filterEnvKeys(s.opts.Env, "GIT_INDEX_FILE", "GIT_WORK_TREE", "GIT_OBJECT_DIRECTORY", "GIT_DIR")
	envVars = append(envVars,
		"GIT_INDEX_FILE="+indexFile,
		"GIT_WORK_TREE="+workDir,
		"GIT_OBJECT_DIRECTORY="+scratchObjectsDir,
	)
	if s.opts.GitDir != "" {
		if absGit, aErr := filepath.Abs(s.opts.GitDir); aErr == nil {
			envVars = append(envVars, "GIT_DIR="+absGit)
		} else {
			envVars = append(envVars, "GIT_DIR="+s.opts.GitDir)
		}
	} else {
		envVars = append(envVars, "GIT_DIR="+scratchDir)
	}

	execReq := host.ProgramRequest{
		Program:    progName,
		Role:       host.RoleMergeStrategy,
		Args:       args,
		WorkingDir: workDir,
		Env:        envVars,
		Origin:     s.opts.Origin,
	}
	res, runErr := s.opts.Runner.RunProgram(ctx, execReq)
	if errors.Is(runErr, host.ErrProgramRefused) {
		cErr := cleanupScratch()
		if cErr != nil {
			return merge.StrategyResult{}, cErr
		}
		return merge.StrategyResult{}, wrapMergeProgramRefusal(progName, host.RoleMergeStrategy, "", runErr)
	}
	if err := ctx.Err(); err != nil {
		if cErr := cleanupScratch(); cErr != nil {
			return merge.StrategyResult{}, cErr
		}
		return merge.StrategyResult{}, err
	}

	diag := strings.TrimSpace(string(res.Stderr))
	if diag == "" {
		diag = strings.TrimSpace(string(res.Stdout))
	}

	// Invocation failure (ExitCode < 0) fails as StrategyFailedError.
	if res.ExitCode < 0 || (runErr != nil && res.ExitCode == 0) {
		cErr := cleanupScratch()
		if cErr != nil {
			return merge.StrategyResult{}, cErr
		}
		return merge.StrategyResult{}, &merge.StrategyFailedError{
			Strategies:  []string{s.opts.Name},
			ExitCode:    res.ExitCode,
			HasExitCode: true,
			Diagnostic:  diag,
			Cause:       cmpError(runErr, fmt.Errorf("%s failed", progName)),
		}
	}
	// Exit status >= 2 means strategy declined to handle the merge.
	if res.ExitCode >= 2 {
		if cErr := cleanupScratch(); cErr != nil {
			return merge.StrategyResult{}, cErr
		}
		return merge.StrategyResult{
			Status:     merge.StrategyNotHandled,
			Diagnostic: diag,
		}, nil
	}

	status := merge.StrategyClean
	if res.ExitCode == 1 {
		status = merge.StrategyConflicted
	}

	treeRes, importErr := collectScratchStrategyResult(ctx, format, s.opts.Name, objs, indexFile, workDir, scratchObjectsDir, status)
	cleanErr := cleanupScratch()
	if importErr != nil {
		if cleanErr != nil {
			return merge.StrategyResult{}, cleanErr
		}
		return merge.StrategyResult{}, importErr
	}
	if cleanErr != nil {
		return merge.StrategyResult{}, cleanErr
	}

	return merge.StrategyResult{
		Status:     status,
		Diagnostic: diag,
		CommitMergeResult: merge.CommitMergeResult{
			TreeResult: treeRes,
			Bases:      bases,
		},
	}, nil
}

func filterEnvKeys(env []string, dropKeys ...string) []string {
	out := make([]string, 0, len(env)+len(dropKeys))
	for _, kv := range env {
		eq := strings.IndexByte(kv, '=')
		key := kv
		if eq >= 0 {
			key = kv[:eq]
		}
		if slices.Contains(dropKeys, key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func materializeScratchContext(
	ctx context.Context,
	format object.Format,
	startTree object.Tree,
	indexFile string,
	workDir string,
) error {
	idx := index.New(format)
	if startTree != nil {
		if err := idx.LoadTree(ctx, startTree); err != nil {
			return err
		}
		for _, ent := range idx.Entries() {
			if err := ctx.Err(); err != nil {
				return err
			}
			dest := filepath.Join(workDir, filepath.FromSlash(ent.Path))
			if mErr := os.MkdirAll(filepath.Dir(dest), 0o755); mErr != nil {
				return &merge.StorageFailureError{Operation: "materialize-scratch", Cause: mErr}
			}
			switch ent.Mode {
			case object.ModeRegular, object.ModeExecutable:
				data, rErr := readBlobBytesFromTree(ctx, startTree, ent.ID)
				if rErr != nil {
					return rErr
				}
				perm := os.FileMode(0o644)
				if ent.Mode == object.ModeExecutable {
					perm = 0o755
				}
				if wErr := fsio.WriteFileNoFollow(dest, data, perm); wErr != nil {
					return &merge.StorageFailureError{Operation: "materialize-scratch", Cause: wErr}
				}
			case object.ModeSymlink:
				data, rErr := readBlobBytesFromTree(ctx, startTree, ent.ID)
				if rErr != nil {
					return rErr
				}
				if sErr := os.Symlink(string(data), dest); sErr != nil {
					return &merge.StorageFailureError{Operation: "materialize-scratch", Cause: sErr}
				}
			case object.ModeGitlink:
				if mErr := os.MkdirAll(dest, 0o755); mErr != nil {
					return &merge.StorageFailureError{Operation: "materialize-scratch", Cause: mErr}
				}
			}
		}
	}
	idxBytes, encErr := dirc.Encode(idx, dirc.EncodeOptions{})
	if encErr != nil {
		return encErr
	}
	if wErr := fsio.WriteFileNoFollow(indexFile, idxBytes, 0o644); wErr != nil {
		return &merge.StorageFailureError{Operation: "write-scratch-index", Cause: wErr}
	}
	return nil
}

func readBlobBytesFromTree(ctx context.Context, t object.Tree, id object.ID) ([]byte, error) {
	r := object.BoundReader(t)
	if r == nil {
		return nil, &object.MissingObjectError{ID: id}
	}
	obj, err := r.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	rc, err := obj.Open(ctx)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	_, rErr := buf.ReadFrom(rc)
	cErr := rc.Close()
	if err := errors.Join(rErr, cErr); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type strategyMemStore struct {
	format object.Format
	base   object.Reader
	inMem  map[object.ID]object.Object
}

func newStrategyMemStore(format object.Format, base object.Reader) *strategyMemStore {
	return &strategyMemStore{
		format: format,
		base:   base,
		inMem:  make(map[object.ID]object.Object),
	}
}

func (s *strategyMemStore) Format() object.Format { return s.format }

func (s *strategyMemStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if _, ok := s.inMem[id]; ok {
		return true, nil
	}
	if s.base == nil {
		return false, nil
	}
	if c, ok := object.UnwrapAs[object.Checker](s.base); ok {
		return c.Has(ctx, id)
	}
	_, err := s.base.Object(ctx, id)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, object.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func (s *strategyMemStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if obj, ok := s.inMem[id]; ok {
		return obj, nil
	}
	if s.base == nil {
		return nil, &object.MissingObjectError{ID: id}
	}
	obj, err := s.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, s), nil
}

func (s *strategyMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, objs...)
	if err != nil {
		return err
	}
	for _, b := range batch {
		lazy, lErr := object.NewLazyObject(b.Object.ID(), b.Kind, object.NewBytesContent(b.Data), s)
		if lErr != nil {
			return lErr
		}
		s.inMem[b.Object.ID()] = lazy
	}
	return nil
}

func initScratchGitSkeleton(scratchDir string, format object.Format, oursID object.ID) error {
	if err := os.MkdirAll(filepath.Join(scratchDir, "refs", "heads"), 0o755); err != nil {
		return &merge.StorageFailureError{
			Operation: "mkdir-scratch-refs",
			Cause:     err,
		}
	}
	headBytes := []byte("ref: refs/heads/main\n")
	if oursID.IsSet() && !oursID.IsNull() {
		headBytes = []byte(strings.ToLower(oursID.String()) + "\n")
	}
	if err := fsio.WriteFileNoFollow(filepath.Join(scratchDir, "HEAD"), headBytes, 0o644); err != nil {
		return &merge.StorageFailureError{
			Operation: "write-scratch-head",
			Cause:     err,
		}
	}
	cfgText := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n"
	if format == object.SHA256 {
		cfgText = "[core]\n\trepositoryformatversion = 1\n\tfilemode = true\n[extensions]\n\tobjectformat = sha256\n"
	}
	if err := fsio.WriteFileNoFollow(filepath.Join(scratchDir, "config"), []byte(cfgText), 0o644); err != nil {
		return &merge.StorageFailureError{
			Operation: "write-scratch-config",
			Cause:     err,
		}
	}
	return nil
}

func materializeScratchObjects(
	ctx context.Context,
	format object.Format,
	objs object.Reader,
	scratchDir string,
	scratchObjectsDir string,
	bases []object.Commit,
	ours object.Commit,
	heads []object.Commit,
	startTree object.Tree,
) error {
	visited := make(map[object.ID]struct{})
	var queue []object.Object
	enqueue := func(o object.Object) {
		if o == nil || !o.ID().IsSet() {
			return
		}
		if _, dup := visited[o.ID()]; dup {
			return
		}
		if objs != nil && object.BoundReader(o) == nil {
			o = object.BindReader(o, objs)
		}
		visited[o.ID()] = struct{}{}
		queue = append(queue, o)
	}

	if emptyTree, err := object.NewTree(ctx, format, nil); err == nil {
		enqueue(emptyTree)
	}
	for _, b := range bases {
		enqueue(b)
	}
	enqueue(ours)
	for _, h := range heads {
		enqueue(h)
	}
	enqueue(startTree)

	writeLoose := func(o object.Object) error {
		rc, err := o.Open(ctx)
		if err != nil {
			return err
		}
		payload, rErr := io.ReadAll(rc)
		cErr := rc.Close()
		if err := errors.Join(rErr, cErr); err != nil {
			return err
		}
		encoded, err := loose.EncodeBytes(o.Kind(), payload)
		if err != nil {
			return err
		}
		hex := strings.ToLower(o.ID().String())
		shardDir := filepath.Join(scratchObjectsDir, hex[:2])
		if err := os.MkdirAll(shardDir, 0o755); err != nil {
			return &merge.StorageFailureError{
				Operation:     "mkdir-scratch-loose",
				RetainedPaths: []string{scratchDir},
				Cause:         err,
			}
		}
		if err := fsio.WriteFileNoFollow(filepath.Join(shardDir, hex[2:]), encoded, 0o444); err != nil {
			return &merge.StorageFailureError{
				Operation:     "write-scratch-loose",
				RetainedPaths: []string{scratchDir},
				Cause:         err,
			}
		}
		return nil
	}

	loadAndEnqueue := func(id object.ID) error {
		if objs == nil || !id.IsSet() {
			return nil
		}
		if _, dup := visited[id]; dup {
			return nil
		}
		loaded, err := objs.Object(ctx, id)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				return nil
			}
			return err
		}
		enqueue(loaded)
		return nil
	}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		cur := queue[0]
		queue = queue[1:]
		if err := writeLoose(cur); err != nil {
			return err
		}
		switch typed := cur.(type) {
		case object.Commit:
			tr, tErr := typed.Tree(ctx)
			if tErr != nil {
				return tErr
			}
			if tr != nil {
				if err := loadAndEnqueue(tr.ID()); err != nil {
					return err
				}
			}
			parents, pErr := typed.Parents(ctx)
			if pErr != nil {
				return pErr
			}
			for _, p := range parents {
				if err := loadAndEnqueue(p.ID()); err != nil {
					return err
				}
			}
		case object.Tree:
			entries, eErr := typed.Entries(ctx)
			if eErr != nil {
				return eErr
			}
			for _, entry := range entries {
				if entry.Mode() == object.ModeGitlink {
					continue
				}
				if err := loadAndEnqueue(entry.TargetID()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func importScratchLooseObjects(ctx context.Context, format object.Format, scratchObjectsDir string, mem *strategyMemStore) error {
	return filepath.WalkDir(scratchObjectsDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return nil
		}
		rel, rErr := filepath.Rel(scratchObjectsDir, p)
		if rErr != nil {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != format.HexSize()-2 {
			return nil
		}
		id, pErr := object.ParseID(format, parts[0]+parts[1])
		if pErr != nil {
			return nil
		}
		_, rawFile, fErr := fsio.ReadNonDir(p)
		if fErr != nil {
			return fErr
		}
		kind, size, hErr := loose.ReadHeaderFrom(bytes.NewReader(rawFile), id, p)
		if hErr != nil {
			return hErr
		}
		rc, oErr := loose.OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(rawFile)), id, p, kind, size)
		if oErr != nil {
			return oErr
		}
		payload, rdErr := io.ReadAll(rc)
		clErr := rc.Close()
		if err := errors.Join(rdErr, clErr); err != nil {
			return err
		}
		lazy, lErr := object.NewLazyObject(id, kind, object.NewBytesContent(payload), mem)
		if lErr != nil {
			return lErr
		}
		mem.inMem[id] = lazy
		return nil
	})
}

func collectScratchStrategyResult(
	ctx context.Context,
	format object.Format,
	strategyName string,
	objs object.Reader,
	indexFile string,
	workDir string,
	scratchObjectsDir string,
	status merge.StrategyStatus,
) (merge.TreeResult, error) {
	_, rawIndex, err := fsio.ReadNonDir(indexFile)
	if err != nil {
		return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strategyName,
			Check:  "index_read",
			Detail: "external strategy did not leave a readable index file",
			Cause:  err,
		}
	}
	dec, err := dirc.DecodeDetailed(rawIndex, dirc.DecodeOptions{
		Format: format,
		File:   "index",
	})
	if err != nil || dec.Index == nil {
		return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strategyName,
			Check:  "index_decode",
			Detail: "external strategy produced a malformed or split index",
			Cause:  err,
		}
	}

	mem := newStrategyMemStore(format, objs)
	if err := importScratchLooseObjects(ctx, format, scratchObjectsDir, mem); err != nil {
		return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strategyName,
			Check:  "loose_objects",
			Detail: err.Error(),
			Cause:  err,
		}
	}

	// Ensure every referenced blob in the index is present in mem (importing from
	// the confined scratch worktree if an external script wrote the file/symlink
	// and updated the index without writing a loose object, refusing any symlink
	// escape outside workDir).
	var scratchTree *filetree.OSTree
	defer func() {
		if scratchTree != nil {
			_ = scratchTree.Close()
		}
	}()
	for _, ent := range dec.Index.Entries() {
		if ent.Mode == object.ModeGitlink {
			continue
		}
		has, hErr := mem.Has(ctx, ent.ID)
		if hErr != nil {
			return merge.TreeResult{}, hErr
		}
		if !has {
			if scratchTree == nil {
				var oErr error
				scratchTree, oErr = filetree.OpenOS(workDir, filetree.OSOptions{})
				if oErr != nil {
					return merge.TreeResult{}, &merge.StorageFailureError{
						Operation:     "open-scratch-worktree",
						RetainedPaths: []string{workDir},
						Cause:         oErr,
					}
				}
			}
			var data []byte
			var rErr error
			if ent.Mode == object.ModeSymlink {
				var target string
				target, rErr = scratchTree.Readlink(ctx, ent.Path)
				if rErr == nil {
					data = []byte(target)
				}
			} else {
				data, rErr = scratchTree.ReadFile(ctx, ent.Path)
			}
			if errors.Is(rErr, filetree.ErrOutsideRoot) {
				return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
					Role:   "strategy",
					Seam:   strategyName,
					Path:   ent.Path,
					Check:  "confined_scratch_path",
					Detail: rErr.Error(),
					Cause:  rErr,
				}
			}
			if rErr == nil {
				b, bErr := object.NewBlob(ctx, format, object.NewBytesContent(data))
				if bErr == nil && b.ID() == ent.ID {
					mem.inMem[b.ID()] = object.BindReader(b, mem)
					has = true
				}
			}
		}
		if !has {
			return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
				Role:   "strategy",
				Seam:   strategyName,
				Path:   ent.Path,
				Check:  "missing_blob",
				Detail: fmt.Sprintf("index entry %q references unavailable object %s", ent.Path, ent.ID),
			}
		}
	}

	conflictedPaths := dec.Index.ConflictedPaths()
	if status == merge.StrategyClean && len(conflictedPaths) > 0 {
		return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strategyName,
			Path:   conflictedPaths[0],
			Check:  "clean_with_unmerged_index",
			Detail: "external strategy exited 0 (clean) while leaving unmerged index stages",
		}
	}
	if status == merge.StrategyConflicted && len(conflictedPaths) == 0 {
		return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strategyName,
			Check:  "conflicted_without_unmerged_index",
			Detail: "external strategy exited 1 (conflicted) without recording unmerged index stages",
		}
	}

	var conflicts []merge.Conflict
	var notices []merge.Notice
	for _, p := range conflictedPaths {
		pEntries := dec.Index.PathEntries(p)
		var c merge.Conflict
		c.Path = p
		for _, pe := range pEntries {
			se := &merge.StageEntry{
				Path: pe.Path,
				Mode: pe.Mode,
				ID:   pe.ID,
			}
			switch pe.Stage {
			case index.StageBase:
				c.Base = se
			case index.StageOurs:
				c.Ours = se
			case index.StageTheirs:
				c.Theirs = se
			}
		}
		switch {
		case c.Base != nil && (c.Ours == nil || c.Theirs == nil):
			c.Kind = merge.ConflictModifyDelete
			notices = append(notices, merge.Notice{Type: merge.NoticeConflictModifyDelete, Paths: []string{p}})
		case isMetadataStageConflict(c.Base, c.Ours, c.Theirs):
			c.Kind = merge.ConflictMetadata
			notices = append(notices, selectMetadataConflictNotice(p, c.Ours, c.Theirs))
		case c.Base == nil && c.Ours != nil && c.Theirs != nil:
			c.Kind = merge.ConflictAddAdd
			notices = append(notices, merge.Notice{Type: merge.NoticeConflictContents, Paths: []string{p}})
		default:
			c.Kind = merge.ConflictBothModified
			notices = append(notices, merge.Notice{Type: merge.NoticeConflictContents, Paths: []string{p}})
		}
		conflicts = append(conflicts, c)
	}

	// Build partial/complete stage-0 tree from settled entries.
	stage0Only := index.New(format)
	for _, ent := range dec.Index.Entries() {
		if ent.Stage != index.StageMerged {
			continue
		}
		if sErr := stage0Only.Set(ent); sErr != nil {
			return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
				Role:   "strategy",
				Seam:   strategyName,
				Path:   ent.Path,
				Check:  "stage0_entry",
				Detail: sErr.Error(),
				Cause:  sErr,
			}
		}
	}
	resTree, bErr := stage0Only.BuildTree(ctx, mem)
	if bErr != nil {
		return merge.TreeResult{}, &merge.InvalidSeamAnswerError{
			Role:   "strategy",
			Seam:   strategyName,
			Check:  "build_tree",
			Detail: bErr.Error(),
			Cause:  bErr,
		}
	}
	resTree = object.BindReader(resTree, mem).(object.Tree)

	return merge.TreeResult{
		Tree:      resTree,
		Conflicts: conflicts,
		Notices:   notices,
	}, nil
}

func isMetadataStageConflict(base, ours, theirs *merge.StageEntry) bool {
	for _, s := range []*merge.StageEntry{base, ours, theirs} {
		if s != nil && (s.Mode == object.ModeSymlink || s.Mode == object.ModeGitlink) {
			return true
		}
	}
	if ours != nil && theirs != nil && ours.Mode != theirs.Mode {
		return true
	}
	return false
}

func selectMetadataConflictNotice(path string, ours, theirs *merge.StageEntry) merge.Notice {
	if (ours != nil && ours.Mode == object.ModeGitlink) || (theirs != nil && theirs.Mode == object.ModeGitlink) {
		return merge.Notice{Type: merge.NoticeConflictSubmodule, Paths: []string{path}}
	}
	if ours != nil && theirs != nil && ours.Mode != theirs.Mode {
		return merge.Notice{Type: merge.NoticeConflictDistinctModes, Paths: []string{path}}
	}
	return merge.Notice{Type: merge.NoticeConflictContents, Paths: []string{path}}
}
