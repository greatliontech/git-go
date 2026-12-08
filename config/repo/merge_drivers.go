package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
)

// MergeCommandDriverEvent describes output or skip activity from an external
// `merge.<name>.driver` subprocess without mixing stdout/stderr into merged
// file content.
type MergeCommandDriverEvent struct {
	Driver  string
	Path    string
	Skipped bool
	Stdout  []byte
	Stderr  []byte
}

// MergeCommandDriverEventSink receives [MergeCommandDriverEvent] notifications.
type MergeCommandDriverEventSink interface {
	OnCommandDriverEvent(event MergeCommandDriverEvent)
}

// MergeCommandDriverEventSinkFunc adapts an ordinary function to [MergeCommandDriverEventSink].
type MergeCommandDriverEventSinkFunc func(event MergeCommandDriverEvent)

// OnCommandDriverEvent invokes f(event) when f is non-nil.
func (f MergeCommandDriverEventSinkFunc) OnCommandDriverEvent(event MergeCommandDriverEvent) {
	if f == nil {
		return
	}
	f(event)
}

// MergeCommandDriverOptions configures [NewMergeCommandDriver].
type MergeCommandDriverOptions struct {
	Name         string
	Command      string
	Origin       config.Origin
	Authorizer   host.ProgramAuthorizer
	Runner       host.ProgramRunner
	ShellProgram string
	WorkingDir   string
	Env          []string
	TempDir      string
	Skip         bool
	Events       MergeCommandDriverEventSink
}

// DefaultMergeCommandDriverOptions returns [MergeCommandDriverOptions]
// defaulting ShellProgram to "sh".
func DefaultMergeCommandDriverOptions() MergeCommandDriverOptions {
	return MergeCommandDriverOptions{
		ShellProgram: "sh",
	}
}

func normalizeDriverTempPath(rawPath string) string {
	p := filepath.ToSlash(rawPath)
	if (len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && p[2] == '\\') ||
		strings.HasPrefix(p, `\\`) {
		p = strings.ReplaceAll(p, "\\", "/")
	}
	return p
}

