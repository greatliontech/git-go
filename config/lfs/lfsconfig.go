package lfs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lfs"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

const (
	lfsConfigFileName     = ".lfsconfig"
	maxFetchHeadLineBytes = 65536
)

// IgnoredConfigKeyFinding records an in-tree `.lfsconfig` entry whose key was
// rejected by [IsAdmittedLFSConfigKey] without failing translation or granting
// program/carrier permission.
type IgnoredConfigKeyFinding struct {
	Key    config.Key
	RawKey string
	Origin config.Origin
	Reason string
}

// SourceOptions configures [Load] using plain scalar and narrow interface
// fields paired with [DefaultSourceOptions].
type SourceOptions struct {
	ExplicitTree     object.Tree
	ExplicitFileTree filetree.Reader
	Bare             bool
	Worktree         filetree.Reader
	Index            index.Reader
	References       reference.Reader
	Objects          object.Reader
}

// DefaultSourceOptions returns zero-valued [SourceOptions].
func DefaultSourceOptions() SourceOptions {
	return SourceOptions{}
}

// Loaded holds the admitted configuration entries and rejected-key findings
// loaded from a single root `.lfsconfig` source.
type Loaded struct {
	Entries     []config.Entry
	IgnoredKeys []IgnoredConfigKeyFinding
	SourceName  string
	Found       bool
}

// CanonicalDotKey formats `k` into its dot-separated canonical spelling
// preserving subsection case (`section.subsection.name` when `k.HasSubsection()`,
// otherwise `section.name`).
func CanonicalDotKey(k config.Key) string {
	if k.HasSubsection() {
		return k.Section() + "." + k.Subsection() + "." + k.Name()
	}
	return k.Section() + "." + k.Name()
}

// IsAdmittedLFSConfigKey splits `k` at every dot and applies the exact
// first-matching-case `.lfsconfig` key admission filter:
//  1. 4-part `lfs.extension.<name>.<property>` keys only when `<name> != ""`
//     and `<property> == "priority"`;
//  2. Keys beginning `remote.` with part count != 3, or with 3 parts ending in
//     `lfsurl`;
//  3. Other keys with > 2 parts ending in `access`;
//  4. Exact 2-part `lfs.url`, `lfs.pushurl`, `lfs.fetchinclude`,
//     `lfs.fetchexclude`, `lfs.locksverify`, `lfs.gitprotocol`,
//     `lfs.allowincompletepush`, and `lfs.skipdownloaderrors`.
func IsAdmittedLFSConfigKey(k config.Key) (canon string, admitted bool) {
	canon = CanonicalDotKey(k)
	parts := strings.Split(canon, ".")
	if len(parts) < 2 {
		return canon, false
	}

	// Case 1: four-part `lfs.extension.<name>.<property>` keys only for `priority`.
	if len(parts) == 4 && parts[0] == "lfs" && parts[1] == "extension" {
		return canon, parts[2] != "" && parts[3] == "priority"
	}

	// Case 2: keys beginning `remote.` with part count != 3, or 3 parts ending in `lfsurl`.
	if parts[0] == "remote" {
		if len(parts) != 3 {
			return canon, true
		}
		return canon, parts[2] == "lfsurl"
	}

	// Case 3: other keys with > 2 parts and final part `access`.
	if len(parts) > 2 {
		return canon, parts[len(parts)-1] == "access"
	}

	// Case 4: exact 2-part allowlist.
	switch canon {
	case "lfs.url",
		"lfs.pushurl",
		"lfs.fetchinclude",
		"lfs.fetchexclude",
		"lfs.locksverify",
		"lfs.gitprotocol",
		"lfs.allowincompletepush",
		"lfs.skipdownloaderrors":
		return canon, true
	default:
		return canon, false
	}
}

// Load selects and parses root `.lfsconfig` without following symbolic links,
// without expanding `include.*` / `includeIf.*`, and without granting program
// or carrier execution permission.
func Load(ctx context.Context, opts SourceOptions) (Loaded, error) {
	if ctx == nil {
		panic("config/lfs: nil context.Context in Load is misuse")
	}
	if opts.ExplicitTree != nil && opts.ExplicitFileTree != nil {
		return Loaded{}, &lfs.InvalidOptionsError{
			Op:     "load-lfsconfig",
			Option: "ExplicitTree",
			Reason: "at most one of ExplicitTree or ExplicitFileTree may be supplied",
		}
	}
	if err := ctx.Err(); err != nil {
		return Loaded{}, err
	}

	raw, sourceName, found, err := selectLFSConfigBytes(ctx, opts)
	if err != nil || !found {
		return Loaded{}, err
	}

	origin := config.Origin{
		Scope: config.ScopeLocal,
		Name:  sourceName,
	}
	src, pErr := config.Parse(raw, origin)
	if pErr != nil {
		return Loaded{}, pErr
	}
	view, vErr := config.NewView(src)
	if vErr != nil {
		return Loaded{}, vErr
	}
	allEntries, _ := view.Entries()

	out := Loaded{
		SourceName: sourceName,
		Found:      true,
	}
	for _, entry := range allEntries {
		canon, ok := IsAdmittedLFSConfigKey(entry.Key)
		if !ok {
			out.IgnoredKeys = append(out.IgnoredKeys, IgnoredConfigKeyFinding{
				Key:    entry.Key,
				RawKey: canon,
				Origin: entry.Origin,
				Reason: "key is not admitted from in-tree .lfsconfig",
			})
			continue
		}
		out.Entries = append(out.Entries, entry)
	}
	return out, nil
}

