package remote

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
)

func mapTransportRoleToHostRole(role string) host.ProgramRole {
	switch role {
	case "ssh":
		return host.RoleSSH
	case "remote-helper", "ext":
		return host.RoleRemoteHelper
	case "git-proxy":
		return host.RoleGitProxy
	case "uploadpack.packObjectsHook", "pack-objects-hook":
		return host.RolePackObjectsHook
	case "archive-filter":
		return host.RoleArchiveFilter
	case "credential-helper":
		return host.RoleCredentialHelper
	default:
		return host.RoleHook
	}
}

type dualTransportProgramRefusedError struct {
	transErr *transport.ProgramRefusedError
	hostErr  *host.ProgramRefusedError
}

func newDualTransportProgramRefusedError(
	program string,
	role string,
	args []string,
	origin config.Origin,
	hostErr error,
) error {
	var pRef *host.ProgramRefusedError
	if !errors.As(hostErr, &pRef) || pRef == nil {
		pRef = &host.ProgramRefusedError{
			Program: program,
			Role:    mapTransportRoleToHostRole(role),
			Args:    slices.Clone(args),
			Origin:  origin,
		}
	}
	reason := "program execution denied by policy"
	if hostErr != nil {
		reason = hostErr.Error()
	}
	return &dualTransportProgramRefusedError{
		transErr: &transport.ProgramRefusedError{
			Program: program,
			Role:    role,
			Args:    slices.Clone(args),
			Reason:  reason,
			Cause:   hostErr,
		},
		hostErr: pRef,
	}
}

func (e *dualTransportProgramRefusedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.transErr.Error()
}

func (e *dualTransportProgramRefusedError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{e.transErr, e.hostErr}
}

func (e *dualTransportProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}

func (e *dualTransportProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return errors.Is(e.transErr, target) || errors.Is(e.hostErr, target)
}

func (e *dualTransportProgramRefusedError) As(target any) bool {
	if e == nil {
		return false
	}
	if p, ok := target.(**transport.ProgramRefusedError); ok && p != nil {
		*p = e.transErr
		return true
	}
	if p, ok := target.(**host.ProgramRefusedError); ok && p != nil {
		*p = e.hostErr
		return true
	}
	return false
}

// AdaptProgramAuthorizer adapts a [host.ProgramAuthorizer] into a
// [transport.ProgramAuthorizer], mapping role names (`ssh`, `remote-helper`,
// `git-proxy`, `uploadpack.packObjectsHook`, and receive hooks) to their
// canonical [host.ProgramRole] values and returning an error matching both
// [host.ErrProgramRefused] and [transport.ErrProgramRefused] when refused.
func AdaptProgramAuthorizer(auth host.ProgramAuthorizer, origin config.Origin) transport.ProgramAuthorizer {
	return transport.ProgramAuthorizerFunc(func(ctx context.Context, req transport.ProcessRequest) (bool, error) {
		hostRole := mapTransportRoleToHostRole(req.Role)
		pReq := host.ProgramRequest{
			Program:    req.Program,
			Role:       hostRole,
			Args:       slices.Clone(req.Args),
			WorkingDir: req.WorkingDir,
			Env:        slices.Clone(req.Env),
			Origin:     origin,
		}
		if err := host.AuthorizeProgram(ctx, pReq, auth, true); err != nil {
			if errors.Is(err, host.ErrProgramRefused) {
				return false, newDualTransportProgramRefusedError(req.Program, req.Role, req.Args, origin, err)
			}
			return false, err
		}
		return true, nil
	})
}

// AdaptProcessStreamer adapts a [host.ProgramStreamer] into a
// [transport.ProcessStreamer].
func AdaptProcessStreamer(streamer host.ProgramStreamer, origin config.Origin) transport.ProcessStreamer {
	return transport.ProcessStreamerFunc(func(ctx context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
		hostRole := mapTransportRoleToHostRole(req.Role)
		pReq := host.ProgramRequest{
			Program:    req.Program,
			Role:       hostRole,
			Args:       slices.Clone(req.Args),
			WorkingDir: req.WorkingDir,
			Env:        slices.Clone(req.Env),
			Origin:     origin,
		}
		if streamer == nil {
			return nil, &dualTransportProgramRefusedError{
				transErr: &transport.ProgramRefusedError{
					Program: req.Program,
					Role:    req.Role,
					Args:    slices.Clone(req.Args),
					Reason:  "no ProgramStreamer configured",
				},
				hostErr: &host.ProgramRefusedError{
					Program: req.Program,
					Role:    hostRole,
					Args:    slices.Clone(req.Args),
					Origin:  origin,
				},
			}
		}
		rp, err := streamer.StartProgram(ctx, pReq)
		if errors.Is(err, host.ErrProgramRefused) {
			return nil, &dualTransportProgramRefusedError{
				transErr: &transport.ProgramRefusedError{
					Program: req.Program,
					Role:    req.Role,
					Args:    slices.Clone(req.Args),
					Reason:  err.Error(),
					Cause:   err,
				},
				hostErr: &host.ProgramRefusedError{
					Program: req.Program,
					Role:    hostRole,
					Args:    slices.Clone(req.Args),
					Origin:  origin,
				},
			}
		}
		return rp, err
	})
}

// DirectoryHookMaterializerOptions configures [NewDirectoryHookMaterializer]
// over a directory-backed repository layout paired with
// [DefaultDirectoryHookMaterializerOptions].
type DirectoryHookMaterializerOptions struct {
	GitDir     string
	CommonDir  string
	ObjectDirs []string
	Format     object.Format
}

// DefaultDirectoryHookMaterializerOptions returns standard
// [DirectoryHookMaterializerOptions] with `Format: object.SHA1`.
func DefaultDirectoryHookMaterializerOptions() DirectoryHookMaterializerOptions {
	return DirectoryHookMaterializerOptions{
		Format: object.SHA1,
	}
}

