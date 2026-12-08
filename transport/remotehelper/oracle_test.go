//go:build gitgo_oracle

package remotehelper_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/stipulator/stipulate"
)

type oracleLockedBuf struct {
	mu  *sync.Mutex
	buf bytes.Buffer
}

func (b *oracleLockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

type oracleHelperProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	mu     *sync.Mutex
	stderr *oracleLockedBuf
	once   sync.Once
	waited bool
	code   int
	wErr   error
}

func (p *oracleHelperProc) Stdin() io.WriteCloser { return p.stdin }
func (p *oracleHelperProc) Stdout() io.ReadCloser { return p.stdout }
func (p *oracleHelperProc) Stderr() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.stderr.buf.Bytes())
}
func (p *oracleHelperProc) Wait() (int, error) {
	p.once.Do(func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		p.waited = true
		p.mu.Unlock()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				p.code = ee.ExitCode()
				return
			}
			p.code = -1
			p.wErr = err
		}
	})
	return p.code, p.wErr
}
func (p *oracleHelperProc) Close() error {
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	p.mu.Lock()
	alreadyWaited := p.waited
	p.mu.Unlock()
	if !alreadyWaited && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_, _ = p.Wait()
	return nil
}

func newOracleProcessStreamer(helperDir, oracleGit string, extraEnv ...string) transport.ProcessStreamer {
	return transport.ProcessStreamerFunc(func(ctx context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
		binPath := filepath.Join(helperDir, req.Program)
		cmd := exec.CommandContext(ctx, binPath, req.Args...)
		cmd.Dir = req.WorkingDir
		env := append([]string{"ORACLE_GIT=" + oracleGit}, req.Env...)
		env = append(env, extraEnv...)
		cmd.Env = env

		inPipe, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		outPipe, err := cmd.StdoutPipe()
		if err != nil {
			_ = inPipe.Close()
			return nil, err
		}
		mu := &sync.Mutex{}
		errBuf := &oracleLockedBuf{mu: mu}
		cmd.Stderr = errBuf
		if err := cmd.Start(); err != nil {
			_ = inPipe.Close()
			_ = outPipe.Close()
			return nil, err
		}
		return &oracleHelperProc{
			cmd:    cmd,
			stdin:  inPipe,
			stdout: outPipe,
			mu:     mu,
			stderr: errBuf,
		}, nil
	})
}

type dirMarksAuth struct {
	root string
}

func (a *dirMarksAuth) ResolveMarksPath(_ context.Context, advertisedPath string, _ bool) (string, string, error) {
	clean := filepath.Clean(advertisedPath)
	if !filepath.IsAbs(clean) {
		clean = filepath.Join(a.root, clean)
	}
	return clean, clean, nil
}

func (a *dirMarksAuth) LoadMarks(_ context.Context, resolvedKey string, format object.Format) (map[uint64]object.ID, bool, error) {
	raw, err := os.ReadFile(resolvedKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return make(map[uint64]object.ID), true, nil
	}
	m, err := fastimport.ParseMarks(format, raw)
	if err != nil {
		return nil, false, err
	}
	return m, true, nil
}

func (a *dirMarksAuth) SaveMarks(_ context.Context, resolvedKey string, _ object.Format, marks map[uint64]object.ID) error {
	if err := os.MkdirAll(filepath.Dir(resolvedKey), 0o755); err != nil {
		return err
	}
	return os.WriteFile(resolvedKey, fastimport.FormatMarks(marks), 0o644)
}

type realDirQuarantineSession struct {
	workDir    string
	realObjDir string
	privGitDir string
	quarObjDir string
	format     object.Format
}

