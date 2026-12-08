package host_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEnvironmentSnapshotImmutabilityAndAccessors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-nothing-ambient",
		"REQ-host-no-default",
		"REQ-host-immutable",
		"REQ-host-no-import-state",
		"REQ-host-clock",
	)

	// 1. Zero value and empty NewEnvironment consult nothing ambient.
	for name, hermetic := range map[string]host.Environment{
		"zero":  {},
		"empty": host.NewEnvironment(host.EnvironmentOptions{}),
	} {
		if v, ok := hermetic.LookupEnv("HOME"); ok || v != "" {
			t.Fatalf("%s LookupEnv(HOME) = (%q, %v), want (\"\", false)", name, v, ok)
		}
		if got := hermetic.Getenv("PATH"); got != "" {
			t.Fatalf("%s Getenv(PATH) = %q, want empty", name, got)
		}
		if h, ok := hermetic.HomeDir(); ok || h != "" {
			t.Fatalf("%s HomeDir() = (%q, %v), want (\"\", false)", name, h, ok)
		}
		if rh, ok := hermetic.RealHomeDir(); ok || rh != "" {
			t.Fatalf("%s RealHomeDir() = (%q, %v), want (\"\", false)", name, rh, ok)
		}
		if p, ok := hermetic.PrefixDir(); ok || p != "" {
			t.Fatalf("%s PrefixDir() = (%q, %v), want (\"\", false)", name, p, ok)
		}
		if sys := hermetic.SystemConfigPath(); sys != "" {
			t.Fatalf("%s SystemConfigPath() = %q, want empty", name, sys)
		}
		if uid, ok := hermetic.EffectiveUID(); ok || uid != 0 {
			t.Fatalf("%s EffectiveUID() = (%d, %v), want (0, false)", name, uid, ok)
		}
		if suid, ok := hermetic.SudoUID(); ok || suid != 0 {
			t.Fatalf("%s SudoUID() = (%d, %v), want (0, false)", name, suid, ok)
		}
		if hermetic.PID() != 0 || hermetic.Hostname() != "" || hermetic.WorkingDir() != "" {
			t.Fatalf("%s unexpected PID=%d Hostname=%q WorkingDir=%q", name, hermetic.PID(), hermetic.Hostname(), hermetic.WorkingDir())
		}
		if fn, fe := hermetic.FallbackIdentity(); fn != "" || fe != "" {
			t.Fatalf("%s FallbackIdentity() = (%q, %q), want empty", name, fn, fe)
		}
		if uh, ok := hermetic.LookupUserHome("root"); ok || uh != "" {
			t.Fatalf("%s LookupUserHome(root) = (%q, %v), want (\"\", false)", name, uh, ok)
		}
		if !hermetic.Now().Equal(time.Unix(0, 0).UTC()) {
			t.Fatalf("%s Now() = %v, want epoch", name, hermetic.Now())
		}
		pidOpts := hermetic.PIDLockOptions()
		if !isZeroPIDLockOptions(pidOpts) {
			t.Fatalf("%s PIDLockOptions() = %+v, want zero value", name, pidOpts)
		}
	}

	// 2. Populated NewEnvironment clones maps and honours explicit flags.
	envMap := map[string]string{
		"HOME":     "/home/alice",
		"SUDO_UID": "1000",
	}
	userHomes := map[string]string{
		"bob": "/home/bob",
	}
	fixedTime := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

	snap := host.NewEnvironment(host.EnvironmentOptions{
		Env:              envMap,
		PrefixDir:        opt.Of("/opt/git"),
		SystemConfigPath: "/custom/etc/gitconfig",
		WorkingDir:       "/work/repo",
		EffectiveUID:     opt.Of[uint32](0),
		PID:              4242,
		Hostname:         "builder.local",
		Clock:            func() time.Time { return fixedTime },
		FallbackUserName: "Alice",
		FallbackEmail:    "alice@builder.local",
		UserHomes:        userHomes,
		LookupUserHome: func(u string) (string, bool) {
			if u == "carol" {
				return "/home/carol", true
			}
			return "", false
		},
		StatOptional: func(_ context.Context, p string) (bool, error) {
			return p == "/home/alice/present.cfg", nil
		},
	})

	// Mutating caller maps after construction must not affect snap (REQ-host-immutable).
	envMap["HOME"] = "/mutated"
	envMap["NEW_VAR"] = "1"
	userHomes["bob"] = "/mutated"

	if h, ok := snap.HomeDir(); !ok || h != "/home/alice" {
		t.Fatalf("HomeDir() = (%q, %v), want (/home/alice, true)", h, ok)
	}
	if rh, ok := snap.RealHomeDir(); !ok || rh != "/home/alice" {
		t.Fatalf("RealHomeDir() = (%q, %v), want (/home/alice, true)", rh, ok)
	}
	if p, ok := snap.PrefixDir(); !ok || p != "/opt/git" {
		t.Fatalf("PrefixDir() = (%q, %v), want (/opt/git, true)", p, ok)
	}
	if snap.SystemConfigPath() != "/custom/etc/gitconfig" {
		t.Fatalf("SystemConfigPath() = %q, want /custom/etc/gitconfig", snap.SystemConfigPath())
	}
	if _, ok := snap.LookupEnv("NEW_VAR"); ok {
		t.Fatal("LookupEnv observed post-construction map mutation")
	}
	if snap.Getenv("HOME") != "/home/alice" {
		t.Fatalf("Getenv(HOME) = %q, want /home/alice", snap.Getenv("HOME"))
	}
	if bh, ok := snap.LookupUserHome("bob"); !ok || bh != "/home/bob" {
		t.Fatalf("LookupUserHome(bob) = (%q, %v), want (/home/bob, true)", bh, ok)
	}
	if ch, ok := snap.LookupUserHome("carol"); !ok || ch != "/home/carol" {
		t.Fatalf("LookupUserHome(carol) = (%q, %v), want (/home/carol, true)", ch, ok)
	}
	if sudoUID, ok := snap.SudoUID(); !ok || sudoUID != 1000 {
		t.Fatalf("SudoUID() = (%d, %v), want (1000, true)", sudoUID, ok)
	}
	if fn, fe := snap.FallbackIdentity(); fn != "Alice" || fe != "alice@builder.local" {
		t.Fatalf("FallbackIdentity() = (%q, %q)", fn, fe)
	}
	if snap.PID() != 4242 || snap.Hostname() != "builder.local" || snap.WorkingDir() != "/work/repo" {
		t.Fatalf("unexpected PID/Hostname/WorkingDir: %d %q %q", snap.PID(), snap.Hostname(), snap.WorkingDir())
	}
	if !snap.Now().Equal(fixedTime) {
		t.Fatalf("snap.Now() = %v, want %v", snap.Now(), fixedTime)
	}

	// Verify SudoUID requires EffectiveUID == 0 and valid uint32 SUDO_UID.
	nonRoot := host.NewEnvironment(host.EnvironmentOptions{
		Env:          map[string]string{"SUDO_UID": "1000"},
		EffectiveUID: opt.Of[uint32](1000),
	})
	if _, ok := nonRoot.SudoUID(); ok {
		t.Fatal("non-root SudoUID() = true, want false")
	}
	badSudo := host.NewEnvironment(host.EnvironmentOptions{
		Env:          map[string]string{"SUDO_UID": "not-an-int"},
		EffectiveUID: opt.Of[uint32](0),
	})
	if _, ok := badSudo.SudoUID(); ok {
		t.Fatal("invalid SUDO_UID returned true, want false")
	}

	// Verify unset PrefixDir and HomeDir report absent in both accessors and PathContext.
	unsetDirs := host.NewEnvironment(host.DefaultEnvironmentOptions())
	if h, ok := unsetDirs.HomeDir(); ok || h != "" {
		t.Fatalf("unsetDirs.HomeDir() = (%q, %v), want (\"\", false)", h, ok)
	}
	if p, ok := unsetDirs.PrefixDir(); ok || p != "" {
		t.Fatalf("unsetDirs.PrefixDir() = (%q, %v), want (\"\", false)", p, ok)
	}
	ctx := context.Background()
	ePrefix := config.Entry{Key: config.MustNewKey("core", "", "p"), Value: "%(prefix)/etc/gitconfig"}
	if _, _, err := ePrefix.Path(ctx, unsetDirs.PathContext()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Path(%%(prefix)/...) with unset PrefixDir err = %v, want ErrInvalidConfig", err)
	}

	// 3. Verify DefaultClock, ResolveTimestamp, and ObjectClock (REQ-host-clock).
	if host.DefaultClock()().IsZero() {
		t.Fatal("DefaultClock() returned zero time")
	}
	explicitTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := host.ResolveTimestamp(explicitTime, snap.Clock()); !got.Equal(explicitTime) {
		t.Fatalf("ResolveTimestamp(explicit) = %v, want %v", got, explicitTime)
	}
	if got := host.ResolveTimestamp(time.Time{}, snap.Clock()); !got.Equal(fixedTime) {
		t.Fatalf("ResolveTimestamp(zero, clock) = %v, want %v", got, fixedTime)
	}
	if got := host.ResolveTimestamp(time.Time{}, nil); !got.Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("ResolveTimestamp(zero, nil) = %v, want epoch", got)
	}
	if !snap.ObjectClock().Now().Equal(fixedTime) || snap.ObjectClock().Step() != time.Nanosecond {
		t.Fatalf("snap.ObjectClock() = (Now=%v, Step=%v), want (%v, 1ns)", snap.ObjectClock().Now(), snap.ObjectClock().Step(), fixedTime)
	}

	// 4. Verify PathContext expands ~/, ~bob/, %(prefix)/, and :(optional), and forwards caller ctx.
	pctx := snap.PathContext()
	eHome := config.Entry{Key: config.MustNewKey("core", "", "p"), Value: "~/sub/file"}
	if got, ok, err := eHome.Path(ctx, pctx); err != nil || !ok || got != "/home/alice/sub/file" {
		t.Fatalf("Path(~/sub/file) = (%q, %v, %v)", got, ok, err)
	}
	eBob := config.Entry{Key: config.MustNewKey("core", "", "p"), Value: "~bob/file"}
	if got, ok, err := eBob.Path(ctx, pctx); err != nil || !ok || got != "/home/bob/file" {
		t.Fatalf("Path(~bob/file) = (%q, %v, %v)", got, ok, err)
	}
	if got, ok, err := ePrefix.Path(ctx, pctx); err != nil || !ok || got != "/opt/git/etc/gitconfig" {
		t.Fatalf("Path(%%(prefix)/etc/gitconfig) = (%q, %v, %v)", got, ok, err)
	}
	eOptPresent := config.Entry{Key: config.MustNewKey("core", "", "p"), Value: ":(optional)~/present.cfg"}
	if got, ok, err := eOptPresent.Path(ctx, pctx); err != nil || !ok || got != "/home/alice/present.cfg" {
		t.Fatalf("Path(:(optional)~/present.cfg) = (%q, %v, %v)", got, ok, err)
	}
	eOptAbsent := config.Entry{Key: config.MustNewKey("core", "", "p"), Value: ":(optional)~/absent.cfg"}
	if got, ok, err := eOptAbsent.Path(ctx, pctx); err != nil || ok || got != "" {
		t.Fatalf("Path(:(optional)~/absent.cfg) = (%q, %v, %v)", got, ok, err)
	}

	type ctxMarkerKey struct{}
	sawCtxMarker := false
	envCtxProbe := host.NewEnvironment(host.EnvironmentOptions{
		HomeDir: opt.Of("/home/alice"),
		StatOptional: func(callCtx context.Context, _ string) (bool, error) {
			sawCtxMarker, _ = callCtx.Value(ctxMarkerKey{}).(bool)
			return true, nil
		},
	})
	markedCtx := context.WithValue(ctx, ctxMarkerKey{}, true)
	if _, ok, err := eOptPresent.Path(markedCtx, envCtxProbe.PathContext()); err != nil || !ok || !sawCtxMarker {
		t.Fatalf("PathContext.PathExists did not forward caller ctx: ok=%v err=%v saw=%v", ok, err, sawCtxMarker)
	}
}

