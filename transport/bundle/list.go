package bundle

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ListMode selects `bundle.mode` (`all` or `any`) for a version-1 bundle list.
type ListMode string

const (
	// ListModeAll indicates that every bundle in the list should be applied.
	ListModeAll ListMode = "all"
	// ListModeAny indicates that applying any single bundle in the list suffices.
	ListModeAny ListMode = "any"
)

// HeuristicCreationToken is the `bundle.heuristic=creationToken` heuristic
// name.
const HeuristicCreationToken = "creationToken"

// KeyValue holds a single `key=value` configuration pair in a bundle list.
type KeyValue struct {
	Key      string
	Value    string
	HasValue bool
}

// ListEntry describes one `bundle.<id>.*` entry inside a [List].
type ListEntry struct {
	ID               string
	URI              string
	CreationToken    uint64
	HasCreationToken bool
}

// List holds the interpreted metadata and entries of a Git bundle list decoded
// from either protocol-v2 `bundle-uri` `key=value` packets or a configuration-
// format bundle-list file.
type List struct {
	BaseURI      string
	Pairs        []KeyValue
	Version      int
	HasVersion   bool
	SupportedV1  bool
	Mode         ListMode
	HasMode      bool
	Heuristic    string
	Entries      []ListEntry
	UnknownKeys  []KeyValue
	InvalidNotes []string
}

// Usable reports whether l is a valid version-1 bundle list whose mode is
// recognized and where every declared `bundle.<id>` entry carries a non-empty URI.
func (l List) Usable() bool {
	if !l.SupportedV1 || (l.Mode != ListModeAll && l.Mode != ListModeAny) || len(l.InvalidNotes) > 0 {
		return false
	}
	for _, e := range l.Entries {
		if e.URI == "" {
			return false
		}
	}
	return true
}

func isURLOrAbsoluteForBundleList(u string) bool {
	if strings.Contains(u, "://") || strings.HasPrefix(u, "/") {
		return true
	}
	// SCP-like `host:path` where `:` precedes first `/` (and not `./` or `../`).
	if !strings.HasPrefix(u, "./") && !strings.HasPrefix(u, "../") {
		colon := strings.IndexByte(u, ':')
		slash := strings.IndexByte(u, '/')
		if colon > 0 && (slash < 0 || colon < slash) {
			return true
		}
	}
	return false
}

func stripFileFromBundleListURI(uri string) string {
	if uri == "" || strings.HasSuffix(uri, "/") {
		return uri
	}
	schemeSep := strings.Index(uri, "://")
	minPos := 0
	if schemeSep >= 0 {
		minPos = schemeSep + 3
		// Keep authority intact (`https://example.com` without path slash stays as-is).
		if slashAfterAuth := strings.IndexByte(uri[minPos:], '/'); slashAfterAuth < 0 {
			return uri
		}
	}
	lastSlash := strings.LastIndexByte(uri, '/')
	if lastSlash < minPos {
		return "."
	}
	if lastSlash == 0 && schemeSep < 0 {
		return "/"
	}
	return uri[:lastSlash]
}

func chopLastBundleBaseDir(base string, isRelLocal bool) (string, bool) {
	if base == "" {
		return "", false
	}
	schemeSep := strings.Index(base, "://")
	minSlash := 0
	if schemeSep >= 0 {
		authEnd := schemeSep + 3
		slashRel := strings.IndexByte(base[authEnd:], '/')
		if slashRel < 0 {
			return base, false
		}
		minSlash = authEnd + slashRel
	}
	idx := strings.LastIndexByte(base, '/')
	if idx >= minSlash && idx > 0 {
		return base[:idx], false
	}
	if idx == 0 && schemeSep < 0 {
		return "", false
	}
	if !isRelLocal {
		if colon := strings.LastIndexByte(base, ':'); colon > 0 && schemeSep < 0 {
			return base[:colon], true
		}
	}
	return base, false
}

// ResolveRelativeBundleURI resolves `entryURI` against `containingListURI` by
// stripping the list filename from `containingListURI` and applying relative
// `../` and `./` directory steps across URL, SCP-like, and local path syntaxes.
func ResolveRelativeBundleURI(containingListURI, entryURI string) string {
	if entryURI == "" || containingListURI == "" || isURLOrAbsoluteForBundleList(entryURI) {
		return entryURI
	}

	base := stripFileFromBundleListURI(containingListURI)
	base = strings.TrimSuffix(base, "/")
	isRelLocal := !isURLOrAbsoluteForBundleList(base)
	if isRelLocal && !strings.HasPrefix(base, "./") && !strings.HasPrefix(base, "../") {
		if base == "." {
			base = "."
		} else {
			base = "./" + base
		}
	}

	rel := entryURI
	colonSep := false
	for len(rel) > 0 {
		if strings.HasPrefix(rel, "../") {
			rel = rel[3:]
			var cs bool
			base, cs = chopLastBundleBaseDir(base, isRelLocal)
			colonSep = colonSep || cs
		} else if strings.HasPrefix(rel, "./") {
			rel = rel[2:]
		} else {
			break
		}
	}

	sep := "/"
	if colonSep {
		sep = ":"
	}
	var joined string
	if base == "" {
		joined = "/" + rel
	} else if base == "." {
		joined = rel
	} else {
		joined = base + sep + rel
	}
	if strings.HasSuffix(entryURI, "/") && len(joined) > 1 {
		joined = strings.TrimSuffix(joined, "/")
	}
	joined = strings.TrimPrefix(joined, "./")
	return joined
}

