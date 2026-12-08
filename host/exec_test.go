package host

import (
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/quote"
	"pgregory.net/rapid"
)

type stubExecFileInfo struct {
	name  string
	mode  fs.FileMode
	isDir bool
}

func (fi stubExecFileInfo) Name() string       { return fi.name }
func (fi stubExecFileInfo) Size() int64        { return 128 }
func (fi stubExecFileInfo) Mode() fs.FileMode  { return fi.mode }
func (fi stubExecFileInfo) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (fi stubExecFileInfo) IsDir() bool        { return fi.isDir }
func (fi stubExecFileInfo) Sys() any           { return nil }

func newFakeStatMap(entries map[string]stubExecFileInfo) func(string) (os.FileInfo, error) {
	norm := make(map[string]stubExecFileInfo, len(entries))
	for k, v := range entries {
		norm[k] = v
	}
	return func(p string) (os.FileInfo, error) {
		if fi, ok := norm[p]; ok {
			return fi, nil
		}
		return nil, fs.ErrNotExist
	}
}

func TestResolveExecTargetWindowsAndUnixRules(t *testing.T) {
	t.Parallel()

	// Empty Program fails with ErrNotFound on every OS.
	for _, goos := range []string{"linux", "windows"} {
		if _, _, _, err := resolveExecTarget(goos, ProgramRequest{}, nil, nil); !isExecNotFound(err) {
			t.Fatalf("resolveExecTarget(%s, empty) = %v, want ErrNotFound", goos, err)
		}
	}

	// 1. Windows files have mode 0o666/0o444 (zero 0o111 bits), case-insensitive Path=/PATHEXT=
	//    with last-entry-wins semantics, quoted semicolon PATH entries, and empty-segment skip.
	winStat := newFakeStatMap(map[string]stubExecFileInfo{
		`C:\stale\tool.exe`:                 {name: "tool.exe", mode: 0o666},
		`C:\dir-shadow\tool.exe`:            {name: "tool.exe", mode: fs.ModeDir | 0o777, isDir: true},
		`C:\semi;dir\tool.cmd`:              {name: "tool.cmd", mode: 0o444},
		`C:\work\tool.exe`:                  {name: "tool.exe", mode: 0o666},
		`C:\work\local-bin\reltool.bat`:     {name: "reltool.bat", mode: 0o666},
		`D:\repo\sub\drvrel.exe`:            {name: "drvrel.exe", mode: 0o666},
		`C:\custom\weird.bat.exe`:           {name: "weird.bat.exe", mode: 0o666},
		`C:\custom\script.ps1`:              {name: "script.ps1", mode: 0o666},
		`C:\custom\exact-noext`:             {name: "exact-noext", mode: 0o666},
		`\\fileserver\tools\unc-helper.exe`: {name: "unc-helper.exe", mode: 0o666},
		`.\tool.exe`:                        {name: "tool.exe", mode: 0o666},
	})

	ambientCalled := false
	forbidAmbient := func(string) string {
		ambientCalled = true
		return `C:\stale`
	}

	// Case-insensitive Path override: `path=` overrides earlier `PATH=`, directory shadow is skipped,
	// quoted `;` directory is preserved intact, and empty `;` segment does NOT match C:\work\tool.exe!
	execPath, argv0, args, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "tool",
			Args:       []string{"--get"},
			WorkingDir: `C:\work`,
			Env: []string{
				`PATH=C:\stale`,
				`Path=;C:\dir-shadow;"C:\semi;dir"`,
			},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || ambientCalled {
		t.Fatalf("windows Path resolution = (%q, ambient=%v, err=%v)", execPath, ambientCalled, err)
	}
	if execPath != `C:\semi;dir\tool.cmd` || argv0 != "tool" || !slices.Equal(args, []string{"--get"}) {
		t.Fatalf("windows Path resolution got (%q, %q, %v)", execPath, argv0, args)
	}

	// Bare Program with req.Env == nil && req.WorkingDir == "" resolves directly through
	// lookupOnPathForOS without falling into CWD .\tool.exe ErrDot traps!
	nilEnvExec, nilEnvArgv0, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{Program: "tool"},
		func(k string) string {
			if strings.EqualFold(k, "PATH") {
				return `"C:\semi;dir"`
			}
			return ""
		},
		winStat,
	)
	if err != nil || nilEnvExec != `C:\semi;dir\tool.cmd` || nilEnvArgv0 != "tool" {
		t.Fatalf("windows nil-env bare resolution = (%q, %q, %v), want (C:\\semi;dir\\tool.cmd, tool, nil)", nilEnvExec, nilEnvArgv0, err)
	}

	// Linux requires 0o111 execute permission bits and treats empty PATH segments as `.`.
	unixStat := newFakeStatMap(map[string]stubExecFileInfo{
		"/nonexec/tool": {name: "tool", mode: 0o644},
		"work/./tool":   {name: "tool", mode: 0o755},
		"work/tool":     {name: "tool", mode: 0o755},
	})
	uExec, uArgv0, _, uErr := resolveExecTarget(
		"linux",
		ProgramRequest{
			Program:    "tool",
			WorkingDir: "work",
			Env:        []string{"PATH=/nonexec:"},
		},
		forbidAmbient,
		unixStat,
	)
	if uErr != nil || uExec != "./tool" || uArgv0 != "tool" {
		t.Fatalf("linux empty-segment dot resolution = (%q, %q, %v), want (./tool, tool, nil)", uExec, uArgv0, uErr)
	}

	// Windows empty PATH (`Path=`) does NOT search WorkingDir.
	if _, _, _, emptyWinErr := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "tool",
			WorkingDir: `C:\work`,
			Env:        []string{"Path="},
		},
		forbidAmbient,
		winStat,
	); !isExecNotFound(emptyWinErr) {
		t.Fatalf("windows empty Path= resolved CWD unexpectedly: %v", emptyWinErr)
	}

	// Windows explicit dot (`Path=.`) and relative subdir (`Path=local-bin`) resolve against WorkingDir
	// without double-prepending WorkingDir onto execPath.
	dotExec, dotArgv0, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "tool",
			WorkingDir: `C:\work`,
			Env:        []string{"Path=."},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || dotExec != `.\tool.exe` || dotArgv0 != "tool" {
		t.Fatalf("windows Path=. got (%q, %q, %v), want (.\\tool.exe, tool, nil)", dotExec, dotArgv0, err)
	}

	relExec, relArgv0, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "reltool",
			WorkingDir: `C:\work`,
			Env:        []string{"Path=local-bin"},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || relExec != `local-bin\reltool.bat` || relArgv0 != "reltool" {
		t.Fatalf("windows relative Path got (%q, %q, %v), want (local-bin\\reltool.bat, reltool, nil)", relExec, relArgv0, err)
	}

	// Custom PATHEXT without leading dot, compound `weird.bat.exe`, separator-bearing relative/UNC paths,
	// extensionless PATHEXT=";" trailing-dot protection, and strict refusal when req.Env PATHEXT excludes `.exe`!
	psExec, _, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: "script",
			Env: []string{
				`Path=C:\custom`,
				`PathExt=PS1;EXE`,
			},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || psExec != `C:\custom\script.ps1` {
		t.Fatalf("windows custom PathExt got (%q, %v), want C:\\custom\\script.ps1", psExec, err)
	}

	weirdExec, _, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: "weird.bat",
			Env:     []string{`Path=C:\custom`},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || weirdExec != `C:\custom\weird.bat.exe` {
		t.Fatalf("windows weird.bat.exe got (%q, %v)", weirdExec, err)
	}

	noExtExec, _, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: "exact-noext",
			Env: []string{
				`Path=C:\custom`,
				`PATHEXT=;`,
			},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || noExtExec != `C:\custom\exact-noext` {
		t.Fatalf("windows PATHEXT=; got (%q, %v)", noExtExec, err)
	}
	if gotCmdPath := execCmdPathForOS("windows", noExtExec); gotCmdPath != `C:\custom\exact-noext.` {
		t.Fatalf("execCmdPathForOS(windows, %q) = %q, want trailing dot", noExtExec, gotCmdPath)
	}
	if gotCmdPath := execCmdPathForOS("windows", psExec); gotCmdPath != psExec {
		t.Fatalf("execCmdPathForOS(windows, %q) = %q, want unchanged", psExec, gotCmdPath)
	}

	// Separator-bearing Windows path MUST fail with ErrNotFound when req.Env PATHEXT excludes its extension
	// (preventing fallthrough to os/exec's ambient PATHEXT).
	if _, _, _, exclErr := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: `C:\stale\tool`,
			Env:     []string{`PATHEXT=.bat`},
		},
		forbidAmbient,
		winStat,
	); !isExecNotFound(exclErr) {
		t.Fatalf("separator-bearing Windows path with excluded PATHEXT = %v, want ErrNotFound", exclErr)
	}

	slashRelExec, slashRelArgv0, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "./local-bin/reltool",
			WorkingDir: `C:\work`,
			Env:        []string{"HELPER=1"},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || slashRelExec != "./local-bin/reltool.bat" || slashRelArgv0 != "./local-bin/reltool" {
		t.Fatalf("windows ./local-bin/reltool got (%q, %q, %v)", slashRelExec, slashRelArgv0, err)
	}

	// Drive-relative `D:sub\drvrel` with `WorkingDir: D:\repo` resolves to `D:\repo\sub\drvrel.exe`.
	drvRelExec, drvRelArgv0, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    `D:sub\drvrel`,
			WorkingDir: `D:\repo`,
			Env:        []string{"HELPER=1"},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || drvRelExec != `D:\repo\sub\drvrel.exe` || drvRelArgv0 != `D:sub\drvrel` {
		t.Fatalf("windows D:sub\\drvrel got (%q, %q, %v)", drvRelExec, drvRelArgv0, err)
	}

	uncExec, _, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: `\\fileserver\tools\unc-helper`,
			Env:     []string{"HELPER=1"},
		},
		forbidAmbient,
		winStat,
	)
	if err != nil || uncExec != `\\fileserver\tools\unc-helper.exe` {
		t.Fatalf("windows UNC helper got (%q, %v)", uncExec, err)
	}
}

