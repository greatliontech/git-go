//go:build gitgo_oracle

package filterproto_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
)

const helperModeEnv = "GITGO_TEST_FILTERPROTO_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperModeEnv) == "1" {
		runOracleFilterHelper()
		return
	}
	os.Exit(m.Run())
}

func helperRot13(in []byte) []byte {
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

func runOracleFilterHelper() {
	logPath := os.Getenv("GITGO_FILTER_LOG")
	enableDelay := os.Getenv("GITGO_FILTER_DELAY") == "1"

	appendLog := func(line string) {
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

	appendLog("START")

	type delayedBlob struct {
		pollsLeft int
		data      []byte
		ready     bool
	}
	var mu sync.Mutex
	delayed := make(map[string]*delayedBlob)

	filterFn := func(_ context.Context, req filterproto.ServerRequest, content io.Reader) (filterproto.Response, error) {
		body, err := io.ReadAll(content)
		if err != nil {
			return filterproto.Response{}, err
		}

		var metaParts []string
		if !req.Metadata.Ref.IsZero() {
			metaParts = append(metaParts, "ref="+req.Metadata.Ref.String())
		}
		if !req.Metadata.Treeish.IsAbsent() {
			metaParts = append(metaParts, "treeish="+req.Metadata.Treeish.String())
		}
		if !req.Metadata.Blob.IsAbsent() {
			metaParts = append(metaParts, "blob="+req.Metadata.Blob.String())
		}
		appendLog(fmt.Sprintf("REQ dir=%s path=%s delay=%v len=%d meta=[%s]",
			req.Direction, req.Pathname, req.CanDelay, len(body), strings.Join(metaParts, " ")))

		if strings.HasSuffix(req.Pathname, "crash.rot") {
			os.Exit(2)
		}
		if strings.HasSuffix(req.Pathname, "error.rot") {
			return filterproto.Response{Status: filterproto.StatusError}, nil
		}
		if strings.HasSuffix(req.Pathname, "abort.rot") {
			return filterproto.Response{Status: filterproto.StatusAbort}, nil
		}

		mu.Lock()
		defer mu.Unlock()

		if req.Direction == filterproto.DirectionSmudge {
			if item, ok := delayed[req.Pathname]; ok && !req.CanDelay {
				delete(delayed, req.Pathname)
				return filterproto.Response{
					Status:  filterproto.StatusSuccess,
					Content: bytes.NewReader(item.data),
				}, nil
			}
			if enableDelay && req.CanDelay && strings.Contains(req.Pathname, "delay") {
				polls := 1
				if strings.Contains(req.Pathname, "delay2") {
					polls = 2
				}
				delayed[req.Pathname] = &delayedBlob{
					pollsLeft: polls,
					data:      helperRot13(body),
				}
				return filterproto.Response{Status: filterproto.StatusDelayed}, nil
			}
		}

		return filterproto.Response{
			Status:  filterproto.StatusSuccess,
			Content: bytes.NewReader(helperRot13(body)),
		}, nil
	}

	listFn := func(_ context.Context) ([]string, filterproto.ResponseStatus, error) {
		mu.Lock()
		defer mu.Unlock()

		var readyPaths []string
		for {
			keys := make([]string, 0, len(delayed))
			for k := range delayed {
				keys = append(keys, k)
			}
			// Sort in reverse order to exercise out-of-order delayed blob delivery.
			slices.Sort(keys)
			slices.Reverse(keys)

			waitable := 0
			for _, k := range keys {
				item := delayed[k]
				if item.ready {
					continue
				}
				item.pollsLeft--
				if item.pollsLeft <= 0 {
					item.ready = true
					readyPaths = append(readyPaths, k)
				} else {
					waitable++
				}
			}
			if len(readyPaths) > 0 || waitable == 0 {
				break
			}
		}
		appendLog(fmt.Sprintf("LIST ready=[%s]", strings.Join(readyPaths, ",")))
		return readyPaths, filterproto.StatusSuccess, nil
	}

	caps := filterproto.CapClean | filterproto.CapSmudge
	var handler filterproto.Handler = filterproto.HandlerFunc(filterFn)
	if enableDelay {
		caps |= filterproto.CapDelay
		dh, err := filterproto.NewDelayHandler(filterFn, listFn)
		if err != nil {
			os.Exit(3)
		}
		handler = dh
	}

	err := filterproto.Serve(context.Background(), os.Stdin, os.Stdout, handler, filterproto.ServerOptions{
		Capabilities: caps,
	})
	appendLog("STOP")
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func shellQuotePath(p string) string {
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

func TestOracleNativeGitInvokesFilterProtoServer(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-packets",
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-request",
		"REQ-content-filter-process-response",
		"REQ-content-filter-process-status-fields",
		"REQ-content-filter-process-status",
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-routing",
		"REQ-content-filter-delay-list",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	processCmd := shellQuotePath(exe)

	for _, hashFormat := range []string{"sha1", "sha256"} {
		repoDir := filepath.Join(t.TempDir(), "repo-"+hashFormat)
		logFile := filepath.Join(t.TempDir(), "filter-"+hashFormat+".log")
		h.Run(ctx, "", "init", "--object-format="+hashFormat, "--initial-branch=main", repoDir)

		if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("*.rot filter=rot\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		plainText := []byte("Hello Native Git Filter Protocol!\nLine two.\n")
		delay1Text := []byte("First delayed payload content\n")
		delay2Text := []byte("Second delayed payload content (two polls)\n")

		if err := os.WriteFile(filepath.Join(repoDir, "imm.rot"), plainText, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "empty.rot"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "a-delay2.rot"), delay2Text, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "b-delay1.rot"), delay1Text, 0o600); err != nil {
			t.Fatal(err)
		}

		filterCfgs := map[string]string{
			"filter.rot.process":  processCmd,
			"filter.rot.required": "true",
		}
		filterEnv := map[string]string{
			helperModeEnv:        "1",
			"GITGO_FILTER_DELAY": "1",
			"GITGO_FILTER_LOG":   logFile,
		}

		// 1. Inbound `git add .` exercises clean conversion on our filterproto.Serve process.
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Configs:  filterCfgs,
			ExtraEnv: filterEnv,
			Args:     []string{"add", "."},
		})
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Configs:  filterCfgs,
			ExtraEnv: filterEnv,
			Args:     []string{"commit", "-m", "add filtered files"},
		})

		storedImm := h.Run(ctx, repoDir, "cat-file", "blob", ":imm.rot")
		if !bytes.Equal(storedImm, helperRot13(plainText)) {
			t.Fatalf("[%s] stored clean blob = %q, want %q", hashFormat, storedImm, helperRot13(plainText))
		}
		storedEmpty := h.Run(ctx, repoDir, "cat-file", "blob", ":empty.rot")
		if len(storedEmpty) != 0 {
			t.Fatalf("[%s] stored empty blob len = %d, want 0", hashFormat, len(storedEmpty))
		}

		commitOID := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
		immBlobOID := h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD:imm.rot")

		// 2. Outbound `git reset --hard HEAD` after removing files exercises checkout metadata
		// (`ref=`, `treeish=`, `blob=`) AND multi-round out-of-order delayed smudge!
		_ = os.Remove(logFile)
		for _, f := range []string{"imm.rot", "empty.rot", "a-delay2.rot", "b-delay1.rot"} {
			if err := os.Remove(filepath.Join(repoDir, f)); err != nil {
				t.Fatal(err)
			}
		}

		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Configs:  filterCfgs,
			ExtraEnv: filterEnv,
			Args:     []string{"reset", "--hard", "HEAD"},
		})

		for _, check := range []struct {
			name string
			want []byte
		}{
			{"imm.rot", plainText},
			{"empty.rot", nil},
			{"a-delay2.rot", delay2Text},
			{"b-delay1.rot", delay1Text},
		} {
			got, rErr := os.ReadFile(filepath.Join(repoDir, check.name))
			if rErr != nil {
				t.Fatalf("[%s] read smudged %s: %v", hashFormat, check.name, rErr)
			}
			if !bytes.Equal(got, check.want) {
				t.Fatalf("[%s] smudged %s = %q, want %q", hashFormat, check.name, got, check.want)
			}
		}

		logRaw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatalf("[%s] read filter log: %v", hashFormat, err)
		}
		logText := string(logRaw)
		wantMeta := fmt.Sprintf("path=imm.rot delay=true len=%d meta=[ref=refs/heads/main treeish=%s blob=%s]",
			len(plainText), commitOID, immBlobOID)
		if !strings.Contains(logText, wantMeta) {
			t.Fatalf("[%s] filter log missing expected checkout metadata %q:\n%s", hashFormat, wantMeta, logText)
		}
		if !strings.Contains(logText, "LIST ready=[b-delay1.rot]") || !strings.Contains(logText, "LIST ready=[a-delay2.rot]") {
			t.Fatalf("[%s] filter log missing out-of-order delayed LIST batches:\n%s", hashFormat, logText)
		}

		// 3. Required filter status=error and status=abort fail `git add`.
		if err := os.WriteFile(filepath.Join(repoDir, "error.rot"), []byte("bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, addErr := h.Execute(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Configs:  filterCfgs,
			ExtraEnv: filterEnv,
			Args:     []string{"add", "error.rot"},
		}); addErr == nil {
			t.Fatalf("[%s] expected git add error.rot with required=true to fail", hashFormat)
		}

		// Optional filter status=abort leaves process running without restarting while
		// passing through remaining files in that direction!
		_ = os.Remove(logFile)
		if err := os.WriteFile(filepath.Join(repoDir, "abort.rot"), []byte("raw-abort"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "z-after-abort.rot"), []byte("raw-after"), 0o600); err != nil {
			t.Fatal(err)
		}
		optCfgs := map[string]string{
			"filter.rot.process":  processCmd,
			"filter.rot.required": "false",
		}
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      repoDir,
			Configs:  optCfgs,
			ExtraEnv: filterEnv,
			Args:     []string{"add", "abort.rot", "z-after-abort.rot"},
		})
		gotPassthrough := h.Run(ctx, repoDir, "cat-file", "blob", ":z-after-abort.rot")
		if string(gotPassthrough) != "raw-after" {
			t.Fatalf("[%s] after abort passthrough = %q, want raw-after", hashFormat, gotPassthrough)
		}
		abortLogRaw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(abortLogRaw), "START") != 1 {
			t.Fatalf("[%s] expected single helper process across status=abort:\n%s", hashFormat, string(abortLogRaw))
		}
	}
}