func selectLFSConfigBytes(ctx context.Context, opts SourceOptions) (raw []byte, sourceName string, found bool, err error) {
	// 1. Explicit overrides (`ExplicitFileTree` or `ExplicitTree`).
	if opts.ExplicitFileTree != nil {
		b, ok, rErr := readRegularNoSymlinkFromFileTree(ctx, opts.ExplicitFileTree, lfsConfigFileName)
		if rErr != nil {
			return nil, "", false, rErr
		}
		if ok {
			return b, "filetree:.lfsconfig", true, nil
		}
		return nil, "", false, nil
	}
	if opts.ExplicitTree != nil {
		b, ok, rErr := readRegularNoSymlinkFromObjectTree(ctx, opts.ExplicitTree, opts.Objects, lfsConfigFileName)
		if rErr != nil {
			return nil, "", false, rErr
		}
		if ok {
			return b, "tree:.lfsconfig", true, nil
		}
		return nil, "", false, nil
	}

	// 2. Default order: when `!Bare`, worktree -> index -> HEAD; when `Bare`, HEAD
	// only.
	if !opts.Bare {
		if opts.Worktree != nil {
			b, ok, rErr := readRegularNoSymlinkFromFileTree(ctx, opts.Worktree, lfsConfigFileName)
			if rErr != nil {
				return nil, "", false, rErr
			}
			if ok {
				return b, "worktree:.lfsconfig", true, nil
			}
		}
		if opts.Index != nil {
			b, ok, rErr := readRegularNoSymlinkFromIndex(ctx, opts.Index, opts.Objects, lfsConfigFileName)
			if rErr != nil {
				return nil, "", false, rErr
			}
			if ok {
				return b, "index:.lfsconfig", true, nil
			}
		}
	}

	if opts.References != nil {
		headTree, rErr := resolveHEADRootTree(ctx, opts.References, opts.Objects)
		if rErr != nil {
			return nil, "", false, rErr
		}
		if headTree != nil {
			b, ok, rErr := readRegularNoSymlinkFromObjectTree(ctx, headTree, opts.Objects, lfsConfigFileName)
			if rErr != nil {
				return nil, "", false, rErr
			}
			if ok {
				return b, "HEAD:.lfsconfig", true, nil
			}
		}
	}
	return nil, "", false, nil
}

func readRegularNoSymlinkFromFileTree(ctx context.Context, tr filetree.Reader, relPath string) ([]byte, bool, error) {
	info, err := tr.Lstat(ctx, relPath)
	if err != nil {
		if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// Never follow a symbolic link or attempt to read a directory!
	if info.Kind != filetree.KindRegular {
		return nil, false, nil
	}
	data, rErr := tr.ReadFile(ctx, relPath)
	if rErr != nil {
		if errors.Is(rErr, filetree.ErrNoEntry) || errors.Is(rErr, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, rErr
	}
	return data, true, nil
}

func readRegularNoSymlinkFromIndex(ctx context.Context, idx index.Reader, objs object.Reader, relPath string) ([]byte, bool, error) {
	snap, err := idx.ReadIndex(ctx)
	if err != nil || !snap.Present || snap.Index == nil {
		return nil, false, err
	}
	ent, ok := snap.Index.EntryStage(relPath, index.StageMerged)
	if !ok {
		return nil, false, nil
	}
	if ent.Mode != object.ModeRegular && ent.Mode != object.ModeExecutable {
		return nil, false, nil
	}
	if objs == nil {
		return nil, false, &lfs.InvalidOptionsError{
			Op:     "load-lfsconfig",
			Option: "Objects",
			Reason: "Objects reader is required to load .lfsconfig blob from index",
		}
	}
	return readBlobBytes(ctx, objs, ent.ID)
}

func readRegularNoSymlinkFromObjectTree(ctx context.Context, tr object.Tree, objs object.Reader, name string) ([]byte, bool, error) {
	if tr == nil {
		return nil, false, nil
	}
	entries, err := tr.Entries(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, ent := range entries {
		if ent.Name() == name {
			if ent.Mode() != object.ModeRegular && ent.Mode() != object.ModeExecutable {
				return nil, false, nil
			}
			if entObj, hasObj := ent.Object(); hasObj && entObj != nil {
				if entObj.Kind() != object.KindBlob {
					return nil, false, nil
				}
				b, rErr := object.ReadAll(ctx, entObj)
				if rErr != nil {
					return nil, false, rErr
				}
				return b, true, nil
			}
			reader := objs
			if reader == nil {
				reader = object.BoundReader(tr)
			}
			if reader == nil {
				return nil, false, &lfs.InvalidOptionsError{
					Op:     "load-lfsconfig",
					Option: "Objects",
					Reason: "Objects reader is required to load .lfsconfig blob from tree",
				}
			}
			return readBlobBytes(ctx, reader, ent.TargetID())
		}
	}
	return nil, false, nil
}

func readBlobBytes(ctx context.Context, objs object.Reader, id object.ID) ([]byte, bool, error) {
	obj, err := objs.Object(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if obj.Kind() != object.KindBlob {
		return nil, false, nil
	}
	data, rErr := object.ReadAll(ctx, obj)
	if rErr != nil {
		return nil, false, rErr
	}
	return data, true, nil
}

func resolveHEADRootTree(ctx context.Context, refs reference.Reader, objs object.Reader) (object.Tree, error) {
	headID, found, err := resolveRefTarget(ctx, refs, reference.MustNewName("HEAD"), 16)
	if err != nil || !found {
		return nil, err
	}
	if objs == nil {
		return nil, &lfs.InvalidOptionsError{
			Op:     "load-lfsconfig",
			Option: "Objects",
			Reason: "Objects reader is required to resolve HEAD .lfsconfig",
		}
	}
	commit, ok, err := peelToCommit(ctx, objs, headID, 16)
	if err != nil || !ok {
		return nil, err
	}
	return commit.Tree(ctx)
}

func resolveRefTarget(ctx context.Context, refs reference.Reader, name reference.Name, maxDepth int) (object.ID, bool, error) {
	res, err := reference.ResolveWithOptions(ctx, refs, name, reference.ResolveOptions{MaxSymrefDepth: maxDepth})
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return object.ID{}, false, nil
		}
		return object.ID{}, false, err
	}
	if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
		return object.ID{}, false, nil
	}
	return res.ID, true, nil
}

func peelToCommit(ctx context.Context, objs object.Reader, id object.ID, maxDepth int) (object.Commit, bool, error) {
	cur := id
	for depth := 0; depth <= maxDepth; depth++ {
		obj, err := objs.Object(ctx, cur)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				return nil, false, nil
			}
			return nil, false, err
		}
		obj = object.BindReader(obj, objs)
		switch v := obj.(type) {
		case object.Commit:
			return v, true, nil
		case object.Tag:
			tgt, tErr := v.Target(ctx)
			if tErr != nil {
				return nil, false, tErr
			}
			cur = tgt.ID()
		default:
			return nil, false, nil
		}
	}
	return nil, false, nil
}

