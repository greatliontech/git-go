package fsck

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
)

type objectSource struct {
	scope    SourceScope
	altIndex int
	reader   object.Reader
}

type parsedTreeLink struct {
	name string
	mode object.Mode
	id   object.ID
	kind object.Kind
}

type objectRecord struct {
	id             object.ID
	source         SourceScope
	altIndex       int
	sourceResolved bool
	hasKind        bool
	kind           object.Kind
	hasSize        bool
	size           uint64
	identityOK     bool
	rawChecked     bool
	linksParsed    bool
	linksBroken    bool
	links          []object.Link
	treeEntries    []parsedTreeLink
}

func isObjectDataDamage(err error) bool {
	return errors.Is(err, object.ErrCorrupt) ||
		errors.Is(err, object.ErrMalformedObject) ||
		errors.Is(err, object.ErrLengthMismatch) ||
		errors.Is(err, object.ErrLengthOutOfRange) ||
		errors.Is(err, object.ErrSizeOutOfRange) ||
		errors.Is(err, object.ErrInvalidKind) ||
		errors.Is(err, object.ErrCollisionDetected)
}

func isPhysicalDigestCheck(checkName string) bool {
	switch checkName {
	case "loose-identity", "entry-identity":
		return true
	default:
		return false
	}
}

func isPackIndexPhysicalCheck(checkName string) bool {
	switch checkName {
	case "pack-presence",
		"index-format",
		"index-pack-association",
		"reverse-index",
		"mtimes-table",
		"entry-count",
		"entry-offset",
		"entry-offset-order",
		"entry-crc32":
		return true
	default:
		return strings.HasPrefix(checkName, "pack-idx-") ||
			strings.HasPrefix(checkName, "pack-rev-") ||
			strings.HasPrefix(checkName, "pack-mtimes-")
	}
}

func isMissingListedPackErr(err error) (string, bool) {
	var sf *object.StorageFailureError
	if errors.As(err, &sf) && sf != nil && errors.Is(sf.Cause, fs.ErrNotExist) &&
		(sf.Subject == object.PhysicalSubjectPackData || (sf.Subject == object.PhysicalSubjectUnset && strings.HasSuffix(sf.Location, ".pack"))) {
		return sf.Location, true
	}
	return "", false
}

func hasPackSidecarOrIdxSubject(subj object.PhysicalSubjectKind, loc string) bool {
	switch subj {
	case object.PhysicalSubjectPackIndex, object.PhysicalSubjectReverseIndex, object.PhysicalSubjectCruftTimes:
		return true
	case object.PhysicalSubjectUnset:
		return hasPackSidecarOrIdxSuffix(loc)
	default:
		return false
	}
}

func hasPackSidecarOrIdxSuffix(loc string) bool {
	return strings.HasSuffix(loc, ".idx") ||
		strings.HasSuffix(loc, ".rev") ||
		strings.HasSuffix(loc, ".mtimes")
}

type scanDamageKey struct {
	scope    SourceScope
	altIndex int
	stem     string
}

func scanDamageStem(loc string) string {
	for _, ext := range []string{".idx", ".pack", ".rev", ".mtimes"} {
		if before, ok := strings.CutSuffix(loc, ext); ok {
			return before
		}
	}
	return loc
}

func scanDamagePath(err error) string {
	if p, ok := isMissingListedPackErr(err); ok {
		return p
	}
	var ipe *pack.InvalidError
	if errors.As(err, &ipe) && ipe != nil && ipe.Location != "" {
		return ipe.Location
	}
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil && ce.Location != "" {
		return ce.Location
	}
	return ""
}

func isSourcePackScanDamage(err error) bool {
	if _, ok := isMissingListedPackErr(err); ok {
		return true
	}
	var ipe *pack.InvalidError
	if errors.As(err, &ipe) && ipe != nil &&
		(ipe.Location == "" ||
			hasPackSidecarOrIdxSubject(ipe.Subject, ipe.Location) ||
			ipe.Subject == object.PhysicalSubjectPackData ||
			(ipe.Subject == object.PhysicalSubjectUnset && strings.HasSuffix(ipe.Location, ".pack"))) {
		return true
	}
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil && hasPackSidecarOrIdxSubject(ce.Subject, ce.Location) {
		return true
	}
	return false
}

func (st *checkState) isIndeterminateLookupDamage(id object.ID, err error) bool {
	return isSourcePackScanDamage(err) ||
		(st.enumerationDamaged && st.objects[id] == nil && isObjectDataDamage(err))
}

func (st *checkState) markScanDamageRecorded(src objectSource, path string) {
	st.recordedScanDamage[scanDamageKey{
		scope:    src.scope,
		altIndex: src.altIndex,
		stem:     scanDamageStem(path),
	}] = true
}

func (st *checkState) ensureScanDamageRecorded(queriedID object.ID, err error) {
	src := objectSource{scope: SourceLocal}
	var ste sourceTaggedError
	if errors.As(err, &ste) {
		src = ste.src
	}
	key := scanDamageKey{
		scope:    src.scope,
		altIndex: src.altIndex,
		stem:     scanDamageStem(scanDamagePath(err)),
	}
	if st.recordedScanDamage[key] {
		return
	}
	st.emitSourceScanDamage(src, err, queriedID)
}

