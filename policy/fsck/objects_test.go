package fsck_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/midx"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestObjectEnumerationIdentityRawChecksAndCapabilityGates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-storage-capabilities",
		"REQ-integrity-composition",
		"REQ-integrity-enumeration",
		"REQ-integrity-identity",
		"REQ-integrity-identity-findings",
		"REQ-integrity-raw-check",
		"REQ-integrity-raw-checks",
		"REQ-integrity-view-checks",
		"REQ-integrity-check-mapping",
		"REQ-integrity-strict",
		"REQ-integrity-type-producers",
		"REQ-integrity-data-damage",
		"REQ-integrity-live",
	)
	ctx := context.Background()

	// 1. Unreferenced object enumeration (`REQ-integrity-enumeration`) + raw check (`REQ-integrity-raw-checks`).
	env := newMemFsckEnv(t, object.SHA1)
	validBlob := persistRawObject(t, env.objs, object.SHA1, object.KindBlob, []byte("hello\n"))
	validTree := persistRawObject(t, env.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "hello.txt", validBlob))
	validCommit := persistValidCommit(t, env.objs, object.SHA1, validTree, nil, "initial\n")
	setDirectRef(t, env.refs, "refs/heads/main", validCommit)

	unreferencedBadCommit := persistRawObject(t, env.objs, object.SHA1, object.KindCommit, []byte(
		"tree "+validTree.String()+"\n"+
			"author NoEmail\n"+
			"committer Ada <ada@example.com> 1700000000 +99999\n\nunreferenced\n",
	))

	rep, err := fsck.Check(ctx, env.parts(), fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if len(rep.FindingsFor(objpolicy.CheckMissingEmail)) != 1 {
		t.Fatalf("expected missingEmail on unreferenced commit %s, got %+v", unreferencedBadCommit, rep.Findings)
	}
	if len(rep.FindingsFor(objpolicy.CheckBadTimezone)) != 1 {
		t.Fatalf("expected badTimezone on unreferenced commit %s, got %+v", unreferencedBadCommit, rep.Findings)
	}

	// 2. RequirePhysical / RequireMultiPackIndex / RequireCommitGraph / RequireBitmaps fail with ErrCapabilityUnavailable on memory store (`REQ-integrity-storage-capabilities`).
	for _, tc := range []struct {
		name   string
		mutate func(*fsck.Options)
	}{
		{"RequirePhysical", func(o *fsck.Options) { o.RequirePhysical = true }},
		{"RequireMultiPackIndex", func(o *fsck.Options) { o.RequireMultiPackIndex = true }},
		{"RequireCommitGraph", func(o *fsck.Options) { o.RequireCommitGraph = true }},
		{"RequireBitmaps", func(o *fsck.Options) { o.RequireBitmaps = true }},
	} {
		opts := fsck.DefaultOptions()
		tc.mutate(&opts)
		if _, err := fsck.Check(ctx, env.parts(), opts); !errors.Is(err, object.ErrCapabilityUnavailable) {
			t.Fatalf("%s on mem store = %v, want ErrCapabilityUnavailable", tc.name, err)
		}
	}

	// multi.Store over non-physical memory store MUST also return ErrCapabilityUnavailable when RequirePhysical=true (`REQ-integrity-storage-capabilities`),
	// and a custom PhysicalVerifier-only store (without PhysicalOptionsVerifier) MUST still execute VerifyPhysical under DefaultOptions().
	memMulti, err := multi.NewStore(env.objs)
	if err != nil {
		t.Fatal(err)
	}
	reqPhysOpts := fsck.DefaultOptions()
	reqPhysOpts.RequirePhysical = true
	if _, err := fsck.Check(ctx, fsck.Parts{Format: object.SHA1, LocalObjects: memMulti, References: env.refs}, reqPhysOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("multi.Store(mem) with RequirePhysical = %v, want ErrCapabilityUnavailable", err)
	}
	physOnly := &physicalOnlyStubReader{Reader: env.objs}
	physOnlyRep, err := fsck.Check(ctx, fsck.Parts{Format: object.SHA1, LocalObjects: physOnly, References: env.refs}, fsck.DefaultOptions())
	if err != nil || !physOnly.called || len(physOnlyRep.FindingsFor(objpolicy.CheckMissingEmail)) != 1 {
		t.Fatalf("PhysicalVerifier-only store: called=%v findings=%+v err=%v", physOnly.called, physOnlyRep.Findings, err)
	}

	// 3. Identity read failure classification (`REQ-integrity-identity`, `REQ-integrity-identity-findings`).
	idEnv := newMemFsckEnv(t, object.SHA1)
	bGood := persistRawObject(t, idEnv.objs, object.SHA1, object.KindBlob, []byte("abcde"))
	bFraming := persistRawObject(t, idEnv.objs, object.SHA1, object.KindBlob, []byte("12345"))
	bBogusType := persistRawObject(t, idEnv.objs, object.SHA1, object.KindBlob, []byte("xyz"))

	csr := &corruptStreamReader{
		base: idEnv.objs,
		badBodyIDs: map[object.ID][]byte{
			bGood: []byte("ABcde"),
		},
		corruptIDs: map[object.ID]error{
			bFraming:   &object.CorruptError{ID: bFraming, Detail: "truncated deflate block"},
			bBogusType: &object.CorruptError{ID: bBogusType, DeclaredType: []byte("bogus"), Detail: "unknown object header"},
		},
	}
	idParts := idEnv.parts()
	idParts.LocalObjects = csr
	idOpts := fsck.DefaultOptions()
	idOpts.CheckPhysical = false

	idRep, err := fsck.Check(ctx, idParts, idOpts)
	if err != nil {
		t.Fatalf("identity Check error: %v", err)
	}
	hashFindings := idRep.FindingsByCategory(fsck.CategoryHashMismatch)
	if len(hashFindings) != 1 || hashFindings[0].ObjectID != bGood {
		t.Fatalf("CategoryHashMismatch = %+v, want exact 1 for %s", hashFindings, bGood)
	}
	corruptFindings := idRep.FindingsByCategory(fsck.CategoryCorruptObject)
	if len(corruptFindings) != 2 {
		t.Fatalf("CategoryCorruptObject = %+v, want 2 (bFraming + bBogusType)", corruptFindings)
	}
	unknownTypeFindings := idRep.FindingsFor(objpolicy.CheckUnknownType)
	if len(unknownTypeFindings) != 1 || unknownTypeFindings[0].DeclaredType != "bogus" {
		t.Fatalf("CheckUnknownType = %+v, want DeclaredType=\"bogus\"", unknownTypeFindings)
	}

	// When CheckObjectContent=false, recordObjectReadDamage must NOT emit CheckUnknownType (`REQ-integrity-options`).
	idOnlyOpts := idOpts.Clone()
	idOnlyOpts.CheckObjectContent = false
	idOnlyRep, err := fsck.Check(ctx, idParts, idOnlyOpts)
	if err != nil {
		t.Fatal(err)
	}
	if len(idOnlyRep.FindingsFor(objpolicy.CheckUnknownType)) != 0 {
		t.Fatalf("CheckObjectContent=false leaked CheckUnknownType: %+v", idOnlyRep.Findings)
	}

	// 4. Property: Strict promotes warning defaults to error while preserving info defaults (`REQ-integrity-strict`).
	rapid.Check(t, func(rt *rapid.T) {
		pEnv := newMemFsckEnv(t, object.SHA1)
		blobID := persistRawObject(t, pEnv.objs, object.SHA1, object.KindBlob, []byte("v"))
		var rawTree []byte
		rawTree = append(rawTree, buildRawTreeEntry("0100644", "a.txt", blobID)...)
		rawTree = append(rawTree, buildRawTreeEntry("100664", "b.txt", blobID)...)
		treeID := persistRawObject(t, pEnv.objs, object.SHA1, object.KindTree, rawTree)
		commitID := persistValidCommit(t, pEnv.objs, object.SHA1, treeID, nil, "p\n")
		setDirectRef(t, pEnv.refs, "refs/heads/main", commitID)

		strict := rapid.Bool().Draw(rt, "strict")
		pOpts := fsck.DefaultOptions()
		pOpts.Strict = strict
		r, err := fsck.Check(ctx, pEnv.parts(), pOpts)
		if err != nil {
			rt.Fatal(err)
		}
		zp := r.FindingsFor(objpolicy.CheckZeroPaddedFilemode)
		bf := r.FindingsFor(objpolicy.CheckBadFilemode)
		if len(zp) != 1 || len(bf) != 1 {
			rt.Fatalf("findings count mismatch: zp=%d bf=%d", len(zp), len(bf))
		}
		wantZP := check.SeverityWarning
		if strict {
			wantZP = check.SeverityError
		}
		if zp[0].DefaultSeverity != check.SeverityWarning || zp[0].EffectiveSeverity != wantZP {
			rt.Fatalf("zeroPaddedFilemode strict=%v: got (%q, %q)", strict, zp[0].DefaultSeverity, zp[0].EffectiveSeverity)
		}
		if bf[0].DefaultSeverity != check.SeverityInfo || bf[0].EffectiveSeverity != check.SeverityInfo {
			rt.Fatalf("badFilemode strict=%v must remain info: got (%q, %q)", strict, bf[0].DefaultSeverity, bf[0].EffectiveSeverity)
		}

		// Composition invariant (`REQ-integrity-composition`): fsck raw findings on treeID match objpolicy.CheckRawObject exactly without weakening rules.
		directRep, cErr := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("tree"), object.NewBytesContent(rawTree), objpolicy.Options{
			Strict:             strict,
			LargePathnameLimit: pOpts.LargePathnameLimit,
		})
		if cErr != nil {
			rt.Fatal(cErr)
		}
		var fsckTreeChecks []check.ID
		for _, f := range r.Findings {
			if f.ObjectID == treeID && f.Category == fsck.CategoryNativeCheck {
				fsckTreeChecks = append(fsckTreeChecks, f.Check)
			}
		}
		if len(fsckTreeChecks) != len(directRep.Findings) {
			rt.Fatalf("fsck tree findings = %v, direct CheckRawObject = %+v", fsckTreeChecks, directRep.Findings)
		}
	})
}

