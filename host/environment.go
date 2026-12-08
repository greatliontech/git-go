package host

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

// Clock returns the current timestamp for an operation when no explicit
// [time.Time] was supplied.
type Clock = lockfile.Clock

// DefaultClock returns a [Clock] backed by [time.Now].
func DefaultClock() Clock {
	return time.Now
}

// ResolveTimestamp returns explicit when non-zero. Otherwise it invokes clock
// (falling back to time.Unix(0, 0).UTC() only if clock is nil).
func ResolveTimestamp(explicit time.Time, clock Clock) time.Time {
	if !explicit.IsZero() {
		return explicit
	}
	if clock != nil {
		return clock()
	}
	return time.Unix(0, 0).UTC()
}

// EnvironmentOptions configures an immutable [Environment] snapshot.
type EnvironmentOptions struct {
	Env                  map[string]string
	HomeDir              opt.Val[string]
	RealHomeDir          opt.Val[string]
	PrefixDir            opt.Val[string]
	SystemConfigPath     string
	WorkingDir           string
	EffectiveUID         opt.Val[uint32]
	PID                  int
	Hostname             string
	PIDAlive             func(pid int) bool
	Clock                Clock
	FallbackUserName     string
	FallbackEmail        string
	UserHomes            map[string]string
	LookupUserHome       func(username string) (string, bool)
	StatOptional         func(ctx context.Context, path string) (bool, error)
	FileOwnerUID         func(path string) (uint32, bool, error)
	Lstat                func(ctx context.Context, path string) (os.FileInfo, error)
	Readlink             func(ctx context.Context, path string) (string, error)
	EvalSymlinks         func(ctx context.Context, path string) (string, error)
	AddressLookup        AddressLookup
	GOOS                 string
	OpenWindowsNamedPipe func(ctx context.Context, pipePath string) (io.ReadWriteCloser, error)
}

// DefaultEnvironmentOptions returns zero-value hermetic [EnvironmentOptions].
func DefaultEnvironmentOptions() EnvironmentOptions {
	return EnvironmentOptions{}
}

// Environment is an immutable snapshot of host-environment inputs.
type Environment struct {
	env                  map[string]string
	homeDir              string
	hasHomeDir           bool
	realHomeDir          string
	hasRealHomeDir       bool
	explicitRealHome     bool
	prefixDir            string
	hasPrefixDir         bool
	systemConfigPath     string
	workingDir           string
	effectiveUID         uint32
	hasEffectiveUID      bool
	pid                  int
	hostname             string
	pidAlive             func(pid int) bool
	clock                Clock
	fallbackUserName     string
	fallbackEmail        string
	userHomes            map[string]string
	lookupUserHome       func(username string) (string, bool)
	statOptional         func(ctx context.Context, path string) (bool, error)
	fileOwnerUID         func(path string) (uint32, bool, error)
	pathOwnedByUser      func(env Environment, path string) (bool, error)
	lstat                func(ctx context.Context, path string) (os.FileInfo, error)
	readlink             func(ctx context.Context, path string) (string, error)
	evalSymlinks         func(ctx context.Context, path string) (string, error)
	addressLookup        AddressLookup
	goos                 string
	openWindowsNamedPipe func(ctx context.Context, pipePath string) (io.ReadWriteCloser, error)
}

