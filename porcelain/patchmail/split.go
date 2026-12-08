package patchmail

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

// MailFormat identifies a patch-mail input format.
type MailFormat uint8

const (
	// FormatAuto selects the format automatically from the first source.
	FormatAuto MailFormat = 0
	// FormatMbox selects standard Unix `From ` mailbox splitting.
	FormatMbox MailFormat = 1
	// FormatMboxrd selects `mboxrd` splitting with `>From ` unquoting.
	FormatMboxrd MailFormat = 2
	// FormatStGit selects Stacked Git patch conversion.
	FormatStGit MailFormat = 3
	// FormatStGitSeries selects Stacked Git series manifest expansion.
	FormatStGitSeries MailFormat = 4
	// FormatHg selects Mercurial changeset export conversion.
	FormatHg MailFormat = 5
)

// Valid reports whether f is a defined [MailFormat].
func (f MailFormat) Valid() bool {
	return f <= FormatHg
}

// String returns the canonical format name of f.
func (f MailFormat) String() string {
	switch f {
	case FormatAuto:
		return "auto"
	case FormatMbox:
		return "mbox"
	case FormatMboxrd:
		return "mboxrd"
	case FormatStGit:
		return "stgit"
	case FormatStGitSeries:
		return "stgit-series"
	case FormatHg:
		return "hg"
	default:
		return fmt.Sprintf("MailFormat(%d)", f)
	}
}

// ParseMailFormat parses a patch-mail format name (`mbox`, `mboxrd`, `stgit`,
// `stgit-series`, `hg`).
func ParseMailFormat(name string) (MailFormat, error) {
	switch name {
	case "", "auto":
		return FormatAuto, nil
	case "mbox":
		return FormatMbox, nil
	case "mboxrd":
		return FormatMboxrd, nil
	case "stgit":
		return FormatStGit, nil
	case "stgit-series":
		return FormatStGitSeries, nil
	case "hg":
		return FormatHg, nil
	default:
		return 0, &InvalidMailOptionsError{
			Option: "Format",
			Value:  name,
			Reason: fmt.Sprintf("unknown mail format %q", name),
		}
	}
}

// SeriesSourceReader loads relative patch files referenced by an `stgit-series`
// manifest without ambient host filesystem access.
type SeriesSourceReader interface {
	ReadSeriesSource(ctx context.Context, relPath string) ([]byte, error)
}

// SeriesSourceReaderFunc adapts an ordinary function to [SeriesSourceReader].
type SeriesSourceReaderFunc func(ctx context.Context, relPath string) ([]byte, error)

// ReadSeriesSource invokes f(ctx, relPath).
func (f SeriesSourceReaderFunc) ReadSeriesSource(ctx context.Context, relPath string) ([]byte, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in SeriesSourceReaderFunc.ReadSeriesSource is misuse")
	}
	if f == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "ConvertStGitSeries",
			Option:    "SeriesReader",
			Reason:    "nil SeriesSourceReaderFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, relPath)
}

