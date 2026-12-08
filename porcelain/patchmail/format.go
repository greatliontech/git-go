package patchmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	objnotes "github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/worktree"
)

// NumberedMode selects subject numbering in [FormatPatch].
type NumberedMode uint8

const (
	// NumberedUnnumbered (`-N`) omits `[PATCH n/m]` numbering even for multi-patch series.
	NumberedUnnumbered NumberedMode = 0
	// NumberedAuto numbers subjects only when a series contains more than one patch (`DefaultFormatPatchOptions`).
	NumberedAuto NumberedMode = 1
	// NumberedAlways (`-n`) numbers subjects even for a single patch (`[PATCH 1/1]`).
	NumberedAlways NumberedMode = 2
)

// Valid reports whether m is a defined [NumberedMode].
func (m NumberedMode) Valid() bool {
	return m <= NumberedAlways
}

// ThreadMode selects `In-Reply-To` and `References` threading in [FormatPatch].
type ThreadMode uint8

const (
	// ThreadNone disables threading headers (the plain zero value).
	ThreadNone ThreadMode = 0
	// ThreadShallow makes patches 2..N reply to the root `InReplyTo` (or patch 1).
	ThreadShallow ThreadMode = 1
	// ThreadDeep makes each patch reply to the immediately preceding patch.
	ThreadDeep ThreadMode = 2
)

// Valid reports whether m is a defined [ThreadMode].
func (m ThreadMode) Valid() bool {
	return m <= ThreadDeep
}

// MIMEMode selects inline vs `multipart/mixed` rendering in [FormatPatch].
type MIMEMode uint8

const (
	// MIMENone emits standard single-part inline patch mail (the plain zero value).
	MIMENone MIMEMode = 0
	// MIMEAttach (`--attach`) emits `multipart/mixed` with `Content-Disposition: attachment`.
	MIMEAttach MIMEMode = 1
	// MIMEInline (`--inline`) emits `multipart/mixed` with `Content-Disposition: inline`.
	MIMEInline MIMEMode = 2
)

// Valid reports whether m is a defined [MIMEMode].
func (m MIMEMode) Valid() bool {
	return m <= MIMEInline
}

// RevisionRange specifies a commit walk selection for [FormatPatch].
type RevisionRange struct {
	Positive []object.Commit
	Negative []object.Commit
	Options  revision.WalkOptions
}

// NoteSource binds an opened [objnotes.Tree] with its reference name for
// rendering commit notes in [FormatPatch].
type NoteSource struct {
	Ref  reference.Name
	Tree *objnotes.Tree
}

// BaseInfo holds resolved `base-commit` and `prerequisite-patch-id` trailer
// inputs for the first generated mail.
type BaseInfo struct {
	BaseCommit           object.ID
	PrerequisitePatchIDs []object.ID
}

// ResolveAutoBase resolves a `base-commit` and ordered `prerequisite-patch-id`
// values from an explicit upstream commit and the selected series commits.
func ResolveAutoBase(
	ctx context.Context,
	upstream object.Commit,
	series []object.Commit,
) (BaseInfo, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in ResolveAutoBase is misuse")
	}
	if upstream == nil {
		return BaseInfo{}, &InvalidMailOptionsError{
			Operation: "ResolveAutoBase",
			Option:    "Upstream",
			Reason:    "nil upstream commit",
		}
	}
	if err := ctx.Err(); err != nil {
		return BaseInfo{}, err
	}
	if len(series) == 0 {
		return BaseInfo{BaseCommit: upstream.ID()}, nil
	}

	// Find merge base between upstream and the tip of series (`series[len(series)-1]`):
	tip := series[len(series)-1]
	mbRes, err := revision.MergeBases(ctx, upstream, tip)
	if err != nil {
		return BaseInfo{}, err
	}
	if len(mbRes.Bases) != 1 {
		return BaseInfo{}, &InvalidMailOptionsError{
			Operation: "ResolveAutoBase",
			Option:    "Upstream",
			Reason:    fmt.Sprintf("cannot determine unique base commit (found %d merge bases)", len(mbRes.Bases)),
		}
	}
	baseCommit := mbRes.Bases[0]

	seriesSet := make(map[object.ID]bool, len(series))
	for _, c := range series {
		if c != nil {
			seriesSet[c.ID()] = true
		}
	}

	// Prerequisite commits are non-merge commits in `base..tip` NOT in `series`,
	// emitted oldest-to-newest:
	entries, _, err := revision.Collect(ctx, revision.WalkDefinition{
		Starts:   []object.Commit{tip},
		Excludes: []object.Commit{baseCommit},
		Options:  revision.DefaultWalkOptions(),
	})
	if err != nil {
		return BaseInfo{}, err
	}
	slices.Reverse(entries)

	var prereqIDs []object.ID
	for _, e := range entries {
		if seriesSet[e.Commit.ID()] {
			continue
		}
		pid, defined, pErr := patch.ComputeCommitPatchID(ctx, e.Commit, nil)
		if pErr != nil {
			return BaseInfo{}, pErr
		}
		if defined && !pid.IsNull() {
			prereqIDs = append(prereqIDs, pid)
		}
	}
	return BaseInfo{
		BaseCommit:           baseCommit.ID(),
		PrerequisitePatchIDs: prereqIDs,
	}, nil
}