// NewEnvironment constructs an immutable [Environment] snapshot from opts.
// Later mutations to maps in opts do not affect the returned Environment.
func NewEnvironment(opts EnvironmentOptions) Environment {
	envMap := maps.Clone(opts.Env)
	userHomes := maps.Clone(opts.UserHomes)

	homeDir, hasHome := opts.HomeDir.Get()
	if !hasHome && envMap != nil {
		if h, ok := envMap["HOME"]; ok && h != "" {
			homeDir = h
			hasHome = true
		}
	}

	realHome, explicitRealHome := opts.RealHomeDir.Get()
	hasRealHome := explicitRealHome
	if !hasRealHome && hasHome {
		realHome = homeDir
		hasRealHome = true
	}

	prefixDir, hasPrefixDir := opts.PrefixDir.Get()
	euid, hasEUID := opts.EffectiveUID.Get()

	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Unix(0, 0).UTC() }
	}

	return Environment{
		env:                  envMap,
		homeDir:              homeDir,
		hasHomeDir:           hasHome,
		realHomeDir:          realHome,
		hasRealHomeDir:       hasRealHome,
		explicitRealHome:     explicitRealHome,
		prefixDir:            prefixDir,
		hasPrefixDir:         hasPrefixDir,
		systemConfigPath:     opts.SystemConfigPath,
		workingDir:           opts.WorkingDir,
		effectiveUID:         euid,
		hasEffectiveUID:      hasEUID,
		pid:                  opts.PID,
		hostname:             opts.Hostname,
		pidAlive:             opts.PIDAlive,
		clock:                clock,
		fallbackUserName:     opts.FallbackUserName,
		fallbackEmail:        opts.FallbackEmail,
		userHomes:            userHomes,
		lookupUserHome:       opts.LookupUserHome,
		statOptional:         opts.StatOptional,
		fileOwnerUID:         opts.FileOwnerUID,
		lstat:                opts.Lstat,
		readlink:             opts.Readlink,
		evalSymlinks:         opts.EvalSymlinks,
		addressLookup:        opts.AddressLookup,
		goos:                 opts.GOOS,
		openWindowsNamedPipe: opts.OpenWindowsNamedPipe,
	}
}

// SnapshotHostEnvironment captures a snapshot of the current process environment,
// working directory, effective UID, user home directory (and its symlink-resolved
// canonical path), PID, hostname, PID liveness probe, and wall clock. It is never
// called implicitly; callers opt into host snapshots explicitly.
func SnapshotHostEnvironment() Environment {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	wd, _ := os.Getwd()
	home, hasHome := envMap["HOME"]
	if (!hasHome || home == "") && runtime.GOOS == "windows" {
		var matchedKey string
		for k, v := range envMap {
			if strings.EqualFold(k, "HOME") && v != "" && (matchedKey == "" || k < matchedKey) {
				matchedKey = k
				home = v
				hasHome = true
			}
		}
	}
	if !hasHome || home == "" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			home = h
			hasHome = true
		} else {
			home = ""
			hasHome = false
		}
	}
	var realHome string
	var hasRealHome bool
	if hasHome {
		realHome = fsio.CanonicalizeBestEffort(home)
		hasRealHome = true
	}
	var fallbackName, fallbackEmail string
	pid, hostname := PIDLockIdentity()
	if u, err := user.Current(); err == nil && u != nil {
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = strings.TrimSpace(u.Username)
		}
		fallbackName = name
		if u.Username != "" {
			fallbackEmail = u.Username + "@" + hostname
		}
	}
	uid := os.Geteuid()
	var euid uint32
	hasUID := uid >= 0
	if hasUID {
		euid = uint32(uid)
	}
	env := NewEnvironment(EnvironmentOptions{
		Env:              envMap,
		HomeDir:          opt.FromCond(home, hasHome),
		RealHomeDir:      opt.FromCond(realHome, hasRealHome),
		SystemConfigPath: "/etc/gitconfig",
		WorkingDir:       wd,
		EffectiveUID:     opt.FromCond(euid, hasUID),
		PID:              pid,
		Hostname:         hostname,
		PIDAlive:         lockfile.DefaultPIDAlive,
		Clock:            DefaultClock(),
		FallbackUserName: fallbackName,
		FallbackEmail:    fallbackEmail,
		LookupUserHome: func(username string) (string, bool) {
			u, err := user.Lookup(username)
			if err != nil || u == nil || u.HomeDir == "" {
				return "", false
			}
			return u.HomeDir, true
		},
		StatOptional:         hostStatOptional,
		FileOwnerUID:         hostFileOwnerUID,
		Lstat:                hostLstat,
		Readlink:             hostReadlink,
		EvalSymlinks:         hostEvalSymlinks,
		AddressLookup:        DefaultAddressLookup(),
		GOOS:                 runtime.GOOS,
		OpenWindowsNamedPipe: OpenWindowsNamedPipe,
	})
	env.pathOwnedByUser = hostPathOwnedByCurrentUser
	return env
}