// NewWorkspaceSeriesReader adapts ws into a [SeriesSourceReader].
func NewWorkspaceSeriesReader(ws worktree.Workspace) SeriesSourceReader {
	return SeriesSourceReaderFunc(func(ctx context.Context, relPath string) ([]byte, error) {
		if ws == nil {
			return nil, &InvalidMailOptionsError{
				Operation: "ConvertStGitSeries",
				Option:    "Workspace",
				Reason:    "nil worktree.Workspace",
			}
		}
		rc, err := ws.Open(ctx, relPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		return io.ReadAll(rc)
	})
}

// MaildirReader enumerates and reads a Maildir's `cur` and `new`
// subdirectories.
type MaildirReader interface {
	ListMaildir(ctx context.Context, subDir string) ([]string, error)
	ReadMaildirFile(ctx context.Context, subDir, name string) ([]byte, error)
}

type workspaceMaildirReader struct {
	ws      worktree.Workspace
	rootDir string
}

// NewWorkspaceMaildirReader adapts ws (rooted at dir, or `""` for workspace
// root) into a [MaildirReader].
func NewWorkspaceMaildirReader(ws worktree.Workspace, dir string) MaildirReader {
	return &workspaceMaildirReader{ws: ws, rootDir: strings.Trim(dir, "/")}
}

func (m *workspaceMaildirReader) joinSub(parts ...string) string {
	var clean []string
	if m.rootDir != "" && m.rootDir != "." {
		clean = append(clean, m.rootDir)
	}
	for _, p := range parts {
		if p != "" {
			clean = append(clean, p)
		}
	}
	return strings.Join(clean, "/")
}

func (m *workspaceMaildirReader) ListMaildir(ctx context.Context, subDir string) ([]string, error) {
	if m.ws == nil {
		return nil, &InvalidMailOptionsError{Option: "Maildir", Reason: "nil worktree.Workspace"}
	}
	entries, err := m.ws.ReadDir(ctx, m.joinSub(subDir))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Name == "" || strings.HasPrefix(e.Name, ".") || e.Kind == worktree.KindDirectory {
			continue
		}
		names = append(names, e.Name)
	}
	return names, nil
}

