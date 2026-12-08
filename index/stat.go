package index

import (
	"context"
	"fmt"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

// MapStatSize maps a 64-bit file size into the 32-bit index stat size field,
// mapping positive multiples of 2^32 (where uint32(size) == 0) to 0x80000000 so
// they are not mistaken for racily smudged zero-size entries.
func MapStatSize(size uint64) uint32 {
	low := uint32(size)
	if low == 0 && size != 0 {
		return 0x80000000
	}
	return low
}

// ObservedKind classifies the filesystem entry kind observed during stat
// comparison.
type ObservedKind uint8

const (
	// ObservedRegular is a regular file.
	ObservedRegular ObservedKind = iota + 1
	// ObservedDirectory is a directory (used for gitlink submodule entries).
	ObservedDirectory
	// ObservedSymlink is a symbolic link.
	ObservedSymlink
	// ObservedOther is any other filesystem entry kind (FIFO, socket, device).
	ObservedOther
)

// ObservedStat holds the observed filesystem attributes of a worktree entry for
// stat fingerprint comparison and recording.
type ObservedStat struct {
	Kind          ObservedKind
	Executable    bool
	Size          uint64
	MTimeSec      uint32
	MTimeNsec     uint32
	CTimeSec      uint32
	CTimeNsec     uint32
	Dev           uint32
	Ino           uint32
	UID           uint32
	GID           uint32
	SubmoduleHEAD object.ID
}

// ObservedStatInput supplies filesystem-free scalar and timestamp attributes to
// [NewObservedStat] so OS-agnostic storage bricks can construct [ObservedStat]
// and cached [Stat] values with identical truncation and fallback rules.
type ObservedStatInput struct {
	Kind          ObservedKind
	Executable    bool
	Size          uint64
	ModTime       opt.Val[time.Time]
	ChangeTime    opt.Val[time.Time]
	HasIdentity   bool
	DeviceID      uint64
	Inode         uint64
	HasOwner      bool
	UID           uint32
	GID           uint32
	SubmoduleHEAD object.ID
}

// NewObservedStat constructs an [ObservedStat] from in, truncating 64-bit
// timestamps and identity fields to 32 bits and falling back to ModTime for
// CTime when ChangeTime is unset.
func NewObservedStat(in ObservedStatInput) ObservedStat {
	obs := ObservedStat{
		Kind:          in.Kind,
		Executable:    in.Executable,
		Size:          in.Size,
		SubmoduleHEAD: in.SubmoduleHEAD,
	}
	if mt, ok := in.ModTime.Get(); ok {
		obs.MTimeSec = uint32(mt.Unix())
		obs.MTimeNsec = uint32(mt.Nanosecond())
	}
	if ct, ok := in.ChangeTime.Get(); ok {
		obs.CTimeSec = uint32(ct.Unix())
		obs.CTimeNsec = uint32(ct.Nanosecond())
	} else if in.ModTime.IsSet() {
		obs.CTimeSec = obs.MTimeSec
		obs.CTimeNsec = obs.MTimeNsec
	}
	if in.HasIdentity {
		obs.Dev = uint32(in.DeviceID)
		obs.Ino = uint32(in.Inode)
	}
	if in.HasOwner {
		obs.UID = in.UID
		obs.GID = in.GID
	}
	return obs
}

// StatFromObserved converts an [ObservedStat] into a cached [Stat]
// fingerprint, applying [MapStatSize] to regular and symlink file sizes.
func StatFromObserved(obs ObservedStat) Stat {
	st := Stat{
		CTimeSec:  obs.CTimeSec,
		CTimeNsec: obs.CTimeNsec,
		MTimeSec:  obs.MTimeSec,
		MTimeNsec: obs.MTimeNsec,
		Dev:       obs.Dev,
		Ino:       obs.Ino,
		UID:       obs.UID,
		GID:       obs.GID,
	}
	if obs.Kind == 0 || obs.Kind == ObservedRegular || obs.Kind == ObservedSymlink {
		st.Size = MapStatSize(obs.Size)
	}
	return st
}

// CheckStatMode selects full vs. minimal stat comparison.
type CheckStatMode uint8

const (
	// CheckStatFull compares mapped size, mtime, uid, gid, and inode, plus ctime
	// when trusted, nanoseconds when enabled, and device ID when enabled.
	CheckStatFull CheckStatMode = 1
	// CheckStatMinimal compares only mapped size and whole-second mtime.
	CheckStatMinimal CheckStatMode = 2
)

// StatOptions configures stat-fingerprint comparison.
//
// Stat comparison is a heuristic and cannot detect an in-place content edit
// that preserves the file's mapped size, kind, and compared executable bit
// while restoring every stat field read by the selected options (mtime, and
// under [CheckStatFull]: ctime when TrustCTime is true, inode, uid, gid, and
// device ID when UseDeviceID is true, at the selected timestamp precision and
// 32-bit field truncation). Callers requiring full content verification can set
// DistrustAll to true.
type StatOptions struct {
	CheckStat       CheckStatMode
	TrustCTime      bool
	CheckExecutable bool
	SupportSymlinks bool
	UseNanoseconds  bool
	UseDeviceID     bool
	DistrustAll     bool
	IndexMTimeSec   uint32
	IndexMTimeNsec  uint32
}

// DefaultStatOptions returns the standard Unix stat comparison options
// (`CheckStatFull`, `TrustCTime`, `CheckExecutable`, `SupportSymlinks`, and
// `UseNanoseconds` enabled).
func DefaultStatOptions() StatOptions {
	return StatOptions{
		CheckStat:       CheckStatFull,
		TrustCTime:      true,
		CheckExecutable: true,
		SupportSymlinks: true,
		UseNanoseconds:  true,
	}
}

// ValidateStatOptions checks that opts has a recognized [CheckStatMode].
func ValidateStatOptions(opts StatOptions) error {
	if opts.CheckStat != CheckStatFull && opts.CheckStat != CheckStatMinimal {
		return &InvalidOptionError{
			Field:  "CheckStat",
			Reason: fmt.Sprintf("unrecognized CheckStatMode %d (want CheckStatFull or CheckStatMinimal)", opts.CheckStat),
		}
	}
	return nil
}

// StatVerdict is the outcome of comparing an index entry against an
// [ObservedStat].
type StatVerdict uint8

const (
	// StatMatches indicates that the cached stat fingerprint (or gitlink HEAD)
	// matches the observed state and is not racy.
	StatMatches StatVerdict = iota + 1
	// StatChanged indicates that the entry's kind, executable mode, gitlink
	// HEAD, or intent-to-add state definitely differs from the observed state.
	StatChanged
	// StatCannotTell indicates that stat comparison alone cannot establish
	// whether content matches (because fingerprints are distrusted, absent,
	// racily smudged, racy with the index timestamp, or have changed stat
	// fields that require content comparison to confirm or refresh).
	StatCannotTell
	// StatAssumedUnchanged indicates that the entry carries SkipWorktree or
	// AssumeValid and is treated as unchanged by promise.
	StatAssumedUnchanged
)

// StatChangeFlags is the bitmask of changed stat attributes reported by
// [CompareStat].
type StatChangeFlags uint16

const (
	// StatMTimeChanged reports that the entry's modification timestamp changed.
	StatMTimeChanged StatChangeFlags = 0x0001
	// StatCTimeChanged reports that the entry's status-change timestamp changed.
	StatCTimeChanged StatChangeFlags = 0x0002
	// StatOwnerChanged reports that the entry's UID or GID changed.
	StatOwnerChanged StatChangeFlags = 0x0004
	// StatModeChanged reports that the entry's executable permission bit changed.
	StatModeChanged StatChangeFlags = 0x0008
	// StatInodeChanged reports that the entry's inode or device ID changed.
	StatInodeChanged StatChangeFlags = 0x0010
	// StatDataChanged reports that the entry's size, racily smudged state, or submodule HEAD changed.
	StatDataChanged StatChangeFlags = 0x0020
	// StatTypeChanged reports that the entry's filesystem object kind changed.
	StatTypeChanged StatChangeFlags = 0x0040
)

// StatComparison holds the result of [CompareStat].
type StatComparison struct {
	Verdict StatVerdict
	Changes StatChangeFlags
	Racy    bool
}

// IsRacyStat reports whether a non-gitlink entry's cached mtime is not older
// than the index file's nonzero mtime at the timestamp precision selected by
// opts.
func IsRacyStat(st Stat, opts StatOptions) bool {
	useNano := opts.CheckStat == CheckStatFull && opts.UseNanoseconds
	if opts.IndexMTimeSec == 0 && (!useNano || opts.IndexMTimeNsec == 0) {
		return false
	}
	if useNano {
		return opts.IndexMTimeSec < st.MTimeSec ||
			(opts.IndexMTimeSec == st.MTimeSec && opts.IndexMTimeNsec <= st.MTimeNsec)
	}
	return opts.IndexMTimeSec <= st.MTimeSec
}

// CompareStat compares an index entry against an observed filesystem stat under
// opts.
func CompareStat(e Entry, obs ObservedStat, opts StatOptions) (StatComparison, error) {
	if err := ValidateStatOptions(opts); err != nil {
		return StatComparison{}, err
	}

	// 1. Entry flag promises and intent-to-add in Git's precedence order.
	if e.Flags.SkipWorktree {
		return StatComparison{Verdict: StatAssumedUnchanged}, nil
	}
	if e.Flags.AssumeValid {
		return StatComparison{Verdict: StatAssumedUnchanged}, nil
	}
	if e.Flags.IntentToAdd {
		return StatComparison{
			Verdict: StatChanged,
			Changes: StatDataChanged | StatTypeChanged | StatModeChanged,
		}, nil
	}
	if opts.DistrustAll {
		return StatComparison{Verdict: StatCannotTell}, nil
	}

	// 2. Entry kind and mode comparison.
	var changes StatChangeFlags
	switch e.Mode {
	case object.ModeRegular, object.ModeExecutable:
		if obs.Kind != ObservedRegular {
			changes |= StatTypeChanged
		} else if opts.CheckExecutable && ((e.Mode == object.ModeExecutable) != obs.Executable) {
			changes |= StatModeChanged
		}
	case object.ModeSymlink:
		if obs.Kind != ObservedSymlink && (opts.SupportSymlinks || obs.Kind != ObservedRegular) {
			changes |= StatTypeChanged
		}
	case object.ModeGitlink:
		if obs.Kind != ObservedDirectory {
			return StatComparison{Verdict: StatChanged, Changes: StatTypeChanged}, nil
		}
		if !obs.SubmoduleHEAD.IsSet() || obs.SubmoduleHEAD.IsAbsent() {
			return StatComparison{Verdict: StatCannotTell}, nil
		}
		if obs.SubmoduleHEAD != e.ID {
			return StatComparison{Verdict: StatChanged, Changes: StatDataChanged}, nil
		}
		return StatComparison{Verdict: StatMatches}, nil
	default:
		return StatComparison{Verdict: StatCannotTell}, nil
	}

	if changes&(StatTypeChanged|StatModeChanged) != 0 {
		return StatComparison{Verdict: StatChanged, Changes: changes}, nil
	}

	// 3. Absent fingerprint rule.
	if StatIsZero(e.Stat) {
		return StatComparison{Verdict: StatCannotTell, Changes: StatDataChanged}, nil
	}

	// 4. Stat field comparison.
	if e.Stat.MTimeSec != obs.MTimeSec {
		changes |= StatMTimeChanged
	}
	if opts.CheckStat == CheckStatFull {
		if opts.TrustCTime && e.Stat.CTimeSec != obs.CTimeSec {
			changes |= StatCTimeChanged
		}
		if opts.UseNanoseconds {
			if e.Stat.MTimeNsec != obs.MTimeNsec {
				changes |= StatMTimeChanged
			}
			if opts.TrustCTime && e.Stat.CTimeNsec != obs.CTimeNsec {
				changes |= StatCTimeChanged
			}
		}
		if e.Stat.UID != obs.UID || e.Stat.GID != obs.GID {
			changes |= StatOwnerChanged
		}
		if e.Stat.Ino != obs.Ino {
			changes |= StatInodeChanged
		}
		if opts.UseDeviceID && e.Stat.Dev != obs.Dev {
			changes |= StatInodeChanged
		}
	}
	if e.Stat.Size != MapStatSize(obs.Size) {
		changes |= StatDataChanged
	}

	// 5. Racily smudged zero size with nonempty blob ID.
	if e.Stat.Size == 0 && !object.IsEmptyBlob(e.ID) {
		changes |= StatDataChanged
		return StatComparison{Verdict: StatCannotTell, Changes: changes}, nil
	}

	if changes != 0 {
		return StatComparison{Verdict: StatCannotTell, Changes: changes}, nil
	}

	// 6. Racy timestamp check when all compared stat fields match.
	if IsRacyStat(e.Stat, opts) {
		return StatComparison{
			Verdict: StatCannotTell,
			Changes: StatDataChanged,
			Racy:    true,
		}, nil
	}

	return StatComparison{Verdict: StatMatches}, nil
}

// SmudgeRacyEntry weakens a racy entry whose stat fields matched at rewrite
// time but whose stored content differed by setting its cached Size to 0
// without changing its ID or other stat fields.
func SmudgeRacyEntry(e Entry) Entry {
	if e.Mode == object.ModeGitlink || StatIsZero(e.Stat) {
		return e
	}
	e.Stat.Size = 0
	return e
}

// RefreshEntryStat updates e's cached stat fingerprint from obs after an
// explicit refresh confirms that the workspace file's converted content matches
// e.ID, retaining the actual mapped size even if the timestamp is racy.
func RefreshEntryStat(e Entry, obs ObservedStat) Entry {
	if e.Mode == object.ModeGitlink {
		return e
	}
	e.Stat = StatFromObserved(obs)
	return e
}

// RefreshProbe is called by [Refresh] for each stage-0 entry to obtain its
// observed worktree stat and, when stat comparison returns [StatCannotTell],
// whether the worktree file's converted blob content matches the staged entry.
type RefreshProbe func(ctx context.Context, e Entry) (obs ObservedStat, present bool, contentMatches func(ctx context.Context) (bool, error), err error)

type pendingStatUpdate struct {
	path string
	stat Stat
}

// Refresh updates cached stat fingerprints on stage-0 entries in idx whose
// worktree files match their staged content, smudging racy entries whose stat
// fields match at the index timestamp but whose content differs, and changing
// nothing else of any entry — preserving `TREE` cache-tree state and leaving
// idx unmodified on error or cancellation.
func Refresh(ctx context.Context, idx *Index, opts StatOptions, probe RefreshProbe) (MutationResult, error) {
	if err := ctx.Err(); err != nil {
		return MutationResult{}, err
	}
	if err := ValidateStatOptions(opts); err != nil {
		return MutationResult{}, err
	}
	if idx == nil || probe == nil {
		return MutationResult{}, nil
	}

	entries := idx.Entries()
	var pending []pendingStatUpdate
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return MutationResult{}, err
		}
		if e.Stage != StageMerged || e.Mode == object.ModeGitlink || e.Mode == object.ModeDir || e.Flags.IntentToAdd || e.Flags.SkipWorktree || e.Flags.AssumeValid {
			continue
		}
		obs, present, contentMatches, err := probe(ctx, e)
		if err != nil {
			return MutationResult{}, err
		}
		if !present {
			continue
		}
		cmp, err := CompareStat(e, obs, opts)
		if err != nil {
			return MutationResult{}, err
		}
		if cmp.Verdict != StatCannotTell || contentMatches == nil {
			continue
		}
		matches, err := contentMatches(ctx)
		if err != nil {
			return MutationResult{}, err
		}
		if matches {
			refreshed := RefreshEntryStat(e, obs)
			if refreshed.Stat != e.Stat {
				pending = append(pending, pendingStatUpdate{path: e.Path, stat: refreshed.Stat})
			}
		} else if cmp.Racy {
			smudged := SmudgeRacyEntry(e)
			if smudged.Stat != e.Stat {
				pending = append(pending, pendingStatUpdate{path: e.Path, stat: smudged.Stat})
			}
		}
	}

	var res MutationResult
	for _, u := range pending {
		if idx.UpdateEntryStat(u.path, StageMerged, u.stat) {
			res.Updated = append(res.Updated, u.path)
		}
	}
	return res, nil
}