// FormatPatchOptions configures [FormatPatch] using plain scalar and
// narrow-interface fields whose zero values mean literal off/`false`/`0`.
type FormatPatchOptions struct {
	ZeroCommit         bool
	Mboxrd             bool
	EmitEmpty          bool
	IgnoreIfInUpstream bool
	UpstreamCommits    []object.Commit
	PreserveSubject    bool
	Numbered           NumberedMode
	NumberedFiles      bool
	StartNumber        int
	SubjectPrefix      string
	OmitSubjectPrefix  bool
	RFC                bool
	RFCAfterPrefix     bool
	Reroll             string
	Suffix             string
	FilenameMaxLength  int
	EncodeEmailHeaders bool
	OutputEncoding     string
	From               *merge.Actor
	ForceInBodyFrom    bool
	To                 []string
	Cc                 []string
	ExtraHeaders       []string
	SignOff            bool
	SignOffCommitter   *merge.Actor
	Signature          string
	Thread             ThreadMode
	InReplyTo          string
	MessageIDs         []string
	MIME               MIMEMode
	MIMEBoundary       string
	Base               BaseInfo
	Notes              []NoteSource
	PathSelector       diff.Selector
	Detection          diff.GitDetectionOptions
	PatchBuild         patch.BuildOptions
}

// DefaultFormatPatchOptions returns standard `format-patch` defaults
// (`SubjectPrefix: "PATCH"`, `Numbered: NumberedAuto`, `StartNumber: 1`,
// `Suffix: ".patch"`, `FilenameMaxLength: 64`, `EncodeEmailHeaders: true`,
// `OutputEncoding: "UTF-8"`, rename detection `-M`, and binary payloads
// enabled).
func DefaultFormatPatchOptions() FormatPatchOptions {
	det := diff.DefaultGitDetectionOptions()
	det.Mode = diff.DetectRenames
	pb := patch.DefaultBuildOptions()
	pb.Render.BinaryPayload = true
	return FormatPatchOptions{
		Numbered:           NumberedAuto,
		StartNumber:        1,
		SubjectPrefix:      "PATCH",
		Suffix:             ".patch",
		FilenameMaxLength:  64,
		EncodeEmailHeaders: true,
		OutputEncoding:     "UTF-8",
		Detection:          det,
		PatchBuild:         pb,
	}
}

// FormatPatchRequest supplies the input commits or revision range and
// [FormatPatchOptions] to [FormatPatch].
type FormatPatchRequest struct {
	Commits []object.Commit
	Range   opt.Val[RevisionRange]
	Options FormatPatchOptions
}

// GeneratedMail holds one generated patch mail alongside its suggested output
// filename and header metadata.
type GeneratedMail struct {
	Ordinal   int
	Number    int
	CommitID  object.ID
	Filename  string
	MessageID string
	Subject   string
	Bytes     []byte
}

// FormatPatchResult holds the ordered [GeneratedMail] items and combined mbox
// stream produced by [FormatPatch].
type FormatPatchResult struct {
	Mails      []GeneratedMail
	MboxStream []byte
}

func validateFormatPatchRequest(objs object.Reader, req FormatPatchRequest) error {
	if objs == nil {
		return &InvalidMailOptionsError{
			Operation: "FormatPatch",
			Option:    "Objects",
			Reason:    "nil object.Reader",
		}
	}
	if len(req.Commits) > 0 && req.Range.IsSet() {
		return &InvalidMailOptionsError{
			Operation: "FormatPatch",
			Option:    "Commits/Range",
			Reason:    "cannot specify both Commits and Range",
		}
	}
	opts := req.Options
	if !opts.Numbered.Valid() {
		return &InvalidMailOptionsError{Operation: "FormatPatch", Option: "Numbered", Reason: "invalid NumberedMode"}
	}
	if !opts.Thread.Valid() {
		return &InvalidMailOptionsError{Operation: "FormatPatch", Option: "Thread", Reason: "invalid ThreadMode"}
	}
	if !opts.MIME.Valid() {
		return &InvalidMailOptionsError{Operation: "FormatPatch", Option: "MIME", Reason: "invalid MIMEMode"}
	}
	if opts.StartNumber < 0 {
		return &InvalidMailOptionsError{Operation: "FormatPatch", Option: "StartNumber", Reason: "StartNumber must not be negative"}
	}
	if opts.FilenameMaxLength < 0 {
		return &InvalidMailOptionsError{Operation: "FormatPatch", Option: "FilenameMaxLength", Reason: "FilenameMaxLength must not be negative"}
	}
	if opts.SignOff && (opts.SignOffCommitter == nil || opts.SignOffCommitter.Name == "" || opts.SignOffCommitter.Email == "") {
		return &InvalidMailOptionsError{
			Operation: "FormatPatch",
			Option:    "SignOffCommitter",
			Reason:    "SignOff requires an explicit SignOffCommitter with Name and Email",
		}
	}
	if opts.MIME != MIMENone && opts.MIMEBoundary == "" {
		return &InvalidMailOptionsError{
			Operation: "FormatPatch",
			Option:    "MIMEBoundary",
			Reason:    "MIMEAttach and MIMEInline require an explicit MIMEBoundary",
		}
	}
	if opts.Base.BaseCommit.IsSet() {
		if !opts.Base.BaseCommit.Format().Valid() || opts.Base.BaseCommit.IsNull() {
			return &InvalidMailOptionsError{
				Operation: "FormatPatch",
				Option:    "Base.BaseCommit",
				Reason:    "BaseCommit must be a valid non-null object ID",
			}
		}
		var expectedFmt object.Format
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			expectedFmt = f.Format()
		} else if len(req.Commits) > 0 && req.Commits[0] != nil {
			expectedFmt = req.Commits[0].Format()
		} else if rng, ok := req.Range.Get(); ok && len(rng.Positive) > 0 && rng.Positive[0] != nil {
			expectedFmt = rng.Positive[0].Format()
		}
		if expectedFmt.Valid() && opts.Base.BaseCommit.Format() != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   opts.Base.BaseCommit.Format(),
				ID:       opts.Base.BaseCommit,
			}
		}
	} else if len(opts.Base.PrerequisitePatchIDs) > 0 {
		return &InvalidMailOptionsError{
			Operation: "FormatPatch",
			Option:    "Base.BaseCommit",
			Reason:    "PrerequisitePatchIDs requires a non-zero BaseCommit",
		}
	}
	return nil
}