func (m *workspaceMaildirReader) ReadMaildirFile(ctx context.Context, subDir, name string) ([]byte, error) {
	if m.ws == nil {
		return nil, &InvalidMailOptionsError{Option: "Maildir", Reason: "nil worktree.Workspace"}
	}
	rc, err := m.ws.Open(ctx, m.joinSub(subDir, name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

// SourceKind classifies the first input source for [DetectFormat].
type SourceKind uint8

const (
	// SourceNamedFile inspects the content of a named file source.
	SourceNamedFile SourceKind = 0
	// SourceStream defaults automatic detection to `mbox` without inspecting content (`stdin`).
	SourceStream SourceKind = 1
	// SourceDirectory defaults automatic detection to `mbox` (Maildir).
	SourceDirectory SourceKind = 2
)

// Valid reports whether k is a defined [SourceKind].
func (k SourceKind) Valid() bool {
	return k <= SourceDirectory
}

// DetectFormat automatically selects the patch-mail format from the first
// source without mutating data.
func DetectFormat(ctx context.Context, kind SourceKind, sourceName string, data []byte) (MailFormat, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in DetectFormat is misuse")
	}
	if !kind.Valid() {
		return 0, &InvalidMailOptionsError{
			Operation: "DetectFormat",
			Option:    "SourceKind",
			Reason:    "invalid SourceKind",
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if kind == SourceStream || kind == SourceDirectory {
		return FormatMbox, nil
	}

	// Scan lines removing LF and any immediately preceding CR.
	pos := 0
	nextLine := func() (string, bool) {
		if pos >= len(data) {
			return "", false
		}
		nl := bytes.IndexByte(data[pos:], '\n')
		var raw []byte
		if nl < 0 {
			raw = data[pos:]
			pos = len(data)
		} else {
			raw = data[pos : pos+nl]
			pos += nl + 1
		}
		if len(raw) > 0 && raw[len(raw)-1] == '\r' {
			raw = raw[:len(raw)-1]
		}
		return string(raw), true
	}

	var l1 string
	foundNonEmpty := false
	for {
		ln, ok := nextLine()
		if !ok {
			break
		}
		if ln != "" {
			l1 = ln
			foundNonEmpty = true
			break
		}
	}
	if !foundNonEmpty {
		return 0, &MalformedPatchMailError{
			Source: sourceName,
			Reason: "patch format detection failed: empty input",
		}
	}
	if strings.HasPrefix(l1, "From ") || strings.HasPrefix(l1, "From: ") {
		return FormatMbox, nil
	}
	if strings.HasPrefix(l1, "# This series applies on GIT commit") {
		return FormatStGitSeries, nil
	}
	if l1 == "# HG changeset patch" {
		return FormatHg, nil
	}

	l2, ok2 := nextLine()
	l3, ok3 := nextLine()
	if ok2 && l2 == "" && ok3 &&
		(strings.HasPrefix(l3, "From:") || strings.HasPrefix(l3, "Author:") || strings.HasPrefix(l3, "Date:")) {
		return FormatStGit, nil
	}

	// Rescan from source start: before the first empty line or EOF, every line
	// must begin with SP/HT or match `^[!-9;-~]+:` in C locale.
	pos = 0
	validEmailHeaders := true
	for {
		ln, ok := nextLine()
		if !ok || ln == "" {
			break
		}
		if ln[0] == ' ' || ln[0] == '\t' {
			continue
		}
		if !matchesCLocaleFieldHeader(ln) {
			validEmailHeaders = false
			break
		}
	}
	if validEmailHeaders {
		return FormatMbox, nil
	}

	return 0, &MalformedPatchMailError{
		Source: sourceName,
		Reason: "patch format detection failed",
	}
}

func matchesCLocaleFieldHeader(line string) bool {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := line[i]
		// `[!-9;-~]` -> 33..57 or 59..126
		if !((c >= 33 && c <= 57) || (c >= 59 && c <= 126)) {
			return false
		}
	}
	return true
}

// SplitOptions configures [SplitMbox] and [SplitMaildir].
type SplitOptions struct {
	AllowBare bool
	KeepCR    bool
	Mboxrd    bool
}

// DefaultSplitOptions returns zero-value [SplitOptions] (`AllowBare: false`,
// `KeepCR: false`, `Mboxrd: false`).
func DefaultSplitOptions() SplitOptions {
	return SplitOptions{}
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

var (
	mboxFiveFieldLayouts = []string{
		"Mon Jan 2 15:04:05 2006",
	}
	mboxSixFieldLayouts = []string{
		"Mon Jan 2 15:04:05 MST 2006",
		"Mon Jan 2 15:04:05 -0700 2006",
		"Mon Jan 2 15:04:05 2006 -0700",
		"Mon Jan 2 15:04:05 2006 MST",
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
	}
)

func matchesAnyTimeLayout(s string, layouts []string) bool {
	for _, layout := range layouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

// isMboxEnvelopeLine tests whether raw line bytes form a standard mbox
// `From <sender> <timestamp>` delimiter line (RFC 4155 / Unix mbox).
func isMboxEnvelopeLine(line []byte) bool {
	if !bytes.HasPrefix(line, []byte("From ")) {
		return false
	}
	trimmed := bytes.TrimRight(line, "\r\n")
	fields := strings.Fields(string(trimmed))
	if len(fields) < 7 || fields[0] != "From" {
		return false
	}
	// Standard 5-token ctime timestamp: `Mon Sep 17 00:00:00 2001`
	// (optionally followed by `remote from <host>` in UUCP mbox envelopes).
	if len(fields) == 7 || (len(fields) == 10 && fields[7] == "remote" && fields[8] == "from") {
		if matchesAnyTimeLayout(strings.Join(fields[2:7], " "), mboxFiveFieldLayouts) {
			return true
		}
	}
	// 6-token timestamp with timezone (or RFC 2822 date) plus optional `remote from <host>`.
	if len(fields) == 8 || (len(fields) == 11 && fields[8] == "remote" && fields[9] == "from") {
		if matchesAnyTimeLayout(strings.Join(fields[2:8], " "), mboxSixFieldLayouts) {
			return true
		}
	}
	return false
}

func isQuotedFromLine(line []byte) bool {
	trimmed := bytes.TrimLeft(line, ">")
	return len(trimmed) < len(line) && bytes.HasPrefix(trimmed, []byte("From "))
}

// SplitMbox splits an mbox or `mboxrd` byte stream into individual raw mail
// messages. An empty stream returns `(nil, nil)`.
func SplitMbox(ctx context.Context, r io.Reader, opts SplitOptions) ([][]byte, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in SplitMbox is misuse")
	}
	if r == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "SplitMbox",
			Option:    "Reader",
			Reason:    "nil io.Reader",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}

	// Split into whole `\n`-terminated lines (retaining any incomplete final line).
	var lines [][]byte
	for pos := 0; pos < len(raw); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nl := bytes.IndexByte(raw[pos:], '\n')
		if nl < 0 {
			lines = append(lines, raw[pos:])
			break
		}
		lines = append(lines, raw[pos:pos+nl+1])
		pos += nl + 1
	}

	// Skip leading blank lines before checking the first message separator.
	idx := 0
	for idx < len(lines) {
		ln := lines[idx]
		if len(ln) == 1 && ln[0] == '\n' {
			idx++
			continue
		}
		if len(ln) == 2 && ln[0] == '\r' && ln[1] == '\n' {
			idx++
			continue
		}
		break
	}
	if idx >= len(lines) {
		return nil, nil
	}

	var out [][]byte
	for idx < len(lines) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		first := lines[idx]
		isBare := !isMboxEnvelopeLine(first)
		if isBare && !opts.AllowBare {
			return nil, &MalformedPatchMailError{
				Line:           idx + 1,
				MessageOrdinal: len(out) + 1,
				Offending:      bytes.Clone(first),
				Reason:         "corrupt mailbox: missing From envelope line",
			}
		}

		var msg bytes.Buffer
		for {
			cur := lines[idx]
			if !opts.KeepCR && len(cur) > 1 && cur[len(cur)-1] == '\n' && cur[len(cur)-2] == '\r' {
				cur = append(bytes.Clone(cur[:len(cur)-2]), '\n')
			}
			if opts.Mboxrd && isQuotedFromLine(cur) {
				cur = cur[1:]
			}
			_, _ = msg.Write(cur)
			idx++
			if idx >= len(lines) {
				break
			}
			if !isBare && isMboxEnvelopeLine(lines[idx]) {
				break
			}
		}
		out = append(out, bytes.Clone(msg.Bytes()))
	}
	return out, nil
}

func maildirFilenameCompare(a, b string) int {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		if isASCIIDigit(a[ia]) && isASCIIDigit(b[ib]) {
			ea := ia
			for ea < len(a) && isASCIIDigit(a[ea]) {
				ea++
			}
			eb := ib
			for eb < len(b) && isASCIIDigit(b[eb]) {
				eb++
			}
			sa := strings.TrimLeft(a[ia:ea], "0")
			sb := strings.TrimLeft(b[ib:eb], "0")
			if len(sa) != len(sb) {
				if len(sa) < len(sb) {
					return -1
				}
				return 1
			}
			if cmp := strings.Compare(sa, sb); cmp != 0 {
				return cmp
			}
			ia = ea
			ib = eb
			continue
		}
		if a[ia] != b[ib] {
			if a[ia] < b[ib] {
				return -1
			}
			return 1
		}
		ia++
		ib++
	}
	switch {
	case ia < len(a):
		return 1
	case ib < len(b):
		return -1
	default:
		return strings.Compare(a, b)
	}
}

