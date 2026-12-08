package objpolicy

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/check"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
)

type rawCheckTracker struct {
	policy   resolvedCheckPolicy
	findings []CheckFinding
}

func (t *rawCheckTracker) addFinding(cid check.ID, field string, offset uint64) {
	t.addFindingDetail(cid, field, offset, "")
}

func (t *rawCheckTracker) check(cond bool, cid check.ID, field string, offset uint64) {
	if cond {
		t.addFindingDetail(cid, field, offset, "")
	}
}

func (t *rawCheckTracker) addFindingDetail(cid check.ID, field string, offset uint64, detail string) {
	if defSev, effSev := t.policy.effectiveSeverity(cid); effSev != check.SeverityIgnore {
		t.findings = append(t.findings, CheckFinding{
			Check: cid, DefaultSeverity: defSev, EffectiveSeverity: effSev,
			Field: field, Offset: offset, Detail: detail,
		})
	}
}

func (t *rawCheckTracker) buildReport(format object.Format, kind object.Kind, declaredType string) ValidationReport {
	return ValidationReport{
		Format: format, Kind: kind, DeclaredType: declaredType,
		Findings: t.findings,
	}
}

// ParseRawTreeMode parses the octal mode field of a raw Git tree entry without
// canonicalizing leading zeros, returning the raw 16-bit mode and the
// file-type-classified [object.Mode] (`ModeRegular`, `ModeExecutable`,
// `ModeSymlink`, `ModeDir`, `ModeGitlink`, or `object.Mode(mode16)`).
func ParseRawTreeMode(s string) (mode16 uint16, normMode object.Mode, ok bool) {
	if s == "" {
		return 0, 0, false
	}
	var raw uint32
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return 0, 0, false
		}
		raw = (raw << 3) | uint32(s[i]-'0')
	}
	mode16 = uint16(raw)
	switch object.Mode(mode16 & 0o170000) {
	case object.ModeRegular:
		if (mode16 & 0o100) != 0 {
			normMode = object.ModeExecutable
		} else {
			normMode = object.ModeRegular
		}
	case object.ModeSymlink:
		normMode = object.ModeSymlink
	case object.ModeDir:
		normMode = object.ModeDir
	case object.ModeGitlink:
		normMode = object.ModeGitlink
	default:
		normMode = object.Mode(mode16)
	}
	return mode16, normMode, true
}

func checkRawTree(format object.Format, data string, t *rawCheckTracker) {
	rawSize := format.RawSize()
	seenNames := make(map[string]struct{})
	var hasPrev bool
	var prevKey string
	for pos := 0; pos < len(data); {
		rest := data[pos:]
		beforeNUL, afterNUL, hasNUL := strings.Cut(rest, "\x00")
		if !hasNUL || len(afterNUL) < rawSize {
			t.addFinding(CheckBadTree, "tree", uint64(pos))
			return
		}
		modeText, name, hasSpace := strings.Cut(beforeNUL, " ")
		mode16, normMode, modeOK := ParseRawTreeMode(modeText)
		if !hasSpace || !modeOK {
			t.addFinding(CheckBadTree, "tree", uint64(pos))
			return
		}
		entryOffset := uint64(pos)
		t.check(strings.HasPrefix(modeText, "0"), CheckZeroPaddedFilemode, name, entryOffset)
		t.check(!object.Mode(mode16).Valid(), CheckBadFilemode, name, entryOffset)
		t.check(name == "", CheckEmptyName, name, entryOffset)
		t.check(strings.Contains(name, "/"), CheckFullPathname, name, entryOffset)
		t.check(name == ".", CheckHasDot, name, entryOffset)
		t.check(name == "..", CheckHasDotdot, name, entryOffset)
		t.check(IsProtectedDotGitName(name), CheckHasDotgit, name, entryOffset)
		t.check(int64(len(name)) > t.policy.largePathnameLimit, CheckLargePathname, name, entryOffset)
		targetID, _ := object.IDFromRawBytes(format, []byte(afterNUL[:rawSize]))
		t.check(targetID.IsNull(), CheckNullSha1, name, entryOffset)
		if normMode == object.ModeSymlink {
			t.check(IsProtectedGitmodulesName(name), CheckGitmodulesSymlink, name, entryOffset)
			t.check(IsProtectedGitattributesName(name), CheckGitattributesSymlink, name, entryOffset)
			t.check(IsProtectedGitignoreName(name), CheckGitignoreSymlink, name, entryOffset)
			t.check(IsProtectedMailmapName(name), CheckMailmapSymlink, name, entryOffset)
		}
		key := name
		if normMode == object.ModeDir {
			key = name + "/"
		}
		_, dup := seenNames[name]
		t.check(dup, CheckDuplicateEntries, name, entryOffset)
		t.check(hasPrev && prevKey > key, CheckTreeNotSorted, name, entryOffset)
		seenNames[name] = struct{}{}
		hasPrev, prevKey = true, key
		pos += len(rest) - len(afterNUL) + rawSize
	}
}