// FormatPatch generates ordered RFC 2822 / RFC 2047 patch mails without
// mutating repository or worktree state.
func FormatPatch(ctx context.Context, objs object.Reader, req FormatPatchRequest) (FormatPatchResult, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in FormatPatch is misuse")
	}
	if err := validateFormatPatchRequest(objs, req); err != nil {
		return FormatPatchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return FormatPatchResult{}, err
	}

	var fmtUse object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
		fmtUse = f.Format()
	}

	// 1. Collect candidate commits in oldest-to-newest format-patch order.
	var candidates []object.Commit
	if rng, ok := req.Range.Get(); ok {
		walkOpts := rng.Options
		entries, _, wErr := revision.Collect(ctx, revision.WalkDefinition{
			Starts:   rng.Positive,
			Excludes: rng.Negative,
			Options:  walkOpts,
		})
		if wErr != nil {
			return FormatPatchResult{}, wErr
		}
		slices.Reverse(entries)
		for _, e := range entries {
			candidates = append(candidates, object.BindReader(e.Commit, objs).(object.Commit))
		}
	} else {
		for _, c := range req.Commits {
			if c == nil {
				return FormatPatchResult{}, &InvalidMailOptionsError{
					Operation: "FormatPatch",
					Option:    "Commits",
					Reason:    "nil commit in Commits",
				}
			}
			candidates = append(candidates, object.BindReader(c, objs).(object.Commit))
		}
	}

	if len(candidates) == 0 {
		return FormatPatchResult{}, nil
	}
	if !fmtUse.Valid() {
		fmtUse = candidates[0].Format()
	}

	opts := req.Options
	if opts.Base.BaseCommit.IsSet() && fmtUse.Valid() && opts.Base.BaseCommit.Format() != fmtUse {
		return FormatPatchResult{}, &object.FormatMismatchError{
			Expected: fmtUse,
			Actual:   opts.Base.BaseCommit.Format(),
			ID:       opts.Base.BaseCommit,
		}
	}
	// Build upstream patch-ID set when `IgnoreIfInUpstream` is requested.
	var upstreamPatchIDs map[object.ID]bool
	if opts.IgnoreIfInUpstream && len(opts.UpstreamCommits) > 0 {
		upstreamPatchIDs = make(map[object.ID]bool)
		var neg []object.Commit
		if rng, ok := req.Range.Get(); ok {
			neg = rng.Positive
		}
		uEntries, _, uErr := revision.Collect(ctx, revision.WalkDefinition{
			Starts:   opts.UpstreamCommits,
			Excludes: neg,
			Options:  revision.DefaultWalkOptions(),
		})
		if uErr != nil {
			return FormatPatchResult{}, uErr
		}
		for _, ue := range uEntries {
			pid, defined, pErr := patch.ComputeCommitPatchID(ctx, ue.Commit, opts.PathSelector)
			if pErr != nil {
				return FormatPatchResult{}, pErr
			}
			if defined && !pid.IsNull() {
				upstreamPatchIDs[pid] = true
			}
		}
	}

	pbOpts := opts.PatchBuild
	if pbOpts.Source == nil {
		pbOpts.Source = diff.ReaderContentSource(objs)
	}
	if !pbOpts.Render.Format.Valid() {
		pbOpts.Render.Format = fmtUse
	}
	if pbOpts.Render.Abbreviator == nil && !pbOpts.Render.FullIndex {
		pr, _ := object.UnwrapAs[object.PrefixResolver](objs)
		minLen := pbOpts.Render.AbbrevLen
		if minLen == 0 {
			minLen = -1
		}
		pbOpts.Render.Abbreviator = object.UniqueIDAbbreviator(pr, minLen, 0, fmtUse)
	}
	detPolicy := diff.GitDetectionPolicy(opts.Detection)

	type preparedItem struct {
		commit     object.Commit
		patchBytes []byte
		hasDiff    bool
	}
	var selected []preparedItem
	for _, cm := range candidates {
		if err := ctx.Err(); err != nil {
			return FormatPatchResult{}, err
		}
		parents, pErr := cm.Parents(ctx)
		if pErr != nil {
			return FormatPatchResult{}, object.AttachSourceErrorID(cm.ID(), pErr)
		}
		// Skip merge commits (>1 parent).
		if len(parents) > 1 {
			continue
		}
		if len(upstreamPatchIDs) > 0 {
			pid, defined, pidErr := patch.ComputeCommitPatchID(ctx, cm, opts.PathSelector)
			if pidErr != nil {
				return FormatPatchResult{}, pidErr
			}
			if defined && !pid.IsNull() && upstreamPatchIDs[pid] {
				continue
			}
		}

		var parentTree object.Tree
		if len(parents) == 1 {
			pt, tErr := parents[0].Tree(ctx)
			if tErr != nil {
				return FormatPatchResult{}, object.AttachSourceErrorID(parents[0].ID(), tErr)
			}
			parentTree = object.BindReader(pt, objs).(object.Tree)
		}
		cmTree, tErr := cm.Tree(ctx)
		if tErr != nil {
			return FormatPatchResult{}, object.AttachSourceErrorID(cm.ID(), tErr)
		}
		cmTree = object.BindReader(cmTree, objs).(object.Tree)

		var rawDiffs []diff.TreeDifference
		for d, dErr := range diff.WalkTrees(ctx, parentTree, cmTree, diff.TreeWalkOptions{
			Shape:    diff.ShapeFilesOnly,
			Selector: opts.PathSelector,
		}) {
			if dErr != nil {
				return FormatPatchResult{}, dErr
			}
			rawDiffs = append(rawDiffs, d)
		}
		if opts.Detection.Mode != diff.DetectNone && len(rawDiffs) > 0 {
			rep, rErr := detPolicy.Detect(ctx, diff.PolicyRequest{
				Differences: rawDiffs,
				Content:     diff.EntryContentSource(),
			})
			if rErr != nil {
				return FormatPatchResult{}, rErr
			}
			rawDiffs = rep.Differences
		}

		builtPatch, bErr := patch.Build(ctx, rawDiffs, pbOpts)
		if bErr != nil {
			return FormatPatchResult{}, bErr
		}
		patchBytes, fErr := patch.Format(ctx, builtPatch, pbOpts.Render)
		if fErr != nil {
			return FormatPatchResult{}, fErr
		}
		hasDiff := len(builtPatch.Files) > 0 && len(patchBytes) > 0
		if !hasDiff && !opts.EmitEmpty {
			continue
		}
		selected = append(selected, preparedItem{
			commit:     cm,
			patchBytes: patchBytes,
			hasDiff:    hasDiff,
		})
	}

	if len(selected) == 0 {
		return FormatPatchResult{}, nil
	}

	if opts.Thread != ThreadNone {
		if len(opts.MessageIDs) > 0 && len(opts.MessageIDs) < len(selected) {
			return FormatPatchResult{}, &InvalidMailOptionsError{
				Operation: "FormatPatch",
				Option:    "MessageIDs",
				Reason:    fmt.Sprintf("MessageIDs has %d entries for %d selected mails", len(opts.MessageIDs), len(selected)),
			}
		}
	}

	headerEnc := opts.OutputEncoding
	if headerEnc == "" {
		headerEnc = "UTF-8"
	}
	startNum := opts.StartNumber
	total := len(selected)
	numberedTotal := total
	if startNum >= 1 {
		numberedTotal = total + startNum - 1
	}
	doNumberSubject := !opts.PreserveSubject &&
		(opts.Numbered == NumberedAlways || (opts.Numbered == NumberedAuto && total > 1))

	var refChain []string
	if cleanIRT := cleanAngleMsgID(opts.InReplyTo); cleanIRT != "" {
		refChain = append(refChain, cleanIRT)
	}

	mails := make([]GeneratedMail, 0, total)
	var mboxBuf bytes.Buffer

	for idx, item := range selected {
		if err := ctx.Err(); err != nil {
			return FormatPatchResult{}, err
		}
		patchNo := startNum + idx
		cm := item.commit

		author, err := cm.Author(ctx)
		if err != nil {
			return FormatPatchResult{}, object.AttachSourceErrorID(cm.ID(), err)
		}
		msgContent, err := cm.Message(ctx)
		if err != nil {
			return FormatPatchResult{}, object.AttachSourceErrorID(cm.ID(), err)
		}
		msgRC, err := msgContent.Open(ctx)
		if err != nil {
			return FormatPatchResult{}, object.AttachSourceErrorID(cm.ID(), err)
		}
		rawMsgBytes, rErr := io.ReadAll(msgRC)
		_ = msgRC.Close()
		if rErr != nil {
			return FormatPatchResult{}, object.AttachSourceErrorID(cm.ID(), rErr)
		}

		fullMsg := string(rawMsgBytes)
		if opts.SignOff {
			fullMsg = string(merge.AppendSignoff([]byte(fullMsg), object.Identity{
				Name:  opts.SignOffCommitter.Name,
				Email: opts.SignOffCommitter.Email,
			}, "#"))
		}

		filename := buildFormatPatchFilename(fullMsg, patchNo, opts)

		// Compute `Message-ID`, `In-Reply-To`, and `References` threading headers.
		var curMsgID string
		if idx < len(opts.MessageIDs) {
			curMsgID = cleanAngleMsgID(opts.MessageIDs[idx])
		}
		var inReplyTo string
		var refsForThis []string
		if opts.Thread != ThreadNone || cleanAngleMsgID(opts.InReplyTo) != "" {
			if len(refChain) > 0 {
				inReplyTo = refChain[len(refChain)-1]
				refsForThis = slices.Clone(refChain)
			}
			if curMsgID != "" {
				if opts.Thread == ThreadDeep {
					refChain = append(refChain, curMsgID)
				} else if opts.Thread == ThreadShallow && len(refChain) == 0 {
					refChain = append(refChain, curMsgID)
				}
			}
		}

		var mailBuf bytes.Buffer
		envID := cm.ID().String()
		if opts.ZeroCommit {
			nullID, _ := fmtUse.NullID()
			envID = nullID.String()
		}
		_, _ = fmt.Fprintf(&mailBuf, "From %s Mon Sep 17 00:00:00 2001\n", envID)

		if curMsgID != "" {
			_, _ = fmt.Fprintf(&mailBuf, "Message-ID: <%s>\n", curMsgID)
		}
		if inReplyTo != "" {
			_, _ = fmt.Fprintf(&mailBuf, "In-Reply-To: <%s>\n", inReplyTo)
		}
		if len(refsForThis) > 0 {
			for rIdx, refID := range refsForThis {
				if rIdx == 0 {
					_, _ = fmt.Fprintf(&mailBuf, "References: <%s>\n", refID)
				} else {
					_, _ = fmt.Fprintf(&mailBuf, "\t<%s>\n", refID)
				}
			}
		}

		// Author `From:` & `Date:` + optional in-body `From:`.
		hdrName := author.Name
		hdrEmail := author.Email
		var inBodyFrom string
		if opts.From != nil && (opts.From.Name != "" || opts.From.Email != "") {
			useInBody := opts.ForceInBodyFrom || opts.From.Name != author.Name || opts.From.Email != author.Email
			if useInBody {
				inBodyFrom = fmt.Sprintf("From: %s <%s>\n", author.Name, author.Email)
				hdrName = opts.From.Name
				hdrEmail = opts.From.Email
			}
		} else if opts.ForceInBodyFrom {
			inBodyFrom = fmt.Sprintf("From: %s <%s>\n", author.Name, author.Email)
		}
		writeEmailFromHeader(&mailBuf, hdrName, hdrEmail, headerEnc, opts.EncodeEmailHeaders)
		_, _ = fmt.Fprintf(&mailBuf, "Date: %s\n", formatRecordedTimeRFC2822(author.When))

		// Subject & body split.
		trimmedMsg := skipLeadingBlankLines(fullMsg)
		var titleBuf bytes.Buffer
		sep := " "
		if opts.PreserveSubject {
			sep = "\n"
		}
		restBody := extractFormattedSubject(&titleBuf, trimmedMsg, sep)
		subjectHeaderPrefix := buildEmailSubjectPrefix(patchNo, numberedTotal, doNumberSubject, opts)

		var subjLineBuf bytes.Buffer
		subjLineBuf.WriteString(subjectHeaderPrefix)
		for lineIdx, line := range strings.Split(titleBuf.String(), "\n") {
			if lineIdx > 0 {
				subjLineBuf.WriteString("\n ")
			}
			if opts.EncodeEmailHeaders && needsRFC2047Encoding(line) {
				subjLineBuf.WriteString(encodeRFC2047Text(line, headerEnc))
			} else {
				foldHeaderValue(&subjLineBuf, lastLineLen(subjLineBuf.Bytes()), line, 78)
			}
		}
		subjFullLine := subjLineBuf.String()
		mailBuf.WriteString(subjFullLine)
		mailBuf.WriteByte('\n')

		// Emit 8-bit Content-Transfer-Encoding headers when inline (non-multipart) mail
		// carries non-ASCII body or in-body From bytes.
		need8Bit := false
		if opts.MIME == MIMENone {
			if hasNonASCIIString(fullMsg) || hasNonASCIIString(inBodyFrom) {
				need8Bit = true
			}
		}
		if need8Bit {
			_, _ = fmt.Fprintf(&mailBuf, "MIME-Version: 1.0\nContent-Type: text/plain; charset=%s\nContent-Transfer-Encoding: 8bit\n", headerEnc)
		}

		// Extra headers, To, Cc, and MIME multipart preamble.
		mailBuf.WriteString(buildAfterSubjectHeaders(opts))
		mailBuf.WriteByte('\n')

		if opts.MIME != MIMENone {
			_, _ = fmt.Fprintf(&mailBuf, "This is a multi-part message in MIME format.\n--------------%s\nContent-Type: text/plain; charset=%s; format=fixed\nContent-Transfer-Encoding: 8bit\n\n", opts.MIMEBoundary, headerEnc)
		}

		if inBodyFrom != "" {
			mailBuf.WriteString(inBodyFrom)
			mailBuf.WriteByte('\n')
		}

		beginOfBody := mailBuf.Len()
		writeEmailBodyRemainder(&mailBuf, restBody, opts.Mboxrd)
		trimTrailingASCIIWhitespace(&mailBuf)
		mailBuf.WriteByte('\n')
		if mailBuf.Len() <= beginOfBody {
			mailBuf.WriteByte('\n')
		}

		// Render commit notes commentary.
		notesBlock, nErr := renderCommitNotes(ctx, cm.ID(), opts.Notes)
		if nErr != nil {
			return FormatPatchResult{}, nErr
		}

		// Base commit & prerequisite trailers on patch 1.
		var baseBlock string
		if idx == 0 && opts.Base.BaseCommit.IsSet() {
			var bb strings.Builder
			bb.WriteByte('\n')
			_, _ = fmt.Fprintf(&bb, "base-commit: %s\n", opts.Base.BaseCommit)
			for _, prereq := range opts.Base.PrerequisitePatchIDs {
				_, _ = fmt.Fprintf(&bb, "prerequisite-patch-id: %s\n", prereq)
			}
			baseBlock = bb.String()
		}

		if item.hasDiff {
			mailBuf.WriteString("---\n")
			if notesBlock != "" {
				mailBuf.WriteString(notesBlock)
				mailBuf.WriteByte('\n')
			}

			if opts.MIME != MIMENone {
				mimeName := filename
				if opts.NumberedFiles {
					mimeName = strconv.Itoa(patchNo)
				}
				disp := "attachment"
				if opts.MIME == MIMEInline {
					disp = "inline"
				}
				_, _ = fmt.Fprintf(&mailBuf, "\n--------------%s\nContent-Type: text/x-patch; name=%q\nContent-Transfer-Encoding: 8bit\nContent-Disposition: %s; filename=%q\n\n",
					opts.MIMEBoundary, mimeName, disp, mimeName)
				mailBuf.Write(item.patchBytes)
				if baseBlock != "" {
					mailBuf.WriteString(baseBlock)
				}
				_, _ = fmt.Fprintf(&mailBuf, "\n--------------%s--\n\n\n", opts.MIMEBoundary)
			} else {
				mailBuf.Write(item.patchBytes)
				if baseBlock != "" {
					mailBuf.WriteString(baseBlock)
				}
				if opts.Signature != "" {
					mailBuf.WriteString("-- \n")
					mailBuf.WriteString(opts.Signature)
					if !strings.HasSuffix(opts.Signature, "\n") {
						mailBuf.WriteByte('\n')
					}
					mailBuf.WriteByte('\n')
				}
			}
		} else {
			// Empty-diff commit (`EmitEmpty: true`):
			if notesBlock != "" {
				mailBuf.WriteString("---\n")
				mailBuf.WriteString(notesBlock)
				mailBuf.WriteByte('\n')
			}
			if baseBlock != "" {
				mailBuf.WriteString(baseBlock)
			}
			if opts.MIME == MIMENone && opts.Signature != "" {
				mailBuf.WriteString("-- \n")
				mailBuf.WriteString(opts.Signature)
				if !strings.HasSuffix(opts.Signature, "\n") {
					mailBuf.WriteByte('\n')
				}
				mailBuf.WriteByte('\n')
			}
		}

		msgBytes := bytes.Clone(mailBuf.Bytes())
		if idx > 0 {
			mboxBuf.WriteByte('\n')
		}
		mboxBuf.Write(msgBytes)

		mails = append(mails, GeneratedMail{
			Ordinal:   idx + 1,
			Number:    patchNo,
			CommitID:  cm.ID(),
			Filename:  filename,
			MessageID: curMsgID,
			Subject:   strings.TrimPrefix(subjFullLine, "Subject: "),
			Bytes:     msgBytes,
		})
	}

	return FormatPatchResult{
		Mails:      mails,
		MboxStream: bytes.Clone(mboxBuf.Bytes()),
	}, nil
}