type taggedEntry struct {
	entry   config.Entry
	trusted bool // true ONLY for ordinary `.gitconfig` entries; false for in-tree `.lfsconfig`
}

// MergedConfig combines admitted in-tree `.lfsconfig` entries with ordinary
// trusted `.gitconfig` entries such that ordinary configuration overrides same
// keys while keeping `.lfsconfig` entries untrusted for program execution.
type MergedConfig struct {
	items   []taggedEntry
	ignored []IgnoredConfigKeyFinding
}

// Merge places admitted `inTree` `.lfsconfig` entries ahead of ordinary `base`
// entries so ordinary configuration overrides `.lfsconfig` while preserving
// trust provenance per entry.
func Merge(base *config.View, inTree Loaded) MergedConfig {
	var items []taggedEntry
	for _, e := range inTree.Entries {
		items = append(items, taggedEntry{entry: e, trusted: false})
	}
	if base != nil {
		baseEntries, _ := base.Entries()
		for _, e := range baseEntries {
			items = append(items, taggedEntry{entry: e, trusted: true})
		}
	}
	return MergedConfig{
		items:   items,
		ignored: slices.Clone(inTree.IgnoredKeys),
	}
}

// AllEntries returns a copy of all merged entries in precedence order
// (`.lfsconfig` followed by `.gitconfig`).
func (mc MergedConfig) AllEntries() []config.Entry {
	out := make([]config.Entry, len(mc.items))
	for i, it := range mc.items {
		out[i] = it.entry
	}
	return out
}

// TrustedEntries returns a copy of ONLY the entries originating from trusted
// `.gitconfig` sources (excluding in-tree `.lfsconfig`).
func (mc MergedConfig) TrustedEntries() []config.Entry {
	var out []config.Entry
	for _, it := range mc.items {
		if it.trusted {
			out = append(out, it.entry)
		}
	}
	return out
}

// IgnoredKeys returns a copy of any rejected `.lfsconfig` key findings.
func (mc MergedConfig) IgnoredKeys() []IgnoredConfigKeyFinding {
	return slices.Clone(mc.ignored)
}

func (mc MergedConfig) lookupLast(section, subsection, name string, trustedOnly bool) (config.Entry, bool) {
	var last config.Entry
	found := false
	hasSub := subsection != ""
	for _, it := range mc.items {
		if trustedOnly && !it.trusted {
			continue
		}
		k := it.entry.Key
		if k.Section() != section || k.Name() != name {
			continue
		}
		if k.HasSubsection() != hasSub || k.Subsection() != subsection {
			continue
		}
		last = it.entry
		found = true
	}
	return last, found
}

// ConfiguredRemoteNames collects each distinct substring between the first and
// last dots of every admitted `remote.*` key in `mc` — retaining intervening
// dots and the empty name `""` contributed by two-part keys such as
// `remote.pushdefault`, `remote.lfspushdefault`, and `remote.lfsdefault`
// without requiring a URL.
func ConfiguredRemoteNames(mc MergedConfig) []string {
	seen := make(map[string]bool)
	var names []string
	for _, it := range mc.items {
		k := it.entry.Key
		if k.Section() != "remote" {
			continue
		}
		canon := CanonicalDotKey(k)
		firstDot := strings.IndexByte(canon, '.')
		lastDot := strings.LastIndexByte(canon, '.')
		if firstDot < 0 {
			continue
		}
		var remoteName string
		if lastDot > firstDot {
			remoteName = canon[firstDot+1 : lastDot]
		}
		if !seen[remoteName] {
			seen[remoteName] = true
			names = append(names, remoteName)
		}
	}
	return names
}

// RemoteSelectOptions configures [SelectRemote] using plain scalar and narrow
// interface fields paired with [DefaultRemoteSelectOptions].
//
// When `!CurrentBranch.IsZero` and `!DetachedHEAD`, `CurrentBranch` supplies
// the checked-out branch for `branch.<name>.remote` and
// `branch.<name>.pushremote`. When `TargetCommit.IsSet`, remote autodetection
// resolves `TargetCommit` directly without parsing `Treeish`.
type RemoteSelectOptions struct {
	Operation            lfs.TransferOperation
	ExplicitRemote       string
	ExplicitPushRemote   string
	CurrentBranch        reference.Name
	DetachedHEAD         bool
	FilterProcessDelayed bool
	TargetCommit         object.ID
	Treeish              string
	References           reference.Reader
	Objects              object.Reader
}

// DefaultRemoteSelectOptions returns [RemoteSelectOptions] defaulting to
// [lfs.TransferDownload].
func DefaultRemoteSelectOptions() RemoteSelectOptions {
	return RemoteSelectOptions{
		Operation: lfs.TransferDownload,
	}
}

