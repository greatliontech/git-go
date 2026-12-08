package repo_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
)

const (
	worktreeFilterHelperEnv = "GITGO_WORKTREE_FILTER_HELPER"
	mergeHookHelperEnv      = "GITGO_TEST_MERGE_HOOK"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(mergeHookHelperEnv); mode != "" {
		runMergeHookHelper(mode)
		return
	}
	switch os.Getenv(worktreeFilterHelperEnv) {
	case "single":
		runSingleFilterHelper()
		return
	case "process":
		runProcessFilterHelper()
		return
	}
	os.Exit(m.Run())
}

func rot13Bytes(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		switch {
		case b >= 'a' && b <= 'z':
			out[i] = 'a' + (b-'a'+13)%26
		case b >= 'A' && b <= 'Z':
			out[i] = 'A' + (b-'A'+13)%26
		default:
			out[i] = b
		}
	}
	return out
}

func appendHelperLog(logPath, line string) {
	if logPath == "" {
		return
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, line)
	_ = f.Close()
}

func runSingleFilterHelper() {
	if os.Getenv("GITGO_SINGLE_NO_READ") == "1" {
		_ = os.Stdin.Close()
		_, _ = os.Stdout.Write([]byte("EARLY_CONSTANT_OUT\n"))
		os.Exit(0)
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "read stdin: %v", err)
		os.Exit(2)
	}
	var mode, pathArg string
	for _, arg := range os.Args[1:] {
		if v, ok := strings.CutPrefix(arg, "--mode="); ok {
			mode = v
		} else if v, ok := strings.CutPrefix(arg, "--path="); ok {
			pathArg = v
		}
	}
	appendHelperLog(os.Getenv("GITGO_FILTER_LOG"), fmt.Sprintf("SINGLE mode=%s path=%s len=%d", mode, pathArg, len(in)))
	if stderrMsg := os.Getenv("GITGO_SINGLE_STDERR"); stderrMsg != "" {
		_, _ = io.WriteString(os.Stderr, stderrMsg)
	}
	if codeStr := os.Getenv("GITGO_SINGLE_EXIT_CODE"); codeStr != "" {
		code, cErr := strconv.Atoi(codeStr)
		if cErr != nil {
			os.Exit(3)
		}
		os.Exit(code)
	}
	switch mode {
	case "clean":
		_, _ = os.Stdout.Write([]byte("CLEAN:" + pathArg + ":"))
		_, _ = os.Stdout.Write(rot13Bytes(in))
	case "smudge":
		prefix := "CLEAN:" + pathArg + ":"
		payload := in
		if bytes.HasPrefix(in, []byte(prefix)) {
			payload = in[len(prefix):]
		}
		_, _ = os.Stdout.Write(rot13Bytes(payload))
	default:
		_, _ = os.Stdout.Write(rot13Bytes(in))
	}
	os.Exit(0)
}