// NewDirectoryHookMaterializer constructs a
// [transport.QuarantineDirectoryMaterializer] that materializes staged objects
// (and any push certificate blob) into a private Git-readable `.pack` + `.idx`
// inside a temporary quarantine directory for pre-publication hooks
// (`GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`,
// `GIT_QUARANTINE_PATH`) and exposes published objects plus any private
// certificate blob to post-publication hooks without publishing the certificate
// blob into the repository.
func NewDirectoryHookMaterializer(opts DirectoryHookMaterializerOptions) transport.QuarantineDirectoryMaterializer {
	extraObjDirs := slices.Clone(opts.ObjectDirs)
	return transport.QuarantineDirectoryMaterializerFunc(func(ctx context.Context, prePublish bool, staged object.Reader, certBlob []byte) (transport.HookObjectView, error) {
		commonDir := cmp.Or(opts.CommonDir, opts.GitDir)
		gitDir := cmp.Or(opts.GitDir, commonDir)
		var cleanObjDirs []string
		for _, od := range extraObjDirs {
			if od != "" {
				cleanObjDirs = append(cleanObjDirs, od)
			}
		}
		if commonDir == "" && len(cleanObjDirs) == 0 {
			return transport.HookObjectView{}, &transport.PushHookRefusedError{
				Hook:   "quarantine",
				Reason: "no directory-backed repository or object directory path configured for hook quarantine",
			}
		}
		format := opts.Format
		if format == object.FormatUnset && staged != nil {
			if f, ok := object.UnwrapAs[object.Formatter](staged); ok {
				format = f.Format()
			}
		}
		if format == object.FormatUnset {
			format = object.SHA1
		}
		var realObjDir string
		if commonDir != "" {
			realObjDir = filepath.Join(commonDir, "objects")
		} else {
			realObjDir = cleanObjDirs[0]
			cleanObjDirs = cleanObjDirs[1:]
		}

		if prePublish {
			quarDir, err := os.MkdirTemp(realObjDir, ".tmp-quarantine-*")
			if err != nil {
				// Fall back to system temp directory if `realObjDir` does not yet exist on disk or is read-only.
				quarDir, err = os.MkdirTemp("", "gitgo-hook-quarantine-*")
				if err != nil {
					return transport.HookObjectView{}, err
				}
			}
			cleanup := func() error { return fsio.RemoveTreeNoFollow(context.Background(), quarDir, nil) }
			packDir := filepath.Join(quarDir, "pack")
			infoDir := filepath.Join(quarDir, "info")
			if err := os.MkdirAll(packDir, 0o700); err != nil {
				_ = cleanup()
				return transport.HookObjectView{}, err
			}
			if err := os.MkdirAll(infoDir, 0o700); err != nil {
				_ = cleanup()
				return transport.HookObjectView{}, err
			}
			altList := buildAlternatesPathList(realObjDir, cleanObjDirs...)
			if err := fsio.WriteFileNoFollow(filepath.Join(infoDir, "alternates"), []byte(strings.Join(altList, "\n")+"\n"), 0o600); err != nil {
				_ = cleanup()
				return transport.HookObjectView{}, err
			}

			if err := writeQuarantinePackForHook(ctx, format, staged, certBlob, packDir); err != nil {
				_ = cleanup()
				return transport.HookObjectView{}, err
			}

			var envVars []string
			if gitDir != "" {
				envVars = append(envVars, "GIT_DIR="+gitDir)
			}
			envVars = append(envVars,
				"GIT_OBJECT_DIRECTORY="+quarDir,
				"GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(altList, string(os.PathListSeparator)),
				"GIT_QUARANTINE_PATH="+quarDir,
			)
			return transport.HookObjectView{
				Env:   envVars,
				Dir:   gitDir,
				Close: cleanup,
			}, nil
		}

		// Post-publication (`post-receive`, `post-update`, `proc-receive`, fall-through `update`):
		// expose published `realObjDir` and, when `certBlob` is non-empty, place ONLY the
		// certificate blob in a private auxiliary alternate directory removed on Close!
		baseAlts := buildExtraAlternates(realObjDir, cleanObjDirs...)
		if len(certBlob) == 0 {
			var envVars []string
			if gitDir != "" {
				envVars = append(envVars, "GIT_DIR="+gitDir)
			}
			envVars = append(envVars, "GIT_OBJECT_DIRECTORY="+realObjDir)
			if len(baseAlts) > 0 {
				envVars = append(envVars, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(baseAlts, string(os.PathListSeparator)))
			}
			return transport.HookObjectView{
				Env: envVars,
				Dir: gitDir,
			}, nil
		}

		auxDir, err := os.MkdirTemp("", "gitgo-hook-cert-*")
		if err != nil {
			return transport.HookObjectView{}, err
		}
		cleanup := func() error { return fsio.RemoveTreeNoFollow(context.Background(), auxDir, nil) }
		auxPackDir := filepath.Join(auxDir, "pack")
		if err := os.MkdirAll(auxPackDir, 0o700); err != nil {
			_ = cleanup()
			return transport.HookObjectView{}, err
		}
		if err := writeQuarantinePackForHook(ctx, format, nil, certBlob, auxPackDir); err != nil {
			_ = cleanup()
			return transport.HookObjectView{}, err
		}
		altDirs := append([]string{auxDir}, baseAlts...)
		var envVars []string
		if gitDir != "" {
			envVars = append(envVars, "GIT_DIR="+gitDir)
		}
		envVars = append(envVars,
			"GIT_OBJECT_DIRECTORY="+realObjDir,
			"GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(altDirs, string(os.PathListSeparator)),
		)
		return transport.HookObjectView{
			Env:   envVars,
			Dir:   gitDir,
			Close: cleanup,
		}, nil
	})
}

func buildAlternatesPathList(realObjDir string, extraObjDirs ...string) []string {
	out := []string{realObjDir}
	out = append(out, buildExtraAlternates(realObjDir, extraObjDirs...)...)
	return out
}