// SelectRemote selects the LFS remote name for download or upload from explicit
// overrides, branch tracking settings, push defaults, and delayed-filter
// treeish autodetection.
func SelectRemote(ctx context.Context, mc MergedConfig, opts RemoteSelectOptions) (string, error) {
	if ctx == nil {
		panic("config/lfs: nil context.Context in SelectRemote is misuse")
	}
	op := opts.Operation
	if op == "" {
		op = lfs.TransferDownload
	}
	if !op.ValidDirection() {
		return "", &lfs.InvalidOptionsError{
			Op:     "select-remote",
			Option: "Operation",
			Value:  string(op),
			Reason: "Operation must be download or upload",
		}
	}
	if opts.TargetCommit.IsSet() {
		if opts.Treeish != "" {
			return "", &lfs.InvalidOptionsError{
				Op:     "select-remote",
				Option: "Treeish",
				Reason: "TargetCommit and Treeish are mutually exclusive",
			}
		}
		if opts.TargetCommit.IsNull() {
			return "", &lfs.InvalidOptionsError{
				Op:     "select-remote",
				Option: "TargetCommit",
				Value:  opts.TargetCommit.String(),
				Reason: "TargetCommit cannot be null OID",
			}
		}
		if fmter, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && fmter != nil && fmter.Format().Valid() && opts.TargetCommit.Format() != fmter.Format() {
			return "", &lfs.InvalidOptionsError{
				Op:     "select-remote",
				Option: "TargetCommit",
				Value:  opts.TargetCommit.String(),
				Reason: "TargetCommit object format does not match Objects store format",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	branchShort := ""
	if !opts.DetachedHEAD && !opts.CurrentBranch.IsZero() {
		s := opts.CurrentBranch.String()
		if strings.HasPrefix(s, "refs/heads/") {
			branchShort = strings.TrimPrefix(s, "refs/heads/")
		} else if s != "HEAD" && !strings.HasPrefix(s, "refs/") {
			branchShort = s
		}
	}

	if op == lfs.TransferUpload {
		if opts.ExplicitPushRemote != "" {
			return opts.ExplicitPushRemote, nil
		}
		if opts.ExplicitRemote != "" {
			return opts.ExplicitRemote, nil
		}
		if branchShort != "" {
			if e, ok := mc.lookupLast("branch", branchShort, "pushremote", true); ok && !e.Valueless && e.Value != "" {
				return e.Value, nil
			}
		}
		if e, ok := mc.lookupLast("remote", "", "lfspushdefault", false); ok && !e.Valueless && e.Value != "" {
			return e.Value, nil
		}
		if e, ok := mc.lookupLast("remote", "", "pushdefault", false); ok && !e.Valueless && e.Value != "" {
			return e.Value, nil
		}
		return selectDefaultDownloadRemote(mc, branchShort), nil
	}

	// Download remote selection with optional delayed-filter treeish autodetection.
	if opts.ExplicitRemote != "" {
		return opts.ExplicitRemote, nil
	}
	normal := selectDefaultDownloadRemote(mc, branchShort)
	if opts.FilterProcessDelayed && lookupBoolDefaultFalse(mc, "lfs", "remote", "autodetect", true) {
		if autoRemote, ok, err := autodetectRemoteForTreeish(ctx, mc, opts); err != nil {
			return "", err
		} else if ok {
			return autoRemote, nil
		}
	}
	return normal, nil
}

func selectDefaultDownloadRemote(mc MergedConfig, branchShort string) string {
	if branchShort != "" {
		if e, ok := mc.lookupLast("branch", branchShort, "remote", true); ok && !e.Valueless && e.Value != "" {
			return e.Value
		}
	}
	if e, ok := mc.lookupLast("remote", "", "lfsdefault", false); ok && !e.Valueless && e.Value != "" {
		return e.Value
	}
	remotes := ConfiguredRemoteNames(mc)
	if len(remotes) == 1 && remotes[0] != "" {
		return remotes[0]
	}
	return "origin"
}

func autodetectRemoteForTreeish(ctx context.Context, mc MergedConfig, opts RemoteSelectOptions) (string, bool, error) {
	if opts.References == nil || opts.Objects == nil {
		return "", false, nil
	}
	// If ANY configured remote name contains '/', retain the normal choice!
	for _, rName := range ConfiguredRemoteNames(mc) {
		if strings.Contains(rName, "/") {
			return "", false, nil
		}
	}

	var targetCommit object.Commit
	if opts.TargetCommit.IsSet() {
		c, ok, err := peelToCommit(ctx, opts.Objects, opts.TargetCommit, 16)
		if err != nil || !ok {
			return "", false, err
		}
		targetCommit = c
	} else {
		targetSpec := opts.Treeish
		if targetSpec == "" {
			targetSpec = "HEAD"
		}
		c, ok, err := resolveTreeishToCommit(ctx, opts.References, opts.Objects, targetSpec)
		if err != nil || !ok {
			return "", false, err
		}
		targetCommit = c
	}

	scanner, hasScanner := reference.UnwrapAs[reference.Scanner](opts.References)
	if !hasScanner || scanner == nil {
		return "", false, nil
	}
	type remoteBranch struct {
		name   string
		target object.ID
	}
	var branches []remoteBranch
	if sErr := scanner.Each(ctx, "refs/remotes/", func(item reference.Ref) error {
		if item.Broken {
			return nil
		}
		var tipID object.ID
		if item.Value.IsDirect() {
			tipID = item.Value.TargetID()
		} else if item.Value.IsSymbolic() {
			resolved, rOK, rErr := resolveRefTarget(ctx, opts.References, item.Value.Target(), 16)
			if rErr != nil || !rOK {
				return nil
			}
			tipID = resolved
		}
		if tipID.IsSet() && !tipID.IsNull() {
			branches = append(branches, remoteBranch{name: item.Name, target: tipID})
		}
		return nil
	}); sErr != nil {
		return "", false, sErr
	}
	// Sort in Git's remote-branch listing order (lexicographical refname byte order).
	slices.SortFunc(branches, func(a, b remoteBranch) int {
		return cmp.Compare(a.name, b.name)
	})

	for _, br := range branches {
		rest := strings.TrimPrefix(br.name, "refs/remotes/")
		slash := strings.IndexByte(rest, '/')
		if slash <= 0 {
			continue
		}
		remoteName := rest[:slash]
		brCommit, cOK, cErr := peelToCommit(ctx, opts.Objects, br.target, 16)
		if cErr != nil {
			return "", false, cErr
		}
		if !cOK {
			continue
		}
		ancRes, aErr := revision.IsAncestor(ctx, targetCommit, brCommit)
		if aErr != nil {
			if errors.Is(aErr, object.ErrNotFound) {
				continue
			}
			return "", false, aErr
		}
		if ancRes.IsAncestor {
			return remoteName, true, nil
		}
	}
	return "", false, nil
}

func parseSpecObjectID(refs reference.Reader, objs object.Reader, spec string) (object.ID, bool) {
	if fmter, ok := object.UnwrapAs[object.Formatter](objs); ok && fmter != nil && fmter.Format().Valid() {
		id, err := object.ParseID(fmter.Format(), spec)
		return id, err == nil
	}
	if fmter, ok := reference.UnwrapAs[object.Formatter](refs); ok && fmter != nil && fmter.Format().Valid() {
		id, err := object.ParseID(fmter.Format(), spec)
		return id, err == nil
	}
	switch len(spec) {
	case object.SHA1HexSize:
		id, err := object.ParseID(object.SHA1, spec)
		return id, err == nil
	case object.SHA256HexSize:
		id, err := object.ParseID(object.SHA256, spec)
		return id, err == nil
	default:
		return object.ID{}, false
	}
}

func resolveTreeishToCommit(ctx context.Context, refs reference.Reader, objs object.Reader, spec string) (object.Commit, bool, error) {
	if parsed, ok := parseSpecObjectID(refs, objs, spec); ok {
		return peelToCommit(ctx, objs, parsed, 16)
	}
	for _, cand := range []string{spec, "refs/heads/" + spec, "refs/tags/" + spec, "refs/remotes/" + spec} {
		rn, nErr := reference.NewName(cand)
		if nErr != nil {
			continue
		}
		id, found, rErr := resolveRefTarget(ctx, refs, rn, 16)
		if rErr != nil {
			return nil, false, rErr
		}
		if found {
			return peelToCommit(ctx, objs, id, 16)
		}
	}
	return nil, false, nil
}

// IsValidFetchHeadRemoteURL reports whether u is a non-empty remote URL
// consisting exclusively of `[A-Za-z0-9/._:-]` for `FETCH_HEAD` remote parsing.
func IsValidFetchHeadRemoteURL(u string) bool {
	if u == "" {
		return false
	}
	for i := 0; i < len(u); i++ {
		c := u[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '-' || c == ':' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// ParseFetchHeadFirstLine parses only the first line of `FETCH_HEAD` bytes:
//   - raw first line including LF fits within 65536 bytes, with content before
//     LF strictly shorter than 65536 bytes, accepting an LF-less line only at EOF;
//   - strips terminal LF and then at most one trailing CR;
//   - matches `40..64` lowercase hex digits, TAB, optional `not-for-merge`, TAB,
//     optional `tag ` or `branch `, single-quoted `'name'`, ` of `, and a
//     non-empty URL consisting exclusively of `[A-Za-z0-9/._:-]`.
func ParseFetchHeadFirstLine(raw []byte) (remoteURL string, ok bool) {
	if len(raw) == 0 {
		return "", false
	}
	var lineBytes []byte
	lfIdx := bytes.IndexByte(raw, '\n')
	if lfIdx >= 0 {
		// Raw line including LF must be <= 65536 AND content before LF < 65536 (`lfIdx <= 65535`).
		if lfIdx+1 > maxFetchHeadLineBytes || lfIdx >= maxFetchHeadLineBytes {
			return "", false
		}
		lineBytes = raw[:lfIdx]
	} else {
		// Final line without LF is accepted only at EOF with length < 65536.
		if len(raw) >= maxFetchHeadLineBytes {
			return "", false
		}
		lineBytes = raw
	}
	if len(lineBytes) > 0 && lineBytes[len(lineBytes)-1] == '\r' {
		lineBytes = lineBytes[:len(lineBytes)-1]
	}
	line := string(lineBytes)

	tab1 := strings.IndexByte(line, '\t')
	if tab1 < 40 || tab1 > 64 {
		return "", false
	}
	for i := 0; i < tab1; i++ {
		c := line[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", false
		}
	}
	afterTab1 := line[tab1+1:]
	tab2 := strings.IndexByte(afterTab1, '\t')
	if tab2 < 0 {
		return "", false
	}
	mergeFlag := afterTab1[:tab2]
	if mergeFlag != "" && mergeFlag != "not-for-merge" {
		return "", false
	}
	rest := afterTab1[tab2+1:]
	if after, cut := strings.CutPrefix(rest, "branch "); cut {
		rest = after
	} else if afterTag, cutTag := strings.CutPrefix(rest, "tag "); cutTag {
		rest = afterTag
	}
	if !strings.HasPrefix(rest, "'") {
		return "", false
	}
	// Because valid FETCH_HEAD URLs contain neither spaces nor single quotes,
	// the closing `' of ` delimiter before `<url>` is uniquely the last `' of `.
	sepIdx := strings.LastIndex(rest, "' of ")
	if sepIdx < 1 {
		return "", false
	}
	u := rest[sepIdx+len("' of "):]
	if !IsValidFetchHeadRemoteURL(u) {
		return "", false
	}
	return u, true
}

// DeriveHTTPEndpointPath derives an HTTP(S) LFS endpoint from `rawURL`: when
// `appendSuffix` is true, removes at most one trailing `/` from the raw path,
// appends `.git` unless the remaining path already ends in `.git`, and appends
// `/info/lfs`, preserving authority, query, fragment, and percent-encoded bytes
// without treating `%2F` as a path delimiter.
func DeriveHTTPEndpointPath(rawURL string, appendSuffix bool) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", &lfs.EndpointUnavailableError{
			Op:       "derive-endpoint",
			Endpoint: lfs.RedactEndpoint(rawURL),
			Reason:   "invalid HTTP/HTTPS endpoint URL",
		}
	}
	if !appendSuffix {
		return rawURL, nil
	}

	// Manipulate raw URL text directly around path/query/fragment so `%2F` and
	// userinfo/port/query/fragment bytes are preserved verbatim.
	frag := ""
	withoutFrag := rawURL
	if hashIdx := strings.IndexByte(withoutFrag, '#'); hashIdx >= 0 {
		frag = withoutFrag[hashIdx:]
		withoutFrag = withoutFrag[:hashIdx]
	}
	query := ""
	withoutQuery := withoutFrag
	if qIdx := strings.IndexByte(withoutQuery, '?'); qIdx >= 0 {
		query = withoutQuery[qIdx:]
		withoutQuery = withoutQuery[:qIdx]
	}
	schemeSep := strings.Index(withoutQuery, "://")
	if schemeSep < 0 {
		return "", &lfs.EndpointUnavailableError{
			Op:       "derive-endpoint",
			Endpoint: lfs.RedactEndpoint(rawURL),
			Reason:   "missing scheme separator",
		}
	}
	afterScheme := withoutQuery[schemeSep+3:]
	pathSlash := strings.IndexByte(afterScheme, '/')
	var prefix, rawPath string
	if pathSlash < 0 {
		prefix = withoutQuery
		rawPath = ""
	} else {
		prefix = withoutQuery[:schemeSep+3+pathSlash]
		rawPath = afterScheme[pathSlash:]
	}
	rawPath = strings.TrimSuffix(rawPath, "/")
	if !strings.HasSuffix(rawPath, ".git") {
		rawPath += ".git"
	}
	rawPath += "/info/lfs"
	if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}
	return prefix + rawPath + query + frag, nil
}

// DiscoverEndpointOptions configures [DiscoverEndpoint] using plain scalar and
// narrow interface fields paired with [DefaultDiscoverEndpointOptions].
//
// For download `FETCH_HEAD` fallback when neither `SelectedRemote` nor `origin`
// has configured endpoint inputs, [DiscoverEndpoint] checks `FetchHeadURL`
// first when non-empty, otherwise reads from `FetchHead` when non-nil,
// otherwise reads `"FETCH_HEAD"` from `GitDir` when non-nil.
type DiscoverEndpointOptions struct {
	Operation      lfs.TransferOperation
	SelectedRemote string
	FetchHeadURL   string
	FetchHead      io.Reader
	GitDir         filetree.Reader
	PathSyntax     opt.Val[transport.PathSyntax]
}

// DefaultDiscoverEndpointOptions returns [DiscoverEndpointOptions] defaulting
// to [lfs.TransferDownload] and `"origin"`.
func DefaultDiscoverEndpointOptions() DiscoverEndpointOptions {
	return DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: "origin",
	}
}

type endpointCandidate struct {
	raw                string
	valueless          bool
	isLFSSpec          bool // true for lfs.url, lfs.pushurl, remote.<r>.lfsurl, remote.<r>.lfspushurl (no .git/info/lfs suffix!)
	allowPushInsteadOf bool
	remoteName         string
	origin             urlpolicy.Origin
}

// DiscoverEndpoint resolves the LFS endpoint for `opts.SelectedRemote` and
// `opts.Operation`, applying precedence, empty/invalid immediate failure,
// `origin` and `FETCH_HEAD` fallback, longest-prefix `url.<base>.insteadOf`
// rewrites preserving provenance, `lfs.gitprotocol`, SSH HTTPS hybrid fallback,
// and local-file resolution.
func DiscoverEndpoint(ctx context.Context, mc MergedConfig, opts DiscoverEndpointOptions) (lfs.Endpoint, error) {
	if ctx == nil {
		panic("config/lfs: nil context.Context in DiscoverEndpoint is misuse")
	}
	op := opts.Operation
	if op == "" {
		op = lfs.TransferDownload
	}
	if !op.ValidDirection() {
		return lfs.Endpoint{}, &lfs.InvalidOptionsError{
			Op:     "discover-endpoint",
			Option: "Operation",
			Value:  string(op),
			Reason: "Operation must be download or upload",
		}
	}
	if opts.FetchHeadURL != "" && opts.FetchHead != nil {
		return lfs.Endpoint{}, &lfs.InvalidOptionsError{
			Op:     "discover-endpoint",
			Option: "FetchHead",
			Reason: "at most one of FetchHeadURL or FetchHead may be supplied",
		}
	}
	syntax := transport.HostPathSyntax()
	if ps, ok := opts.PathSyntax.Get(); ok {
		if !ps.Valid() {
			return lfs.Endpoint{}, &lfs.InvalidOptionsError{
				Op:     "discover-endpoint",
				Option: "PathSyntax",
				Reason: "invalid PathSyntax",
			}
		}
		syntax = ps
	}
	if err := ctx.Err(); err != nil {
		return lfs.Endpoint{}, err
	}

	remoteName := opts.SelectedRemote
	if remoteName == "" {
		remoteName = "origin"
	}

	// 1. Check global settings (`lfs.pushurl` for upload, then `lfs.url`).
	if op == lfs.TransferUpload {
		if e, ok := mc.lookupLast("lfs", "", "pushurl", false); ok {
			return resolveSelectedCandidate(mc, endpointCandidate{
				raw:        e.Value,
				valueless:  e.Valueless,
				isLFSSpec:  true,
				remoteName: remoteName,
				origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "lfs.pushurl"},
			}, syntax)
		}
	}
	if e, ok := mc.lookupLast("lfs", "", "url", false); ok {
		return resolveSelectedCandidate(mc, endpointCandidate{
			raw:        e.Value,
			valueless:  e.Valueless,
			isLFSSpec:  true,
			remoteName: remoteName,
			origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "lfs.url"},
		}, syntax)
	}

	// 2. Check selected remote's settings.
	if cand, found := findRemoteEndpointCandidate(mc, remoteName, op); found {
		return resolveSelectedCandidate(mc, cand, syntax)
	}

	// 3. Fallback when selected remote has NO endpoint inputs:
	//    try `origin` if `remoteName != "origin"`, then `FETCH_HEAD` (download only).
	if remoteName != "origin" {
		if originCand, found := findRemoteEndpointCandidate(mc, "origin", op); found {
			return resolveSelectedCandidate(mc, originCand, syntax)
		}
	}

	if op == lfs.TransferDownload {
		if fhURL, ok, fhErr := resolveFetchHeadFallbackURL(ctx, opts); fhErr != nil {
			return lfs.Endpoint{}, fhErr
		} else if ok {
			return resolveSelectedCandidate(mc, endpointCandidate{
				raw:        fhURL,
				isLFSSpec:  false,
				remoteName: remoteName,
				origin:     urlpolicy.Origin{Kind: urlpolicy.OriginContent, Source: "FETCH_HEAD", Key: "FETCH_HEAD"},
			}, syntax)
		}
	}

	return lfs.Endpoint{}, &lfs.EndpointUnavailableError{
		Op:     "discover-endpoint",
		Reason: fmt.Sprintf("no LFS endpoint configured for remote %q", lfs.RedactDiagnostic(remoteName)),
	}
}