// SplitMaildir reads all entries in `cur` and `new` of md sorted in Maildir
// order and splits each entry with `AllowBare: true`.
func SplitMaildir(ctx context.Context, md MaildirReader, opts SplitOptions) ([][]byte, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in SplitMaildir is misuse")
	}
	if md == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "SplitMaildir",
			Option:    "Maildir",
			Reason:    "nil MaildirReader",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	type mdRef struct {
		sub  string
		name string
		key  string
	}
	var refs []mdRef
	for _, sub := range []string{"cur", "new"} {
		names, err := md.ListMaildir(ctx, sub)
		if err != nil {
			continue
		}
		for _, n := range names {
			if n == "" || strings.HasPrefix(n, ".") {
				continue
			}
			refs = append(refs, mdRef{sub: sub, name: n, key: sub + "/" + n})
		}
	}
	slices.SortFunc(refs, func(a, b mdRef) int {
		return maildirFilenameCompare(a.key, b.key)
	})

	fileOpts := opts
	fileOpts.AllowBare = true
	var out [][]byte
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := md.ReadMaildirFile(ctx, ref.sub, ref.name)
		if err != nil {
			return nil, err
		}
		parts, err := SplitMbox(ctx, bytes.NewReader(data), fileOpts)
		if err != nil {
			return nil, err
		}
		out = append(out, parts...)
	}
	return out, nil
}