// StrictInterpretOptions controls whether malformed `bundle.*` keys/values
// return a hard error (used by protocol-v2 `bundle-uri` wire decoding) or are
// recorded in `List.InvalidNotes` as unusable list metadata (used by
// opportunistic config-format bundle-list bootstrap), paired with
// [DefaultStrictInterpretOptions].
type StrictInterpretOptions struct {
	BaseURI string
	Strict  bool
}

// DefaultStrictInterpretOptions returns zero-initialized [StrictInterpretOptions]
// (`Strict: false`).
func DefaultStrictInterpretOptions() StrictInterpretOptions {
	return StrictInterpretOptions{}
}

// InterpretListPairs interprets ordered `key=value` pairs into a [List].
func InterpretListPairs(pairs []KeyValue, opts StrictInterpretOptions) (List, error) {
	out := List{
		BaseURI: opts.BaseURI,
		Pairs:   slices.Clone(pairs),
		Version: 1, // Config-file bundle lists default version=1 and mode=all; protocol v2 requires explicit version=1.
		Mode:    ListModeAll,
	}
	indexByID := make(map[string]int)

	failOrNote := func(field, reason string) error {
		if opts.Strict {
			return &InvalidBundleError{
				Field:  field,
				Reason: reason,
			}
		}
		out.InvalidNotes = append(out.InvalidNotes, field+": "+reason)
		return nil
	}

	for _, kv := range pairs {
		firstDot := strings.IndexByte(kv.Key, '.')
		if firstDot <= 0 || !strings.EqualFold(kv.Key[:firstDot], "bundle") {
			out.UnknownKeys = append(out.UnknownKeys, kv)
			continue
		}
		rest := kv.Key[firstDot+1:]
		lastDot := strings.LastIndexByte(rest, '.')
		if lastDot < 0 {
			subkey := strings.ToLower(rest)
			switch subkey {
			case "version":
				if !kv.HasValue {
					if err := failOrNote(kv.Key, "bundle.version requires an integer value"); err != nil {
						return List{}, err
					}
					continue
				}
				v, err := strconv.Atoi(kv.Value)
				if err != nil {
					if fErr := failOrNote(kv.Key, "invalid bundle.version integer"); fErr != nil {
						return List{}, fErr
					}
					continue
				}
				out.Version = v
				out.HasVersion = true
			case "mode":
				if !kv.HasValue {
					if err := failOrNote(kv.Key, "bundle.mode requires 'all' or 'any'"); err != nil {
						return List{}, err
					}
					continue
				}
				switch kv.Value {
				case "all":
					out.Mode = ListModeAll
					out.HasMode = true
				case "any":
					out.Mode = ListModeAny
					out.HasMode = true
				default:
					if err := failOrNote(kv.Key, fmt.Sprintf("invalid bundle.mode %q", kv.Value)); err != nil {
						return List{}, err
					}
				}
			case "heuristic":
				if kv.HasValue && kv.Value == HeuristicCreationToken {
					out.Heuristic = HeuristicCreationToken
				} else if !kv.HasValue {
					if err := failOrNote(kv.Key, "bundle.heuristic requires a value"); err != nil {
						return List{}, err
					}
				} else {
					// Unknown heuristic names are ignored and preserved in UnknownKeys.
					out.UnknownKeys = append(out.UnknownKeys, kv)
				}
			default:
				out.UnknownKeys = append(out.UnknownKeys, kv)
			}
			continue
		}

		id := rest[:lastDot]
		subkey := strings.ToLower(rest[lastDot+1:])
		if id == "" || subkey == "" {
			if err := failOrNote(kv.Key, fmt.Sprintf("malformed bundle subsection key %q", kv.Key)); err != nil {
				return List{}, err
			}
			continue
		}
		idx, exists := indexByID[id]
		if !exists {
			idx = len(out.Entries)
			indexByID[id] = idx
			out.Entries = append(out.Entries, ListEntry{ID: id})
		}
		switch subkey {
		case "uri":
			if !kv.HasValue || kv.Value == "" {
				if err := failOrNote(kv.Key, "empty bundle uri"); err != nil {
					return List{}, err
				}
				continue
			}
			if out.Entries[idx].URI != "" {
				if err := failOrNote(kv.Key, fmt.Sprintf("duplicate uri for bundle.%s", id)); err != nil {
					return List{}, err
				}
				continue
			}
			resolved := kv.Value
			if opts.BaseURI != "" {
				resolved = ResolveRelativeBundleURI(opts.BaseURI, kv.Value)
			}
			out.Entries[idx].URI = resolved
		case "creationtoken":
			if !kv.HasValue {
				if err := failOrNote(kv.Key, "invalid bundle creationToken"); err != nil {
					return List{}, err
				}
				continue
			}
			tok, err := strconv.ParseUint(kv.Value, 10, 64)
			if err != nil {
				if opts.Strict {
					return List{}, &InvalidBundleError{Field: kv.Key, Value: kv.Value, Reason: "invalid bundle creationToken"}
				}
				// In non-strict config mode, warn/note and leave HasCreationToken false as Git does.
				out.UnknownKeys = append(out.UnknownKeys, kv)
				continue
			}
			out.Entries[idx].CreationToken = tok
			out.Entries[idx].HasCreationToken = true
		default:
			out.UnknownKeys = append(out.UnknownKeys, kv)
		}
	}

	if out.HasVersion && out.Version == 1 && len(out.InvalidNotes) == 0 {
		out.SupportedV1 = true
	} else {
		out.SupportedV1 = false
		if opts.Strict {
			out.Entries = nil
		}
	}
	return out, nil
}