func (st *checkState) sourceOf(id object.ID) (SourceScope, int) {
	if rec, ok := st.objects[id]; ok && rec.source != "" {
		return rec.source, rec.altIndex
	}
	return SourceLocal, 0
}

func (st *checkState) markSkippedObject(id object.ID) {
	if !id.IsSet() {
		return
	}
	st.skippedUsed[id] = true
	delete(st.checkedSet, id)
}

func (st *checkState) emitRawObjectFindings(
	ctx context.Context,
	src objectSource,
	id object.ID,
	filePath string,
	baseOffset uint64,
	hasBaseOffset bool,
	declaredType []byte,
	payload []byte,
) error {
	if id.IsSet() && st.pol.skipSet[id] {
		st.markSkippedObject(id)
		return nil
	}
	vRep, err := objpolicy.CheckRawObject(
		ctx,
		st.format,
		declaredType,
		object.NewBytesContent(payload),
		st.pol.objOptions,
	)
	if err != nil {
		return err
	}
	for _, cf := range vRep.Findings {
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryNativeCheck,
			Check:             cf.Check,
			DefaultSeverity:   cf.DefaultSeverity,
			EffectiveSeverity: cf.EffectiveSeverity,
			Subject:           SubjectObject,
			Source:            src.scope,
			AlternateIndex:    src.altIndex,
			ObjectID:          id,
			ActualKind:        vRep.Kind,
			DeclaredType:      vRep.DeclaredType,
			EntryName:         cf.Field,
			FilePath:          filePath,
			Offset:            baseOffset + cf.Offset,
			HasOffset:         hasBaseOffset || cf.Offset > 0,
			Detail:            cf.Detail,
		})
	}
	return nil
}

func (st *checkState) recordObjectReadDamage(id object.ID, err error) {
	if id.IsSet() && (st.reportedReadDamage[id] || st.reportedPhysicalCopyDamage[id]) {
		return
	}
	if id.IsSet() {
		st.reportedReadDamage[id] = true
	}
	var ste sourceTaggedError
	if errors.As(err, &ste) && ste.src.scope != "" && id.IsSet() {
		st.ensureObjectRecord(id, ste.src)
	}
	srcScope, altIdx := st.sourceOf(id)
	if ste.src.scope != "" {
		if rec := st.objects[id]; rec == nil || !rec.sourceResolved {
			srcScope = ste.src.scope
			altIdx = ste.src.altIndex
		}
	}
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil && len(ce.DeclaredType) > 0 && st.opts.CheckObjectContent {
		_ = st.emitRawObjectFindings(
			st.activeCtx,
			objectSource{scope: srcScope, altIndex: altIdx},
			id,
			ce.Location,
			0,
			false,
			ce.DeclaredType,
			nil,
		)
	}
	loc := ""
	detail := err.Error()
	if ce != nil {
		loc = ce.Location
		if ce.Detail != "" {
			detail = ce.Detail
		}
	}
	st.report.Findings = append(st.report.Findings, Finding{
		Category:          CategoryCorruptObject,
		DefaultSeverity:   check.SeverityError,
		EffectiveSeverity: check.SeverityError,
		Subject:           SubjectObject,
		Source:            srcScope,
		AlternateIndex:    altIdx,
		ObjectID:          id,
		FilePath:          loc,
		Detail:            detail,
	})
}

func (st *checkState) recordHashMismatch(src objectSource, id object.ID, filePath string, offset uint64, hasOffset bool, expected, observed string) {
	if filePath == "" && id.IsSet() && st.reportedPhysicalCopyDamage[id] {
		return
	}
	key := hashMismatchKey{id: id, path: filePath, offset: offset}
	if st.reportedHashMismatch[key] {
		return
	}
	st.reportedHashMismatch[key] = true
	if id.IsSet() {
		if filePath != "" {
			st.reportedPhysicalCopyDamage[id] = true
		} else {
			st.reportedReadDamage[id] = true
		}
	}
	st.report.Findings = append(st.report.Findings, Finding{
		Category:          CategoryHashMismatch,
		DefaultSeverity:   check.SeverityError,
		EffectiveSeverity: check.SeverityError,
		Subject:           SubjectObject,
		Source:            src.scope,
		AlternateIndex:    src.altIndex,
		ObjectID:          id,
		FilePath:          filePath,
		Offset:            offset,
		HasOffset:         hasOffset,
		Expected:          expected,
		Observed:          observed,
		Detail:            "object digest does not match claimed object ID",
	})
}