// ConvertedMail holds one foreign patch source converted to RFC 2822 mail bytes
// alongside its original source provenance.
type ConvertedMail struct {
	SourceName string
	Original   []byte
	Mail       []byte
}

func isStGitHeaderBlank(line []byte) bool {
	for _, b := range line {
		if b != ' ' && b != '\t' && b != '\r' {
			return false
		}
	}
	return true
}

// ConvertStGit converts a single Stacked Git patch into an intermediate RFC
// 2822 mail without modifying CR bytes.
func ConvertStGit(ctx context.Context, sourceName string, raw []byte) (ConvertedMail, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ConvertStGit is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ConvertedMail{}, err
	}

	var out bytes.Buffer
	subjectEmitted := false
	pos := 0
	for pos < len(raw) {
		if err := ctx.Err(); err != nil {
			return ConvertedMail{}, err
		}
		nl := bytes.IndexByte(raw[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = raw[pos:]
			pos = len(raw)
		} else {
			line = raw[pos : pos+nl]
			pos += nl + 1
		}

		if isStGitHeaderBlank(line) {
			continue
		}
		if rest, ok := bytes.CutPrefix(line, []byte("Author:")); ok {
			_, _ = out.WriteString("From:")
			_, _ = out.Write(rest)
			_ = out.WriteByte('\n')
			continue
		}
		if bytes.HasPrefix(line, []byte("From")) || bytes.HasPrefix(line, []byte("Date")) {
			_, _ = out.Write(line)
			_ = out.WriteByte('\n')
			continue
		}
		if !subjectEmitted {
			_, _ = out.WriteString("Subject: ")
			_, _ = out.Write(line)
			_ = out.WriteByte('\n')
			subjectEmitted = true
			continue
		}
		// Next remaining line: emit empty line, then that first body line + LF, and copy remainder verbatim!
		_ = out.WriteByte('\n')
		_, _ = out.Write(line)
		_ = out.WriteByte('\n')
		if pos < len(raw) {
			_, _ = out.Write(raw[pos:])
		}
		break
	}

	return ConvertedMail{
		SourceName: sourceName,
		Original:   bytes.Clone(raw),
		Mail:       bytes.Clone(out.Bytes()),
	}, nil
}

// StGitSeriesRequest configures [ConvertStGitSeries].
type StGitSeriesRequest struct {
	SeriesName     string
	SeriesData     []byte
	Reader         SeriesSourceReader
	FallbackStream io.Reader
}