func TestPhysicalDirectoryCopiesAlternatesAndAccelerators(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-provenance",
		"REQ-integrity-physical",
		"REQ-integrity-pack-index",
		"REQ-integrity-midx-selection",
		"REQ-integrity-commit-graph",
		"REQ-integrity-graph-selection",
		"REQ-integrity-bitmaps",
		"REQ-integrity-accelerator-report",
		"REQ-integrity-success",
		"REQ-integrity-live",
	)
	ctx := context.Background()

	root := t.TempDir()
	altDir := filepath.Join(root, "alt-objects")
	localDir := filepath.Join(root, "local-objects")

	altStore := openBrickDirSource(t, altDir, nil, object.SHA1)
	altBlob := persistRawObject(t, altStore, object.SHA1, object.KindBlob, []byte("shared content\n"))
	altTree := persistRawObject(t, altStore, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "shared.txt", altBlob))
	altCommit := persistValidCommit(t, altStore, object.SHA1, altTree, nil, "alt root\n")

	wRes, err := pack.Write(ctx, altStore, []object.ID{altBlob, altTree, altCommit}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := altStore.PublishPackBytes(ctx, wRes.PackBytes, objpack.PackPublishOptions{
		WriteReverseIndex: true,
	}); err != nil {
		t.Fatal(err)
	}
	midxOpts := midx.DefaultCandidateWriteOptions()
	midxOpts.WriteReverseIndex = true
	if err := altStore.WriteMIDX(ctx, midxOpts); err != nil {
		t.Fatal(err)
	}
	bmPath, err := altStore.WriteBitmap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := altStore.WriteCommitGraph(ctx, objcommitgraph.DefaultWriteOptions()); err != nil {
		t.Fatal(err)
	}

	localStore := openBrickDirSource(t, localDir, []*brickDirSource{altStore}, object.SHA1)
	localCommit := persistValidCommit(t, localStore, object.SHA1, altTree, []object.ID{altCommit}, "local child\n")
	localCGOpts := objcommitgraph.DefaultWriteOptions()
	localCGOpts.Split = commitgraph.SplitMerge
	if err := localStore.WriteCommitGraph(ctx, localCGOpts); err != nil {
		t.Fatal(err)
	}

	env := newMemFsckEnv(t, object.SHA1)
	setDirectRef(t, env.refs, "refs/heads/main", localCommit)

	parts := fsck.Parts{
		Format:           object.SHA1,
		LocalObjects:     localStore,
		AlternateObjects: []object.Reader{altStore},
		References:       env.refs,
	}
	opts := fsck.DefaultOptions()
	opts.RequirePhysical = true
	opts.RequireMultiPackIndex = true
	opts.RequireCommitGraph = true

	cleanRep, err := fsck.Check(ctx, parts, opts)
	if err != nil {
		t.Fatalf("clean directory Check error: %v", err)
	}
	if !cleanRep.Clean() || len(cleanRep.Sources) != 2 {
		t.Fatalf("expected Clean 2-source report, got Clean=%v sources=%+v findings=%+v", cleanRep.Clean(), cleanRep.Sources, cleanRep.Findings)
	}

	// Write a corrupt duplicate loose copy of altBlob in localDir (`REQ-integrity-physical`).
	hexStr := altBlob.String()
	looseShard := filepath.Join(localDir, hexStr[:2])
	if err := os.MkdirAll(looseShard, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(looseShard, hexStr[2:]), zlibCompress(t, []byte("blob 15\x00TAMPERED BYTES\n")), 0o444); err != nil {
		t.Fatal(err)
	}

	// Write a loose object with an unknown header type "bogus 3\x00abc" in localDir.
	bogusID, _ := object.ParseID(object.SHA1, "efefefefefefefefefefefefefefefefefefefef")
	bogusShard := filepath.Join(localDir, bogusID.String()[:2])
	if err := os.MkdirAll(bogusShard, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bogusShard, bogusID.String()[2:]), zlibCompress(t, []byte("bogus 3\x00abc")), 0o444); err != nil {
		t.Fatal(err)
	}

	dupRep, err := fsck.Check(ctx, parts, opts)
	if err != nil {
		t.Fatalf("damaged duplicate Check error: %v", err)
	}
	if dupRep.Clean() {
		t.Fatal("expected damaged duplicate loose copy to fail Clean()")
	}
	hm := dupRep.FindingsByCategory(fsck.CategoryHashMismatch)
	if len(hm) == 0 || hm[0].ObjectID != altBlob || hm[0].Source != fsck.SourceLocal {
		t.Fatalf("expected local CategoryHashMismatch for %s, got %+v", altBlob, hm)
	}
	unk := dupRep.FindingsFor(objpolicy.CheckUnknownType)
	if len(unk) == 0 || unk[0].DeclaredType != "bogus" {
		t.Fatalf("expected CheckUnknownType with DeclaredType=\"bogus\", got %+v", unk)
	}

	// Corrupt alternate's bitmap trailer byte BEFORE corrupting MIDX -> CategoryBitmapDamage (`REQ-integrity-bitmaps`, `REQ-integrity-accelerator-report`).
	bmBytes, err := os.ReadFile(bmPath)
	if err != nil {
		t.Fatal(err)
	}
	bmBytes[len(bmBytes)-1] ^= 0xff
	if err := os.Chmod(bmPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bmPath, bmBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	bmRep, err := fsck.Check(ctx, parts, opts)
	if err != nil {
		t.Fatalf("corrupt bitmap Check error: %v", err)
	}
	bmDmg := bmRep.FindingsByCategory(fsck.CategoryBitmapDamage)
	if len(bmDmg) == 0 || bmDmg[0].Source != fsck.SourceAlternate || bmDmg[0].Check != "" {
		t.Fatalf("expected SourceAlternate CategoryBitmapDamage without synthetic Check ID, got %+v", bmDmg)
	}

	// Corrupt alternate's commit-graph trailer byte -> CategoryCommitGraphDamage (`REQ-integrity-commit-graph`, `REQ-integrity-graph-selection`).
	cgPath := filepath.Join(altDir, "info", "commit-graph")
	cgBytes, err := os.ReadFile(cgPath)
	if err != nil {
		t.Fatal(err)
	}
	cgBytes[len(cgBytes)-1] ^= 0xff
	if err := os.Chmod(cgPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cgPath, cgBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	cgRep, err := fsck.Check(ctx, parts, opts)
	if err != nil {
		t.Fatalf("corrupt commit-graph Check error: %v", err)
	}
	cgDmg := cgRep.FindingsByCategory(fsck.CategoryCommitGraphDamage)
	if len(cgDmg) == 0 || cgDmg[0].Source != fsck.SourceAlternate || cgDmg[0].Check != "" {
		t.Fatalf("expected SourceAlternate CategoryCommitGraphDamage without synthetic Check ID, got %+v", cgDmg)
	}

	// Corrupt alternate's MIDX trailer byte -> must emit CategoryMIDXDamage with SourceAlternate!
	midxPath := filepath.Join(altDir, "pack", "multi-pack-index")
	midxBytes, err := os.ReadFile(midxPath)
	if err != nil {
		t.Fatal(err)
	}
	midxBytes[len(midxBytes)-1] ^= 0xff
	if err := os.Chmod(midxPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(midxPath, midxBytes, 0o444); err != nil {
		t.Fatal(err)
	}

	midxRep, err := fsck.Check(ctx, parts, opts)
	if err != nil {
		t.Fatalf("corrupt MIDX Check error: %v", err)
	}
	midxDmg := midxRep.FindingsByCategory(fsck.CategoryMIDXDamage)
	if len(midxDmg) == 0 || midxDmg[0].Source != fsck.SourceAlternate {
		t.Fatalf("expected SourceAlternate CategoryMIDXDamage, got %+v", midxDmg)
	}

	// Disabled MIDX / CommitGraph / Bitmaps record PhaseOmitted (`REQ-integrity-midx-selection`, `REQ-integrity-graph-selection`).
	disabledOpts := fsck.DefaultOptions()
	disabledOpts.CheckMultiPackIndex = false
	disabledOpts.CheckCommitGraph = false
	disabledOpts.CheckBitmaps = false
	disabledRep, err := fsck.Check(ctx, parts, disabledOpts)
	if err != nil {
		t.Fatal(err)
	}
	omittedCount := 0
	for _, ph := range disabledRep.Phases {
		if (ph.Phase == fsck.PhaseMultiPackIndex || ph.Phase == fsck.PhaseCommitGraph || ph.Phase == fsck.PhaseBitmaps) && ph.Status == fsck.PhaseOmitted {
			omittedCount++
		}
	}
	if omittedCount != 3 {
		t.Fatalf("expected 3 omitted accelerator phases when disabled, got phases=%+v", disabledRep.Phases)
	}
	for _, s := range disabledRep.Sources {
		if s.MIDXStatus != fsck.PhaseOmitted || s.CommitGraphStatus != fsck.PhaseOmitted || s.BitmapStatus != fsck.PhaseOmitted {
			t.Fatalf("expected SourceSummary accelerator statuses to be PhaseOmitted, got %+v", s)
		}
	}
	if len(disabledRep.FindingsByCategory(fsck.CategoryMIDXDamage)) != 0 {
		t.Fatalf("CheckMultiPackIndex=false leaked CategoryMIDXDamage: %+v", disabledRep.Findings)
	}

	// External multi.NewStore(localStore, altStore) partitions local vs alternate sources automatically (`REQ-architecture-substitution`).
	compMulti, err := multi.NewStore(localStore, altStore)
	if err != nil {
		t.Fatal(err)
	}
	compRep, err := fsck.Check(ctx, fsck.Parts{Format: object.SHA1, LocalObjects: compMulti, References: env.refs}, disabledOpts)
	if err != nil || len(compRep.Sources) != 2 {
		t.Fatalf("multi.NewStore SourcePartitionProvider = (%d sources, %v)", len(compRep.Sources), err)
	}

	// Corrupt .rev sidecar and orphaned .idx in localDir -> CategoryPackIndexDamage with SubjectPackIndex (`REQ-integrity-pack-index`),
	// AND fallback content/link checking still runs on altTree/altBlob via intact altStore (`REQ-integrity-physical`, `REQ-integrity-closure`).
	localPackRes, err := pack.Write(ctx, localStore, []object.ID{localCommit}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := localStore.PublishPackBytes(ctx, localPackRes.PackBytes, objpack.PackPublishOptions{WriteReverseIndex: true}); err != nil {
		t.Fatal(err)
	}
	packEntries, _ := os.ReadDir(filepath.Join(localDir, "pack"))
	for _, pe := range packEntries {
		if filepath.Ext(pe.Name()) == ".rev" {
			p := filepath.Join(localDir, "pack", pe.Name())
			_ = os.Chmod(p, 0o644)
			_ = os.WriteFile(p, []byte("corrupt-rev-sidecar"), 0o444)
		}
	}
	orphanIdxPath := filepath.Join(localDir, "pack", "pack-dddddddddddddddddddddddddddddddddddddddd.idx")
	if err := os.WriteFile(orphanIdxPath, []byte("bad-idx"), 0o444); err != nil {
		t.Fatal(err)
	}
	packIdxRep, err := fsck.Check(ctx, parts, disabledOpts)
	if err != nil {
		t.Fatalf("pack-index damage Check failed operationally: %v", err)
	}
	pidxDmg := packIdxRep.FindingsByCategory(fsck.CategoryPackIndexDamage)
	if len(pidxDmg) < 2 || pidxDmg[0].Subject != fsck.SubjectPackIndex {
		t.Fatalf("expected >= 2 CategoryPackIndexDamage findings with SubjectPackIndex, got %+v", pidxDmg)
	}
}

type physicalOnlyStubReader struct {
	object.Reader
	called bool
}

func (p *physicalOnlyStubReader) Each(ctx context.Context, fn func(object.ID) error) error {
	sc, _ := object.UnwrapAs[object.Scanner](p.Reader)
	return sc.Each(ctx, fn)
}

func (p *physicalOnlyStubReader) Format() object.Format {
	return object.SHA1
}

func (p *physicalOnlyStubReader) VerifyPhysical(context.Context) (object.VerifyReport, error) {
	p.called = true
	return object.VerifyReport{CheckedLoose: []string{"stub"}}, nil
}

type packFirstDirSource struct {
	*multi.Union
	objectsDir string
	altSources []*packFirstDirSource
	loose      *objloose.Store
	packs      *objpack.Store
	midx       *objmidx.Store
	cg         *objcommitgraph.Store
	localView  *packFirstLocalView
}

type packFirstLocalView struct {
	src *packFirstDirSource
	u   *multi.Union
}

func (v *packFirstLocalView) Format() object.Format { return object.SHA1 }
func (v *packFirstLocalView) Has(ctx context.Context, id object.ID) (bool, error) {
	return v.u.Has(ctx, id)
}
func (v *packFirstLocalView) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return v.u.Object(ctx, id)
}
func (v *packFirstLocalView) Each(ctx context.Context, fn func(object.ID) error) error {
	return v.u.Each(ctx, fn)
}
func (v *packFirstLocalView) ResolvePrefix(ctx context.Context, p string) (object.ID, error) {
	return v.u.ResolvePrefix(ctx, p)
}
func (v *packFirstLocalView) MemberReaders() []object.Reader {
	return []object.Reader{v.src.midx, v.src.packs, v.src.loose}
}
func (v *packFirstLocalView) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return v.u.VerifyPhysical(ctx)
}
func (v *packFirstLocalView) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	return v.u.VerifyPhysicalWithOptions(ctx, opts)
}
func (v *packFirstLocalView) VerifyMIDX(ctx context.Context) (object.VerifyReport, error) {
	return v.src.midx.VerifyMIDX(ctx)
}
func (v *packFirstLocalView) VerifyCommitGraph(ctx context.Context, opts commitgraph.VerifyOptions) (commitgraph.VerifyReport, error) {
	return v.src.cg.VerifyLocal(ctx, opts)
}
func (v *packFirstLocalView) VerifyBitmaps(ctx context.Context) (bitmap.VerifyReport, error) {
	return v.src.packs.VerifyAllBitmaps(ctx, v.src.Union, objpack.DefaultBitmapVerifyOptions())
}