func isShellSafeMergePath(p string) bool {
	if len(p) == 0 || p[0] == '-' || p[0] == '~' {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '.', c == '/', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

func formatMergeTempPlaceholder(rawPath string, inSingle, inDouble bool) string {
	norm := normalizeDriverTempPath(rawPath)
	if inSingle {
		return strings.ReplaceAll(norm, "'", `'\''`)
	}
	if inDouble {
		var sb strings.Builder
		sb.Grow(len(norm))
		for i := 0; i < len(norm); i++ {
			c := norm[i]
			if c == '"' || c == '\\' || c == '$' || c == '`' {
				sb.WriteByte('\\')
			}
			sb.WriteByte(c)
		}
		return sb.String()
	}
	if isShellSafeMergePath(norm) {
		return norm
	}
	return quote.SQQuote(norm)
}

func resolveIsolatedTempDir(explicitTempDir, fallbackDir string, env []string) string {
	if explicitTempDir != "" {
		return explicitTempDir
	}
	foldCase := runtime.GOOS == "windows"
	for _, key := range [...]string{"TMPDIR", "TMP", "TEMP"} {
		var val string
		for _, kv := range env {
			eq := strings.IndexByte(kv, '=')
			if eq <= 0 {
				continue
			}
			k, v := kv[:eq], kv[eq+1:]
			if k == key || (foldCase && strings.EqualFold(k, key)) {
				val = v
			}
		}
		if val != "" {
			return val
		}
	}
	return fallbackDir
}

// ExpandMergeDriverCommand expands `%O`, `%A`, `%B`, `%L`, `%P`, `%S`, `%X`,
// `%Y`, and `%%` placeholders in cmdTemplate while preserving unknown `%`
// sequences verbatim.
func ExpandMergeDriverCommand(
	cmdTemplate string,
	baseFile, oursFile, theirsFile string,
	markerSize int,
	path string,
	baseLabel, oursLabel, theirsLabel string,
) string {
	var sb strings.Builder
	sb.Grow(len(cmdTemplate) + 64)
	inSingle := false
	inDouble := false
	for i := 0; i < len(cmdTemplate); i++ {
		c := cmdTemplate[i]
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			sb.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			sb.WriteByte(c)
			continue
		}
		if c == '\\' && !inSingle && i+1 < len(cmdTemplate) && cmdTemplate[i+1] != '%' {
			sb.WriteByte(c)
			sb.WriteByte(cmdTemplate[i+1])
			i++
			continue
		}
		if c != '%' {
			sb.WriteByte(c)
			continue
		}
		if i+1 >= len(cmdTemplate) {
			sb.WriteByte('%')
			break
		}
		next := cmdTemplate[i+1]
		switch next {
		case '%':
			sb.WriteByte('%')
			i++
		case 'O':
			sb.WriteString(formatMergeTempPlaceholder(baseFile, inSingle, inDouble))
			i++
		case 'A':
			sb.WriteString(formatMergeTempPlaceholder(oursFile, inSingle, inDouble))
			i++
		case 'B':
			sb.WriteString(formatMergeTempPlaceholder(theirsFile, inSingle, inDouble))
			i++
		case 'L':
			sb.WriteString(strconv.Itoa(markerSize))
			i++
		case 'P':
			sb.WriteString(quote.SQQuote(path))
			i++
		case 'S':
			sb.WriteString(quote.SQQuote(baseLabel))
			i++
		case 'X':
			sb.WriteString(quote.SQQuote(oursLabel))
			i++
		case 'Y':
			sb.WriteString(quote.SQQuote(theirsLabel))
			i++
		default:
			// Unknown % sequence retains literal '%' and advances normally to next byte.
			sb.WriteByte('%')
		}
	}
	return sb.String()
}

type commandMergeDriver struct {
	opts MergeCommandDriverOptions
}

// NewMergeCommandDriver constructs a [mergetext.Driver] executing an external
// `merge.<name>.driver` shell command over three private temporary files under
// [host.ProgramAuthorizer] and [host.ProgramRunner] containment.
func NewMergeCommandDriver(opts MergeCommandDriverOptions) mergetext.Driver {
	cp := opts
	cp.Env = slices.Clone(opts.Env)
	if cp.ShellProgram == "" {
		cp.ShellProgram = "sh"
	}
	return commandMergeDriver{opts: cp}
}

func (d commandMergeDriver) MergeContent(ctx context.Context, req mergetext.DriverRequest) (mergetext.DriverResult, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in MergeCommandDriver.MergeContent is misuse")
	}
	if d.opts.Command == "" {
		return mergetext.DriverResult{}, &mergetext.InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Driver",
			Value:  d.opts.Name,
			Reason: "configured merge driver lacks command line",
		}
	}
	if err := ctx.Err(); err != nil {
		return mergetext.DriverResult{}, err
	}

	// Explicit skip returns the binary driver's unfavored result without checking
	// permission or spawning the command.
	if d.opts.Skip {
		if d.opts.Events != nil {
			d.opts.Events.OnCommandDriverEvent(MergeCommandDriverEvent{
				Driver:  d.opts.Name,
				Path:    req.Path,
				Skipped: true,
			})
		}
		if req.Inner {
			return mergetext.DriverResult{
				Content: slices.Clone(req.Base),
				Clean:   true,
			}, nil
		}
		return mergetext.DriverResult{
			Content:        slices.Clone(req.Ours),
			Clean:          false,
			BinaryConflict: true,
		}, nil
	}

	// Authorize external command BEFORE creating temporary files or starting a
	// shell.
	authProbeReq := host.ProgramRequest{
		Program:    d.opts.Command,
		Role:       host.RoleMergeDriver,
		WorkingDir: d.opts.WorkingDir,
		Env:        slices.Clone(d.opts.Env),
		Origin:     d.opts.Origin,
	}
	if err := checkMergeProgramAuth(ctx, authProbeReq, d.opts.Authorizer, d.opts.Runner, req.Path); err != nil {
		return mergetext.DriverResult{}, err
	}

	markerSize := req.MarkerSize
	if markerSize <= 0 {
		markerSize = mergetext.DefaultMarkerSize
	}

	var tempPaths [3]string
	contents := [3][]byte{req.Base, req.Ours, req.Theirs}
	cleanupTemps := func() error {
		var retained []string
		var causes []error
		for _, p := range tempPaths {
			if p == "" {
				continue
			}
			if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retained = append(retained, p)
				causes = append(causes, rmErr)
			}
		}
		if len(retained) > 0 {
			return &mergetext.StorageFailureError{
				Operation: "cleanup-temp",
				Paths:     retained,
				Reason:    "failed to remove temporary merge-driver files",
				Cause:     errors.Join(causes...),
			}
		}
		return nil
	}

	useRelativeInWorkDir := d.opts.TempDir == "" && d.opts.WorkingDir != ""
	effTempDir := d.opts.WorkingDir
	if !useRelativeInWorkDir {
		effTempDir = resolveIsolatedTempDir(d.opts.TempDir, "", d.opts.Env)
	}
	if effTempDir == "" {
		return mergetext.DriverResult{}, &mergetext.StorageFailureError{
			Operation: "create-temp",
			Reason:    "no isolated TempDir, WorkingDir, or TMPDIR/TMP/TEMP in Env configured for external merge driver",
		}
	}

	var cmdPaths [3]string
	for i := range 3 {
		f, cErr := fsio.CreateTempFile(effTempDir, ".merge_file_", 0o600)
		if cErr != nil {
			_ = cleanupTemps()
			return mergetext.DriverResult{}, &mergetext.StorageFailureError{
				Operation: "create-temp",
				Reason:    "failed to create temporary merge-driver file",
				Cause:     cErr,
			}
		}
		tempPaths[i] = f.Name()
		if useRelativeInWorkDir {
			cmdPaths[i] = filepath.Base(tempPaths[i])
		} else {
			cmdPaths[i] = tempPaths[i]
		}
		_, wErr := f.Write(contents[i])
		clErr := f.Close()
		if err := errors.Join(wErr, clErr); err != nil {
			_ = cleanupTemps()
			return mergetext.DriverResult{}, &mergetext.StorageFailureError{
				Operation: "write-temp",
				Paths:     []string{tempPaths[i]},
				Reason:    "failed to populate temporary merge-driver file",
				Cause:     err,
			}
		}
	}

	expandedCmd := ExpandMergeDriverCommand(
		d.opts.Command,
		cmdPaths[0],
		cmdPaths[1],
		cmdPaths[2],
		markerSize,
		req.Path,
		req.BaseLabel,
		req.OursLabel,
		req.TheirsLabel,
	)

	execReq := host.ProgramRequest{
		Program:    d.opts.ShellProgram,
		Role:       host.RoleMergeDriver,
		Args:       []string{"-c", expandedCmd},
		WorkingDir: d.opts.WorkingDir,
		Env:        slices.Clone(d.opts.Env),
		Origin:     d.opts.Origin,
	}
	res, runErr := d.opts.Runner.RunProgram(ctx, execReq)
	if errors.Is(runErr, host.ErrProgramRefused) {
		cErr := cleanupTemps()
		refErr := wrapMergeProgramRefusal(d.opts.Command, host.RoleMergeDriver, req.Path, runErr)
		if cErr != nil {
			return mergetext.DriverResult{}, cErr
		}
		return mergetext.DriverResult{}, refErr
	}

	if d.opts.Events != nil && (len(res.Stdout) > 0 || len(res.Stderr) > 0) {
		d.opts.Events.OnCommandDriverEvent(MergeCommandDriverEvent{
			Driver: d.opts.Name,
			Path:   req.Path,
			Stdout: slices.Clone(res.Stdout),
			Stderr: slices.Clone(res.Stderr),
		})
	}

	if err := ctx.Err(); err != nil {
		if cErr := cleanupTemps(); cErr != nil {
			return mergetext.DriverResult{}, cErr
		}
		return mergetext.DriverResult{}, err
	}

	// Invocation failure (ExitCode < 0) or exit status > 128 fails as merge seam
	// failed.
	if res.ExitCode < 0 || res.ExitCode > 128 || (runErr != nil && res.ExitCode == 0) {
		cErr := cleanupTemps()
		seamErr := &mergetext.MergeSeamFailedError{
			Role:     mergetext.SeamDriver,
			Seam:     d.opts.Name,
			Path:     req.Path,
			Program:  d.opts.Command,
			ExitCode: res.ExitCode,
			HasExit:  true,
			Cause:    cmpError(runErr, fmt.Errorf("merge driver %q exited with status %d", d.opts.Name, res.ExitCode)),
		}
		if cErr != nil {
			return mergetext.DriverResult{}, cErr
		}
		return mergetext.DriverResult{}, seamErr
	}

	maxRes, hasMaxRes := req.MaxResultSize.Get()
	mergedBytes, tooLargeErr, readErr := readBoundedTempFile(tempPaths[1], req.Path, d.opts.Name, maxRes, hasMaxRes)
	cleanErr := cleanupTemps()
	if tooLargeErr != nil {
		if cleanErr != nil {
			return mergetext.DriverResult{}, cleanErr
		}
		return mergetext.DriverResult{}, tooLargeErr
	}
	if readErr != nil {
		if cleanErr != nil {
			return mergetext.DriverResult{}, cleanErr
		}
		return mergetext.DriverResult{}, &mergetext.StorageFailureError{
			Operation: "read-result",
			Paths:     []string{tempPaths[1]},
			Reason:    "failed to read merged output from ours temporary file",
			Cause:     readErr,
		}
	}
	if cleanErr != nil {
		return mergetext.DriverResult{}, cleanErr
	}

	return mergetext.DriverResult{
		Content: mergedBytes,
		Clean:   res.ExitCode == 0,
	}, nil
}