func TestResolveExecTargetWindowsShellFallbackAndIsolation(t *testing.T) {
	t.Parallel()

	// 1. When /bin/sh exists on disk, prefer it directly — qualifying `/bin/sh` onto WorkingDir's
	//    volume (`D:\bin\sh.exe`, never parent CWD `/bin/sh.exe`) when WorkingDir specifies a drive!
	diskShStat := newFakeStatMap(map[string]stubExecFileInfo{
		`/bin/sh.exe`:           {name: "sh.exe", mode: 0o666},
		`E:\bin\sh.exe`:         {name: "sh.exe", mode: 0o666},
		`C:\Git\usr\bin\sh.exe`: {name: "sh.exe", mode: 0o666},
		`C:\CLI\bin\gh.exe`:     {name: "gh.exe", mode: 0o666},
	})
	exec1, argv1, args1, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "/bin/sh",
			Args:       []string{"-c", "gh auth git-credential get"},
			WorkingDir: `E:\repo`,
			Env:        []string{`Path=C:\Git\usr\bin;C:\CLI\bin`},
		},
		nil,
		diskShStat,
	)
	if err != nil || exec1 != `E:\bin\sh.exe` || argv1 != "/bin/sh" || !slices.Equal(args1, []string{"-c", "gh auth git-credential get"}) {
		t.Fatalf("disk E:\\bin\\sh.exe = (%q, %q, %v, %v)", exec1, argv1, args1, err)
	}

	// When WorkingDir is on `D:\repo` (where `D:\bin\sh.exe` does NOT exist, even though `/bin/sh.exe` on CWD drive does!),
	// `/bin/sh` must NOT select CWD's `/bin/sh.exe`; it must fall through to `sh.exe` on PATH!
	execCrossDrive, argvCrossDrive, _, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program:    "/bin/sh",
			Args:       []string{"-c", "gh auth git-credential get"},
			WorkingDir: `D:\repo`,
			Env:        []string{`Path=C:\Git\usr\bin;C:\CLI\bin`},
		},
		nil,
		diskShStat,
	)
	if err != nil || execCrossDrive != `C:\Git\usr\bin\sh.exe` || argvCrossDrive != "sh" {
		t.Fatalf("cross-drive WorkingDir D:\\repo got (%q, %q, %v), want C:\\Git\\usr\\bin\\sh.exe", execCrossDrive, argvCrossDrive, err)
	}

	// 2. When /bin/sh is absent on disk, prefer `sh` (`sh.exe`) from effective PATH so full shell scripts run.
	pathShStat := newFakeStatMap(map[string]stubExecFileInfo{
		`C:\Git\usr\bin\sh.exe`: {name: "sh.exe", mode: 0o666},
		`C:\CLI\bin\gh.exe`:     {name: "gh.exe", mode: 0o666},
	})
	shProg, shArgs := PrepareShellCommand("", `printf '%s|%s' "$0" "$1"; :`, "arg1")
	exec2, argv2, args2, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: shProg,
			Args:    shArgs,
		},
		func(k string) string {
			if strings.EqualFold(k, "PATH") {
				return `C:\Git\usr\bin;C:\CLI\bin`
			}
			return ""
		},
		pathShStat,
	)
	if err != nil || exec2 != `C:\Git\usr\bin\sh.exe` || argv2 != "sh" || !slices.Equal(args2, shArgs) {
		t.Fatalf("PATH sh.exe fallback = (%q, %q, %v, %v)", exec2, argv2, args2, err)
	}

	// Restricted req.Env PATH must NOT leak ambient `sh.exe`!
	if _, _, _, leakErr := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: "/bin/sh",
			Args:    []string{"-c", "exit 0"},
			Env:     []string{`Path=C:\empty-bin`},
		},
		func(string) string { return `C:\Git\usr\bin` },
		pathShStat,
	); !isExecNotFound(leakErr) {
		t.Fatalf("restricted req.Env Path leaked ambient sh.exe or unwrapped builtin: %v", leakErr)
	}

	// 3. When no `/bin/sh` or `sh.exe` exists on Windows, simple operator-free `-c` invocations unwrap cleanly!
	noShStat := newFakeStatMap(map[string]stubExecFileInfo{
		`C:\CLI\bin\gh.exe`:                          {name: "gh.exe", mode: 0o666},
		`C:\Program Files\My Helper\cred-helper.exe`: {name: "cred-helper.exe", mode: 0o666},
	})
	ambientNoSh := func(k string) string {
		if strings.EqualFold(k, "PATH") {
			return `C:\CLI\bin`
		}
		return ""
	}

	// Bare command in `-c` resolved via PATH + PATHEXT.
	uExec1, uArgv1, uArgs1, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: "/bin/sh",
			Args:    []string{"-c", "gh auth git-credential get"},
		},
		ambientNoSh,
		noShStat,
	)
	if err != nil || uExec1 != `C:\CLI\bin\gh.exe` || uArgv1 != "gh" || !slices.Equal(uArgs1, []string{"auth", "git-credential", "get"}) {
		t.Fatalf("unwrap bare gh = (%q, %q, %v, %v)", uExec1, uArgv1, uArgs1, err)
	}

	// Double-quoted Windows path with spaces and literal `\P` / `\M` backslashes + extra `"$@"` positional args!
	rawQuotedWin := `"C:\Program Files\My Helper\cred-helper" --config "C:\Users\alice\my cfg"`
	qProg, qArgs := PrepareShellCommand("", rawQuotedWin, "extra-1", "extra-2")
	uExec2, uArgv2, uArgs2, err := resolveExecTarget(
		"windows",
		ProgramRequest{
			Program: qProg,
			Args:    qArgs,
		},
		ambientNoSh,
		noShStat,
	)
	wantArgs2 := []string{"--config", `C:\Users\alice\my cfg`, "extra-1", "extra-2"}
	if err != nil || uExec2 != `C:\Program Files\My Helper\cred-helper.exe` ||
		uArgv2 != `C:\Program Files\My Helper\cred-helper` || !slices.Equal(uArgs2, wantArgs2) {
		t.Fatalf("unwrap quoted Windows helper = (%q, %q, %v, %v)", uExec2, uArgv2, uArgs2, err)
	}

	// Shell operators, expansions, assignments, builtins, and malformed quotes MUST NOT unwrap!
	for _, unsafeCmd := range []string{
		"",
		"   ",
		"gh auth | cat",
		"gh auth && gh status",
		"gh auth; gh status",
		"gh auth > out.txt",
		"gh auth < in.txt",
		"(gh auth)",
		"gh $TOKEN",
		`gh "$TOKEN"`,
		"gh `whoami`",
		"gh \"`whoami`\"",
		"gh *.txt",
		"gh ?.txt",
		"gh [a-z].txt",
		"gh ~alice",
		"# comment",
		"gh one\ngh two",
		`gh trailing\`,
		"gh 'unterminated",
		`gh "unterminated`,
		"FOO=bar gh auth",
		"exit 0",
		"printf '%s' hi",
		"true",
		"exec gh auth",
	} {
		if _, _, _, badErr := resolveExecTarget(
			"windows",
			ProgramRequest{
				Program: "/bin/sh",
				Args:    []string{"-c", unsafeCmd},
			},
			ambientNoSh,
			noShStat,
		); !isExecNotFound(badErr) {
			t.Fatalf("unsafe shell snippet %q unwrapped unexpectedly: err=%v", unsafeCmd, badErr)
		}
	}
}

func TestUnwrapSimpleShellArgsProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		// Any non-assignment, non-builtin executable name + arbitrary arguments formatted via
		// quote.SQQuote or POSIX double-quoting round-trips losslessly through unwrapSimpleShellArgs.
		progBase := rapid.StringMatching(`tool-[a-z0-9]{1,8}`).Draw(rt, "progBase")
		useWinQuotes := rapid.Bool().Draw(rt, "useWinQuotes")
		prog := progBase
		if useWinQuotes {
			prog = `C:\Program Files\Vendor Name\` + progBase + `.exe`
		}
		argVals := rapid.SliceOfN(
			rapid.StringMatching(`[A-Za-z0-9_./:\\ '!#=-]{0,20}`),
			0,
			5,
		).Draw(rt, "argVals")
		extraVals := rapid.SliceOfN(
			rapid.StringMatching(`[A-Za-z0-9_./:\\ -]{0,12}`),
			0,
			3,
		).Draw(rt, "extraVals")

		var parts []string
		if useWinQuotes {
			parts = append(parts, `"`+prog+`"`)
		} else {
			parts = append(parts, quote.SQQuote(prog))
		}
		for _, a := range argVals {
			parts = append(parts, quote.SQQuote(a))
		}
		rawCmd := strings.Join(parts, " ")
		shProg, shArgs := PrepareShellCommand("", rawCmd, extraVals...)
		if shProg != "/bin/sh" {
			return
		}
		gotProg, gotArgs, ok := unwrapSimpleShellArgs(shArgs)
		if !ok {
			rt.Fatalf("unwrapSimpleShellArgs(%v) returned ok=false for rawCmd=%q", shArgs, rawCmd)
		}
		wantArgs := slices.Concat(argVals, extraVals)
		if gotProg != prog || !slices.Equal(gotArgs, wantArgs) {
			rt.Fatalf("unwrapSimpleShellArgs(%q) = (%q, %q), want (%q, %q)", rawCmd, gotProg, gotArgs, prog, wantArgs)
		}
	})
}

