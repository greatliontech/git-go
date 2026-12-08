package objpolicy

import (
	"fmt"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
)

// Built-in object validation check identifiers registered in [Catalog].
const (
	CheckUnknownType, CheckExtraHeaderEntry, CheckBadTree                    check.ID = "unknownType", "extraHeaderEntry", "badTree"
	CheckEmptyName, CheckFullPathname, CheckHasDot                           check.ID = "emptyName", "fullPathname", "hasDot"
	CheckHasDotdot, CheckHasDotgit, CheckLargePathname                       check.ID = "hasDotdot", "hasDotgit", "largePathname"
	CheckNullSha1, CheckZeroPaddedFilemode, CheckBadFilemode                 check.ID = "nullSha1", "zeroPaddedFilemode", "badFilemode"
	CheckDuplicateEntries, CheckTreeNotSorted, CheckGitmodulesSymlink        check.ID = "duplicateEntries", "treeNotSorted", "gitmodulesSymlink"
	CheckGitattributesSymlink, CheckGitignoreSymlink, CheckMailmapSymlink    check.ID = "gitattributesSymlink", "gitignoreSymlink", "mailmapSymlink"
	CheckNulInHeader, CheckUnterminatedHeader, CheckMissingTree              check.ID = "nulInHeader", "unterminatedHeader", "missingTree"
	CheckBadTreeSha1, CheckBadParentSha1, CheckMissingAuthor                 check.ID = "badTreeSha1", "badParentSha1", "missingAuthor"
	CheckMultipleAuthors, CheckMissingCommitter, CheckMissingNameBeforeEmail check.ID = "multipleAuthors", "missingCommitter", "missingNameBeforeEmail"
	CheckMissingSpaceBeforeEmail, CheckBadName, CheckMissingEmail            check.ID = "missingSpaceBeforeEmail", "badName", "missingEmail"
	CheckBadEmail, CheckMissingSpaceBeforeDate, CheckBadDate                 check.ID = "badEmail", "missingSpaceBeforeDate", "badDate"
	CheckZeroPaddedDate, CheckBadDateOverflow, CheckBadTimezone              check.ID = "zeroPaddedDate", "badDateOverflow", "badTimezone"
	CheckNulInCommit, CheckMissingObject, CheckBadObjectSha1                 check.ID = "nulInCommit", "missingObject", "badObjectSha1"
	CheckMissingTypeEntry, CheckMissingType, CheckBadType                    check.ID = "missingTypeEntry", "missingType", "badType"
	CheckMissingTagEntry, CheckMissingTag, CheckBadTagName                   check.ID = "missingTagEntry", "missingTag", "badTagName"
	CheckMissingTaggerEntry, CheckBadGpgsig, CheckBadHeaderContinuation      check.ID = "missingTaggerEntry", "badGpgsig", "badHeaderContinuation"
)

// DefaultLargePathnameLimit is Git's default per-component pathname byte limit for tree entries.
const DefaultLargePathnameLimit int64 = 4096