func runProcessFilterHelper() {
	logPath := os.Getenv("GITGO_FILTER_LOG")
	enableDelay := os.Getenv("GITGO_PROCESS_DELAY") == "1"
	capsMode := os.Getenv("GITGO_PROCESS_CAPS")

	appendHelperLog(logPath, "PROCESS_START")

	var mu sync.Mutex
	delayed := make(map[string][]byte)

	handleFn := func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
		body, err := io.ReadAll(content)
		if err != nil {
			return filterproto.Response{}, err
		}
		appendHelperLog(logPath, fmt.Sprintf("PROC dir=%s path=%s delay=%v ref=%s tree=%s blob=%s len=%d",
			req.Direction,
			req.Pathname,
			req.CanDelay,
			req.Metadata.Ref.String(),
			req.Metadata.Treeish.String(),
			req.Metadata.Blob.String(),
			len(body),
		))
		if strings.HasSuffix(req.Pathname, "fail.rot") {
			return filterproto.Response{Status: filterproto.StatusError}, nil
		}
		if strings.HasSuffix(req.Pathname, "slow-stream.rot") {
			pr, pw := io.Pipe()
			// Server handler returns StatusSuccess with a pipe whose writer stays open
			// until closed on stdin EOF/exit, keeping the response mid-stream!
			_ = pw
			return filterproto.Response{
				Status:  filterproto.StatusSuccess,
				Content: pr,
			}, nil
		}

		mu.Lock()
		defer mu.Unlock()

		if req.Direction == filterproto.DirectionSmudge {
			if saved, ok := delayed[req.Pathname]; ok && !req.CanDelay {
				delete(delayed, req.Pathname)
				return filterproto.Response{
					Status:  filterproto.StatusSuccess,
					Content: bytes.NewReader(saved),
				}, nil
			}
			if enableDelay && req.CanDelay && strings.Contains(req.Pathname, "delayed") {
				delayed[req.Pathname] = rot13Bytes(body)
				return filterproto.Response{Status: filterproto.StatusDelayed}, nil
			}
		}

		return filterproto.Response{
			Status:  filterproto.StatusSuccess,
			Content: bytes.NewReader(rot13Bytes(body)),
		}, nil
	}

	listFn := func(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
		if unexp := os.Getenv("GITGO_PROCESS_UNEXPECTED_AVAIL"); unexp != "" {
			return []string{unexp}, filterproto.StatusSuccess, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if len(delayed) == 0 {
			return nil, filterproto.StatusSuccess, nil
		}
		paths := make([]string, 0, len(delayed))
		for p := range delayed {
			paths = append(paths, p)
		}
		return paths, filterproto.StatusSuccess, nil
	}

	srvOpts := filterproto.DefaultServerOptions()
	if enableDelay {
		srvOpts.Capabilities = filterproto.AllCapabilities
	}
	if capsMode == "clean-only" {
		srvOpts.Capabilities = filterproto.CapClean
	}
	handler, err := filterproto.NewDelayHandler(handleFn, listFn)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "NewDelayHandler: %v\n", err)
		os.Exit(1)
	}
	err = filterproto.Serve(context.Background(), os.Stdin, os.Stdout, handler, srvOpts)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "filterproto.Serve: %v\n", err)
		os.Exit(1)
	}
	appendHelperLog(logPath, "PROCESS_CLEAN_EXIT")
	os.Exit(0)
}

func TestTranslateFilterDriversPrecedenceAndProcessSuppression(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-content-filter-command-config")

	emptyMap, err := repo.TranslateFilterDrivers(nil)
	if err != nil || len(emptyMap) != 0 {
		t.Fatalf("TranslateFilterDrivers(nil) = (%v, %v)", emptyMap, err)
	}

	view := mustMultiScopeView(t,
		struct {
			scope config.Scope
			name  string
			raw   string
		}{
			scope: config.ScopeGlobal,
			name:  "global.cfg",
			raw: `
[filter "rot"]
	clean = old-clean %f
	smudge = old-smudge %f
	required = false
[filter "proc-suppress"]
	clean = single-clean
	smudge = single-smudge
	process = proc-v1
[filter "proc-empty"]
	process =
	clean = after-empty-process
	smudge = after-empty-smudge
	required = true
`,
		},
		struct {
			scope config.Scope
			name  string
			raw   string
		}{
			scope: config.ScopeLocal,
			name:  "local.cfg",
			raw: `
[filter "rot"]
	clean = new-clean %f
	smudge =
	required = true
`,
		},
	)

	drivers, err := repo.TranslateFilterDrivers(view)
	if err != nil {
		t.Fatalf("TranslateFilterDrivers: %v", err)
	}

	rot := drivers["rot"]
	if rot.Clean != "new-clean %f" || rot.Smudge != "" || rot.HasProcess || !rot.Required || rot.Origin.Name != "local.cfg" {
		t.Fatalf("rot DriverConfig = %+v", rot)
	}

	procSuppress := drivers["proc-suppress"]
	if !procSuppress.HasProcess || procSuppress.Process != "proc-v1" || procSuppress.Clean != "" || procSuppress.Smudge != "" {
		t.Fatalf("proc-suppress DriverConfig = %+v", procSuppress)
	}

	// Empty process suppresses single-command clean and smudge even when clean/smudge appear later!
	procEmpty := drivers["proc-empty"]
	if !procEmpty.HasProcess || procEmpty.Process != "" || procEmpty.Clean != "" || procEmpty.Smudge != "" || !procEmpty.Required {
		t.Fatalf("proc-empty DriverConfig = %+v", procEmpty)
	}

	// Valueless clean/smudge/process and invalid required boolean fail with ErrInvalidConfig.
	for _, badRaw := range []string{
		"[filter \"bad\"]\n\tclean\n",
		"[filter \"bad\"]\n\tsmudge\n",
		"[filter \"bad\"]\n\tprocess\n",
		"[filter \"bad\"]\n\trequired = invalid-bool\n",
	} {
		badView := mustParseINIView(t, config.ScopeLocal, "bad.cfg", badRaw)
		if _, bErr := repo.TranslateFilterDrivers(badView); !errors.Is(bErr, config.ErrInvalidConfig) {
			t.Fatalf("TranslateFilterDrivers(%q) err = %v, want ErrInvalidConfig", badRaw, bErr)
		}
	}
}