// WriteFiles publishes each generated mail to dst under checkout path safety
// rules, overwriting existing files atomically via
// [worktree.Workspace.WriteFile] and returning published filenames in order.
func WriteFiles(ctx context.Context, dst worktree.Workspace, mails []GeneratedMail) ([]string, error) {
	if ctx == nil {
		panic("patchmail: nil context.Context in WriteFiles is misuse")
	}
	if dst == nil {
		return nil, &InvalidMailOptionsError{
			Operation: "WriteFiles",
			Option:    "Workspace",
			Reason:    "nil worktree.Workspace",
		}
	}
	for i, m := range mails {
		if err := validateOutputFilename(m.Filename); err != nil {
			return nil, &InvalidMailOptionsError{
				Operation: "WriteFiles",
				Option:    fmt.Sprintf("Mails[%d].Filename", i),
				Value:     m.Filename,
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	written := make([]string, 0, len(mails))
	for _, m := range mails {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if err := dst.WriteFile(ctx, m.Filename, bytes.NewReader(m.Bytes), worktree.WriteOptions{CreateParents: true}); err != nil {
			return written, err
		}
		written = append(written, m.Filename)
	}
	return written, nil
}

func validateOutputFilename(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return errors.New("unsafe output mail path")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" || len(seg) > worktree.MaxPathComponentBytes {
			return errors.New("unsafe path component in output mail path")
		}
	}
	return nil
}

// --- RFC 2822 / RFC 2047 Wire Formatting Helpers ---

func cleanAngleMsgID(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	return strings.TrimSpace(s)
}

func hasNonASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func needsRFC2047Encoding(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 0x80 || (ch < 0x20 && ch != '\t') || ch == 0x7f {
			return true
		}
		if i+1 < len(s) && ch == '=' && s[i+1] == '?' {
			return true
		}
	}
	return false
}