func (s *packFirstDirSource) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if s.cg != nil {
		return s.cg.Object(ctx, id)
	}
	return s.Union.Object(ctx, id)
}
func (s *packFirstDirSource) Persist(ctx context.Context, objs ...object.Object) error {
	return s.loose.Persist(ctx, objs...)
}
func (s *packFirstDirSource) LocalObjectSource() object.Reader { return s.localView }
func (s *packFirstDirSource) AlternateObjectSources() []object.Reader {
	out := make([]object.Reader, 0, len(s.altSources))
	for _, a := range s.altSources {
		out = append(out, a.localView)
	}
	return out
}

func openPackFirstDirSource(t *testing.T, objectsDir string, alts []*packFirstDirSource) *packFirstDirSource {
	t.Helper()
	ctx := context.Background()
	packDir := filepath.Join(objectsDir, "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	looseSt, err := objloose.Open(ctx, objectsDir, object.SHA1, objloose.Options{})
	if err != nil {
		t.Fatal(err)
	}
	packSt, err := objpack.Open(context.Background(), packDir, object.SHA1, objpack.Options{
		RequirePackForIdx: true,
		IgnoreCorruptRev:  true,
		LexicalOrder:      true,
		ReadReverseIndex:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = packSt.Close() })
	midxSt, err := objmidx.Open(context.Background(), packDir, object.SHA1, packSt, objmidx.Options{})
	if err != nil {
		t.Fatal(err)
	}
	localU, err := multi.NewUnion(object.SHA1, midxSt, packSt, looseSt)
	if err != nil {
		t.Fatal(err)
	}
	tiers := []multi.Tier{multi.LocalTier(midxSt), multi.LocalTier(packSt), multi.LocalTier(looseSt)}
	var altDirs []string
	for _, a := range alts {
		altDirs = append(altDirs, a.objectsDir)
		tiers = append(tiers, multi.ExternalTier(a.midx), multi.ExternalTier(a.packs), multi.ExternalTier(a.loose))
	}
	dynU, err := multi.NewDynamicUnion(object.SHA1, multi.StaticTiers(tiers...), multi.UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cgSt, err := objcommitgraph.Open(ctx, objectsDir, altDirs, object.SHA1, dynU, nil, objcommitgraph.Options{
		CreateParents: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cgSt.Close() })
	src := &packFirstDirSource{
		Union:      dynU,
		objectsDir: objectsDir,
		altSources: alts,
		loose:      looseSt,
		packs:      packSt,
		midx:       midxSt,
		cg:         cgSt,
	}
	src.localView = &packFirstLocalView{src: src, u: localU}
	return src
}

func TestCheckRepositoryDamagedSiblingIndexesAndPartitionedAlternates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Build a repository with pack-before-loose tier order, commit-graph synthesis enabled,
	//    a packed root commit + pack .bitmap + commit-graph, a loose child commit referencing a
	//    malformed .gitmodules blob, a ref `refs/heads/missing` pointing to an absent OID, and
	//    post-open corrupt `pack-000...idx` + orphaned `pack-111...idx` (missing .pack).
	env := newMemFsckEnv(t, object.SHA1)
	localSrc := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "objects"), nil)
	repo, err := repository.NewContext(ctx, localSrc, env.refs, repository.Options{})
	if err != nil {
		t.Fatalf("repository.NewContext: %v", err)
	}

	bRoot, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("root-file\n"))
	eRoot, _ := object.NewEntry("root.txt", object.ModeRegular, bRoot)
	tRoot, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eRoot})
	sig := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000100}}
	cRoot, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tRoot, Author: sig, Committer: sig, Message: object.NewStringContent("root\n"),
	})

	_ = env.objs.Persist(ctx, bRoot, tRoot, cRoot)
	wr, err := pack.Write(ctx, env.objs, []object.ID{bRoot.ID(), tRoot.ID(), cRoot.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	pf, err := localSrc.packs.PublishPackBytes(ctx, wr.PackBytes, objpack.PackPublishOptions{WriteReverseIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := localSrc.packs.WritePackBitmap(ctx, localSrc.localView, pf.Name(), objpack.DefaultBitmapWriteOptions()); err != nil {
		t.Fatalf("WritePackBitmap: %v", err)
	}
	cgOpts := objcommitgraph.DefaultWriteOptions()
	cgOpts.Selection = commitgraph.SelectCommits
	cgOpts.Commits = []object.ID{cRoot.ID()}
	if _, err := localSrc.cg.Write(ctx, cgOpts); err != nil {
		t.Fatalf("WriteCommitGraph: %v", err)
	}

	// Loose child commit with malformed .gitmodules (`[submodule "../bad"]`).
	gmBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("[submodule \"../bad\"]\n\tpath = sub\n\turl = https://example.com/sub.git\n"))
	eGM, _ := object.NewEntry(".gitmodules", object.ModeRegular, gmBlob)
	tChild, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eGM, eRoot})
	cChild, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: tChild, Parents: []object.Commit{cRoot}, Author: sig, Committer: sig, Message: object.NewStringContent("child\n"),
	})
	if err := localSrc.Persist(ctx, gmBlob); err != nil {
		t.Fatal(err)
	}
	if err := localSrc.Persist(ctx, tChild); err != nil {
		t.Fatal(err)
	}
	if err := localSrc.Persist(ctx, cChild); err != nil {
		t.Fatal(err)
	}

	missingOID, _ := object.ParseID(object.SHA1, "9999999999999999999999999999999999999999")
	setDirectRef(t, env.refs, "refs/heads/main", cChild.ID())
	setDirectRef(t, env.refs, "refs/heads/missing", missingOID)

	// Inject BOTH a corrupt .idx AND an orphaned .idx on disk after repository open.
	packDir := filepath.Join(localSrc.objectsDir, "pack")
	_ = os.WriteFile(filepath.Join(packDir, "pack-"+strings.Repeat("0", 40)+".idx"), []byte("corrupt-idx"), 0o644)
	_ = os.WriteFile(filepath.Join(packDir, "pack-"+strings.Repeat("0", 40)+".pack"), []byte("corrupt-pack"), 0o644)
	_ = os.WriteFile(filepath.Join(packDir, "pack-"+strings.Repeat("1", 40)+".idx"), []byte("orphan-idx"), 0o644)

	rep, err := fsck.CheckRepository(ctx, repo, fsck.DefaultOptions())
	if err != nil {
		t.Fatalf("CheckRepository aborted operationally on broken/orphaned sibling .idx: %v", err)
	}
	if rep.Clean() {
		t.Fatal("expected non-clean report on broken/orphaned .idx")
	}
	if len(rep.FindingsByCategory(fsck.CategoryPackIndexDamage)) < 2 {
		t.Fatalf("expected >= 2 CategoryPackIndexDamage findings, got %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckGitmodulesName)) == 0 {
		t.Fatalf("expected CheckGitmodulesName on intact loose .gitmodules blob, got %+v", rep.Findings)
	}
	for _, f := range rep.FindingsByCategory(fsck.CategoryCorruptObject) {
		if f.ObjectID == gmBlob.ID() || f.ObjectID == missingOID {
			t.Fatalf("broken sibling .idx was misattributed as CategoryCorruptObject on %s: %+v", f.ObjectID, f)
		}
	}
	for _, f := range rep.FindingsByCategory(fsck.CategoryMissing) {
		if f.ObjectID == missingOID {
			t.Fatalf("indeterminate ref target %s under unreadable .idx was falsely reported CategoryMissing: %+v", missingOID, f)
		}
	}
	if len(rep.FindingsByCategory(fsck.CategoryCommitGraphDamage)) != 0 || len(rep.FindingsByCategory(fsck.CategoryBitmapDamage)) != 0 {
		t.Fatalf("unexpected accelerator damage findings on sound graph/bitmap: %+v", rep.Findings)
	}
	phaseStatus := make(map[fsck.PhaseKind]fsck.PhaseStatus, len(rep.Phases))
	for _, ph := range rep.Phases {
		phaseStatus[ph.Phase] = ph.Status
	}
	if phaseStatus[fsck.PhaseReferences] != fsck.PhaseBlocked {
		t.Fatalf("PhaseReferences = %q, want PhaseBlocked when missingOID presence is indeterminate", phaseStatus[fsck.PhaseReferences])
	}
	if phaseStatus[fsck.PhaseCommitGraph] != fsck.PhaseCompleted || phaseStatus[fsck.PhaseBitmaps] != fsck.PhaseCompleted {
		t.Fatalf("accelerator phases = (cg=%q, bm=%q), want both PhaseCompleted", phaseStatus[fsck.PhaseCommitGraph], phaseStatus[fsck.PhaseBitmaps])
	}

	// 2. Passing a SourcePartitionProvider store (with commit-graph synthesis active and a transitive alternate)
	//    in Parts.AlternateObjects unwraps to its local view (bypassing commit-graph synthesis so raw commit defects
	//    are caught when CheckPhysical=false) and expands transitive alternates into distinct SourceAlternate entries!
	alt2 := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "alt2-objects"), nil)
	bAlt2, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("in-alt2\n"))
	_ = alt2.Persist(ctx, bAlt2)

	alt1 := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "alt1-objects"), []*packFirstDirSource{alt2})
	eAlt2, _ := object.NewEntry("f.txt", object.ModeRegular, bAlt2)
	tAlt1, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eAlt2})
	_ = alt1.Persist(ctx, tAlt1)
	rawBadTZCommit := []byte("tree " + tAlt1.ID().String() + "\nauthor A <a@example.com> 1700000100 +000\ncommitter A <a@example.com> 1700000100 +0000\n\nbad tz\n")
	badTZID := persistRawObject(t, alt1.loose, object.SHA1, object.KindCommit, rawBadTZCommit)
	alt1CG := objcommitgraph.DefaultWriteOptions()
	alt1CG.Selection = commitgraph.SelectCommits
	alt1CG.Commits = []object.ID{badTZID}
	_, _ = alt1.cg.Write(ctx, alt1CG)

	frontLocal := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "front-objects"), nil)
	noPhysOpts := fsck.DefaultOptions()
	noPhysOpts.CheckPhysical = false
	noPhysOpts.CheckMultiPackIndex = false
	noPhysOpts.CheckCommitGraph = false
	noPhysOpts.CheckBitmaps = false
	altPartRep, err := fsck.Check(ctx, fsck.Parts{
		Format:           object.SHA1,
		LocalObjects:     frontLocal,
		AlternateObjects: []object.Reader{alt1},
		References:       newMemFsckEnv(t, object.SHA1).refs,
	}, noPhysOpts)
	if err != nil {
		t.Fatalf("Check with SourcePartitionProvider in AlternateObjects: %v", err)
	}
	if len(altPartRep.Sources) != 3 {
		t.Fatalf("len(Sources) = %d, want 3 (local + alt1 + transitive alt2)", len(altPartRep.Sources))
	}
	if len(altPartRep.FindingsFor(objpolicy.CheckBadTimezone)) == 0 {
		t.Fatalf("expected CheckBadTimezone on raw commit in alt1 (commit-graph synthesis must be bypassed): %+v", altPartRep.Findings)
	}

	// 3. ConnectivityOnly mode (enumeration & physical checks omitted) on localSrc with corrupt .idx
	//    and unheld `missingOID` ref target: must emit CategoryPackIndexDamage with `.idx` FilePath and
	//    empty ObjectID, record PhaseReferences == PhaseBlocked, and NEVER blame missingOID as CategoryCorruptObject!
	connOnlyOpts := fsck.ConnectivityOnlyOptions()
	connOnlyOpts.EvaluateDangling = false
	connOnlyOpts.ReportDangling = false
	connOnlyOpts.ReportUnreachable = false
	connOnlyRep, err := fsck.CheckRepository(ctx, repo, connOnlyOpts)
	if err != nil {
		t.Fatalf("ConnectivityOnly CheckRepository aborted operationally: %v", err)
	}
	connPidx := connOnlyRep.FindingsByCategory(fsck.CategoryPackIndexDamage)
	if len(connPidx) == 0 || connPidx[0].FilePath == "" || connPidx[0].ObjectID.IsSet() {
		t.Fatalf("ConnectivityOnly CategoryPackIndexDamage = %+v, want non-empty FilePath and unset ObjectID", connPidx)
	}
	for _, f := range connOnlyRep.FindingsByCategory(fsck.CategoryCorruptObject) {
		if f.ObjectID == missingOID {
			t.Fatalf("ConnectivityOnly misattributed corrupt .idx to %s: %+v", missingOID, f)
		}
	}
	connPhases := make(map[fsck.PhaseKind]fsck.PhaseStatus, len(connOnlyRep.Phases))
	for _, ph := range connOnlyRep.Phases {
		connPhases[ph.Phase] = ph.Status
	}
	if connPhases[fsck.PhaseObjectEnumeration] != fsck.PhaseOmitted || connPhases[fsck.PhaseReferences] != fsck.PhaseBlocked {
		t.Fatalf("ConnectivityOnly phases = (enum=%q, refs=%q), want (omitted, blocked)", connPhases[fsck.PhaseObjectEnumeration], connPhases[fsck.PhaseReferences])
	}

	// 4. CheckPhysical: false with corrupt .mtimes sidecar and AlternateObjects[0] scan damage:
	//    corrupt .mtimes is classified as CategoryPackIndexDamage ("mtimes-table") with FilePath, and
	//    scan damage in AlternateObjects[0] under ConnectivityOnly is attributed to SourceAlternate!
	mtimesCheckSrc := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "mtimes-objs"), nil)
	mtimesPf, err := mtimesCheckSrc.packs.PublishPackBytes(ctx, wr.PackBytes, objpack.PackPublishOptions{
		CruftMtimes: map[object.ID]uint32{bRoot.ID(): 1700000000, tRoot.ID(): 1700000000, cRoot.ID(): 1700000000},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt .mtimes and bump .idx mtime so Rescan reopens the packfile and hits DecodeMtimes.
	_ = os.Chmod(mtimesPf.MtimesPath(), 0o644)
	_ = os.WriteFile(mtimesPf.MtimesPath(), []byte("corrupt-mtimes"), 0o444)
	_ = os.Remove(filepath.Join(mtimesCheckSrc.objectsDir, "pack", "pack-"+strings.Repeat("9", 40)+".idx"))
	mtimesRep, err := fsck.Check(ctx, fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: mtimesCheckSrc.localView,
	}, noPhysOpts)
	if err != nil {
		t.Fatalf("CheckPhysical=false corrupt .mtimes failed: %v", err)
	}
	foundMtimesDmg := false
	for _, f := range mtimesRep.FindingsByCategory(fsck.CategoryPackIndexDamage) {
		if f.SubCheck == "mtimes-table" && strings.HasSuffix(f.FilePath, ".mtimes") {
			foundMtimesDmg = true
		}
	}
	if !foundMtimesDmg {
		// Force a fresh packStore that has not cached mtimesPf before .mtimes corruption.
		freshPackDir := filepath.Join(t.TempDir(), "fresh-mtimes-objs")
		freshSrc := openPackFirstDirSource(t, freshPackDir, nil)
		fpf, fErr := freshSrc.packs.PublishPackBytes(ctx, wr.PackBytes, objpack.PackPublishOptions{
			CruftMtimes: map[object.ID]uint32{bRoot.ID(): 1700000000, tRoot.ID(): 1700000000, cRoot.ID(): 1700000000},
		})
		if fErr != nil {
			t.Fatal(fErr)
		}
		// Add a second stem copy whose .mtimes is corrupt so Rescan decodes it fresh!
		idxBytes, _ := os.ReadFile(fpf.IndexPath())
		packBytes, _ := os.ReadFile(fpf.PackPath())
		stem2 := filepath.Join(freshPackDir, "pack", "pack-"+strings.Repeat("2", 40))
		_ = os.WriteFile(stem2+".idx", idxBytes, 0o644)
		_ = os.WriteFile(stem2+".pack", packBytes, 0o644)
		_ = os.WriteFile(stem2+".mtimes", []byte("corrupt-mtimes"), 0o644)
		mtimesRep2, mErr := fsck.Check(ctx, fsck.Parts{
			Format:       object.SHA1,
			LocalObjects: freshSrc.localView,
		}, noPhysOpts)
		if mErr != nil {
			t.Fatalf("fresh CheckPhysical=false corrupt .mtimes failed: %v", mErr)
		}
		for _, f := range mtimesRep2.FindingsByCategory(fsck.CategoryPackIndexDamage) {
			if f.SubCheck == "mtimes-table" && strings.HasSuffix(f.FilePath, ".mtimes") {
				foundMtimesDmg = true
			}
		}
		if !foundMtimesDmg {
			t.Fatalf("expected CategoryPackIndexDamage(mtimes-table) with .mtimes FilePath, got %+v", mtimesRep2.Findings)
		}
	}

	// Scan damage in AlternateObjects[0] under ConnectivityOnly is attributed to SourceAlternate (AlternateIndex: 0)!
	cleanLocal := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "clean-local"), nil)
	brokenAlt := openPackFirstDirSource(t, filepath.Join(t.TempDir(), "broken-alt"), nil)
	_ = os.WriteFile(filepath.Join(brokenAlt.objectsDir, "pack", "pack-"+strings.Repeat("a", 40)+".idx"), []byte("bad-alt-idx"), 0o644)
	_ = os.WriteFile(filepath.Join(brokenAlt.objectsDir, "pack", "pack-"+strings.Repeat("a", 40)+".pack"), []byte("bad-alt-pack"), 0o644)
	altRefEnv := newMemFsckEnv(t, object.SHA1)
	setDirectRef(t, altRefEnv.refs, "refs/heads/missing", missingOID)
	altScanRep, err := fsck.Check(ctx, fsck.Parts{
		Format:           object.SHA1,
		LocalObjects:     cleanLocal.localView,
		AlternateObjects: []object.Reader{brokenAlt.localView},
		References:       altRefEnv.refs,
	}, connOnlyOpts)
	if err != nil {
		t.Fatalf("AlternateObjects ConnectivityOnly scan damage failed: %v", err)
	}
	altScanFindings := altScanRep.FindingsByCategory(fsck.CategoryPackIndexDamage)
	if len(altScanFindings) != 1 || altScanFindings[0].Source != fsck.SourceAlternate || altScanFindings[0].AlternateIndex != 0 {
		t.Fatalf("AlternateObjects scan damage findings = %+v, want 1 finding on SourceAlternate[0]", altScanFindings)
	}

	// 5. External-only *multi.Union (0 local tiers, >=1 external tiers) never leaks external objects
	//    into SourceLocal when IncludeAlternates=false and never double-scans alternates when IncludeAlternates=true.
	extMem := newMemFsckEnv(t, object.SHA1).objs
	bExt, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ext-only-blob\n"))
	_ = extMem.Persist(ctx, bExt)
	extOnlyU, err := multi.NewDynamicUnion(object.SHA1, multi.StaticTiers(multi.ExternalTier(extMem)), multi.UnionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	noAltOpts := noPhysOpts
	noAltOpts.IncludeAlternates = false
	noAltRep, err := fsck.Check(ctx, fsck.Parts{Format: object.SHA1, LocalObjects: extOnlyU}, noAltOpts)
	if err != nil || len(noAltRep.Sources) != 1 || noAltRep.Sources[0].EnumeratedObjects != 0 {
		t.Fatalf("extOnlyU with IncludeAlternates=false = (sources=%+v, err=%v), want 1 local source with 0 objects", noAltRep.Sources, err)
	}
	withAltRep, err := fsck.Check(ctx, fsck.Parts{Format: object.SHA1, LocalObjects: extOnlyU}, noPhysOpts)
	if err != nil || len(withAltRep.Sources) != 2 || withAltRep.Sources[0].EnumeratedObjects != 0 || withAltRep.Sources[1].EnumeratedObjects != 1 {
		t.Fatalf("extOnlyU with IncludeAlternates=true = (sources=%+v, err=%v), want [local=0, alt0=1]", withAltRep.Sources, err)
	}
	inAltSliceRep, err := fsck.Check(ctx, fsck.Parts{
		Format:           object.SHA1,
		LocalObjects:     cleanLocal.localView,
		AlternateObjects: []object.Reader{extOnlyU},
	}, noPhysOpts)
	if err != nil || len(inAltSliceRep.Sources) != 2 || inAltSliceRep.Sources[1].EnumeratedObjects != 1 {
		t.Fatalf("extOnlyU in AlternateObjects = (sources=%+v, err=%v), want [local=0, alt0=1]", inAltSliceRep.Sources, err)
	}
}