func (st *checkState) readVerifiedPayload(ctx context.Context, obj object.Object, size uint64) ([]byte, error) {
	id := obj.ID()
	kind := obj.Kind()
	srcScope, altIdx := st.sourceOf(id)
	src := objectSource{scope: srcScope, altIndex: altIdx}

	rc, err := obj.Open(ctx)
	if err != nil {
		if isObjectDataDamage(err) {
			st.recordObjectReadDamage(id, err)
		}
		return nil, err
	}
	checked := object.NewCheckedContentStream(ctx, id, size, rc)
	defer func() { _ = checked.Close() }()

	hasher, err := object.NewObjectHasher(st.format, kind, size)
	if err != nil {
		if isObjectDataDamage(err) {
			st.recordObjectReadDamage(id, err)
		}
		return nil, err
	}

	var buf bytes.Buffer
	if size <= 16<<20 {
		buf.Grow(int(size))
	}
	var chunk [32 * 1024]byte
	for {
		if cErr := checkContext(ctx); cErr != nil {
			return nil, cErr
		}
		n, rErr := checked.Read(chunk[:])
		if n > 0 {
			_, _ = hasher.Write(chunk[:n])
			_, _ = buf.Write(chunk[:n])
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			if isObjectDataDamage(rErr) {
				st.recordObjectReadDamage(id, rErr)
			}
			return nil, rErr
		}
	}
	if cErr := checked.Close(); cErr != nil {
		if isObjectDataDamage(cErr) {
			st.recordObjectReadDamage(id, cErr)
		}
		return nil, cErr
	}
	computedID, hErr := hasher.SumID()
	if hErr != nil {
		return nil, hErr
	}
	if computedID != id {
		st.recordHashMismatch(src, id, "", 0, false, id.String(), computedID.String())
		return nil, &object.CorruptError{ID: id, Detail: "object digest mismatch"}
	}
	return buf.Bytes(), nil
}

func (st *checkState) streamVerifyDigestOnly(ctx context.Context, obj object.Object, size uint64) error {
	id := obj.ID()
	kind := obj.Kind()
	srcScope, altIdx := st.sourceOf(id)
	src := objectSource{scope: srcScope, altIndex: altIdx}

	rc, err := obj.Open(ctx)
	if err != nil {
		if isObjectDataDamage(err) {
			st.recordObjectReadDamage(id, err)
		}
		return err
	}
	checked := object.NewCheckedContentStream(ctx, id, size, rc)
	defer func() { _ = checked.Close() }()

	hasher, err := object.NewObjectHasher(st.format, kind, size)
	if err != nil {
		if isObjectDataDamage(err) {
			st.recordObjectReadDamage(id, err)
		}
		return err
	}

	var chunk [32 * 1024]byte
	for {
		if cErr := checkContext(ctx); cErr != nil {
			return cErr
		}
		n, rErr := checked.Read(chunk[:])
		if n > 0 {
			_, _ = hasher.Write(chunk[:n])
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			if isObjectDataDamage(rErr) {
				st.recordObjectReadDamage(id, rErr)
			}
			return rErr
		}
	}
	if cErr := checked.Close(); cErr != nil {
		if isObjectDataDamage(cErr) {
			st.recordObjectReadDamage(id, cErr)
		}
		return cErr
	}
	computedID, hErr := hasher.SumID()
	if hErr != nil {
		return hErr
	}
	if computedID != id {
		st.recordHashMismatch(src, id, "", 0, false, id.String(), computedID.String())
		return &object.CorruptError{ID: id, Detail: "object digest mismatch"}
	}
	return nil
}

func (st *checkState) inspectObjectSemantics(src objectSource, id object.ID, kind object.Kind, payload []byte, runRawCheck bool) error {
	rec := st.ensureObjectRecord(id, src)
	rec.hasKind = true
	rec.kind = kind

	if runRawCheck {
		if kind == object.KindTree {
			queueTreeMetadataTargets(st.format, id, payload, &st.report.QueuedMetadata, st.metadataByKey)
		}
		if !rec.rawChecked {
			if err := st.emitRawObjectFindings(st.activeCtx, src, id, "", 0, false, []byte(kind.String()), payload); err != nil {
				return err
			}
			rec.rawChecked = true
		}
	}

	if !rec.linksParsed && !rec.linksBroken {
		links, lErr := object.ReadLinks(st.format, kind, payload)
		if lErr != nil {
			rec.linksBroken = true
			if st.opts.CheckObjectContent || st.opts.CheckConnectivity {
				var mal *object.MalformedObjectError
				var off uint64
				var field string
				if errors.As(lErr, &mal) && mal != nil {
					off = mal.Offset
					field = mal.Field
				}
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryCorruptObject,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectObject,
					Source:            src.scope,
					AlternateIndex:    src.altIndex,
					ObjectID:          id,
					ActualKind:        kind,
					EntryName:         field,
					Offset:            off,
					HasOffset:         off > 0,
					Detail:            lErr.Error(),
				})
			}
		} else {
			rec.linksParsed = true
			rec.links = links
			if kind == object.KindTree && st.opts.NameObjects {
				cur := object.NewTreeCursor(st.format, payload)
				for cur.Next() {
					switch cur.ClassifiedMode() {
					case object.ModeDir:
						rec.treeEntries = append(rec.treeEntries, parsedTreeLink{
							name: cur.Name(),
							mode: object.ModeDir,
							id:   cur.ID(),
							kind: object.KindTree,
						})
					case object.ModeRegular, object.ModeExecutable, object.ModeSymlink:
						rec.treeEntries = append(rec.treeEntries, parsedTreeLink{
							name: cur.Name(),
							mode: cur.ClassifiedMode(),
							id:   cur.ID(),
							kind: object.KindBlob,
						})
					}
				}
			}
			if kind == object.KindCommit && st.opts.ReportRoots {
				hasParent := false
				for _, l := range links {
					if l.ExpectedKind == object.KindCommit {
						hasParent = true
						break
					}
				}
				if !hasParent && !st.seenRootCommits[id] {
					st.seenRootCommits[id] = true
					st.report.RootCommits = append(st.report.RootCommits, RootCommitRecord{CommitID: id})
				}
			}
			if kind == object.KindTag && st.opts.ReportTags && len(links) == 1 && !st.seenTags[id] {
				st.seenTags[id] = true
				st.report.Tags = append(st.report.Tags, TagRecord{
					TagID:      id,
					TagName:    extractRawTagName(payload),
					TargetID:   links[0].ID,
					TargetKind: links[0].ExpectedKind,
				})
			}
		}
	}
	return nil
}