func lastLineLen(b []byte) int {
	nl := bytes.LastIndexByte(b, '\n')
	if nl < 0 {
		return len(b)
	}
	return len(b) - nl - 1
}

// encodeRFC2047Text encodes s as RFC 2047 encoded-words using Go's standard
// library mime.QEncoding with LF-only continuation lines.
func encodeRFC2047Text(s, encoding string) string {
	enc := mime.QEncoding.Encode(encoding, s)
	// mime.WordEncoder.Encode leaves pure printable ASCII untouched even when it
	// contains a literal "=?" sequence; force B-encoding of that case so
	// downstream RFC 2047 decoders treat the text literally.
	if enc == s && strings.Contains(s, "=?") {
		return encodeRFC2047Base64Words(s, encoding)
	}
	return foldRFC2047Words(enc)
}

// encodeRFC2047Phrase encodes an RFC 5322 display-name phrase, using Base64
// when the name contains RFC 5322 specials or literal "=?" so encoded-words
// stay strictly valid inside address phrases (RFC 2047 Section 5).
func encodeRFC2047Phrase(name, encoding string) string {
	if needsRFC5322Quoting(name) || strings.Contains(name, "=?") {
		enc := mime.BEncoding.Encode(encoding, name)
		if enc == name {
			return encodeRFC2047Base64Words(name, encoding)
		}
		return foldRFC2047Words(enc)
	}
	return foldRFC2047Words(mime.QEncoding.Encode(encoding, name))
}