func findRemoteEndpointCandidate(mc MergedConfig, remoteName string, op lfs.TransferOperation) (endpointCandidate, bool) {
	if op == lfs.TransferUpload {
		if e, ok := mc.lookupLast("remote", remoteName, "lfspushurl", false); ok {
			return endpointCandidate{
				raw:        e.Value,
				valueless:  e.Valueless,
				isLFSSpec:  true,
				remoteName: remoteName,
				origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "remote." + remoteName + ".lfspushurl"},
			}, true
		}
		if e, ok := mc.lookupLast("remote", remoteName, "lfsurl", false); ok {
			return endpointCandidate{
				raw:        e.Value,
				valueless:  e.Valueless,
				isLFSSpec:  true,
				remoteName: remoteName,
				origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "remote." + remoteName + ".lfsurl"},
			}, true
		}
		if e, ok := mc.lookupLast("remote", remoteName, "pushurl", true); ok {
			return endpointCandidate{
				raw:        e.Value,
				valueless:  e.Valueless,
				isLFSSpec:  false,
				remoteName: remoteName,
				origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "remote." + remoteName + ".pushurl"},
			}, true
		}
		if e, ok := mc.lookupLast("remote", remoteName, "url", false); ok {
			return endpointCandidate{
				raw:                e.Value,
				valueless:          e.Valueless,
				isLFSSpec:          false,
				allowPushInsteadOf: true,
				remoteName:         remoteName,
				origin:             urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "remote." + remoteName + ".url"},
			}, true
		}
		return endpointCandidate{}, false
	}

	if e, ok := mc.lookupLast("remote", remoteName, "lfsurl", false); ok {
		return endpointCandidate{
			raw:        e.Value,
			valueless:  e.Valueless,
			isLFSSpec:  true,
			remoteName: remoteName,
			origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "remote." + remoteName + ".lfsurl"},
		}, true
	}
	if e, ok := mc.lookupLast("remote", remoteName, "url", false); ok {
		return endpointCandidate{
			raw:        e.Value,
			valueless:  e.Valueless,
			isLFSSpec:  false,
			remoteName: remoteName,
			origin:     urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: e.Origin.Name, Key: "remote." + remoteName + ".url"},
		}, true
	}
	return endpointCandidate{}, false
}

