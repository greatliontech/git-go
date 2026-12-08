package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/git-go/worktree/filterproto"
)

const gracefulProcessShutdownTimeout = 2 * time.Second

// FilterDriverConfig holds the resolved configuration settings for one named
// `filter.<name>.*` driver.
type FilterDriverConfig struct {
	Name       string
	Clean      string
	Smudge     string
	Process    string
	HasProcess bool
	Required   bool
	Origin     config.Origin
}

// TranslateFilterDrivers translates
// `filter.<name>.{clean,smudge,process,required}` entries from view into a map
// keyed by exact driver name.
func TranslateFilterDrivers(view *config.View) (map[string]FilterDriverConfig, error) {
	if view == nil {
		return map[string]FilterDriverConfig{}, nil
	}

	type acc struct {
		cfg           FilterDriverConfig
		processOrigin config.Origin
		cmdOrigin     config.Origin
		hasCmdOrigin  bool
		lastOrigin    config.Origin
	}

	entries, _ := view.Entries()
	byName := make(map[string]*acc)
	var names []string

	ensure := func(name string) *acc {
		a, ok := byName[name]
		if !ok {
			a = &acc{cfg: FilterDriverConfig{Name: name}}
			byName[name] = a
			names = append(names, name)
		}
		return a
	}

	for _, entry := range entries {
		if entry.Key.Section() != "filter" || !entry.Key.HasSubsection() {
			continue
		}
		driverName := entry.Key.Subsection()
		switch entry.Key.Name() {
		case "clean":
			val, err := entry.StringValue()
			if err != nil {
				return nil, err
			}
			a := ensure(driverName)
			a.cfg.Clean = val
			a.cmdOrigin = entry.Origin
			a.hasCmdOrigin = true
			a.lastOrigin = entry.Origin
		case "smudge":
			val, err := entry.StringValue()
			if err != nil {
				return nil, err
			}
			a := ensure(driverName)
			a.cfg.Smudge = val
			a.cmdOrigin = entry.Origin
			a.hasCmdOrigin = true
			a.lastOrigin = entry.Origin
		case "process":
			val, err := entry.StringValue()
			if err != nil {
				return nil, err
			}
			a := ensure(driverName)
			a.cfg.Process = val
			a.cfg.HasProcess = true
			a.processOrigin = entry.Origin
			a.lastOrigin = entry.Origin
		case "required":
			b, err := entry.Bool()
			if err != nil {
				return nil, err
			}
			a := ensure(driverName)
			a.cfg.Required = b
			a.lastOrigin = entry.Origin
		}
	}

	out := make(map[string]FilterDriverConfig, len(byName))
	for _, name := range names {
		a := byName[name]
		cfg := a.cfg
		if cfg.HasProcess {
			cfg.Clean = ""
			cfg.Smudge = ""
			cfg.Origin = a.processOrigin
		} else if a.hasCmdOrigin {
			cfg.Origin = a.cmdOrigin
		} else {
			cfg.Origin = a.lastOrigin
		}
		out[name] = cfg
	}
	return out, nil
}

// FilterDriverBuildOptions configures [BuildFilterDrivers].
type FilterDriverBuildOptions struct {
	Auth         host.ProgramAuthorizer
	Runner       host.ProgramRunner
	Streamer     host.ProgramStreamer
	ShellPath    string
	WorkingDir   string
	Env          []string
	SkipPrograms bool
	AllowDelay   bool
}

// DefaultFilterDriverBuildOptions returns baseline [FilterDriverBuildOptions] with nil
// program authorization/execution hooks (refusing external subprocesses until
// explicitly authorized and supplied) and SkipPrograms=false.
func DefaultFilterDriverBuildOptions() FilterDriverBuildOptions {
	return FilterDriverBuildOptions{}
}

type managedProcessClient struct {
	driverName    string
	client        *filterproto.Client
	activeStreams atomic.Int64
	graceful      atomic.Bool
}

// FilterDriverSet holds assembled [filter.Driver] instances and owns any
// reusable long-running [*filterproto.Client] connections created for
// `filter.<name>.process` drivers.
type FilterDriverSet struct {
	drivers       map[string]filter.Driver
	clients       []*managedProcessClient
	sessionCancel context.CancelFunc
}

