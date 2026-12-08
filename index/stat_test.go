package index

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustStatTestID(t testing.TB, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexStr, err)
	}
	return id
}

func TestMapStatSizeAndStatFromObserved(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-fingerprint-kept",
		"REQ-index-file-stat-form",
		"REQ-index-file-stat-size",
		"REQ-index-file-stat-absent",
	)

	if got := MapStatSize(0); got != 0 {
		t.Fatalf("MapStatSize(0) = %#x, want 0", got)
	}
	if got := MapStatSize(42); got != 42 {
		t.Fatalf("MapStatSize(42) = %d, want 42", got)
	}
	// Exact positive multiples of 4 GiB map to 0x80000000 (REQ-index-file-stat-size).
	if got := MapStatSize(1 << 32); got != 0x80000000 {
		t.Fatalf("MapStatSize(4GiB) = %#x, want 0x80000000", got)
	}
	if got := MapStatSize(3 << 32); got != 0x80000000 {
		t.Fatalf("MapStatSize(12GiB) = %#x, want 0x80000000", got)
	}
	if got := MapStatSize((1 << 32) + 7); got != 7 {
		t.Fatalf("MapStatSize(4GiB+7) = %d, want 7", got)
	}

	obs := ObservedStat{
		Kind:       ObservedRegular,
		Executable: true,
		Size:       1 << 32,
		MTimeSec:   100,
		MTimeNsec:  200,
		CTimeSec:   300,
		CTimeNsec:  400,
		Dev:        5,
		Ino:        6,
		UID:        7,
		GID:        8,
	}
	st := StatFromObserved(obs)
	if StatIsZero(st) || st.Size != 0x80000000 || st.MTimeSec != 100 || st.CTimeNsec != 400 {
		t.Fatalf("StatFromObserved = %+v", st)
	}
	if !StatIsZero(Stat{}) {
		t.Fatalf("expected Stat{} to be zero")
	}
}