func buildExtraAlternates(realObjDir string, extraObjDirs ...string) []string {
	var out []string
	for _, d := range extraObjDirs {
		if d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	for _, d := range readExistingAlternates(realObjDir) {
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func readExistingAlternates(realObjDir string) []string {
	_, raw, err := fsio.ReadNonDir(filepath.Join(realObjDir, "info", "alternates"))
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !filepath.IsAbs(line) {
			line = filepath.Clean(filepath.Join(realObjDir, line))
		}
		out = append(out, line)
	}
	return out
}

type hookExtraBlobReader struct {
	format object.Format
	base   object.Reader
	blob   object.Object
}

func (r *hookExtraBlobReader) Format() object.Format { return r.format }

func (r *hookExtraBlobReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if r.blob != nil && id == r.blob.ID() {
		return r.blob, nil
	}
	if r.base != nil {
		return r.base.Object(ctx, id)
	}
	return nil, &object.MissingObjectError{ID: id}
}

func writeQuarantinePackForHook(
	ctx context.Context,
	format object.Format,
	staged object.Reader,
	certBlob []byte,
	packDir string,
) error {
	noFetchCtx := promisor.WithoutFetch(ctx)
	var ids []object.ID
	seen := make(map[object.ID]bool)

	if staged != nil {
		// Extract the staging member reader first when `staged` is a composite reader (`[stage, base]`).
		scanTarget := staged
		if mr, ok := staged.(interface{ MemberReaders() []object.Reader }); ok {
			if members := mr.MemberReaders(); len(members) > 0 && members[0] != nil {
				scanTarget = members[0]
			}
		}
		if sc, ok := object.UnwrapAs[object.Scanner](scanTarget); ok {
			if err := sc.Each(noFetchCtx, func(id object.ID) error {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}

	var extraBlob object.Object
	if len(certBlob) > 0 {
		b, err := object.NewBlob(noFetchCtx, format, object.NewBytesContent(certBlob))
		if err != nil {
			return err
		}
		extraBlob = b
		if !seen[b.ID()] {
			seen[b.ID()] = true
			ids = append(ids, b.ID())
		}
	}
	if len(ids) == 0 {
		return nil
	}

	src := &hookExtraBlobReader{
		format: format,
		base:   staged,
		blob:   extraBlob,
	}
	wOpts := pack.DefaultWriteOptions()
	wOpts.ReuseObjects = false
	wOpts.ReuseDeltas = false
	wOpts.Depth = 0
	wOpts.Window = 0

	wr, err := pack.Write(noFetchCtx, src, ids, wOpts)
	if err != nil {
		return err
	}
	idxEntries := make([]pack.IndexEntry, len(wr.Entries))
	for i, we := range wr.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       we.ID,
			Offset:   we.Offset,
			CRC32:    we.CRC32,
			HasCRC32: true,
		}
	}
	idxBytes, err := pack.EncodeIndexV2(format, idxEntries, wr.PackChecksum)
	if err != nil {
		return err
	}
	stem := "pack-" + wr.PackChecksum.String()
	if err := fsio.WriteFileNoFollow(filepath.Join(packDir, stem+".pack"), wr.PackBytes, 0o600); err != nil {
		return err
	}
	return fsio.WriteFileNoFollow(filepath.Join(packDir, stem+".idx"), idxBytes, 0o600)
}

// ResolveReceiveHooksOptions configures [ResolveReceiveHooks] using plain
// scalar fields paired with [DefaultResolveReceiveHooksOptions].
type ResolveReceiveHooksOptions struct {
	View             *config.View
	Environment      host.Environment
	GitDir           string
	CommonDir        string
	WorkingDir       string
	Format           object.Format
	ForwardToBand2   bool
	MaxOutputBytes   int
	IdleTimeout      time.Duration
	Authorizer       host.ProgramAuthorizer
	Streamer         host.ProgramStreamer
	HookMaterializer transport.QuarantineDirectoryMaterializer
}

// DefaultResolveReceiveHooksOptions returns standard [ResolveReceiveHooksOptions]
// with `Format: object.SHA1`, 64 KiB output cap, and 5-minute idle timeout.
func DefaultResolveReceiveHooksOptions() ResolveReceiveHooksOptions {
	return ResolveReceiveHooksOptions{
		Format:         object.SHA1,
		ForwardToBand2: true,
		MaxOutputBytes: 64 * 1024,
		IdleTimeout:    5 * time.Minute,
	}
}

// ResolvedReceiveHooks bundles the resolved
// `pre-receive`/`update`/`post-receive`/`post-update` hooks and optional
// `proc-receive` takeover selectors + runner.
type ResolvedReceiveHooks struct {
	Hooks             transport.ReceiveHooks
	TakeoverSelectors []transport.TakeoverSelector
	Takeover          transport.PushTakeover
}

// ResolveReceiveHooks locates installed executable receive hooks under
// `core.hooksPath` (or `<commonDir>/hooks`), parses `receive.procReceiveRefs`,
// and constructs the composed [transport.ReceiveHooks] and optional
// `proc-receive` [transport.PushTakeover] (failing selected commands as
// [*transport.PushHookRefusedError] when `receive.procReceiveRefs` is
// configured and `proc-receive` is missing, while leaving unselected commands
// applicable in non-atomic pushes).
func ResolveReceiveHooks(ctx context.Context, opts ResolveReceiveHooksOptions) (ResolvedReceiveHooks, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in ResolveReceiveHooks is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ResolvedReceiveHooks{}, err
	}

	commonDir := cmp.Or(opts.CommonDir, opts.GitDir)
	hooksDir, err := cfgstores.ResolveHooksDir(ctx, opts.View, opts.Environment, commonDir)
	if err != nil {
		return ResolvedReceiveHooks{}, err
	}

	mat := opts.HookMaterializer
	if mat == nil && commonDir != "" {
		mat = NewDirectoryHookMaterializer(DirectoryHookMaterializerOptions{
			GitDir:    cmp.Or(opts.GitDir, commonDir),
			CommonDir: commonDir,
			Format:    opts.Format,
		})
	}

	tAuth := AdaptProgramAuthorizer(opts.Authorizer, config.Origin{})
	tStreamer := AdaptProcessStreamer(opts.Streamer, config.Origin{})
	baseEnv := flattenEnvironment(opts.Environment)
	workDir := cmp.Or(opts.WorkingDir, commonDir)

	preRecv, _ := host.FindHookExecutable(hooksDir, "pre-receive")
	updHook, _ := host.FindHookExecutable(hooksDir, "update")
	postRecv, _ := host.FindHookExecutable(hooksDir, "post-receive")
	postUpd, _ := host.FindHookExecutable(hooksDir, "post-update")

	rhOpts := transport.ReceiveHooksOptions{
		PreReceiveProgram:  preRecv,
		UpdateProgram:      updHook,
		PostReceiveProgram: postRecv,
		PostUpdateProgram:  postUpd,
		BaseEnv:            baseEnv,
		WorkingDir:         workDir,
		MaxOutputBytes:     opts.MaxOutputBytes,
		IdleTimeout:        opts.IdleTimeout,
		ForwardToBand2:     opts.ForwardToBand2,
		Authorizer:         tAuth,
		Streamer:           tStreamer,
		HookMaterializer:   mat,
	}
	var out ResolvedReceiveHooks
	out.Hooks = transport.NewReceiveHooks(rhOpts)

	// Parse `receive.procReceiveRefs`.
	if opts.View != nil {
		entries, _ := opts.View.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "receive" || entry.Key.HasSubsection() || entry.Key.Name() != "procreceiverefs" {
				continue
			}
			val, vErr := entry.StringValue()
			if vErr != nil {
				return ResolvedReceiveHooks{}, wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				continue
			}
			out.TakeoverSelectors = append(out.TakeoverSelectors, transport.ParseTakeoverSelector(val))
		}
	}

	if len(out.TakeoverSelectors) > 0 {
		procRecv, installed := host.FindHookExecutable(hooksDir, "proc-receive")
		if installed {
			prOpts := transport.DefaultProcReceiveOptions()
			prOpts.Program = procRecv
			prOpts.BaseEnv = baseEnv
			prOpts.WorkingDir = workDir
			prOpts.MaxStderrBytes = opts.MaxOutputBytes
			prOpts.ForwardToBand2 = opts.ForwardToBand2
			prOpts.Authorizer = tAuth
			prOpts.Streamer = tStreamer
			prOpts.HookMaterializer = mat
			out.Takeover = transport.NewProcReceiveTakeover(prOpts)
		} else {
			// Missing `proc-receive` hook fails selected commands as `ErrPushHookRefused`
			// without crashing unselected commands in a non-atomic push.
			out.Takeover = transport.PushTakeoverFunc(func(_ context.Context, req transport.PushTakeoverRequest) ([]transport.TakeoverCommandResult, error) {
				var cmds []transport.PushCommand
				for _, g := range req.Groups {
					cmds = append(cmds, transport.PushCommand{Old: g.Old, New: g.New, Ref: g.ResolvedName})
				}
				return nil, &transport.PushHookRefusedError{
					Hook:       "proc-receive",
					Commands:   cmds,
					NotStarted: true,
					Reason:     "cannot find hook 'proc-receive'",
				}
			})
		}
	}

	return out, nil
}

// ResolvePackObjectsHook translates `uploadpack.packObjectsHook` strictly from
// protected configuration scopes (`ScopeSystem` and `ScopeGlobal`, ignoring
// local and worktree scopes) into a [transport.PackProvider] gated by `auth`
// and `streamer` (`RolePackObjectsHook`).
func ResolvePackObjectsHook(
	view *config.View,
	e host.Environment,
	workingDir string,
	idleTimeout time.Duration,
	auth host.ProgramAuthorizer,
	streamer host.ProgramStreamer,
) (transport.PackProvider, bool, error) {
	if view == nil {
		return nil, false, nil
	}
	var chosen config.Entry
	found := false
	pv := view.ProtectedView()
	entries, _ := pv.Entries()
	for _, entry := range entries {
		if entry.Key.Section() != "uploadpack" || entry.Key.HasSubsection() || entry.Key.Name() != "packobjectshook" {
			continue
		}
		chosen = entry
		found = true
	}
	if !found {
		return nil, false, nil
	}
	rawCmd, err := chosen.StringValue()
	if err != nil {
		return nil, false, wrapConversionErr(chosen.Key.String(), chosen.Value, chosen.Origin, err.Error(), err)
	}
	if rawCmd == "" {
		return nil, false, nil
	}
	prog, args, _ := host.PrepareShellCommandPrefix("", rawCmd)
	poOpts := transport.DefaultPackObjectsHookOptions()
	poOpts.Program = prog
	poOpts.Args = args
	poOpts.Env = flattenEnvironment(e)
	poOpts.WorkingDir = workingDir
	if idleTimeout > 0 {
		poOpts.IdleTimeout = idleTimeout
	}
	poOpts.Authorizer = AdaptProgramAuthorizer(auth, chosen.Origin)
	poOpts.Streamer = AdaptProcessStreamer(streamer, chosen.Origin)
	return transport.NewPackObjectsHookProvider(poOpts), true, nil
}

// DirectoryHelperQuarantineOptions configures [NewDirectoryHelperQuarantine]
// over a directory-backed repository layout paired with
// [DefaultDirectoryHelperQuarantineOptions].
type DirectoryHelperQuarantineOptions struct {
	GitDir             string
	CommonDir          string
	WorkingDir         string
	RealHomeDir        string
	SourceLoader       config.SourceLoader
	Editor             config.Editor
	BaseSources        []config.Source
	ExtraSources       []config.Source
	IncludeLoader      config.IncludeLoader
	IncludeAuthorizer  file.IncludeAuthorizer
	ConditionEvaluator config.ConditionEvaluator
	PathContext        config.PathContext
	EditOptions        file.EditOptions
}

// DefaultDirectoryHelperQuarantineOptions returns zero-initialized
// [DirectoryHelperQuarantineOptions].
func DefaultDirectoryHelperQuarantineOptions() DirectoryHelperQuarantineOptions {
	return DirectoryHelperQuarantineOptions{}
}

// NewDirectoryHelperQuarantine constructs a
// [remotehelper.DirectoryQuarantineProvider] that creates a private
// Git-readable repository view (`HEAD`, `refs/`, `objects/`, copied `config`
// and `shallow`) and an empty quarantine object directory (`pack/`,
// `info/alternates` referencing the real object directory and its alternates),
// inspects pack/loose/shallow/config receipts after helper exit, and atomically
// applies helper configuration edits via `file.EditTarget`.
func NewDirectoryHelperQuarantine(opts DirectoryHelperQuarantineOptions) remotehelper.DirectoryQuarantineProvider {
	return remotehelper.DirectoryQuarantineProviderFunc(func(ctx context.Context, req remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
		commonDir := cmp.Or(opts.CommonDir, opts.GitDir)
		gitDir := cmp.Or(opts.GitDir, commonDir)
		if commonDir == "" {
			svc := transport.ServiceUploadPack
			if req.ForPush {
				svc = transport.ServiceReceivePack
			}
			return nil, &transport.CapabilityMissingError{
				Service: svc,
				Phase:   "quarantine",
				Feature: "directory",
				Reason:  "no directory-backed repository path configured",
			}
		}
		format := req.Format
		if format == object.FormatUnset {
			format = object.SHA1
		}

		rootTmp, err := os.MkdirTemp("", "gitgo-helper-view-*")
		if err != nil {
			return nil, err
		}
		cleanupAll := func() { _ = fsio.RemoveTreeNoFollow(context.Background(), rootTmp, nil) }

		privGitDir := filepath.Join(rootTmp, "gitdir")
		quarObjDir := filepath.Join(rootTmp, "quarantine-objects")
		for _, sub := range []string{
			filepath.Join(privGitDir, "objects", "pack"),
			filepath.Join(privGitDir, "objects", "info"),
			filepath.Join(privGitDir, "refs", "heads"),
			filepath.Join(privGitDir, "refs", "tags"),
			filepath.Join(privGitDir, "info"),
			filepath.Join(quarObjDir, "pack"),
			filepath.Join(quarObjDir, "info"),
		} {
			if err := os.MkdirAll(sub, 0o700); err != nil {
				cleanupAll()
				return nil, err
			}
		}

		realObjDir := filepath.Join(commonDir, "objects")
		altList := buildAlternatesPathList(realObjDir)
		altContent := []byte(strings.Join(altList, "\n") + "\n")
		if err := fsio.WriteFileNoFollow(filepath.Join(quarObjDir, "info", "alternates"), altContent, 0o600); err != nil {
			cleanupAll()
			return nil, err
		}
		if err := fsio.WriteFileNoFollow(filepath.Join(privGitDir, "objects", "info", "alternates"), altContent, 0o600); err != nil {
			cleanupAll()
			return nil, err
		}

		// Populate private `HEAD`, loose symbolic refs, and sorted peeled `packed-refs` snapshot from `req.LocalReferences`.
		headContent := "ref: refs/heads/main\n"
		var directRefs []reference.Ref
		var symRefs []reference.Ref
		if req.LocalReferences != nil {
			collectFn := func(r reference.Ref) error {
				nameStr := r.Name
				if nameStr == "HEAD" {
					if r.Value.IsSymbolic() {
						headContent = "ref: " + r.Value.Target().String() + "\n"
					} else if r.Value.IsDirect() {
						headContent = r.Value.TargetID().String() + "\n"
					}
					return nil
				}
				if strings.HasPrefix(nameStr, "refs/") {
					if r.Value.IsDirect() {
						directRefs = append(directRefs, r)
					} else if r.Value.IsSymbolic() {
						symRefs = append(symRefs, r)
					}
				}
				return nil
			}
			var sErr error
			if ps, ok := req.LocalReferences.(reference.PeeledScanner); ok {
				sErr = ps.EachPeeled(ctx, "", collectFn)
			} else {
				sErr = req.LocalReferences.Each(ctx, "", collectFn)
			}
			if sErr != nil {
				cleanupAll()
				return nil, sErr
			}
		}
		if err := fsio.WriteFileNoFollow(filepath.Join(privGitDir, "HEAD"), []byte(headContent), 0o600); err != nil {
			cleanupAll()
			return nil, err
		}
		if len(directRefs) > 0 {
			slices.SortFunc(directRefs, func(a, b reference.Ref) int {
				return strings.Compare(a.Name, b.Name)
			})
			var packedLines strings.Builder
			packedLines.WriteString("# pack-refs with: peeled fully-peeled sorted \n")
			for _, r := range directRefs {
				packedLines.WriteString(r.Value.TargetID().String())
				packedLines.WriteByte(' ')
				packedLines.WriteString(r.Name)
				packedLines.WriteByte('\n')
				if peeled, ok := r.Value.PeeledID(); ok && peeled.IsSet() && !peeled.IsNull() {
					packedLines.WriteByte('^')
					packedLines.WriteString(peeled.String())
					packedLines.WriteByte('\n')
				}
			}
			if err := fsio.WriteFileNoFollow(filepath.Join(privGitDir, "packed-refs"), []byte(packedLines.String()), 0o600); err != nil {
				cleanupAll()
				return nil, err
			}
		}
		for _, sr := range symRefs {
			relPath, ok := cleanConfinedGitSubpath(sr.Name)
			if !ok {
				continue
			}
			symPath := filepath.Join(privGitDir, relPath)
			if err := os.MkdirAll(filepath.Dir(symPath), 0o700); err != nil {
				cleanupAll()
				return nil, err
			}
			if err := fsio.WriteFileNoFollow(symPath, []byte("ref: "+sr.Value.Target().String()+"\n"), 0o600); err != nil {
				cleanupAll()
				return nil, err
			}
		}

		// Stage any authorized marks files inside `privGitDir` when advertised as relative `.git` paths.
		for advPath, hostPath := range req.MarksHostPaths {
			if hostPath == "" {
				continue
			}
			relMarks := strings.TrimPrefix(filepath.ToSlash(advPath), ".git/")
			relClean, ok := cleanConfinedGitSubpath(relMarks)
			if !ok {
				continue
			}
			if _, rawMarks, mErr := fsio.ReadNonDir(hostPath); mErr == nil {
				dstMarks := filepath.Join(privGitDir, relClean)
				if err := os.MkdirAll(filepath.Dir(dstMarks), 0o700); err != nil {
					cleanupAll()
					return nil, err
				}
				if err := fsio.WriteFileNoFollow(dstMarks, rawMarks, 0o600); err != nil {
					cleanupAll()
					return nil, err
				}
			}
		}

		// Write flattened initial `config` snapshot into `privGitDir/config` (resolving relative `[include]` and `config.worktree` against the real repository).
		realConfigPath := filepath.Join(commonDir, "config")
		privConfigBytes, cfgBuildErr := buildFlattenedPrivateConfig(ctx, opts, realConfigPath, commonDir, gitDir, headContent, format, req.ProtocolVersion)
		if cfgBuildErr != nil {
			cleanupAll()
			return nil, cfgBuildErr
		}
		privConfigPath := filepath.Join(privGitDir, "config")
		if err := fsio.WriteFileNoFollow(privConfigPath, privConfigBytes, 0o600); err != nil {
			cleanupAll()
			return nil, err
		}

		// Write initial `shallow` snapshot when observed shallow roots exist.
		privShallowPath := filepath.Join(privGitDir, "shallow")
		var initialShallowBytes []byte
		if len(req.ObservedShallow) > 0 {
			shOut, sErr := shallow.FormatFile(format, req.ObservedShallow)
			if sErr != nil {
				cleanupAll()
				return nil, sErr
			}
			initialShallowBytes = shOut
			if err := fsio.WriteFileNoFollow(privShallowPath, initialShallowBytes, 0o600); err != nil {
				cleanupAll()
				return nil, err
			}
		} else if req.ObservedShallow == nil {
			if _, rawSh, sErr := fsio.ReadNonDir(filepath.Join(commonDir, "shallow")); sErr == nil {
				initialShallowBytes = rawSh
				if err := fsio.WriteFileNoFollow(privShallowPath, rawSh, 0o600); err != nil {
					cleanupAll()
					return nil, err
				}
			}
		}

		srcLoader := opts.SourceLoader
		if fn, ok := srcLoader.(config.SourceLoaderFunc); ok && fn == nil {
			srcLoader = nil
		}
		cfgEditor := opts.Editor
		if fn, ok := cfgEditor.(config.EditorFunc); ok && fn == nil {
			cfgEditor = nil
		}

		return &dirHelperQuarantineSession{
			rootTmp:         rootTmp,
			workDir:         cmp.Or(opts.WorkingDir, gitDir),
			privGitDir:      privGitDir,
			quarObjDir:      quarObjDir,
			altDirs:         altList,
			format:          format,
			privConfigPath:  privConfigPath,
			baselineConfig:  privConfigBytes,
			privShallowPath: privShallowPath,
			baselineShallow: initialShallowBytes,
			realConfigPath:  realConfigPath,
			sourceLoader:    srcLoader,
			editor:          cfgEditor,
			editOpts:        opts.EditOptions,
		}, nil
	})
}

type dirHelperQuarantineSession struct {
	mu              sync.Mutex
	openFiles       []*os.File
	rootTmp         string
	workDir         string
	privGitDir      string
	quarObjDir      string
	altDirs         []string
	format          object.Format
	privConfigPath  string
	baselineConfig  []byte
	privShallowPath string
	baselineShallow []byte
	realConfigPath  string
	sourceLoader    config.SourceLoader
	editor          config.Editor
	editOpts        file.EditOptions
}

func (s *dirHelperQuarantineSession) WorkingDir() string    { return s.workDir }
func (s *dirHelperQuarantineSession) PrivateGitDir() string { return s.privGitDir }

func (s *dirHelperQuarantineSession) Environment(baseEnv []string) []string {
	out := make([]string, 0, len(baseEnv)+6)
	for _, kv := range baseEnv {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_QUARANTINE_PATH", "GIT_SHALLOW_FILE", "GIT_PROTOCOL":
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GIT_DIR="+s.privGitDir,
		"GIT_COMMON_DIR="+s.privGitDir,
		"GIT_OBJECT_DIRECTORY="+s.quarObjDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(s.altDirs, string(os.PathListSeparator)),
		"GIT_QUARANTINE_PATH="+s.quarObjDir,
		"GIT_SHALLOW_FILE="+s.privShallowPath,
	)
	return out
}

func (s *dirHelperQuarantineSession) trackOpenFile(path string) (*os.File, int64, error) {
	f, err := fsio.OpenSharedRead(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	s.mu.Lock()
	s.openFiles = append(s.openFiles, f)
	s.mu.Unlock()
	return f, fi.Size(), nil
}

func (s *dirHelperQuarantineSession) closeOpenFiles() {
	s.mu.Lock()
	files := s.openFiles
	s.openFiles = nil
	s.mu.Unlock()
	for _, f := range files {
		_ = f.Close()
	}
}

func readOptionalSidecar(path string) []byte {
	_, b, err := fsio.ReadNonDir(path)
	if err != nil {
		return nil
	}
	if b == nil {
		return []byte{}
	}
	return b
}

func (s *dirHelperQuarantineSession) InspectReceipt(ctx context.Context, _ remotehelper.VerificationBounds) (remotehelper.DirectoryQuarantineReceipt, error) {
	if err := ctx.Err(); err != nil {
		return remotehelper.DirectoryQuarantineReceipt{}, err
	}
	var rec remotehelper.DirectoryQuarantineReceipt

	// 1. Scan quarantine `pack/` directory.
	packDir := filepath.Join(s.quarObjDir, "pack")
	if entries, err := os.ReadDir(packDir); err == nil {
		for _, de := range entries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".pack") {
				continue
			}
			stem := strings.TrimSuffix(de.Name(), ".pack")
			pf, pSize, pErr := s.trackOpenFile(filepath.Join(packDir, de.Name()))
			if pErr != nil {
				s.closeOpenFiles()
				return rec, pErr
			}
			_, promErr := os.Stat(filepath.Join(packDir, stem+".promisor"))
			rec.Packs = append(rec.Packs, remotehelper.QuarantinePackItem{
				Stem:        stem,
				PackPath:    filepath.Join("pack", de.Name()),
				IdxPath:     filepath.Join("pack", stem+".idx"),
				Pack:        pf,
				PackSize:    pSize,
				IdxBytes:    readOptionalSidecar(filepath.Join(packDir, stem+".idx")),
				RevBytes:    readOptionalSidecar(filepath.Join(packDir, stem+".rev")),
				MtimesBytes: readOptionalSidecar(filepath.Join(packDir, stem+".mtimes")),
				Promisor:    promErr == nil,
			})
		}
	}

	// 2. Scan quarantine loose fanout directories `00`..`ff`.
	if fanouts, err := os.ReadDir(s.quarObjDir); err == nil {
		for _, fan := range fanouts {
			if !fan.IsDir() || len(fan.Name()) != 2 || !isLowerHex2(fan.Name()) {
				continue
			}
			subDir := filepath.Join(s.quarObjDir, fan.Name())
			files, fErr := os.ReadDir(subDir)
			if fErr != nil {
				s.closeOpenFiles()
				return rec, fErr
			}
			for _, lf := range files {
				if lf.IsDir() || strings.HasPrefix(lf.Name(), "tmp_obj_") {
					continue
				}
				hexID := fan.Name() + lf.Name()
				parsedID, iErr := object.ParseID(s.format, hexID)
				if iErr != nil {
					s.closeOpenFiles()
					return rec, iErr
				}
				lFile, lSize, rErr := s.trackOpenFile(filepath.Join(subDir, lf.Name()))
				if rErr != nil {
					s.closeOpenFiles()
					return rec, rErr
				}
				rec.Loose = append(rec.Loose, remotehelper.QuarantineLooseItem{
					ID:   parsedID,
					Path: filepath.Join(fan.Name(), lf.Name()),
					Data: lFile,
					Size: lSize,
				})
			}
		}
	}

	// 3. Check private `shallow` file.
	if _, shBytes, err := fsio.ReadNonDir(s.privShallowPath); err == nil {
		if !bytes.Equal(shBytes, s.baselineShallow) {
			if shBytes == nil {
				shBytes = []byte{}
			}
			rec.ShallowBytes = shBytes
		}
	} else if len(s.baselineShallow) > 0 && errors.Is(err, os.ErrNotExist) {
		rec.ShallowBytes = []byte{}
	}

	// 4. Compute configuration changes against `s.baselineConfig`.
	changes, cErr := s.diffPrivateConfig()
	if cErr != nil {
		s.closeOpenFiles()
		return rec, cErr
	}
	rec.ConfigChanges = changes
	return rec, nil
}