func TestFindHookExecutableUnixAndWindowsRules(t *testing.T) {
	t.Parallel()

	unixStat := newFakeStatMap(map[string]stubExecFileInfo{
		"/repo/hooks/pre-commit":     {name: "pre-commit", mode: 0o755},
		"/repo/hooks/non-exec":       {name: "non-exec", mode: 0o644},
		"/repo/hooks/dir-hook":       {name: "dir-hook", mode: fs.ModeDir | 0o755, isDir: true},
		"/repo/escape":               {name: "escape", mode: 0o755},
		"/repo/hooks/sub/hook":       {name: "hook", mode: 0o755},
		`C:\repo\hooks\update.bat`:   {name: "update.bat", mode: 0o666},
		`C:\repo\hooks\pre-push`:     {name: "pre-push", mode: 0o666},
		`C:\repo\hooks\post-receive`: {name: "post-receive", mode: fs.ModeDir | 0o666, isDir: true},
		`C:\repo\escape`:             {name: "escape", mode: 0o666},
		`C:\repo\hooks\sub\hook`:     {name: "hook", mode: 0o666},
	})

	if p, ok := findHookExecutableForOS("linux", "/repo/hooks", "pre-commit", unixStat); !ok || p != "/repo/hooks/pre-commit" {
		t.Fatalf("linux executable hook = (%q, %v)", p, ok)
	}
	if p, ok := findHookExecutableForOS("linux", "/repo/hooks", "non-exec", unixStat); ok || p != "" {
		t.Fatalf("linux non-executable hook = (%q, %v), want empty/false", p, ok)
	}
	if p, ok := findHookExecutableForOS("linux", "/repo/hooks", "dir-hook", unixStat); ok || p != "" {
		t.Fatalf("linux directory hook = (%q, %v), want empty/false", p, ok)
	}
	if p, ok := findHookExecutableForOS("windows", `C:\repo\hooks`, "update", unixStat); !ok || p != `C:\repo\hooks\update.bat` {
		t.Fatalf("windows extension hook = (%q, %v), want update.bat", p, ok)
	}
	if p, ok := findHookExecutableForOS("windows", `C:\repo\hooks`, "pre-push", unixStat); !ok || p != `C:\repo\hooks\pre-push` {
		t.Fatalf("windows extensionless shebang hook = (%q, %v), want pre-push", p, ok)
	}
	if p, ok := findHookExecutableForOS("windows", `C:\repo\hooks`, "post-receive", unixStat); ok || p != "" {
		t.Fatalf("windows directory hook = (%q, %v), want empty/false", p, ok)
	}
	if p, ok := FindHookExecutable("", "pre-commit"); ok || p != "" {
		t.Fatalf("FindHookExecutable empty dir = (%q, %v)", p, ok)
	}
	for _, badName := range []string{"../escape", `..\escape`, "sub/hook", `sub\hook`, ".", ".."} {
		if p, ok := findHookExecutableForOS("linux", "/repo/hooks", badName, unixStat); ok || p != "" {
			t.Fatalf("findHookExecutableForOS(linux, %q) = (%q, %v), want empty/false", badName, p, ok)
		}
		if p, ok := findHookExecutableForOS("windows", `C:\repo\hooks`, badName, unixStat); ok || p != "" {
			t.Fatalf("findHookExecutableForOS(windows, %q) = (%q, %v), want empty/false", badName, p, ok)
		}
	}
	if p, ok := FindHookExecutable("/repo/hooks", "../escape"); ok || p != "" {
		t.Fatalf("FindHookExecutable path separator = (%q, %v)", p, ok)
	}
}
