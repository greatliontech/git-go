package patchmail_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestDetectFormatAndParseMailFormat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, name := range []string{"", "auto", "mbox", "mboxrd", "stgit", "stgit-series", "hg"} {
		f, err := patchmail.ParseMailFormat(name)
		if err != nil || !f.Valid() {
			t.Fatalf("ParseMailFormat(%q) = (%v, %v)", name, f, err)
		}
		_ = f.String()
	}
	if _, err := patchmail.ParseMailFormat("unknown"); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("ParseMailFormat(unknown) err = %v", err)
	}

	// Stream and Directory default to FormatMbox without inspecting content:
	if f, err := patchmail.DetectFormat(ctx, patchmail.SourceStream, "stdin", nil); err != nil || f != patchmail.FormatMbox {
		t.Fatalf("SourceStream = (%v, %v)", f, err)
	}
	if f, err := patchmail.DetectFormat(ctx, patchmail.SourceDirectory, "maildir", nil); err != nil || f != patchmail.FormatMbox {
		t.Fatalf("SourceDirectory = (%v, %v)", f, err)
	}

	cases := []struct {
		name string
		data string
		want patchmail.MailFormat
	}{
		{"from-env", "From 0123456789abcdef0123456789abcdef01234567 Mon Sep 17 00:00:00 2001\nSubject: x\n", patchmail.FormatMbox},
		{"from-hdr", "\r\nFrom: Alice <a@example.test>\r\nSubject: x\r\n", patchmail.FormatMbox},
		{"stgit-series", "# This series applies on GIT commit abc\n01.patch\n", patchmail.FormatStGitSeries},
		{"hg", "# HG changeset patch\n# User Alice <a@example.test>\n", patchmail.FormatHg},
		{"stgit", "Commit title\n\nAuthor: Alice <a@example.test>\n\nBody\n", patchmail.FormatStGit},
		{"rfc2822-rescan", "Subject: hello\n\tcontinued\nX-Custom-1: ok\n\nBody\n", patchmail.FormatMbox},
	}
	for _, tc := range cases {
		raw := []byte(tc.data)
		got, err := patchmail.DetectFormat(ctx, patchmail.SourceNamedFile, tc.name, raw)
		if err != nil || got != tc.want {
			t.Fatalf("DetectFormat(%s) = (%v, %v), want %v", tc.name, got, err, tc.want)
		}
	}

	// Unrecognized text & empty file fail as ErrMalformedPatchMail:
	if _, err := patchmail.DetectFormat(ctx, patchmail.SourceNamedFile, "empty", []byte("\n\r\n")); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
		t.Fatalf("empty DetectFormat err = %v", err)
	}
	if _, err := patchmail.DetectFormat(ctx, patchmail.SourceNamedFile, "garbage", []byte("just plain prose\nnot a header\n\n")); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
		t.Fatalf("garbage DetectFormat err = %v", err)
	}
}

