package idxfile

import (
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

// EntryStatFromEntryInfo converts a workspace [filetree.EntryInfo] into the
// 32-bit truncated cached [index.Stat] fields written in `DIRC` entries.
func EntryStatFromEntryInfo(info filetree.EntryInfo) index.Stat {
	return index.StatFromObserved(StatFromEntryInfo(info, object.ID{}))
}

// StatFromEntryInfo converts a workspace [filetree.EntryInfo] (and optional
// resolved submodule HEAD commit ID for gitlinks) into a [index.ObservedStat]
// suitable for [index.CompareStat].
func StatFromEntryInfo(info filetree.EntryInfo, submoduleHEAD object.ID) index.ObservedStat {
	var obsKind index.ObservedKind
	switch info.Kind {
	case filetree.KindRegular:
		obsKind = index.ObservedRegular
	case filetree.KindSymlink:
		obsKind = index.ObservedSymlink
	case filetree.KindDirectory:
		obsKind = index.ObservedDirectory
	default:
		obsKind = index.ObservedOther
	}
	in := index.ObservedStatInput{
		Kind:          obsKind,
		Executable:    info.Executable,
		Size:          info.Size,
		HasIdentity:   info.HasIdentity,
		DeviceID:      info.DeviceID,
		Inode:         info.Inode,
		HasOwner:      info.HasOwner,
		UID:           info.UID,
		GID:           info.GID,
		SubmoduleHEAD: submoduleHEAD,
	}
	if info.HasModTime {
		in.ModTime = opt.Of(info.ModTime)
	}
	if info.HasChangeTime {
		in.ChangeTime = opt.Of(info.ChangeTime)
	}
	return index.NewObservedStat(in)
}