var _ filter.DriverRegistry = (*FilterDriverSet)(nil)

// BuildFilterDrivers constructs a [*FilterDriverSet] from translated driver
// configs and opts.
func BuildFilterDrivers(configs map[string]FilterDriverConfig, opts FilterDriverBuildOptions) *FilterDriverSet {
	if len(configs) == 0 {
		return &FilterDriverSet{}
	}

	clonedEnv := slices.Clone(opts.Env)
	hasEnv := opts.Env != nil

	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	slices.Sort(names)

	drivers := make(map[string]filter.Driver, len(configs))
	var clients []*managedProcessClient
	var sessionCtx context.Context
	var sessionCancel context.CancelFunc

	for _, name := range names {
		cfg := configs[name]
		drv := filter.Driver{Required: cfg.Required}
		if cfg.HasProcess {
			if cfg.Process != "" {
				if sessionCtx == nil {
					sessionCtx, sessionCancel = context.WithCancel(context.Background())
				}
				mc := newProcessClient(sessionCtx, cfg, opts, clonedEnv, hasEnv)
				clients = append(clients, mc)
				stream := buildProcessDriverStream(mc, opts.SkipPrograms, opts.AllowDelay)
				drv.Clean = stream
				drv.Smudge = stream
			}
		} else {
			if cfg.Clean != "" {
				drv.Clean = buildSingleCommandStream(cfg.Clean, cfg.Origin, opts, clonedEnv, hasEnv)
			}
			if cfg.Smudge != "" {
				drv.Smudge = buildSingleCommandStream(cfg.Smudge, cfg.Origin, opts, clonedEnv, hasEnv)
			}
		}
		drivers[name] = drv
	}

	return &FilterDriverSet{
		drivers:       drivers,
		clients:       clients,
		sessionCancel: sessionCancel,
	}
}

// LookupDriver implements [filter.DriverRegistry].
func (s *FilterDriverSet) LookupDriver(name string) (filter.Driver, bool) {
	if s == nil || len(s.drivers) == 0 {
		return filter.Driver{}, false
	}
	drv, ok := s.drivers[name]
	return drv, ok
}

func wrapDrainError(ctx context.Context, driverName string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, host.ErrProgramRefused) {
		return err
	}
	var existing *filter.FailedError
	if errors.As(err, &existing) && existing != nil {
		return existing
	}
	path := ""
	reason := "delayed filter drain failed"
	var fpErr *filterproto.FilterError
	if errors.As(err, &fpErr) && fpErr != nil {
		path = fpErr.Path
		if fpErr.Detail != "" {
			reason = fpErr.Detail
		}
	}
	return &filter.FailedError{
		Path:      path,
		Direction: worktree.FilterSmudge,
		Driver:    driverName,
		Reason:    reason,
		Cause:     err,
	}
}

