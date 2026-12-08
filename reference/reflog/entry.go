package reflog

import (
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Entry is one immutable reflog record.
type Entry struct {
	OldID     object.ID
	NewID     object.ID
	Committer object.Identity
	Message   string
}

// Input supplies caller-specified reflog metadata for a [BatchUpdate].
// SymrefMessage optionally overrides Message on the tracked symbolic
// reference's history entry when the batch or store configures TrackedSymref.
type Input struct {
	Committer     object.Identity
	Message       string
	SymrefMessage opt.Val[string]
}

// EffectiveSymrefMessage returns the message recorded on the tracked symbolic
// reference's history entry alongside whether an explicit SymrefMessage
// override is active.
func EffectiveSymrefMessage(in Input) (msg string, overridden bool) {
	if m, ok := in.SymrefMessage.Get(); ok {
		return m, true
	}
	return in.Message, false
}

// ValidateEntry checks reflog entry field invariants and size limits.
func ValidateEntry(format object.Format, name reference.Name, entry Entry, maxEntryBytes int) error {
	if !format.Valid() {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "invalid hash format"}
	}
	if entry.OldID.IsSet() && entry.OldID.Format() != format {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "old ID hash format mismatch"}
	}
	if entry.NewID.IsSet() && entry.NewID.Format() != format {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "new ID hash format mismatch"}
	}
	// History entry timestamps require positive Unix seconds in [1, 2^63-1];
	// native Git's files reflog parser treats timestamp 0 as malformed and
	// silently drops such lines.
	if entry.Committer.When.Seconds < 1 {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "timestamp seconds must be >= 1"}
	}
	if !entry.Committer.When.ValidZone() {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "timezone offset out of [-5999, 5999]"}
	}
	if hasInvalidIdentBytes(entry.Committer.Name) {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "committer name contains NUL, LF, '<', or '>'"}
	}
	if hasInvalidIdentBytes(entry.Committer.Email) {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "committer email contains NUL, LF, '<', or '>'"}
	}
	if strings.IndexByte(entry.Message, 0) >= 0 || strings.IndexByte(entry.Message, '\n') >= 0 {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "message contains NUL or LF"}
	}
	total := len(entry.Committer.Name) + len(entry.Committer.Email) + len(entry.Message)
	if maxEntryBytes > 0 && total > maxEntryBytes {
		return &InvalidHistoryEntryError{Name: name, Entry: entry, Reason: "identity + message exceeds max history entry size"}
	}
	return nil
}

func hasInvalidIdentBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 0, '\n', '<', '>':
			return true
		}
	}
	return false
}

// NormalizeAppendMessage collapses runs of ASCII whitespace to single spaces and
// trims leading/trailing ASCII whitespace.
func NormalizeAppendMessage(name reference.Name, msg string) (string, error) {
	if strings.IndexByte(msg, 0) >= 0 {
		return "", &InvalidHistoryEntryError{Name: name, Reason: "message contains NUL"}
	}
	var b strings.Builder
	b.Grow(len(msg))
	inSpace := false
	for i := 0; i < len(msg); i++ {
		c := msg[i]
		if isASCIIWhitespace(c) {
			if b.Len() > 0 {
				inSpace = true
			}
			continue
		}
		if inSpace {
			b.WriteByte(' ')
			inSpace = false
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

func isASCIIWhitespace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}