func extractRawTagName(payload []byte) string {
	rest := payload
	for range 2 {
		_, after, ok := bytes.Cut(rest, []byte{'\n'})
		if !ok {
			return ""
		}
		rest = after
	}
	if !bytes.HasPrefix(rest, []byte("tag ")) {
		return ""
	}
	tagLine, _, ok := bytes.Cut(rest[4:], []byte{'\n'})
	if !ok {
		return ""
	}
	return string(tagLine)
}

func packIndexSubCheck(subj object.PhysicalSubjectKind, loc string, allowPackAssociation bool) string {
	switch subj {
	case object.PhysicalSubjectPackIndex:
		return "index-format"
	case object.PhysicalSubjectReverseIndex:
		return "reverse-index"
	case object.PhysicalSubjectCruftTimes:
		return "mtimes-table"
	case object.PhysicalSubjectPackData:
		if allowPackAssociation {
			return "index-pack-association"
		}
		return ""
	case object.PhysicalSubjectUnset:
		switch {
		case strings.HasSuffix(loc, ".idx"):
			return "index-format"
		case strings.HasSuffix(loc, ".rev"):
			return "reverse-index"
		case strings.HasSuffix(loc, ".mtimes"):
			return "mtimes-table"
		case allowPackAssociation && strings.HasSuffix(loc, ".pack"):
			return "index-pack-association"
		}
	}
	return ""
}

func (st *checkState) emitSourceScanDamage(src objectSource, err error, stripQueriedID object.ID) {
	if packPath, ok := isMissingListedPackErr(err); ok {
		st.markScanDamageRecorded(src, packPath)
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryPackIndexDamage,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
			Subject:           SubjectPackIndex,
			Source:            src.scope,
			AlternateIndex:    src.altIndex,
			FilePath:          packPath,
			SubCheck:          "pack-presence",
			Expected:          "present .pack file for listed .idx",
			Observed:          "missing .pack file",
			Detail:            err.Error(),
		})
		return
	}
	var ipe *pack.InvalidError
	if errors.As(err, &ipe) && ipe != nil {
		subCheck := packIndexSubCheck(ipe.Subject, ipe.Location, true)
		if subCheck != "" {
			st.markScanDamageRecorded(src, ipe.Location)
			oid := ipe.ID
			if stripQueriedID.IsSet() && oid == stripQueriedID {
				oid = object.ID{}
			}
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryPackIndexDamage,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectPackIndex,
				Source:            src.scope,
				AlternateIndex:    src.altIndex,
				ObjectID:          oid,
				FilePath:          ipe.Location,
				Offset:            ipe.Offset,
				HasOffset:         ipe.Offset > 0,
				SubCheck:          subCheck,
				Detail:            ipe.Reason,
			})
			return
		}
	}
	loc := ""
	var off uint64
	if ipe != nil {
		loc = ipe.Location
		off = ipe.Offset
	}
	var ce *object.CorruptError
	if errors.As(err, &ce) && ce != nil && (ce.Location != "" || ce.Subject != object.PhysicalSubjectUnset) {
		loc = ce.Location
		subCheck := packIndexSubCheck(ce.Subject, loc, false)
		if subCheck != "" {
			st.markScanDamageRecorded(src, loc)
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryPackIndexDamage,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectPackIndex,
				Source:            src.scope,
				AlternateIndex:    src.altIndex,
				FilePath:          loc,
				SubCheck:          subCheck,
				Detail:            err.Error(),
			})
			return
		}
	}
	st.markScanDamageRecorded(src, loc)
	st.report.Findings = append(st.report.Findings, Finding{
		Category:          CategoryCorruptObject,
		DefaultSeverity:   check.SeverityError,
		EffectiveSeverity: check.SeverityError,
		Subject:           SubjectObject,
		Source:            src.scope,
		AlternateIndex:    src.altIndex,
		FilePath:          loc,
		Offset:            off,
		HasOffset:         off > 0,
		Detail:            err.Error(),
	})
}

