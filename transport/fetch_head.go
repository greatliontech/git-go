package transport

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// FetchHeadRecord represents one fetched source reference row rendered into
// `FETCH_HEAD` data.
type FetchHeadRecord struct {
	ID         object.ID
	ForMerge   bool
	SourceName string
	RemoteURL  string
}

// SanitizeFetchHeadURL removes URL secrets via [urlpolicy.RedactURL], trims
// trailing slashes, removes a trailing `.git` suffix when the remaining address
// exceeds five bytes, and renders each LF byte as the two-byte sequence `\n`.
// An empty URL renders as `"foreign"`.
func SanitizeFetchHeadURL(rawURL string) string {
	u := rawURL
	if u == "" {
		u = "foreign"
	} else {
		u = urlpolicy.RedactURL(u)
	}

	u = strings.TrimRight(u, "/")
	if len(u) > 5 && strings.HasSuffix(u, ".git") {
		u = u[:len(u)-4]
	}
	if strings.IndexByte(u, '\n') >= 0 {
		u = strings.ReplaceAll(u, "\n", `\n`)
	}
	return u
}

// FormatFetchHeadDescription formats the third tab-separated column of a
// `FETCH_HEAD` line for sourceName and rawURL without the trailing LF.
func FormatFetchHeadDescription(sourceName, rawURL string) string {
	cleanURL := SanitizeFetchHeadURL(rawURL)
	switch {
	case sourceName == "" || sourceName == "HEAD":
		return cleanURL
	case strings.HasPrefix(sourceName, "refs/heads/"):
		return fmt.Sprintf("branch '%s' of %s", strings.TrimPrefix(sourceName, "refs/heads/"), cleanURL)
	case strings.HasPrefix(sourceName, "refs/tags/"):
		return fmt.Sprintf("tag '%s' of %s", strings.TrimPrefix(sourceName, "refs/tags/"), cleanURL)
	case strings.HasPrefix(sourceName, "refs/remotes/"):
		return fmt.Sprintf("remote-tracking branch '%s' of %s", strings.TrimPrefix(sourceName, "refs/remotes/"), cleanURL)
	default:
		return fmt.Sprintf("'%s' of %s", sourceName, cleanURL)
	}
}

// FormatFetchHead renders `records` in native Git `FETCH_HEAD` wire format,
// placing all `ForMerge` rows before `not-for-merge` rows while preserving
// relative order within each group.
func FormatFetchHead(records []FetchHeadRecord) ([]byte, error) {
	if len(records) == 0 {
		return nil, nil
	}
	var expectedFmt object.Format
	for i, rec := range records {
		if !rec.ID.IsSet() || rec.ID.IsNull() || !rec.ID.Format().Valid() {
			return nil, &InvalidClientRequestError{
				Op:     "FormatFetchHead",
				Field:  fmt.Sprintf("Records[%d].ID", i),
				Value:  rec.ID.String(),
				Reason: "FETCH_HEAD record ID must be a valid non-null object ID",
			}
		}
		if !expectedFmt.Valid() {
			expectedFmt = rec.ID.Format()
		} else if rec.ID.Format() != expectedFmt {
			return nil, &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   rec.ID.Format(),
				ID:       rec.ID,
			}
		}
		if strings.IndexByte(rec.SourceName, '\n') >= 0 || strings.IndexByte(rec.SourceName, 0) >= 0 {
			return nil, &InvalidClientRequestError{
				Op:     "FormatFetchHead",
				Field:  fmt.Sprintf("Records[%d].SourceName", i),
				Value:  rec.SourceName,
				Reason: "FETCH_HEAD SourceName must not contain NUL or LF",
			}
		}
		if strings.IndexByte(rec.RemoteURL, 0) >= 0 {
			return nil, &InvalidClientRequestError{
				Op:     "FormatFetchHead",
				Field:  fmt.Sprintf("Records[%d].RemoteURL", i),
				Reason: "FETCH_HEAD RemoteURL must not contain NUL",
			}
		}
	}

	var buf bytes.Buffer
	for _, wantMerge := range []bool{true, false} {
		for _, rec := range records {
			if rec.ForMerge != wantMerge {
				continue
			}
			marker := "not-for-merge"
			if rec.ForMerge {
				marker = ""
			}
			desc := FormatFetchHeadDescription(rec.SourceName, rec.RemoteURL)
			buf.WriteString(rec.ID.String())
			buf.WriteByte('\t')
			buf.WriteString(marker)
			buf.WriteByte('\t')
			buf.WriteString(desc)
			buf.WriteByte('\n')
		}
	}
	return buf.Bytes(), nil
}