func isLowerHex2(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := range 2 {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *dirHelperQuarantineSession) diffPrivateConfig() ([]remotehelper.HelperConfigChange, error) {
	_, afterBytes, err := fsio.ReadNonDir(s.privConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if bytes.Equal(afterBytes, s.baselineConfig) {
		return nil, nil
	}
	beforeSrc, err := config.Parse(s.baselineConfig, config.Origin{Kind: config.OriginKindFile, Name: s.privConfigPath})
	if err != nil {
		return nil, err
	}
	afterSrc, err := config.Parse(afterBytes, config.Origin{Kind: config.OriginKindFile, Name: s.privConfigPath})
	if err != nil {
		return nil, err
	}
	beforeByKey := groupConfigValuesByKey(beforeSrc.Entries)
	afterByKey := groupConfigValuesByKey(afterSrc.Entries)

	var changes []remotehelper.HelperConfigChange
	allKeys := make([]string, 0, len(beforeByKey)+len(afterByKey))
	seen := make(map[string]bool)
	for _, e := range beforeSrc.Entries {
		ks := e.Key.String()
		if !seen[ks] {
			seen[ks] = true
			allKeys = append(allKeys, ks)
		}
	}
	for _, e := range afterSrc.Entries {
		ks := e.Key.String()
		if !seen[ks] {
			seen[ks] = true
			allKeys = append(allKeys, ks)
		}
	}

	for _, ks := range allKeys {
		bVals := beforeByKey[ks]
		aVals := afterByKey[ks]
		if slices.Equal(bVals, aVals) {
			continue
		}
		if len(aVals) == 0 {
			changes = append(changes, remotehelper.HelperConfigChange{
				Op:  remotehelper.ConfigChangeUnsetAll,
				Key: ks,
			})
			continue
		}
		if len(aVals) == 1 {
			changes = append(changes, remotehelper.HelperConfigChange{
				Op:    remotehelper.ConfigChangeSet,
				Key:   ks,
				Value: aVals[0],
			})
			continue
		}
		if len(aVals) > len(bVals) && len(bVals) > 0 && slices.Equal(aVals[:len(bVals)], bVals) {
			for _, v := range aVals[len(bVals):] {
				changes = append(changes, remotehelper.HelperConfigChange{
					Op:    remotehelper.ConfigChangeAdd,
					Key:   ks,
					Value: v,
				})
			}
			continue
		}
		if len(bVals) > 0 {
			changes = append(changes, remotehelper.HelperConfigChange{
				Op:  remotehelper.ConfigChangeUnsetAll,
				Key: ks,
			})
		}
		for _, v := range aVals {
			changes = append(changes, remotehelper.HelperConfigChange{
				Op:    remotehelper.ConfigChangeAdd,
				Key:   ks,
				Value: v,
			})
		}
	}
	return changes, nil
}

func groupConfigValuesByKey(entries []config.Entry) map[string][]string {
	m := make(map[string][]string)
	for _, e := range entries {
		v, err := e.StringValue()
		if err != nil {
			if e.Valueless {
				v = "true"
			}
		}
		ks := e.Key.String()
		m[ks] = append(m[ks], v)
	}
	return m
}

func (s *dirHelperQuarantineSession) ApplyConfigChanges(ctx context.Context) ([]remotehelper.HelperConfigChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	changes, err := s.diffPrivateConfig()
	if err != nil || len(changes) == 0 {
		return changes, err
	}
	if s.editor == nil && s.realConfigPath == "" {
		return changes, nil
	}
	existingKeys := make(map[string]bool)
	if s.sourceLoader != nil {
		localSrc, found, lErr := s.sourceLoader.LoadSource(ctx, config.ScopeLocal)
		if lErr != nil {
			return changes, lErr
		}
		if found {
			for _, e := range localSrc.Entries {
				existingKeys[e.Key.String()] = true
			}
		}
	} else if s.realConfigPath != "" {
		if _, rawTarget, rErr := fsio.ReadNonDir(s.realConfigPath); rErr == nil {
			if targetSrc, pErr := config.Parse(rawTarget, config.Origin{Kind: config.OriginKindFile, Name: s.realConfigPath}); pErr == nil {
				for _, e := range targetSrc.Entries {
					existingKeys[e.Key.String()] = true
				}
			}
		} else if !errors.Is(rErr, os.ErrNotExist) {
			return changes, rErr
		}
	}

	ops := make([]config.EditOp, 0, len(changes))
	for _, ch := range changes {
		k, kErr := config.ParseKey(ch.Key)
		if kErr != nil {
			return changes, kErr
		}
		ks := k.String()
		switch ch.Op {
		case remotehelper.ConfigChangeSet:
			existingKeys[ks] = true
			ops = append(ops, config.EditOp{
				Kind:  config.EditReplaceAll,
				Key:   k,
				Value: ch.Value,
			})
		case remotehelper.ConfigChangeAdd:
			existingKeys[ks] = true
			ops = append(ops, config.EditOp{
				Kind:  config.EditAdd,
				Key:   k,
				Value: ch.Value,
			})
		case remotehelper.ConfigChangeUnset, remotehelper.ConfigChangeUnsetAll:
			if !existingKeys[ks] {
				continue
			}
			delete(existingKeys, ks)
			ops = append(ops, config.EditOp{
				Kind: config.EditUnsetAll,
				Key:  k,
			})
		}
	}
	if len(ops) == 0 {
		return changes, nil
	}
	if s.editor != nil {
		if _, err := s.editor.Edit(ctx, config.ScopeLocal, ops...); err != nil {
			return changes, err
		}
		return changes, nil
	}
	if _, err := file.EditFile(ctx, s.realConfigPath, s.editOpts, ops...); err != nil {
		return changes, err
	}
	return changes, nil
}

func (s *dirHelperQuarantineSession) Discard() error {
	s.closeOpenFiles()
	if s.rootTmp == "" {
		return nil
	}
	return fsio.RemoveTreeNoFollow(context.Background(), s.rootTmp, nil)
}

func cleanConfinedGitSubpath(rel string) (string, bool) {
	slashed := strings.TrimPrefix(filepath.ToSlash(rel), "/")
	if slashed == "" || strings.IndexByte(slashed, 0) >= 0 {
		return "", false
	}
	for comp := range strings.SplitSeq(slashed, "/") {
		if comp == "" || comp == "." || comp == ".." {
			return "", false
		}
	}
	return filepath.FromSlash(slashed), true
}

func buildFlattenedPrivateConfig(
	ctx context.Context,
	opts DirectoryHelperQuarantineOptions,
	realConfigPath string,
	commonDir string,
	gitDir string,
	headContent string,
	format object.Format,
	protoVer transport.ProtocolVersion,
) ([]byte, error) {
	origin := config.Origin{Kind: config.OriginKindFile, Scope: config.ScopeLocal, Name: realConfigPath}
	var base []byte
	if format == object.SHA256 {
		base = []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectformat = sha256\n")
	} else {
		base = []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	}

	loader := opts.SourceLoader
	if fn, ok := loader.(config.SourceLoaderFunc); ok && fn == nil {
		loader = nil
	}

	var fallbackRawBytes []byte
	loaded, lErr := file.LoadRepositorySources(ctx, file.RepositorySourceLoadOptions{
		CommonDir:                      commonDir,
		GitDir:                         gitDir,
		LocalPath:                      realConfigPath,
		SourceLoader:                   loader,
		IncludeAmbientScopesFromLoader: true,
		BaseSources:                    opts.BaseSources,
		ExtraSources:                   opts.ExtraSources,
	})
	if lErr != nil {
		if loader == nil && realConfigPath != "" {
			if _, rawBytes, rErr := fsio.ReadNonDir(realConfigPath); rErr == nil {
				fallbackRawBytes = slices.Clone(rawBytes)
			} else {
				return nil, lErr
			}
		} else {
			return nil, lErr
		}
	}

	sources := loaded.Sources
	var flatEntries []config.Entry
	if fallbackRawBytes != nil && len(sources) == 0 {
		base = fallbackRawBytes
	} else if len(sources) > 0 {
		effGitDir := cmp.Or(gitDir, commonDir)
		headBranch := file.GitDirHEADBranch(effGitDir)
		if branch, ok := strings.CutPrefix(strings.TrimSpace(headContent), "ref: refs/heads/"); ok && branch != "" {
			b := branch
			headBranch = func() (string, bool) { return b, true }
		}
		expView, eErr := file.ExpandRepositorySources(ctx, sources, file.RepositoryExpandOptions{
			CommonDir:          commonDir,
			GitDir:             effGitDir,
			WorktreeRoot:       opts.WorkingDir,
			RealHomeDir:        opts.RealHomeDir,
			IncludeLoader:      opts.IncludeLoader,
			IncludeAuthorizer:  opts.IncludeAuthorizer,
			ConditionEvaluator: opts.ConditionEvaluator,
			PathContext:        opts.PathContext,
			HeadBranch:         headBranch,
		})
		if eErr != nil {
			return nil, eErr
		}
		all, _ := expView.Entries()
		for _, e := range all {
			if e.Key.Section() == "include" || e.Key.Section() == "includeif" {
				continue
			}
			flatEntries = append(flatEntries, e)
		}
	}

	if len(flatEntries) > 0 {
		cur := base
		seenCoreVer := false
		for _, e := range flatEntries {
			if e.Key.Section() == "core" && !e.Key.HasSubsection() && (e.Key.Name() == "repositoryformatversion" || e.Key.Name() == "bare") {
				seenCoreVer = true
			}
		}
		if seenCoreVer {
			cur = nil
		}
		for _, e := range flatEntries {
			next, edErr := config.EditBytesContext(ctx, cur, origin, config.EditOp{
				Kind:      config.EditAdd,
				Key:       e.Key,
				Value:     e.Value,
				Valueless: e.Valueless,
			})
			if edErr != nil {
				return nil, edErr
			}
			cur = next
		}
		base = cur
	}

	if protoVer == transport.ProtocolV1 || protoVer == transport.ProtocolV2 {
		verNum := "1"
		if protoVer == transport.ProtocolV2 {
			verNum = "2"
		}
		next, edErr := config.EditBytesContext(ctx, base, origin, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("protocol", "", "version"),
			Value: verNum,
		})
		if edErr != nil {
			return nil, edErr
		}
		base = next
	}
	return base, nil
}
