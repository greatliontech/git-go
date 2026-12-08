//go:build gitgo_oracle

package archive_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleTarByteIdentityZipMetadataAndUploadArchiveInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-tar-identity",
		"REQ-archive-tar-mode",
		"REQ-archive-tar-header",
		"REQ-archive-tar-path",
		"REQ-archive-tar-pax",
		"REQ-archive-tar-global",
		"REQ-archive-tar-padding",
		"REQ-archive-zip-headers",
		"REQ-archive-zip-metadata",
		"REQ-archive-zip-modes",
		"REQ-archive-zip-comment",
		"REQ-archive-native-entries",
		"REQ-archive-native-evidence",
		"REQ-remote-archive-native",
		"REQ-remote-archive-arguments",
		"REQ-remote-archive-ack",
		"REQ-remote-archive-sideband",
		"REQ-remote-archive-terminal",
		"REQ-remote-archive-list",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t, testoracle.WithConfig("protocol.git.allow", "always"))

	for _, fmtSpec := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := filepath.Join(t.TempDir(), "repo-"+fmtSpec.String())
		h.Run(ctx, "", "init", "--object-format="+fmtSpec.String(), "--initial-branch=main", repoDir)

		splittableDir := strings.Repeat("a", 75) + "/" + strings.Repeat("b", 55)
		unsplittableFile := strings.Repeat("x", 125) + ".txt"
		longLinkTarget := strings.Repeat("../deep/", 14) + "target.txt"

		for _, relDir := range []string{splittableDir, "bin", "sub"} {
			if err := os.MkdirAll(filepath.Join(repoDir, relDir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		splittableLeaf := strings.Repeat("c", 55) + ".txt"
		if err := os.WriteFile(filepath.Join(repoDir, splittableDir, splittableLeaf), []byte("splittable-long-path\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, unsplittableFile), []byte("unsplittable-pax-path\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "bin/run.sh"), []byte("#!/bin/sh\necho oracle\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "sub/hello.txt"), []byte("hello from sub\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "sub/backup~1.txt"), []byte("tilde ascii\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(longLinkTarget, filepath.Join(repoDir, "long.lnk")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("sub/hello.txt", filepath.Join(repoDir, "short.lnk")); err != nil {
			t.Fatal(err)
		}

		h.Run(ctx, repoDir, "add", ".")
		h.Run(ctx, repoDir, "commit", "-m", "archive fixture")

		commitHex := strings.TrimSpace(string(h.Run(ctx, repoDir, "rev-parse", "HEAD")))
		commitID, err := object.ParseID(fmtSpec, commitHex)
		if err != nil {
			t.Fatalf("ParseID(%s): %v", commitHex, err)
		}

		// Reconstruct identical objects in our pure Tier 1 memObjectStore.
		memObjs := newMemObjectStore(fmtSpec)
		tree := mustBuildTree(t, memObjs, []treeFileSpec{
			{path: splittableDir + "/" + splittableLeaf, mode: object.ModeRegular, data: []byte("splittable-long-path\n")},
			{path: unsplittableFile, mode: object.ModeRegular, data: []byte("unsplittable-pax-path\n")},
			{path: "bin/run.sh", mode: object.ModeExecutable, data: []byte("#!/bin/sh\necho oracle\n")},
			{path: "sub/hello.txt", mode: object.ModeRegular, data: []byte("hello from sub\n")},
			{path: "sub/backup~1.txt", mode: object.ModeRegular, data: []byte("tilde ascii\n")},
			{path: "long.lnk", mode: object.ModeSymlink, data: []byte(longLinkTarget)},
			{path: "short.lnk", mode: object.ModeSymlink, data: []byte("sub/hello.txt")},
		})

		// Read exact raw commit bytes from native Git so commit ID and committer timestamp match 100%!
		rawCommitBytes := h.Run(ctx, repoDir, "cat-file", "commit", "HEAD")
		storedCmID, err := memObjs.PutRaw(ctx, object.KindCommit, bytes.NewReader(rawCommitBytes))
		if err != nil {
			t.Fatal(err)
		}
		if storedCmID != commitID {
			t.Fatalf("commit ID mismatch: %s != %s", storedCmID, commitID)
		}
		cmObj, err := memObjs.Object(ctx, commitID)
		if err != nil {
			t.Fatal(err)
		}
		cm := cmObj.(object.Commit)

		// 1. Byte-for-byte uncompressed tar comparison: commit archive with `--prefix=pkg-1.0/` and virtual added file!
		oracleTar := h.Run(ctx, repoDir,
			"archive",
			"--format=tar",
			"--prefix=pkg-1.0/",
			"--add-virtual-file=EXTRA.md:extra-payload\n",
			"HEAD",
		)

		var ourTar bytes.Buffer
		genOpts := archive.DefaultGenerateOptions()
		genOpts.Tree = tree
		genOpts.Commit = cm
		genOpts.Objects = memObjs
		genOpts.Output = &ourTar
		genOpts.Format = archive.FormatTar
		genOpts.Prefix = "pkg-1.0/"
		// `--add-virtual-file` is unprefixed (`REQ-archive-extra-virtual`)!
		genOpts.AddedEntries = []archive.AddedEntry{
			{Path: "EXTRA.md", Content: []byte("extra-payload\n"), ApplyPrefix: false},
		}
		if _, err := archive.Generate(ctx, genOpts); err != nil {
			t.Fatalf("Generate(%s): %v", fmtSpec, err)
		}
		if !bytes.Equal(ourTar.Bytes(), oracleTar) {
			t.Fatalf("tar byte mismatch for %s (ours=%d bytes, oracle=%d bytes)", fmtSpec, ourTar.Len(), len(oracleTar))
		}

		// 2. Native profile (`ProfileNative`) byte-for-byte comparison with duplicate + file/descendant added entries!
		oracleNativeTar := h.Run(ctx, repoDir,
			"archive",
			"--format=tar",
			"--add-virtual-file=sub/hello.txt:second-copy\n",
			"--add-virtual-file=sub/hello.txt/under.txt:descendant\n",
			"HEAD",
		)

		var ourNativeTar bytes.Buffer
		natOpts := archive.DefaultGenerateOptions()
		natOpts.Profile = archive.ProfileNative
		natOpts.Tree = tree
		natOpts.Commit = cm
		natOpts.Objects = memObjs
		natOpts.Output = &ourNativeTar
		natOpts.AddedEntries = []archive.AddedEntry{
			{Path: "sub/hello.txt", Content: []byte("second-copy\n")},
			{Path: "sub/hello.txt/under.txt", Content: []byte("descendant\n")},
		}
		if _, err := archive.Generate(ctx, natOpts); err != nil {
			t.Fatalf("Generate(native %s): %v", fmtSpec, err)
		}
		if !bytes.Equal(ourNativeTar.Bytes(), oracleNativeTar) {
			t.Fatalf("native duplicate/descendant tar mismatch for %s (ours=%d, oracle=%d)", fmtSpec, ourNativeTar.Len(), len(oracleNativeTar))
		}

		// 3. Zip metadata, CRC32, modes, 0x5455 mtime, and commit comment comparison!
		oracleZip := h.Run(ctx, repoDir, "archive", "--format=zip", "-0", "HEAD")
		var ourZip bytes.Buffer
		zipOpts := archive.DefaultGenerateOptions()
		zipOpts.Tree = tree
		zipOpts.Commit = cm
		zipOpts.Objects = memObjs
		zipOpts.Output = &ourZip
		zipOpts.Format = archive.FormatZip
		zipOpts.CompressionLevel = opt.Of(0)
		if _, err := archive.Generate(ctx, zipOpts); err != nil {
			t.Fatalf("Generate(zip %s): %v", fmtSpec, err)
		}
		compareZipMetadataWithOracle(t, ourZip.Bytes(), oracleZip)

		// 4. Bidirectional remote `git-upload-archive` wire interop!
		// Direction A: Native `git archive --remote=git://127.0.0.1:<port>/repo.git` -> our `ServeGitTCP` + `ServeUploadArchive`!
		memRefs := newMemRefStore()
		mainVal, _ := reference.NewDirect(commitID)
		headSym, _ := reference.NewSymbolic(reference.MustNewName("refs/heads/main"))
		memRefs.Set("HEAD", headSym)
		memRefs.Set("refs/heads/main", mainVal)

		srvArchiveOpts := archive.DefaultServeArchiveOptions()
		srvArchiveOpts.Format = fmtSpec
		srvArchiveOpts.Objects = memObjs
		srvArchiveOpts.References = memRefs
		srvArchiveOpts.Clock = fixedClock(1700000000)

		daemonOpts := transport.DefaultDaemonOptions()
		daemonOpts.ExportAll = true
		daemonOpts.Services.UploadArchive = transport.DaemonServiceRule{Enabled: true}
		daemonOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, path string) (*transport.DaemonRepository, bool, error) {
			if path == "/repo.git" {
				return &transport.DaemonRepository{
					ExportOK: true,
					Handler:  archive.NewServiceHandler(srvArchiveOpts, nil),
				}, true, nil
			}
			return nil, false, nil
		})

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var acceptWG sync.WaitGroup
		acceptWG.Add(2)
		for range 2 {
			go func() {
				defer acceptWG.Done()
				conn, aErr := ln.Accept()
				if aErr != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_, _ = transport.ServeGitTCP(ctx, conn, conn, daemonOpts, nil)
			}()
		}
		defer func() {
			_ = ln.Close()
			acceptWG.Wait()
		}()

		remoteURL := "git://" + ln.Addr().String() + "/repo.git"
		oracleRemoteList := string(h.Run(ctx, repoDir, "archive", "--remote="+remoteURL, "--list"))
		if strings.TrimSpace(oracleRemoteList) != "tar\ntgz\ntar.gz\nzip" {
			t.Fatalf("unexpected native git archive --remote --list output: %q", oracleRemoteList)
		}
		oracleRemoteTar := h.Run(ctx, repoDir, "archive", "--remote="+remoteURL, "--prefix=pkg-1.0/", "main")
		_ = ln.Close()
		acceptWG.Wait()

		var expectedRemoteTar bytes.Buffer
		remGenOpts := archive.DefaultGenerateOptions()
		remGenOpts.Tree = tree
		remGenOpts.Commit = cm
		remGenOpts.Objects = memObjs
		remGenOpts.Output = &expectedRemoteTar
		remGenOpts.Prefix = "pkg-1.0/"
		if _, err := archive.Generate(ctx, remGenOpts); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(oracleRemoteTar, expectedRemoteTar.Bytes()) {
			t.Fatalf("native client against ServeUploadArchive tar mismatch (%d != %d)", len(oracleRemoteTar), expectedRemoteTar.Len())
		}

		// Direction B: Our `archive.Fetch` & `archive.ListFormats` -> native `git upload-archive <repoDir>`!
		extCarrier := transport.NewExtCarrier(transport.ExtCarrierOptions{
			Authorizer: transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) {
				return true, nil
			}),
			Streamer: newOracleProcessStreamer(h),
		})
		cliOpts := archive.DefaultClientOptions()
		cliOpts.SchemePolicy = transport.AllowAllSchemes()
		cliOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "ext", Carrier: extCarrier})

		extAddr := "ext::" + h.Binary() + " upload-archive " + repoDir
		listRes, err := archive.ListFormats(ctx, extAddr, cliOpts)
		if err != nil {
			t.Fatalf("ListFormats against native git upload-archive: %v", err)
		}
		if !slices.Equal(listRes.Formats, []string{"tar", "tgz", "tar.gz", "zip"}) {
			t.Fatalf("unexpected formats from native upload-archive: %v", listRes.Formats)
		}

		var fromNativeTar bytes.Buffer
		cliOpts.Output = &fromNativeTar
		if _, err := archive.Fetch(ctx, extAddr, cliOpts, archive.RemoteArchiveRequest{
			Treeish: "main",
			Format:  "tar",
			Prefix:  opt.Of("pkg-1.0/"),
		}); err != nil {
			t.Fatalf("Fetch against native git upload-archive: %v", err)
		}
		if !bytes.Equal(fromNativeTar.Bytes(), expectedRemoteTar.Bytes()) {
			t.Fatalf("Archive against native git upload-archive byte mismatch (%d != %d)", fromNativeTar.Len(), expectedRemoteTar.Len())
		}
	}
}