func (st *checkState) enumerateSources(ctx context.Context) error {
	for i, src := range st.sources {
		if err := checkContext(ctx); err != nil {
			return err
		}
		scanner, ok := object.UnwrapAs[object.Scanner](src.reader)
		if !ok {
			return &object.CapabilityUnavailableError{
				Capability: "object.Scanner",
				Subject:    "fsck.Check",
			}
		}
		seenInSource := make(map[object.ID]bool)
		recordEnumerated := func(id object.ID) {
			if !seenInSource[id] {
				seenInSource[id] = true
			}
			st.ensureObjectRecord(id, src)
		}
		err := scanner.Each(ctx, func(id object.ID) error {
			if cErr := checkContext(ctx); cErr != nil {
				return cErr
			}
			recordEnumerated(id)
			return nil
		})
		if err != nil {
			if _, missingPack := isMissingListedPackErr(err); missingPack || isObjectDataDamage(err) {
				if mrp, hasMembers := object.UnwrapAs[object.MemberReaderProvider](src.reader); hasMembers {
					for _, sub := range mrp.MemberReaders() {
						if cErr := checkContext(ctx); cErr != nil {
							return cErr
						}
						subScanner, hasSub := object.UnwrapAs[object.Scanner](sub)
						if !hasSub {
							continue
						}
						subErr := subScanner.Each(ctx, func(id object.ID) error {
							if cErr := checkContext(ctx); cErr != nil {
								return cErr
							}
							recordEnumerated(id)
							return nil
						})
						if subErr != nil && (errors.Is(subErr, context.Canceled) || errors.Is(subErr, context.DeadlineExceeded)) {
							return subErr
						}
					}
				}
				st.report.Sources[i].EnumeratedObjects = len(seenInSource)
				st.enumerationDamaged = true
				_, hasPhys := object.UnwrapAs[object.PhysicalVerifier](src.reader)
				if st.opts.CheckPhysical && hasPhys {
					st.pendingEnumDamage[i] = err
				} else {
					st.emitSourceScanDamage(src, err, object.ID{})
				}
				continue
			}
			st.report.Sources[i].EnumeratedObjects = len(seenInSource)
			return err
		}
		st.report.Sources[i].EnumeratedObjects = len(seenInSource)
	}
	return nil
}