func TestCompareStatRulesAndRacySmudge(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-fingerprint-kept",
		"REQ-index-fingerprint-none",
		"REQ-index-fingerprint-use",
		"REQ-index-refresh",
		"REQ-index-fingerprint-weaken",
		"REQ-index-file-stat-form",
		"REQ-index-file-stat-size",
		"REQ-index-file-stat-options",
		"REQ-index-file-stat-distrust",
		"REQ-index-file-stat-default",
		"REQ-index-file-stat-minimal",
		"REQ-index-file-stat-kind",
		"REQ-index-file-stat-marks",
		"REQ-index-file-racy",
		"REQ-index-file-stat-zero",
		"REQ-index-file-smudge",
		"REQ-index-file-stat-matching-refresh",
		"REQ-index-file-stat-absent",
		"REQ-index-file-stat-blind",
	)

	nonEmptyID := mustStatTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	otherID := mustStatTestID(t, object.SHA1, "2222222222222222222222222222222222222222")
	emptySHA1 := object.SHA1.EmptyBlobID()
	emptySHA256 := object.SHA256.EmptyBlobID()

	baseObs := ObservedStat{
		Kind:       ObservedRegular,
		Executable: false,
		Size:       128,
		MTimeSec:   1000,
		MTimeNsec:  500,
		CTimeSec:   1000,
		CTimeNsec:  400,
		Dev:        10,
		Ino:        20,
		UID:        100,
		GID:        100,
	}
	baseEntry := Entry{
		Path:  "f.txt",
		Mode:  object.ModeRegular,
		ID:    nonEmptyID,
		Stage: StageMerged,
		Stat:  StatFromObserved(baseObs),
	}

	opts := DefaultStatOptions()

	// Invalid CheckStat option rejected with ErrInvalidOption.
	if _, err := CompareStat(baseEntry, baseObs, StatOptions{CheckStat: 99}); !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("expected ErrInvalidOption for invalid CheckStat, got %v", err)
	}

	// Exact match.
	res, err := CompareStat(baseEntry, baseObs, opts)
	if err != nil || res.Verdict != StatMatches || res.Changes != 0 || res.Racy {
		t.Fatalf("CompareStat(matching) = (%+v, %v)", res, err)
	}

	// Flag precedence: SkipWorktree > AssumeValid > IntentToAdd (REQ-index-file-stat-marks).
	eSkip := baseEntry
	eSkip.Flags = Flags{SkipWorktree: true, IntentToAdd: true}
	if r, err := CompareStat(eSkip, ObservedStat{Kind: ObservedDirectory}, opts); err != nil || r.Verdict != StatAssumedUnchanged {
		t.Fatalf("SkipWorktree precedence failed: (%+v, %v)", r, err)
	}
	eAssume := baseEntry
	eAssume.Flags = Flags{AssumeValid: true, IntentToAdd: true}
	if r, err := CompareStat(eAssume, ObservedStat{Kind: ObservedDirectory}, opts); err != nil || r.Verdict != StatAssumedUnchanged {
		t.Fatalf("AssumeValid precedence failed: (%+v, %v)", r, err)
	}
	eITA := baseEntry
	eITA.Flags = Flags{IntentToAdd: true}
	if r, err := CompareStat(eITA, baseObs, opts); err != nil || r.Verdict != StatChanged || r.Changes != (StatDataChanged|StatTypeChanged|StatModeChanged) {
		t.Fatalf("IntentToAdd failed: (%+v, %v)", r, err)
	}

	// Kind & executable mode checks (REQ-index-file-stat-kind).
	obsExec := baseObs
	obsExec.Executable = true
	if r, err := CompareStat(baseEntry, obsExec, opts); err != nil || r.Verdict != StatChanged || r.Changes != StatModeChanged {
		t.Fatalf("executable bit mismatch with CheckExecutable=true: (%+v, %v)", r, err)
	}
	optsNoExec := opts
	optsNoExec.CheckExecutable = false
	if r, err := CompareStat(baseEntry, obsExec, optsNoExec); err != nil || r.Verdict != StatMatches {
		t.Fatalf("executable bit mismatch with CheckExecutable=false: (%+v, %v)", r, err)
	}

	// Symlink vs regular file when SupportSymlinks is true vs false.
	symEntry := baseEntry
	symEntry.Mode = object.ModeSymlink
	if r, err := CompareStat(symEntry, baseObs, opts); err != nil || r.Verdict != StatChanged || r.Changes != StatTypeChanged {
		t.Fatalf("symlink vs regular file with SupportSymlinks=true: (%+v, %v)", r, err)
	}
	optsNoSym := opts
	optsNoSym.SupportSymlinks = false
	if r, err := CompareStat(symEntry, baseObs, optsNoSym); err != nil || r.Verdict != StatMatches {
		t.Fatalf("symlink vs regular file with SupportSymlinks=false: (%+v, %v)", r, err)
	}

	// Gitlink comparison (REQ-index-file-stat-kind).
	gitlinkEntry := Entry{Path: "sub", Mode: object.ModeGitlink, ID: nonEmptyID}
	if r, err := CompareStat(gitlinkEntry, ObservedStat{Kind: ObservedRegular}, opts); err != nil || r.Verdict != StatChanged || r.Changes != StatTypeChanged {
		t.Fatalf("gitlink vs regular file: (%+v, %v)", r, err)
	}
	if r, err := CompareStat(gitlinkEntry, ObservedStat{Kind: ObservedDirectory}, opts); err != nil || r.Verdict != StatCannotTell {
		t.Fatalf("gitlink without resolved HEAD: (%+v, %v)", r, err)
	}
	if r, err := CompareStat(gitlinkEntry, ObservedStat{Kind: ObservedDirectory, SubmoduleHEAD: otherID}, opts); err != nil || r.Verdict != StatChanged || r.Changes != StatDataChanged {
		t.Fatalf("gitlink with different HEAD: (%+v, %v)", r, err)
	}
	if r, err := CompareStat(gitlinkEntry, ObservedStat{Kind: ObservedDirectory, SubmoduleHEAD: nonEmptyID}, opts); err != nil || r.Verdict != StatMatches {
		t.Fatalf("gitlink with matching HEAD: (%+v, %v)", r, err)
	}

	// DistrustAll and absent fingerprint (REQ-index-file-stat-distrust, REQ-index-file-stat-absent).
	optsDistrust := opts
	optsDistrust.DistrustAll = true
	if r, err := CompareStat(baseEntry, baseObs, optsDistrust); err != nil || r.Verdict != StatCannotTell {
		t.Fatalf("DistrustAll: (%+v, %v)", r, err)
	}
	if r, err := CompareStat(gitlinkEntry, ObservedStat{Kind: ObservedDirectory, SubmoduleHEAD: nonEmptyID}, optsDistrust); err != nil || r.Verdict != StatCannotTell {
		t.Fatalf("DistrustAll on gitlink: (%+v, %v)", r, err)
	}
	noStatEntry := baseEntry
	noStatEntry.Stat = Stat{}
	if r, err := CompareStat(noStatEntry, baseObs, opts); err != nil || r.Verdict != StatCannotTell {
		t.Fatalf("absent Stat: (%+v, %v)", r, err)
	}

	// Default vs Minimal stat comparison (REQ-index-file-stat-default, REQ-index-file-stat-minimal).
	obsMetaChanged := baseObs
	obsMetaChanged.CTimeSec++
	obsMetaChanged.CTimeNsec++
	obsMetaChanged.MTimeNsec++
	obsMetaChanged.UID++
	obsMetaChanged.Ino++
	obsMetaChanged.Dev++
	optsFullDev := opts
	optsFullDev.UseDeviceID = true
	rFull, err := CompareStat(baseEntry, obsMetaChanged, optsFullDev)
	if err != nil || rFull.Verdict != StatCannotTell || rFull.Changes != (StatMTimeChanged|StatCTimeChanged|StatOwnerChanged|StatInodeChanged) {
		t.Fatalf("CheckStatFull metadata changes = (%+v, %v)", rFull, err)
	}
	optsMin := opts
	optsMin.CheckStat = CheckStatMinimal
	rMin, err := CompareStat(baseEntry, obsMetaChanged, optsMin)
	if err != nil || rMin.Verdict != StatMatches {
		t.Fatalf("CheckStatMinimal should ignore ctime/nsec/uid/ino/dev changes, got (%+v, %v)", rMin, err)
	}

	// Zero cached size with nonempty blob ID vs empty SHA-1 / SHA-256 blob ID (REQ-index-file-stat-zero).
	obsZero := baseObs
	obsZero.Size = 0
	smudgedNonEmpty := SmudgeRacyEntry(baseEntry)
	if smudgedNonEmpty.Stat.Size != 0 || smudgedNonEmpty.ID != nonEmptyID {
		t.Fatalf("SmudgeRacyEntry = %+v", smudgedNonEmpty)
	}
	if r, err := CompareStat(smudgedNonEmpty, obsZero, opts); err != nil || r.Verdict != StatCannotTell || (r.Changes&StatDataChanged) == 0 {
		t.Fatalf("zero cached size with nonempty blob ID must yield StatCannotTell, got (%+v, %v)", r, err)
	}
	for _, emptyID := range []object.ID{emptySHA1, emptySHA256} {
		emptyEntry := baseEntry
		emptyEntry.ID = emptyID
		emptyEntry.Stat.Size = 0
		if r, err := CompareStat(emptyEntry, obsZero, opts); err != nil || r.Verdict != StatMatches {
			t.Fatalf("zero cached size with empty %v blob ID should match empty file, got (%+v, %v)", emptyID.Format(), r, err)
		}
	}

	// Racy timestamp comparison (REQ-index-file-racy) and refresh (REQ-index-file-stat-matching-refresh).
	optsRacy := opts
	optsRacy.IndexMTimeSec = 1000
	optsRacy.IndexMTimeNsec = 500
	if r, err := CompareStat(baseEntry, baseObs, optsRacy); err != nil || r.Verdict != StatCannotTell || !r.Racy {
		t.Fatalf("expected racy stat when entry mtime == index mtime: (%+v, %v)", r, err)
	}
	// Sub-second epoch mtime (0s, 500ns) under CheckStatFull && UseNanoseconds is nonzero and racy against (0s, 500ns)!
	epochSubSecOpts := opts
	epochSubSecOpts.IndexMTimeSec = 0
	epochSubSecOpts.IndexMTimeNsec = 500
	if !IsRacyStat(Stat{MTimeSec: 0, MTimeNsec: 500}, epochSubSecOpts) {
		t.Fatal("expected IsRacyStat to treat (0s, 500ns) IndexMTime as nonzero when UseNanoseconds && CheckStatFull")
	}
	if IsRacyStat(Stat{MTimeSec: 0, MTimeNsec: 500}, opts) {
		t.Fatal("expected IsRacyStat to treat (0s, 0ns) IndexMTime as unset")
	}
	refreshed := RefreshEntryStat(smudgedNonEmpty, baseObs)
	if refreshed.Stat.Size != 128 {
		t.Fatalf("RefreshEntryStat must retain mapped size 128 on matching content, got %d", refreshed.Stat.Size)
	}

	// Verify Refresh updates matching entries, smudges racy non-matching entries,
	// preserves CacheTree, and leaves idx unmodified on probe/content error.
	idx := New(object.SHA1)
	_, _ = idx.SetStat(baseEntry, false)
	otherEntry := baseEntry
	otherEntry.Path = "other.txt"
	_, _ = idx.SetStat(otherEntry, false)
	unstatEntry := baseEntry
	unstatEntry.Path = "unstat.txt"
	unstatEntry.Stat = Stat{}
	_, _ = idx.SetStat(unstatEntry, false)
	if _, err := idx.SetWithOptions(Entry{
		Path:  "sparse-dir/",
		Mode:  object.ModeDir,
		ID:    otherID,
		Stage: StageMerged,
		Flags: Flags{SkipWorktree: true},
	}, SetOptions{AllowSparseDir: true}); err != nil {
		t.Fatalf("SetWithOptions(sparse-dir/): %v", err)
	}
	idx.SetCacheTree(&CacheTree{
		EntryCount: 3,
		ID:         otherID,
	})

	// Error mid-Refresh must not partially mutate idx, and stage-0 ModeDir sparse entries must never be probed!
	beforeErr := idx.Clone()
	probeBoom := errors.New("probe failure")
	_, err = Refresh(context.Background(), idx, optsRacy, func(_ context.Context, e Entry) (ObservedStat, bool, func(context.Context) (bool, error), error) {
		if e.Mode == object.ModeDir {
			t.Fatalf("Refresh probed sparse-directory ModeDir entry %q", e.Path)
		}
		if e.Path == "unstat.txt" {
			return ObservedStat{}, false, nil, probeBoom
		}
		return baseObs, true, func(context.Context) (bool, error) {
			return false, nil
		}, nil
	})
	if !errors.Is(err, probeBoom) {
		t.Fatalf("expected probeBoom, got %v", err)
	}
	if !idx.EqualValue(beforeErr) || !CacheTreeHasValidNode(idx.CacheTree()) {
		t.Fatalf("failed Refresh mutated index or invalidated CacheTree")
	}

	refreshRes, err := Refresh(context.Background(), idx, optsRacy, func(_ context.Context, e Entry) (ObservedStat, bool, func(context.Context) (bool, error), error) {
		return baseObs, true, func(context.Context) (bool, error) {
			return e.Path != "other.txt", nil
		}, nil
	})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(refreshRes.Updated) != 2 || refreshRes.Updated[0] != "other.txt" || refreshRes.Updated[1] != "unstat.txt" {
		t.Fatalf("expected other.txt (smudged) and unstat.txt (populated) in Updated, got %+v", refreshRes)
	}
	fAfter, _ := idx.Entry("f.txt")
	otherAfter, _ := idx.Entry("other.txt")
	unstatAfter, _ := idx.Entry("unstat.txt")
	if fAfter.Stat.Size != 128 || otherAfter.Stat.Size != 0 || unstatAfter.Stat.Size != 128 {
		t.Fatalf("fAfter.Size=%d otherAfter.Size=%d unstatAfter.Size=%d", fAfter.Stat.Size, otherAfter.Stat.Size, unstatAfter.Stat.Size)
	}
	// CacheTree must remain intact after Refresh!
	if ct := idx.CacheTree(); ct == nil || ct.EntryCount != 3 || ct.ID != otherID {
		t.Fatalf("Refresh invalidated CacheTree: %+v", ct)
	}
}

