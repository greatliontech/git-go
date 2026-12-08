package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/quote"
)

const maxTextFileBusyRetries = 10

func retryOnTextFileBusy(ctx context.Context, attempt func() (started bool, err error)) error {
	for i := range maxTextFileBusyRetries {
		if err := ctx.Err(); err != nil {
			return err
		}
		started, err := attempt()
		if err == nil || started || !isTextFileBusy(err) || i+1 == maxTextFileBusyRetries {
			return err
		}
		delay := time.Duration(1<<min(i, 4)) * time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

func isExecNotFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound)
}

func defaultWindowsPathExts() []string {
	return []string{".com", ".exe", ".bat", ".cmd"}
}

func execCmdPathForOS(goos, resolvedExec string) string {
	if goos == "windows" && !hasWindowsExt(resolvedExec) {
		// Append a trailing dot so neither Go's os/exec extension lookup nor
		// Win32 CreateProcessW consults ambient PATHEXT or appends ".exe" to
		// an intentionally extensionless executable.
		return resolvedExec + "."
	}
	return resolvedExec
}

func buildExecCommand(ctx context.Context, req ProgramRequest) (*exec.Cmd, error) {
	resolvedExec, argv0, args, err := resolveExecTarget(
		runtime.GOOS,
		req,
		os.Getenv,
		os.Stat,
	)
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, execCmdPathForOS(runtime.GOOS, resolvedExec), args...)
	cmd.Args[0] = argv0
	if req.WorkingDir != "" {
		cmd.Dir = req.WorkingDir
	}
	if req.Env != nil {
		cmd.Env = slices.Clone(req.Env)
	}
	return cmd, nil
}

func resolveExecTarget(
	goos string,
	req ProgramRequest,
	ambientEnv func(string) string,
	statFile func(string) (os.FileInfo, error),
) (execPath string, argv0 string, args []string, err error) {
	if req.Program == "" {
		return "", "", nil, &exec.Error{Name: "", Err: exec.ErrNotFound}
	}

	lookupEnv := func(name string) string {
		if req.Env != nil {
			var val string
			for _, kv := range req.Env {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					continue
				}
				if envKeyEqual(goos, k, name) {
					val = v
				}
			}
			return val
		}
		if ambientEnv == nil {
			return ""
		}
		return ambientEnv(name)
	}

	var exts []string
	if goos == "windows" {
		exts = parseWindowsPathExt(lookupEnv("PATHEXT"))
	}

	if goos == "windows" && req.Program == defaultShellPath {
		if matched, ok := checkExecutableForOS(goos, req.Program, req.WorkingDir, exts, statFile); ok {
			return matched, req.Program, slices.Clone(req.Args), nil
		}
		pathVal := lookupEnv("PATH")
		if shExec, shErr := lookupOnPathForOS(goos, "sh", pathVal, req.WorkingDir, exts, statFile); shErr == nil {
			return shExec, "sh", slices.Clone(req.Args), nil
		}
		if unwrappedProg, unwrappedArgs, ok := unwrapSimpleShellArgs(req.Args); ok {
			if hasPathSeparatorForOS(goos, unwrappedProg) {
				if matched, mOK := checkExecutableForOS(goos, unwrappedProg, req.WorkingDir, exts, statFile); mOK {
					return matched, unwrappedProg, unwrappedArgs, nil
				}
			} else if matched, lErr := lookupOnPathForOS(goos, unwrappedProg, pathVal, req.WorkingDir, exts, statFile); lErr == nil {
				return matched, unwrappedProg, unwrappedArgs, nil
			}
		}
		return "", "", nil, &exec.Error{Name: req.Program, Err: exec.ErrNotFound}
	}

	if hasPathSeparatorForOS(goos, req.Program) {
		if goos == "windows" {
			matched, ok := checkExecutableForOS(goos, req.Program, req.WorkingDir, exts, statFile)
			if !ok {
				return "", "", nil, &exec.Error{Name: req.Program, Err: exec.ErrNotFound}
			}
			return matched, req.Program, slices.Clone(req.Args), nil
		}
		return req.Program, req.Program, slices.Clone(req.Args), nil
	}

	matched, lErr := lookupOnPathForOS(goos, req.Program, lookupEnv("PATH"), req.WorkingDir, exts, statFile)
	if lErr != nil {
		return "", "", nil, lErr
	}
	return matched, req.Program, slices.Clone(req.Args), nil
}

