package fsck

import (
	"bytes"
	"context"
	"strings"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference/files"
)

// VerifyLooseRefPayload applies loose-reference content checks and common
// target checks to the bytes of a regular loose reference file under opts.
func VerifyLooseRefPayload(
	format object.Format,
	resolved check.ResolvedPolicy,
	refName, relPath string,
	data []byte,
	opts RefVerifyOptions,
) []RefFinding {
	if !format.Valid() {
		panic("fsck: invalid object.Format in VerifyLooseRefPayload")
	}
	var findings []RefFinding
	parsed, ok := files.ParseLooseLexical(format, data)
	if !ok {
		EmitRefFinding(&findings, resolved, CheckBadRefContent, refName, relPath, 0, "loose value cannot be parsed", bytes.Clone(data))
		return findings
	}
	if !parsed.IsSymbolic {
		if len(parsed.DirectSuffix) == 0 {
			EmitRefFinding(&findings, resolved, CheckRefMissingNewline, refName, relPath, 0, "missing final newline", bytes.Clone(data))
			return findings
		}
		if len(parsed.DirectSuffix) != 1 || parsed.DirectSuffix[0] != '\n' {
			EmitRefFinding(&findings, resolved, CheckTrailingRefContent, refName, relPath, 0, "trailing content after direct ID", bytes.Clone(parsed.DirectSuffix))
			return findings
		}
		findings = append(findings, CheckRefTarget(resolved, refName, false, parsed.DirectID, "", relPath, opts)...)
		return findings
	}

	if parsed.SymTrimmedTrailing == 0 || parsed.SymLastByte != '\n' {
		EmitRefFinding(&findings, resolved, CheckRefMissingNewline, refName, relPath, 0, "missing final newline on symbolic reference", bytes.Clone(data))
	}
	if parsed.SymTrimmedTrailing > 1 {
		EmitRefFinding(&findings, resolved, CheckTrailingRefContent, refName, relPath, 0, "extra trailing whitespace on symbolic reference", bytes.Clone(data))
	}
	findings = append(findings, CheckRefTarget(resolved, refName, true, object.ID{}, parsed.SymTarget, relPath, opts)...)
	return findings
}

type packedMainLineName struct {
	name string
	line int
}

// VerifyPackedRefs applies packed-refs verification checks to raw packed-refs
// bytes under opts without sorting or normalizing them first. sortedExamined
// reports whether the sorted trait check was either inapplicable or completed
// (false when skipped because a main line failed ID or separator syntax).
func VerifyPackedRefs(
	format object.Format,
	resolved check.ResolvedPolicy,
	relPath string,
	data []byte,
	opts RefVerifyOptions,
) (findings []RefFinding, sortedExamined bool) {
	if !opts.CheckNames {
		return verifyPackedRefsWithNameCheck(format, resolved, relPath, data, nil)
	}
	if opts.VerifyRefName != nil {
		return verifyPackedRefsWithNameCheck(format, resolved, relPath, data, func(name string) bool {
			return opts.VerifyRefName(name, true)
		})
	}
	return verifyPackedRefsWithNameCheck(format, resolved, relPath, data, refpolicy.IsValidPackedRefName)
}