func isLowercaseHexExact(s string, expectedLen int) bool {
	if len(s) != expectedLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}
	return true
}

func fsckCheckIdentLine(line, field string, lineOffset uint64, t *rawCheckTracker) {
	ltIdx, gtFirst := strings.IndexByte(line, '<'), strings.IndexByte(line, '>')
	t.check(gtFirst >= 0 && (ltIdx < 0 || gtFirst < ltIdx), CheckBadName, field, lineOffset)
	if ltIdx < 0 {
		t.addFinding(CheckMissingEmail, field, lineOffset)
		return
	}
	t.check(ltIdx == 0, CheckMissingNameBeforeEmail, field, lineOffset)
	t.check(ltIdx > 0 && line[ltIdx-1] != ' ', CheckMissingSpaceBeforeEmail, field, lineOffset)
	afterLT := line[ltIdx+1:]
	gtIdx := strings.IndexByte(afterLT, '>')
	if innerLT := strings.IndexByte(afterLT, '<'); gtIdx < 0 || (innerLT >= 0 && innerLT < gtIdx) {
		t.addFinding(CheckBadEmail, field, lineOffset)
		return
	}
	afterGT := afterLT[gtIdx+1:]
	if !strings.HasPrefix(afterGT, " ") {
		t.addFinding(CheckMissingSpaceBeforeDate, field, lineOffset)
		return
	}
	datePart := afterGT[1:]
	t.check(len(datePart) >= 2 && datePart[0] == '0' && datePart[1] >= '0' && datePart[1] <= '9', CheckZeroPaddedDate, field, lineOffset)
	digitEnd := 0
	for digitEnd < len(datePart) && datePart[digitEnd] >= '0' && datePart[digitEnd] <= '9' {
		digitEnd++
	}
	if digitEnd == 0 || digitEnd >= len(datePart) || datePart[digitEnd] != ' ' {
		t.addFinding(CheckBadDate, field, lineOffset)
		return
	}
	val, err := strconv.ParseUint(datePart[:digitEnd], 10, 64)
	t.check(err != nil || val > math.MaxInt64, CheckBadDateOverflow, field, lineOffset)
	zone := datePart[digitEnd+1:]
	badZone := len(zone) != 5 || (zone[0] != '+' && zone[0] != '-')
	for i := 1; !badZone && i < 5; i++ {
		badZone = zone[i] < '0' || zone[i] > '9'
	}
	t.check(badZone, CheckBadTimezone, field, lineOffset)
}

func checkRawHeaderFraming(data, field string, t *rawCheckTracker) (headerRegion string, headerEnd int, hasSeparator bool) {
	if strings.HasPrefix(data, "\n") {
		headerEnd, hasSeparator = 0, true
	} else if idx := strings.Index(data, "\n\n"); idx >= 0 {
		headerEnd, hasSeparator = idx+1, true
	} else {
		headerEnd = len(data)
	}
	headerRegion = data[:headerEnd]
	if nulIdx := strings.IndexByte(headerRegion, 0); nulIdx >= 0 {
		t.addFinding(CheckNulInHeader, field, uint64(nulIdx))
	}
	t.check(!hasSeparator && !strings.HasSuffix(data, "\n"), CheckUnterminatedHeader, field, uint64(len(data)))
	return headerRegion, headerEnd, hasSeparator
}

func scanHeaderContinuations(rest string, pos int, t *rawCheckTracker) {
	for inHeader := false; rest != ""; {
		line, afterLine, hasNL := strings.Cut(rest, "\n")
		if strings.HasPrefix(line, " ") {
			t.check(!inHeader || !hasNL, CheckBadHeaderContinuation, "header", uint64(pos))
		} else {
			_, _, hasSpace := strings.Cut(line, " ")
			inHeader = hasSpace && hasNL
		}
		if !hasNL {
			return
		}
		pos, rest = pos+len(line)+1, afterLine
	}
}