type readOnlyFsckRefSource struct {
	refs []reference.Ref
}

func (s *readOnlyFsckRefSource) Format() object.Format { return object.SHA1 }
func (s *readOnlyFsckRefSource) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	for _, r := range s.refs {
		if r.Name == name.String() {
			return r.Value, nil
		}
	}
	return reference.Value{}, reference.ErrNotExist
}
func (s *readOnlyFsckRefSource) Each(_ context.Context, prefix string, visit func(reference.Ref) error) error {
	for _, r := range s.refs {
		if strings.HasPrefix(r.Name, prefix) {
			if err := visit(r); err != nil {
				return err
			}
		}
	}
	return nil
}

type uriPhysicalStubReader struct {
	object.Reader
	findings []object.VerificationFinding
}

func (u *uriPhysicalStubReader) Each(ctx context.Context, fn func(object.ID) error) error {
	sc, _ := object.UnwrapAs[object.Scanner](u.Reader)
	return sc.Each(ctx, fn)
}

func (u *uriPhysicalStubReader) VerifyPhysical(context.Context) (object.VerifyReport, error) {
	return object.VerifyReport{Findings: u.findings}, nil
}

func TestCheckReadOnlyReferenceSourceAndPhysicalSubjectClassification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newMemFsckEnv(t, object.SHA1)
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ro-source\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := env.objs.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}

	roRefs := &readOnlyFsckRefSource{
		refs: []reference.Ref{
			{
				Name:      "refs/heads/main",
				ValidName: reference.MustNewName("refs/heads/main"),
				Value:     reference.MustDirect(blob.ID()),
			},
		},
	}
	stubObjs := &uriPhysicalStubReader{
		Reader: env.objs,
		findings: []object.VerificationFinding{
			{
				Subject: object.PhysicalSubjectPackIndex,
				Path:    "s3://bucket/packs/01HXYZ#index",
				Check:   "custom-remote-table",
				Status:  object.StatusDamaged,
			},
			{
				Subject: object.PhysicalSubjectPackData,
				Path:    "s3://bucket/packs/01HXYZ#data",
				Check:   "pack-idx-header",
				Status:  object.StatusDamaged,
			},
			{
				Subject: object.PhysicalSubjectUnset,
				Path:    "/legacy/pack-0123.idx",
				Check:   "pack-idx-header",
				Status:  object.StatusDamaged,
			},
		},
	}

	opts := fsck.DefaultOptions()
	opts.CheckMultiPackIndex = false
	opts.CheckCommitGraph = false
	opts.CheckBitmaps = false
	rep, err := fsck.Check(ctx, fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: stubObjs,
		References:   roRefs,
	}, opts)
	if err != nil {
		t.Fatalf("fsck.Check(read-only reference.Source + URI subjects): %v", err)
	}

	idxFindings := rep.FindingsByCategory(fsck.CategoryPackIndexDamage)
	if len(idxFindings) != 2 || idxFindings[0].Subject != fsck.SubjectPackIndex || idxFindings[1].Subject != fsck.SubjectPackIndex {
		t.Fatalf("CategoryPackIndexDamage = %+v, want 2 SubjectPackIndex findings", idxFindings)
	}
	physFindings := rep.FindingsByCategory(fsck.CategoryCorruptObject)
	if len(physFindings) != 1 || physFindings[0].Subject != fsck.SubjectObject || physFindings[0].FilePath != "s3://bucket/packs/01HXYZ#data" {
		t.Fatalf("CategoryCorruptObject = %+v, want 1 SubjectObject finding for #data URI", physFindings)
	}

	// MemTree-backed pack store (`objpack.OpenTree`) with `.idx` present and `.pack` missing
	// classifies missing pack as CategoryPackIndexDamage (`pack-presence`) rather than failing operationally!
	memPackSrc := newMemFsckEnv(t, object.SHA1).objs
	_ = memPackSrc.Persist(ctx, blob)
	wr, err := pack.Write(ctx, memPackSrc, []object.ID{blob.ID()}, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatal(err)
	}
	memTree := filetree.NewMem(filetree.MemOptions{})
	ps, err := objpack.OpenTree(ctx, memTree, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	pf, err := ps.PublishPackBytes(ctx, wr.PackBytes, objpack.PackPublishOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := memTree.Remove(ctx, pf.PackPath()); err != nil {
		t.Fatal(err)
	}
	psFresh, err := objpack.OpenTree(ctx, memTree, object.SHA1, objpack.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	memPackRep, err := fsck.Check(ctx, fsck.Parts{
		Format:       object.SHA1,
		LocalObjects: psFresh,
	}, opts)
	if err != nil {
		t.Fatalf("fsck.Check(MemTree missing .pack) aborted operationally: %v", err)
	}
	foundPresence := false
	for _, f := range memPackRep.FindingsByCategory(fsck.CategoryPackIndexDamage) {
		if f.SubCheck == "pack-presence" {
			foundPresence = true
		}
	}
	if !foundPresence {
		t.Fatalf("expected CategoryPackIndexDamage(pack-presence) on MemTree pack store, got %+v", memPackRep.Findings)
	}
}

type narrowCountingReader struct {
	base        object.Reader
	format      object.Format
	hasFormat   bool
	objectReads atomic.Int64
	readHook    func(object.ID)
	shallowIDs  []object.ID
	corruptIDs  map[object.ID]error
}

var _ shallow.Source = (*narrowCountingReader)(nil)

func (r *narrowCountingReader) Format() object.Format {
	if r.hasFormat {
		return r.format
	}
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r *narrowCountingReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	r.objectReads.Add(1)
	if r.readHook != nil {
		r.readHook(id)
	}
	if err, ok := r.corruptIDs[id]; ok {
		return nil, err
	}
	return r.base.Object(ctx, id)
}

func (r *narrowCountingReader) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(r.shallowIDs), nil
}

type pureReaderOnly struct {
	base object.Reader
}

func (r pureReaderOnly) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.base.Object(ctx, id)
}