func resolveFetchHeadFallbackURL(ctx context.Context, opts DiscoverEndpointOptions) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if opts.FetchHeadURL != "" {
		if !IsValidFetchHeadRemoteURL(opts.FetchHeadURL) {
			return "", false, nil
		}
		return opts.FetchHeadURL, true, nil
	}
	if opts.FetchHead != nil {
		buf, rErr := io.ReadAll(io.LimitReader(opts.FetchHead, maxFetchHeadLineBytes+1))
		if rErr != nil {
			if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
				return "", false, rErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", false, ctxErr
			}
			return "", false, nil
		}
		fhURL, ok := ParseFetchHeadFirstLine(buf)
		return fhURL, ok, nil
	}
	fhRaw, fhOK, fhErr := readFetchHeadBytes(ctx, opts.GitDir)
	if fhErr != nil {
		return "", false, fhErr
	}
	if !fhOK {
		return "", false, nil
	}
	fhURL, ok := ParseFetchHeadFirstLine(fhRaw)
	return fhURL, ok, nil
}

func readFetchHeadBytes(ctx context.Context, gitDirTree filetree.Reader) ([]byte, bool, error) {
	if gitDirTree == nil {
		return nil, false, nil
	}
	info, err := gitDirTree.Lstat(ctx, "FETCH_HEAD")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		return nil, false, nil
	}
	if info.Kind != filetree.KindRegular {
		return nil, false, nil
	}
	rc, oErr := gitDirTree.Open(ctx, "FETCH_HEAD")
	if oErr != nil {
		if errors.Is(oErr, context.Canceled) || errors.Is(oErr, context.DeadlineExceeded) {
			return nil, false, oErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		return nil, false, nil
	}
	defer func() { _ = rc.Close() }()
	buf, rErr := io.ReadAll(io.LimitReader(rc, maxFetchHeadLineBytes+1))
	if rErr != nil {
		if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
			return nil, false, rErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		return nil, false, nil
	}
	return buf, true, nil
}