func readBoundedTempFile(tempPath, logicalPath, driverName string, maxBytes int64, hasMax bool) ([]byte, error, error) {
	if hasMax && maxBytes < 0 {
		return nil, nil, &mergetext.InvalidMergeOptionsError{
			Path:   logicalPath,
			Option: "MaxResultSize",
			Value:  strconv.FormatInt(maxBytes, 10),
			Reason: "MaxResultSize must be non-negative",
		}
	}
	f, err := fsio.OpenSharedRead(tempPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	if hasMax {
		if fi, sErr := f.Stat(); sErr == nil && fi.Size() > maxBytes {
			return nil, &mergetext.DriverResultTooLargeError{
				Path:   logicalPath,
				Driver: driverName,
				Size:   fi.Size(),
				Bound:  maxBytes,
			}, nil
		}
		data, rErr := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if rErr != nil {
			return nil, nil, rErr
		}
		if int64(len(data)) > maxBytes {
			return nil, &mergetext.DriverResultTooLargeError{
				Path:   logicalPath,
				Driver: driverName,
				Size:   int64(len(data)),
				Bound:  maxBytes,
			}, nil
		}
		return data, nil, nil
	}
	data, rErr := io.ReadAll(f)
	return data, nil, rErr
}

func cmpError(primary, fallback error) error {
	if primary != nil {
		return primary
	}
	return fallback
}

func checkMergeProgramAuth(
	ctx context.Context,
	req host.ProgramRequest,
	auth host.ProgramAuthorizer,
	runner host.ProgramRunner,
	path string,
) error {
	hasRunner := runner != nil
	if fn, ok := runner.(host.ProgramRunnerFunc); ok && fn == nil {
		hasRunner = false
	}
	if err := host.AuthorizeProgram(ctx, req, auth, hasRunner); err != nil {
		if errors.Is(err, host.ErrProgramRefused) {
			return wrapMergeProgramRefusal(req.Program, req.Role, path, err)
		}
		return err
	}
	return nil
}

func wrapMergeProgramRefusal(prog string, role host.ProgramRole, path string, cause error) error {
	reason := "external program execution refused"
	if path != "" {
		reason = fmt.Sprintf("external program execution refused for path %q", path)
	}
	return &merge.ProgramRefusedError{
		Program: prog,
		Role:    string(role),
		Reason:  reason,
		Cause:   cause,
	}
}
