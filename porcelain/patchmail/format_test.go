package patchmail_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/mail"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/porcelain/patchmail"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestFormatPatchSelectionHeadersThreadingMIMEBaseNotesAndWriteFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newPatchmailEnv(t, ctx, map[string]string{"a.txt": "line1\nline2\n"})

	author := object.Identity{
		Name:  "René Author",
		Email: "rene@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_120, OffsetMinutes: 120},
	}
	committer := object.Identity{
		Name:  "Committer",
		Email: "committer@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_180, OffsetMinutes: 0},
	}

	t1 := mustPersistTree(t, ctx, env.objs, map[string]string{"a.txt": "line1\nchanged\n"})
	c1 := mustPersistCommit(t, ctx, env.objs, t1, []object.Commit{env.root}, author, committer, "First line...subject!\ncontinued title\n\nBody with café and\nFrom mboxrd test\n")

	t2 := mustPersistTree(t, ctx, env.objs, map[string]string{"a.txt": "line1\nchanged\nmore\n"})
	c2 := mustPersistCommit(t, ctx, env.objs, t2, []object.Commit{c1}, author, committer, "Second commit\n")

	// Merge commit (>1 parent) must be skipped automatically (`REQ-format-patch-selection`):
	sideTree := mustPersistTree(t, ctx, env.objs, map[string]string{"side.txt": "side\n"})
	sideCommit := mustPersistCommit(t, ctx, env.objs, sideTree, []object.Commit{env.root}, author, committer, "Side commit\n")
	mergeTree := mustPersistTree(t, ctx, env.objs, map[string]string{"a.txt": "line1\nchanged\nmore\n", "side.txt": "side\n"})
	mergeCommit := mustPersistCommit(t, ctx, env.objs, mergeTree, []object.Commit{c2, sideCommit}, author, committer, "Merge side\n")

	// Empty commit omitted by default, included when EmitEmpty is true:
	emptyCommit := mustPersistCommit(t, ctx, env.objs, mergeTree, []object.Commit{mergeCommit}, author, committer, "Empty commit\n")

	// Validation checks (`REQ-format-patch-validation`):
	if _, err := patchmail.FormatPatch(ctx, nil, patchmail.FormatPatchRequest{}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("nil objs err = %v", err)
	}
	if _, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1},
		Range:   opt.Of(patchmail.RevisionRange{Positive: []object.Commit{c1}}),
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("both Commits and Range err = %v", err)
	}
	badSignOpts := patchmail.DefaultFormatPatchOptions()
	badSignOpts.SignOff = true
	if _, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1},
		Options: badSignOpts,
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("SignOff without SignOffCommitter err = %v", err)
	}
	badPrereqOpts := patchmail.DefaultFormatPatchOptions()
	badPrereqOpts.Base = patchmail.BaseInfo{PrerequisitePatchIDs: []object.ID{c1.ID()}}
	if _, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1},
		Options: badPrereqOpts,
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("PrerequisitePatchIDs without BaseCommit err = %v, want ErrInvalidMailOptions", err)
	}
	nullSHA1, err := object.SHA1.NullID()
	if err != nil {
		t.Fatal(err)
	}
	badNullBaseOpts := patchmail.DefaultFormatPatchOptions()
	badNullBaseOpts.Base = patchmail.BaseInfo{BaseCommit: nullSHA1}
	if _, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1},
		Options: badNullBaseOpts,
	}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("null BaseCommit err = %v, want ErrInvalidMailOptions", err)
	}
	sha256ID, err := object.ParseID(object.SHA256, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	badFmtBaseOpts := patchmail.DefaultFormatPatchOptions()
	badFmtBaseOpts.Base = patchmail.BaseInfo{BaseCommit: sha256ID}
	if _, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1},
		Options: badFmtBaseOpts,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("mismatched BaseCommit err = %v, want ErrFormatMismatch", err)
	}

	// Build note tree for c1:
	nt, err := objnotes.New(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := nt.Add(ctx, c1.ID(), []byte("Reviewed note\n"), objnotes.AddOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	nBuild, err := nt.Build(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.objs.Persist(ctx, nBuild.NewObjects...); err != nil {
		t.Fatal(err)
	}

	// ResolveAutoBase (`c2` selected over `env.root..c2` -> `c1` is prerequisite!):
	baseInfo, err := patchmail.ResolveAutoBase(ctx, env.root, []object.Commit{c2})
	if err != nil || baseInfo.BaseCommit != env.root.ID() || len(baseInfo.PrerequisitePatchIDs) != 1 {
		t.Fatalf("ResolveAutoBase = (%+v, %v)", baseInfo, err)
	}

	// Generate series with deep threading, custom From (causing in-body From), RFC, reroll v2, SignOff, Notes, Base, Signature, Mboxrd:
	opts := patchmail.DefaultFormatPatchOptions()
	opts.ZeroCommit = true
	opts.Mboxrd = true
	opts.RFC = true
	opts.Reroll = "2"
	opts.From = &merge.Actor{Name: "Sender", Email: "sender@example.test"}
	opts.To = []string{"list@example.test"}
	opts.Cc = []string{"cc@example.test"}
	opts.ExtraHeaders = []string{"X-Test: 1"}
	opts.SignOff = true
	opts.SignOffCommitter = &merge.Actor{Name: "Signer", Email: "signer@example.test"}
	opts.Signature = "custom-sig-1.0"
	opts.Thread = patchmail.ThreadDeep
	opts.InReplyTo = "<cover@example.test>"
	opts.MessageIDs = []string{"id1@example.test", "id2@example.test"}
	opts.Base = baseInfo
	opts.Notes = []patchmail.NoteSource{{Ref: reference.MustNewName("refs/notes/reviews"), Tree: nt}}

	fpRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1, c2, mergeCommit, emptyCommit},
		Options: opts,
	})
	if err != nil || len(fpRes.Mails) != 2 {
		t.Fatalf("FormatPatch = (%d mails, %v)", len(fpRes.Mails), err)
	}

	m1 := string(fpRes.Mails[0].Bytes)
	m2 := string(fpRes.Mails[1].Bytes)
	if fpRes.Mails[0].Filename != "v2-0001-First-line.subject.patch" {
		t.Fatalf("unexpected sanitized filename: %q", fpRes.Mails[0].Filename)
	}
	if !strings.HasPrefix(m1, "From 0000000000000000000000000000000000000000 Mon Sep 17 00:00:00 2001\n") {
		t.Fatalf("missing zero-commit envelope:\n%s", m1)
	}
	if !strings.Contains(m1, "Message-ID: <id1@example.test>\nIn-Reply-To: <cover@example.test>\nReferences: <cover@example.test>\n") {
		t.Fatalf("unexpected m1 threading:\n%s", m1)
	}
	if !strings.Contains(m2, "In-Reply-To: <id1@example.test>\nReferences: <cover@example.test>\n\t<id1@example.test>\n") {
		t.Fatalf("unexpected m2 deep threading:\n%s", m2)
	}
	if !strings.Contains(m1, "From: Sender <sender@example.test>\n") || !strings.Contains(m1, "\nFrom: René Author <rene@example.test>\n\n") {
		t.Fatalf("missing replacement From / in-body From:\n%s", m1)
	}
	if !strings.Contains(m1, "Subject: [RFC PATCH v2 1/2] First line...subject! continued title\n") {
		t.Fatalf("unexpected folded subject:\n%s", m1)
	}
	if !strings.Contains(m1, "Content-Transfer-Encoding: 8bit\n") {
		t.Fatalf("expected 8bit CTE for non-ASCII body:\n%s", m1)
	}
	if !strings.Contains(m1, "\n>From mboxrd test\n") {
		t.Fatalf("expected mboxrd >From escaping:\n%s", m1)
	}
	if !strings.Contains(m1, "Signed-off-by: Signer <signer@example.test>\n") {
		t.Fatalf("missing signoff:\n%s", m1)
	}
	if !strings.Contains(m1, "\nNotes (reviews):\n    Reviewed note\n") {
		t.Fatalf("missing notes section:\n%s", m1)
	}
	if !strings.Contains(m1, "\nbase-commit: "+env.root.ID().String()+"\nprerequisite-patch-id: ") || strings.Contains(m2, "base-commit:") {
		t.Fatalf("base-commit must appear once on patch 1:\nm1:\n%s\nm2:\n%s", m1, m2)
	}
	if !strings.HasSuffix(m1, "-- \ncustom-sig-1.0\n\n") {
		t.Fatalf("unexpected signature block:\n%s", m1)
	}

	// MIME attach mode (`REQ-format-patch-mime`):
	mimeOpts := patchmail.DefaultFormatPatchOptions()
	mimeOpts.MIME = patchmail.MIMEAttach
	mimeOpts.MIMEBoundary = "fixedbnd"
	mimeRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c2},
		Options: mimeOpts,
	})
	if err != nil || len(mimeRes.Mails) != 1 {
		t.Fatalf("MIME FormatPatch = (%+v, %v)", mimeRes, err)
	}
	mimeStr := string(mimeRes.Mails[0].Bytes)
	if !strings.Contains(mimeStr, `Content-Type: multipart/mixed; boundary="------------fixedbnd"`) ||
		!strings.Contains(mimeStr, "\n--------------fixedbnd\n") ||
		!strings.Contains(mimeStr, "Content-Disposition: attachment; filename=\"0001-Second-commit.patch\"\n") ||
		!strings.HasSuffix(mimeStr, "\n--------------fixedbnd--\n\n\n") {
		t.Fatalf("unexpected MIME multipart framing:\n%s", mimeStr)
	}

	// WriteFiles publishes atomically and refuses unsafe filenames (`REQ-format-patch-output-directory`):
	outWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, env.objs)
	if err != nil {
		t.Fatal(err)
	}
	written, err := patchmail.WriteFiles(ctx, outWS, fpRes.Mails)
	if err != nil || len(written) != 2 {
		t.Fatalf("WriteFiles = (%v, %v)", written, err)
	}
	rc, err := outWS.Open(ctx, written[0])
	if err != nil {
		t.Fatal(err)
	}
	fileBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(fileBytes, fpRes.Mails[0].Bytes) {
		t.Fatal("published file bytes differ from GeneratedMail.Bytes")
	}
	if _, err := patchmail.WriteFiles(ctx, outWS, []patchmail.GeneratedMail{{Filename: "../escape.patch"}}); !errors.Is(err, patchmail.ErrInvalidMailOptions) {
		t.Fatalf("unsafe filename err = %v", err)
	}

	// Folded To/Cc headers, verbatim non-ASCII ExtraHeaders/To, filename rules, StartNumber=0/5, and subject wrapping:
	punctCommit := mustPersistCommit(t, ctx, env.objs, t2, []object.Commit{c1}, author, committer, "!!!\n")
	spaceCommit := mustPersistCommit(t, ctx, env.objs, t1, []object.Commit{env.root}, author, committer, "Keep   three   spaces\n[sub] next line\n")

	edgeOpts := patchmail.DefaultFormatPatchOptions()
	edgeOpts.StartNumber = 0
	edgeOpts.To = []string{"Alice Müller <alice@example.test>", "bob@example.test"}
	edgeOpts.Cc = []string{"c1@example.test", "c2@example.test"}
	edgeOpts.ExtraHeaders = []string{"Reply-To: Café <cafe@example.test>"}
	edgeRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{punctCommit},
		Options: edgeOpts,
	})
	if err != nil || len(edgeRes.Mails) != 1 {
		t.Fatalf("edge FormatPatch = (%+v, %v)", edgeRes, err)
	}
	if edgeRes.Mails[0].Filename != "0000-.patch" {
		t.Fatalf("StartNumber=0 + punctuation subject filename = %q, want %q", edgeRes.Mails[0].Filename, "0000-.patch")
	}
	edgeMail := string(edgeRes.Mails[0].Bytes)
	if !strings.Contains(edgeMail, "To: Alice Müller <alice@example.test>,\n    bob@example.test\n") {
		t.Fatalf("expected folded To header without whole-value Q-encoding:\n%s", edgeMail)
	}
	if !strings.Contains(edgeMail, "Cc: c1@example.test,\n    c2@example.test\n") {
		t.Fatalf("expected folded Cc header:\n%s", edgeMail)
	}
	if !strings.Contains(edgeMail, "Reply-To: Café <cafe@example.test>\n") {
		t.Fatalf("expected verbatim ExtraHeaders:\n%s", edgeMail)
	}

	// NumberedFiles ignores Reroll & Suffix; non-integer Reroll is sanitized; StartNumber >= 1 offsets total:
	numOpts := patchmail.DefaultFormatPatchOptions()
	numOpts.NumberedFiles = true
	numOpts.StartNumber = 5
	numOpts.Reroll = "2"
	numRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c1, c2},
		Options: numOpts,
	})
	if err != nil || len(numRes.Mails) != 2 {
		t.Fatalf("NumberedFiles FormatPatch = (%+v, %v)", numRes, err)
	}
	if numRes.Mails[0].Filename != "5" || numRes.Mails[1].Filename != "6" {
		t.Fatalf("NumberedFiles filenames = (%q, %q), want (5, 6)", numRes.Mails[0].Filename, numRes.Mails[1].Filename)
	}
	if !strings.Contains(string(numRes.Mails[0].Bytes), "Subject: [PATCH v2 5/6] ") {
		t.Fatalf("StartNumber=5 subject total wrong:\n%s", numRes.Mails[0].Bytes)
	}

	rerollOpts := patchmail.DefaultFormatPatchOptions()
	rerollOpts.Reroll = "2/rc1"
	rerollOpts.FilenameMaxLength = 24
	rerollRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{c2},
		Options: rerollOpts,
	})
	if err != nil || len(rerollRes.Mails) != 1 {
		t.Fatalf("sanitized Reroll FormatPatch = (%+v, %v)", rerollRes, err)
	}
	if strings.Contains(rerollRes.Mails[0].Filename, "/") || len(rerollRes.Mails[0].Filename) > 24 {
		t.Fatalf("unexpected Reroll/MaxLength filename %q (len=%d)", rerollRes.Mails[0].Filename, len(rerollRes.Mails[0].Filename))
	}

	preserveOpts := patchmail.DefaultFormatPatchOptions()
	preserveOpts.PreserveSubject = true
	preserveOpts.EncodeEmailHeaders = false
	preserveRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{spaceCommit},
		Options: preserveOpts,
	})
	if err != nil || len(preserveRes.Mails) != 1 {
		t.Fatalf("PreserveSubject FormatPatch = (%+v, %v)", preserveRes, err)
	}
	if !strings.Contains(string(preserveRes.Mails[0].Bytes), "Subject: Keep   three   spaces\n [sub] next line\n") {
		t.Fatalf("expected preserved intra-line spaces and non-alnum newline fold:\n%s", preserveRes.Mails[0].Bytes)
	}
}

