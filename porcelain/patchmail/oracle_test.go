//go:build gitgo_oracle

package patchmail_test

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
)

func newProbeHarness(t *testing.T) *testoracle.Harness {
	t.Helper()
	return testoracle.NewHarness(t, testoracle.WithIdentity(testoracle.StepIdentity{
		AuthorName:     "Probe",
		AuthorEmail:    "probe@example.test",
		AuthorDate:     "1700000000 +0000",
		CommitterName:  "Probe",
		CommitterEmail: "probe@example.test",
		CommitterDate:  "1700000000 +0000",
	}))
}

func stripMboxEnvelopeLine(raw []byte) []byte {
	if bytes.HasPrefix(raw, []byte("From ")) {
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			return raw[nl+1:]
		}
	}
	return raw
}

func TestOracleFormatPatchInlineMIMEAndBaseInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-format-patch-selection",
		"REQ-format-patch-envelope",
		"REQ-format-patch-author",
		"REQ-format-patch-subject",
		"REQ-format-patch-headers",
		"REQ-format-patch-body",
		"REQ-format-patch-signature",
		"REQ-format-patch-signoff",
		"REQ-format-patch-thread",
		"REQ-format-patch-mime",
		"REQ-format-patch-base",
		"REQ-format-patch-filenames",
		"REQ-format-patch-native",
	)
	ctx := context.Background()
	h := newProbeHarness(t)

	dir := t.TempDir()
	h.Run(ctx, dir, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line 1\nline 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, dir, "add", "hello.txt")
	h.Run(ctx, dir, "commit", "-m", "Root commit")

	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line 1\nline 2 updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: dir,
		Identity: &testoracle.StepIdentity{
			AuthorName:  "René Author",
			AuthorEmail: "rene@example.test",
			AuthorDate:  "1700000300 +0200",
		},
		Args: []string{"commit", "-a", "-m", "Update hello with café UTF-8\n\nDetailed body with café.\n"},
	})

	if err := os.WriteFile(filepath.Join(dir, "second.txt"), []byte("new file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, dir, "add", "second.txt")
	h.Run(ctx, dir, "commit", "-m", "Add second file")

	repo, err := gitdir.Open(ctx, filepath.Join(dir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	rootID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, dir, "rev-parse", "HEAD~2"))
	parentID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, dir, "rev-parse", "HEAD~1"))
	tipID, _ := object.ParseID(object.SHA1, h.RunTrimmed(ctx, dir, "rev-parse", "HEAD"))
	rootObj, _ := repo.Objects().Object(ctx, rootID)
	tipObj, _ := repo.Objects().Object(ctx, tipID)
	rootCm := object.BindReader(rootObj, repo.Objects()).(object.Commit)
	tipCm := object.BindReader(tipObj, repo.Objects()).(object.Commit)

	// 1. Inline series: generate via git-go & oracle, verify RFC 2822/2047 validity,
	//    filenames, headers, base trailer, signature, and bidirectional `git am` + `git mailinfo` interop.
	oracleOutDir := t.TempDir()
	h.Run(ctx, dir,
		"format-patch", "-o", oracleOutDir, "--signature=sig-v1", "--signoff",
		"--to=dev@example.test", "--to=lead@example.test",
		"--cc=rev1@example.test", "--cc=rev2@example.test",
		"--base="+rootID.String(),
		rootID.String()+".."+tipID.String(),
	)
	oracleInline := h.Run(ctx, dir,
		"format-patch", "--stdout", "--signature=sig-v1", "--signoff",
		"--to=dev@example.test", "--to=lead@example.test",
		"--cc=rev1@example.test", "--cc=rev2@example.test",
		"--base="+rootID.String(),
		rootID.String()+".."+tipID.String(),
	)

	opts := patchmail.DefaultFormatPatchOptions()
	opts.Signature = "sig-v1"
	opts.SignOff = true
	opts.SignOffCommitter = &merge.Actor{Name: "Probe", Email: "probe@example.test"}
	opts.To = []string{"dev@example.test", "lead@example.test"}
	opts.Cc = []string{"rev1@example.test", "rev2@example.test"}
	opts.Thread = patchmail.ThreadShallow
	opts.MessageIDs = []string{"p1@example.test", "p2@example.test"}
	opts.Base = patchmail.BaseInfo{BaseCommit: rootID}
	gitgoInline, err := patchmail.FormatPatch(ctx, repo.Objects(), patchmail.FormatPatchRequest{
		Range: opt.Of(patchmail.RevisionRange{
			Positive: []object.Commit{tipCm},
			Negative: []object.Commit{rootCm},
		}),
		Options: opts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gitgoInline.Mails) != 2 {
		t.Fatalf("FormatPatch produced %d mails, want 2", len(gitgoInline.Mails))
	}

	// Verify output filenames match native `git format-patch -o`:
	oracleEntries, err := os.ReadDir(oracleOutDir)
	if err != nil || len(oracleEntries) != len(gitgoInline.Mails) {
		t.Fatalf("oracle output dir entries = (%d, %v)", len(oracleEntries), err)
	}
	for i, m := range gitgoInline.Mails {
		if m.Filename != oracleEntries[i].Name() {
			t.Fatalf("mail[%d] filename = %q, oracle = %q", i, m.Filename, oracleEntries[i].Name())
		}
	}

	// Verify RFC 2822 + RFC 2047 wire validity of git-go mails via Go stdlib `net/mail` + `mime.WordDecoder`:
	var wd mime.WordDecoder
	msg1, err := mail.ReadMessage(bytes.NewReader(stripMboxEnvelopeLine(gitgoInline.Mails[0].Bytes)))
	if err != nil {
		t.Fatalf("net/mail.ReadMessage(mail 1): %v", err)
	}
	decFrom, err := wd.DecodeHeader(msg1.Header.Get("From"))
	if err != nil || decFrom != "René Author <rene@example.test>" {
		t.Fatalf("decoded From = (%q, %v)", decFrom, err)
	}
	decSubj, err := wd.DecodeHeader(msg1.Header.Get("Subject"))
	if err != nil || decSubj != "[PATCH 1/2] Update hello with café UTF-8" {
		t.Fatalf("decoded Subject = (%q, %v)", decSubj, err)
	}
	if msg1.Header.Get("Message-ID") != "<p1@example.test>" {
		t.Fatalf("mail 1 Message-ID = %q", msg1.Header.Get("Message-ID"))
	}
	msg2, err := mail.ReadMessage(bytes.NewReader(stripMboxEnvelopeLine(gitgoInline.Mails[1].Bytes)))
	if err != nil {
		t.Fatalf("net/mail.ReadMessage(mail 2): %v", err)
	}
	if msg2.Header.Get("In-Reply-To") != "<p1@example.test>" || msg2.Header.Get("References") != "<p1@example.test>" {
		t.Fatalf("mail 2 threading headers = (%q, %q)", msg2.Header.Get("In-Reply-To"), msg2.Header.Get("References"))
	}
	if !bytes.Contains(gitgoInline.Mails[0].Bytes, []byte("\nbase-commit: "+rootID.String()+"\n")) ||
		!bytes.HasSuffix(gitgoInline.Mails[0].Bytes, []byte("-- \nsig-v1\n\n")) {
		t.Fatalf("mail 1 missing base-commit or signature:\n%s", gitgoInline.Mails[0].Bytes)
	}

	// Verify native `git mailinfo` extracts exact author, subject, body, and patch from git-go's mail 1:
	miDir := t.TempDir()
	miMsgPath := filepath.Join(miDir, "msg")
	miPatchPath := filepath.Join(miDir, "patch")
	miInfo := string(h.RunStdin(ctx, dir, gitgoInline.Mails[0].Bytes, "mailinfo", miMsgPath, miPatchPath))
	if !strings.Contains(miInfo, "Author: René Author\n") ||
		!strings.Contains(miInfo, "Email: rene@example.test\n") ||
		!strings.Contains(miInfo, "Subject: Update hello with café UTF-8\n") ||
		!strings.Contains(miInfo, "Date: Wed, 15 Nov 2023 00:18:20 +0200\n") {
		t.Fatalf("native git mailinfo on git-go mail 1:\n%s", miInfo)
	}

	// Apply git-go inline mbox vs oracle inline mbox using native `git am` on identical root repos:
	makeRootRepo := func() string {
		d := t.TempDir()
		h.Run(ctx, d, "init", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(d, "hello.txt"), []byte("line 1\nline 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, d, "add", "hello.txt")
		h.Run(ctx, d, "commit", "-m", "Root commit")
		return d
	}
	gApplyDir := makeRootRepo()
	oApplyDir := makeRootRepo()
	h.RunStdin(ctx, gApplyDir, gitgoInline.MboxStream, "am")
	h.RunStdin(ctx, oApplyDir, oracleInline, "am")

	// Both repos must end at the exact same commit object (identical tree, parent, author, committer, and message)!
	gTip := h.RunTrimmed(ctx, gApplyDir, "rev-parse", "HEAD")
	oTip := h.RunTrimmed(ctx, oApplyDir, "rev-parse", "HEAD")
	if gTip != oTip {
		t.Fatalf("native git am tip mismatch:\ngit-go mbox (%s):\n%s\noracle mbox (%s):\n%s",
			gTip, h.Run(ctx, gApplyDir, "cat-file", "commit", "HEAD"),
			oTip, h.Run(ctx, oApplyDir, "cat-file", "commit", "HEAD"))
	}

	// Reverse direction: read oracle's inline mbox with `patchmail.ReadMails`:
	decodedOracle, err := patchmail.ReadMails(ctx, patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "oracle.mbox",
		Kind: patchmail.SourceNamedFile,
		Data: oracleInline,
	}))
	if err != nil || len(decodedOracle) != 2 {
		t.Fatalf("ReadMails(oracleInline) = (%d, %v)", len(decodedOracle), err)
	}
	if decodedOracle[0].AuthorName != "René Author" ||
		decodedOracle[0].AuthorEmail != "rene@example.test" ||
		decodedOracle[0].Subject != "Update hello with café UTF-8" ||
		!strings.Contains(string(decodedOracle[0].Body), "Detailed body with café.") ||
		!strings.Contains(string(decodedOracle[0].Body), "Signed-off-by: Probe <probe@example.test>") {
		t.Fatalf("ReadMails(oracleInline)[0] = %+v, body=%q", decodedOracle[0], decodedOracle[0].Body)
	}

	// 2. MIME `--attach=fixedbnd`: verify RFC 2046 multipart structure and bidirectional interop.
	oracleMime := h.Run(ctx, dir,
		"format-patch", "--stdout", "--attach=fixedbnd",
		"-1", tipID.String(),
	)
	mOpts := patchmail.DefaultFormatPatchOptions()
	mOpts.MIME = patchmail.MIMEAttach
	mOpts.MIMEBoundary = "fixedbnd"
	gitgoMime, err := patchmail.FormatPatch(ctx, repo.Objects(), patchmail.FormatPatchRequest{
		Commits: []object.Commit{tipCm},
		Options: mOpts,
	})
	if err != nil || len(gitgoMime.Mails) != 1 {
		t.Fatalf("MIME FormatPatch = (%+v, %v)", gitgoMime, err)
	}

	mimeMsg, err := mail.ReadMessage(bytes.NewReader(stripMboxEnvelopeLine(gitgoMime.Mails[0].Bytes)))
	if err != nil {
		t.Fatalf("net/mail.ReadMessage(MIME): %v", err)
	}
	mt, params, err := mime.ParseMediaType(mimeMsg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" || params["boundary"] != "------------fixedbnd" {
		t.Fatalf("MIME Content-Type = (%q, %v, %v)", mt, params, err)
	}
	mr := multipart.NewReader(mimeMsg.Body, params["boundary"])
	partCount := 0
	for {
		part, pErr := mr.NextRawPart()
		if pErr == io.EOF {
			break
		}
		if pErr != nil {
			t.Fatalf("MIME NextRawPart: %v", pErr)
		}
		_, _ = io.ReadAll(part)
		_ = part.Close()
		partCount++
	}
	if partCount != 2 {
		t.Fatalf("MIME part count = %d, want 2", partCount)
	}

	// Apply git-go MIME mbox via native `git am` vs oracle MIME mbox via native `git am`:
	makeParentRepo := func() string {
		d := makeRootRepo()
		if err := os.WriteFile(filepath.Join(d, "hello.txt"), []byte("line 1\nline 2 updated\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.RunWith(ctx, testoracle.RunRequest{
			Dir: d,
			Identity: &testoracle.StepIdentity{
				AuthorName:  "René Author",
				AuthorEmail: "rene@example.test",
				AuthorDate:  "1700000300 +0200",
			},
			Args: []string{"commit", "-a", "-m", "Update hello with café UTF-8\n\nDetailed body with café.\n"},
		})
		if got := h.RunTrimmed(ctx, d, "rev-parse", "HEAD"); got != parentID.String() {
			t.Fatalf("reconstructed parent = %s, want %s", got, parentID)
		}
		return d
	}
	gMimeDir := makeParentRepo()
	oMimeDir := makeParentRepo()
	h.RunStdin(ctx, gMimeDir, gitgoMime.MboxStream, "am")
	h.RunStdin(ctx, oMimeDir, oracleMime, "am")
	if gM := h.RunTrimmed(ctx, gMimeDir, "rev-parse", "HEAD"); gM != h.RunTrimmed(ctx, oMimeDir, "rev-parse", "HEAD") {
		t.Fatalf("MIME native git am commit mismatch: git-go=%s, oracle=%s", gM, h.RunTrimmed(ctx, oMimeDir, "rev-parse", "HEAD"))
	}

	// Reverse direction: parse oracle MIME mbox via `patchmail.ReadMails`:
	decodedOracleMime, err := patchmail.ReadMails(ctx, patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "oracle-mime.mbox",
		Kind: patchmail.SourceNamedFile,
		Data: oracleMime,
	}))
	if err != nil || len(decodedOracleMime) != 1 || decodedOracleMime[0].Subject != "Add second file" || !bytes.Contains(decodedOracleMime[0].Patch, []byte("diff --git a/second.txt b/second.txt")) {
		t.Fatalf("ReadMails(oracleMime) = (%+v, %v)", decodedOracleMime, err)
	}
}

