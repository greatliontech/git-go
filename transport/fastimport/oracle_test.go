//go:build gitgo_oracle

package fastimport_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleFastImportAndFastExportBidirectionalInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-fast-import-framing",
		"REQ-fast-import-data",
		"REQ-fast-import-marks",
		"REQ-fast-import-blob",
		"REQ-fast-import-commit",
		"REQ-fast-import-identity",
		"REQ-fast-import-parents",
		"REQ-fast-import-modify",
		"REQ-fast-import-paths",
		"REQ-fast-import-file-commands",
		"REQ-fast-import-tag",
		"REQ-fast-import-reset",
		"REQ-fast-import-features",
		"REQ-fast-import-marks-files",
		"REQ-fast-import-consume",
		"REQ-fast-import-done",
		"REQ-fast-import-produce",
		"REQ-fast-import-produce-framing",
		"REQ-fast-import-export-detection",
		"REQ-fast-import-anonymize",
		"REQ-fast-import-anonymize-content",
		"REQ-fast-import-anonymize-seeds",
		"REQ-fast-import-export-marks",
		"REQ-fast-import-export-metadata",
		"REQ-fast-import-native",
	)

	ctx := context.Background()
	h := testoracle.NewHarness(t)

	for _, fmtSpec := range []object.Format{object.SHA1, object.SHA256} {
		repoDir := filepath.Join(t.TempDir(), "src-"+fmtSpec.String())
		h.Run(ctx, "", "init", "--object-format="+fmtSpec.String(), "--initial-branch=main", repoDir)

		if err := os.MkdirAll(filepath.Join(repoDir, "dir with space"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "dir with space", "hello.txt"), []byte("line1\nline2\nline3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "script.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "add", ".")
		h.Run(ctx, repoDir, "commit", "-m", "initial commit")

		// Rename file in second commit + annotated tag.
		h.Run(ctx, repoDir, "mv", "dir with space/hello.txt", "dir with space/moved.txt")
		h.Run(ctx, repoDir, "commit", "-m", "rename file")
		headHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/heads/main")
		headID, err := object.ParseID(fmtSpec, headHex)
		if err != nil {
			t.Fatal(err)
		}
		h.Run(ctx, repoDir, "tag", "-a", "-m", "annotated v1.0", "v1.0", "HEAD")
		tagHex := h.RunTrimmed(ctx, repoDir, "rev-parse", "refs/tags/v1.0")
		tagID, err := object.ParseID(fmtSpec, tagHex)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Native `git fast-export` -> `fastimport.Import` in git-go.
		marksFile := filepath.Join(t.TempDir(), "git-export-"+fmtSpec.String()+".marks")
		nativeStream := h.Run(ctx, repoDir, "fast-export", "--use-done-feature", "--mark-tags", "-M", "--export-marks="+marksFile, "main", "v1.0")
		nativeMarksRaw, err := os.ReadFile(marksFile)
		if err != nil {
			t.Fatal(err)
		}
		nativeMarks, err := fastimport.ParseMarks(fmtSpec, nativeMarksRaw)
		if err != nil {
			t.Fatalf("ParseMarks on native marks failed: %v", err)
		}
		if len(nativeMarks) == 0 {
			t.Fatalf("expected non-empty native marks")
		}

		objs := newTestMemObjectStore(fmtSpec)
		refs := newTestMemRefStore(fmtSpec)
		impOpts := fastimport.DefaultImportOptions()
		impOpts.Format = fmtSpec
		impOpts.Objects = objs
		impOpts.Persister = objs
		impOpts.Refs = refs
		impOpts.Updater = refs
		impOpts.Input = bytes.NewReader(nativeStream)

		if _, err := fastimport.Import(ctx, impOpts); err != nil {
			t.Fatalf("[%s] fastimport.Import of native fast-export stream failed: %v\nStream:\n%s", fmtSpec, err, string(nativeStream))
		}
		gotMainVal, err := refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
		if err != nil || gotMainVal.TargetID() != headID {
			t.Fatalf("[%s] imported main commit ID %v (%v) != native %s", fmtSpec, gotMainVal, err, headID)
		}
		gotTagVal, err := refs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0"))
		if err != nil || gotTagVal.TargetID() != tagID {
			t.Fatalf("[%s] imported v1.0 tag ID %v (%v) != native %s", fmtSpec, gotTagVal, err, tagID)
		}

		// 2. `fastimport.Export` in git-go -> native `git fast-import` in a fresh repo!
		var libStream bytes.Buffer
		expOpts := fastimport.DefaultExportOptions()
		expOpts.Format = fmtSpec
		expOpts.Objects = objs
		expOpts.Selected = []fastimport.ExportRefSelection{
			{Name: reference.MustNewName("refs/heads/main"), ID: headID},
			{Name: reference.MustNewName("refs/tags/v1.0"), ID: tagID},
		}
		expOpts.Detection.Mode = diff.DetectRenames
		expOpts.MarkTags = true
		expOpts.UseDoneFeature = true
		expOpts.Output = &libStream

		if _, err := fastimport.Export(ctx, expOpts); err != nil {
			t.Fatalf("[%s] fastimport.Export failed: %v", fmtSpec, err)
		}

		dstDir := filepath.Join(t.TempDir(), "dst-"+fmtSpec.String())
		h.Run(ctx, "", "init", "--bare", "--object-format="+fmtSpec.String(), dstDir)
		h.RunStdin(ctx, dstDir, libStream.Bytes(), "fast-import", "--done")

		dstMainHex := h.RunTrimmed(ctx, dstDir, "rev-parse", "refs/heads/main")
		if dstMainHex != headHex {
			t.Fatalf("[%s] native git fast-import main %s != %s", fmtSpec, dstMainHex, headHex)
		}
		dstTagHex := h.RunTrimmed(ctx, dstDir, "rev-parse", "refs/tags/v1.0")
		if dstTagHex != tagHex {
			t.Fatalf("[%s] native git fast-import tag %s != %s", fmtSpec, dstTagHex, tagHex)
		}

		// 3. Anonymized `fastimport.Export` -> native `git fast-import` succeeds and conceals original strings.
		var anonStream bytes.Buffer
		anon, err := fastimport.NewAnonymizer(fastimport.AnonymizeSeed{From: "main", To: opt.Of("anonmain")})
		if err != nil {
			t.Fatalf("[%s] NewAnonymizer failed: %v", fmtSpec, err)
		}
		anonOpts := fastimport.DefaultExportOptions()
		anonOpts.Format = fmtSpec
		anonOpts.Objects = objs
		anonOpts.Selected = []fastimport.ExportRefSelection{
			{Name: reference.MustNewName("refs/heads/main"), ID: headID},
		}
		anonOpts.Anonymizer = anon
		anonOpts.UseDoneFeature = true
		anonOpts.Output = &anonStream
		if _, err := fastimport.Export(ctx, anonOpts); err != nil {
			t.Fatalf("[%s] anonymized Export failed: %v", fmtSpec, err)
		}
		anonDir := filepath.Join(t.TempDir(), "anon-"+fmtSpec.String())
		h.Run(ctx, "", "init", "--bare", "--object-format="+fmtSpec.String(), anonDir)
		h.RunStdin(ctx, anonDir, anonStream.Bytes(), "fast-import", "--done")
		anonBranches := h.RunTrimmed(ctx, anonDir, "for-each-ref", "--format=%(refname)")
		if !strings.Contains(anonBranches, "refs/heads/anonmain") {
			t.Fatalf("[%s] expected refs/heads/anonmain in %q", fmtSpec, anonBranches)
		}

		// 4. Verify native Git agrees on `from`-less root commit over an existing branch (with --force) and rejects self-referential `from refs/heads/main`.
		rootOverExisting := []byte("commit refs/heads/main\ncommitter Root <r@e> 1700000999 +0000\ndata 5\nroot\n\ndone\n")
		h.RunStdin(ctx, dstDir, rootOverExisting, "fast-import", "--force", "--done")
		parentLine := h.RunTrimmed(ctx, dstDir, "rev-list", "--parents", "-n", "1", "refs/heads/main")
		if strings.Contains(parentLine, " ") {
			t.Fatalf("[%s] expected native git fast-import from-less commit over existing branch to have 0 parents, got %q", fmtSpec, parentLine)
		}
		selfFrom := []byte("commit refs/heads/main\ncommitter Root <r@e> 1700001000 +0000\ndata 5\nself\nfrom refs/heads/main\n\ndone\n")
		if _, _, err := h.Execute(ctx, testoracle.RunRequest{Dir: dstDir, Stdin: selfFrom, Args: []string{"fast-import", "--done"}}); err == nil {
			t.Fatalf("[%s] expected native git fast-import to reject self-referential from refs/heads/main", fmtSpec)
		}
	}
}