func TestSplitMboxMboxrdMaildirAndForeignConverters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Bare message refused when AllowBare is false, accepted when AllowBare is true:
	bare := "From: Alice <a@example.test>\r\nSubject: bare\r\n\r\nBody\r\nFrom fake Mon Sep 17 00:00:00 2001\r\n"
	if _, err := patchmail.SplitMbox(ctx, strings.NewReader(bare), patchmail.DefaultSplitOptions()); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
		t.Fatalf("bare without AllowBare err = %v", err)
	}
	bareParts, err := patchmail.SplitMbox(ctx, strings.NewReader(bare), patchmail.SplitOptions{AllowBare: true})
	if err != nil || len(bareParts) != 1 || bytes.Contains(bareParts[0], []byte("\r\n")) {
		t.Fatalf("bare AllowBare=true parts = %d, err=%v", len(bareParts), err)
	}

	// 2. Multi-message mboxrd with KeepCR and `>From ` unquoting (`REQ-format-patch-mboxrd`, `REQ-format-patch-cr`):
	mboxrdStream := "From 1111111111111111111111111111111111111111 Mon Sep 17 00:00:00 2001\r\n" +
		"Subject: one\r\n\r\n" +
		">From body line\r\n" +
		">>From deeper line\r\n" +
		"lone\rcr\n" +
		"From 2222222222222222222222222222222222222222 Mon Sep 17 00:00:00 2001\n" +
		"Subject: two\n"
	parts, err := patchmail.SplitMbox(ctx, strings.NewReader(mboxrdStream), patchmail.SplitOptions{Mboxrd: true})
	if err != nil || len(parts) != 2 {
		t.Fatalf("SplitMbox mboxrd = (%d, %v)", len(parts), err)
	}
	if !bytes.Contains(parts[0], []byte("\nFrom body line\n>From deeper line\nlone\rcr\n")) {
		t.Fatalf("unexpected mboxrd unquoting / lone CR handling:\n%s", parts[0])
	}

	// 3. Maildir `cur/` and `new/` numeric sorting (`2` before `10`) via Workspace adapter:
	env := newPatchmailEnv(t, ctx, map[string]string{
		"md/new/02":       "From: B <b@example.test>\nSubject: third\n\n",
		"md/cur/10:2,S":   "From: C <c@example.test>\nSubject: second\n\n",
		"md/cur/2:2,S":    "From: A <a@example.test>\nSubject: first\n\n",
		"md/cur/.ignored": "ignored",
	})
	mdReader := patchmail.NewWorkspaceMaildirReader(env.ws, "md")
	mdParts, err := patchmail.SplitMaildir(ctx, mdReader, patchmail.DefaultSplitOptions())
	if err != nil || len(mdParts) != 3 {
		t.Fatalf("SplitMaildir = (%d, %v)", len(mdParts), err)
	}
	if !bytes.Contains(mdParts[0], []byte("Subject: first")) ||
		!bytes.Contains(mdParts[1], []byte("Subject: second")) ||
		!bytes.Contains(mdParts[2], []byte("Subject: third")) {
		t.Fatalf("Maildir numeric sort order wrong: %q, %q, %q", mdParts[0], mdParts[1], mdParts[2])
	}
	nilMD := patchmail.NewWorkspaceMaildirReader(nil, "md")
	if _, err := nilMD.ReadMaildirFile(ctx, "cur", "2:2,S"); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("nil workspace ReadMaildirFile err = %v, want ErrInvalidMailOptions", err)
	}

	// Typed-nil SeriesSourceReaderFunc rejected before ctx.Err():
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var nilSeriesFn patchmail.SeriesSourceReaderFunc
	if _, err := patchmail.ConvertStGitSeries(canceledCtx, patchmail.StGitSeriesRequest{
		Reader: nilSeriesFn,
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("typed-nil SeriesSourceReaderFunc err = %v, want ErrInvalidMailOptions", err)
	}

	// 4. StGit & StGit-series conversion (`REQ-format-patch-stgit*`):
	stgRaw := []byte("  \t\r\nAuthor: Alice <a@example.test>\r\nDate: Tue, 14 Nov 2023 22:13:20 +0000\n# Leading hash subject\n\nFirst body line\r\nRest\r\n")
	stgConv, err := patchmail.ConvertStGit(ctx, "01.stg", stgRaw)
	if err != nil {
		t.Fatal(err)
	}
	wantStg := "From: Alice <a@example.test>\r\nDate: Tue, 14 Nov 2023 22:13:20 +0000\nSubject: # Leading hash subject\n\nFirst body line\r\nRest\r\n"
	if string(stgConv.Mail) != wantStg {
		t.Fatalf("ConvertStGit =\n%q\nwant:\n%q", stgConv.Mail, wantStg)
	}

	wsSeries, err := worktree.NewTreeWorkspace(object.SHA1, mustPersistTree(t, ctx, env.objs, map[string]string{
		"patches/p1": "Title 1\nAuthor: A <a@example.test>\nBody 1",
	}), env.objs)
	if err != nil {
		t.Fatal(err)
	}
	seriesMails, err := patchmail.ConvertStGitSeries(ctx, patchmail.StGitSeriesRequest{
		SeriesName: "patches/series",
		SeriesData: []byte("# This series applies on GIT commit 123\np1\n"),
		Reader:     patchmail.NewWorkspaceSeriesReader(wsSeries),
	})
	if err != nil || len(seriesMails) != 1 || !bytes.Contains(seriesMails[0].Mail, []byte("Subject: Title 1\n")) {
		t.Fatalf("ConvertStGitSeries = (%+v, %v)", seriesMails, err)
	}
	// Empty series falls back to FallbackStream:
	fbMails, err := patchmail.ConvertStGitSeries(ctx, patchmail.StGitSeriesRequest{
		SeriesName:     "patches/series",
		SeriesData:     []byte("# comment only\n"),
		FallbackStream: strings.NewReader("Fallback Title\nAuthor: B <b@example.test>\nBody"),
	})
	if err != nil || len(fbMails) != 1 || !bytes.Contains(fbMails[0].Mail, []byte("Subject: Fallback Title\n")) {
		t.Fatalf("ConvertStGitSeries fallback = (%+v, %v)", fbMails, err)
	}

	// 5. Hg conversion & date parsing (`REQ-format-patch-hg` .. `REQ-format-patch-hg-message`):
	// Positive west offset `7230` (2h 0m 30s west -> `-0200`, discarding 30s subminute!):
	hgRaw := []byte("# HG changeset patch\n# User Alice <a@example.test>\n# Date 1700000000 7230\n# Node ID deadbeef\nHg commit title\n\ndiff -r a b\n")
	hgConv, err := patchmail.ConvertHg(ctx, "export.hg", hgRaw)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(hgConv.Mail, []byte("Subject:")) {
		t.Fatalf("ConvertHg must not synthesize Subject header:\n%s", hgConv.Mail)
	}
	if !bytes.Contains(hgConv.Mail, []byte("From: Alice <a@example.test>\nDate: Tue, 14 Nov 2023 20:13:20 -0200\n\nHg commit title\n")) {
		t.Fatalf("unexpected ConvertHg output:\n%s", hgConv.Mail)
	}
	// Malformed Hg dates fail as ErrMalformedPatchMail:
	for _, badDate := range []string{
		"# HG changeset patch\n# Date -1 0\nbody\n",
		"# HG changeset patch\n# Date 1700000000\t0\nbody\n",
		"# HG changeset patch\n# Date 1700000000 0 trailing\nbody\n",
		"# HG changeset patch\n# Date 9999999999999999999999999 0\nbody\n",
	} {
		if _, err := patchmail.ConvertHg(ctx, "bad.hg", []byte(badDate)); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
			t.Fatalf("expected ErrMalformedPatchMail for %q, got %v", badDate, err)
		}
	}
}

func TestSplitMboxrdRapidProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		gtCount := rapid.IntRange(1, 5).Draw(rt, "gtCount")
		prefix := strings.Repeat(">", gtCount)
		raw := "From 0123456789abcdef0123456789abcdef01234567 Mon Sep 17 00:00:00 2001\n" +
			"Subject: prop\n\n" +
			prefix + "From quoted line\n"
		parts, err := patchmail.SplitMbox(ctx, strings.NewReader(raw), patchmail.SplitOptions{Mboxrd: true})
		if err != nil || len(parts) != 1 {
			rt.Fatalf("SplitMbox: %v", err)
		}
		wantLine := "\n" + strings.Repeat(">", gtCount-1) + "From quoted line\n"
		if !bytes.Contains(parts[0], []byte(wantLine)) {
			rt.Fatalf("got %q, want %q", parts[0], wantLine)
		}
	})
}

func TestSplitMboxEnvelopeVariantsAndHgDateBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Multiple RFC 4155 / Unix mbox envelope formats plus non-delimiter `From ` body lines:
	stream := strings.Join([]string{
		"From alice@example.test Mon Sep  7 00:00:00 2001",
		"Subject: msg1",
		"",
		"From prose line that must not split the mailbox",
		"From alice@example.test 99:99:99 2001",
		"From bob@example.test Mon Sep 17 00:00:00 UTC 2001",
		"Subject: msg2",
		"",
		"body2",
		"From carol@example.test Mon Sep 17 00:00:00 +0200 2001 remote from uucphost",
		"Subject: msg3",
		"",
		"body3",
		"From dave@example.test Mon Sep 17 00:00:00 2001 remote from relay",
		"Subject: msg4",
		"",
		"body4",
	}, "\n") + "\n"

	parts, err := patchmail.SplitMbox(ctx, strings.NewReader(stream), patchmail.DefaultSplitOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 4 {
		t.Fatalf("SplitMbox returned %d parts, want 4", len(parts))
	}
	if !bytes.Contains(parts[0], []byte("From prose line that must not split the mailbox")) ||
		!bytes.Contains(parts[0], []byte("From alice@example.test 99:99:99 2001")) {
		t.Fatalf("non-delimiter From lines were wrongly split out of part 0:\n%s", parts[0])
	}
	for i, wantSubj := range []string{"Subject: msg1", "Subject: msg2", "Subject: msg3", "Subject: msg4"} {
		if !bytes.Contains(parts[i], []byte(wantSubj)) {
			t.Fatalf("part[%d] missing %q:\n%s", i, wantSubj, parts[i])
		}
	}

	// KeepCR=true retains CRLF in SplitMbox without conflating with mailinfo QuotedCR:
	crlfMbox := "From a@example.test Mon Sep 17 00:00:00 2001\r\nSubject: crlf\r\n\r\nbody\r\n"
	keptParts, err := patchmail.SplitMbox(ctx, strings.NewReader(crlfMbox), patchmail.SplitOptions{KeepCR: true})
	if err != nil || len(keptParts) != 1 || !bytes.Contains(keptParts[0], []byte("body\r\n")) {
		t.Fatalf("KeepCR=true parts = (%q, %v)", keptParts, err)
	}

	// Hg date valid boundaries: leading `+`, negative west offset (`+0200`), epoch zero:
	for _, tc := range []struct {
		name     string
		dateLine string
		wantDate string
	}{
		{"plus-ts-east-offset", "+1700000000 -7200", "Date: Wed, 15 Nov 2023 00:13:20 +0200\n"},
		{"epoch-zero", "0 0", "Date: Thu, 1 Jan 1970 00:00:00 +0000\n"},
		{"positive-sign-offset", "1700000000 +3600", "Date: Tue, 14 Nov 2023 21:13:20 -0100\n"},
		{"max-rfc2822-year-9999", "253402300799 0", "Date: Fri, 31 Dec 9999 23:59:59 +0000\n"},
		{"year-9999-west-offset-utc-year-10000", "253402300800 3600", "Date: Fri, 31 Dec 9999 23:00:00 -0100\n"},
		{"max-rfc2822-year-9999-west-offset", "253402304399 3600", "Date: Fri, 31 Dec 9999 23:59:59 -0100\n"},
	} {
		raw := []byte("# HG changeset patch\n# User Alice <a@example.test>\n# Date " + tc.dateLine + "\nTitle\n")
		conv, err := patchmail.ConvertHg(ctx, tc.name, raw)
		if err != nil {
			t.Fatalf("ConvertHg(%s): %v", tc.name, err)
		}
		if !bytes.Contains(conv.Mail, []byte(tc.wantDate)) {
			t.Fatalf("ConvertHg(%s) =\n%s\nwant %q", tc.name, conv.Mail, tc.wantDate)
		}
	}

	// Hg date overflow and delimiter error boundaries:
	for _, bad := range []string{
		"+ 0",
		"1700000000",
		"1700000000 ",
		"1700000000 0\r",
		"1700000000 -9223372036854775808",
		"1700000000 99999999",
		"9223372036854775807 0",
		"9223372036854775807 3600",
		"9223372036854775807 -3600",
		"253402300800 0",
		"253402300799 -3600",
		"253402304400 3600",
	} {
		raw := []byte("# HG changeset patch\n# Date " + bad + "\nTitle\n")
		if _, err := patchmail.ConvertHg(ctx, "bad.hg", raw); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
			t.Fatalf("ConvertHg(%q) err = %v, want ErrMalformedPatchMail", bad, err)
		}
	}
}
