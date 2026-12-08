package fsck_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestContextualMetadataGitmodulesAndGitattributes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-metadata-context",
		"REQ-integrity-context-checks",
		"REQ-integrity-promised",
		"REQ-integrity-skips",
		"REQ-integrity-type-producers",
		"REQ-integrity-partial",
		"REQ-integrity-data-damage",
	)
	ctx := context.Background()

	// 1. All 8 contextual .gitmodules checks + symlink checks (.gitmodules, .gitattributes, .gitignore, .mailmap)
	env := newMemFsckEnv(t, object.SHA1)
	badModsBlob := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte(
		"[submodule \"../escape\"]\n"+
			"\tpath = -option\n"+
			"\turl = -bad-url\n"+
			"\tupdate = !rm -rf /\n"+
			"[unclosed\n",
	))
	largeModsBlob := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, bytes.Repeat([]byte("a"), 512))
	nonBlobTree := persistRawObject(t, env.objs, object.SHA1, object.KindTree, nil)
	missingModsID, _ := object.ParseID(object.SHA1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	symlinkTarget := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("target"))

	longAttrLine := strings.Repeat("x", attr.MaxAttrLineLength) + " text\n"
	badAttrBlob := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("# ok\n"+longAttrLine))
	nulGuardedAttrBlob := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, append([]byte("*.go text\n\x00"), strings.Repeat("z", attr.MaxAttrLineLength+10)...))
	largeAttrBlob := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, bytes.Repeat([]byte("b"), 9000))
	missingAttrID, _ := object.ParseID(object.SHA1, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	// Tree 1: non-symlink .gitmodules (bad content), symlink .gitignore & .mailmap, valid NUL-truncated .gitattributes
	var t1 []byte
	t1 = append(t1, buildRawTreeEntry("100644", ".gitattributes", nulGuardedAttrBlob)...)
	t1 = append(t1, buildRawTreeEntry("120000", ".gitignore", symlinkTarget)...)
	t1 = append(t1, buildRawTreeEntry("120000", ".mailmap", symlinkTarget)...)
	t1 = append(t1, buildRawTreeEntry("100644", ".gitmodules", badModsBlob)...)
	tree1ID := persistRawObject(t, env.objs, object.SHA1, object.KindTree, t1)

	// Tree 2: missing .gitmodules, non-blob .gitattributes, symlink .gitmodules & .gitattributes
	var t2 []byte
	t2 = append(t2, buildRawTreeEntry("040000", ".gitattributes", nonBlobTree)...)
	t2 = append(t2, buildRawTreeEntry("100644", ".gitmodules", missingModsID)...)
	t2 = append(t2, buildRawTreeEntry("120000", ".GITMODULES", symlinkTarget)...)
	t2 = append(t2, buildRawTreeEntry("120000", ".GITATTRIBUTES", symlinkTarget)...)
	tree2ID := persistRawObject(t, env.objs, object.SHA1, object.KindTree, t2)

	// Tree 3: large .gitmodules, long-line .gitattributes
	var t3 []byte
	t3 = append(t3, buildRawTreeEntry("100644", ".gitattributes", badAttrBlob)...)
	t3 = append(t3, buildRawTreeEntry("100644", ".gitmodules", largeModsBlob)...)
	tree3ID := persistRawObject(t, env.objs, object.SHA1, object.KindTree, t3)

	// Tree 4: non-blob .gitmodules, missing .gitattributes, large .gitattributes (via NTFS spelling)
	var t4 []byte
	t4 = append(t4, buildRawTreeEntry("100644", ".gitattributes", missingAttrID)...)
	t4 = append(t4, buildRawTreeEntry("100644", "gitatt~1", largeAttrBlob)...)
	t4 = append(t4, buildRawTreeEntry("040000", ".gitmodules", nonBlobTree)...)
	tree4ID := persistRawObject(t, env.objs, object.SHA1, object.KindTree, t4)

	c1 := persistValidCommit(t, env.objs, object.SHA1, tree1ID, nil, "c1\n")
	c2 := persistValidCommit(t, env.objs, object.SHA1, tree2ID, []object.ID{c1}, "c2\n")
	c3 := persistValidCommit(t, env.objs, object.SHA1, tree3ID, []object.ID{c2}, "c3\n")
	c4 := persistValidCommit(t, env.objs, object.SHA1, tree4ID, []object.ID{c3}, "c4\n")
	setDirectRef(t, env.refs, "refs/heads/main", c4)

	opts := fsck.DefaultOptions()
	opts.MaxGitmodulesBytes = 256
	opts.MaxGitattributesBytes = 8192

	rep, err := fsck.Check(ctx, env.parts(), opts)
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if rep.Clean() || !rep.HasErrors() {
		t.Fatalf("expected non-clean report with errors: Clean=%v HasErrors=%v", rep.Clean(), rep.HasErrors())
	}

	wantChecks := []check.ID{
		fsck.CheckGitmodulesName,
		fsck.CheckGitmodulesPath,
		fsck.CheckGitmodulesURL,
		fsck.CheckGitmodulesUpdate,
		fsck.CheckGitmodulesParse,
		fsck.CheckGitmodulesMissing,
		fsck.CheckGitmodulesLarge,
		fsck.CheckGitmodulesBlob,
		fsck.CheckGitattributesMissing,
		fsck.CheckGitattributesLarge,
		fsck.CheckGitattributesBlob,
		fsck.CheckGitattributesLineLength,
		objpolicy.CheckGitmodulesSymlink,
		objpolicy.CheckGitattributesSymlink,
		objpolicy.CheckGitignoreSymlink,
		objpolicy.CheckMailmapSymlink,
	}
	for _, cid := range wantChecks {
		matches := rep.FindingsFor(cid)
		if len(matches) == 0 {
			t.Fatalf("missing expected finding %q; all findings: %+v", cid, rep.Findings)
		}
	}
	// NUL-truncated .gitattributes must NOT emit gitattributesLineLength.
	for _, f := range rep.FindingsFor(fsck.CheckGitattributesLineLength) {
		if f.ObjectID == nulGuardedAttrBlob {
			t.Fatalf("NUL-truncated .gitattributes emitted false line-length finding: %+v", f)
		}
	}
	// gitmodulesParse has native info severity by default.
	parseFindings := rep.FindingsFor(fsck.CheckGitmodulesParse)
	if parseFindings[0].DefaultSeverity != check.SeverityInfo || parseFindings[0].EffectiveSeverity != check.SeverityInfo {
		t.Fatalf("gitmodulesParse severities = (%q, %q), want (info, info)", parseFindings[0].DefaultSeverity, parseFindings[0].EffectiveSeverity)
	}
	// Every queued metadata target completed evaluation.
	for _, qm := range rep.QueuedMetadata {
		if !qm.Evaluated {
			t.Fatalf("queued metadata target not marked Evaluated: %+v", qm)
		}
	}

	// 2. Interrupted metadata phase leaves QueuedMetadata.Evaluated == false (`REQ-integrity-metadata-context`).
	ioBoom := &object.StorageFailureError{ID: badModsBlob, Location: "objects/pack", Cause: errors.New("EIO")}
	failReader := &corruptStreamReader{
		base:     env.objs,
		failAtID: badAttrBlob,
		failErr:  ioBoom,
	}
	partsInterrupted := env.parts()
	partsInterrupted.LocalObjects = failReader
	optsNoIdentity := fsck.DefaultOptions()
	optsNoIdentity.CheckObjectIdentity = false
	optsNoIdentity.CheckPhysical = false
	_, iErr := fsck.Check(ctx, partsInterrupted, optsNoIdentity)
	if !errors.Is(iErr, object.ErrStorageFailure) {
		t.Fatalf("expected StorageFailureError, got %v", iErr)
	}
	pRep, rem, ok := fsck.PartialReportFromError(iErr)
	if !ok || len(rem) == 0 {
		t.Fatalf("PartialReportFromError = (%+v, %+v, %v)", pRep, rem, ok)
	}
	hasUnevaluated := false
	for _, qm := range pRep.QueuedMetadata {
		if qm.TargetID == badAttrBlob && !qm.Evaluated {
			hasUnevaluated = true
		}
	}
	if !hasUnevaluated {
		t.Fatalf("expected interrupted metadata target %s to remain Evaluated=false: %+v", badAttrBlob, pRep.QueuedMetadata)
	}

	// 3. Promised absent .gitmodules / .gitattributes classifies as PromisedObservation, not missing error (`REQ-integrity-promised`, `REQ-integrity-context-checks`).
	promEnv := newMemFsckEnv(t, object.SHA1)
	promStore := newStubPromisorStore(promEnv.objs)
	absentModsID, _ := object.ParseID(object.SHA1, "cccccccccccccccccccccccccccccccccccccccc")
	absentAttrID, _ := object.ParseID(object.SHA1, "dddddddddddddddddddddddddddddddddddddddd")
	var promTreeRaw []byte
	promTreeRaw = append(promTreeRaw, buildRawTreeEntry("100644", ".gitattributes", absentAttrID)...)
	promTreeRaw = append(promTreeRaw, buildRawTreeEntry("100644", ".gitmodules", absentModsID)...)
	promTreeObj, _ := object.NewLazyObject(
		mustHashRaw(object.SHA1, object.KindTree, promTreeRaw),
		object.KindTree,
		object.NewBytesContent(promTreeRaw),
		nil,
	)
	if err := promStore.PersistPromisor(ctx, promTreeObj); err != nil {
		t.Fatal(err)
	}
	promCommit := persistValidCommit(t, promEnv.objs, object.SHA1, promTreeObj.ID(), nil, "prom\n")
	setDirectRef(t, promEnv.refs, "refs/heads/main", promCommit)

	promParts := promEnv.parts()
	promParts.LocalObjects = promStore
	promParts.Promisor = promStore
	promParts.PromisorActive = true
	promRep, err := fsck.Check(ctx, promParts, fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("promised metadata Check error: %v", err)
	}
	if !promRep.Clean() || len(promRep.Findings) != 0 {
		t.Fatalf("promised metadata should be Clean without findings, got Clean=%v findings=%+v", promRep.Clean(), promRep.Findings)
	}
	if len(promRep.Promised) < 2 {
		t.Fatalf("expected Promised observations for absent .gitmodules & .gitattributes, got %+v", promRep.Promised)
	}

	// 3b. Non-canonical symlink mode `120755` emits *Symlink + badFilemode without queueing as a metadata blob (`REQ-integrity-metadata-context`, `REQ-integrity-check-mapping`),
	//     and null-OID `.gitmodules` is suppressible via `SkipIDs = [nullID]` (`REQ-integrity-skips`).
	nonCanonEnv := newMemFsckEnv(t, object.SHA1)
	symBlob := persistRawObject(t, nonCanonEnv.objs, object.SHA1, object.KindBlob, []byte("target"))
	nullOID, _ := object.SHA1.NullID()
	var ncTreeRaw []byte
	ncTreeRaw = append(ncTreeRaw, buildRawTreeEntry("120755", ".gitattributes", symBlob)...)
	ncTreeRaw = append(ncTreeRaw, buildRawTreeEntry("120755", ".gitmodules", symBlob)...)
	ncTreeRaw = append(ncTreeRaw, buildRawTreeEntry("100644", "gitmod~1", nullOID)...)
	ncTreeID := persistRawObject(t, nonCanonEnv.objs, object.SHA1, object.KindTree, ncTreeRaw)
	ncCommit := persistValidCommit(t, nonCanonEnv.objs, object.SHA1, ncTreeID, nil, "nc\n")
	setDirectRef(t, nonCanonEnv.refs, "refs/heads/main", ncCommit)

	ncOpts := fsck.DefaultOptions()
	ncOpts.SkipIDs = []object.ID{nullOID}
	ncRep, err := fsck.Check(ctx, nonCanonEnv.parts(), ncOpts)
	if err != nil {
		t.Fatalf("non-canonical symlink Check error: %v", err)
	}
	if len(ncRep.FindingsFor(objpolicy.CheckGitmodulesSymlink)) != 1 || len(ncRep.FindingsFor(objpolicy.CheckGitattributesSymlink)) != 1 {
		t.Fatalf("expected gitmodulesSymlink & gitattributesSymlink on 120755 entries: %+v", ncRep.Findings)
	}
	if len(ncRep.FindingsFor(fsck.CheckGitmodulesMissing)) != 0 {
		t.Fatalf("null-OID .gitmodules should be suppressed by SkipIDs=[nullOID]: %+v", ncRep.Findings)
	}
	for _, qm := range ncRep.QueuedMetadata {
		if qm.EntryName == ".gitmodules" || qm.EntryName == ".gitattributes" {
			t.Fatalf("120755 symlink entry was falsely queued into QueuedMetadata: %+v", qm)
		}
	}

	// 4. Property: SkipIDs suppresses contextual metadata findings while recording SkippedObjects (`REQ-integrity-skips`).
	rapid.Check(t, func(rt *rapid.T) {
		subEnv := newMemFsckEnv(t, object.SHA1)
		lineLen := rapid.IntRange(attr.MaxAttrLineLength, attr.MaxAttrLineLength+64).Draw(rt, "lineLen")
		blobID := persistRawObject(t, subEnv.objs, object.SHA1, object.KindBlob, []byte(strings.Repeat("a", lineLen)+"\n"))
		treeID := persistRawObject(t, subEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", ".gitattributes", blobID))
		commitID := persistValidCommit(t, subEnv.objs, object.SHA1, treeID, nil, "m\n")
		setDirectRef(t, subEnv.refs, "refs/heads/main", commitID)

		skip := rapid.Bool().Draw(rt, "skip")
		subOpts := fsck.DefaultOptions()
		if skip {
			subOpts.SkipIDs = []object.ID{blobID}
		}
		r, err := fsck.Check(ctx, subEnv.parts(), subOpts)
		if err != nil {
			rt.Fatal(err)
		}
		got := len(r.FindingsFor(fsck.CheckGitattributesLineLength))
		if skip {
			if got != 0 || len(r.SkippedObjects) != 1 || r.Clean() {
				rt.Fatalf("skip=true: findings=%d skipped=%v clean=%v", got, r.SkippedObjects, r.Clean())
			}
		} else if got != 1 {
			rt.Fatalf("skip=false: findings=%d, want 1", got)
		}
	})
}

func mustHashRaw(format object.Format, kind object.Kind, payload []byte) object.ID {
	hdr, _ := object.FormatObjectHeader(kind, uint64(len(payload)))
	h, _ := object.NewRawHasher(format)
	_, _ = h.Write(hdr)
	_, _ = h.Write(payload)
	id, _ := h.SumID()
	return id
}