func TestEnvironmentPIDLockOptionsAndSnapshotHostEnvironment(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-nothing-ambient",
		"REQ-host-no-default",
		"REQ-host-immutable",
		"REQ-host-clock",
	)

	fixedTime := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)

	// 1. Non-positive PID returns zero lockfile.PIDLockOptions without probing host state.
	for _, nonPosPID := range []int{0, -1, -99} {
		e := host.NewEnvironment(host.EnvironmentOptions{
			PID:      nonPosPID,
			Hostname: "synthetic.local",
			PIDAlive: func(int) bool { t.Fatal("PIDAlive must not be called"); return false },
			Clock:    func() time.Time { return fixedTime },
		})
		if got := e.PIDLockOptions(); !isZeroPIDLockOptions(got) {
			t.Fatalf("PID=%d PIDLockOptions() = %+v, want zero", nonPosPID, got)
		}
	}

	// 2. Synthetic positive PID with nil PIDAlive never falls back to lockfile.DefaultPIDAlive.
	synthNoProbe := host.NewEnvironment(host.EnvironmentOptions{
		PID:      4242,
		Hostname: "   ",
		Clock:    func() time.Time { return fixedTime },
	})
	optsNoProbe := synthNoProbe.PIDLockOptions()
	if optsNoProbe.PID != 4242 ||
		optsNoProbe.Hostname != "localhost" ||
		optsNoProbe.BreakStaleLocalPID ||
		optsNoProbe.IsProcessAlive != nil ||
		optsNoProbe.Now == nil ||
		!optsNoProbe.Now().Equal(fixedTime) {
		t.Fatalf("synthNoProbe.PIDLockOptions() = %+v", optsNoProbe)
	}
	if err := lockfile.ValidatePIDLockOptions(true, optsNoProbe); err != nil {
		t.Fatalf("ValidatePIDLockOptions(synthNoProbe): %v", err)
	}

	// 3. Synthetic positive PID with explicit PIDAlive wires BreakStaleLocalPID and custom probe.
	probedPID := 0
	synthWithProbe := host.NewEnvironment(host.EnvironmentOptions{
		PID:      777,
		Hostname: "  worker-node  ",
		PIDAlive: func(pid int) bool {
			probedPID = pid
			return pid == 777
		},
		Clock: func() time.Time { return fixedTime },
	})
	optsWithProbe := synthWithProbe.PIDLockOptions()
	if optsWithProbe.PID != 777 ||
		optsWithProbe.Hostname != "worker-node" ||
		!optsWithProbe.BreakStaleLocalPID ||
		optsWithProbe.IsProcessAlive == nil {
		t.Fatalf("synthWithProbe.PIDLockOptions() = %+v", optsWithProbe)
	}
	if err := lockfile.ValidatePIDLockOptions(true, optsWithProbe); err != nil {
		t.Fatalf("ValidatePIDLockOptions(synthWithProbe): %v", err)
	}
	if !optsWithProbe.IsProcessAlive(777) || probedPID != 777 {
		t.Fatalf("custom IsProcessAlive did not run as expected (probedPID=%d)", probedPID)
	}

	// 4. SnapshotHostEnvironment captures live host facts explicitly.
	hostEnv := host.SnapshotHostEnvironment()
	if hostEnv.PID() != os.Getpid() || hostEnv.Hostname() == "" {
		t.Fatalf("SnapshotHostEnvironment PID=%d (want %d) Hostname=%q", hostEnv.PID(), os.Getpid(), hostEnv.Hostname())
	}
	if p, ok := hostEnv.PrefixDir(); ok || p != "" {
		t.Fatalf("SnapshotHostEnvironment PrefixDir() = (%q, %v), want (\"\", false)", p, ok)
	}
	if hostEnv.SystemConfigPath() != "/etc/gitconfig" {
		t.Fatalf("SnapshotHostEnvironment SystemConfigPath() = %q, want /etc/gitconfig", hostEnv.SystemConfigPath())
	}

	hostPIDOpts := hostEnv.PIDLockOptions()
	if hostPIDOpts.PID != os.Getpid() ||
		hostPIDOpts.Hostname == "" ||
		!hostPIDOpts.BreakStaleLocalPID ||
		hostPIDOpts.IsProcessAlive == nil {
		t.Fatalf("hostEnv.PIDLockOptions() = %+v", hostPIDOpts)
	}
	if !hostPIDOpts.IsProcessAlive(os.Getpid()) || hostPIDOpts.IsProcessAlive(-1) {
		t.Fatal("SnapshotHostEnvironment PIDAlive probe misbehaved on self / negative PID")
	}
	pidLockPath := filepath.Join(t.TempDir(), "gc.pid")
	pl, err := lockfile.AcquirePIDLock(context.Background(), pidLockPath, hostPIDOpts)
	if err != nil {
		t.Fatalf("AcquirePIDLock with hostEnv.PIDLockOptions(): %v", err)
	}
	if err := pl.Release(); err != nil {
		t.Fatalf("PIDLock.Release: %v", err)
	}

	if exists, err := hostEnv.StatOptional(context.Background(), "/nonexistent-git-go-test-path"); err != nil || exists {
		t.Fatalf("StatOptional nonexistent = (%v, %v)", exists, err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hostEnv.StatOptional(cancelCtx, "/tmp"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StatOptional cancelled err = %v, want context.Canceled", err)
	}
}

func TestEnvironmentSnapshotImmutabilityProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-immutable",
		"REQ-host-nothing-ambient",
	)

	rapid.Check(t, func(rt *rapid.T) {
		origEnv := rapid.MapOf(
			rapid.StringMatching(`[A-Z_][A-Z0-9_]{0,12}`),
			rapid.StringOf(rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz0123456789/.-_"))),
		).Draw(rt, "origEnv")
		origHomes := rapid.MapOf(
			rapid.StringMatching(`[a-z][a-z0-9]{0,8}`),
			rapid.StringMatching(`/[a-z0-9/]{1,16}`),
		).Draw(rt, "origHomes")
		pid := rapid.IntRange(-5, 10000).Draw(rt, "pid")
		hostname := rapid.StringMatching(`[a-z0-9.-]{0,12}`).Draw(rt, "hostname")

		callerEnv := make(map[string]string, len(origEnv))
		for k, v := range origEnv {
			callerEnv[k] = v
		}
		callerHomes := make(map[string]string, len(origHomes))
		for k, v := range origHomes {
			callerHomes[k] = v
		}

		snap := host.NewEnvironment(host.EnvironmentOptions{
			Env:       callerEnv,
			UserHomes: callerHomes,
			PID:       pid,
			Hostname:  hostname,
		})

		// Mutate caller maps after construction.
		for k := range callerEnv {
			callerEnv[k] = "mutated-after-construction"
		}
		callerEnv["__ADDED_AFTER__"] = "added"
		for k := range callerHomes {
			callerHomes[k] = "/mutated"
		}
		callerHomes["__added_user__"] = "/added"

		for k, want := range origEnv {
			if got, ok := snap.LookupEnv(k); !ok || got != want {
				rt.Fatalf("LookupEnv(%q) = (%q, %v), want (%q, true)", k, got, ok, want)
			}
		}
		if _, ok := snap.LookupEnv("__ADDED_AFTER__"); ok {
			rt.Fatal("LookupEnv observed key added after construction")
		}
		for u, want := range origHomes {
			if got, ok := snap.LookupUserHome(u); !ok || got != want {
				rt.Fatalf("LookupUserHome(%q) = (%q, %v), want (%q, true)", u, got, ok, want)
			}
		}
		if _, ok := snap.LookupUserHome("__added_user__"); ok {
			rt.Fatal("LookupUserHome observed user added after construction")
		}

		pidOpts := snap.PIDLockOptions()
		if pid <= 0 {
			if !isZeroPIDLockOptions(pidOpts) {
				rt.Fatalf("pid=%d expected zero PIDLockOptions, got %+v", pid, pidOpts)
			}
		} else {
			if pidOpts.PID != pid || pidOpts.IsProcessAlive != nil || pidOpts.BreakStaleLocalPID {
				rt.Fatalf("pid=%d unexpected PIDLockOptions %+v", pid, pidOpts)
			}
			if err := lockfile.ValidatePIDLockOptions(true, pidOpts); err != nil {
				rt.Fatalf("pid=%d ValidatePIDLockOptions failed: %v", pid, err)
			}
		}
	})
}