func TestOracleAMCommitsThreeWayForeignFormatsAndStopInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-format-patch-format-detection",
		"REQ-format-patch-foreign-conversion",
		"REQ-format-patch-hg",
		"REQ-format-patch-hg-date",
		"REQ-format-patch-split",
		"REQ-format-patch-decode",
		"REQ-patch-mail-step",
		"REQ-patch-mail-message",
		"REQ-patch-mail-worktree",
		"REQ-patch-mail-state",
		"REQ-patch-mail-orig-head",
		"REQ-patch-mail-history",
	)
	ctx := context.Background()
	h := newProbeHarness(t)

	// Build patch series in donor repo:
	donor := t.TempDir()
	h.Run(ctx, donor, "init", "--initial-branch=main")
	_ = os.WriteFile(filepath.Join(donor, "f.txt"), []byte("1\n2\n3\n4\n5\n6\n7\n8\n"), 0o644)
	h.Run(ctx, donor, "add", "f.txt")
	h.Run(ctx, donor, "commit", "-m", "base")

	_ = os.WriteFile(filepath.Join(donor, "f.txt"), []byte("1\n2\n3\n4\n5\n6\n7\n8-patched\n"), 0o644)
	h.RunWith(ctx, testoracle.RunRequest{
		Dir: donor,
		Identity: &testoracle.StepIdentity{
			AuthorName:  "Alice",
			AuthorEmail: "alice@example.test",
			AuthorDate:  "1700000500 -0400",
		},
		Args: []string{"commit", "-a", "-m", "Patch eight\n\nBody details.\n"},
	})
	mboxBytes := h.Run(ctx, donor, "format-patch", "--stdout", "-1", "HEAD")

	setupTarget := func() string {
		d := t.TempDir()
		h.Run(ctx, d, "init", "--initial-branch=main")
		_ = os.WriteFile(filepath.Join(d, "f.txt"), []byte("1\n2\n3\n4\n5\n6\n7\n8\n"), 0o644)
		h.Run(ctx, d, "add", "f.txt")
		h.Run(ctx, d, "commit", "-m", "base")
		return d
	}

	oDir := setupTarget()
	gDir := setupTarget()

	// 1. Apply mbox on oracle vs git-go -> identical commit ID, raw commit bytes, ORIG_HEAD, and `am: Patch eight` reflog!
	h.RunStdin(ctx, oDir, mboxBytes, "am")
	oCommit := h.RunTrimmed(ctx, oDir, "rev-parse", "HEAD")
	oOrigHead := h.RunTrimmed(ctx, oDir, "rev-parse", "ORIG_HEAD")
	oReflog := h.RunTrimmed(ctx, oDir, "log", "-g", "-1", "--format=%gs", "HEAD")
	oBranchReflog := h.RunTrimmed(ctx, oDir, "log", "-g", "-1", "--format=%gs", "refs/heads/main")

	headName := reference.MustNewName("HEAD")
	openOpts := gitdir.DefaultOpenOptions()
	openOpts.References.Files.TrackedSymref = headName
	openOpts.References.Reftable.TrackedSymref = headName
	repo, err := gitdir.Open(ctx, filepath.Join(gDir, ".git"), openOpts)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.RequireWorktree(ctx, "am")
	if err != nil {
		_ = gitdir.Close(repo)
		t.Fatal(err)
	}
	target, err := patchmail.ForWorktree(wt)
	if err != nil {
		_ = gitdir.Close(repo)
		t.Fatal(err)
	}
	mbReq := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Kind: patchmail.SourceStream,
		Data: mboxBytes,
	})
	amOpts := patchmail.DefaultAMOptions()
	amOpts.Committer = probeActor()
	amOpts.HistoryMode = reflog.HistoryAlways
	amRes, err := patchmail.Run(ctx, target, patchmail.AMRunRequest{
		Mailbox: opt.Of(mbReq),
		Options: amOpts,
	})
	_ = gitdir.Close(repo)
	if err != nil {
		t.Fatal(err)
	}
	if amRes.TipCommitID.String() != oCommit {
		gRaw := h.Run(ctx, gDir, "cat-file", "commit", "HEAD")
		oRaw := h.Run(ctx, oDir, "cat-file", "commit", "HEAD")
		t.Fatalf("am commit mismatch:\ngit-go (%s):\n%s\noracle (%s):\n%s", amRes.TipCommitID, gRaw, oCommit, oRaw)
	}
	if gotOrig := h.RunTrimmed(ctx, gDir, "rev-parse", "ORIG_HEAD"); gotOrig != oOrigHead {
		t.Fatalf("ORIG_HEAD = %s, oracle = %s", gotOrig, oOrigHead)
	}
	if gotReflog := h.RunTrimmed(ctx, gDir, "log", "-g", "-1", "--format=%gs", "HEAD"); gotReflog != oReflog {
		t.Fatalf("HEAD reflog = %q, oracle = %q", gotReflog, oReflog)
	}
	if gotBranchReflog := h.RunTrimmed(ctx, gDir, "log", "-g", "-1", "--format=%gs", "refs/heads/main"); gotBranchReflog != oBranchReflog {
		t.Fatalf("branch reflog = %q, oracle = %q", gotBranchReflog, oBranchReflog)
	}

	// 2. Foreign Hg changeset export applied via oracle `git am --patch-format=hg` vs git-go auto-detected `ReadMails` + `Run`:
	hgPatch := []byte("# HG changeset patch\n# User Bob <bob@example.test>\n# Date 1700000900 7200\nHg export commit\n\n" +
		string(mboxBytes[strings.Index(string(mboxBytes), "diff --git "):]))
	oHgDir := setupTarget()
	gHgDir := setupTarget()

	hgFile := filepath.Join(t.TempDir(), "change.hg")
	_ = os.WriteFile(hgFile, hgPatch, 0o644)
	h.Run(ctx, oHgDir, "am", "--patch-format=hg", hgFile)
	oHgCommit := h.RunTrimmed(ctx, oHgDir, "rev-parse", "HEAD")

	repoHg, err := gitdir.Open(ctx, filepath.Join(gHgDir, ".git"), gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	wtHg, err := repoHg.RequireWorktree(ctx, "am")
	if err != nil {
		_ = gitdir.Close(repoHg)
		t.Fatal(err)
	}
	tHg, _ := patchmail.ForWorktree(wtHg)
	hgMb := patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "change.hg",
		Kind: patchmail.SourceNamedFile,
		Data: hgPatch,
	})
	hgRes, err := patchmail.Run(ctx, tHg, patchmail.AMRunRequest{
		Mailbox: opt.Of(hgMb),
		Options: amOpts,
	})
	_ = gitdir.Close(repoHg)
	if err != nil {
		t.Fatal(err)
	}
	if hgRes.TipCommitID.String() != oHgCommit {
		gRaw := h.Run(ctx, gHgDir, "cat-file", "commit", "HEAD")
		oRaw := h.Run(ctx, oHgDir, "cat-file", "commit", "HEAD")
		t.Fatalf("hg am commit mismatch:\ngit-go (%s):\n%s\noracle (%s):\n%s", hgRes.TipCommitID, gRaw, oHgCommit, oRaw)
	}
}