// ConvertStGitSeries expands a single `stgit-series` manifest and converts each
// listed patch as `stgit`.
func ConvertStGitSeries(ctx context.Context, req StGitSeriesRequest) ([]ConvertedMail, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ConvertStGitSeries is misuse")
	}
	if fn, ok := req.Reader.(SeriesSourceReaderFunc); ok && fn == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "ConvertStGitSeries",
			Option:    "Reader",
			Reason:    "nil SeriesSourceReaderFunc",
		}
	}
	if req.Reader == nil && req.FallbackStream == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "ConvertStGitSeries",
			Option:    "Reader",
			Reason:    "SeriesSourceReader is required",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	baseDir := ""
	if sl := strings.LastIndexByte(req.SeriesName, '/'); sl >= 0 {
		baseDir = req.SeriesName[:sl]
	}

	type entryLine struct {
		lineNo int
		name   string
	}
	var entries []entryLine
	lineNo := 0
	for pos := 0; pos < len(req.SeriesData); {
		lineNo++
		nl := bytes.IndexByte(req.SeriesData[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = req.SeriesData[pos:]
			pos = len(req.SeriesData)
		} else {
			line = req.SeriesData[pos : pos+nl]
			pos += nl + 1
		}
		if len(line) > 0 && line[0] == '#' {
			continue
		}
		entries = append(entries, entryLine{lineNo: lineNo, name: string(line)})
	}

	if len(entries) == 0 {
		if req.FallbackStream == nil {
			return nil, nil
		}
		fbBytes, err := io.ReadAll(req.FallbackStream)
		if err != nil {
			return nil, err
		}
		cm, err := ConvertStGit(ctx, req.SeriesName, fbBytes)
		if err != nil {
			return nil, err
		}
		return []ConvertedMail{cm}, nil
	}

	if req.Reader == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "ConvertStGitSeries",
			Option:    "Reader",
			Reason:    "SeriesSourceReader is required for non-empty series manifest",
		}
	}

	out := make([]ConvertedMail, 0, len(entries))
	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var resolved string
		if ent.name == "" {
			resolved = baseDir
		} else if baseDir != "" {
			resolved = baseDir + "/" + ent.name
		} else {
			resolved = ent.name
		}
		srcBytes, err := req.Reader.ReadSeriesSource(ctx, resolved)
		if err != nil {
			return nil, &MalformedPatchMailError{
				Source:    req.SeriesName,
				Line:      ent.lineNo,
				Offending: []byte(ent.name),
				Reason:    fmt.Sprintf("failed reading stgit series entry %q: %v", resolved, err),
				Cause:     err,
			}
		}
		cm, err := ConvertStGit(ctx, resolved, srcBytes)
		if err != nil {
			return nil, err
		}
		out = append(out, cm)
	}
	return out, nil
}

// ConvertHg converts a Mercurial changeset export into an intermediate RFC 2822
// mail.
func ConvertHg(ctx context.Context, sourceName string, raw []byte) (ConvertedMail, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ConvertHg is misuse")
	}
	if err := ctx.Err(); err != nil {
		return ConvertedMail{}, err
	}

	var out bytes.Buffer
	lineNo := 0
	pos := 0
	for pos < len(raw) {
		if err := ctx.Err(); err != nil {
			return ConvertedMail{}, err
		}
		lineNo++
		nl := bytes.IndexByte(raw[pos:], '\n')
		var line []byte
		if nl < 0 {
			line = raw[pos:]
			pos = len(raw)
		} else {
			line = raw[pos : pos+nl]
			pos += nl + 1
		}

		if userRest, ok := bytes.CutPrefix(line, []byte("# User ")); ok {
			_, _ = out.WriteString("From: ")
			_, _ = out.Write(userRest)
			_ = out.WriteByte('\n')
			continue
		}
		if dateRest, ok := bytes.CutPrefix(line, []byte("# Date ")); ok {
			rfcDate, dErr := formatHgDate(sourceName, lineNo, dateRest)
			if dErr != nil {
				return ConvertedMail{}, dErr
			}
			_, _ = out.WriteString("Date: ")
			_, _ = out.WriteString(rfcDate)
			_ = out.WriteByte('\n')
			continue
		}
		if bytes.HasPrefix(line, []byte("# ")) {
			continue
		}

		_ = out.WriteByte('\n')
		_, _ = out.Write(line)
		_ = out.WriteByte('\n')
		if pos < len(raw) {
			_, _ = out.Write(raw[pos:])
		}
		break
	}

	return ConvertedMail{
		SourceName: sourceName,
		Original:   bytes.Clone(raw),
		Mail:       bytes.Clone(out.Bytes()),
	}, nil
}