func openRealDirQuarantine(t *testing.T, workDir, realGitDir string, format object.Format) *realDirQuarantineSession {
	t.Helper()
	privDir, err := os.MkdirTemp(t.TempDir(), "priv-view-*")
	if err != nil {
		t.Fatal(err)
	}
	quarObjs := filepath.Join(privDir, "quarantine-objects")
	if err := os.MkdirAll(filepath.Join(quarObjs, "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(quarObjs, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	realObjs := filepath.Join(realGitDir, "objects")
	if err := os.WriteFile(filepath.Join(quarObjs, "info", "alternates"), []byte(realObjs+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(privDir, "objects", "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(privDir, "objects", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(privDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgContent := "[core]\n\trepositoryformatversion = 0\n\tbare = true\n"
	if format == object.SHA256 {
		cfgContent = "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectformat = sha256\n"
	}
	if err := os.WriteFile(filepath.Join(privDir, "config"), []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}
	return &realDirQuarantineSession{
		workDir:    workDir,
		realObjDir: realObjs,
		privGitDir: privDir,
		quarObjDir: quarObjs,
		format:     format,
	}
}

func (s *realDirQuarantineSession) WorkingDir() string    { return s.workDir }
func (s *realDirQuarantineSession) PrivateGitDir() string { return s.privGitDir }
func (s *realDirQuarantineSession) Environment(baseEnv []string) []string {
	out := slices.Clone(baseEnv)
	out = append(out,
		"GIT_DIR="+s.privGitDir,
		"GIT_COMMON_DIR="+s.privGitDir,
		"GIT_OBJECT_DIRECTORY="+s.quarObjDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+s.realObjDir,
		"GIT_QUARANTINE_PATH="+s.quarObjDir,
		"GIT_SHALLOW_FILE="+filepath.Join(s.privGitDir, "shallow"),
	)
	return out
}

func (s *realDirQuarantineSession) InspectReceipt(_ context.Context, _ remotehelper.VerificationBounds) (remotehelper.DirectoryQuarantineReceipt, error) {
	var rec remotehelper.DirectoryQuarantineReceipt
	packDir := filepath.Join(s.quarObjDir, "pack")
	entries, err := os.ReadDir(packDir)
	if err == nil {
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".pack") {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), ".pack")
			pBytes, pErr := os.ReadFile(filepath.Join(packDir, e.Name()))
			if pErr != nil {
				return rec, pErr
			}
			idxPath := filepath.Join(packDir, stem+".idx")
			idxBytes, idxErr := os.ReadFile(idxPath)
			_, promErr := os.Stat(filepath.Join(packDir, stem+".promisor"))
			var idxSlice []byte
			if idxErr == nil {
				idxSlice = idxBytes
				if idxSlice == nil {
					idxSlice = []byte{}
				}
			}
			rec.Packs = append(rec.Packs, remotehelper.QuarantinePackItem{
				Stem:     stem,
				PackPath: filepath.Join("pack", e.Name()),
				IdxPath:  filepath.Join("pack", stem+".idx"),
				Pack:     bytes.NewReader(pBytes),
				PackSize: int64(len(pBytes)),
				IdxBytes: idxSlice,
				Promisor: promErr == nil,
			})
		}
	}
	return rec, nil
}

func (s *realDirQuarantineSession) ApplyConfigChanges(_ context.Context) ([]remotehelper.HelperConfigChange, error) {
	return nil, nil
}

func (s *realDirQuarantineSession) Discard() error {
	return os.RemoveAll(s.privGitDir)
}

func TestOracleRemoteHelperTestgitImportExportAndPackFetchPush(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-helper-native",
		"REQ-transport-helper-import-command",
		"REQ-transport-helper-import-quarantine",
		"REQ-transport-helper-export-command",
		"REQ-transport-helper-export-options",
		"REQ-transport-helper-receipt-verify",
		"REQ-transport-helper-push-send",
		"REQ-transport-helper-push-report",
		"REQ-transport-helper-private-update",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	helperBinDir := filepath.Join(t.TempDir(), "helpers")
	if err := os.MkdirAll(helperBinDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Write `git-remote-testgit` helper script invoking pinned `$ORACLE_GIT` fast-export / fast-import.
	testgitScript := `#!/bin/sh
set -e
alias="$1"
url="$2"
dir="$GIT_DIR/testgit/$alias"
mkdir -p "$dir"
gitmarks="$dir/git.marks"
testgitmarks="$dir/testgit.marks"
test -e "$gitmarks" || : >"$gitmarks"
test -e "$testgitmarks" || : >"$testgitmarks"

rem_git="$url/.git"
force=""
object_format=""

while IFS= read -r line; do
	case "$line" in
	capabilities)
		echo "import"
		echo "export"
		echo "refspec refs/heads/*:refs/testgit/$alias/heads/*"
		echo "refspec refs/tags/*:refs/testgit/$alias/tags/*"
		echo "*import-marks $gitmarks"
		echo "*export-marks $gitmarks"
		echo "signed-tags"
		echo "option"
		echo "object-format"
		echo ""
		;;
	list)
		if [ -n "$object_format" ]; then
			fmt=$("$ORACLE_GIT" --git-dir="$rem_git" rev-parse --show-object-format=storage)
			echo ":object-format $fmt"
		fi
		"$ORACLE_GIT" --git-dir="$rem_git" for-each-ref --format='? %(refname)' refs/heads/ refs/tags/
		head=$("$ORACLE_GIT" --git-dir="$rem_git" symbolic-ref HEAD)
		echo "@$head HEAD"
		echo ""
		;;
	import\ *)
		refs="${line#import }"
		while IFS= read -r nextline; do
			[ -z "$nextline" ] && break
			refs="$refs ${nextline#import }"
		done
		echo "feature import-marks=$gitmarks"
		echo "feature export-marks=$gitmarks"
		echo "feature done"
		"$ORACLE_GIT" --git-dir="$rem_git" fast-export \
			"--refspec=refs/heads/*:refs/testgit/$alias/heads/*" \
			"--refspec=refs/tags/*:refs/testgit/$alias/tags/*" \
			"--import-marks=$testgitmarks" \
			"--export-marks=$testgitmarks" \
			$refs
		echo "done"
		;;
	export)
		before=$("$ORACLE_GIT" --git-dir="$rem_git" for-each-ref --format=' %(refname) %(objectname) ')
		"$ORACLE_GIT" --git-dir="$rem_git" fast-import \
			${force:+--force} \
			"--import-marks=$testgitmarks" \
			"--export-marks=$testgitmarks" \
			--quiet
		"$ORACLE_GIT" --git-dir="$rem_git" for-each-ref --format='%(refname) %(objectname)' |
		while read -r ref oid; do
			case "$before" in
			*" $ref $oid "*) continue ;;
			esac
			if [ "$REJECT_REF" = "$ref" ]; then
				echo "error $ref \"rejected by policy\""
			else
				echo "ok $ref"
			fi
		done
		echo ""
		;;
	option\ *)
		rest="${line#option }"
		opt="${rest%% *}"
		val="${rest#* }"
		case "$opt" in
		force)
			[ "$val" = "true" ] && force="true" || force=""
			echo "ok"
			;;
		object-format)
			[ "$val" = "true" ] && object_format="true" || object_format=""
			echo "ok"
			;;
		*)
			echo "unsupported"
			;;
		esac
		;;
	"")
		exit 0
		;;
	esac
done
`
	if err := os.WriteFile(filepath.Join(helperBinDir, "git-remote-testgit"), []byte(testgitScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. Write `git-remote-packhelper` fetch/push-only helper script invoking pinned `$ORACLE_GIT` pack-objects / index-pack!
	packHelperScript := `#!/bin/sh
set -e
url="$2"
rem_git="$url/.git"
object_format=""
cas_expect=""

rem_git_cmd() {
	env -u GIT_DIR -u GIT_COMMON_DIR -u GIT_OBJECT_DIRECTORY -u GIT_ALTERNATE_OBJECT_DIRECTORIES -u GIT_QUARANTINE_PATH -u GIT_SHALLOW_FILE \
		"$ORACLE_GIT" --git-dir="$rem_git" "$@"
}

while IFS= read -r line; do
	case "$line" in
	capabilities)
		echo "fetch"
		echo "push"
		echo "option"
		echo "check-connectivity"
		echo "object-format"
		echo "refspec refs/heads/*:refs/remotes/packhelper/*"
		echo ""
		;;
	list|"list for-push")
		if [ -n "$object_format" ]; then
			fmt=$(rem_git_cmd rev-parse --show-object-format=storage)
			echo ":object-format $fmt"
		fi
		rem_git_cmd for-each-ref --format='%(objectname) %(refname)' refs/heads/ refs/tags/
		head=$(rem_git_cmd symbolic-ref HEAD)
		echo "@$head HEAD"
		echo ""
		;;
	fetch\ *)
		oids="${line#fetch }"
		oids="${oids%% *}"
		while IFS= read -r fl; do
			[ -z "$fl" ] && break
			oid="${fl#fetch }"
			oid="${oid%% *}"
			oids="$oids $oid"
		done
		pack_tmp="$GIT_OBJECT_DIRECTORY/tmp.pack"
		printf "%s\n" $oids | rem_git_cmd pack-objects --revs --stdout >"$pack_tmp"
		pack_hash=$("$ORACLE_GIT" --git-dir="$GIT_DIR" index-pack --stdin --fix-thin <"$pack_tmp")
		rm -f "$pack_tmp"
		echo "lock $GIT_OBJECT_DIRECTORY/pack/pack-$pack_hash.keep"
		echo "connectivity-ok"
		echo ""
		;;
	push\ *)
		specs="${line#push }"
		while IFS= read -r pl; do
			[ -z "$pl" ] && break
			specs="$specs
${pl#push }"
		done
		printf "%s\n" "$specs" | while IFS= read -r sp; do
			[ -z "$sp" ] && continue
			force_p=""
			case "$sp" in
			+*) force_p="1"; sp="${sp#+}" ;;
			esac
			src="${sp%%:*}"
			dst="${sp#*:}"
			if [ "$REJECT_REF" = "$dst" ]; then
				echo "error $dst \"non-fast forward\""
				continue
			fi
			if [ -z "$src" ]; then
				rem_git_cmd update-ref -d "$dst"
				echo "ok $dst"
			else
				printf "%s\n" "$src" | "$ORACLE_GIT" --git-dir="$GIT_DIR" pack-objects --revs --stdout |
					rem_git_cmd unpack-objects -q
				rem_git_cmd update-ref "$dst" "$src"
				if [ -n "$force_p" ]; then
					echo "ok $dst \"forced update\""
				else
					echo "ok $dst"
				fi
			fi
		done
		echo ""
		;;
	option\ *)
		rest="${line#option }"
		opt="${rest%% *}"
		val="${rest#* }"
		case "$opt" in
		object-format)
			object_format="1"
			echo "ok"
			;;
		check-connectivity|cas)
			echo "ok"
			;;
		*)
			echo "unsupported"
			;;
		esac
		;;
	"")
		exit 0
		;;
	esac
done
`
	if err := os.WriteFile(filepath.Join(helperBinDir, "git-remote-packhelper"), []byte(packHelperScript), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, fmtSpec := range []object.Format{object.SHA1, object.SHA256} {
		baseDir := t.TempDir()
		serverDir := filepath.Join(baseDir, "server")
		clientDir := filepath.Join(baseDir, "client")

		h.Run(ctx, "", "init", "--object-format="+fmtSpec.String(), "--initial-branch=main", serverDir)
		h.Run(ctx, serverDir, "config", "user.name", "Oracle Author")
		h.Run(ctx, serverDir, "config", "user.email", "oracle@example.com")
		if err := os.WriteFile(filepath.Join(serverDir, "readme.txt"), []byte("hello oracle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, serverDir, "add", "readme.txt")
		h.Run(ctx, serverDir, "commit", "-m", "initial")
		h.Run(ctx, serverDir, "tag", "v1.0")
		serverMainHex := strings.TrimSpace(string(h.Run(ctx, serverDir, "rev-parse", "refs/heads/main")))
		serverMainID, err := object.ParseID(fmtSpec, serverMainHex)
		if err != nil {
			t.Fatal(err)
		}

		h.Run(ctx, "", "init", "--bare", "--object-format="+fmtSpec.String(), "--initial-branch=main", clientDir)

		// --- Part A: `git-remote-testgit` (`import` + `export` + forced update + deletion + partial rejection) ---
		memObjs := newMemObjStore(fmtSpec)
		memRefs := newMemRefStore()
		marksAuth := &dirMarksAuth{root: clientDir}

		impOpts := remotehelper.DefaultTransferFetchOptions()
		impOpts.Destination = "testgit::" + serverDir
		impOpts.SchemePolicy = transport.AllowSchemes("testgit")
		impOpts.Helper.RemoteName = "origin"
		impOpts.Helper.WorkingDir = clientDir
		impOpts.Helper.GitDir = clientDir
		impOpts.Helper.LocalReferences = memRefs
		impOpts.Helper.Updater = memRefs
		impOpts.Helper.Marks = marksAuth
		impOpts.Helper.Authorizer = allowAllPrograms()
		impOpts.Helper.Streamer = newOracleProcessStreamer(helperBinDir, h.Binary())
		impOpts.Fetch.Format = fmtSpec
		impOpts.Fetch.Objects = memObjs
		impOpts.Fetch.Persister = memObjs
		impOpts.Fetch.WantRefs = []reference.Name{
			reference.MustNewName("HEAD"),
			reference.MustNewName("refs/tags/v1.0"),
		}

		impRes, err := remotehelper.Fetch(ctx, impOpts)
		if err != nil {
			t.Fatalf("[%s] testgit import Fetch: %v", fmtSpec, err)
		}
		if impRes.Client.WantedRefs[reference.MustNewName("HEAD")] != serverMainID {
			t.Fatalf("[%s] imported HEAD = %s, want %s", fmtSpec, impRes.Client.WantedRefs[reference.MustNewName("HEAD")], serverMainID)
		}

		// Create new commit + branch + amended forced branch in `memObjs` and `export` back to `serverDir`!
		origCmObj, err := memObjs.Object(ctx, serverMainID)
		if err != nil {
			t.Fatal(err)
		}
		origCm := object.BindReader(origCmObj, memObjs).(object.Commit)
		nextCm := putCommitWithFile(ctx, memObjs, "readme.txt", "updated via export\n", []object.Commit{origCm}, "second\n")
		featCm := putCommitWithFile(ctx, memObjs, "feat.txt", "feature\n", []object.Commit{origCm}, "feature\n")

		expOpts := remotehelper.DefaultTransferPushOptions()
		expOpts.Destination = "testgit::" + serverDir
		expOpts.SchemePolicy = transport.AllowSchemes("testgit")
		expOpts.Helper = impOpts.Helper
		expOpts.Push.Format = fmtSpec
		expOpts.Push.Objects = memObjs
		expOpts.Push.Commands = []transport.ClientPushCommand{
			{Ref: reference.MustNewName("refs/heads/main"), NewID: nextCm.ID()},
			{Ref: reference.MustNewName("refs/heads/feat"), NewID: featCm.ID()},
		}
		if _, err := remotehelper.Push(ctx, expOpts); err != nil {
			t.Fatalf("[%s] testgit export Push: %v", fmtSpec, err)
		}
		gotMainAfter := strings.TrimSpace(string(h.Run(ctx, serverDir, "rev-parse", "refs/heads/main")))
		gotFeatAfter := strings.TrimSpace(string(h.Run(ctx, serverDir, "rev-parse", "refs/heads/feat")))
		if gotMainAfter != nextCm.ID().String() || gotFeatAfter != featCm.ID().String() {
			t.Fatalf("[%s] server refs after export = (%s, %s), want (%s, %s)", fmtSpec, gotMainAfter, gotFeatAfter, nextCm.ID(), featCm.ID())
		}

		// Forced non-fast-forward update on `refs/heads/feat` + delete `refs/heads/feat`!
		forcedCm := putCommitWithFile(ctx, memObjs, "feat.txt", "rewritten\n", []object.Commit{origCm}, "rewritten\n")
		expForce := expOpts
		expForce.Push.Helper.ForcedRefs = []reference.Name{reference.MustNewName("refs/heads/feat")}
		expForce.Push.Commands = []transport.ClientPushCommand{
			{Ref: reference.MustNewName("refs/heads/feat"), NewID: forcedCm.ID()},
		}
		if _, err := remotehelper.Push(ctx, expForce); err != nil {
			t.Fatalf("[%s] testgit forced export Push: %v", fmtSpec, err)
		}
		if got := strings.TrimSpace(string(h.Run(ctx, serverDir, "rev-parse", "refs/heads/feat"))); got != forcedCm.ID().String() {
			t.Fatalf("[%s] server feat after force export = %s, want %s", fmtSpec, got, forcedCm.ID())
		}

		expDel := expOpts
		expDel.Push.Commands = []transport.ClientPushCommand{
			{Ref: reference.MustNewName("refs/heads/feat"), Delete: true},
		}
		if _, err := remotehelper.Push(ctx, expDel); err != nil {
			t.Fatalf("[%s] testgit delete export Push: %v", fmtSpec, err)
		}

		// --- Part B: Fetch/Push-only pack helper (`fetch` + `push` + partial rejection) ---
		packClientDir := filepath.Join(baseDir, "pack-client")
		h.Run(ctx, "", "init", "--bare", "--object-format="+fmtSpec.String(), "--initial-branch=main", packClientDir)
		packLocalObjs := newMemObjStore(fmtSpec)
		packLocalRefs := newMemRefStore()

		pfOpts := remotehelper.DefaultTransferFetchOptions()
		pfOpts.Destination = "packhelper::" + serverDir
		pfOpts.SchemePolicy = transport.AllowSchemes("packhelper")
		pfOpts.Helper.RemoteName = "origin"
		pfOpts.Helper.WorkingDir = packClientDir
		pfOpts.Helper.GitDir = packClientDir
		pfOpts.Helper.LocalReferences = packLocalRefs
		pfOpts.Helper.Updater = packLocalRefs
		pfOpts.Helper.Authorizer = allowAllPrograms()
		pfOpts.Helper.Streamer = newOracleProcessStreamer(helperBinDir, h.Binary())
		pfOpts.Helper.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(func(_ context.Context, _ remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
			return openRealDirQuarantine(t, packClientDir, packClientDir, fmtSpec), nil
		})
		pfOpts.Fetch.Format = fmtSpec
		pfOpts.Fetch.Objects = packLocalObjs
		pfOpts.Fetch.Persister = packLocalObjs
		pfOpts.Fetch.Publisher = packLocalObjs
		pfOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("HEAD")}

		pfRes, err := remotehelper.Fetch(ctx, pfOpts)
		if err != nil {
			t.Fatalf("[%s] packhelper Fetch: %v", fmtSpec, err)
		}
		if hasNext, _ := packLocalObjs.Has(ctx, nextCm.ID()); !hasNext || !pfRes.ConnectivityOK {
			t.Fatalf("[%s] expected nextCm promoted from quarantine pack and ConnectivityOK=true", fmtSpec)
		}

		// Stage a new commit into `packClientDir` via `$ORACLE_GIT` so `packhelper` push can read it via alternate, plus into `packLocalObjs`!
		newBranchHex := strings.TrimSpace(string(h.Run(ctx, serverDir, "commit-tree", "HEAD^{tree}", "-p", nextCm.ID().String(), "-m", "pack-pushed")))
		newBranchID, err := object.ParseID(fmtSpec, newBranchHex)
		if err != nil {
			t.Fatal(err)
		}
		// Copy object into `packClientDir` and `packLocalObjs`.
		rawCommitBytes := h.Run(ctx, serverDir, "cat-file", "commit", newBranchHex)
		cmLazy, err := object.NewLazyObject(newBranchID, object.KindCommit, object.NewBytesContent(rawCommitBytes), packLocalObjs)
		if err != nil {
			t.Fatal(err)
		}
		_ = packLocalObjs.Persist(ctx, cmLazy)
		// Ensure `packClientDir` holds the object graph for `pack-objects` during push.
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:      serverDir,
			Args:     []string{"push", packClientDir, nextCm.ID().String() + ":refs/heads/base"},
			ExtraEnv: map[string]string{"GIT_ALLOW_PROTOCOL": "file"},
		})
		h.RunWith(ctx, testoracle.RunRequest{
			Dir:   packClientDir,
			Args:  []string{"hash-object", "-w", "-t", "commit", "--stdin"},
			Stdin: rawCommitBytes,
		})

		// Partial rejection on push (`refs/heads/good` accepted, `refs/heads/blocked` rejected)!
		ppOpts := remotehelper.DefaultTransferPushOptions()
		ppOpts.Destination = "packhelper::" + serverDir
		ppOpts.SchemePolicy = transport.AllowSchemes("packhelper")
		ppOpts.Helper = pfOpts.Helper
		ppOpts.Helper.Streamer = newOracleProcessStreamer(helperBinDir, h.Binary(), "REJECT_REF=refs/heads/blocked")
		ppOpts.Push.Format = fmtSpec
		ppOpts.Push.Objects = packLocalObjs
		ppOpts.Push.Commands = []transport.ClientPushCommand{
			{Ref: reference.MustNewName("refs/heads/good"), ExpectKind: transport.PushExpectAbsent, NewID: newBranchID},
			{Ref: reference.MustNewName("refs/heads/blocked"), ExpectKind: transport.PushExpectAbsent, NewID: newBranchID},
		}
		ppRes, ppErr := remotehelper.Push(ctx, ppOpts)
		if !errors.Is(ppErr, transport.ErrPushRejected) {
			t.Fatalf("[%s] partial rejection expected ErrPushRejected, got %v", fmtSpec, ppErr)
		}
		if ppRes.Client.Commands[0].State != transport.CommandStateAppliedOrdinary ||
			ppRes.Client.Commands[1].State != transport.CommandStateRejectedBuiltIn {
			t.Fatalf("[%s] unexpected partial push command states: %+v", fmtSpec, ppRes.Client.Commands)
		}
		// Accepted command still updated helper-private ref `refs/remotes/packhelper/good`!
		privGood, lErr := packLocalRefs.Lookup(ctx, reference.MustNewName("refs/remotes/packhelper/good"))
		if lErr != nil || privGood.TargetID() != newBranchID {
			t.Fatalf("[%s] expected private ref for accepted push command, got (%v, %v)", fmtSpec, privGood, lErr)
		}
	}
}