func isZeroPIDLockOptions(opts lockfile.PIDLockOptions) bool {
	return opts.WaitBound == 0 &&
		opts.Perm == (fsio.SharedPerm{}) &&
		!opts.CreateParents &&
		!opts.BreakStaleLocalPID &&
		opts.StaleAfter == 0 &&
		opts.PID == 0 &&
		opts.CompanionPID == 0 &&
		opts.Hostname == "" &&
		opts.IsProcessAlive == nil &&
		opts.Now == nil
}

func TestSnapshotHostEnvironmentRealHomeSymlinkResolution(t *testing.T) {
	stipulate.Covers(t, "REQ-host-like-git-variables")

	root := t.TempDir()
	realHome := filepath.Join(root, "real-home")
	if err := os.MkdirAll(realHome, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	linkHome := filepath.Join(root, "link-home")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	t.Setenv("HOME", linkHome)

	snap := host.SnapshotHostEnvironment()
	gotHome, okHome := snap.HomeDir()
	if !okHome || gotHome != linkHome {
		t.Fatalf("SnapshotHostEnvironment HomeDir() = (%q, %v), want (%q, true)", gotHome, okHome, linkHome)
	}
	wantRealHome := fsio.CanonicalizeBestEffort(linkHome)
	gotRealHome, okReal := snap.RealHomeDir()
	if !okReal || gotRealHome != wantRealHome {
		t.Fatalf("SnapshotHostEnvironment RealHomeDir() = (%q, %v), want (%q, true)", gotRealHome, okReal, wantRealHome)
	}
	if !snap.HasExplicitRealHomeDir() || !snap.HasSymlinkCallbacks() {
		t.Fatalf("expected HasExplicitRealHomeDir and HasSymlinkCallbacks on SnapshotHostEnvironment")
	}
	canon, ok, err := snap.CanonicalizePath(context.Background(), linkHome, true)
	if err != nil || !ok || canon != filepath.ToSlash(wantRealHome) {
		t.Fatalf("CanonicalizePath(%q) = (%q, %v, %v), want (%q, true, nil)", linkHome, canon, ok, err, filepath.ToSlash(wantRealHome))
	}

	// When HOME is empty (so os.UserHomeDir fails on Unix), RealHomeDir must not
	// leak /etc/passwd's pw_dir when HasHomeDir is false.
	t.Setenv("HOME", "")
	emptyHomeSnap := host.SnapshotHostEnvironment()
	if _, hasHome := emptyHomeSnap.HomeDir(); !hasHome {
		if rh, hasReal := emptyHomeSnap.RealHomeDir(); hasReal || rh != "" {
			t.Fatalf("SnapshotHostEnvironment with empty HOME set RealHomeDir=(%q, %v), want (\"\", false)", rh, hasReal)
		}
	}
}

func TestEnvironmentGOOSAndWindowsNamedPipeHermeticity(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-nothing-ambient",
		"REQ-host-no-default",
	)

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Zero and empty NewEnvironment never leak runtime.GOOS or touch OS named pipes.
	for name, e := range map[string]host.Environment{
		"zero":  {},
		"empty": host.NewEnvironment(host.EnvironmentOptions{}),
	} {
		if got := e.GOOS(); got != "" {
			t.Fatalf("%s GOOS() = %q, want empty on isolated Environment", name, got)
		}
		if _, err := e.OpenWindowsNamedPipe(cancelledCtx, `C:\not\a\pipe`); err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("%s OpenWindowsNamedPipe(invalid, cancelled) = %v, want validation error ahead of context.Canceled", name, err)
		}
		if _, err := e.OpenWindowsNamedPipe(ctx, `\\.\pipe\openssh-ssh-agent`); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s OpenWindowsNamedPipe(unset opener) = %v, want fs.ErrNotExist without probing OS", name, err)
		}
	}

	var gotNormPath string
	custom := host.NewEnvironment(host.EnvironmentOptions{
		GOOS: "windows",
		OpenWindowsNamedPipe: func(_ context.Context, p string) (io.ReadWriteCloser, error) {
			gotNormPath = p
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})
	if custom.GOOS() != "windows" {
		t.Fatalf("custom.GOOS() = %q, want windows", custom.GOOS())
	}
	rwc, err := custom.OpenWindowsNamedPipe(ctx, `//./pipe/Sub/Agent`)
	if err != nil {
		t.Fatalf("custom.OpenWindowsNamedPipe: %v", err)
	}
	_ = rwc.Close()
	if gotNormPath != `\\.\pipe\Sub\Agent` {
		t.Fatalf("normalized pipe path = %q, want %q", gotNormPath, `\\.\pipe\Sub\Agent`)
	}

	snap := host.SnapshotHostEnvironment()
	if snap.GOOS() != runtime.GOOS {
		t.Fatalf("SnapshotHostEnvironment().GOOS() = %q, want %q", snap.GOOS(), runtime.GOOS)
	}
}

func TestEnvironmentEnvironSnapshotAndIsolation(t *testing.T) {
	t.Setenv("GITGO_AMBIENT_SENTINEL", "leak")

	for name, hermetic := range map[string]host.Environment{
		"zero":  {},
		"empty": host.NewEnvironment(host.EnvironmentOptions{}),
	} {
		got := hermetic.Environ()
		if got == nil || len(got) != 0 {
			t.Fatalf("%s Environ() = %#v, want non-nil empty slice", name, got)
		}
	}

	populated := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"Z_KEY": "z",
			"A_KEY": "a",
		},
	})
	got := populated.Environ()
	want := []string{"A_KEY=a", "Z_KEY=z"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("populated Environ() = %#v, want %#v", got, want)
	}
	got[0] = "MUTATED=1"
	if again := populated.Environ(); again[0] != "A_KEY=a" {
		t.Fatalf("Environ() aliased internal map: %#v", again)
	}
}
