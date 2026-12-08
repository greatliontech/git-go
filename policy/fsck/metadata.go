package fsck

import (
	"bytes"
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/submodule"
)

type metadataKey struct {
	kind MetadataKind
	id   object.ID
}

// MetadataBlobFinding describes one native contextual finding detected while
// inspecting a `.gitmodules` or `.gitattributes` blob payload.
type MetadataBlobFinding struct {
	Check  check.ID
	Line   int
	Detail string
}

// InspectMetadataEntry inspects raw `.gitmodules` or `.gitattributes` blob
// content for `entryName` (including protected HFS+/NTFS spellings), returning
// any contextual content findings in deterministic order.
func InspectMetadataEntry(entryName string, content []byte) []MetadataBlobFinding {
	if objpolicy.IsProtectedGitmodulesName(entryName) {
		return inspectGitmodulesBytes(content)
	}
	if objpolicy.IsProtectedGitattributesName(entryName) {
		return inspectGitattributesBytes(content)
	}
	return nil
}

func inspectGitmodulesBytes(raw []byte) []MetadataBlobFinding {
	issues := submodule.InspectGitmodulesBlob(raw)
	if len(issues) == 0 {
		return nil
	}
	out := make([]MetadataBlobFinding, 0, len(issues))
	for _, iss := range issues {
		var cid check.ID
		switch iss.Kind {
		case submodule.GitmodulesIssueName:
			cid = CheckGitmodulesName
		case submodule.GitmodulesIssuePath:
			cid = CheckGitmodulesPath
		case submodule.GitmodulesIssueUpdate:
			cid = CheckGitmodulesUpdate
		case submodule.GitmodulesIssueURL:
			cid = CheckGitmodulesURL
		case submodule.GitmodulesIssueParse:
			cid = CheckGitmodulesParse
		default:
			continue
		}
		out = append(out, MetadataBlobFinding{
			Check:  cid,
			Line:   iss.Line,
			Detail: iss.Detail,
		})
	}
	return out
}

func inspectGitattributesBytes(raw []byte) []MetadataBlobFinding {
	effective := raw
	if nulIdx := bytes.IndexByte(effective, 0); nulIdx >= 0 {
		effective = effective[:nulIdx]
	}
	lineNo := 1
	for rest := effective; len(rest) > 0; lineNo++ {
		var line []byte
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = nil
		}
		if len(line) >= attr.MaxAttrLineLength {
			return []MetadataBlobFinding{{
				Check:  CheckGitattributesLineLength,
				Line:   lineNo,
				Detail: ".gitattributes has too long lines to parse",
			}}
		}
	}
	return nil
}

// queueTreeMetadataTargets scans framed raw tree entries and records
// non-symlink `.gitmodules` and `.gitattributes` target IDs as requiring
// contextual blob verification.
func queueTreeMetadataTargets(
	format object.Format,
	treeID object.ID,
	data []byte,
	dst *[]MetadataTarget,
	indexByKey map[metadataKey]int,
) {
	rawSize := format.RawSize()
	s := string(data)
	for pos := 0; pos < len(s); {
		rest := s[pos:]
		beforeNUL, afterNUL, hasNUL := strings.Cut(rest, "\x00")
		if !hasNUL || len(afterNUL) < rawSize {
			return
		}
		modeText, name, hasSpace := strings.Cut(beforeNUL, " ")
		_, normMode, modeOK := objpolicy.ParseRawTreeMode(modeText)
		if !hasSpace || !modeOK {
			return
		}
		targetID, err := object.IDFromRawBytes(format, []byte(afterNUL[:rawSize]))
		if err == nil && normMode != object.ModeSymlink {
			if objpolicy.IsProtectedGitmodulesName(name) {
				key := metadataKey{kind: MetadataGitmodules, id: targetID}
				if _, seen := indexByKey[key]; !seen {
					indexByKey[key] = len(*dst)
					*dst = append(*dst, MetadataTarget{
						Kind:      MetadataGitmodules,
						TargetID:  targetID,
						TreeID:    treeID,
						EntryName: name,
						Mode:      normMode,
					})
				}
			}
			if objpolicy.IsProtectedGitattributesName(name) {
				key := metadataKey{kind: MetadataGitattributes, id: targetID}
				if _, seen := indexByKey[key]; !seen {
					indexByKey[key] = len(*dst)
					*dst = append(*dst, MetadataTarget{
						Kind:      MetadataGitattributes,
						TargetID:  targetID,
						TreeID:    treeID,
						EntryName: name,
						Mode:      normMode,
					})
				}
			}
		}
		pos += len(rest) - len(afterNUL) + rawSize
	}
}