func (st *checkState) verifyPhysicalSources(ctx context.Context) (PhaseStatus, error) {
	anyVerified := false
	for i, src := range st.sources {
		if err := checkContext(ctx); err != nil {
			return PhaseInterrupted, err
		}
		_, hasOptsPhys := object.UnwrapAs[object.PhysicalOptionsVerifier](src.reader)
		_, hasPhys := object.UnwrapAs[object.PhysicalVerifier](src.reader)
		if !hasOptsPhys && !hasPhys {
			if prevErr := st.pendingEnumDamage[i]; prevErr != nil {
				st.emitSourceScanDamage(src, prevErr, object.ID{})
			}
			if st.opts.RequirePhysical {
				return PhaseInterrupted, &object.CapabilityUnavailableError{
					Capability: "object.PhysicalVerifier",
					Subject:    "fsck.Check",
				}
			}
			continue
		}

		var vOpts object.VerifyOptions
		if st.opts.CheckObjectContent && hasOptsPhys {
			srcCopy := src
			vOpts.OnRawCopy = func(cbCtx context.Context, path string, offset uint64, id object.ID, declaredType []byte, payload []byte) error {
				if err := checkContext(cbCtx); err != nil {
					return err
				}
				kind, kindErr := object.ParseKind(string(declaredType))
				if kindErr == nil && kind == object.KindTree && id.IsSet() && !id.IsNull() {
					queueTreeMetadataTargets(st.format, id, payload, &st.report.QueuedMetadata, st.metadataByKey)
				}
				if err := st.emitRawObjectFindings(cbCtx, srcCopy, id, path, offset, offset > 0, declaredType, payload); err != nil {
					return err
				}
				if kindErr == nil && id.IsSet() && !id.IsNull() {
					rec := st.ensureObjectRecord(id, srcCopy)
					rec.rawChecked = true
					rec.identityOK = true
					rec.hasKind = true
					rec.kind = kind
					rec.hasSize = true
					rec.size = uint64(len(payload))
					if kind == object.KindBlob {
						maxMeta := max(st.opts.MaxGitmodulesBytes, st.opts.MaxGitattributesBytes)
						_, queuedGM := st.metadataByKey[metadataKey{kind: MetadataGitmodules, id: id}]
						_, queuedGA := st.metadataByKey[metadataKey{kind: MetadataGitattributes, id: id}]
						if int64(len(payload)) <= maxMeta && (queuedGM || queuedGA || st.cachedMetaBytes+len(payload) <= 4<<20) {
							if _, exists := st.cachedMetaBlobs[id]; !exists {
								st.cachedMetaBlobs[id] = slices.Clone(payload)
								st.cachedMetaBytes += len(payload)
							}
						}
					} else {
						if err := st.inspectObjectSemantics(srcCopy, id, kind, payload, false); err != nil {
							return err
						}
					}
				}
				return nil
			}
		}

		pRep, err := object.VerifyPhysicalWithOptions(ctx, src.reader, vOpts)
		if err != nil {
			if errors.Is(err, object.ErrCapabilityUnavailable) && !st.opts.RequirePhysical {
				if prevErr := st.pendingEnumDamage[i]; prevErr != nil {
					st.emitSourceScanDamage(src, prevErr, object.ID{})
				}
				continue
			}
			if isObjectDataDamage(err) {
				st.emitSourceScanDamage(src, err, object.ID{})
				anyVerified = true
				continue
			}
			return PhaseInterrupted, err
		}
		anyVerified = true
		st.report.Sources[i].CheckedPacks = slices.Clone(pRep.CheckedPacks)
		st.report.Sources[i].CheckedLoose = slices.Clone(pRep.CheckedLoose)

		_, hasMIDXVerifier := object.UnwrapAs[object.MIDXVerifier](src.reader)
		emittedForSource := false

		for _, vf := range pRep.Findings {
			switch vf.Status {
			case object.StatusConcurrentlyReplaced:
				st.report.ConcurrentReplacements = append(st.report.ConcurrentReplacements, vf.Path)
			case object.StatusDamaged:
				if vf.Subject == object.PhysicalSubjectMultiPackIndex || (vf.Subject == object.PhysicalSubjectUnset && strings.HasPrefix(vf.Check, "midx-")) {
					if !st.opts.CheckMultiPackIndex || hasMIDXVerifier {
						continue
					}
					emittedForSource = true
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryMIDXDamage,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectMIDX,
						Source:            src.scope,
						AlternateIndex:    src.altIndex,
						ObjectID:          vf.ClaimedID,
						FilePath:          vf.Path,
						Offset:            vf.Offset,
						HasOffset:         vf.Offset > 0,
						Record:            vf.IndexRow,
						SubCheck:          vf.Check,
						Expected:          vf.Expected,
						Observed:          vf.Observed,
						Detail:            vf.Observed,
					})
					continue
				}
				emittedForSource = true
				if vf.Path != "" {
					st.markScanDamageRecorded(src, vf.Path)
				}
				if len(vf.DeclaredType) > 0 && st.opts.CheckObjectContent {
					if err := st.emitRawObjectFindings(ctx, src, vf.ClaimedID, vf.Path, vf.Offset, vf.Offset > 0, vf.DeclaredType, nil); err != nil {
						return PhaseInterrupted, err
					}
				}
				if isPhysicalDigestCheck(vf.Check) {
					st.recordHashMismatch(src, vf.ClaimedID, vf.Path, vf.Offset, vf.Offset > 0, vf.Expected, vf.Observed)
				} else if vf.Subject == object.PhysicalSubjectPackIndex ||
					vf.Subject == object.PhysicalSubjectReverseIndex ||
					vf.Subject == object.PhysicalSubjectCruftTimes ||
					(vf.Subject == object.PhysicalSubjectUnset && isPackIndexPhysicalCheck(vf.Check)) {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryPackIndexDamage,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectPackIndex,
						Source:            src.scope,
						AlternateIndex:    src.altIndex,
						ObjectID:          vf.ClaimedID,
						FilePath:          vf.Path,
						Offset:            vf.Offset,
						HasOffset:         vf.Offset > 0,
						Record:            vf.IndexRow,
						SubCheck:          vf.Check,
						Expected:          vf.Expected,
						Observed:          vf.Observed,
						Detail:            vf.Observed,
					})
				} else {
					if vf.ClaimedID.IsSet() {
						st.reportedPhysicalCopyDamage[vf.ClaimedID] = true
					}
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryCorruptObject,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectObject,
						Source:            src.scope,
						AlternateIndex:    src.altIndex,
						ObjectID:          vf.ClaimedID,
						FilePath:          vf.Path,
						Offset:            vf.Offset,
						HasOffset:         vf.Offset > 0,
						Record:            vf.IndexRow,
						SubCheck:          vf.Check,
						Expected:          vf.Expected,
						Observed:          vf.Observed,
						Detail:            vf.Observed,
					})
				}
			}
		}
		if prevErr := st.pendingEnumDamage[i]; prevErr != nil && !emittedForSource {
			st.emitSourceScanDamage(src, prevErr, object.ID{})
		}
	}
	if !anyVerified {
		return PhaseAbsent, nil
	}
	return PhaseCompleted, nil
}