// ParseListConfig parses a Git configuration-format bundle-list payload into a
// [List], resolving relative `bundle.<id>.uri` values against baseURI and
// retaining unknown keys without interpreting them as URIs.
func ParseListConfig(baseURI string, data []byte) (List, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return List{}, &InvalidBundleError{
			Field:  "bundle-list",
			Reason: "bundle list contains NUL byte",
		}
	}
	// Strip optional UTF-8 BOM.
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		data = data[3:]
	}

	pairs, err := lexBundleListINI(data)
	if err != nil {
		return List{}, err
	}
	list, err := InterpretListPairs(pairs, StrictInterpretOptions{
		BaseURI: baseURI,
		Strict:  false,
	})
	if err != nil {
		return List{}, err
	}
	for _, e := range list.Entries {
		if e.URI == "" {
			list.SupportedV1 = false
			list.InvalidNotes = append(list.InvalidNotes, fmt.Sprintf("bundle.%s: missing uri", e.ID))
		}
	}
	return list, nil
}

func isINISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r'
}

func isINIKeyChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-'
}

func lexBundleListINI(data []byte) ([]KeyValue, error) {
	var pairs []KeyValue
	var curSection string
	var curSub string
	hasSection := false

	pos := 0
	n := len(data)
	skipLineComment := func() {
		for pos < n && data[pos] != '\n' {
			pos++
		}
		if pos < n && data[pos] == '\n' {
			pos++
		}
	}

	for pos < n {
		for pos < n && (isINISpace(data[pos]) || data[pos] == '\n') {
			pos++
		}
		if pos >= n {
			break
		}
		if data[pos] == '#' || data[pos] == ';' {
			skipLineComment()
			continue
		}

		if data[pos] == '[' {
			pos++
			secStart := pos
			for pos < n {
				ch := data[pos]
				if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' {
					pos++
				} else {
					break
				}
			}
			secName := strings.ToLower(string(data[secStart:pos]))
			if secName == "" {
				return nil, &InvalidBundleError{Offset: int64(secStart), Field: "section", Reason: "empty INI section name"}
			}
			subName := ""
			if pos < n && (data[pos] == ' ' || data[pos] == '\t') {
				for pos < n && (data[pos] == ' ' || data[pos] == '\t') {
					pos++
				}
				if pos >= n || data[pos] != '"' {
					return nil, &InvalidBundleError{Offset: int64(pos), Field: "section", Reason: "expected quoted subsection name"}
				}
				pos++ // skip opening `"`
				var sb strings.Builder
				closed := false
				for pos < n {
					ch := data[pos]
					if ch == '\n' {
						return nil, &InvalidBundleError{Offset: int64(pos), Field: "section", Reason: "newline inside section header"}
					}
					if ch == '\\' {
						pos++
						if pos >= n || data[pos] == '\n' {
							return nil, &InvalidBundleError{Offset: int64(pos), Field: "section", Reason: "incomplete escape in subsection"}
						}
						sb.WriteByte(data[pos])
						pos++
						continue
					}
					if ch == '"' {
						pos++
						closed = true
						break
					}
					sb.WriteByte(ch)
					pos++
				}
				if !closed {
					return nil, &InvalidBundleError{Offset: int64(pos), Field: "section", Reason: "unclosed quote in subsection"}
				}
				subName = sb.String()
			} else if pos < n && strings.ContainsRune(secName, '.') {
				// Legacy `[section.subsection]` syntax.
				dotIdx := strings.IndexByte(secName, '.')
				subName = string(data[secStart+dotIdx+1 : pos])
				secName = secName[:dotIdx]
			}
			if pos >= n || data[pos] != ']' {
				return nil, &InvalidBundleError{Offset: int64(pos), Field: "section", Reason: "missing closing ']' on section header"}
			}
			pos++
			for pos < n && isINISpace(data[pos]) {
				pos++
			}
			if pos < n && (data[pos] == '#' || data[pos] == ';') {
				skipLineComment()
			} else if pos < n && data[pos] == '\n' {
				pos++
			} else if pos < n {
				return nil, &InvalidBundleError{Offset: int64(pos), Field: "section", Reason: "trailing characters after ']'"}
			}
			curSection = secName
			curSub = subName
			hasSection = true
			continue
		}

		if !hasSection {
			return nil, &InvalidBundleError{Offset: int64(pos), Field: "key", Reason: "configuration variable before any section header"}
		}

		keyStart := pos
		if !((data[pos] >= 'a' && data[pos] <= 'z') || (data[pos] >= 'A' && data[pos] <= 'Z')) {
			return nil, &InvalidBundleError{Offset: int64(pos), Field: "key", Reason: "variable name must start with an ASCII letter"}
		}
		for pos < n && isINIKeyChar(data[pos]) {
			pos++
		}
		varName := strings.ToLower(string(data[keyStart:pos]))
		fullKey := curSection + "." + varName
		if curSub != "" {
			fullKey = curSection + "." + curSub + "." + varName
		}

		for pos < n && isINISpace(data[pos]) {
			pos++
		}
		if pos >= n || data[pos] == '\n' || data[pos] == '#' || data[pos] == ';' {
			// Valueless boolean key.
			pairs = append(pairs, KeyValue{Key: fullKey, HasValue: false})
			if pos < n && (data[pos] == '#' || data[pos] == ';') {
				skipLineComment()
			} else if pos < n && data[pos] == '\n' {
				pos++
			}
			continue
		}
		if data[pos] != '=' {
			return nil, &InvalidBundleError{Offset: int64(pos), Field: fullKey, Reason: "expected '=' after variable name"}
		}
		pos++ // skip '='

		// Parse value through newline (supporting quotes, escapes, and `\` line continuations).
		var valBuf strings.Builder
		var trailingSpace strings.Builder
		inQuotes := false

		for pos < n {
			// Skip leading unquoted whitespace right after '=' or after line continuation before any content.
			ch := data[pos]
			if !inQuotes {
				if ch == '\n' {
					pos++
					break
				}
				if ch == '\r' {
					pos++
					continue
				}
				if ch == '#' || ch == ';' {
					skipLineComment()
					break
				}
				if ch == ' ' || ch == '\t' {
					if valBuf.Len() > 0 {
						trailingSpace.WriteByte(ch)
					}
					pos++
					continue
				}
			}

			if !inQuotes && trailingSpace.Len() > 0 {
				valBuf.WriteString(trailingSpace.String())
				trailingSpace.Reset()
			}

			if ch == '"' {
				inQuotes = !inQuotes
				pos++
				continue
			}
			if ch == '\\' {
				pos++
				if pos < n && data[pos] == '\r' {
					pos++
				}
				if pos < n && data[pos] == '\n' {
					// Line continuation!
					pos++
					continue
				}
				if pos >= n {
					return nil, &InvalidBundleError{Offset: int64(pos), Field: fullKey, Reason: "dangling backslash at EOF"}
				}
				switch data[pos] {
				case 'n':
					valBuf.WriteByte('\n')
				case 't':
					valBuf.WriteByte('\t')
				case 'b':
					valBuf.WriteByte('\b')
				case '\\', '"':
					valBuf.WriteByte(data[pos])
				default:
					return nil, &InvalidBundleError{Offset: int64(pos), Field: fullKey, Reason: fmt.Sprintf("unknown escape \\%c in bundle list value", data[pos])}
				}
				pos++
				continue
			}
			if inQuotes && ch == '\n' {
				return nil, &InvalidBundleError{Offset: int64(pos), Field: fullKey, Reason: "unclosed quote in bundle list value"}
			}
			valBuf.WriteByte(ch)
			pos++
		}
		if inQuotes {
			return nil, &InvalidBundleError{Offset: int64(pos), Field: fullKey, Reason: "unclosed quote at EOF in bundle list value"}
		}

		pairs = append(pairs, KeyValue{
			Key:      fullKey,
			Value:    valBuf.String(),
			HasValue: true,
		})
	}

	return pairs, nil
}