func TestFormatPatchToParseMailInfoRapidRoundtrip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		subj := rapid.StringMatching(`[A-Za-z][A-Za-z0-9 ]{2,24}`).Draw(rt, "subj")
		subj = strings.TrimSpace(strings.Join(strings.Fields(subj), " "))
		val := rapid.StringMatching(`[a-z]{3,12}`).Draw(rt, "val")

		env := newPatchmailEnv(t, ctx, map[string]string{"f.txt": "base\n"})
		ident := object.Identity{
			Name:  "Alice",
			Email: "alice@example.test",
			When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
		}
		tr := mustPersistTree(t, ctx, env.objs, map[string]string{"f.txt": val + "\n"})
		cm := mustPersistCommit(t, ctx, env.objs, tr, []object.Commit{env.root}, ident, ident, subj+"\n\nBody paragraph.\n")

		fp, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
			Commits: []object.Commit{cm},
			Options: patchmail.DefaultFormatPatchOptions(),
		})
		if err != nil || len(fp.Mails) != 1 {
			rt.Fatalf("FormatPatch: %v", err)
		}
		decoded, err := patchmail.ReadMails(ctx, patchmail.DefaultReadMailsRequest(patchmail.MailboxSource{
			Name: "0001.patch",
			Kind: patchmail.SourceNamedFile,
			Data: fp.Mails[0].Bytes,
		}))
		if err != nil || len(decoded) != 1 {
			rt.Fatalf("ReadMails: %v", err)
		}
		if decoded[0].Subject != subj || decoded[0].AuthorEmail != "alice@example.test" {
			rt.Fatalf("roundtrip mismatch: got (%q, %q), want (%q, alice@example.test)", decoded[0].Subject, decoded[0].AuthorEmail, subj)
		}
	})
}