func hostStatOptional(ctx context.Context, path string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func hostLstat(ctx context.Context, path string) (os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return os.Lstat(path)
}

func hostReadlink(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return os.Readlink(path)
}

func hostEvalSymlinks(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// LookupEnv looks up an environment variable in e's immutable snapshot.
func (e Environment) LookupEnv(key string) (string, bool) {
	if e.env == nil {
		return "", false
	}
	v, ok := e.env[key]
	return v, ok
}

// Getenv returns the value of key in e's snapshot, or "" if unset.
func (e Environment) Getenv(key string) string {
	v, _ := e.LookupEnv(key)
	return v
}

// Environ returns a sorted copy of e's environment snapshot formatted as
// "KEY=VALUE" entries. An initialized empty [Environment] returns a non-nil
// empty slice so subprocesses handed the returned slice never fall back to the
// parent process's live [os.Environ].
func (e Environment) Environ() []string {
	if len(e.env) == 0 {
		return []string{}
	}
	keys := make([]string, 0, len(e.env))
	for k := range e.env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+e.env[k])
	}
	return out
}

// HomeDir returns the effective home directory and whether one is configured.
func (e Environment) HomeDir() (string, bool) {
	return e.homeDir, e.hasHomeDir
}

// RealHomeDir returns the real user home directory and whether one is configured.
func (e Environment) RealHomeDir() (string, bool) {
	return e.realHomeDir, e.hasRealHomeDir
}

// HasExplicitRealHomeDir reports whether RealHomeDir was explicitly supplied on
// EnvironmentOptions (rather than defaulted verbatim from HomeDir).
func (e Environment) HasExplicitRealHomeDir() bool {
	return e.explicitRealHome
}

// HasSymlinkCallbacks reports whether custom symlink resolution callbacks were
// supplied on e.
func (e Environment) HasSymlinkCallbacks() bool {
	return e.evalSymlinks != nil || (e.lstat != nil && e.readlink != nil)
}

