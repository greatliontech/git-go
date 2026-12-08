package idxfile

import (
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestEntryStatFromEntryInfoAndStatFromEntryInfo(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-stat-form",
		"REQ-index-file-stat-size",
		"REQ-index-file-stat-kind",
	)

	mtime := time.Unix(1700000001, 123456789)
	ctime := time.Unix(1700000002, 987654321)
	info := filetree.EntryInfo{
		Name:          "run.sh",
		Path:          "bin/run.sh",
		Kind:          filetree.KindRegular,
		Executable:    true,
		Size:          1 << 32, // 4 GiB -> mapped to 0x80000000
		DeviceID:      0x1_0000_0042,
		Inode:         0x2_0000_0099,
		UID:           1000,
		GID:           1001,
		ModTime:       mtime,
		ChangeTime:    ctime,
		HasModTime:    true,
		HasChangeTime: true,
		HasIdentity:   true,
		HasOwner:      true,
	}
	st := EntryStatFromEntryInfo(info)
	if st.Size != 0x80000000 || st.Dev != 0x42 || st.Ino != 0x99 || st.UID != 1000 || st.GID != 1001 {
		t.Fatalf("unexpected EntryStatFromEntryInfo: %+v", st)
	}
	if st.MTimeSec != uint32(mtime.Unix()) || st.MTimeNsec != 123456789 || st.CTimeSec != uint32(ctime.Unix()) || st.CTimeNsec != 987654321 {
		t.Fatalf("unexpected timestamps in EntryStatFromEntryInfo: %+v", st)
	}

	obs := StatFromEntryInfo(info, object.ID{})
	if obs.Kind != index.ObservedRegular || !obs.Executable || obs.Size != (1<<32) {
		t.Fatalf("unexpected StatFromEntryInfo: %+v", obs)
	}

	// When HasChangeTime is false, CTime falls back to ModTime.
	noChangeInfo := filetree.EntryInfo{
		Kind:       filetree.KindSymlink,
		Size:       19,
		ModTime:    mtime,
		HasModTime: true,
	}
	symSt := EntryStatFromEntryInfo(noChangeInfo)
	if symSt.CTimeSec != uint32(mtime.Unix()) || symSt.CTimeNsec != 123456789 || symSt.Size != 19 {
		t.Fatalf("unexpected symlink EntryStatFromEntryInfo fallback: %+v", symSt)
	}
	symObs := StatFromEntryInfo(noChangeInfo, object.ID{})
	if symObs.Kind != index.ObservedSymlink || symObs.Size != 19 {
		t.Fatalf("unexpected symlink StatFromEntryInfo: %+v", symObs)
	}

	subID := mustFileTestID(t, object.SHA1, "1111111111111111111111111111111111111111")
	dirInfo := filetree.EntryInfo{Kind: filetree.KindDirectory, Size: 4096}
	dirSt := EntryStatFromEntryInfo(dirInfo)
	if dirSt.Size != 0 {
		t.Fatalf("expected directory EntryStatFromEntryInfo Size=0, got %d", dirSt.Size)
	}
	gitlinkObs := StatFromEntryInfo(dirInfo, subID)
	if gitlinkObs.Kind != index.ObservedDirectory || gitlinkObs.SubmoduleHEAD != subID {
		t.Fatalf("expected ObservedDirectory with submoduleHEAD, got %+v", gitlinkObs)
	}

	otherObs := StatFromEntryInfo(filetree.EntryInfo{Kind: filetree.KindOther}, object.ID{})
	if otherObs.Kind != index.ObservedOther {
		t.Fatalf("expected ObservedOther, got %v", otherObs.Kind)
	}
}

func TestEntryStatFromEntryInfoPropertyRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		size := rapid.Uint64().Draw(t, "size")
		dev := rapid.Uint64().Draw(t, "dev")
		ino := rapid.Uint64().Draw(t, "ino")
		uid := rapid.Uint32().Draw(t, "uid")
		gid := rapid.Uint32().Draw(t, "gid")
		exec := rapid.Bool().Draw(t, "exec")

		info := filetree.EntryInfo{
			Kind:        filetree.KindRegular,
			Executable:  exec,
			Size:        size,
			DeviceID:    dev,
			Inode:       ino,
			UID:         uid,
			GID:         gid,
			HasIdentity: true,
			HasOwner:    true,
		}
		st := EntryStatFromEntryInfo(info)
		if st.Size != index.MapStatSize(size) {
			t.Fatalf("Size = %#x, want %#x", st.Size, index.MapStatSize(size))
		}
		if size > 0 && st.Size == 0 {
			t.Fatalf("positive size %d mapped to 0 (violates REQ-index-file-stat-size)", size)
		}
		if st.Dev != uint32(dev) || st.Ino != uint32(ino) {
			t.Fatalf("low-32 truncation mismatch: dev=%#x ino=%#x", st.Dev, st.Ino)
		}
	})
}