func (st *checkState) checkEnumeratedObjects(ctx context.Context) error {
	ids := st.sortedHeldIDs()
	for _, id := range ids {
		if err := checkContext(ctx); err != nil {
			return err
		}
		rec := st.objects[id]
		src := objectSource{scope: rec.source, altIndex: rec.altIndex}

		needIdentity := st.opts.CheckObjectIdentity && !rec.identityOK
		needContent := st.opts.CheckObjectContent && !rec.rawChecked
		needLinks := (st.opts.CheckConnectivity && !st.opts.ConnectivityOnly) && !rec.linksParsed && !rec.linksBroken && (!rec.hasKind || rec.kind != object.KindBlob)

		if !needIdentity && !needContent && !needLinks {
			if rec.identityOK {
				st.markCheckedObject(id)
			}
			continue
		}

		obj, servedSrc, err := st.readSelectedObject(ctx, id)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				if st.scopedTargets {
					promised, pErr := st.isPromisedObject(ctx, id)
					if pErr != nil {
						return pErr
					}
					if promised {
						st.recordPromised(PromisedObservation{ObjectID: id})
					} else {
						st.recordMissingTargetObject(id, rec.source, rec.altIndex)
					}
					delete(st.objects, id)
					continue
				}
				st.report.ConcurrentReplacements = append(st.report.ConcurrentReplacements, id.String())
				delete(st.objects, id)
				continue
			}
			if isSourcePackScanDamage(err) {
				st.ensureScanDamageRecorded(id, err)
				if needIdentity {
					st.identityPhaseBlocked = true
				}
				if needContent {
					st.contentPhaseBlocked = true
				}
				continue
			}
			if isObjectDataDamage(err) {
				if servedSrc.scope != "" {
					st.ensureObjectRecord(id, servedSrc)
				}
				st.recordObjectReadDamage(id, err)
				continue
			}
			return err
		}
		if st.scopedTargets {
			st.ensureObjectRecord(id, servedSrc)
			src = objectSource{scope: rec.source, altIndex: rec.altIndex}
		}

		kind := obj.Kind()
		rec.hasKind = true
		rec.kind = kind

		sz, err := obj.Size(ctx)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				if st.scopedTargets {
					promised, pErr := st.isPromisedObject(ctx, id)
					if pErr != nil {
						return pErr
					}
					if promised {
						st.recordPromised(PromisedObservation{ObjectID: id})
					} else {
						st.recordMissingTargetObject(id, rec.source, rec.altIndex)
					}
					delete(st.objects, id)
					continue
				}
				st.report.ConcurrentReplacements = append(st.report.ConcurrentReplacements, id.String())
				delete(st.objects, id)
				continue
			}
			if isSourcePackScanDamage(err) {
				st.ensureScanDamageRecorded(id, err)
				if needIdentity {
					st.identityPhaseBlocked = true
				}
				if needContent {
					st.contentPhaseBlocked = true
				}
				continue
			}
			if isObjectDataDamage(err) {
				st.recordObjectReadDamage(id, err)
				continue
			}
			return err
		}
		rec.hasSize = true
		rec.size = sz

		if kind == object.KindBlob && !needContent {
			if needIdentity {
				if sErr := st.streamVerifyDigestOnly(ctx, obj, sz); sErr != nil {
					if isObjectDataDamage(sErr) {
						continue
					}
					return sErr
				}
				rec.identityOK = true
				st.markCheckedObject(id)
			}
			rec.linksParsed = true
			continue
		}

		if kind == object.KindBlob && needContent {
			// Blobs have no built-in raw format errors unless custom object rules apply to blobs.
			hasBlobCustomRule := false
			if st.opts.CustomObjectRules != nil {
				for _, r := range st.opts.CustomObjectRules.CustomRules() {
					if r.AppliesTo(object.KindBlob) {
						hasBlobCustomRule = true
						break
					}
				}
			}
			if !hasBlobCustomRule {
				if st.pol.skipSet[id] {
					st.markSkippedObject(id)
				}
				if needIdentity {
					if sErr := st.streamVerifyDigestOnly(ctx, obj, sz); sErr != nil {
						if isObjectDataDamage(sErr) {
							continue
						}
						return sErr
					}
					rec.identityOK = true
					st.markCheckedObject(id)
				}
				rec.rawChecked = true
				rec.linksParsed = true
				continue
			}
		}

		payload, rErr := st.readVerifiedPayload(ctx, obj, sz)
		if rErr != nil {
			if isObjectDataDamage(rErr) {
				continue
			}
			return rErr
		}
		rec.identityOK = true
		st.markCheckedObject(id)

		if err := st.inspectObjectSemantics(src, id, kind, payload, st.opts.CheckObjectContent); err != nil {
			return err
		}
	}
	return nil
}

func (st *checkState) verifyMIDXSources(ctx context.Context) (PhaseStatus, error) {
	anyPresent := false
	for i, src := range st.sources {
		if err := checkContext(ctx); err != nil {
			return PhaseInterrupted, err
		}
		mv, ok := object.UnwrapAs[object.MIDXVerifier](src.reader)
		if !ok {
			if st.opts.RequireMultiPackIndex {
				return PhaseInterrupted, &object.CapabilityUnavailableError{
					Capability: "verify.MIDXVerifier",
					Subject:    "fsck.Check",
				}
			}
			st.report.Sources[i].MIDXStatus = PhaseAbsent
			continue
		}
		mRep, err := mv.VerifyMIDX(ctx)
		if err != nil {
			if errors.Is(err, object.ErrCapabilityUnavailable) && !st.opts.RequireMultiPackIndex {
				st.report.Sources[i].MIDXStatus = PhaseAbsent
				continue
			}
			return PhaseInterrupted, err
		}
		isAbsent := len(mRep.CheckedPacks) == 0 &&
			len(mRep.Findings) == 1 &&
			mRep.Findings[0].Check == "midx-presence" &&
			mRep.Findings[0].Status == object.StatusUnavailable
		if isAbsent {
			st.report.Sources[i].MIDXStatus = PhaseAbsent
			continue
		}
		anyPresent = true
		st.report.Sources[i].MIDXStatus = PhaseCompleted
		for _, vf := range mRep.Findings {
			if vf.Status == object.StatusConcurrentlyReplaced {
				st.report.ConcurrentReplacements = append(st.report.ConcurrentReplacements, vf.Path)
				continue
			}
			if vf.Status != object.StatusDamaged {
				continue
			}
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryMIDXDamage,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectMIDX,
				Source:            src.scope,
				AlternateIndex:    src.altIndex,
				ObjectID:          vf.ClaimedID,
				FilePath:          vf.Path,
				Offset:            vf.Offset,
				HasOffset:         vf.Offset > 0,
				Record:            vf.IndexRow,
				SubCheck:          vf.Check,
				Expected:          vf.Expected,
				Observed:          vf.Observed,
				Detail:            vf.Observed,
			})
		}
	}
	if !anyPresent {
		return PhaseAbsent, nil
	}
	return PhaseCompleted, nil
}