func checkRawCommit(format object.Format, data string, t *rawCheckTracker) {
	headerRegion, headerEnd, hasSeparator := checkRawHeaderFraming(data, "commit", t)
	hexSize, pos, rest := format.HexSize(), 0, headerRegion
	if !strings.HasPrefix(rest, "tree ") {
		t.addFinding(CheckMissingTree, "tree", uint64(pos))
		return
	}
	treeLine, afterTree, hasTreeNL := strings.Cut(rest[5:], "\n")
	if !hasTreeNL || !isLowercaseHexExact(treeLine, hexSize) {
		t.addFinding(CheckBadTreeSha1, "tree", uint64(pos))
		return
	}
	pos, rest = pos+5+len(treeLine)+1, afterTree
	for strings.HasPrefix(rest, "parent ") {
		parentLine, afterParent, hasParentNL := strings.Cut(rest[7:], "\n")
		if !hasParentNL || !isLowercaseHexExact(parentLine, hexSize) {
			t.addFinding(CheckBadParentSha1, "parent", uint64(pos))
			return
		}
		pos, rest = pos+7+len(parentLine)+1, afterParent
	}
	if !strings.HasPrefix(rest, "author ") {
		t.addFinding(CheckMissingAuthor, "author", uint64(pos))
		return
	}
	for authorCount := 1; strings.HasPrefix(rest, "author "); authorCount++ {
		t.check(authorCount > 1, CheckMultipleAuthors, "author", uint64(pos))
		authorLine, afterAuthor, hasAuthorNL := strings.Cut(rest[7:], "\n")
		if !hasAuthorNL {
			return
		}
		fsckCheckIdentLine(authorLine, "author", uint64(pos), t)
		pos, rest = pos+7+len(authorLine)+1, afterAuthor
	}
	if !strings.HasPrefix(rest, "committer ") {
		t.addFinding(CheckMissingCommitter, "committer", uint64(pos))
		return
	}
	committerLine, afterCommitter, hasCommitterNL := strings.Cut(rest[10:], "\n")
	if !hasCommitterNL {
		return
	}
	fsckCheckIdentLine(committerLine, "committer", uint64(pos), t)
	scanHeaderContinuations(afterCommitter, pos+10+len(committerLine)+1, t)
	if hasSeparator {
		if nulIdx := strings.IndexByte(data[headerEnd+1:], 0); nulIdx >= 0 {
			t.addFinding(CheckNulInCommit, "message", uint64(headerEnd+1+nulIdx))
		}
	}
}

func checkRawTag(format object.Format, data string, t *rawCheckTracker) {
	headerRegion, _, _ := checkRawHeaderFraming(data, "tag", t)
	hexSize, pos, rest := format.HexSize(), 0, headerRegion
	if !strings.HasPrefix(rest, "object ") {
		t.addFinding(CheckMissingObject, "object", uint64(pos))
		return
	}
	objLine, afterObj, hasObjNL := strings.Cut(rest[7:], "\n")
	if !hasObjNL || !isLowercaseHexExact(objLine, hexSize) {
		t.addFinding(CheckBadObjectSha1, "object", uint64(pos))
		return
	}
	pos, rest = pos+7+len(objLine)+1, afterObj
	if !strings.HasPrefix(rest, "type ") {
		t.addFinding(CheckMissingTypeEntry, "type", uint64(pos))
		return
	}
	typeLine, afterType, hasTypeNL := strings.Cut(rest[5:], "\n")
	if !hasTypeNL {
		t.addFinding(CheckMissingType, "type", uint64(pos))
		return
	}
	_, typeErr := object.ParseKind(typeLine)
	t.check(typeErr != nil, CheckBadType, "type", uint64(pos))
	pos, rest = pos+5+len(typeLine)+1, afterType
	if !strings.HasPrefix(rest, "tag ") {
		t.addFinding(CheckMissingTagEntry, "tag", uint64(pos))
		return
	}
	tagLine, afterTag, hasTagNL := strings.Cut(rest[4:], "\n")
	if !hasTagNL {
		t.addFinding(CheckMissingTag, "tag", uint64(pos))
		return
	}
	t.check(!IsValidTagRefName(tagLine), CheckBadTagName, "tag", uint64(pos))
	pos, rest = pos+4+len(tagLine)+1, afterTag
	if !strings.HasPrefix(rest, "tagger ") {
		t.addFinding(CheckMissingTaggerEntry, "tagger", uint64(pos))
	} else {
		taggerLine, afterTagger, hasTaggerNL := strings.Cut(rest[7:], "\n")
		if !hasTaggerNL {
			return
		}
		fsckCheckIdentLine(taggerLine, "tagger", uint64(pos), t)
		pos, rest = pos+7+len(taggerLine)+1, afterTagger
	}
	if strings.HasPrefix(rest, "gpgsig ") || strings.HasPrefix(rest, "gpgsig-sha256 ") {
		sigLine, afterSig, hasSigNL := strings.Cut(rest, "\n")
		if !hasSigNL {
			t.addFinding(CheckBadGpgsig, "gpgsig", uint64(pos))
			return
		}
		pos, rest = pos+len(sigLine)+1, afterSig
		for strings.HasPrefix(rest, " ") {
			contLine, afterCont, hasContNL := strings.Cut(rest, "\n")
			if !hasContNL {
				t.addFinding(CheckBadHeaderContinuation, "gpgsig", uint64(pos))
				return
			}
			pos, rest = pos+len(contLine)+1, afterCont
		}
	}
	if rest != "" {
		t.addFinding(CheckExtraHeaderEntry, "header", uint64(pos))
		scanHeaderContinuations(rest, pos, t)
	}
}