func compareZipMetadataWithOracle(t *testing.T, ours, oracle []byte) {
	t.Helper()
	zrOurs, err := zip.NewReader(bytes.NewReader(ours), int64(len(ours)))
	if err != nil {
		t.Fatalf("ours zip.NewReader: %v", err)
	}
	zrOracle, err := zip.NewReader(bytes.NewReader(oracle), int64(len(oracle)))
	if err != nil {
		t.Fatalf("oracle zip.NewReader: %v", err)
	}
	if zrOurs.Comment != zrOracle.Comment {
		t.Fatalf("zip comment=%q, oracle=%q", zrOurs.Comment, zrOracle.Comment)
	}
	if len(zrOurs.File) != len(zrOracle.File) {
		t.Fatalf("zip file count=%d, oracle=%d", len(zrOurs.File), len(zrOracle.File))
	}
	for i := range zrOurs.File {
		a, b := zrOurs.File[i], zrOracle.File[i]
		if a.Name != b.Name || a.CRC32 != b.CRC32 || a.UncompressedSize64 != b.UncompressedSize64 ||
			a.ModifiedTime != b.ModifiedTime || a.ModifiedDate != b.ModifiedDate {
			t.Fatalf("zip entry[%d] metadata mismatch:\n ours:   %+v\n oracle: %+v", i, a.FileHeader, b.FileHeader)
		}
		if a.Flags&(1<<11) != b.Flags&(1<<11) {
			t.Fatalf("zip entry[%d] (%s) UTF-8 flag mismatch: ours=0x%x oracle=0x%x", i, a.Name, a.Flags, b.Flags)
		}
		aMode, bMode := a.Mode(), b.Mode()
		if aMode.IsDir() != bMode.IsDir() || (aMode&fs.ModeSymlink != 0) != (bMode&fs.ModeSymlink != 0) {
			t.Fatalf("zip entry[%d] (%s) file type mismatch: ours=%v oracle=%v", i, a.Name, aMode, bMode)
		}
		if aMode.IsRegular() && (aMode&0o111 != 0) != (bMode&0o111 != 0) {
			t.Fatalf("zip entry[%d] (%s) executable bit mismatch: ours=%v oracle=%v", i, a.Name, aMode, bMode)
		}
		aMTime, aHas := parseZipExtra0x5455(a.Extra)
		bMTime, bHas := parseZipExtra0x5455(b.Extra)
		if !aHas || !bHas || aMTime != bMTime {
			t.Fatalf("zip entry[%d] (%s) 0x5455 mtime mismatch: ours=(%d,%v) oracle=(%d,%v)", i, a.Name, aMTime, aHas, bMTime, bHas)
		}
		rcA, err := a.Open()
		if err != nil {
			t.Fatalf("ours open %s: %v", a.Name, err)
		}
		bodyA, err := io.ReadAll(rcA)
		_ = rcA.Close()
		if err != nil {
			t.Fatalf("ours read %s: %v", a.Name, err)
		}
		rcB, err := b.Open()
		if err != nil {
			t.Fatalf("oracle open %s: %v", b.Name, err)
		}
		bodyB, err := io.ReadAll(rcB)
		_ = rcB.Close()
		if err != nil {
			t.Fatalf("oracle read %s: %v", b.Name, err)
		}
		if !bytes.Equal(bodyA, bodyB) {
			t.Fatalf("zip entry[%d] (%s) payload mismatch", i, a.Name)
		}
	}
}

