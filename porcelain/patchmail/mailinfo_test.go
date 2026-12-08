package patchmail_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"pgregory.net/rapid"
)

func TestParseMailInfoSubjectCharsetsMIMEQuotedCRAndScissors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Subject cleanup modes (`REQ-format-patch-subject-read`):
	rawSubjMail := "From: \"Doe, Jane\" <jane@example.test>\n" +
		"Date: Tue, 14 Nov 2023 22:13:20 +0000\n" +
		"Subject: Re: [foo] [PATCH v2 1/2]   fix   spacing  \n" +
		"Message-ID: <msg-1@example.test>\n\n" +
		"Body line\n---\ndiff --git a/f b/f\n"

	defInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(rawSubjMail), patchmail.DefaultMailInfoOptions())
	if err != nil {
		t.Fatal(err)
	}
	if defInfo.Subject != "fix spacing" || defInfo.AuthorName != "Doe, Jane" || defInfo.AuthorEmail != "jane@example.test" {
		t.Fatalf("default mailinfo = %+v", defInfo)
	}
	if defInfo.MessageID != "<msg-1@example.test>" {
		t.Fatalf("MessageID = %q", defInfo.MessageID)
	}

	keepOpts := patchmail.DefaultMailInfoOptions()
	keepOpts.SubjectCleanup = patchmail.SubjectCleanupKeep
	keepOpts.IncludeMessageID = true
	keepInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(rawSubjMail), keepOpts)
	if err != nil || !strings.HasPrefix(keepInfo.Subject, "Re: [foo] [PATCH v2 1/2]") {
		t.Fatalf("keep subject = (%+v, %v)", keepInfo, err)
	}
	if !strings.Contains(string(keepInfo.Body), "Message-ID: <msg-1@example.test>\n") {
		t.Fatalf("expected Message-ID trailer in body: %q", keepInfo.Body)
	}

	bOpts := patchmail.DefaultMailInfoOptions()
	bOpts.SubjectCleanup = patchmail.SubjectCleanupKeepNonPatch
	bInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(rawSubjMail), bOpts)
	if err != nil || bInfo.Subject != "[foo] fix spacing" {
		t.Fatalf("keep-non-patch subject = %q, want %q (err=%v)", bInfo.Subject, "[foo] fix spacing", err)
	}

	// 2. RFC 2047 Q & B + ISO-8859-1 recoding (`REQ-format-patch-decode`, `REQ-format-patch-charset`):
	// `=?ISO-8859-1?Q?Ren=E9?=` -> `"René"` in UTF-8!
	latinBody := []byte("Caf\xe9 body\n")
	b64Body := base64.StdEncoding.EncodeToString(latinBody)
	mimeMail := "From: =?ISO-8859-1?Q?Ren=E9_L=FC?= <rene@example.test>\n" +
		"Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte("Ümlaut")) + "?=\n" +
		"MIME-Version: 1.0\n" +
		"Content-Type: multipart/mixed; boundary=\"bnd\"\n\n" +
		"preamble ignored\n" +
		"--bnd\n" +
		"Content-Type: text/plain; charset=ISO-8859-1\n" +
		"Content-Transfer-Encoding: base64\n\n" +
		b64Body + "\n" +
		"--bnd\n" +
		"Content-Type: text/x-patch; charset=ISO-8859-1\n" +
		"Content-Transfer-Encoding: quoted-printable\n\n" +
		"diff --git a/x b/x=0D=0A--- a/x=0D=0A+++ b/x=0D=0A\n" +
		"--bnd--\n"

	warnOpts := patchmail.DefaultMailInfoOptions()
	mDecoded, err := patchmail.ParseMailInfo(ctx, 1, []byte(mimeMail), warnOpts)
	if err != nil {
		t.Fatal(err)
	}
	if mDecoded.AuthorName != "René Lü" || mDecoded.Subject != "Ümlaut" {
		t.Fatalf("RFC 2047 decoded = (%q, %q)", mDecoded.AuthorName, mDecoded.Subject)
	}
	if !strings.Contains(string(mDecoded.Body), "Café body\n") {
		t.Fatalf("expected recoded UTF-8 body, got %q", mDecoded.Body)
	}
	if !mDecoded.QuotedCRDetected || len(mDecoded.Warnings) == 0 {
		t.Fatalf("expected QuotedCR warning: %+v", mDecoded)
	}
	// Strip mode removes CRLF produced by quoted-printable decoding (`REQ-format-patch-quoted-cr`):
	stripOpts := patchmail.DefaultMailInfoOptions()
	stripOpts.QuotedCR = patchmail.QuotedCRStrip
	mStripped, err := patchmail.ParseMailInfo(ctx, 1, []byte(mimeMail), stripOpts)
	if err != nil || bytes.Contains(mStripped.Patch, []byte("\r\n")) {
		t.Fatalf("QuotedCRStrip left CRLF in patch: %q (err=%v)", mStripped.Patch, err)
	}

	// Disabled metadata recoding (`OutputEncoding: ""`) keeps raw charset bytes while still MIME-decoding (`REQ-format-patch-read-config`):
	noRecodeOpts := patchmail.DefaultMailInfoOptions()
	noRecodeOpts.OutputEncoding = ""
	mRawCharset, err := patchmail.ParseMailInfo(ctx, 1, []byte(mimeMail), noRecodeOpts)
	if err != nil || !bytes.Contains(mRawCharset.Body, []byte("Caf\xe9 body\n")) {
		t.Fatalf("OutputEncoding=\"\" body = %q, err=%v", mRawCharset.Body, err)
	}

	// ParseQuotedCRAction & QuotedCRNowarn parity:
	for _, tc := range []struct {
		raw  string
		want patchmail.QuotedCRAction
	}{
		{"nowarn", patchmail.QuotedCRNowarn},
		{"warn", patchmail.QuotedCRWarn},
		{"strip", patchmail.QuotedCRStrip},
	} {
		got, ok := patchmail.ParseQuotedCRAction(tc.raw)
		if !ok || got != tc.want || got.String() != tc.raw {
			t.Fatalf("ParseQuotedCRAction(%q) = (%v, %v)", tc.raw, got, ok)
		}
	}
	for _, bad := range []string{"bogus", "WARN", " strip "} {
		if _, ok := patchmail.ParseQuotedCRAction(bad); ok {
			t.Fatalf("expected ParseQuotedCRAction(%q) = false", bad)
		}
	}
	if _, cErr := patchmail.EncodingConverterFunc(nil).ConvertEncoding("ISO-8859-1", "UTF-8", []byte("x")); !errors.Is(cErr, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("nil EncodingConverterFunc.ConvertEncoding err = %v, want ErrInvalidMailOptions", cErr)
	}

	// Multipart MIME part headers do NOT overwrite top-level From/Subject/Date,
	// while in-body `[PATCH] ...` lines undergo RFC 2047 / charset decoding:
	partHdrMail := "From: Top Author <top@example.test>\n" +
		"Subject: [PATCH] Top Subject\n" +
		"MIME-Version: 1.0\n" +
		"Content-Type: multipart/mixed; boundary=\"p\"\n\n" +
		"--p\n" +
		"From: Part Override <part@example.test>\n" +
		"Subject: Part Subject\n" +
		"Content-Type: text/plain; charset=ISO-8859-1\n\n" +
		"[PATCH] =?ISO-8859-1?Q?Caf=E9?= title\n\n" +
		"Body\n" +
		"--p\n" +
		"Content-Type: text/x-patch\n\n" +
		"diff --git a/a b/a\n--- a/a\n+++ b/a\n" +
		"--p--\n"
	partInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(partHdrMail), patchmail.DefaultMailInfoOptions())
	if err != nil {
		t.Fatal(err)
	}
	if partInfo.AuthorEmail != "top@example.test" {
		t.Fatalf("MIME part From overwrote top-level From: got %q", partInfo.AuthorEmail)
	}
	if partInfo.Subject != "Café title" {
		t.Fatalf("in-body [PATCH] RFC 2047 subject = %q, want %q", partInfo.Subject, "Café title")
	}

	// Typed-nil EncodingConverterFunc & SeriesSourceReaderFunc rejected before ctx.Err() in ReadMails:
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var nilConv patchmail.EncodingConverterFunc
	rmConv := patchmail.DefaultReadMailsRequest()
	rmConv.MailInfo.Converter = nilConv
	if _, err := patchmail.ReadMails(canceledCtx, rmConv); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("typed-nil Converter in ReadMails err = %v, want ErrInvalidMailOptions", err)
	}
	var nilSeries patchmail.SeriesSourceReaderFunc
	rmSeries := patchmail.DefaultReadMailsRequest()
	rmSeries.SeriesReader = nilSeries
	if _, err := patchmail.ReadMails(canceledCtx, rmSeries); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("typed-nil SeriesReader in ReadMails err = %v, want ErrInvalidMailOptions", err)
	}

	// 3. Encoding failure on unknown charset or invalid UTF-8 (`REQ-format-patch-encoding-failure`):
	unknownCS := "From: A <a@example.test>\nSubject: s\nContent-Type: text/plain; charset=UNKNOWN-999\n\nhi\n"
	var encErr *patchmail.EncodingFailureError
	if _, err := patchmail.ParseMailInfo(ctx, 7, []byte(unknownCS), patchmail.DefaultMailInfoOptions()); !errors.As(err, &encErr) || encErr.MessageOrdinal != 7 {
		t.Fatalf("expected EncodingFailureError with ordinal 7, got %v", err)
	}

	// 4. Scissors resets preceding body & in-body headers (`REQ-format-patch-scissors`):
	scMail := "From: Outer <outer@example.test>\nSubject: outer\n\n" +
		"From: Wrong <wrong@example.test>\n\n" +
		"discarded intro\n" +
		"--- >8 --- cut here ---\n" +
		"From: Real Author <real@example.test>\n\n" +
		"kept body\n---\ndiff --git a/a b/a\n"
	scOpts := patchmail.DefaultMailInfoOptions()
	scOpts.Scissors = true
	scInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(scMail), scOpts)
	if err != nil {
		t.Fatal(err)
	}
	if scInfo.AuthorEmail != "real@example.test" || string(scInfo.Body) != "kept body\n" {
		t.Fatalf("scissors extraction = %+v, body=%q", scInfo, scInfo.Body)
	}

	// 5. ReadMails over auto-detected hg & stgit sources:
	hgMails, err := patchmail.ReadMails(ctx, patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
		Name: "c.hg",
		Kind: patchmail.SourceNamedFile,
		Data: []byte("# HG changeset patch\n# User Bob <bob@example.test>\n# Date 1700000000 0\nHg Title\n\ndiff --git a/f b/f\n"),
	}))
	if err != nil || len(hgMails) != 1 || hgMails[0].AuthorEmail != "bob@example.test" {
		t.Fatalf("ReadMails(hg) = (%+v, %v)", hgMails, err)
	}
}