func TestBuildFilterDriversSingleCommandRefusalSkipSourceErrorAndSubprocess(t *testing.T) {
	stipulate.Covers(t,
		"REQ-content-filter-command-config",
		"REQ-content-filter-single-command",
		"REQ-content-filter-command-ending",
		"REQ-content-filter-programs",
		"REQ-content-filter-skip-program",
		"REQ-content-filter-source-error",
	)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx := context.Background()
	quotedExe := quote.SQQuote(filepath.ToSlash(exe))
	logFile := filepath.Join(t.TempDir(), "filter.log")

	view := mustParseINIView(t, config.ScopeLocal, ".git/config", fmt.Sprintf(`
[filter "single"]
	clean = %s --mode=clean --path=%%f
	smudge = %s --mode=smudge --path=%%f
[filter "empty-proc"]
	process =
	clean = %s --mode=clean --path=%%f
	required = true
`, quotedExe, quotedExe, quotedExe))

	cfgs, err := repo.TranslateFilterDrivers(view)
	if err != nil {
		t.Fatalf("TranslateFilterDrivers: %v", err)
	}

	attrs, err := attr.NewRuleSet(ctx, attr.Options{
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("*.rot filter=single\n*.ep filter=empty-proc\n")),
		},
	})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}

	// 1. DefaultDriverBuildOptions (denied/nil runner) propagates program.ErrProgramRefused even when AllowFailedDriver is true!
	refusedSet := repo.BuildFilterDrivers(cfgs, repo.DefaultFilterDriverBuildOptions())
	defer func() { _ = refusedSet.Close() }()

	refusedConv := filter.NewConverter(filter.Options{
		Attrs:             attrs,
		Format:            object.SHA1,
		Drivers:           refusedSet,
		AllowFailedDriver: true,
	})
	stRefused, err := refusedConv.ConvertStream(ctx, filter.Request{
		Path:      "dir/my 'quoted' file.rot",
		Direction: worktree.FilterClean,
	}, strings.NewReader("hello"))
	if err == nil {
		_, err = io.ReadAll(stRefused)
		_ = stRefused.Close()
	}
	if !errors.Is(err, host.ErrProgramRefused) {
		t.Fatalf("denied single-command filter err = %v, want program.ErrProgramRefused", err)
	}

	// 2. Empty process leaves both directions absent, so required empty-proc fails with filter.ErrFilterMissing!
	stMissing, err := refusedConv.ConvertStream(ctx, filter.Request{
		Path:      "item.ep",
		Direction: worktree.FilterClean,
	}, strings.NewReader("hello"))
	if err == nil {
		_, err = io.ReadAll(stMissing)
		_ = stMissing.Close()
	}
	if !errors.Is(err, filter.ErrFilterMissing) {
		t.Fatalf("empty process required driver err = %v, want filter.ErrFilterMissing", err)
	}

	// 3. SkipPrograms=true leaves bytes unchanged without requiring permission or starting the subprocess.
	skipSet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:         host.DenyAllPrograms(),
		SkipPrograms: true,
	})
	defer func() { _ = skipSet.Close() }()

	skipConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: skipSet,
	})
	skipStream, err := skipConv.ConvertStream(ctx, filter.Request{
		Path:      "dir/my 'quoted' file.rot",
		Direction: worktree.FilterClean,
	}, strings.NewReader("unchanged-payload"))
	if err != nil {
		t.Fatalf("SkipPrograms ConvertStream: %v", err)
	}
	skipBytes, err := io.ReadAll(skipStream)
	_ = skipStream.Close()
	if err != nil || string(skipBytes) != "unchanged-payload" {
		t.Fatalf("SkipPrograms output = (%q, %v), want (unchanged-payload, nil)", string(skipBytes), err)
	}

	// 4. Permitted single-command clean + smudge with %f quoting on tricky paths.
	execSet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:   host.AllowProgramRoles(host.RoleFilter),
		Runner: host.ExecProgramRunner(),
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=single",
			"GITGO_FILTER_LOG="+logFile,
		),
	})
	defer func() { _ = execSet.Close() }()

	execConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: execSet,
	})
	trickyPath := "dir/it's a !file.rot"
	cleanStream, err := execConv.ConvertStream(ctx, filter.Request{
		Path:      trickyPath,
		Direction: worktree.FilterClean,
	}, strings.NewReader("Hello World\n"))
	if err != nil {
		t.Fatalf("single clean ConvertStream: %v", err)
	}
	cleaned, err := io.ReadAll(cleanStream)
	_ = cleanStream.Close()
	if err != nil {
		t.Fatalf("single clean ReadAll: %v", err)
	}
	wantCleaned := "CLEAN:" + trickyPath + ":Uryyb Jbeyq\n"
	if string(cleaned) != wantCleaned {
		t.Fatalf("cleaned = %q, want %q", string(cleaned), wantCleaned)
	}

	smudgeStream, err := execConv.ConvertStream(ctx, filter.Request{
		Path:      trickyPath,
		Direction: worktree.FilterSmudge,
	}, bytes.NewReader(cleaned))
	if err != nil {
		t.Fatalf("single smudge ConvertStream: %v", err)
	}
	smudged, err := io.ReadAll(smudgeStream)
	_ = smudgeStream.Close()
	if err != nil || string(smudged) != "Hello World\n" {
		t.Fatalf("smudged = (%q, %v), want (Hello World\\n, nil)", string(smudged), err)
	}

	// 5. Input source read error is preserved ahead of filter failure!
	srcBoom := errors.New("disk read error on input stream")
	srcErrStream, err := execConv.ConvertStream(ctx, filter.Request{
		Path:      trickyPath,
		Direction: worktree.FilterClean,
	}, &failingReader{prefix: []byte("partial"), err: srcBoom})
	if err == nil {
		_, err = io.ReadAll(srcErrStream)
		_ = srcErrStream.Close()
	}
	if !errors.Is(err, srcBoom) || errors.Is(err, filter.ErrFilterFailed) {
		t.Fatalf("source read error = %v, want %v (not ErrFilterFailed)", err, srcBoom)
	}

	// 6. Non-zero exit code fails with filter.ErrFilterFailed carrying stderr details.
	failSet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:   host.AllowProgramRoles(host.RoleFilter),
		Runner: host.ExecProgramRunner(),
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=single",
			"GITGO_SINGLE_EXIT_CODE=9",
			"GITGO_SINGLE_STDERR=boom-detail",
		),
	})
	defer func() { _ = failSet.Close() }()

	failConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: failSet,
	})
	fStream, err := failConv.ConvertStream(ctx, filter.Request{
		Path:      "doc.rot",
		Direction: worktree.FilterClean,
	}, strings.NewReader("input"))
	if err == nil {
		_, err = io.ReadAll(fStream)
		_ = fStream.Close()
	}
	if !errors.Is(err, filter.ErrFilterFailed) || !strings.Contains(err.Error(), "boom-detail") {
		t.Fatalf("non-zero single filter err = %v, want ErrFilterFailed mentioning boom-detail", err)
	}

	// 7. Single-command filter exiting 0 early without reading stdin:
	//    (a) succeeds on a valid large stream (ignoring EPIPE), and
	//    (b) surfaces a failing source stream error beyond OS pipe capacity!
	earlySet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:   host.AllowProgramRoles(host.RoleFilter),
		Runner: host.ExecProgramRunner(),
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=single",
			"GITGO_SINGLE_NO_READ=1",
		),
	})
	defer func() { _ = earlySet.Close() }()

	earlyConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: earlySet,
	})
	largeValid := bytes.Repeat([]byte("A"), 512*1024)
	earlyOKStream, err := earlyConv.ConvertStream(ctx, filter.Request{
		Path:      "doc.rot",
		Direction: worktree.FilterClean,
	}, bytes.NewReader(largeValid))
	if err != nil {
		t.Fatalf("early-exit valid ConvertStream: %v", err)
	}
	earlyOKBytes, err := io.ReadAll(earlyOKStream)
	_ = earlyOKStream.Close()
	if err != nil || string(earlyOKBytes) != "EARLY_CONSTANT_OUT\n" {
		t.Fatalf("early-exit valid ReadAll = (%q, %v)", string(earlyOKBytes), err)
	}

	lateBoom := errors.New("late corrupt source after pipe buffer")
	earlyFailStream, err := earlyConv.ConvertStream(ctx, filter.Request{
		Path:      "doc.rot",
		Direction: worktree.FilterClean,
	}, &failingReader{prefix: largeValid, err: lateBoom})
	if err == nil {
		_, err = io.ReadAll(earlyFailStream)
		_ = earlyFailStream.Close()
	}
	if !errors.Is(err, lateBoom) {
		t.Fatalf("early-exit with late source failure = %v, want %v", err, lateBoom)
	}
}