// CanonicalizePath canonicalizes path using e's configured symlink callbacks
// and working directory (or cleans absolute/slash-rooted paths when no symlink
// callbacks were supplied).
func (e Environment) CanonicalizePath(ctx context.Context, path string, allowMissingLeaf bool) (string, bool, error) {
	if ctx == nil {
		panic("host: nil context.Context in Environment.CanonicalizePath is misuse")
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	return canonicalizeExistingOrCleanPath(ctx, e, path, allowMissingLeaf)
}

// PrefixDir returns the Git installation prefix directory and whether one is configured.
func (e Environment) PrefixDir() (string, bool) {
	if !e.hasPrefixDir {
		return "", false
	}
	return e.prefixDir, true
}

// SystemConfigPath returns the fallback system configuration file path recorded in e.
func (e Environment) SystemConfigPath() string {
	return e.systemConfigPath
}

// WorkingDir returns the snapshot's working directory.
func (e Environment) WorkingDir() string {
	return e.workingDir
}

// GOOS returns the target operating system recorded in e (or `""` when unset on
// an isolated [Environment]).
func (e Environment) GOOS() string {
	return e.goos
}

// OpenWindowsNamedPipe opens pipePath via e's configured Windows named-pipe
// opener, refusing to touch live OS pipes when unset.
func (e Environment) OpenWindowsNamedPipe(ctx context.Context, pipePath string) (io.ReadWriteCloser, error) {
	if ctx == nil {
		panic("host: nil context.Context in Environment.OpenWindowsNamedPipe is misuse")
	}
	normPath, err := validateWindowsPipePath(pipePath)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.openWindowsNamedPipe == nil {
		return nil, &os.PathError{Op: "open", Path: normPath, Err: os.ErrNotExist}
	}
	return e.openWindowsNamedPipe(ctx, normPath)
}

// EffectiveUID returns the effective user ID and whether one is known.
func (e Environment) EffectiveUID() (uint32, bool) {
	return e.effectiveUID, e.hasEffectiveUID
}

// SudoUID returns the numeric SUDO_UID when EffectiveUID is 0 (root) and SUDO_UID
// is a valid non-negative 32-bit unsigned integer.
func (e Environment) SudoUID() (uint32, bool) {
	if !e.hasEffectiveUID || e.effectiveUID != 0 {
		return 0, false
	}
	raw, ok := e.LookupEnv("SUDO_UID")
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

// PID returns the process ID recorded in e.
func (e Environment) PID() int { return e.pid }

// Hostname returns the hostname recorded in e.
func (e Environment) Hostname() string { return e.hostname }

// AddressLookup returns the optional [AddressLookup] configured on e.
func (e Environment) AddressLookup() AddressLookup { return e.addressLookup }

// Clock returns e's [Clock] callback.
func (e Environment) Clock() Clock {
	if e.clock != nil {
		return e.clock
	}
	return func() time.Time { return time.Unix(0, 0).UTC() }
}

// ObjectClock adapts e's [Clock] into an [object.Clock] with nanosecond step.
func (e Environment) ObjectClock() object.Clock {
	return object.ClockFunc(e.Clock())
}

// Now returns the current time from e's [Clock].
func (e Environment) Now() time.Time {
	return e.Clock()()
}

// FallbackIdentity returns the fallback user name and email in e.
func (e Environment) FallbackIdentity() (name, email string) {
	return e.fallbackUserName, e.fallbackEmail
}

// LookupUserHome resolves ~username against e's configured user-home map or callback.
func (e Environment) LookupUserHome(username string) (string, bool) {
	if e.userHomes != nil {
		if h, ok := e.userHomes[username]; ok && h != "" {
			return h, true
		}
	}
	if e.lookupUserHome != nil {
		return e.lookupUserHome(username)
	}
	return "", false
}

// StatOptional checks whether an optional config path exists using e's StatOptional callback.
func (e Environment) StatOptional(ctx context.Context, path string) (bool, error) {
	if ctx == nil {
		panic("host: nil context.Context in Environment.StatOptional is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if e.statOptional != nil {
		return e.statOptional(ctx, path)
	}
	return false, nil
}

// PathContext returns a [config.PathContext] wired to e's home, user-home, prefix,
// and optional-file stat callbacks.
func (e Environment) PathContext() config.PathContext {
	var userHomeFn func(string) (string, bool)
	if e.userHomes != nil || e.lookupUserHome != nil {
		userHomeFn = e.LookupUserHome
	}
	var pathExistsFn func(context.Context, string) (bool, error)
	if e.statOptional != nil {
		pathExistsFn = func(ctx context.Context, p string) (bool, error) {
			return e.statOptional(ctx, p)
		}
	}
	return config.PathContext{
		Home:       opt.FromCond(e.homeDir, e.hasHomeDir),
		Prefix:     opt.FromCond(e.prefixDir, e.hasPrefixDir),
		UserHome:   userHomeFn,
		PathExists: pathExistsFn,
	}
}

// PIDLockOptions returns [lockfile.PIDLockOptions] derived solely from e's
// recorded process identity, hostname, optional PID liveness callback, and
// clock without probing ambient host state.
func (e Environment) PIDLockOptions() lockfile.PIDLockOptions {
	if e.pid <= 0 {
		return lockfile.PIDLockOptions{}
	}
	return lockfile.PIDLockOptions{
		PID:                e.pid,
		Hostname:           cmp.Or(strings.TrimSpace(e.hostname), "localhost"),
		BreakStaleLocalPID: e.pidAlive != nil,
		IsProcessAlive:     e.pidAlive,
		Now:                e.Clock(),
	}
}
