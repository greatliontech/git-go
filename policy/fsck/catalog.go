package fsck

import (
	"maps"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

// Contextual repository metadata check identifiers evaluated across reachable
// or enumerated `.gitmodules` and `.gitattributes` tree entries.
const (
	CheckGitattributesBlob       check.ID = "gitattributesBlob"
	CheckGitattributesLarge      check.ID = "gitattributesLarge"
	CheckGitattributesLineLength check.ID = "gitattributesLineLength"
	CheckGitattributesMissing    check.ID = "gitattributesMissing"
	CheckGitmodulesBlob          check.ID = "gitmodulesBlob"
	CheckGitmodulesLarge         check.ID = "gitmodulesLarge"
	CheckGitmodulesMissing       check.ID = "gitmodulesMissing"
	CheckGitmodulesName          check.ID = "gitmodulesName"
	CheckGitmodulesParse         check.ID = "gitmodulesParse"
	CheckGitmodulesPath          check.ID = "gitmodulesPath"
	CheckGitmodulesUpdate        check.ID = "gitmodulesUpdate"
	CheckGitmodulesURL           check.ID = "gitmodulesUrl"
)

var (
	metadataCatalog = check.MustCatalog(map[check.ID]check.Severity{
		CheckGitattributesBlob:       check.SeverityError,
		CheckGitattributesLarge:      check.SeverityError,
		CheckGitattributesLineLength: check.SeverityError,
		CheckGitattributesMissing:    check.SeverityError,
		CheckGitmodulesBlob:          check.SeverityError,
		CheckGitmodulesLarge:         check.SeverityError,
		CheckGitmodulesMissing:       check.SeverityError,
		CheckGitmodulesName:          check.SeverityError,
		CheckGitmodulesParse:         check.SeverityInfo,
		CheckGitmodulesPath:          check.SeverityError,
		CheckGitmodulesUpdate:        check.SeverityError,
		CheckGitmodulesURL:           check.SeverityError,
	})

	unifiedCatalog = mustMergeUnifiedCatalog()
)

func mustMergeUnifiedCatalog() *check.Catalog {
	cat, err := check.MergeCatalogs(
		objpolicy.Catalog(),
		RefCatalog(),
		metadataCatalog,
	)
	if err != nil {
		panic(err)
	}
	return cat
}

// MetadataCatalog returns the immutable 12-check catalog of contextual
// `.gitmodules` and `.gitattributes` integrity checks.
func MetadataCatalog() *check.Catalog {
	return metadataCatalog
}

// Catalog returns the immutable 76-check unified integrity catalog combining
// [objpolicy.Catalog] (48 raw object checks), [RefCatalog] (16 reference
// checks), and [MetadataCatalog] (12 contextual metadata checks).
func Catalog() *check.Catalog {
	return unifiedCatalog
}

// DefaultSeverity returns the native default [check.Severity] for id in
// [Catalog].
func DefaultSeverity(id check.ID) (check.Severity, bool) {
	return unifiedCatalog.DefaultSeverity(id)
}

// IsFatalCheck reports whether id has native fatal classification that refuses
// severity demotion (`nulInHeader` or `unterminatedHeader`).
func IsFatalCheck(id check.ID) bool {
	sev, ok := unifiedCatalog.DefaultSeverity(id)
	return ok && sev == check.SeverityFatal
}

// LookupCheckIDCaseInsensitive resolves name case-insensitively against the
// 76-ID unified [Catalog] and returns its canonical camelCase [check.ID].
func LookupCheckIDCaseInsensitive(name string) (check.ID, bool) {
	if name == "" {
		return "", false
	}
	for _, id := range unifiedCatalog.IDs() {
		if strings.EqualFold(string(id), name) {
			return id, true
		}
	}
	return "", false
}

// DiagnosticCategory classifies integrity findings, separating message-ID-based
// native checks from structural, link, reference-target, history, index, and
// accelerator diagnostics that do not carry a native fsck message ID.
type DiagnosticCategory string

const (
	// CategoryNativeCheck classifies findings reported under a cataloged native check ID.
	CategoryNativeCheck DiagnosticCategory = "native-check"
	// CategoryHashMismatch classifies objects or streams whose content digest disagrees with their expected ID.
	CategoryHashMismatch DiagnosticCategory = "hash-mismatch"
	// CategoryCorruptObject classifies unreadable or structurally corrupt loose or packed objects.
	CategoryCorruptObject DiagnosticCategory = "corrupt-object"
	// CategoryBrokenLink classifies object links pointing to missing or unreachable targets.
	CategoryBrokenLink DiagnosticCategory = "broken-link"
	// CategoryMissing classifies expected objects that are absent from the object store.
	CategoryMissing DiagnosticCategory = "missing"
	// CategoryWrongTypeInLink classifies object links whose target has a different object kind than required.
	CategoryWrongTypeInLink DiagnosticCategory = "wrong-type"
	// CategoryInvalidRefTarget classifies malformed, non-commit branch, or missing reference targets.
	CategoryInvalidRefTarget DiagnosticCategory = "invalid-ref-target"
	// CategoryCorruptHistory classifies structurally malformed reflog streams or records.
	CategoryCorruptHistory DiagnosticCategory = "corrupt-history"
	// CategoryInvalidHistoryRef classifies reflog records referencing invalid or corrupt object IDs.
	CategoryInvalidHistoryRef DiagnosticCategory = "invalid-history-entry"
	// CategoryIndexDamage classifies corrupt or inconsistent staging index entries or extensions.
	CategoryIndexDamage DiagnosticCategory = "index-damage"
	// CategoryPackIndexDamage classifies corrupt or inconsistent `.idx` or `.rev` pack metadata.
	CategoryPackIndexDamage DiagnosticCategory = "pack-index-damage"
	// CategoryMIDXDamage classifies corrupt or inconsistent multi-pack index files or chains.
	CategoryMIDXDamage DiagnosticCategory = "midx-damage"
	// CategoryCommitGraphDamage classifies corrupt or inconsistent commit-graph layers.
	CategoryCommitGraphDamage DiagnosticCategory = "commit-graph-damage"
	// CategoryBitmapDamage classifies corrupt or inconsistent reachability bitmap sidecars.
	CategoryBitmapDamage DiagnosticCategory = "bitmap-damage"
)

// SourceScope identifies whether an object source or sidecar belongs to the
// repository's own object store or a borrowed alternate source.
type SourceScope string

const (
	// SourceLocal identifies the repository's primary object store.
	SourceLocal SourceScope = "local"
	// SourceAlternate identifies a borrowed alternate object store.
	SourceAlternate SourceScope = "alternate"
)

// SubjectKind identifies the repository component a [Finding] concerns.
type SubjectKind string

const (
	// SubjectObject indicates that a finding concerns a Git object.
	SubjectObject SubjectKind = "object"
	// SubjectReference indicates that a finding concerns a reference.
	SubjectReference SubjectKind = "reference"
	// SubjectHistory indicates that a finding concerns a reflog history stream.
	SubjectHistory SubjectKind = "history"
	// SubjectIndex indicates that a finding concerns a staging index.
	SubjectIndex SubjectKind = "index"
	// SubjectPackIndex indicates that a finding concerns a pack index or reverse index.
	SubjectPackIndex SubjectKind = "pack-index"
	// SubjectMIDX indicates that a finding concerns a multi-pack index.
	SubjectMIDX SubjectKind = "midx"
	// SubjectCommitGraph indicates that a finding concerns a commit-graph file or chain.
	SubjectCommitGraph SubjectKind = "commit-graph"
	// SubjectBitmap indicates that a finding concerns a reachability bitmap file.
	SubjectBitmap SubjectKind = "bitmap"
)

// Finding records a single typed integrity violation together with its native
// check ID (when applicable), diagnostic category, default and effective
// severities, provenance, and structured evidence.
type Finding struct {
	Category          DiagnosticCategory
	Check             check.ID
	DefaultSeverity   check.Severity
	EffectiveSeverity check.Severity
	Subject           SubjectKind
	Source            SourceScope
	AlternateIndex    int

	ObjectID     object.ID
	ObjectName   string
	SourceID     object.ID
	SourceKind   object.Kind
	ExpectedKind object.Kind
	ActualKind   object.Kind
	DeclaredType string

	RefName   string
	View      string
	EntryName string
	IndexPath string
	FilePath  string
	Offset    uint64
	HasOffset bool
	Line      int
	Record    int

	SubCheck string
	Expected string
	Observed string
	Detail   string
}

// PhaseKind names an examination phase tracked in [Report.Phases].
type PhaseKind string

const (
	// PhaseObjectEnumeration enumerates candidate objects across local and alternate stores.
	PhaseObjectEnumeration PhaseKind = "object-enumeration"
	// PhasePhysicalCopies verifies physical loose and packed object representations.
	PhasePhysicalCopies PhaseKind = "physical-copies"
	// PhaseObjectIdentity verifies object cryptographic digests against stored identifiers.
	PhaseObjectIdentity PhaseKind = "object-identity"
	// PhaseObjectContent validates parsed object syntax and policy checks.
	PhaseObjectContent PhaseKind = "object-content"
	// PhaseMetadataContext evaluates queued `.gitmodules` and `.gitattributes` blobs referenced by trees.
	PhaseMetadataContext PhaseKind = "metadata-context"
	// PhaseReferences validates direct and symbolic references and their targets.
	PhaseReferences PhaseKind = "references"
	// PhaseHistory validates reflog history records and referenced objects.
	PhaseHistory PhaseKind = "history"
	// PhaseIndexes validates staging index entries and extensions.
	PhaseIndexes PhaseKind = "indexes"
	// PhaseConnectivity verifies full object graph reachability and link types.
	PhaseConnectivity PhaseKind = "connectivity"
	// PhaseMultiPackIndex verifies multi-pack index consistency against underlying packs.
	PhaseMultiPackIndex PhaseKind = "multi-pack-index"
	// PhaseCommitGraph verifies commit-graph records against canonical commit objects.
	PhaseCommitGraph PhaseKind = "commit-graph"
	// PhaseBitmaps verifies reachability bitmaps against the object graph.
	PhaseBitmaps PhaseKind = "bitmaps"
)

// PhaseStatus records whether a [PhaseKind] completed, was omitted by caller
// options, was absent (optional MIDX/graph/bitmap not present), was blocked by
// upstream data damage, or was interrupted by cancellation or operational error.
type PhaseStatus string

const (
	// PhaseCompleted indicates that the examination phase ran to completion.
	PhaseCompleted PhaseStatus = "completed"
	// PhaseOmitted indicates that the caller disabled the examination phase.
	PhaseOmitted PhaseStatus = "omitted"
	// PhaseAbsent indicates that the optional component targeted by the phase was not present.
	PhaseAbsent PhaseStatus = "absent"
	// PhaseBlocked indicates that prerequisite data damage prevented the phase from running safely.
	PhaseBlocked PhaseStatus = "blocked"
	// PhaseInterrupted indicates that cancellation or an operational failure stopped the phase early.
	PhaseInterrupted PhaseStatus = "interrupted"
)

// CheckPhase records the outcome of one [PhaseKind].
type CheckPhase struct {
	Phase  PhaseKind
	Status PhaseStatus
	Detail string
}

// MetadataKind identifies whether a queued contextual tree entry targets
// `.gitmodules` or `.gitattributes`.
type MetadataKind string

const (
	// MetadataGitmodules identifies a `.gitmodules` blob target.
	MetadataGitmodules MetadataKind = "gitmodules"
	// MetadataGitattributes identifies a `.gitattributes` blob target.
	MetadataGitattributes MetadataKind = "gitattributes"
)

// MetadataTarget records a non-symlink `.gitmodules` or `.gitattributes` tree
// entry encountered during content checking and whether its target blob was
// evaluated.
type MetadataTarget struct {
	Kind      MetadataKind
	TargetID  object.ID
	TreeID    object.ID
	EntryName string
	Mode      object.Mode
	Evaluated bool
}

// UnbornReference records an admitted symbolic reference whose target does not
// currently exist.
type UnbornReference struct {
	RefName string
	Target  string
	View    string
}

// PromisedObservation records a locally absent object whose absence is
// permitted by active promisor configuration.
type PromisedObservation struct {
	ObjectID     object.ID
	ExpectedKind object.Kind
	SourceID     object.ID
	RefName      string
	IndexPath    string
	View         string
}

// DanglingObject records an unreachable held object with zero incoming links
// from any held object in the checked graph.
type DanglingObject struct {
	ID   object.ID
	Kind object.Kind
	Name string
}

// UnreachableObject records a held object outside the selected reachability
// roots' closure.
type UnreachableObject struct {
	ID   object.ID
	Kind object.Kind
	Name string
}

// ObjectProvenance records a reachability name expression alongside an
// [object.ID] without substituting for its identity.
type ObjectProvenance struct {
	ID         object.ID
	Root       string
	Expression string
}

// TagRecord records an examined annotated tag and its declared target.
type TagRecord struct {
	TagID      object.ID
	TagName    string
	TargetID   object.ID
	TargetKind object.Kind
	ObjectName string
}

// RootCommitRecord records an examined parentless commit.
type RootCommitRecord struct {
	CommitID   object.ID
	ObjectName string
}

// SourceSummary records per-source examination counts and optional accelerator
// availability across local and included alternate sources.
type SourceSummary struct {
	Scope             SourceScope
	AlternateIndex    int
	EnumeratedObjects int
	CheckedPacks      []string
	CheckedLoose      []string
	MIDXStatus        PhaseStatus
	CommitGraphStatus PhaseStatus
	BitmapStatus      PhaseStatus
}

// Report holds the immutable results, coverage phases, exclusions, and benign
// observations produced by [Check], [CheckObjects], or [CheckRepository].
type Report struct {
	Format   object.Format
	Findings []Finding
	Phases   []CheckPhase
	Sources  []SourceSummary

	CheckedObjects         []object.ID
	SkippedObjects         []object.ID
	ExcludedSkipSet        []object.ID
	ConcurrentReplacements []string

	QueuedMetadata      []MetadataTarget
	UnbornRefs          []UnbornReference
	Promised            []PromisedObservation
	NoDefaultRefsNotice bool

	// VerifiedDangling holds all dangling objects established when connectivity
	// dangling evaluation ran, independent of presentation toggles such as
	// ReportDangling or ReportUnreachable.
	VerifiedDangling []DanglingObject
	Dangling         []DanglingObject
	Unreachable      []UnreachableObject
	ObjectNames      map[object.ID]ObjectProvenance
	Tags             []TagRecord
	RootCommits      []RootCommitRecord
}

// Clean reports whether at least one requested examination phase completed, no
// phase was blocked by damage or interrupted, no object checks were suppressed
// by SkipIDs, and no integrity findings were recorded. A zero-value Report is
// never Clean.
func (r Report) Clean() bool {
	if len(r.Phases) == 0 || len(r.Findings) > 0 || len(r.SkippedObjects) > 0 {
		return false
	}
	hasActive := false
	for _, p := range r.Phases {
		switch p.Status {
		case PhaseCompleted, PhaseAbsent:
			hasActive = true
		case PhaseOmitted:
		default:
			return false
		}
	}
	return hasActive
}

// HasErrors reports whether r contains any finding whose effective severity is
// [check.SeverityError] or [check.SeverityFatal].
func (r Report) HasErrors() bool {
	for _, f := range r.Findings {
		if f.EffectiveSeverity == check.SeverityError || f.EffectiveSeverity == check.SeverityFatal {
			return true
		}
	}
	return false
}

// FindingsFor returns all findings in r with Check == id.
func (r Report) FindingsFor(id check.ID) []Finding {
	var out []Finding
	for _, f := range r.Findings {
		if f.Check == id {
			out = append(out, f)
		}
	}
	return out
}

// FindingsByCategory returns all findings in r with Category == cat.
func (r Report) FindingsByCategory(cat DiagnosticCategory) []Finding {
	var out []Finding
	for _, f := range r.Findings {
		if f.Category == cat {
			out = append(out, f)
		}
	}
	return out
}

// Clone returns a deep copy of r with independent backing slices and maps.
func (r Report) Clone() Report {
	cp := r
	cp.Findings = slices.Clone(r.Findings)
	cp.Phases = slices.Clone(r.Phases)
	if len(r.Sources) > 0 {
		cp.Sources = make([]SourceSummary, len(r.Sources))
		for i, s := range r.Sources {
			s.CheckedPacks = slices.Clone(s.CheckedPacks)
			s.CheckedLoose = slices.Clone(s.CheckedLoose)
			cp.Sources[i] = s
		}
	}
	cp.CheckedObjects = slices.Clone(r.CheckedObjects)
	cp.SkippedObjects = slices.Clone(r.SkippedObjects)
	cp.ExcludedSkipSet = slices.Clone(r.ExcludedSkipSet)
	cp.ConcurrentReplacements = slices.Clone(r.ConcurrentReplacements)
	cp.QueuedMetadata = slices.Clone(r.QueuedMetadata)
	cp.UnbornRefs = slices.Clone(r.UnbornRefs)
	cp.Promised = slices.Clone(r.Promised)
	cp.VerifiedDangling = slices.Clone(r.VerifiedDangling)
	cp.Dangling = slices.Clone(r.Dangling)
	cp.Unreachable = slices.Clone(r.Unreachable)
	cp.ObjectNames = maps.Clone(r.ObjectNames)
	cp.Tags = slices.Clone(r.Tags)
	cp.RootCommits = slices.Clone(r.RootCommits)
	return cp
}