func (st *checkState) verifyCommitGraphSources(ctx context.Context) (PhaseStatus, error) {
	anyPresent := false
	anyBlocked := false
	for i, src := range st.sources {
		if err := checkContext(ctx); err != nil {
			return PhaseInterrupted, err
		}
		cgv, ok := object.UnwrapAs[commitgraph.StoreVerifier](src.reader)
		if !ok {
			if st.opts.RequireCommitGraph {
				return PhaseInterrupted, &object.CapabilityUnavailableError{
					Capability: "commitgraph.StoreVerifier",
					Subject:    "fsck.Check",
				}
			}
			st.report.Sources[i].CommitGraphStatus = PhaseAbsent
			continue
		}
		cgRep, err := cgv.VerifyCommitGraph(ctx, commitgraph.DefaultVerifyOptions())
		if err != nil {
			if errors.Is(err, object.ErrCapabilityUnavailable) && !st.opts.RequireCommitGraph {
				st.report.Sources[i].CommitGraphStatus = PhaseAbsent
				continue
			}
			if _, missingPack := isMissingListedPackErr(err); missingPack || isObjectDataDamage(err) {
				anyPresent = true
				anyBlocked = true
				st.report.Sources[i].CommitGraphStatus = PhaseBlocked
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryCommitGraphDamage,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectCommitGraph,
					Source:            src.scope,
					AlternateIndex:    src.altIndex,
					Detail:            err.Error(),
				})
				continue
			}
			return PhaseInterrupted, err
		}
		if cgRep.Absent {
			st.report.Sources[i].CommitGraphStatus = PhaseAbsent
			continue
		}
		anyPresent = true
		st.report.Sources[i].CommitGraphStatus = PhaseCompleted
		for _, cf := range cgRep.Findings {
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryCommitGraphDamage,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectCommitGraph,
				Source:            src.scope,
				AlternateIndex:    src.altIndex,
				ObjectID:          cf.CommitID,
				EntryName:         cf.Path,
				FilePath:          cf.Location,
				Record:            cf.Record,
				SubCheck:          string(cf.Kind),
				Expected:          cf.Expected,
				Observed:          cf.Observed,
				Detail:            cf.Detail,
			})
		}
	}
	if anyBlocked {
		return PhaseBlocked, nil
	}
	if !anyPresent {
		return PhaseAbsent, nil
	}
	return PhaseCompleted, nil
}

func (st *checkState) verifyBitmapSources(ctx context.Context) (PhaseStatus, error) {
	anyPresent := false
	anyBlocked := false
	for i, src := range st.sources {
		if err := checkContext(ctx); err != nil {
			return PhaseInterrupted, err
		}
		bv, ok := object.UnwrapAs[bitmap.StoreVerifier](src.reader)
		if !ok {
			if st.opts.RequireBitmaps {
				return PhaseInterrupted, &object.CapabilityUnavailableError{
					Capability: "bitmap.StoreVerifier",
					Subject:    "fsck.Check",
				}
			}
			st.report.Sources[i].BitmapStatus = PhaseAbsent
			continue
		}
		bRep, err := bv.VerifyBitmaps(ctx)
		if err != nil {
			if errors.Is(err, object.ErrCapabilityUnavailable) && !st.opts.RequireBitmaps {
				st.report.Sources[i].BitmapStatus = PhaseAbsent
				continue
			}
			if _, missingPack := isMissingListedPackErr(err); missingPack || isObjectDataDamage(err) {
				anyPresent = true
				anyBlocked = true
				st.report.Sources[i].BitmapStatus = PhaseBlocked
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryBitmapDamage,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectBitmap,
					Source:            src.scope,
					AlternateIndex:    src.altIndex,
					Detail:            err.Error(),
				})
				continue
			}
			return PhaseInterrupted, err
		}
		if bRep.Absent {
			st.report.Sources[i].BitmapStatus = PhaseAbsent
			continue
		}
		anyPresent = true
		st.report.Sources[i].BitmapStatus = PhaseCompleted
		for _, bf := range bRep.Findings {
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryBitmapDamage,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectBitmap,
				Source:            src.scope,
				AlternateIndex:    src.altIndex,
				ObjectID:          bf.CommitID,
				FilePath:          bf.Location,
				Offset:            bf.Offset,
				HasOffset:         bf.HasOffset,
				Record:            bf.EntryIndex,
				SubCheck:          string(bf.Kind),
				Expected:          bf.Expected,
				Observed:          bf.Observed,
				Detail:            bf.Detail,
			})
		}
	}
	if anyBlocked {
		return PhaseBlocked, nil
	}
	if !anyPresent {
		return PhaseAbsent, nil
	}
	return PhaseCompleted, nil
}