type nonScannerPartitionReader struct {
	local object.Reader
	alts  []object.Reader
}

func (r *nonScannerPartitionReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.local); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r *nonScannerPartitionReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.local.Object(ctx, id)
	if err == nil || !errors.Is(err, object.ErrNotFound) {
		return obj, err
	}
	for _, alt := range r.alts {
		obj, aErr := alt.Object(ctx, id)
		if aErr == nil || !errors.Is(aErr, object.ErrNotFound) {
			return obj, aErr
		}
	}
	return nil, err
}

func (r *nonScannerPartitionReader) LocalObjectSource() object.Reader {
	return r.local
}

func (r *nonScannerPartitionReader) AlternateObjectSources() []object.Reader {
	return slices.Clone(r.alts)
}

func TestCheckObjectsScopedQuarantineAndBoundedConnectivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. DefaultCheckObjectsOptions defaults and admission / error precedence ahead of ctx.Err().
	defScoped := fsck.DefaultCheckObjectsOptions()
	if !defScoped.CheckObjectIdentity || !defScoped.CheckObjectContent || !defScoped.CheckConnectivity || !defScoped.IncludeAlternates ||
		defScoped.CheckPhysical || defScoped.CheckReferences || defScoped.CheckHistory || defScoped.CheckIndexes ||
		defScoped.CheckMultiPackIndex || defScoped.CheckCommitGraph || defScoped.CheckBitmaps || defScoped.EvaluateDangling {
		t.Fatalf("unexpected DefaultCheckObjectsOptions: %+v", defScoped)
	}

	assertPanics(t, "CheckObjects nil ctx", func() {
		_, _ = fsck.CheckObjects(nil, newMemFsckEnv(t, object.SHA1).objs, nil, defScoped) //nolint:staticcheck // intentional misuse test
	})

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	baseEnv := newMemFsckEnv(t, object.SHA1)
	sha256Env := newMemFsckEnv(t, object.SHA256)
	sha256Blob := persistRawObject(t, sha256Env.objs, object.SHA256, object.KindBlob, []byte("s256\n"))
	nullSHA1 := reference.NullID(object.SHA1)

	if _, err := fsck.CheckObjects(cancelledCtx, nil, nil, defScoped); !errors.Is(err, fsck.ErrInvalidOptions) {
		t.Fatalf("nil objs with cancelled ctx = %v, want fsck.ErrInvalidOptions", err)
	}
	if _, err := fsck.CheckObjects(cancelledCtx, &narrowCountingReader{format: object.Format(99), hasFormat: true}, nil, defScoped); !errors.Is(err, fsck.ErrInvalidOptions) {
		t.Fatalf("invalid format with cancelled ctx = %v, want fsck.ErrInvalidOptions", err)
	}
	if _, err := fsck.CheckObjects(cancelledCtx, baseEnv.objs, []object.ID{sha256Blob}, defScoped); !errors.Is(err, fsck.ErrInvalidOptions) {
		t.Fatalf("wrong-format id with cancelled ctx = %v, want fsck.ErrInvalidOptions", err)
	}
	if _, err := fsck.CheckObjects(cancelledCtx, baseEnv.objs, []object.ID{{}}, defScoped); !errors.Is(err, fsck.ErrInvalidOptions) {
		t.Fatalf("unset id in ids with cancelled ctx = %v, want fsck.ErrInvalidOptions", err)
	}
	if _, err := fsck.CheckObjects(cancelledCtx, baseEnv.objs, []object.ID{nullSHA1}, defScoped); !errors.Is(err, fsck.ErrInvalidOptions) {
		t.Fatalf("null id in ids with cancelled ctx = %v, want fsck.ErrInvalidOptions", err)
	}
	// Pure object.Reader without object.Formatter infers SHA-256 directly from ids!
	if sha256Rep, err := fsck.CheckObjects(ctx, pureReaderOnly{base: sha256Env.objs}, []object.ID{sha256Blob}, defScoped); err != nil || !sha256Rep.Clean() || sha256Rep.Format != object.SHA256 {
		t.Fatalf("pure object.Reader SHA-256 inference = (fmt=%v, clean=%v, err=%v)", sha256Rep.Format, sha256Rep.Clean(), err)
	}
	for _, badOptFn := range []func(*fsck.Options){
		func(o *fsck.Options) { o.RequirePhysical = true },
		func(o *fsck.Options) { o.RequireMultiPackIndex = true },
		func(o *fsck.Options) { o.RequireCommitGraph = true },
		func(o *fsck.Options) { o.RequireBitmaps = true },
		func(o *fsck.Options) {
			o.CheckObjectIdentity = false
			o.CheckObjectContent = false
			o.CheckConnectivity = false
		},
		func(o *fsck.Options) {
			o.ConnectivityOnly = true
			o.CheckObjectContent = true
		},
	} {
		bad := defScoped.Clone()
		badOptFn(&bad)
		if _, err := fsck.CheckObjects(cancelledCtx, baseEnv.objs, nil, bad); !errors.Is(err, fsck.ErrInvalidOptions) {
			t.Fatalf("invalid CheckObjects options %+v = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// Valid options + cancelled ctx fails with *IncompleteCheckError wrapping context.Canceled before storage reads.
	cntCancel := &narrowCountingReader{base: baseEnv.objs}
	if _, err := fsck.CheckObjects(cancelledCtx, cntCancel, nil, defScoped); !errors.Is(err, context.Canceled) || cntCancel.objectReads.Load() != 0 {
		t.Fatalf("cancelled CheckObjects = %v (reads=%d), want context.Canceled with 0 reads", err, cntCancel.objectReads.Load())
	}

	// 2. Empty ids over a narrow non-Scanner object.Reader succeeds cleanly and marks out-of-scope phases PhaseOmitted
	//    under both DefaultCheckObjectsOptions() and DefaultOptions().
	for _, opts := range []fsck.Options{defScoped, fsck.DefaultOptions()} {
		cntEmpty := &narrowCountingReader{base: baseEnv.objs}
		emptyRep, err := fsck.CheckObjects(ctx, cntEmpty, nil, opts)
		if err != nil || !emptyRep.Clean() || cntEmpty.objectReads.Load() != 0 {
			t.Fatalf("empty CheckObjects = (clean=%v, reads=%d, err=%v)", emptyRep.Clean(), cntEmpty.objectReads.Load(), err)
		}
		phases := make(map[fsck.PhaseKind]fsck.PhaseStatus, len(emptyRep.Phases))
		for _, ph := range emptyRep.Phases {
			phases[ph.Phase] = ph.Status
		}
		for _, omitted := range []fsck.PhaseKind{
			fsck.PhaseObjectEnumeration,
			fsck.PhasePhysicalCopies,
			fsck.PhaseReferences,
			fsck.PhaseHistory,
			fsck.PhaseIndexes,
			fsck.PhaseMultiPackIndex,
			fsck.PhaseCommitGraph,
			fsck.PhaseBitmaps,
		} {
			if phases[omitted] != fsck.PhaseOmitted {
				t.Fatalf("phase %q = %q, want PhaseOmitted", omitted, phases[omitted])
			}
		}
		for _, completed := range []fsck.PhaseKind{
			fsck.PhaseObjectIdentity,
			fsck.PhaseObjectContent,
			fsck.PhaseMetadataContext,
			fsck.PhaseConnectivity,
		} {
			if phases[completed] != fsck.PhaseCompleted {
				t.Fatalf("phase %q = %q, want PhaseCompleted", completed, phases[completed])
			}
		}
	}

	// 3. Push-quarantine scenario with deep ancestor chain in base repository:
	//    Verify O(|ids|) bounded traversal (ancestors of base parent are NEVER opened even with NameObjects: true!).
	ancBlob := persistRawObject(t, baseEnv.objs, object.SHA1, object.KindBlob, []byte("ancient\n"))
	ancTree := persistRawObject(t, baseEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "anc.txt", ancBlob))
	ancCommit := persistValidCommit(t, baseEnv.objs, object.SHA1, ancTree, nil, "ancient root\n")

	parentBlob := persistRawObject(t, baseEnv.objs, object.SHA1, object.KindBlob, []byte("shared-base-file\n"))
	parentTree := persistRawObject(t, baseEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "shared.txt", parentBlob))
	parentCommit := persistValidCommit(t, baseEnv.objs, object.SHA1, parentTree, []object.ID{ancCommit}, "base tip\n")

	quarantineEnv := newMemFsckEnv(t, object.SHA1)
	newBlob := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindBlob, []byte("new-feature\n"))
	var pushedTreeRaw []byte
	pushedTreeRaw = append(pushedTreeRaw, buildRawTreeEntry("100644", "new.txt", newBlob)...)
	pushedTreeRaw = append(pushedTreeRaw, buildRawTreeEntry("100644", "shared.txt", parentBlob)...)
	pushedTree := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindTree, pushedTreeRaw)
	pushedCommit := persistValidCommit(t, quarantineEnv.objs, object.SHA1, pushedTree, []object.ID{parentCommit}, "pushed child\n")

	var openedAncestors atomic.Int64
	narrowBase := &narrowCountingReader{
		base: baseEnv.objs,
		readHook: func(id object.ID) {
			if id == ancCommit || id == ancTree || id == ancBlob {
				openedAncestors.Add(1)
			}
		},
	}
	narrowQuarantine := &narrowCountingReader{base: quarantineEnv.objs}
	composite := &nonScannerPartitionReader{
		local: narrowQuarantine,
		alts:  []object.Reader{narrowBase},
	}

	namedOpts := defScoped.Clone()
	namedOpts.NameObjects = true
	namedOpts.ExplicitRoots = []object.ID{pushedCommit}
	cleanPushRep, err := fsck.CheckObjects(ctx, composite, []object.ID{pushedCommit, pushedTree, newBlob, pushedCommit}, namedOpts)
	if err != nil {
		t.Fatalf("clean quarantine CheckObjects error: %v", err)
	}
	if !cleanPushRep.Clean() || len(cleanPushRep.Sources) != 2 {
		t.Fatalf("clean quarantine report = (clean=%v, sources=%+v, findings=%+v)", cleanPushRep.Clean(), cleanPushRep.Sources, cleanPushRep.Findings)
	}
	if openedAncestors.Load() != 0 {
		t.Fatalf("CheckObjects walked %d base-repo ancestor objects outside pushed set, want 0", openedAncestors.Load())
	}

	// 4. Contextual .gitmodules blob living in baseStore (not in pushed ids) + custom Registry blob rule + SkipIDs!
	badGMBlob := persistRawObject(t, baseEnv.objs, object.SHA1, object.KindBlob, []byte("[submodule \"../evil\"]\n\tpath = sub\n\turl = https://example.com/sub.git\n"))
	forbiddenBlob := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindBlob, []byte("FORBIDDEN_MARKER\n"))
	var badTreeRaw []byte
	badTreeRaw = append(badTreeRaw, buildRawTreeEntry("100644", ".gitmodules", badGMBlob)...)
	badTreeRaw = append(badTreeRaw, buildRawTreeEntry("100644", "secret.txt", forbiddenBlob)...)
	badPushedTree := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindTree, badTreeRaw)

	reg := objpolicy.DefaultRegistry().Clone()
	const checkForbidden check.ID = "customForbiddenMarker"
	if err := reg.Register(objpolicy.RuleSpec{
		CheckID:  checkForbidden,
		Severity: check.SeverityError,
		Kinds:    []object.Kind{object.KindBlob},
		CheckRaw: func(_ context.Context, _ object.Format, _ object.Kind, raw []byte) []objpolicy.RuleFinding {
			if bytes.Contains(raw, []byte("FORBIDDEN_MARKER")) {
				return []objpolicy.RuleFinding{{Field: "blob", Detail: "forbidden marker"}}
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	polOpts := defScoped.Clone()
	polOpts.CustomObjectRules = reg
	polRep, err := fsck.CheckObjects(ctx, composite, []object.ID{badPushedTree, forbiddenBlob}, polOpts)
	if err != nil {
		t.Fatal(err)
	}
	if len(polRep.FindingsFor(fsck.CheckGitmodulesName)) == 0 || len(polRep.FindingsFor(checkForbidden)) != 1 {
		t.Fatalf("expected CheckGitmodulesName (from base blob) + customForbiddenMarker, got %+v", polRep.Findings)
	}
	for _, f := range polRep.FindingsFor(fsck.CheckGitmodulesName) {
		if f.Source != fsck.SourceAlternate || f.AlternateIndex != 0 {
			t.Fatalf("expected base .gitmodules finding to carry SourceAlternate[0], got %+v", f)
		}
	}

	skipOpts := polOpts.Clone()
	skipOpts.SkipIDs = []object.ID{badGMBlob, forbiddenBlob}
	skipRep, err := fsck.CheckObjects(ctx, composite, []object.ID{badPushedTree, forbiddenBlob}, skipOpts)
	if err != nil || len(skipRep.Findings) != 0 || skipRep.HasErrors() || len(skipRep.SkippedObjects) != 2 || skipRep.Clean() {
		t.Fatalf("SkipIDs CheckObjects = (clean=%v, skipped=%v, findings=%+v, err=%v)", skipRep.Clean(), skipRep.SkippedObjects, skipRep.Findings, err)
	}

	// 5. Missing target ID, broken outgoing link, wrong-kind link, corrupt/hash-mismatch target, promisor WithoutFetch, and shallow boundary!
	missingTarget, _ := object.ParseID(object.SHA1, strings.Repeat("7", 40))
	missingLinkID, _ := object.ParseID(object.SHA1, strings.Repeat("8", 40))
	brokenTree := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "dangling.txt", missingLinkID))
	wrongKindCommit := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindCommit, []byte(
		"tree "+parentBlob.String()+"\n"+
			"author A <a@example.com> 1700000000 +0000\n"+
			"committer A <a@example.com> 1700000000 +0000\n\nblob-as-tree\n",
	))

	dmgRep, err := fsck.CheckObjects(ctx, composite, []object.ID{missingTarget, brokenTree, wrongKindCommit}, namedOpts)
	if err != nil {
		t.Fatal(err)
	}
	if len(dmgRep.FindingsByCategory(fsck.CategoryMissing)) < 2 {
		t.Fatalf("expected CategoryMissing on %s and %s, got %+v", missingTarget, missingLinkID, dmgRep.Findings)
	}
	if len(dmgRep.FindingsByCategory(fsck.CategoryBrokenLink)) != 1 || dmgRep.FindingsByCategory(fsck.CategoryBrokenLink)[0].ObjectID != missingLinkID || dmgRep.FindingsByCategory(fsck.CategoryBrokenLink)[0].SourceID != brokenTree {
		t.Fatalf("expected CategoryBrokenLink %s -> %s, got %+v", brokenTree, missingLinkID, dmgRep.Findings)
	}
	if len(dmgRep.FindingsByCategory(fsck.CategoryWrongTypeInLink)) != 1 || dmgRep.FindingsByCategory(fsck.CategoryWrongTypeInLink)[0].ObjectID != parentBlob || dmgRep.FindingsByCategory(fsck.CategoryWrongTypeInLink)[0].SourceID != wrongKindCommit {
		t.Fatalf("expected CategoryWrongTypeInLink %s -> %s, got %+v", wrongKindCommit, parentBlob, dmgRep.Findings)
	}

	// Alternate provenance on read-damaged boundary/target objects and ConnectivityOnlyOptions targets.
	corruptAltTargetID, _ := object.ParseID(object.SHA1, strings.Repeat("9", 40))
	corruptAltBoundaryID, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	treeToCorruptAlt := persistRawObject(t, quarantineEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "altcorrupt.txt", corruptAltBoundaryID))
	altBrokenTree := persistRawObject(t, baseEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "altmissing.txt", missingLinkID))

	corruptAltReader := &narrowCountingReader{
		base: baseEnv.objs,
		corruptIDs: map[object.ID]error{
			corruptAltTargetID:   &object.CorruptError{ID: corruptAltTargetID, Detail: "corrupt alt target"},
			corruptAltBoundaryID: &object.CorruptError{ID: corruptAltBoundaryID, Detail: "corrupt alt boundary"},
		},
	}
	altDmgComposite := &nonScannerPartitionReader{
		local: narrowQuarantine,
		alts:  []object.Reader{corruptAltReader},
	}
	altDmgRep, err := fsck.CheckObjects(ctx, altDmgComposite, []object.ID{corruptAltTargetID, treeToCorruptAlt}, defScoped)
	if err != nil {
		t.Fatalf("alternate read-damage CheckObjects error: %v", err)
	}
	corruptFindings := altDmgRep.FindingsByCategory(fsck.CategoryCorruptObject)
	if len(corruptFindings) != 2 {
		t.Fatalf("expected 2 CategoryCorruptObject findings from alternate, got %+v", altDmgRep.Findings)
	}
	for _, f := range corruptFindings {
		if f.Source != fsck.SourceAlternate || f.AlternateIndex != 0 {
			t.Fatalf("expected SourceAlternate[0] on read-damaged alternate object, got %+v", f)
		}
	}

	connOnlyRep, err := fsck.CheckObjects(ctx, altDmgComposite, []object.ID{altBrokenTree}, fsck.ConnectivityOnlyOptions())
	if err != nil {
		t.Fatalf("ConnectivityOnlyOptions CheckObjects error: %v", err)
	}
	if len(connOnlyRep.FindingsByCategory(fsck.CategoryBrokenLink)) != 1 ||
		connOnlyRep.FindingsByCategory(fsck.CategoryBrokenLink)[0].Source != fsck.SourceAlternate ||
		connOnlyRep.FindingsByCategory(fsck.CategoryBrokenLink)[0].AlternateIndex != 0 {
		t.Fatalf("expected SourceAlternate[0] on ConnectivityOnly alternate broken link, got %+v", connOnlyRep.Findings)
	}

	// Shallow boundary commit whose parent is absent passes cleanly when objs implements shallow.Source.
	absentShallowParent, _ := object.ParseID(object.SHA1, strings.Repeat("6", 40))
	shallowEnv := newMemFsckEnv(t, object.SHA1)
	shBlob := persistRawObject(t, shallowEnv.objs, object.SHA1, object.KindBlob, []byte("sh\n"))
	shTree := persistRawObject(t, shallowEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "sh.txt", shBlob))
	shCommit := persistValidCommit(t, shallowEnv.objs, object.SHA1, shTree, []object.ID{absentShallowParent}, "shallow tip\n")
	shReader := &narrowCountingReader{base: shallowEnv.objs, shallowIDs: []object.ID{shCommit}}
	shRep, err := fsck.CheckObjects(ctx, shReader, []object.ID{shCommit, shTree, shBlob}, defScoped)
	if err != nil || !shRep.Clean() {
		t.Fatalf("shallow boundary CheckObjects = (clean=%v, findings=%+v, err=%v)", shRep.Clean(), shRep.Findings, err)
	}

	// Promisor source records PromisedObservation on promised target & link without invoking promisor.Fetcher.
	promEnv := newMemFsckEnv(t, object.SHA1)
	promBase := newStubPromisorStore(promEnv.objs)
	promisedLeaf, _ := object.ParseID(object.SHA1, strings.Repeat("5", 40))
	promTreeObj, err := object.NewLazyObject(
		persistRawObject(t, promEnv.objs, object.SHA1, object.KindTree, buildRawTreeEntry("100644", "lazy.bin", promisedLeaf)),
		object.KindTree,
		nil,
		promEnv.objs,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := promBase.PersistPromisor(ctx, promTreeObj); err != nil {
		t.Fatal(err)
	}
	var fetchInvocations atomic.Int64
	promWrapped := promisor.NewReader(promBase, promisor.FetcherFunc(func(context.Context, ...object.ID) error {
		fetchInvocations.Add(1)
		return errors.New("PromisorFetcher must not be called during CheckObjects")
	}))
	promRep, err := fsck.CheckObjects(ctx, promWrapped, []object.ID{promTreeObj.ID(), promisedLeaf}, defScoped)
	if err != nil || !promRep.Clean() || len(promRep.Promised) == 0 || fetchInvocations.Load() != 0 {
		t.Fatalf("promisor CheckObjects = (clean=%v, promised=%+v, fetches=%d, err=%v)", promRep.Clean(), promRep.Promised, fetchInvocations.Load(), err)
	}

	// Mid-run cancellation returns *IncompleteCheckError unwrapping to context.Canceled.
	midCtx, midCancel := context.WithCancel(ctx)
	cancelHookReader := &narrowCountingReader{
		base: quarantineEnv.objs,
		readHook: func(id object.ID) {
			if id == newBlob {
				midCancel()
			}
		},
	}
	_, midErr := fsck.CheckObjects(midCtx, cancelHookReader, []object.ID{newBlob, pushedTree, pushedCommit}, defScoped)
	if !errors.Is(midErr, context.Canceled) {
		t.Fatalf("mid-run cancelled CheckObjects = %v, want context.Canceled", midErr)
	}
	if _, rem, ok := fsck.PartialReportFromError(midErr); !ok || len(rem) == 0 {
		t.Fatalf("PartialReportFromError(%v) = (rem=%v, ok=%v), want ok=true", midErr, rem, ok)
	}
}