func resolveSelectedCandidate(mc MergedConfig, cand endpointCandidate, syntax transport.PathSyntax) (lfs.Endpoint, error) {
	// A selected but empty or invalid endpoint setting MUST fail immediately as
	// `*lfs.EndpointUnavailableError` rather than falling through!
	if cand.valueless || strings.TrimSpace(cand.raw) == "" {
		return lfs.Endpoint{}, &lfs.EndpointUnavailableError{
			Op:     "discover-endpoint",
			Reason: fmt.Sprintf("selected LFS endpoint setting %q is empty", lfs.RedactDiagnostic(cand.origin.Key)),
		}
	}

	// Apply longest matching `url.<base>.insteadOf` (or `pushInsteadOf` when
	// deriving push from fetch URL), preserving original provenance!
	rewritten, orig, rwErr := rewriteLFSCandidateURL(mc, cand.raw, cand.origin, cand.allowPushInsteadOf)
	if rwErr != nil {
		return lfs.Endpoint{}, rwErr
	}
	if strings.TrimSpace(rewritten) == "" {
		return lfs.Endpoint{}, &lfs.EndpointUnavailableError{
			Op:     "discover-endpoint",
			Reason: "rewritten LFS endpoint is empty",
		}
	}

	gitProto, emptyGitProto, protoErr := resolveGitProtocol(mc)
	if protoErr != nil {
		return lfs.Endpoint{}, protoErr
	}

	// Handle `git://` URLs under `lfs.gitprotocol`!
	if strings.HasPrefix(strings.ToLower(rewritten), "git://") {
		rest := rewritten[len("git://"):]
		if rest == "" || strings.HasPrefix(rest, "/") {
			return lfs.Endpoint{}, &lfs.EndpointUnavailableError{
				Op:       "discover-endpoint",
				Endpoint: lfs.RedactEndpoint(rewritten),
				Reason:   "git:// URL lacks host authority",
			}
		}
		if emptyGitProto {
			schemeless := "//" + rest
			return lfs.Endpoint{
				Remote:        cand.remoteName,
				Endpoint:      schemeless,
				Origin:        orig,
				GitProtocol:   "",
				SchemeMissing: true,
			}, &lfs.EndpointUnavailableError{
				Op:       "discover-endpoint",
				Endpoint: lfs.RedactEndpoint(schemeless),
				Reason:   "empty lfs.gitprotocol produced scheme-less endpoint //host/path with no scheme available for contact",
			}
		}
		replaced := gitProto + "://" + rest
		if gitProto == "http" || gitProto == "https" {
			derived, dErr := DeriveHTTPEndpointPath(replaced, !cand.isLFSSpec)
			if dErr != nil {
				return lfs.Endpoint{}, dErr
			}
			return lfs.Endpoint{
				Remote:      cand.remoteName,
				Endpoint:    derived,
				Origin:      orig,
				GitProtocol: gitProto,
			}, nil
		}
		rewritten = replaced
	}

	// Parse via `transport.ParseAddressWithSyntax` to classify HTTP(S), SSH/SCP, and file/local-path!
	addr, pErr := transport.ParseAddressWithSyntax(rewritten, syntax)
	if pErr != nil {
		return lfs.Endpoint{}, &lfs.EndpointUnavailableError{
			Op:       "discover-endpoint",
			Endpoint: lfs.RedactEndpoint(rewritten),
			Reason:   "invalid endpoint address: " + lfs.RedactDiagnostic(pErr.Error()),
			Cause:    credential.RedactError(pErr),
		}
	}

	switch addr.Kind() {
	case transport.AddressHTTP, transport.AddressHTTPS:
		derived, dErr := DeriveHTTPEndpointPath(rewritten, !cand.isLFSSpec)
		if dErr != nil {
			return lfs.Endpoint{}, dErr
		}
		return lfs.Endpoint{
			Remote:      cand.remoteName,
			Endpoint:    derived,
			Origin:      orig,
			GitProtocol: gitProto,
		}, nil

	case transport.AddressSSH:
		// SSH and SCP-style remotes ALWAYS retain HTTPS as their hybrid fallback
		// irrespective of `lfs.gitprotocol`!
		httpsFallback, hErr := lfsssh.DeriveHTTPSFallbackEndpoint(addr)
		if hErr != nil {
			return lfs.Endpoint{}, &lfs.EndpointUnavailableError{
				Op:       "discover-endpoint",
				Endpoint: addr.Redacted(),
				Reason:   lfs.RedactDiagnostic(hErr.Error()),
				Cause:    credential.RedactError(hErr),
			}
		}
		return lfs.Endpoint{
			Remote:      cand.remoteName,
			Endpoint:    httpsFallback,
			SSHAddress:  addr.Raw(),
			Origin:      orig,
			GitProtocol: gitProto,
		}, nil

	case transport.AddressFile, transport.AddressLocal:
		// Local-path and `file://` remotes produce a file endpoint WITHOUT appending
		// `.git/info/lfs`!
		fileEndpoint := rewritten
		if addr.Kind() == transport.AddressLocal {
			fileEndpoint = formatLocalFileEndpoint(addr.Path(), syntax)
		}
		return lfs.Endpoint{
			Remote:         cand.remoteName,
			Endpoint:       fileEndpoint,
			LocalPath:      addr.Path(),
			IsFileEndpoint: true,
			Origin:         orig,
			GitProtocol:    gitProto,
		}, nil

	default:
		// Custom scheme/helper endpoint (`myscheme://...`): admitted for custom/standalone transfer agents!
		return lfs.Endpoint{
			Remote:      cand.remoteName,
			Endpoint:    rewritten,
			Origin:      orig,
			GitProtocol: gitProto,
		}, nil
	}
}