// formatHgDate parses `<unsigned-epoch> <signed-seconds-west>` in base-10
// integer syntax and renders an RFC 2822 date.
func formatHgDate(sourceName string, lineNo int, raw []byte) (string, error) {
	fail := func(reason string) (string, error) {
		return "", &MalformedPatchMailError{
			Source:    sourceName,
			Line:      lineNo,
			Offending: bytes.Clone(raw),
			Reason:    reason,
		}
	}

	s := strings.TrimLeft(string(raw), " \t\n\r\v\f")
	sp := strings.IndexByte(s, ' ')
	if sp <= 0 {
		return fail("expected literal space after hg timestamp")
	}
	tsField := s[:sp]
	if strings.HasPrefix(tsField, "-") {
		return fail("invalid hg date timestamp")
	}
	tsField = strings.TrimPrefix(tsField, "+")
	if tsField == "" {
		return fail("invalid hg date timestamp")
	}
	ts, err := strconv.ParseUint(tsField, 10, 64)
	if err != nil || ts > math.MaxInt64 {
		return fail("invalid or overflowing hg date timestamp")
	}

	offField := strings.TrimLeft(s[sp+1:], " \t\n\r\v\f")
	if offField == "" {
		return fail("missing hg timezone offset")
	}
	westSec, err := strconv.ParseInt(offField, 10, 64)
	if err != nil {
		return fail("invalid or overflowing hg timezone offset")
	}

	// Magnitude `floor(abs(offset)/3600)*100 + floor((abs(offset)%3600)/60)` with
	// opposite sign for positive west offset; subminute seconds are truncated.
	var magSec uint64
	if westSec == math.MinInt64 {
		magSec = uint64(math.MaxInt64) + 1
	} else if westSec < 0 {
		magSec = uint64(-westSec)
	} else {
		magSec = uint64(westSec)
	}
	hh := magSec / 3600
	mm := (magSec % 3600) / 60
	// Reject astronomical offsets that cannot be represented in RFC 2822 +/-HHMM
	// or would overflow signed timestamp arithmetic.
	const maxOffsetHours = 99
	if hh > maxOffsetHours {
		return fail("overflowing hg timezone offset")
	}
	tzHHMM := int64(hh*100 + mm)
	if westSec > 0 {
		tzHHMM = -tzHHMM
	}

	eastSec := ((tzHHMM/100)*60 + (tzHHMM % 100)) * 60
	tsSigned := int64(ts)
	// Bound local wall-clock seconds to RFC 2822 4-digit Gregorian years
	// (0001..9999) so time.Unix internal arithmetic never wraps signed int64.
	const (
		minHgLocalUnixSec int64 = -62_135_596_800 // 0001-01-01T00:00:00Z
		maxHgLocalUnixSec int64 = 253_402_300_799 // 9999-12-31T23:59:59Z
	)
	if tsSigned > maxHgLocalUnixSec-eastSec || tsSigned < minHgLocalUnixSec-eastSec {
		return fail("overflowing hg date timestamp")
	}
	localUTC := time.Unix(tsSigned+eastSec, 0).UTC()
	return formatRFC2822Time(localUTC, tzHHMM), nil
}

func formatRFC2822Time(localUTC time.Time, tzHHMM int64) string {
	sign := '+'
	mag := tzHHMM
	if mag < 0 {
		sign = '-'
		mag = -mag
	}
	return fmt.Sprintf("%s %c%04d", localUTC.Format("Mon, 2 Jan 2006 15:04:05"), sign, mag)
}

func formatRecordedTimeRFC2822(rt object.RecordedTime) string {
	offMin := int64(rt.OffsetMinutes)
	sign := int64(1)
	absMin := offMin
	if absMin < 0 {
		sign = -1
		absMin = -absMin
	}
	tzHHMM := sign * ((absMin/60)*100 + (absMin % 60))
	localUTC := time.Unix(rt.Seconds+offMin*60, 0).UTC()
	return formatRFC2822Time(localUTC, tzHHMM)
}