func parseZipExtra0x5455(extra []byte) (uint32, bool) {
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		sz := int(binary.LittleEndian.Uint16(extra[2:4]))
		extra = extra[4:]
		if sz > len(extra) {
			return 0, false
		}
		if id == 0x5455 && sz >= 5 && extra[0]&1 != 0 {
			return binary.LittleEndian.Uint32(extra[1:5]), true
		}
		extra = extra[sz:]
	}
	return 0, false
}

type oracleRunningProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *bytes.Buffer
	mu     *sync.Mutex
	waited bool
}

func (p *oracleRunningProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *oracleRunningProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *oracleRunningProcess) Stderr() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return bytes.Clone(p.stderr.Bytes())
}
func (p *oracleRunningProcess) Wait() (int, error) {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.waited = true
	p.mu.Unlock()
	if err != nil {
		var exitErr *exec.ExitError
		if ok := asExitError(err, &exitErr); ok {
			return exitErr.ExitCode(), err
		}
		return 1, err
	}
	return 0, nil
}
func (p *oracleRunningProcess) Close() error {
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	p.mu.Lock()
	alreadyWaited := p.waited
	p.mu.Unlock()
	if !alreadyWaited && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	return nil
}

type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func asExitError(err error, target **exec.ExitError) bool {
	if e, ok := err.(*exec.ExitError); ok {
		*target = e
		return true
	}
	return false
}

func newOracleProcessStreamer(h *testoracle.Harness) transport.ProcessStreamer {
	return transport.ProcessStreamerFunc(func(ctx context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
		cmd := h.BuildCommand(ctx, testoracle.RunRequest{
			Args: req.Args,
		})
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		var mu sync.Mutex
		var stderr bytes.Buffer
		cmd.Stderr = lockedBuffer{mu: &mu, buf: &stderr}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return &oracleRunningProcess{
			cmd:    cmd,
			stdin:  stdin,
			stdout: stdout,
			stderr: &stderr,
			mu:     &mu,
		}, nil
	})
}