func TestMailInfoRapidSubjectIdempotence(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		core := rapid.StringMatching(`[A-Za-z0-9]{1,20}`).Draw(rt, "core")
		wrapped := "Re: [PATCH 1/3] Re: " + core
		mail := "From: Test <t@example.test>\nSubject: " + wrapped + "\n\nbody\n"
		pm, err := patchmail.ParseMailInfo(ctx, 1, []byte(mail), patchmail.DefaultMailInfoOptions())
		if err != nil {
			rt.Fatal(err)
		}
		if pm.Subject != core {
			rt.Fatalf("Subject = %q, want %q", pm.Subject, core)
		}
	})
}

func TestParseMailInfoMIMEFlowedScissorsAddressesAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Nested MIME multipart + base64 CRLF QuotedCR + plain 8bit CRLF NOT conflated with QuotedCR:
	b64CRLF := base64.StdEncoding.EncodeToString([]byte("diff --git a/a b/a\r\n--- a/a\r\n+++ b/a\r\n"))
	nestedMIME := "From: Alice <alice@example.test>\n" +
		"Subject: =?ISO-8859-1?Q?Ren=E9_?= =?ISO-8859-1?Q?L=FC?= =?UTF-8?Q?foo=5Fbar?=\n" +
		"MIME-Version: 1.0\n" +
		"Content-Type: multipart/mixed; boundary=\"outer\"\n\n" +
		"--outer\n" +
		"Content-Type: multipart/alternative; boundary=\"inner\"\n\n" +
		"--inner\n" +
		"Content-Type: text/plain; charset=UTF-8\n\n" +
		"Nested body line\n" +
		"--inner--\n" +
		"--outer\n" +
		"Content-Type: text/x-patch\n" +
		"Content-Transfer-Encoding: base64\n\n" +
		b64CRLF + "\n" +
		"--outer--\n"

	nestedInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(nestedMIME), patchmail.DefaultMailInfoOptions())
	if err != nil {
		t.Fatal(err)
	}
	if nestedInfo.Subject != "René Lüfoo_bar" {
		t.Fatalf("RFC 2047 Q trailing-space + literal underscore subject = %q, want %q", nestedInfo.Subject, "René Lüfoo_bar")
	}
	if !strings.Contains(string(nestedInfo.Body), "Nested body line") {
		t.Fatalf("missing nested MIME body: %q", nestedInfo.Body)
	}
	if !nestedInfo.QuotedCRDetected || len(nestedInfo.Warnings) != 1 {
		t.Fatalf("expected base64 QuotedCR warning, got detected=%v warnings=%v", nestedInfo.QuotedCRDetected, nestedInfo.Warnings)
	}

	plainCRLFMail := "From: Alice <alice@example.test>\r\nSubject: plain\r\nContent-Transfer-Encoding: 8bit\r\n\r\nbody\r\n---\r\ndiff --git a/x b/x\r\n"
	plainInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(plainCRLFMail), patchmail.DefaultMailInfoOptions())
	if err != nil {
		t.Fatal(err)
	}
	if plainInfo.QuotedCRDetected || len(plainInfo.Warnings) != 0 {
		t.Fatalf("plain 8bit CRLF must not trigger QuotedCR: detected=%v warnings=%v", plainInfo.QuotedCRDetected, plainInfo.Warnings)
	}

	// 2. RFC 3676 format=flowed with delsp=yes, space-stuffing, and `-- ` signature delimiter:
	flowedMail := "From: Alice <alice@example.test>\n" +
		"Subject: flowed\n" +
		"Content-Type: text/plain; charset=UTF-8; format=flowed; delsp=yes\n\n" +
		" hello \n" +
		"world\n" +
		" -- stuffed\n" +
		"-- \n" +
		"sig line\n"
	flowedInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(flowedMail), patchmail.DefaultMailInfoOptions())
	if err != nil {
		t.Fatal(err)
	}
	wantFlowedBody := "helloworld\n-- stuffed\n-- \nsig line\n"
	if string(flowedInfo.Body) != wantFlowedBody {
		t.Fatalf("format=flowed delsp=yes body = %q, want %q", flowedInfo.Body, wantFlowedBody)
	}

	// 3. Unrecoded patch bytes on ISO-8859-1 part (body recodes, patch break + body stay raw ISO-8859-1):
	latinPatchMail := append(
		[]byte("From: Alice <alice@example.test>\nSubject: latin\nContent-Type: text/plain; charset=ISO-8859-1\n\n"),
		[]byte("Caf\xe9 message\ndiff --git a/caf\xe9 b/caf\xe9\n+raw \xe9\n")...,
	)
	latinInfo, err := patchmail.ParseMailInfo(ctx, 1, latinPatchMail, patchmail.DefaultMailInfoOptions())
	if err != nil {
		t.Fatal(err)
	}
	if string(latinInfo.Body) != "Café message\n" {
		t.Fatalf("ISO-8859-1 body = %q, want %q", latinInfo.Body, "Café message\n")
	}
	if !bytes.Equal(latinInfo.Patch, []byte("diff --git a/caf\xe9 b/caf\xe9\n+raw \xe9\n")) {
		t.Fatalf("patch bytes must remain unrecoded: %q", latinInfo.Patch)
	}

	// 4. Built-in scissors matrix + custom ScissorsMatcher + typed-nil pattern.Func rejection:
	for _, scLine := range []string{
		"--- >8 ---",
		"-- 8< --",
		"--- >% ---",
		"--- %< ---",
		"--- ✂ ---",
		"--- >8 --- cut here ---",
	} {
		raw := "From: A <a@example.test>\nSubject: s\n\ndiscarded\n" + scLine + "\nkept\n---\ndiff --git a/f b/f\n"
		opts := patchmail.DefaultMailInfoOptions()
		opts.Scissors = true
		info, err := patchmail.ParseMailInfo(ctx, 1, []byte(raw), opts)
		if err != nil || string(info.Body) != "kept\n" {
			t.Fatalf("built-in scissors %q -> body=%q, err=%v", scLine, info.Body, err)
		}
	}
	for _, nonScLine := range []string{
		"--- cut here ---",
		">8",
		"Prose mentioning >8 with four ---- dashes in a long sentence",
	} {
		raw := "From: A <a@example.test>\nSubject: s\n\nintro\n" + nonScLine + "\nmore\n---\ndiff --git a/f b/f\n"
		opts := patchmail.DefaultMailInfoOptions()
		opts.Scissors = true
		info, err := patchmail.ParseMailInfo(ctx, 1, []byte(raw), opts)
		if err != nil || !strings.Contains(string(info.Body), "intro\n") {
			t.Fatalf("non-scissors %q wrongly cut body=%q, err=%v", nonScLine, info.Body, err)
		}
	}

	customOpts := patchmail.DefaultMailInfoOptions()
	customOpts.Scissors = true
	customOpts.ScissorsMatcher = pattern.Func(func(line string) bool { return line == "=== CUSTOM CUT ===" })
	customMail := "From: A <a@example.test>\nSubject: s\n\n-- >8 --\nstill before cut\n=== CUSTOM CUT ===\nFrom: Cut Author <cut@example.test>\n\nafter custom cut\n---\ndiff --git a/f b/f\n"
	customInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(customMail), customOpts)
	if err != nil || customInfo.AuthorEmail != "cut@example.test" || string(customInfo.Body) != "after custom cut\n" {
		t.Fatalf("custom ScissorsMatcher = (%+v, %v), body=%q", customInfo, err, customInfo.Body)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var nilMatcher pattern.Func
	badScOpts := patchmail.DefaultMailInfoOptions()
	badScOpts.ScissorsMatcher = nilMatcher
	if _, err := patchmail.ParseMailInfo(canceledCtx, 1, []byte(customMail), badScOpts); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("typed-nil ScissorsMatcher in ParseMailInfo err = %v, want ErrInvalidMailOptions", err)
	}
	rmBadSc := patchmail.DefaultReadMailsRequest()
	rmBadSc.MailInfo.ScissorsMatcher = nilMatcher
	if _, err := patchmail.ReadMails(canceledCtx, rmBadSc); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("typed-nil ScissorsMatcher in ReadMails err = %v, want ErrInvalidMailOptions", err)
	}

	// 5. Address parsing matrix (RFC 5322 + non-strict fallback):
	for _, tc := range []struct {
		from      string
		wantName  string
		wantEmail string
	}{
		{`"Doe, Jane" <jane@example.test>`, "Doe, Jane", "jane@example.test"},
		{`alice@example.test (Alice Smith)`, "Alice Smith", "alice@example.test"},
		{`<only@example.test>`, "only@example.test", "only@example.test"},
		{`J. R. Smith <jr@example.test>`, "J. R. Smith", "jr@example.test"},
		{`John Doe <johndoe>`, "John Doe", "johndoe"},
		{`bad@name <real@example.test>`, "real@example.test", "real@example.test"},
	} {
		raw := "From: " + tc.from + "\nSubject: s\n\nbody\n"
		info, err := patchmail.ParseMailInfo(ctx, 1, []byte(raw), patchmail.DefaultMailInfoOptions())
		if err != nil {
			t.Fatalf("ParseMailInfo(From=%q): %v", tc.from, err)
		}
		if info.AuthorName != tc.wantName || info.AuthorEmail != tc.wantEmail {
			t.Fatalf("From=%q -> (%q, %q), want (%q, %q)", tc.from, info.AuthorName, info.AuthorEmail, tc.wantName, tc.wantEmail)
		}
	}

	// 6. Folded in-body header + >From envelope skip + headerless bare patch:
	foldedInbody := "From: Outer <outer@example.test>\nSubject: s\n\n" +
		">From 0123456789abcdef0123456789abcdef01234567 Mon Sep 17 00:00:00 2001\n" +
		"From: Folded\n\tAuthor <folded@example.test>\n\n" +
		"Real body\n---\ndiff --git a/a b/a\n"
	fInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(foldedInbody), patchmail.DefaultMailInfoOptions())
	if err != nil || fInfo.AuthorName != "Folded Author" || fInfo.AuthorEmail != "folded@example.test" || string(fInfo.Body) != "Real body\n" {
		t.Fatalf("folded in-body header = (%+v, %v), body=%q", fInfo, err, fInfo.Body)
	}

	bareDiff := "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1 +1 @@\n-a\n+b\n"
	bInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(bareDiff), patchmail.DefaultMailInfoOptions())
	if err != nil || string(bInfo.Patch) != bareDiff {
		t.Fatalf("headerless diff = (%q, %v)", bInfo.Patch, err)
	}

	// 7. Malformed inputs -> ErrMalformedPatchMail:
	// Deeply nested multipart (> 24 levels):
	var deepBody strings.Builder
	for i := 0; i < 26; i++ {
		b := "b" + strings.Repeat("x", i+1)
		if i > 0 {
			deepBody.WriteString("--" + "b" + strings.Repeat("x", i) + "\n")
		}
		deepBody.WriteString("Content-Type: multipart/mixed; boundary=\"" + b + "\"\n\n")
	}
	deepBody.WriteString("--" + "b" + strings.Repeat("x", 26) + "\n\nhi\n")
	for i := 26; i >= 1; i-- {
		deepBody.WriteString("--" + "b" + strings.Repeat("x", i) + "--\n")
	}
	deepMail := "From: A <a@example.test>\nSubject: deep\n" + deepBody.String()

	for _, bad := range []struct {
		name string
		raw  []byte
	}{
		{"blank", []byte("  \t\r\n ")},
		{"nul-in-subject", []byte("From: A <a@example.test>\nSubject: bad\x00subj\n\nbody\n")},
		{"bad-base64-body", []byte("From: A <a@example.test>\nSubject: s\nContent-Transfer-Encoding: base64\n\n!!!not-base64!!!\n")},
		{"bad-qp-body", []byte("From: A <a@example.test>\nSubject: s\nContent-Transfer-Encoding: quoted-printable\n\nbad =\x01 escape\n")},
		{"bad-rfc2047-b", []byte("From: A <a@example.test>\nSubject: =?UTF-8?B?!!!?=\n\nbody\n")},
		{"bad-rfc2047-q-trunc", []byte("From: A <a@example.test>\nSubject: =?UTF-8?Q?=1?=\n\nbody\n")},
		{"bad-rfc2047-q-hex", []byte("From: A <a@example.test>\nSubject: =?UTF-8?Q?=ZZ?=\n\nbody\n")},
		{"truncated-multipart", []byte("From: A <a@example.test>\nSubject: s\nContent-Type: multipart/mixed; boundary=\"bnd\"\n\n--bnd\n\nbody without end boundary\n")},
		{"too-deep-multipart", []byte(deepMail)},
	} {
		if _, err := patchmail.ParseMailInfo(ctx, 1, bad.raw, patchmail.DefaultMailInfoOptions()); !errors.Is(err, patchmail.ErrMalformedPatchMail) {
			t.Fatalf("malformed case %q err = %v, want ErrMalformedPatchMail", bad.name, err)
		}
	}

	// 8. format=flowed + transfer-decoded CRLF QuotedCR handling (nowarn/warn/strip) and flowedBuf flush before `-- ` & EOF:
	flowedQPMail := "From: Alice <alice@example.test>\n" +
		"Subject: flowed-crlf\n" +
		"Content-Type: text/plain; charset=UTF-8; format=flowed\n" +
		"Content-Transfer-Encoding: quoted-printable\n\n" +
		"Hello =0D=0A-- =0D=0Asig=0D=0Atrailing =0D=0A"
	for _, tc := range []struct {
		name         string
		action       patchmail.QuotedCRAction
		wantWarnings int
		wantBody     string
	}{
		{"nowarn", patchmail.QuotedCRNowarn, 0, "Hello \r\n-- \r\nsig\r\ntrailing \r\n"},
		{"warn", patchmail.QuotedCRWarn, 1, "Hello \r\n-- \r\nsig\r\ntrailing \r\n"},
		{"strip", patchmail.QuotedCRStrip, 0, "Hello \n-- \nsig\ntrailing \n"},
	} {
		opts := patchmail.DefaultMailInfoOptions()
		opts.QuotedCR = tc.action
		info, err := patchmail.ParseMailInfo(ctx, 1, []byte(flowedQPMail), opts)
		if err != nil {
			t.Fatalf("flowed QP (%s): %v", tc.name, err)
		}
		if !info.QuotedCRDetected || len(info.Warnings) != tc.wantWarnings {
			t.Fatalf("flowed QP (%s) QuotedCRDetected=%v warnings=%v", tc.name, info.QuotedCRDetected, info.Warnings)
		}
		if string(info.Body) != tc.wantBody {
			t.Fatalf("flowed QP (%s) body = %q, want %q", tc.name, info.Body, tc.wantBody)
		}
	}

	// 9. RFC 2822 ftext header names (`X-Path/ID`, `X-Note(v1)`) accepted, mid-header `From ` starts body:
	ftextMail := "From: Alice <alice@example.test>\n" +
		"X-Path/ID: 123\n" +
		"X-Note(v1): ok\n" +
		"Subject: ftext ok\n\n" +
		"Body\n"
	ftInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(ftextMail), patchmail.DefaultMailInfoOptions())
	if err != nil || ftInfo.Subject != "ftext ok" || string(ftInfo.Body) != "Body\n" {
		t.Fatalf("RFC 2822 ftext headers = (%+v, %v)", ftInfo, err)
	}
	midFromMail := "From: Alice <alice@example.test>\nSubject: midfrom\nFrom prose line starts body\n"
	mfInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(midFromMail), patchmail.DefaultMailInfoOptions())
	if err != nil || string(mfInfo.Body) != "From prose line starts body\n" {
		t.Fatalf("mid-header From line = (%q, %v)", mfInfo.Body, err)
	}

	// 10. Multipart IncludeMessageID separates `Message-ID:` onto its own line when Part 1 lacks trailing LF:
	mpMsgID := "From: Alice <alice@example.test>\n" +
		"Subject: mp\n" +
		"Message-ID: <m1@example.test>\n" +
		"Content-Type: multipart/mixed; boundary=\"bnd\"\n\n" +
		"--bnd\n" +
		"Content-Type: text/plain; charset=UTF-8\n\n" +
		"Body line\n" +
		"--bnd\n" +
		"Content-Type: text/x-patch\n\n" +
		"diff --git a/a b/a\n" +
		"--bnd--\n"
	mpOpts := patchmail.DefaultMailInfoOptions()
	mpOpts.IncludeMessageID = true
	mpInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(mpMsgID), mpOpts)
	if err != nil || string(mpInfo.Body) != "Body line\nMessage-ID: <m1@example.test>\n" {
		t.Fatalf("multipart Message-ID body = (%q, %v)", mpInfo.Body, err)
	}

	// 11. RFC 2231 language tags (`UTF-8*en`) and literal fallback on broken `=?` prefix before valid word:
	langMail := "From: Alice <alice@example.test>\n" +
		"Subject: =?UTF-8*en?Q?Caf=C3=A9?=\n\nbody\n"
	langInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(langMail), patchmail.DefaultMailInfoOptions())
	if err != nil || langInfo.Subject != "Café" {
		t.Fatalf("RFC 2231 language tag subject = (%q, %v)", langInfo.Subject, err)
	}
	brokenPrefixMail := "From: Alice <alice@example.test>\n" +
		"Subject: =?UTF-8?Q?what? and later =?UTF-8?Q?Caf=C3=A9?=\n\nbody\n"
	bpInfo, err := patchmail.ParseMailInfo(ctx, 1, []byte(brokenPrefixMail), patchmail.DefaultMailInfoOptions())
	if err != nil || bpInfo.Subject != "=?UTF-8?Q?what? and later Café" {
		t.Fatalf("broken RFC 2047 prefix fallback = (%q, %v)", bpInfo.Subject, err)
	}

	// 12. Subject cleanup edge cases: bare `Re:`, ASCII LF before `[PATCH]`, `[foo][PATCH] bar`, Unicode NBSP preservation:
	for _, tc := range []struct {
		name string
		mode patchmail.SubjectCleanupMode
		raw  string
		want string
	}{
		{"bare-re", patchmail.SubjectCleanupDefault, "Re:", ""},
		{"patch-then-re", patchmail.SubjectCleanupDefault, "[PATCH] Re:", ""},
		{"lf-before-patch", patchmail.SubjectCleanupDefault, "=?UTF-8?Q?=0A=5BPATCH=5D_title?=", "title"},
		{"keep-non-patch-adjacent-tag-space", patchmail.SubjectCleanupKeepNonPatch, "[foo][PATCH] bar", "[foo] bar"},
		{"keep-non-patch-adjacent-tag-nospace", patchmail.SubjectCleanupKeepNonPatch, "[foo][PATCH]bar", "[foo]bar"},
		{"keep-non-patch-only-tag", patchmail.SubjectCleanupKeepNonPatch, "[foo] [PATCH]", "[foo]"},
		{"preserve-unicode-nbsp", patchmail.SubjectCleanupDefault, "[PATCH] \u00A0keep\u00A0", "\u00A0keep\u00A0"},
	} {
		raw := "From: Alice <alice@example.test>\nSubject: " + tc.raw + "\n\nbody\n"
		opts := patchmail.DefaultMailInfoOptions()
		opts.SubjectCleanup = tc.mode
		info, err := patchmail.ParseMailInfo(ctx, 1, []byte(raw), opts)
		if err != nil || info.Subject != tc.want {
			t.Fatalf("cleanupSubject(%s, %q) = (%q, %v), want %q", tc.name, tc.raw, info.Subject, err, tc.want)
		}
	}

	// 13. ReadMails validates directory/stgit-series options ahead of ctx.Err() and stream reads:
	if _, err := patchmail.ReadMails(canceledCtx, patchmail.ReadMailsRequest{
		Format:  patchmail.FormatMbox,
		Sources: []patchmail.MailboxSource{{Kind: patchmail.SourceDirectory}},
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("SourceDirectory with nil Maildir err = %v, want ErrInvalidMailOptions", err)
	}
	if _, err := patchmail.ReadMails(canceledCtx, patchmail.ReadMailsRequest{
		Format: patchmail.FormatStGitSeries,
		Sources: []patchmail.MailboxSource{
			{Name: "s1", Kind: patchmail.SourceNamedFile},
			{Name: "s2", Kind: patchmail.SourceNamedFile},
		},
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("stgit-series with 2 sources err = %v, want ErrInvalidMailOptions", err)
	}
}