// ParseFetchHead parses `FETCH_HEAD` wire bytes under `format` into ordered
// [FetchHeadRecord] entries. The rendered URL text in the third column is
// preserved verbatim without unescaping backslash sequences so Windows
// drive/backslash paths round-trip without corruption.
func ParseFetchHead(format object.Format, data []byte) ([]FetchHeadRecord, error) {
	if !format.Valid() {
		return nil, &InvalidClientRequestError{
			Op:     "ParseFetchHead",
			Field:  "Format",
			Reason: fmt.Sprintf("invalid object format %v", format),
		}
	}
	if len(data) == 0 {
		return nil, nil
	}

	var out []FetchHeadRecord
	rem := data
	lineNum := 0
	for len(rem) > 0 {
		lineNum++
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			return nil, &ProtocolError{
				Phase:  "fetch-head",
				Field:  fmt.Sprintf("line[%d]", lineNum),
				Reason: "unterminated FETCH_HEAD line (missing LF)",
			}
		}
		line := string(rem[:nl])
		rem = rem[nl+1:]

		tab1 := strings.IndexByte(line, '\t')
		if tab1 < 0 {
			return nil, &ProtocolError{
				Phase:  "fetch-head",
				Field:  fmt.Sprintf("line[%d]", lineNum),
				Reason: "missing first TAB in FETCH_HEAD line",
			}
		}
		idHex := line[:tab1]
		afterTab1 := line[tab1+1:]
		tab2 := strings.IndexByte(afterTab1, '\t')
		if tab2 < 0 {
			return nil, &ProtocolError{
				Phase:  "fetch-head",
				Field:  fmt.Sprintf("line[%d]", lineNum),
				Reason: "missing second TAB in FETCH_HEAD line",
			}
		}
		marker := afterTab1[:tab2]
		desc := afterTab1[tab2+1:]

		id, err := object.ParseID(format, idHex)
		if err != nil || id.IsNull() {
			return nil, &ProtocolError{
				Phase:  "fetch-head",
				Field:  fmt.Sprintf("line[%d].ID", lineNum),
				Reason: fmt.Sprintf("invalid FETCH_HEAD object ID %q", idHex),
				Cause:  err,
			}
		}

		var forMerge bool
		switch marker {
		case "":
			forMerge = true
		case "not-for-merge":
			forMerge = false
		default:
			return nil, &ProtocolError{
				Phase:  "fetch-head",
				Field:  fmt.Sprintf("line[%d].Marker", lineNum),
				Reason: fmt.Sprintf("invalid FETCH_HEAD merge marker %q", marker),
			}
		}

		srcName, remoteURL := parseFetchHeadDescription(desc)
		out = append(out, FetchHeadRecord{
			ID:         id,
			ForMerge:   forMerge,
			SourceName: srcName,
			RemoteURL:  remoteURL,
		})
	}
	return out, nil
}

func parseFetchHeadDescription(desc string) (sourceName, remoteURL string) {
	for _, p := range []struct {
		prefix    string
		refPrefix string
	}{
		{prefix: "branch '", refPrefix: "refs/heads/"},
		{prefix: "tag '", refPrefix: "refs/tags/"},
		{prefix: "remote-tracking branch '", refPrefix: "refs/remotes/"},
		{prefix: "'", refPrefix: ""},
	} {
		if strings.HasPrefix(desc, p.prefix) {
			rest := desc[len(p.prefix):]
			if sep := strings.Index(rest, "' of "); sep >= 0 {
				return p.refPrefix + rest[:sep], rest[sep+len("' of "):]
			}
		}
	}
	return "HEAD", desc
}