func readContentString(ctx context.Context, c object.Content) (string, error) {
	if c == nil {
		return "", nil
	}
	rc, err := c.Open(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	_, readErr := io.Copy(&b, rc)
	return b.String(), errors.Join(readErr, rc.Close())
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("objpolicy: nil context.Context is misuse")
	}
	return ctx.Err()
}

// CheckRawObject performs a read-only examination of declaredType and content under format and opts.
func CheckRawObject(ctx context.Context, format object.Format, declaredType []byte, content object.Content, opts Options) (ValidationReport, error) {
	if ctx == nil {
		panic("objpolicy: nil context.Context is misuse")
	}
	if !format.Valid() {
		return ValidationReport{}, &object.InvalidIDError{Format: format}
	}
	resPolicy, err := resolveCheckPolicy(opts)
	if err != nil {
		return ValidationReport{}, err
	}
	return checkRawObjectWithResolved(ctx, format, declaredType, content, resPolicy)
}

func checkRawObjectWithResolved(ctx context.Context, format object.Format, declaredType []byte, content object.Content, resPolicy resolvedCheckPolicy) (ValidationReport, error) {
	declStr := string(declaredType)
	kind, kindErr := object.ParseKind(declStr)
	if err := checkContext(ctx); err != nil {
		return ValidationReport{Format: format, Kind: kind, DeclaredType: declStr}, err
	}
	data, err := readContentString(ctx, content)
	if err != nil {
		return ValidationReport{Format: format, Kind: kind, DeclaredType: declStr}, err
	}
	tracker := &rawCheckTracker{policy: resPolicy}
	if kindErr != nil {
		tracker.addFinding(CheckUnknownType, declStr, 0)
		return tracker.buildReport(format, object.KindInvalid, declStr), nil
	}
	switch kind {
	case object.KindTree:
		checkRawTree(format, data, tracker)
	case object.KindCommit:
		checkRawCommit(format, data, tracker)
	case object.KindTag:
		checkRawTag(format, data, tracker)
	}
	for _, rule := range resPolicy.registry.CustomRules() {
		cid := rule.ID()
		if !rule.AppliesTo(kind) {
			continue
		}
		if _, effSev := resPolicy.effectiveSeverity(cid); effSev == check.SeverityIgnore {
			continue
		}
		if err := checkContext(ctx); err != nil {
			return tracker.buildReport(format, kind, declStr), err
		}
		findings := rule.Check(ctx, format, kind, []byte(data))
		if err := checkContext(ctx); err != nil {
			return tracker.buildReport(format, kind, declStr), err
		}
		for _, rf := range findings {
			tracker.addFindingDetail(cid, rf.Field, rf.Offset, rf.Detail)
		}
	}
	return tracker.buildReport(format, kind, declStr), nil
}