func verifyPackedRefsWithNameCheck(
	format object.Format,
	resolved check.ResolvedPolicy,
	relPath string,
	data []byte,
	verifyRefName func(string) bool,
) (findings []RefFinding, sortedExamined bool) {
	if !format.Valid() {
		panic("fsck: invalid object.Format in VerifyPackedRefs")
	}
	if len(data) == 0 {
		EmitRefFinding(&findings, resolved, CheckEmptyPackedRefsFile, "", relPath, 0, "packed-refs file is empty", nil)
		return findings, true
	}

	hexLen := format.HexSize()
	hasSortedTrait := false
	mainSyntaxFailed := false
	hasErrorSeverityContentFinding := false
	canAcceptPeel := false
	var mainNames []packedMainLineName

	recordEff := func(eff check.Severity) {
		if eff == check.SeverityError || eff == check.SeverityFatal {
			hasErrorSeverityContentFinding = true
		}
	}

	pos := 0
	lineNum := 0
	for pos < len(data) {
		lineNum++
		nlRel := bytes.IndexByte(data[pos:], '\n')
		var rawLine []byte
		hasLF := false
		if nlRel >= 0 {
			rawLine = data[pos : pos+nlRel+1]
			pos += nlRel + 1
			hasLF = true
		} else {
			rawLine = data[pos:]
			pos = len(data)
		}

		if !hasLF {
			eff := EmitRefFinding(&findings, resolved, CheckPackedRefEntryNotTerminated, "", relPath, lineNum, "packed-refs line lacks terminating LF", bytes.Clone(rawLine))
			recordEff(eff)
		}

		body := rawLine
		if hasLF {
			body = rawLine[:len(rawLine)-1]
		}

		if lineNum == 1 && len(rawLine) > 0 && rawLine[0] == '#' {
			if !bytes.HasPrefix(body, []byte(files.PackedHeaderPrefix)) {
				eff := EmitRefFinding(&findings, resolved, CheckBadPackedRefHeader, "", relPath, lineNum, "invalid packed-refs header", bytes.Clone(body))
				recordEff(eff)
			} else {
				traits := files.ParsePackedTraits(string(body[len(files.PackedHeaderPrefix):]))
				hasSortedTrait = traits.Sorted
			}
			continue
		}

		// Accept at most one immediately following valid '^<hex>\n' peeled line.
		if canAcceptPeel && len(body) == 1+hexLen && body[0] == '^' {
			if _, err := object.ParseIDBytes(format, body[1:]); err == nil {
				canAcceptPeel = false
				continue
			}
		}
		canAcceptPeel = false

		// Examine as a main line: <hex-id><sep><name> where sep is space, tab, LF, or CR.
		if len(rawLine) <= hexLen {
			eff := EmitRefFinding(&findings, resolved, CheckBadPackedRefEntry, "", relPath, lineNum, "packed-refs entry shorter than object ID + separator", bytes.Clone(body))
			recordEff(eff)
			mainSyntaxFailed = true
			continue
		}
		if _, err := object.ParseIDBytes(format, rawLine[:hexLen]); err != nil {
			eff := EmitRefFinding(&findings, resolved, CheckBadPackedRefEntry, "", relPath, lineNum, "packed-refs entry has invalid hex ID", bytes.Clone(body))
			recordEff(eff)
			mainSyntaxFailed = true
			continue
		}
		sep := rawLine[hexLen]
		if !files.IsLooseSpace(sep) {
			eff := EmitRefFinding(&findings, resolved, CheckBadPackedRefEntry, "", relPath, lineNum, "packed-refs entry lacks valid separator", bytes.Clone(body))
			recordEff(eff)
			mainSyntaxFailed = true
			continue
		}

		var nameBytes []byte
		if sep == '\n' {
			nameBytes = nil
		} else if hasLF {
			nameBytes = rawLine[hexLen+1 : len(rawLine)-1]
		} else {
			nameBytes = rawLine[hexLen+1:]
		}
		if bytes.IndexByte(nameBytes, 0) >= 0 {
			eff := EmitRefFinding(&findings, resolved, CheckBadPackedRefEntry, "", relPath, lineNum, "packed-refs entry name contains NUL", bytes.Clone(nameBytes))
			recordEff(eff)
			continue
		}

		nameStr := string(nameBytes)
		if verifyRefName != nil && !verifyRefName(nameStr) {
			eff := EmitRefFinding(&findings, resolved, CheckBadRefName, nameStr, relPath, lineNum, "packed-refs name fails reference syntax", bytes.Clone(nameBytes))
			recordEff(eff)
		}
		mainNames = append(mainNames, packedMainLineName{name: nameStr, line: lineNum})
		canAcceptPeel = true
	}

	if !hasSortedTrait {
		return findings, true
	}
	if mainSyntaxFailed {
		return findings, false
	}
	if hasErrorSeverityContentFinding {
		return findings, true
	}
	for i := 1; i < len(mainNames); i++ {
		if mainNames[i].name <= mainNames[i-1].name {
			EmitRefFinding(
				&findings,
				resolved,
				CheckPackedRefUnsorted,
				mainNames[i].name,
				relPath,
				mainNames[i].line,
				"packed-refs with sorted trait has non-increasing reference names",
				[]byte(mainNames[i].name),
			)
			break
		}
	}
	return findings, true
}

