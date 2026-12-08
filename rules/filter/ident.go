package filter

import (
	"bytes"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// CollapseIdent replaces single-line "$Id:...$" markers in data with "$Id$",
// proceeding left-to-right without rescanning replacement bytes, consuming a
// replaced marker's closing '$', and otherwise resuming immediately after the
// opening '$'.
func CollapseIdent(data []byte) []byte {
	if !bytes.Contains(data, []byte("$Id:")) {
		return slices.Clone(data)
	}

	out := make([]byte, 0, len(data))
	rest := data
	for len(rest) > 0 {
		idx := bytes.IndexByte(rest, '$')
		if idx < 0 {
			out = append(out, rest...)
			break
		}
		out = append(out, rest[:idx+1]...)
		rest = rest[idx+1:]

		if len(rest) > 3 && rest[0] == 'I' && rest[1] == 'd' && rest[2] == ':' {
			afterColon := rest[3:]
			closeIdx := bytes.IndexByte(afterColon, '$')
			if closeIdx < 0 {
				out = append(out, rest...)
				break
			}
			payload := afterColon[:closeIdx]
			if bytes.IndexByte(payload, '\n') >= 0 {
				continue
			}
			out = append(out, "Id$"...)
			rest = afterColon[closeIdx+1:]
		}
	}
	return out
}

func isEligibleOutboundIdentPayload(payload []byte) bool {
	if bytes.IndexByte(payload, '\n') >= 0 {
		return false
	}
	for i, b := range payload {
		if b == ' ' && i != 0 && i != len(payload)-1 {
			return false
		}
	}
	return true
}

// ExpandIdent replaces "$Id$" and eligible single-line "$Id:...$" markers in
// data with "$Id: <hex-blob-id> $" using blobID.
func ExpandIdent(data []byte, blobID object.ID) ([]byte, error) {
	if !blobID.IsSet() || blobID.IsNull() {
		return nil, &InvalidOptionsError{
			Direction: worktree.FilterSmudge,
			Option:    "BlobID",
			Value:     blobID.String(),
			Reason:    "blob object id must be a set non-null object id",
		}
	}
	if !bytes.Contains(data, []byte("$Id")) {
		return slices.Clone(data), nil
	}

	replacement := "Id: " + blobID.String() + " $"
	out := make([]byte, 0, len(data)+len(replacement))
	rest := data
	for len(rest) > 0 {
		idx := bytes.IndexByte(rest, '$')
		if idx < 0 {
			out = append(out, rest...)
			break
		}
		out = append(out, rest[:idx+1]...)
		rest = rest[idx+1:]

		if len(rest) < 3 || rest[0] != 'I' || rest[1] != 'd' {
			continue
		}

		switch rest[2] {
		case '$':
			out = append(out, replacement...)
			rest = rest[3:]
		case ':':
			afterColon := rest[3:]
			closeIdx := bytes.IndexByte(afterColon, '$')
			if closeIdx < 0 {
				out = append(out, rest...)
				rest = nil
				break
			}
			payload := afterColon[:closeIdx]
			if !isEligibleOutboundIdentPayload(payload) {
				continue
			}
			out = append(out, replacement...)
			rest = afterColon[closeIdx+1:]
		default:
			continue
		}
	}
	return out, nil
}