func foldRFC2047Words(enc string) string {
	enc = strings.ReplaceAll(enc, "\r\n", "\n")
	return strings.ReplaceAll(enc, "?= =?", "?=\n =?")
}

func encodeRFC2047Base64Words(s, encoding string) string {
	const maxWordLen = 75
	overhead := len("=?") + len(encoding) + len("?B??=")
	maxB64 := maxWordLen - overhead
	maxRaw := (maxB64 / 4) * 3
	if maxRaw < 3 {
		maxRaw = 3
	}
	var out strings.Builder
	for len(s) > 0 {
		if out.Len() > 0 {
			out.WriteString("\n ")
		}
		chunkLen := min(len(s), maxRaw)
		// Avoid splitting a multi-byte UTF-8 rune across encoded-words when valid UTF-8.
		if chunkLen < len(s) && utf8.ValidString(s) {
			for chunkLen > 0 && !utf8.RuneStart(s[chunkLen]) {
				chunkLen--
			}
			if chunkLen == 0 {
				_, chunkLen = utf8.DecodeRuneInString(s)
			}
		}
		chunk := s[:chunkLen]
		s = s[chunkLen:]
		out.WriteString("=?")
		out.WriteString(encoding)
		out.WriteString("?B?")
		out.WriteString(base64.StdEncoding.EncodeToString([]byte(chunk)))
		out.WriteString("?=")
	}
	return out.String()
}