// DrainDelayed drains any remaining delayed smudge conversions across all
// long-running process clients in deterministic driver order.
func (s *FilterDriverSet) DrainDelayed(ctx context.Context) error {
	if ctx == nil {
		panic("config/repo: nil context.Context in FilterDriverSet.DrainDelayed is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	var firstErr error
	for _, mc := range s.clients {
		if err := mc.client.DrainDelayed(ctx); err != nil && firstErr == nil {
			firstErr = wrapDrainError(ctx, mc.driverName, err)
		}
	}
	return firstErr
}

// Close closes all long-running filter process clients owned by s, sending
// graceful stdin/stdout EOF to idle sessions and forcefully terminating
// sessions with active immediate streams, pending unretrieved blobs, or
// unresponsive shutdowns.
func (s *FilterDriverSet) Close() error {
	if s == nil {
		return nil
	}
	var firstErr error
	for _, mc := range s.clients {
		if mc.activeStreams.Load() == 0 && len(mc.client.PendingPaths()) == 0 {
			mc.graceful.Store(true)
		}
		if err := mc.client.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.sessionCancel != nil {
		s.sessionCancel()
	}
	return firstErr
}

type trackedInputReader struct {
	r   io.Reader
	mu  sync.Mutex
	err error
	eof bool
}

func (t *trackedInputReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil {
		t.mu.Lock()
		if errors.Is(err, io.EOF) {
			t.eof = true
		} else if t.err == nil {
			t.err = err
		}
		t.mu.Unlock()
	}
	return n, err
}

func (t *trackedInputReader) sourceErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *trackedInputReader) drainToEOF(ctx context.Context) error {
	var scratch [32 * 1024]byte
	for {
		t.mu.Lock()
		done := t.eof
		srcErr := t.err
		t.mu.Unlock()
		if srcErr != nil {
			return srcErr
		}
		if done {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := t.Read(scratch[:])
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if sErr := t.sourceErr(); sErr != nil {
				return sErr
			}
			return err
		}
	}
}

func buildSingleCommandStream(
	cmdTemplate string,
	origin config.Origin,
	opts FilterDriverBuildOptions,
	clonedEnv []string,
	hasEnv bool,
) filter.DriverStream {
	return filter.DriverStreamFunc(func(ctx context.Context, req filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		if opts.SkipPrograms {
			return io.NopCloser(src), true, nil
		}

		expanded := host.ExpandPercentPath(cmdTemplate, req.Path)
		prog, args := host.PrepareShellCommand(opts.ShellPath, expanded)
		tracked := &trackedInputReader{r: src}

		var envSlice []string
		if hasEnv {
			envSlice = slices.Clone(clonedEnv)
		}
		progReq := host.ProgramRequest{
			Program:    prog,
			Role:       host.RoleFilter,
			Args:       args,
			WorkingDir: opts.WorkingDir,
			Env:        envSlice,
			Stdin:      tracked,
			Origin:     origin,
		}

		res, _, err := host.ExecuteOrSkipProgram(ctx, false, nil, progReq, opts.Auth, opts.Runner)
		if sErr := tracked.sourceErr(); sErr != nil {
			return nil, true, sErr
		}
		if errors.Is(err, host.ErrProgramRefused) {
			return nil, true, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, true, ctxErr
		}
		if err != nil || res.ExitCode != 0 {
			stderrText := strings.TrimSpace(string(res.Stderr))
			switch {
			case err != nil && stderrText != "":
				return nil, true, fmt.Errorf("external filter %q exited %d (%s): %w", cmdTemplate, res.ExitCode, stderrText, err)
			case err != nil:
				return nil, true, fmt.Errorf("external filter %q exited %d: %w", cmdTemplate, res.ExitCode, err)
			case stderrText != "":
				return nil, true, fmt.Errorf("external filter %q exited %d (%s)", cmdTemplate, res.ExitCode, stderrText)
			default:
				return nil, true, fmt.Errorf("external filter %q exited %d", cmdTemplate, res.ExitCode)
			}
		}
		if sErr := tracked.drainToEOF(ctx); sErr != nil {
			return nil, true, sErr
		}
		return io.NopCloser(bytes.NewReader(res.Stdout)), true, nil
	})
}

func authorizeAndStartLongRunning(
	callerCtx context.Context,
	sessionCtx context.Context,
	req host.ProgramRequest,
	auth host.ProgramAuthorizer,
	streamer host.ProgramStreamer,
) (host.RunningProgram, error) {
	if err := callerCtx.Err(); err != nil {
		return nil, err
	}
	if sessionCtx.Err() != nil {
		return nil, errors.New("config/repo: filter driver set is closed")
	}
	if auth == nil {
		return nil, &host.ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	allowed, err := auth.AuthorizeProgram(callerCtx, req)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, &host.ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	if streamer == nil {
		return nil, &host.ProgramRefusedError{
			Program: req.Program,
			Role:    req.Role,
			Args:    slices.Clone(req.Args),
			Origin:  req.Origin,
		}
	}
	running, err := streamer.StartProgram(sessionCtx, req)
	if err != nil {
		return nil, err
	}
	if err := callerCtx.Err(); err != nil {
		_ = running.Close()
		return nil, err
	}
	return running, nil
}

func newProcessClient(
	sessionCtx context.Context,
	cfg FilterDriverConfig,
	opts FilterDriverBuildOptions,
	clonedEnv []string,
	hasEnv bool,
) *managedProcessClient {
	mc := &managedProcessClient{driverName: cfg.Name}
	dialer := filterproto.DialerFunc(func(ctx context.Context) (filterproto.Conn, error) {
		prog, args := host.PrepareShellCommand(opts.ShellPath, cfg.Process)
		var envSlice []string
		if hasEnv {
			envSlice = slices.Clone(clonedEnv)
		}
		progReq := host.ProgramRequest{
			Program:    prog,
			Role:       host.RoleFilter,
			Args:       args,
			WorkingDir: opts.WorkingDir,
			Env:        envSlice,
			Origin:     cfg.Origin,
		}
		running, err := authorizeAndStartLongRunning(ctx, sessionCtx, progReq, opts.Auth, opts.Streamer)
		if err != nil {
			return nil, err
		}
		closeFn := func() error {
			if !mc.graceful.Load() {
				return running.Close()
			}
			_ = running.Stdin().Close()
			_ = running.Stdout().Close()
			waitDone := make(chan struct{})
			go func() {
				defer close(waitDone)
				_, _ = running.Wait()
			}()
			timer := time.NewTimer(gracefulProcessShutdownTimeout)
			defer timer.Stop()
			select {
			case <-waitDone:
				return running.Close()
			case <-timer.C:
				cErr := running.Close()
				<-waitDone
				return cErr
			}
		}
		return filterproto.NewStreamConn(running.Stdout(), running.Stdin(), closeFn), nil
	})

	clientOpts := filterproto.DefaultClientOptions()
	clientOpts.Driver = cfg.Name
	client, err := filterproto.NewClient(dialer, clientOpts)
	if err != nil {
		// DefaultClientOptions with non-nil DialerFunc cannot fail validation.
		panic(fmt.Sprintf("config/repo: unexpected filterproto.NewClient error: %v", err))
	}
	mc.client = client
	return mc
}

type trackedImmediateStream struct {
	rc      io.ReadCloser
	mc      *managedProcessClient
	relOnce sync.Once
}

func (s *trackedImmediateStream) release() {
	s.relOnce.Do(func() {
		s.mc.activeStreams.Add(-1)
	})
}

func (s *trackedImmediateStream) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if err != nil {
		s.release()
	}
	return n, err
}

func (s *trackedImmediateStream) Close() error {
	s.release()
	return s.rc.Close()
}

func buildProcessDriverStream(
	mc *managedProcessClient,
	skipPrograms bool,
	allowDelay bool,
) filter.DriverStream {
	return filter.DriverStreamFunc(func(ctx context.Context, req filter.DriverRequest, src io.Reader) (io.ReadCloser, bool, error) {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		if skipPrograms {
			return io.NopCloser(src), true, nil
		}

		var protoDir filterproto.Direction
		switch req.Direction {
		case worktree.FilterClean:
			protoDir = filterproto.DirectionClean
		case worktree.FilterSmudge:
			protoDir = filterproto.DirectionSmudge
		default:
			return nil, true, fmt.Errorf("config/repo: unsupported filter direction %v", req.Direction)
		}

		tracked := &trackedInputReader{r: src}
		protoReq := filterproto.Request{
			Direction: protoDir,
			Pathname:  req.Path,
			Metadata: filterproto.CheckoutMetadata{
				Ref:     req.CheckoutRef,
				Treeish: req.CheckoutTreeish,
				Blob:    req.CheckoutBlob,
			},
			CanDelay: allowDelay && req.Direction == worktree.FilterSmudge,
		}

		mc.activeStreams.Add(1)
		rc, delayed, err := mc.client.Start(ctx, protoReq, tracked)
		if err != nil {
			mc.activeStreams.Add(-1)
			if sErr := tracked.sourceErr(); sErr != nil {
				return nil, true, sErr
			}
			if errors.Is(err, filterproto.ErrDirectionAbsent) {
				return nil, false, nil
			}
			return nil, true, err
		}
		if delayed {
			mc.activeStreams.Add(-1)
			return rc, true, nil
		}
		return &trackedImmediateStream{rc: rc, mc: mc}, true, nil
	})
}