func TestOracleFilterProtoClientAgainstSubprocessHelper(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-process-handshake",
		"REQ-content-filter-process-broken",
		"REQ-content-filter-delay",
		"REQ-content-filter-delay-concurrent",
		"REQ-content-filter-delay-routing",
	)

	// Ensure oracle git pin check runs so this test participates in strict oracle admission.
	_ = testoracle.RequireGit(t)

	ctx := context.Background()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	var starts atomic.Int32
	cli, err := filterproto.NewClient(filterproto.DialerFunc(func(dCtx context.Context) (filterproto.Conn, error) {
		starts.Add(1)
		cmd := exec.CommandContext(dCtx, exe)
		cmd.Env = []string{
			helperModeEnv + "=1",
			"GITGO_FILTER_DELAY=1",
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			_ = stdout.Close()
			return nil, err
		}
		return filterproto.NewStreamConn(stdout, stdin, func() error {
			_ = stdin.Close()
			_ = stdout.Close()
			_ = cmd.Wait()
			return nil
		}), nil
	}), filterproto.ClientOptions{
		Driver:       "subproc-rot",
		Capabilities: filterproto.AllCapabilities,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	blobID, err := object.ParseID(object.SHA1, "abcdef0123456789abcdef0123456789abcdef01")
	if err != nil {
		t.Fatal(err)
	}

	s1, d1, err := cli.Start(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "first-delay2.rot",
		Metadata:  filterproto.CheckoutMetadata{Ref: reference.MustNewName("refs/heads/main"), Blob: blobID},
		CanDelay:  true,
	}, strings.NewReader("Alpha Bravo"))
	if err != nil || !d1 {
		t.Fatalf("Start(first-delay2.rot) = (%v, %v)", d1, err)
	}

	s2, d2, err := cli.Start(ctx, filterproto.Request{
		Direction: filterproto.DirectionSmudge,
		Pathname:  "second-delay1.rot",
		CanDelay:  true,
	}, strings.NewReader("Charlie Delta"))
	if err != nil || !d2 {
		t.Fatalf("Start(second-delay1.rot) = (%v, %v)", d2, err)
	}

	var wg sync.WaitGroup
	var out1, out2 []byte
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		out1, err1 = io.ReadAll(s1)
		_ = s1.Close()
	}()
	go func() {
		defer wg.Done()
		out2, err2 = io.ReadAll(s2)
		_ = s2.Close()
	}()
	wg.Wait()

	if err1 != nil || !bytes.Equal(out1, helperRot13([]byte("Alpha Bravo"))) {
		t.Fatalf("out1 = (%q, %v)", out1, err1)
	}
	if err2 != nil || !bytes.Equal(out2, helperRot13([]byte("Charlie Delta"))) {
		t.Fatalf("out2 = (%q, %v)", out2, err2)
	}
	if err := cli.DrainDelayed(ctx); err != nil {
		t.Fatalf("DrainDelayed: %v", err)
	}
	if starts.Load() != 1 {
		t.Fatalf("starts = %d, want 1", starts.Load())
	}

	// Crashing subprocess fails that invocation and restarts cleanly on the next call!
	_, crashErr := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "crash.rot",
	}, strings.NewReader("boom"))
	var ferr *filterproto.FilterError
	if !errors.As(crashErr, &ferr) || ferr.Reason != filterproto.FailureProcessBroken {
		t.Fatalf("crash.rot = %v, want FailureProcessBroken", crashErr)
	}

	rcRecovered, err := cli.Convert(ctx, filterproto.Request{
		Direction: filterproto.DirectionClean,
		Pathname:  "recovered.rot",
	}, strings.NewReader("Echo Foxtrot"))
	if err != nil {
		t.Fatalf("Convert after subprocess crash: %v", err)
	}
	gotRec, err := io.ReadAll(rcRecovered)
	_ = rcRecovered.Close()
	if err != nil || !bytes.Equal(gotRec, helperRot13([]byte("Echo Foxtrot"))) {
		t.Fatalf("recovered = (%q, %v)", gotRec, err)
	}
	if starts.Load() != 2 {
		t.Fatalf("starts after crash recovery = %d, want 2", starts.Load())
	}
}