func needsRFC5322Quoting(s string) bool {
	return strings.ContainsAny(s, `()<>[]:;@\,."`)
}

func quoteRFC5322(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func displayCols(s string) int {
	if utf8.ValidString(s) {
		return utf8.RuneCountInString(s)
	}
	return len(s)
}

// foldHeaderValue writes an RFC 2822 header value onto sb with soft folding at
// whitespace boundaries beyond maxWidth columns and single-space indentation on
// continuation lines, preserving intra-line whitespace runs.
func foldHeaderValue(sb *bytes.Buffer, initialCol int, text string, maxWidth int) {
	if text == "" {
		return
	}
	col := initialCol
	lines := strings.Split(text, "\n")
	for lineIdx, line := range lines {
		if lineIdx > 0 {
			sb.WriteString("\n ")
			col = 1
		}
		if maxWidth <= 0 || col+displayCols(line) <= maxWidth {
			sb.WriteString(line)
			col += displayCols(line)
			continue
		}
		emittedOnLine := false
		for pos := 0; pos < len(line); {
			wsStart := pos
			for pos < len(line) && (line[pos] == ' ' || line[pos] == '\t') {
				pos++
			}
			ws := line[wsStart:pos]

			wordStart := pos
			for pos < len(line) && line[pos] != ' ' && line[pos] != '\t' {
				pos++
			}
			word := line[wordStart:pos]

			segCols := displayCols(ws) + displayCols(word)
			if emittedOnLine && len(ws) > 0 && len(word) > 0 && col+segCols > maxWidth {
				sb.WriteByte('\n')
				sb.WriteString(ws)
				sb.WriteString(word)
				col = segCols
			} else {
				sb.WriteString(ws)
				sb.WriteString(word)
				col += segCols
			}
			emittedOnLine = true
		}
	}
}

func writeEmailFromHeader(sb *bytes.Buffer, name, email, encoding string, encodeHeaders bool) {
	sb.WriteString("From: ")
	maxLen := 78
	switch {
	case encodeHeaders && needsRFC2047Encoding(name):
		sb.WriteString(encodeRFC2047Phrase(name, encoding))
		maxLen = 76
	case needsRFC5322Quoting(name):
		foldHeaderValue(sb, len("From: "), quoteRFC5322(name), maxLen)
	default:
		foldHeaderValue(sb, len("From: "), name, maxLen)
	}
	if maxLen < lastLineLen(sb.Bytes())+len(" <")+len(email)+len(">") {
		sb.WriteByte('\n')
	}
	_, _ = fmt.Fprintf(sb, " <%s>\n", email)
}

func buildEmailSubjectPrefix(nr, total int, showNumber bool, opts FormatPatchOptions) string {
	if opts.PreserveSubject {
		return "Subject: "
	}
	var parts []string
	if opts.RFC && !opts.RFCAfterPrefix {
		parts = append(parts, "RFC")
	}
	if !opts.OmitSubjectPrefix && opts.SubjectPrefix != "" {
		parts = append(parts, opts.SubjectPrefix)
	}
	if opts.RFC && opts.RFCAfterPrefix {
		parts = append(parts, "RFC")
	}
	prefix := strings.Join(parts, " ")
	if opts.Reroll != "" {
		if prefix != "" {
			prefix += " v" + opts.Reroll
		} else {
			prefix = "v" + opts.Reroll
		}
	}
	if showNumber {
		digits := len(fmt.Sprintf("%d", total))
		numPart := fmt.Sprintf("%0*d/%d", digits, nr, total)
		if prefix != "" {
			prefix += " " + numPart
		} else {
			prefix = numPart
		}
	}
	if prefix == "" {
		return "Subject: "
	}
	return fmt.Sprintf("Subject: [%s] ", prefix)
}

func skipLeadingBlankLines(msg string) string {
	for msg != "" {
		nl := strings.IndexByte(msg, '\n')
		var line string
		var adv int
		if nl < 0 {
			line = msg
			adv = len(msg)
		} else {
			line = msg[:nl+1]
			adv = nl + 1
		}
		if strings.TrimRight(line, " \t\r\n\v\f") != "" {
			break
		}
		msg = msg[adv:]
	}
	return msg
}

// extractFormattedSubject joins the first paragraph of msg using lineSeparator
// and returns the remaining commit message slice.
func extractFormattedSubject(dst *bytes.Buffer, msg, lineSeparator string) string {
	first := true
	for msg != "" {
		nl := strings.IndexByte(msg, '\n')
		var line string
		var adv int
		if nl < 0 {
			line = msg
			adv = len(msg)
		} else {
			line = msg[:nl]
			adv = nl + 1
		}
		msg = msg[adv:]
		trimmed := strings.TrimRight(line, " \t\r\n\v\f")
		if trimmed == "" {
			break
		}
		if !first {
			dst.WriteString(lineSeparator)
		}
		dst.WriteString(trimmed)
		first = false
	}
	return msg
}

func writeEmailBodyRemainder(sb *bytes.Buffer, msg string, mboxrd bool) {
	first := true
	for msg != "" {
		nl := strings.IndexByte(msg, '\n')
		var line string
		var adv int
		if nl < 0 {
			line = msg
			adv = len(msg)
		} else {
			line = msg[:nl]
			adv = nl + 1
		}
		msg = msg[adv:]
		trimmed := strings.TrimRight(line, " \t\r\n\v\f")
		if trimmed == "" {
			if first {
				continue
			}
			sb.WriteByte('\n')
			continue
		}
		first = false
		if mboxrd && isMboxrdBodyFrom(trimmed) {
			sb.WriteByte('>')
		}
		sb.WriteString(trimmed)
		sb.WriteByte('\n')
	}
}

func isMboxrdBodyFrom(trimmed string) bool {
	if len(trimmed) <= 4 {
		return false
	}
	i := 0
	for i < len(trimmed) && trimmed[i] == '>' {
		i++
	}
	return strings.HasPrefix(trimmed[i:], "From ")
}

func trimTrailingASCIIWhitespace(sb *bytes.Buffer) {
	b := sb.Bytes()
	for len(b) > 0 && isASCIIWhitespace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	sb.Truncate(len(b))
}

func buildAfterSubjectHeaders(opts FormatPatchOptions) string {
	var sb bytes.Buffer
	for _, h := range opts.ExtraHeaders {
		h = strings.TrimRight(h, "\r\n")
		if h == "" {
			continue
		}
		sb.WriteString(h)
		sb.WriteByte('\n')
	}
	if len(opts.To) > 0 {
		sb.WriteString("To: ")
		for i, to := range opts.To {
			if i > 0 {
				sb.WriteString("    ")
			}
			sb.WriteString(to)
			if i+1 < len(opts.To) {
				sb.WriteByte(',')
			}
			sb.WriteByte('\n')
		}
	}
	if len(opts.Cc) > 0 {
		sb.WriteString("Cc: ")
		for i, cc := range opts.Cc {
			if i > 0 {
				sb.WriteString("    ")
			}
			sb.WriteString(cc)
			if i+1 < len(opts.Cc) {
				sb.WriteByte(',')
			}
			sb.WriteByte('\n')
		}
	}
	if opts.MIME != MIMENone {
		_, _ = fmt.Fprintf(&sb, "MIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=\"------------%s\"\n", opts.MIMEBoundary)
	}
	return sb.String()
}

func renderCommitNotes(ctx context.Context, commitID object.ID, sources []NoteSource) (string, error) {
	if len(sources) == 0 {
		return "", nil
	}
	var sb strings.Builder
	for _, src := range sources {
		if src.Tree == nil {
			continue
		}
		blob, ok, err := src.Tree.Get(ctx, commitID)
		if err != nil {
			return "", err
		}
		if !ok || blob == nil {
			continue
		}
		data, err := object.ReadAll(ctx, blob)
		if err != nil {
			return "", err
		}
		text := strings.TrimSuffix(string(data), "\n")
		refStr := src.Ref.String()
		if refStr == "" || refStr == "refs/notes/commits" {
			sb.WriteString("\nNotes:\n")
		} else {
			short := strings.TrimPrefix(refStr, "refs/")
			short = strings.TrimPrefix(short, "notes/")
			_, _ = fmt.Fprintf(&sb, "\nNotes (%s):\n", short)
		}
		if text != "" {
			for _, ln := range strings.Split(text, "\n") {
				sb.WriteString("    ")
				sb.WriteString(ln)
				sb.WriteByte('\n')
			}
		}
	}
	return sb.String(), nil
}

// buildFormatPatchFilename formats a numbered, sanitized patch filename.
func buildFormatPatchFilename(fullMsg string, nr int, opts FormatPatchOptions) string {
	if opts.NumberedFiles {
		return strconv.Itoa(nr)
	}

	// Sanitize first non-blank line before LF (NOT the folded paragraph!).
	trimmed := skipLeadingBlankLines(fullMsg)
	firstLine := trimmed
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	sanitized := sanitizeSubjectForFilename(firstLine)

	var stem strings.Builder
	if opts.Reroll != "" {
		stem.WriteString(sanitizeSubjectForFilename("v" + opts.Reroll))
		stem.WriteByte('-')
	}
	_, _ = fmt.Fprintf(&stem, "%04d-%s", nr, sanitized)

	base := stem.String()
	if opts.FilenameMaxLength > 0 {
		effMax := max(opts.FilenameMaxLength, 5+len(opts.Suffix))
		stemMax := max(0, effMax-(len(opts.Suffix)+1))
		if stemMax < len(base) {
			base = base[:stemMax]
		}
	}
	return base + opts.Suffix
}

func isSanitizedTitleKeepChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_'
}

func sanitizeSubjectForFilename(line string) string {
	var out strings.Builder
	space := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if isSanitizedTitleKeepChar(c) {
			if space && out.Len() > 0 {
				out.WriteByte('-')
			}
			space = false
			if c == '.' && out.Len() > 0 && out.String()[out.Len()-1] == '.' {
				continue
			}
			out.WriteByte(c)
		} else {
			space = true
		}
	}
	return strings.TrimRight(out.String(), ".-")
}