func TestBuildFilterDriversProcessHandshakeCapabilityDelayAndSkip(t *testing.T) {
	stipulate.Covers(t,
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-capability",
		"REQ-content-filter-delay",
		"REQ-content-filter-programs",
		"REQ-content-filter-skip-program",
	)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx := context.Background()
	quotedExe := quote.SQQuote(filepath.ToSlash(exe))
	logFile := filepath.Join(t.TempDir(), "proc.log")

	view := mustParseINIView(t, config.ScopeLocal, ".git/config", fmt.Sprintf(`
[filter "proc"]
	process = %s
	clean = must-not-run
	smudge = must-not-run
`, quotedExe))
	cfgs, err := repo.TranslateFilterDrivers(view)
	if err != nil {
		t.Fatalf("TranslateFilterDrivers: %v", err)
	}
	attrs, err := attr.NewRuleSet(ctx, attr.Options{
		LocalSources: []attr.Source{
			attr.NewBytesSource(attr.SourceLocal, "info/attributes", []byte("*.rot filter=proc\n")),
		},
	})
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}

	// 1. SkipPrograms=true never spawns the process (logFile stays absent!).
	skipSet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:         host.DenyAllPrograms(),
		SkipPrograms: true,
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=process",
			"GITGO_FILTER_LOG="+logFile,
		),
	})
	skipConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: skipSet,
	})
	sStream, err := skipConv.ConvertStream(ctx, filter.Request{
		Path:      "item.rot",
		Direction: worktree.FilterSmudge,
	}, strings.NewReader("raw-bytes"))
	if err != nil {
		t.Fatalf("SkipPrograms process ConvertStream: %v", err)
	}
	sOut, err := io.ReadAll(sStream)
	_ = sStream.Close()
	_ = skipSet.Close()
	if err != nil || string(sOut) != "raw-bytes" {
		t.Fatalf("SkipPrograms process = (%q, %v)", string(sOut), err)
	}
	if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
		t.Fatalf("SkipPrograms unexpectedly started process; stat(%s) = %v", logFile, statErr)
	}

	// 2. Denied process driver fails with program.ErrProgramRefused.
	denySet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:     host.DenyAllPrograms(),
		Streamer: host.ExecProgramStreamer(),
	})
	denyConv := filter.NewConverter(filter.Options{
		Attrs:             attrs,
		Format:            object.SHA1,
		Drivers:           denySet,
		AllowFailedDriver: true,
	})
	dStream, err := denyConv.ConvertStream(ctx, filter.Request{
		Path:      "item.rot",
		Direction: worktree.FilterClean,
	}, strings.NewReader("hello"))
	if err == nil {
		_, err = io.ReadAll(dStream)
		_ = dStream.Close()
	}
	_ = denySet.Close()
	if !errors.Is(err, host.ErrProgramRefused) {
		t.Fatalf("denied process driver err = %v, want program.ErrProgramRefused", err)
	}

	// 3. Process lacking negotiated smudge capability acts as absent direction (leaves bytes unchanged for optional driver, fails with ErrFilterMissing for required driver).
	cleanOnlySet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:     host.AllowProgramRoles(host.RoleFilter),
		Streamer: host.ExecProgramStreamer(),
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=process",
			"GITGO_PROCESS_CAPS=clean-only",
		),
	})
	cleanOnlyConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: cleanOnlySet,
	})
	coSmudge, err := cleanOnlyConv.ConvertStream(ctx, filter.Request{
		Path:      "item.rot",
		Direction: worktree.FilterSmudge,
	}, strings.NewReader("passthrough-smudge"))
	if err != nil {
		t.Fatalf("clean-only smudge ConvertStream: %v", err)
	}
	coOut, err := io.ReadAll(coSmudge)
	_ = coSmudge.Close()
	_ = cleanOnlySet.Close()
	if err != nil || string(coOut) != "passthrough-smudge" {
		t.Fatalf("clean-only optional smudge = (%q, %v), want (passthrough-smudge, nil)", string(coOut), err)
	}

	// 4. Full v2 long-running process with single startup, checkout metadata forwarding, and delayed smudge!
	delaySet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:       host.AllowProgramRoles(host.RoleFilter),
		Streamer:   host.ExecProgramStreamer(),
		AllowDelay: true,
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=process",
			"GITGO_PROCESS_DELAY=1",
			"GITGO_FILTER_LOG="+logFile,
		),
	})
	delayConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: delaySet,
	})

	refName, err := reference.NewName("refs/heads/main")
	if err != nil {
		t.Fatalf("NewName: %v", err)
	}
	treeID, err := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	blobID, err := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}

	st1Ctx, cancelSt1 := context.WithCancel(ctx)
	st1, err := delayConv.ConvertStream(st1Ctx, filter.Request{
		Path:            "one-delayed.rot",
		Direction:       worktree.FilterSmudge,
		CheckoutRef:     refName,
		CheckoutTreeish: treeID,
		CheckoutBlob:    blobID,
	}, strings.NewReader("Svefg\n"))
	if err != nil {
		cancelSt1()
		_ = delaySet.Close()
		t.Fatalf("delayed smudge 1: %v", err)
	}
	st2, err := delayConv.ConvertStream(ctx, filter.Request{
		Path:      "two-delayed.rot",
		Direction: worktree.FilterSmudge,
	}, strings.NewReader("Frpbaq\n"))
	if err != nil {
		cancelSt1()
		_ = st1.Close()
		_ = delaySet.Close()
		t.Fatalf("delayed smudge 2: %v", err)
	}

	out1, err1 := io.ReadAll(st1)
	_ = st1.Close()
	// Cancelling Caller 1's per-request context AFTER Caller 1 finishes MUST NOT kill the shared long-running process!
	cancelSt1()

	out2, err2 := io.ReadAll(st2)
	_ = st2.Close()
	if err1 != nil || string(out1) != "First\n" || err2 != nil || string(out2) != "Second\n" {
		_ = delaySet.Close()
		t.Fatalf("delayed smudge outputs = (%q/%v, %q/%v)", string(out1), err1, string(out2), err2)
	}

	// A subsequent Caller 3 on the same DriverSet reuses the exact same long-running process!
	st3, err := delayConv.ConvertStream(ctx, filter.Request{
		Path:      "three-immediate.rot",
		Direction: worktree.FilterClean,
	}, strings.NewReader("Guveq\n"))
	if err != nil {
		_ = delaySet.Close()
		t.Fatalf("caller 3 clean after caller 1 cancel: %v", err)
	}
	out3, err3 := io.ReadAll(st3)
	_ = st3.Close()
	if err3 != nil || string(out3) != "Third\n" {
		_ = delaySet.Close()
		t.Fatalf("caller 3 output = (%q, %v), want (Third\\n, nil)", string(out3), err3)
	}

	if dErr := delaySet.DrainDelayed(ctx); dErr != nil {
		_ = delaySet.Close()
		t.Fatalf("DrainDelayed: %v", dErr)
	}
	if cErr := delaySet.Close(); cErr != nil {
		t.Fatalf("delaySet.Close: %v", cErr)
	}

	logRaw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(logFile): %v", err)
	}
	logStr := string(logRaw)
	if strings.Count(logStr, "PROCESS_START") != 1 {
		t.Fatalf("expected single process startup, got log:\n%s", logStr)
	}
	if strings.Count(logStr, "PROCESS_CLEAN_EXIT") != 1 {
		t.Fatalf("expected graceful stdin-EOF process exit (PROCESS_CLEAN_EXIT) on DriverSet.Close(), got log:\n%s", logStr)
	}
	if !strings.Contains(logStr, "ref=refs/heads/main") ||
		!strings.Contains(logStr, "tree="+treeID.String()) ||
		!strings.Contains(logStr, "blob="+blobID.String()) {
		t.Fatalf("expected checkout metadata in process log:\n%s", logStr)
	}

	// 5. DriverSet.DrainDelayed wraps unexpected available path failure in *filter.FailedError (filter.ErrFilterFailed).
	unexpSet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:       host.AllowProgramRoles(host.RoleFilter),
		Streamer:   host.ExecProgramStreamer(),
		AllowDelay: true,
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=process",
			"GITGO_PROCESS_DELAY=1",
			"GITGO_PROCESS_UNEXPECTED_AVAIL=ghost.rot",
		),
	})
	unexpConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: unexpSet,
	})
	uSt, err := unexpConv.ConvertStream(ctx, filter.Request{
		Path:      "one-delayed.rot",
		Direction: worktree.FilterSmudge,
	}, strings.NewReader("Svefg\n"))
	if err != nil {
		_ = unexpSet.Close()
		t.Fatalf("unexp ConvertStream: %v", err)
	}
	_ = uSt.Close()
	drainErr := unexpSet.DrainDelayed(ctx)
	_ = unexpSet.Close()
	var ffErr *filter.FailedError
	if !errors.Is(drainErr, filter.ErrFilterFailed) || !errors.As(drainErr, &ffErr) || ffErr.Driver != "proc" {
		t.Fatalf("DrainDelayed unexpected path err = %v (%+v), want *filter.FailedError for driver 'proc'", drainErr, ffErr)
	}

	// 6. DriverSet.Close() while an immediate ConvertStream is still open (unconsumed)
	// aborts immediately without stalling for gracefulProcessShutdownTimeout or racing on Stdout.
	abortLog := filepath.Join(t.TempDir(), "abort-open.log")
	openSet := repo.BuildFilterDrivers(cfgs, repo.FilterDriverBuildOptions{
		Auth:     host.AllowProgramRoles(host.RoleFilter),
		Streamer: host.ExecProgramStreamer(),
		Env: append(os.Environ(),
			worktreeFilterHelperEnv+"=process",
			"GITGO_FILTER_LOG="+abortLog,
		),
	})
	openConv := filter.NewConverter(filter.Options{
		Attrs:   attrs,
		Format:  object.SHA1,
		Drivers: openSet,
	})
	openStream, err := openConv.ConvertStream(ctx, filter.Request{
		Path:      "slow-stream.rot",
		Direction: worktree.FilterClean,
	}, strings.NewReader("payload\n"))
	if err != nil {
		_ = openSet.Close()
		t.Fatalf("openStream ConvertStream: %v", err)
	}
	closeStart := time.Now()
	if cErr := openSet.Close(); cErr != nil {
		_ = openStream.Close()
		t.Fatalf("openSet.Close while immediate stream open: %v", cErr)
	}
	if closeElapsed := time.Since(closeStart); closeElapsed >= 1500*time.Millisecond {
		_ = openStream.Close()
		t.Fatalf("openSet.Close stalled for %v on active immediate stream (want immediate forced abort)", closeElapsed)
	}
	_, _ = io.ReadAll(openStream)
	_ = openStream.Close()
	abortRaw, err := os.ReadFile(abortLog)
	if err != nil {
		t.Fatalf("ReadFile(abortLog): %v", err)
	}
	if strings.Contains(string(abortRaw), "PROCESS_CLEAN_EXIT") {
		t.Fatalf("expected forced abort when closing DriverSet with active immediate stream, got log:\n%s", string(abortRaw))
	}
}