var objectCatalog = check.MustCatalog(map[check.ID]check.Severity{
	CheckUnknownType:             check.SeverityError,
	CheckExtraHeaderEntry:        check.SeverityIgnore,
	CheckBadTree:                 check.SeverityError,
	CheckEmptyName:               check.SeverityWarning,
	CheckFullPathname:            check.SeverityWarning,
	CheckHasDot:                  check.SeverityWarning,
	CheckHasDotdot:               check.SeverityWarning,
	CheckHasDotgit:               check.SeverityWarning,
	CheckLargePathname:           check.SeverityWarning,
	CheckNullSha1:                check.SeverityWarning,
	CheckZeroPaddedFilemode:      check.SeverityWarning,
	CheckBadFilemode:             check.SeverityInfo,
	CheckDuplicateEntries:        check.SeverityError,
	CheckTreeNotSorted:           check.SeverityError,
	CheckGitmodulesSymlink:       check.SeverityError,
	CheckGitattributesSymlink:    check.SeverityInfo,
	CheckGitignoreSymlink:        check.SeverityInfo,
	CheckMailmapSymlink:          check.SeverityInfo,
	CheckNulInHeader:             check.SeverityFatal,
	CheckUnterminatedHeader:      check.SeverityFatal,
	CheckMissingTree:             check.SeverityError,
	CheckBadTreeSha1:             check.SeverityError,
	CheckBadParentSha1:           check.SeverityError,
	CheckMissingAuthor:           check.SeverityError,
	CheckMultipleAuthors:         check.SeverityError,
	CheckMissingCommitter:        check.SeverityError,
	CheckMissingNameBeforeEmail:  check.SeverityError,
	CheckMissingSpaceBeforeEmail: check.SeverityError,
	CheckBadName:                 check.SeverityError,
	CheckMissingEmail:            check.SeverityError,
	CheckBadEmail:                check.SeverityError,
	CheckMissingSpaceBeforeDate:  check.SeverityError,
	CheckBadDate:                 check.SeverityError,
	CheckZeroPaddedDate:          check.SeverityError,
	CheckBadDateOverflow:         check.SeverityError,
	CheckBadTimezone:             check.SeverityError,
	CheckNulInCommit:             check.SeverityWarning,
	CheckMissingObject:           check.SeverityError,
	CheckBadObjectSha1:           check.SeverityError,
	CheckMissingTypeEntry:        check.SeverityError,
	CheckMissingType:             check.SeverityError,
	CheckBadType:                 check.SeverityError,
	CheckMissingTagEntry:         check.SeverityError,
	CheckMissingTag:              check.SeverityError,
	CheckBadTagName:              check.SeverityInfo,
	CheckMissingTaggerEntry:      check.SeverityInfo,
	CheckBadGpgsig:               check.SeverityError,
	CheckBadHeaderContinuation:   check.SeverityError,
})

// Catalog returns the built-in object validation check catalog.
func Catalog() *check.Catalog {
	return objectCatalog
}

// DefaultCheckSeverity returns the native default severity for id, and whether id is known.
func DefaultCheckSeverity(id check.ID) (check.Severity, bool) {
	return objectCatalog.DefaultSeverity(id)
}

// CheckFinding carries a single diagnostic finding produced by an object check.
type CheckFinding struct {
	Check                              check.ID
	DefaultSeverity, EffectiveSeverity check.Severity
	Field, Detail                      string
	Offset                             uint64
}

// InvalidObjectError reports that an object failed a validation check.
type InvalidObjectError struct {
	ID                             object.ID
	Check, Field, Severity, Detail string
	Offset                         uint64
	Findings                       []CheckFinding
}

// Kind returns [object.ErrInvalidObject], or "" when e is nil.
func (e *InvalidObjectError) Kind() object.ErrorKind {
	if e == nil {
		return ""
	}
	return object.ErrInvalidObject
}

// Error formats the invalid object error message.
func (e *InvalidObjectError) Error() string {
	if e == nil {
		return object.ErrInvalidObject.Error()
	}
	if e.Field != "" {
		return fmt.Sprintf("invalid object (%s on %s): %s", e.Check, e.Field, e.Detail)
	}
	return fmt.Sprintf("invalid object (%s): %s", e.Check, e.Detail)
}

// Is reports whether target matches [object.ErrInvalidObject].
func (e *InvalidObjectError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == object.ErrInvalidObject
}

// As populates target when target is a non-nil **[object.InvalidObjectError].
func (e *InvalidObjectError) As(target any) bool {
	if e == nil {
		return false
	}
	p, ok := target.(**object.InvalidObjectError)
	if !ok || p == nil {
		return false
	}
	*p = &object.InvalidObjectError{ID: e.ID, Check: e.Check, Field: e.Field, Offset: e.Offset, Detail: e.Detail}
	return true
}

// NewSingleInvalidError constructs an *InvalidObjectError carrying a single CheckFinding.
func NewSingleInvalidError(check check.ID, field string, offset uint64) *InvalidObjectError {
	sev, _ := DefaultCheckSeverity(check)
	f := CheckFinding{Check: check, DefaultSeverity: sev, EffectiveSeverity: sev, Field: field, Offset: offset}
	return &InvalidObjectError{Check: string(check), Field: field, Severity: string(sev), Offset: offset, Findings: []CheckFinding{f}}
}