func rewriteLFSCandidateURL(mc MergedConfig, rawURL string, orig urlpolicy.Origin, allowPushInsteadOf bool) (string, urlpolicy.Origin, error) {
	trustedView := config.NewViewWithSkips(mc.TrustedEntries(), nil)
	insteadOf, pushInsteadOf, err := config.TranslateURLRewrites(trustedView)
	if err != nil {
		return "", urlpolicy.Origin{}, err
	}
	req := urlpolicy.URLCheckRequest{Target: rawURL, Origin: orig}
	if allowPushInsteadOf {
		if rw, _, ok := config.RewriteURL(rawURL, pushInsteadOf); ok {
			derived := urlpolicy.ResolvePreservingOrigin(req, rw)
			return derived.Target, derived.Origin, nil
		}
	}
	if rw, _, ok := config.RewriteURL(rawURL, insteadOf); ok {
		derived := urlpolicy.ResolvePreservingOrigin(req, rw)
		return derived.Target, derived.Origin, nil
	}
	return rawURL, orig, nil
}

func resolveGitProtocol(mc MergedConfig) (proto string, isEmpty bool, err error) {
	e, ok := mc.lookupLast("lfs", "", "gitprotocol", false)
	if !ok {
		return "https", false, nil
	}
	if e.Valueless || e.Value == "" {
		return "", true, nil
	}
	clean := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(e.Value), "://"))
	if clean == "" {
		return "", true, nil
	}
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if i == 0 {
			if !(c >= 'a' && c <= 'z') {
				return "", false, &lfs.EndpointUnavailableError{
					Op:     "discover-endpoint",
					Reason: fmt.Sprintf("invalid lfs.gitprotocol scheme %q", lfs.RedactDiagnostic(e.Value)),
				}
			}
			continue
		}
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return "", false, &lfs.EndpointUnavailableError{
				Op:     "discover-endpoint",
				Reason: fmt.Sprintf("invalid lfs.gitprotocol scheme %q", lfs.RedactDiagnostic(e.Value)),
			}
		}
	}
	return clean, false, nil
}

func formatLocalFileEndpoint(localPath string, syntax transport.PathSyntax) string {
	if syntax == transport.PathSyntaxWindows {
		slash := strings.ReplaceAll(localPath, "\\", "/")
		if strings.HasPrefix(slash, "//") {
			trimmed := strings.TrimLeft(slash, "/")
			if idx := strings.IndexByte(trimmed, '/'); idx > 0 && idx+1 < len(trimmed) {
				u := url.URL{Scheme: "file", Host: trimmed[:idx], Path: trimmed[idx:]}
				return u.String()
			}
			return localPath
		}
		if len(slash) >= 3 && ((slash[0] >= 'a' && slash[0] <= 'z') || (slash[0] >= 'A' && slash[0] <= 'Z')) && slash[1] == ':' && slash[2] == '/' {
			u := url.URL{Scheme: "file", Path: "/" + slash}
			return u.String()
		}
		if strings.HasPrefix(slash, "/") {
			u := url.URL{Scheme: "file", Path: slash}
			return u.String()
		}
		return localPath
	}
	if strings.HasPrefix(localPath, "/") {
		u := url.URL{Scheme: "file", Path: localPath}
		return u.String()
	}
	return localPath
}