func TestFormatPatchRFC2047AndHeaderFolding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newPatchmailEnv(t, ctx, map[string]string{"f.txt": "base\n"})
	tr := mustPersistTree(t, ctx, env.objs, map[string]string{"f.txt": "next\n"})
	committer := object.Identity{
		Name:  "Committer",
		Email: "committer@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}

	cases := []struct {
		name       string
		authorName string
		subject    string
		encode     bool
	}{
		{
			name:       "utf8-display-name-with-rfc5322-specials",
			authorName: "René, Author (Core)",
			subject:    "Update café & naïve parsing",
			encode:     true,
		},
		{
			name:       "ascii-with-literal-rfc2047-marker",
			authorName: "Alice =?UTF-8?Q?Bob?=",
			subject:    "Keep literal =?UTF-8?Q?encoded?= marker intact",
			encode:     true,
		},
		{
			name:       "long-utf8-subject-wraps-lf-only",
			authorName: "René Author",
			subject:    "Implement café résumé handling across long multi-word UTF-8 patch subjects exceeding seventy eight columns",
			encode:     true,
		},
		{
			name:       "long-ascii-subject-folds-without-rfc2047",
			authorName: "Plain Author",
			subject:    "Implement plain ASCII header folding across long multi-word patch subjects exceeding seventy eight columns cleanly",
			encode:     true,
		},
		{
			name:       "raw-unencoded-headers-disabled",
			authorName: "René Author",
			subject:    "Raw café subject",
			encode:     false,
		},
	}

	var wd mime.WordDecoder
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			author := object.Identity{
				Name:  tc.authorName,
				Email: "author@example.test",
				When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
			}
			cm := mustPersistCommit(t, ctx, env.objs, tr, []object.Commit{env.root}, author, committer, tc.subject+"\n\nBody.\n")
			opts := patchmail.DefaultFormatPatchOptions()
			opts.EncodeEmailHeaders = tc.encode
			res, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
				Commits: []object.Commit{cm},
				Options: opts,
			})
			if err != nil || len(res.Mails) != 1 {
				t.Fatalf("FormatPatch: (%+v, %v)", res, err)
			}
			raw := res.Mails[0].Bytes
			if bytes.Contains(raw, []byte("\r\n")) {
				t.Fatalf("generated patch mail must use LF-only line endings:\n%q", raw)
			}
			// Verify ParseMailInfo recovers exact author name and subject:
			pm, err := patchmail.ParseMailInfo(ctx, 1, raw, patchmail.DefaultMailInfoOptions())
			if err != nil {
				t.Fatalf("ParseMailInfo: %v", err)
			}
			if pm.AuthorName != tc.authorName || pm.AuthorEmail != "author@example.test" {
				t.Fatalf("ParseMailInfo author = (%q, %q), want (%q, author@example.test)", pm.AuthorName, pm.AuthorEmail, tc.authorName)
			}
			if pm.Subject != tc.subject {
				t.Fatalf("ParseMailInfo subject = %q, want %q", pm.Subject, tc.subject)
			}

			if tc.encode {
				// Strip mbox envelope line and verify Go stdlib net/mail + mime.WordDecoder accept it:
				nl := bytes.IndexByte(raw, '\n')
				msg, err := mail.ReadMessage(bytes.NewReader(raw[nl+1:]))
				if err != nil {
					t.Fatalf("net/mail.ReadMessage: %v\nmail:\n%s", err, raw)
				}
				decSubj, err := wd.DecodeHeader(msg.Header.Get("Subject"))
				if err != nil {
					t.Fatalf("WordDecoder(Subject): %v", err)
				}
				if decSubj != "[PATCH] "+tc.subject {
					t.Fatalf("decoded Subject = %q, want %q", decSubj, "[PATCH] "+tc.subject)
				}
				addr, err := mail.ParseAddress(msg.Header.Get("From"))
				if err != nil {
					t.Fatalf("mail.ParseAddress(From=%q): %v", msg.Header.Get("From"), err)
				}
				if addr.Name != tc.authorName || addr.Address != "author@example.test" {
					t.Fatalf("mail.ParseAddress = (%q, %q), want (%q, author@example.test)", addr.Name, addr.Address, tc.authorName)
				}
			} else if bytes.Contains(raw, []byte("=?")) {
				t.Fatalf("EncodeEmailHeaders=false emitted RFC 2047 word:\n%s", raw)
			}
		})
	}

	// PreserveSubject: true with default EncodeEmailHeaders: true must fold multi-line
	// ASCII and UTF-8 subjects per line instead of emitting `=0A` inside RFC 2047 words.
	for _, tc := range []struct {
		name     string
		msg      string
		wantSubj string
		forbidQ  bool
	}{
		{
			name:     "preserve-ascii-multiline",
			msg:      "First line\nSecond line\n\nBody.\n",
			wantSubj: "Subject: First line\n Second line\n",
			forbidQ:  true,
		},
		{
			name:     "preserve-utf8-multiline",
			msg:      "Café line\nSecond line\n\nBody.\n",
			wantSubj: "Subject: =?UTF-8?q?Caf=C3=A9_line?=\n Second line\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			author := object.Identity{
				Name:  "Alice",
				Email: "alice@example.test",
				When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
			}
			cm := mustPersistCommit(t, ctx, env.objs, tr, []object.Commit{env.root}, author, committer, tc.msg)
			opts := patchmail.DefaultFormatPatchOptions()
			opts.PreserveSubject = true
			res, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
				Commits: []object.Commit{cm},
				Options: opts,
			})
			if err != nil || len(res.Mails) != 1 {
				t.Fatalf("FormatPatch: (%+v, %v)", res, err)
			}
			mailStr := string(res.Mails[0].Bytes)
			if !strings.Contains(mailStr, tc.wantSubj) {
				t.Fatalf("PreserveSubject mail missing %q:\n%s", tc.wantSubj, mailStr)
			}
			if strings.Contains(mailStr, "=0A") {
				t.Fatalf("PreserveSubject must not encode LF as =0A:\n%s", mailStr)
			}
			if tc.forbidQ && strings.Contains(mailStr, "=?") {
				t.Fatalf("pure ASCII PreserveSubject must not emit RFC 2047:\n%s", mailStr)
			}
		})
	}

	// Long pure-ASCII subject with TAB and multi-space runs wraps cleanly, preserves
	// intra-line whitespace runs, and never emits a whitespace-only continuation line.
	tabAuthor := object.Identity{
		Name:  "Alice",
		Email: "alice@example.test",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	tabSubj := "Long\tsubject with a wide line before the wrap point exceeding   seventy eight columns cleanly"
	tabCm := mustPersistCommit(t, ctx, env.objs, tr, []object.Commit{env.root}, tabAuthor, committer, tabSubj+"\n\nBody.\n")
	tabRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{tabCm},
		Options: patchmail.DefaultFormatPatchOptions(),
	})
	if err != nil || len(tabRes.Mails) != 1 {
		t.Fatalf("tab FormatPatch: (%+v, %v)", tabRes, err)
	}
	tabMail := string(tabRes.Mails[0].Bytes)
	if !strings.Contains(tabMail, "\n   seventy") {
		t.Fatalf("expected multi-space wrap to preserve intra-line spaces:\n%s", tabMail)
	}
	if strings.Contains(tabMail, "=?") {
		t.Fatalf("ASCII subject with TAB must not trigger RFC 2047:\n%s", tabMail)
	}

	// Unencoded quoted From display name with newline must indent continuation once, not twice.
	nlOpts := patchmail.DefaultFormatPatchOptions()
	nlOpts.EncodeEmailHeaders = false
	nlOpts.From = &merge.Actor{Name: "Alice, Bob\nCarol", Email: "sender@example.test"}
	nlRes, err := patchmail.FormatPatch(ctx, env.objs, patchmail.FormatPatchRequest{
		Commits: []object.Commit{tabCm},
		Options: nlOpts,
	})
	if err != nil || len(nlRes.Mails) != 1 {
		t.Fatalf("quoted-newline FormatPatch: (%+v, %v)", nlRes, err)
	}
	if !strings.Contains(string(nlRes.Mails[0].Bytes), "From: \"Alice, Bob\n Carol\" <sender@example.test>\n") {
		t.Fatalf("unexpected quoted-newline From header:\n%s", nlRes.Mails[0].Bytes)
	}
}