func envKeyEqual(goos, a, b string) bool {
	if goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func parseWindowsPathExt(raw string) []string {
	if raw == "" {
		return defaultWindowsPathExts()
	}
	var exts []string
	for e := range strings.SplitSeq(strings.ToLower(raw), ";") {
		if e == "" {
			continue
		}
		if e[0] != '.' {
			e = "." + e
		}
		exts = append(exts, e)
	}
	return exts
}

func splitPathListForOS(goos, pathVal string) []string {
	if pathVal == "" {
		return nil
	}
	if goos != "windows" {
		return strings.Split(pathVal, ":")
	}
	var list []string
	start := 0
	quoted := false
	for i := 0; i < len(pathVal); i++ {
		switch pathVal[i] {
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				list = append(list, strings.ReplaceAll(pathVal[start:i], `"`, ""))
				start = i + 1
			}
		}
	}
	list = append(list, strings.ReplaceAll(pathVal[start:], `"`, ""))
	return list
}

func isWinSep(b byte) bool {
	return b == '\\' || b == '/'
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func hasWinDrivePrefix(p string) bool {
	return len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':'
}

func isSingleRootedWindowsPath(p string) bool {
	return len(p) > 0 && isWinSep(p[0]) && !(len(p) >= 2 && isWinSep(p[1]))
}

func isDriveRelativeWindowsPath(p string) bool {
	return hasWinDrivePrefix(p) && (len(p) == 2 || !isWinSep(p[2]))
}

func hasPathSeparatorForOS(goos, p string) bool {
	if goos == "windows" {
		return strings.ContainsAny(p, `:\/`)
	}
	return strings.ContainsRune(p, '/')
}

func isAbsForOS(goos, p string) bool {
	if goos != "windows" {
		return strings.HasPrefix(p, "/")
	}
	if len(p) >= 2 && isWinSep(p[0]) && isWinSep(p[1]) {
		return true
	}
	return len(p) >= 3 && isASCIILetter(p[0]) && p[1] == ':' && isWinSep(p[2])
}

func hasWindowsVolumeOrRoot(p string) bool {
	if len(p) > 0 && isWinSep(p[0]) {
		return true
	}
	return hasWinDrivePrefix(p)
}

func hasWindowsExt(file string) bool {
	i := strings.LastIndexByte(file, '.')
	if i < 0 {
		return false
	}
	return strings.LastIndexAny(file, `:\/`) < i
}

func joinPathForOS(goos, a, b string) string {
	if goos != "windows" {
		if runtime.GOOS != "windows" {
			return filepath.Join(a, b)
		}
		return path.Join(a, b)
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(a, b)
	}
	return joinWindowsPath(a, b)
}

func joinWindowsPath(a, b string) string {
	norm := func(s string) string {
		return strings.ReplaceAll(s, "/", `\`)
	}
	trimDotPrefix := func(s string) string {
		for strings.HasPrefix(s, `.\`) {
			s = s[2:]
		}
		if s == "." {
			return ""
		}
		return s
	}
	na := norm(a)
	nb := trimDotPrefix(norm(b))
	if na == "." {
		na = ""
	}
	if na == "" {
		return nb
	}
	if nb == "" {
		return na
	}
	last := na[len(na)-1]
	switch {
	case last == '\\':
		return na + strings.TrimLeft(nb, `\`)
	case last == ':':
		return na + nb
	default:
		return na + `\` + strings.TrimLeft(nb, `\`)
	}
}

func checkExecutableForOS(
	goos, execCand, workingDir string,
	exts []string,
	statFile func(string) (os.FileInfo, error),
) (string, bool) {
	if statFile == nil {
		return "", false
	}
	statCand := execCand
	if workingDir != "" {
		if goos == "windows" {
			switch {
			case isSingleRootedWindowsPath(execCand) && hasWinDrivePrefix(workingDir):
				execCand = workingDir[:2] + strings.ReplaceAll(execCand, "/", `\`)
				statCand = execCand
			case isDriveRelativeWindowsPath(execCand) && isAbsForOS("windows", workingDir) && hasWinDrivePrefix(workingDir) && strings.EqualFold(execCand[:2], workingDir[:2]):
				execCand = joinPathForOS(goos, workingDir, execCand[2:])
				statCand = execCand
			case !hasWindowsVolumeOrRoot(execCand):
				statCand = joinPathForOS(goos, workingDir, execCand)
			}
		} else if !isAbsForOS(goos, execCand) {
			statCand = joinPathForOS(goos, workingDir, execCand)
		}
	}

	if goos != "windows" {
		fi, err := statFile(statCand)
		if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
			return "", false
		}
		return execCand, true
	}

	chk := func(p string) bool {
		fi, err := statFile(p)
		return err == nil && !fi.IsDir()
	}
	if len(exts) == 0 {
		if chk(statCand) {
			return execCand, true
		}
		return "", false
	}
	if hasWindowsExt(execCand) && chk(statCand) {
		return execCand, true
	}
	for _, e := range exts {
		if chk(statCand + e) {
			return execCand + e, true
		}
	}
	return "", false
}

func lookupOnPathForOS(
	goos, prog, pathVal, workingDir string,
	exts []string,
	statFile func(string) (os.FileInfo, error),
) (string, error) {
	sep := "/"
	if goos == "windows" {
		sep = `\`
	}
	for _, dir := range splitPathListForOS(goos, pathVal) {
		if dir == "" {
			if goos == "windows" {
				continue
			}
			dir = "."
		}
		execCand := joinPathForOS(goos, dir, prog)
		if !isAbsForOS(goos, execCand) && !hasPathSeparatorForOS(goos, execCand) {
			execCand = "." + sep + execCand
		}
		if matched, ok := checkExecutableForOS(goos, execCand, workingDir, exts, statFile); ok {
			return matched, nil
		}
	}
	return "", &exec.Error{Name: prog, Err: exec.ErrNotFound}
}

// FindHookExecutable locates an installed repository hook inside hooksDir under
// the current operating system's executable rules: on Unix, hooksDir/hookName
// must be a regular file with at least one execute permission bit (`0o111`); on
// Windows, hooksDir/hookName (or a `.exe`/`.bat`/`.cmd`/`.com` suffixed file
// when hookName has no Windows executable extension) must be a regular file.
func FindHookExecutable(hooksDir, hookName string) (string, bool) {
	return findHookExecutableForOS(runtime.GOOS, hooksDir, hookName, os.Stat)
}

func findHookExecutableForOS(
	goos, hooksDir, hookName string,
	statFile func(string) (os.FileInfo, error),
) (string, bool) {
	if hooksDir == "" || hookName == "" || statFile == nil ||
		hookName == "." || hookName == ".." ||
		strings.ContainsAny(hookName, `/\`) ||
		strings.IndexByte(hooksDir, 0) >= 0 || strings.IndexByte(hookName, 0) >= 0 {
		return "", false
	}
	base := joinPathForOS(goos, hooksDir, hookName)
	if goos != "windows" {
		fi, err := statFile(base)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			return "", false
		}
		return base, true
	}
	isReg := func(p string) bool {
		fi, err := statFile(p)
		return err == nil && fi.Mode().IsRegular()
	}
	if isReg(base) {
		return base, true
	}
	if !hasWindowsExt(hookName) {
		for _, ext := range []string{".exe", ".bat", ".cmd", ".com"} {
			if isReg(base + ext) {
				return base + ext, true
			}
		}
	}
	return "", false
}

// unwrapSimpleShellArgs extracts a direct argv invocation from ["-c", rawCmd]
// or ["-c", rawCmd + " \"$@\"", rawCmd, extraArgs...] when rawCmd contains only
// literal/quoted words and zero shell operators, expansions, assignments, or
// shell builtins/reserved words.
func unwrapSimpleShellArgs(args []string) (prog string, outArgs []string, ok bool) {
	var rawCmd string
	var extra []string
	switch {
	case len(args) == 2 && args[0] == "-c":
		rawCmd = args[1]
	case len(args) >= 3 && args[0] == "-c" && args[1] == args[2]+` "$@"`:
		rawCmd = args[2]
		extra = args[3:]
	default:
		return "", nil, false
	}

	words, ok := splitDirectShellCommand(rawCmd)
	if !ok {
		return "", nil, false
	}
	combined := make([]string, 0, len(words)-1+len(extra))
	combined = append(combined, words[1:]...)
	combined = append(combined, extra...)
	return words[0], combined, true
}

func splitDirectShellCommand(rawCmd string) ([]string, bool) {
	words, ok := quote.SplitSimpleShellCommand(rawCmd)
	if !ok || len(words) == 0 || words[0] == "" {
		return nil, false
	}
	if isShellAssignmentWord(words[0]) || isShellBuiltinOrKeyword(words[0]) {
		return nil, false
	}
	return words, true
}

func isShellAssignmentWord(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := w[i]
		if i == 0 {
			if !isASCIILetter(c) && c != '_' {
				return false
			}
			continue
		}
		if !isASCIILetter(c) && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func isShellBuiltinOrKeyword(w string) bool {
	switch w {
	case "!", "{", "}", "case", "do", "done", "elif", "else", "esac", "fi",
		"for", "if", "in", "then", "until", "while",
		":", ".", "[", "alias", "bg", "break", "cd", "command", "continue",
		"echo", "eval", "exec", "exit", "export", "false", "fc", "fg",
		"getopts", "hash", "jobs", "kill", "local", "printf", "pwd", "read",
		"readonly", "return", "set", "shift", "source", "test", "times",
		"trap", "true", "type", "ulimit", "umask", "unalias", "unset", "wait":
		return true
	default:
		return false
	}
}
