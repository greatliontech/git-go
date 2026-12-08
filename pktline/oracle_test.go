//go:build gitgo_oracle

package pktline_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/stipulator/stipulate"
)

func initOracleRepoWithCommitAndTag(t *testing.T, ctx context.Context, h *testoracle.Harness, hashFormat string) (repoDir, headOID, tagOID string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo-"+hashFormat)
	h.Run(ctx, "", "init", "--object-format="+hashFormat, "--initial-branch=main", repoDir)

	filePath := filepath.Join(repoDir, "hello.txt")
	if err := os.WriteFile(filePath, []byte("hello from pktline oracle\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	h.Run(ctx, repoDir, "add", "hello.txt")
	h.Run(ctx, repoDir, "commit", "-m", "initial commit")
	h.Run(ctx, repoDir, "tag", "-a", "-m", "annotated release", "v1.0.0")

	headOID = h.RunTrimmed(ctx, repoDir, "rev-parse", "HEAD")
	tagOID = h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0.0")
	return repoDir, headOID, tagOID
}

func verifyOraclePackStream(t *testing.T, ctx context.Context, h *testoracle.Harness, hashFormat string, packBytes []byte, wantCommitOID string) {
	t.Helper()
	if len(packBytes) < 12 || string(packBytes[:4]) != "PACK" {
		t.Fatalf("invalid demultiplexed pack header: len=%d prefix=%q", len(packBytes), packBytes[:min(4, len(packBytes))])
	}
	verifyDir := filepath.Join(t.TempDir(), "verify-"+hashFormat)
	h.Run(ctx, "", "init", "--bare", "--object-format="+hashFormat, verifyDir)
	h.RunStdin(ctx, verifyDir, packBytes, "index-pack", "--stdin", "--strict")
	gotType := h.RunTrimmed(ctx, verifyDir, "cat-file", "-t", wantCommitOID)
	if gotType != "commit" {
		t.Fatalf("indexed pack object %s type = %q, want commit", wantCommitOID, gotType)
	}
}

func TestOracleUploadPackV0AdvertiseAndStatelessSideband(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-codec-seam",
		"REQ-protocol-packet-length",
		"REQ-protocol-packet-hex",
		"REQ-protocol-packet-write",
		"REQ-protocol-controls",
		"REQ-protocol-text-lf",
		"REQ-protocol-text-write",
		"REQ-protocol-band-size",
		"REQ-protocol-band-demux",
		"REQ-protocol-pack-end",
		"REQ-protocol-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, hashFormat := range []string{"sha1", "sha256"} {
		repoDir, headOID, tagOID := initOracleRepoWithCommitAndTag(t, ctx, h, hashFormat)

		// 1. Decode protocol v0 advertisement from `git upload-pack --advertise-refs`.
		advBytes := h.RunWith(ctx, testoracle.RunRequest{
			Args: []string{"upload-pack", "--advertise-refs", repoDir},
		})
		advR := pktline.NewReader(bytes.NewReader(advBytes))
		var advLines []string
		for {
			kind, line, err := advR.ReadText(ctx, true)
			if err != nil {
				t.Fatalf("[%s] v0 advertise ReadText: %v", hashFormat, err)
			}
			if kind == pktline.KindFlush {
				break
			}
			if kind != pktline.KindData {
				t.Fatalf("[%s] unexpected control kind %s in v0 advertisement", hashFormat, kind)
			}
			advLines = append(advLines, line)
		}
		if _, err := advR.ReadPacket(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("[%s] trailing bytes after v0 advertisement flush: %v", hashFormat, err)
		}
		if len(advLines) < 4 {
			t.Fatalf("[%s] expected >= 4 advertisement records, got %d: %q", hashFormat, len(advLines), advLines)
		}
		firstRec, caps, hasNUL := strings.Cut(advLines[0], "\x00")
		if !hasNUL || firstRec != headOID+" HEAD" || !strings.Contains(caps, "side-band-64k") {
			t.Fatalf("[%s] unexpected first v0 advertisement record %q (caps=%q)", hashFormat, firstRec, caps)
		}
		foundPeeled := false
		for _, rec := range advLines[1:] {
			if rec == headOID+" refs/tags/v1.0.0^{}" {
				foundPeeled = true
			}
		}
		if !foundPeeled {
			t.Fatalf("[%s] missing peeled tag record for %s in %q", hashFormat, tagOID, advLines)
		}

		// 2. Encode v0 stateless fetch request with pktline.Writer and demux side-band-64k response.
		var reqBuf bytes.Buffer
		reqW := pktline.NewWriter(&reqBuf)
		if _, err := reqW.WriteText(ctx, "want "+headOID+" side-band-64k ofs-delta agent=git-go-test"); err != nil {
			t.Fatal(err)
		}
		if _, err := reqW.WriteText(ctx, "want "+tagOID); err != nil {
			t.Fatal(err)
		}
		if err := reqW.WriteFlush(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := reqW.WriteText(ctx, "done"); err != nil {
			t.Fatal(err)
		}

		respBytes := h.RunWith(ctx, testoracle.RunRequest{
			Stdin: reqBuf.Bytes(),
			Args:  []string{"upload-pack", "--stateless-rpc", repoDir},
		})
		respR := pktline.NewReader(bytes.NewReader(respBytes))
		ackKind, ackLine, err := respR.ReadText(ctx, true)
		if err != nil || ackKind != pktline.KindData || ackLine != "NAK" {
			t.Fatalf("[%s] expected initial NAK packet, got (%s, %q, %v)", hashFormat, ackKind, ackLine, err)
		}

		var progressCount int
		demux, err := pktline.NewSidebandDemux(respR, pktline.Sideband64k, pktline.ProgressSinkFunc(func(msg []byte) {
			if len(msg) > 0 {
				progressCount++
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		packBytes, err := io.ReadAll(demux)
		if err != nil {
			t.Fatalf("[%s] v0 sideband-64k demux failed: %v", hashFormat, err)
		}
		_ = progressCount
		if _, err := respR.ReadPacket(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("[%s] trailing bytes after v0 sideband flush: %v", hashFormat, err)
		}
		verifyOraclePackStream(t, ctx, h, hashFormat, packBytes, headOID)
	}
}

func TestOracleUploadPackV2StatelessLsRefsAndFetch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-codec-seam",
		"REQ-protocol-controls",
		"REQ-protocol-band-size",
		"REQ-protocol-band-demux",
		"REQ-protocol-pack-end",
		"REQ-protocol-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, hashFormat := range []string{"sha1", "sha256"} {
		repoDir, headOID, tagOID := initOracleRepoWithCommitAndTag(t, ctx, h, hashFormat)
		v2Env := map[string]string{"GIT_PROTOCOL": "version=2"}

		// 1. Decode protocol v2 capability advertisement.
		advBytes := h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: v2Env,
			Args:     []string{"upload-pack", "--advertise-refs", repoDir},
		})
		advR := pktline.NewReader(bytes.NewReader(advBytes))
		vKind, vLine, err := advR.ReadText(ctx, true)
		if err != nil || vKind != pktline.KindData || vLine != "version 2" {
			t.Fatalf("[%s] v2 opening line = (%s, %q, %v), want 'version 2'", hashFormat, vKind, vLine, err)
		}
		var caps []string
		for {
			k, line, rerr := advR.ReadText(ctx, true)
			if rerr != nil {
				t.Fatalf("[%s] v2 capability ReadText: %v", hashFormat, rerr)
			}
			if k == pktline.KindFlush {
				break
			}
			caps = append(caps, line)
		}
		if len(caps) == 0 {
			t.Fatalf("[%s] empty v2 capability list", hashFormat)
		}

		// 2. Encode protocol v2 `ls-refs` command with KindDelim (0001) and KindFlush (0000).
		var lsReq bytes.Buffer
		lsW := pktline.NewWriter(&lsReq)
		_, _ = lsW.WriteText(ctx, "command=ls-refs")
		if hashFormat == "sha256" {
			_, _ = lsW.WriteText(ctx, "object-format=sha256")
		}
		_ = lsW.WriteDelim(ctx)
		_, _ = lsW.WriteText(ctx, "peel")
		_, _ = lsW.WriteText(ctx, "symrefs")
		_ = lsW.WriteFlush(ctx)

		lsRespBytes := h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: v2Env,
			Stdin:    lsReq.Bytes(),
			Args:     []string{"upload-pack", "--stateless-rpc", repoDir},
		})
		lsR := pktline.NewReader(bytes.NewReader(lsRespBytes))
		var lsLines []string
		for {
			k, line, rerr := lsR.ReadText(ctx, true)
			if rerr != nil {
				t.Fatalf("[%s] v2 ls-refs ReadText: %v", hashFormat, rerr)
			}
			if k == pktline.KindFlush {
				break
			}
			lsLines = append(lsLines, line)
		}
		joinedLS := strings.Join(lsLines, "\n")
		if !strings.Contains(joinedLS, headOID+" HEAD symref-target:refs/heads/main") {
			t.Fatalf("[%s] v2 ls-refs missing HEAD symref: %q", hashFormat, lsLines)
		}
		if !strings.Contains(joinedLS, tagOID+" refs/tags/v1.0.0 peeled:"+headOID) {
			t.Fatalf("[%s] v2 ls-refs missing peeled tag: %q", hashFormat, lsLines)
		}

		// 3. Encode protocol v2 `fetch` command and decode `packfile` section + Sideband64k pack.
		var fetchReq bytes.Buffer
		fetchW := pktline.NewWriter(&fetchReq)
		_, _ = fetchW.WriteText(ctx, "command=fetch")
		if hashFormat == "sha256" {
			_, _ = fetchW.WriteText(ctx, "object-format=sha256")
		}
		_ = fetchW.WriteDelim(ctx)
		_, _ = fetchW.WriteText(ctx, "ofs-delta")
		_, _ = fetchW.WriteText(ctx, "want "+headOID)
		_, _ = fetchW.WriteText(ctx, "want "+tagOID)
		_, _ = fetchW.WriteText(ctx, "done")
		_ = fetchW.WriteFlush(ctx)

		fetchRespBytes := h.RunWith(ctx, testoracle.RunRequest{
			ExtraEnv: v2Env,
			Stdin:    fetchReq.Bytes(),
			Args:     []string{"upload-pack", "--stateless-rpc", repoDir},
		})
		fetchR := pktline.NewReader(bytes.NewReader(fetchRespBytes))
		secKind, secName, err := fetchR.ReadText(ctx, true)
		if err != nil || secKind != pktline.KindData || secName != "packfile" {
			t.Fatalf("[%s] v2 fetch section header = (%s, %q, %v), want 'packfile'", hashFormat, secKind, secName, err)
		}

		demux, err := pktline.NewSidebandDemux(fetchR, pktline.Sideband64k, nil)
		if err != nil {
			t.Fatal(err)
		}
		packBytes, err := io.ReadAll(demux)
		if err != nil {
			t.Fatalf("[%s] v2 sideband-64k demux failed: %v", hashFormat, err)
		}
		if _, err := fetchR.ReadPacket(ctx); !errors.Is(err, io.EOF) {
			t.Fatalf("[%s] trailing bytes after v2 fetch flush: %v", hashFormat, err)
		}
		verifyOraclePackStream(t, ctx, h, hashFormat, packBytes, headOID)
	}
}