func isAbsFilesystemPath(p string) bool {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	if len(p) >= 3 && p[1] == ':' && (p[2] == '/' || p[2] == '\\') {
		c := p[0]
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	return false
}

func verifyPhysicalFiles(
	ctx context.Context,
	fi files.PhysicalInspector,
	resolved check.ResolvedPolicy,
	opts RefVerifyOptions,
	qualifyRef func(string) string,
) (RefVerifyReport, error) {
	if ctx == nil {
		panic("fsck: nil context.Context in verifyPhysicalFiles is misuse")
	}
	qualify := func(raw string) string {
		if qualifyRef != nil {
			return qualifyRef(raw)
		}
		return raw
	}

	var (
		report             RefVerifyReport
		format             object.Format
		storeVerifyRefName func(string, bool) bool
	)

	activeNameCheck := func() func(string, bool) bool {
		if !opts.CheckNames {
			return nil
		}
		if opts.VerifyRefName != nil {
			return opts.VerifyRefName
		}
		return storeVerifyRefName
	}

	err := fi.WalkPhysical(ctx, &files.PhysicalVisitor{
		OnStart: func(f object.Format, vrn func(name string, packed bool) bool) {
			format = f
			storeVerifyRefName = vrn
		},
		OnExamined: func(relPath string) {
			report.Examined = append(report.Examined, qualify(relPath))
		},
		OnUnexamined: func(relPath string) {
			if isAbsFilesystemPath(relPath) {
				report.Unexamined = append(report.Unexamined, relPath)
				return
			}
			report.Unexamined = append(report.Unexamined, qualify(relPath))
		},
		OnRootRegular: func(relPath string, data []byte) {
			qName := qualify(relPath)
			if nameFn := activeNameCheck(); nameFn != nil && !nameFn(relPath, false) {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckBadRefName,
					qName,
					qName,
					0,
					"reference path fails reference name syntax",
					[]byte(relPath),
				)
			}
			report.Findings = append(report.Findings, VerifyLooseRefPayload(format, resolved, qName, qName, data, opts)...)
		},
		OnLooseEntry: func(entry files.LoosePhysicalEntry) {
			qName := qualify(entry.RelPath)
			if entry.Kind == files.PhysicalEntryOther {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckBadRefFiletype,
					qName,
					qName,
					0,
					"reference entry is neither regular file nor symlink",
					[]byte(entry.ModeString),
				)
				return
			}

			if nameFn := activeNameCheck(); nameFn != nil && !nameFn(entry.RelPath, false) {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckBadRefName,
					qName,
					qName,
					0,
					"reference path fails reference name syntax",
					[]byte(entry.RelPath),
				)
			}

			if entry.Kind == files.PhysicalEntryRegular {
				report.Findings = append(report.Findings, VerifyLooseRefPayload(format, resolved, qName, qName, entry.Data, opts)...)
				return
			}

			// PhysicalEntrySymlink: always emit CheckSymlinkRef first, then check
			// forensic path resolution or target validity.
			EmitRefFinding(
				&report.Findings,
				resolved,
				CheckSymlinkRef,
				qName,
				qName,
				0,
				"reference is a filesystem symlink",
				[]byte(entry.LinkText),
			)
			if entry.UnresolvableDetail != "" {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckUnresolvableRefSymlink,
					qName,
					qName,
					0,
					entry.UnresolvableDetail,
					bytes.Clone(entry.UnresolvableEvidence),
				)
				return
			}
			if entry.SymlinkTarget != "" {
				report.Findings = append(
					report.Findings,
					CheckRefTarget(resolved, qName, true, object.ID{}, entry.SymlinkTarget, qName, opts)...,
				)
			}
		},
		OnPackedRefs: func(packed files.PackedPhysicalFile) {
			label := qualify("packed-refs")
			if !packed.Regular {
				EmitRefFinding(
					&report.Findings,
					resolved,
					CheckBadRefFiletype,
					"",
					label,
					0,
					"packed-refs is not a regular file",
					[]byte(packed.ModeString),
				)
				return
			}
			var packedNameCheck func(string) bool
			if nameFn := activeNameCheck(); nameFn != nil {
				packedNameCheck = func(name string) bool {
					return nameFn(name, true)
				}
			}
			pFindings, sortedExamined := verifyPackedRefsWithNameCheck(format, resolved, label, packed.Data, packedNameCheck)
			report.Findings = append(report.Findings, pFindings...)
			if !sortedExamined {
				report.Unexamined = append(report.Unexamined, label+":sorted")
			}
		},
	})
	return report, err
}