func TestRapidMapStatSizeProperties(t *testing.T) {
	t.Parallel()

	mt := time.Unix(1700000100, 123456789).UTC()
	obs := NewObservedStat(ObservedStatInput{
		Kind:        ObservedDirectory,
		Executable:  true,
		Size:        4096,
		ModTime:     opt.Of(mt),
		HasIdentity: true,
		DeviceID:    7,
		Inode:       8,
		HasOwner:    true,
		UID:         1000,
		GID:         1001,
	})
	if obs.CTimeSec != obs.MTimeSec || obs.CTimeNsec != obs.MTimeNsec || obs.Dev != 7 || obs.Ino != 8 {
		t.Fatalf("NewObservedStat fallback CTime/identity mismatch: %+v", obs)
	}
	if dirStat := StatFromObserved(obs); dirStat.Size != 0 {
		t.Fatalf("StatFromObserved(ObservedDirectory).Size = %d, want 0", dirStat.Size)
	}

	rapid.Check(t, func(t *rapid.T) {
		sz := rapid.Uint64().Draw(t, "sz")
		mapped := MapStatSize(sz)
		if sz == 0 && mapped != 0 {
			t.Fatalf("MapStatSize(0) = %d, want 0", mapped)
		}
		if sz > 0 && mapped == 0 {
			t.Fatalf("MapStatSize(%d) returned 0 for positive size", sz)
		}
	})
}