func (st *checkState) emitMetadataFinding(
	cid check.ID,
	mt MetadataTarget,
	actualKind object.Kind,
	line int,
	detail string,
) {
	if st.pol.skipSet[mt.TargetID] {
		st.markSkippedObject(mt.TargetID)
		return
	}
	defSev, effSev := st.pol.metaPolicy.EffectiveSeverity(cid)
	if effSev == check.SeverityIgnore || effSev == "" {
		return
	}
	srcScope, altIdx := st.sourceOf(mt.TargetID)
	st.report.Findings = append(st.report.Findings, Finding{
		Category:          CategoryNativeCheck,
		Check:             cid,
		DefaultSeverity:   defSev,
		EffectiveSeverity: effSev,
		Subject:           SubjectObject,
		Source:            srcScope,
		AlternateIndex:    altIdx,
		ObjectID:          mt.TargetID,
		SourceID:          mt.TreeID,
		SourceKind:        object.KindTree,
		ExpectedKind:      object.KindBlob,
		ActualKind:        actualKind,
		EntryName:         mt.EntryName,
		Line:              line,
		Detail:            detail,
	})
}

func (st *checkState) evaluateMetadataTargets(ctx context.Context) error {
	for i := range st.report.QueuedMetadata {
		if err := checkContext(ctx); err != nil {
			return err
		}
		mt := st.report.QueuedMetadata[i]
		if st.pol.skipSet[mt.TargetID] {
			st.markSkippedObject(mt.TargetID)
			st.report.QueuedMetadata[i].Evaluated = true
			continue
		}
		if mt.TargetID.IsNull() {
			missingCheck := CheckGitmodulesMissing
			label := ".gitmodules"
			if mt.Kind == MetadataGitattributes {
				missingCheck = CheckGitattributesMissing
				label = ".gitattributes"
			}
			st.emitMetadataFinding(missingCheck, mt, object.KindInvalid, 0, "unable to read "+label+" blob")
			st.report.QueuedMetadata[i].Evaluated = true
			continue
		}

		if raw, ok := st.cachedMetaBlobs[mt.TargetID]; ok {
			if mt.Kind == MetadataGitmodules {
				if uint64(len(raw)) > uint64(st.opts.MaxGitmodulesBytes) {
					st.emitMetadataFinding(CheckGitmodulesLarge, mt, object.KindBlob, 0, ".gitmodules too large to parse")
				} else {
					for _, mf := range inspectGitmodulesBytes(raw) {
						st.emitMetadataFinding(mf.Check, mt, object.KindBlob, mf.Line, mf.Detail)
					}
				}
			} else {
				if uint64(len(raw)) > uint64(st.opts.MaxGitattributesBytes) {
					st.emitMetadataFinding(CheckGitattributesLarge, mt, object.KindBlob, 0, ".gitattributes too large to parse")
				} else {
					for _, mf := range inspectGitattributesBytes(raw) {
						st.emitMetadataFinding(mf.Check, mt, object.KindBlob, mf.Line, mf.Detail)
					}
				}
			}
			st.report.QueuedMetadata[i].Evaluated = true
			continue
		}
		if rec := st.objects[mt.TargetID]; rec != nil && rec.identityOK && rec.hasKind {
			if rec.kind != object.KindBlob {
				blobCheck := CheckGitmodulesBlob
				label := ".gitmodules"
				if mt.Kind == MetadataGitattributes {
					blobCheck = CheckGitattributesBlob
					label = ".gitattributes"
				}
				st.emitMetadataFinding(blobCheck, mt, rec.kind, 0, "non-blob found at "+label)
				st.report.QueuedMetadata[i].Evaluated = true
				continue
			}
			if rec.hasSize {
				if mt.Kind == MetadataGitmodules && rec.size > uint64(st.opts.MaxGitmodulesBytes) {
					st.emitMetadataFinding(CheckGitmodulesLarge, mt, object.KindBlob, 0, ".gitmodules too large to parse")
					st.report.QueuedMetadata[i].Evaluated = true
					continue
				}
				if mt.Kind == MetadataGitattributes && rec.size > uint64(st.opts.MaxGitattributesBytes) {
					st.emitMetadataFinding(CheckGitattributesLarge, mt, object.KindBlob, 0, ".gitattributes too large to parse")
					st.report.QueuedMetadata[i].Evaluated = true
					continue
				}
			}
		}

		obj, servedSrc, err := st.readSelectedObject(ctx, mt.TargetID)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) {
				promised, pErr := st.isPromisedObject(ctx, mt.TargetID)
				if pErr != nil {
					return pErr
				}
				if promised {
					st.recordPromised(PromisedObservation{
						ObjectID:     mt.TargetID,
						ExpectedKind: object.KindBlob,
						SourceID:     mt.TreeID,
					})
					st.report.QueuedMetadata[i].Evaluated = true
					continue
				}
				missingCheck := CheckGitmodulesMissing
				label := ".gitmodules"
				if mt.Kind == MetadataGitattributes {
					missingCheck = CheckGitattributesMissing
					label = ".gitattributes"
				}
				st.emitMetadataFinding(missingCheck, mt, object.KindInvalid, 0, "unable to read "+label+" blob")
				st.report.QueuedMetadata[i].Evaluated = true
				continue
			}
			if st.isIndeterminateLookupDamage(mt.TargetID, err) {
				st.ensureScanDamageRecorded(mt.TargetID, err)
				st.metadataPhaseBlocked = true
				continue
			}
			if isObjectDataDamage(err) {
				st.ensureObjectRecord(mt.TargetID, servedSrc)
				st.recordObjectReadDamage(mt.TargetID, err)
				st.report.QueuedMetadata[i].Evaluated = true
				continue
			}
			return err
		}
		st.ensureObjectRecord(mt.TargetID, servedSrc)

		kind := obj.Kind()
		if kind != object.KindBlob {
			blobCheck := CheckGitmodulesBlob
			label := ".gitmodules"
			if mt.Kind == MetadataGitattributes {
				blobCheck = CheckGitattributesBlob
				label = ".gitattributes"
			}
			st.emitMetadataFinding(blobCheck, mt, kind, 0, "non-blob found at "+label)
			st.report.QueuedMetadata[i].Evaluated = true
			continue
		}

		sz, err := obj.Size(ctx)
		if err != nil {
			if isSourcePackScanDamage(err) {
				st.ensureScanDamageRecorded(mt.TargetID, err)
				st.metadataPhaseBlocked = true
				continue
			}
			if isObjectDataDamage(err) {
				st.recordObjectReadDamage(mt.TargetID, err)
				st.report.QueuedMetadata[i].Evaluated = true
				continue
			}
			return err
		}

		if mt.Kind == MetadataGitmodules {
			if sz > uint64(st.opts.MaxGitmodulesBytes) {
				st.emitMetadataFinding(CheckGitmodulesLarge, mt, object.KindBlob, 0, ".gitmodules too large to parse")
				st.report.QueuedMetadata[i].Evaluated = true
				continue
			}
			raw, rErr := st.readVerifiedPayload(ctx, obj, sz)
			if rErr != nil {
				if isObjectDataDamage(rErr) {
					st.report.QueuedMetadata[i].Evaluated = true
					continue
				}
				return rErr
			}
			for _, mf := range inspectGitmodulesBytes(raw) {
				st.emitMetadataFinding(mf.Check, mt, object.KindBlob, mf.Line, mf.Detail)
			}
		} else {
			if sz > uint64(st.opts.MaxGitattributesBytes) {
				st.emitMetadataFinding(CheckGitattributesLarge, mt, object.KindBlob, 0, ".gitattributes too large to parse")
				st.report.QueuedMetadata[i].Evaluated = true
				continue
			}
			raw, rErr := st.readVerifiedPayload(ctx, obj, sz)
			if rErr != nil {
				if isObjectDataDamage(rErr) {
					st.report.QueuedMetadata[i].Evaluated = true
					continue
				}
				return rErr
			}
			for _, mf := range inspectGitattributesBytes(raw) {
				st.emitMetadataFinding(mf.Check, mt, object.KindBlob, mf.Line, mf.Detail)
			}
		}

		st.report.QueuedMetadata[i].Evaluated = true
	}
	return nil
}
