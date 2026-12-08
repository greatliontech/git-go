package settings

import (
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// FastForwardMode classifies `pull.ff` / `merge.ff` fast-forward policies
// without coupling package settings to [github.com/greatliontech/git-go/worktree].
type FastForwardMode uint8

const (
	// FFAllow (the zero value) fast-forwards when possible and otherwise
	// creates a merge commit.
	FFAllow FastForwardMode = 0
	// FFNo forbids fast-forwarding even when HEAD is an ancestor of the merged head.
	FFNo FastForwardMode = 1
	// FFOnly refuses the merge unless HEAD can fast-forward cleanly.
	FFOnly FastForwardMode = 2
)

// Valid reports whether m is a defined [FastForwardMode].
func (m FastForwardMode) Valid() bool {
	return m <= FFOnly
}

// String returns the canonical fast-forward mode label.
func (m FastForwardMode) String() string {
	switch m {
	case FFAllow:
		return "allow"
	case FFNo:
		return "no"
	case FFOnly:
		return "only"
	default:
		return fmt.Sprintf("fast-forward-mode(%d)", uint8(m))
	}
}

// FetchRecurseMode classifies `fetch.recurseSubmodules` and
// `submodule.recurse` settings without coupling package settings to
// [github.com/greatliontech/git-go/rules/submodule].
type FetchRecurseMode uint8

const (
	// FetchRecurseOff disables recursive fetch for submodules.
	FetchRecurseOff FetchRecurseMode = iota + 1
	// FetchRecurseOnDemand fetches submodules only when superproject gitlinks change.
	FetchRecurseOnDemand
	// FetchRecurseOn always fetches submodules during recursive fetch.
	FetchRecurseOn
)

// Valid reports whether m is a defined non-zero [FetchRecurseMode].
func (m FetchRecurseMode) Valid() bool {
	return m >= FetchRecurseOff && m <= FetchRecurseOn
}

// String returns the canonical fetch-recurse mode label, or "unset" for zero.
func (m FetchRecurseMode) String() string {
	switch m {
	case 0:
		return "unset"
	case FetchRecurseOff:
		return "off"
	case FetchRecurseOnDemand:
		return "on-demand"
	case FetchRecurseOn:
		return "on"
	default:
		return fmt.Sprintf("fetch-recurse-mode(%d)", uint8(m))
	}
}

// PushDefaultMode classifies `push.default` behavior.
type PushDefaultMode uint8

const (
	// PushDefaultSimple pushes the current branch to a same-named upstream or same-named remote branch.
	PushDefaultSimple PushDefaultMode = iota
	// PushDefaultNothing refuses push unless an explicit refspec is provided.
	PushDefaultNothing
	// PushDefaultMatching pushes all local branches having same-named counterparts on the remote.
	PushDefaultMatching
	// PushDefaultCurrent pushes the current branch to a remote branch of the same name.
	PushDefaultCurrent
	// PushDefaultUpstream pushes the current branch to its configured upstream branch.
	PushDefaultUpstream
)

// Valid reports whether m is a defined [PushDefaultMode].
func (m PushDefaultMode) Valid() bool {
	return m <= PushDefaultUpstream
}

// String returns the canonical token for m.
func (m PushDefaultMode) String() string {
	switch m {
	case PushDefaultSimple:
		return "simple"
	case PushDefaultNothing:
		return "nothing"
	case PushDefaultMatching:
		return "matching"
	case PushDefaultCurrent:
		return "current"
	case PushDefaultUpstream:
		return "upstream"
	default:
		return fmt.Sprintf("PushDefaultMode(%d)", uint8(m))
	}
}

// ParsePushDefaultMode parses a `push.default` token into a [PushDefaultMode].
func ParsePushDefaultMode(raw string) (PushDefaultMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "simple":
		return PushDefaultSimple, true
	case "nothing":
		return PushDefaultNothing, true
	case "matching":
		return PushDefaultMatching, true
	case "current":
		return PushDefaultCurrent, true
	case "upstream", "tracking":
		return PushDefaultUpstream, true
	default:
		return PushDefaultSimple, false
	}
}

// TagFollowMode classifies tag-following selection during fetch or clone.
type TagFollowMode uint8

const (
	// TagsAuto automatically fetches tags that point to fetched objects.
	TagsAuto TagFollowMode = iota
	// TagsNone disables automatic tag following during fetch.
	TagsNone
	// TagsAll fetches all tags under `refs/tags/*` from the remote.
	TagsAll
)

// Valid reports whether m is a defined [TagFollowMode].
func (m TagFollowMode) Valid() bool {
	return m <= TagsAll
}

// String returns `"auto"`, `"none"`, or `"all"`.
func (m TagFollowMode) String() string {
	switch m {
	case TagsAuto:
		return "auto"
	case TagsNone:
		return "none"
	case TagsAll:
		return "all"
	default:
		return fmt.Sprintf("TagFollowMode(%d)", uint8(m))
	}
}

// FollowRemoteHeadMode classifies how `refs/remotes/<name>/HEAD` is managed
// during fetch.
type FollowRemoteHeadMode uint8

const (
	// FollowRemoteHeadCreate creates `refs/remotes/<name>/HEAD` when absent without overwriting an existing target.
	FollowRemoteHeadCreate FollowRemoteHeadMode = iota
	// FollowRemoteHeadWarn creates `refs/remotes/<name>/HEAD` when absent and warns if an existing target differs.
	FollowRemoteHeadWarn
	// FollowRemoteHeadAlways creates or updates `refs/remotes/<name>/HEAD` to match the remote's `HEAD`.
	FollowRemoteHeadAlways
	// FollowRemoteHeadNever leaves `refs/remotes/<name>/HEAD` untouched during fetch.
	FollowRemoteHeadNever
)

// Valid reports whether m is a defined [FollowRemoteHeadMode].
func (m FollowRemoteHeadMode) Valid() bool {
	return m <= FollowRemoteHeadNever
}

// String returns `"create"`, `"warn"`, `"always"`, or `"never"`.
func (m FollowRemoteHeadMode) String() string {
	switch m {
	case FollowRemoteHeadCreate:
		return "create"
	case FollowRemoteHeadWarn:
		return "warn"
	case FollowRemoteHeadAlways:
		return "always"
	case FollowRemoteHeadNever:
		return "never"
	default:
		return fmt.Sprintf("FollowRemoteHeadMode(%d)", uint8(m))
	}
}

// OperandSourceKind identifies how a remote operand was resolved.
type OperandSourceKind uint8

const (
	// OperandDirectURL indicates an operand interpreted directly as an anonymous remote URL.
	OperandDirectURL OperandSourceKind = iota
	// OperandConfiguredRemote indicates an operand resolved from a `[remote "<name>"]` configuration stanza.
	OperandConfiguredRemote
	// OperandLegacyRemotesFile indicates an operand resolved from a legacy `<gitdir>/remotes/<name>` file.
	OperandLegacyRemotesFile
	// OperandLegacyBranchesFile indicates an operand resolved from a legacy `<gitdir>/branches/<name>` file.
	OperandLegacyBranchesFile
)

// Valid reports whether k is a defined [OperandSourceKind].
func (k OperandSourceKind) Valid() bool {
	return k <= OperandLegacyBranchesFile
}

// String returns the canonical label of k.
func (k OperandSourceKind) String() string {
	switch k {
	case OperandDirectURL:
		return "url"
	case OperandConfiguredRemote:
		return "config"
	case OperandLegacyRemotesFile:
		return "remotes-file"
	case OperandLegacyBranchesFile:
		return "branches-file"
	default:
		return fmt.Sprintf("OperandSourceKind(%d)", uint8(k))
	}
}

// SubmodulePushMode classifies submodule push recursion.
type SubmodulePushMode uint8

const (
	// SubmodulePushNo ignores submodule commits during superproject push.
	SubmodulePushNo SubmodulePushMode = iota
	// SubmodulePushCheck verifies that all referenced submodule commits are already present on their remotes.
	SubmodulePushCheck
	// SubmodulePushOnDemand pushes unpushed submodule commits before pushing the superproject.
	SubmodulePushOnDemand
	// SubmodulePushOnly pushes required submodule commits without pushing the superproject itself.
	SubmodulePushOnly
)

// Valid reports whether m is a defined [SubmodulePushMode].
func (m SubmodulePushMode) Valid() bool {
	return m <= SubmodulePushOnly
}

// String returns `"no"`, `"check"`, `"on-demand"`, or `"only"`.
func (m SubmodulePushMode) String() string {
	switch m {
	case SubmodulePushNo:
		return "no"
	case SubmodulePushCheck:
		return "check"
	case SubmodulePushOnDemand:
		return "on-demand"
	case SubmodulePushOnly:
		return "only"
	default:
		return fmt.Sprintf("SubmodulePushMode(%d)", uint8(m))
	}
}

// ParseSubmodulePushMode parses a `push.recurseSubmodules` token or boolean.
func ParseSubmodulePushMode(raw string, valueless bool) (SubmodulePushMode, bool) {
	if valueless {
		return SubmodulePushNo, false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "check":
		return SubmodulePushCheck, true
	case "on-demand":
		return SubmodulePushOnDemand, true
	case "only":
		return SubmodulePushOnly, true
	}
	if b, ok := config.ParseBool(raw, false); ok && !b {
		return SubmodulePushNo, true
	}
	return SubmodulePushNo, false
}

// RemoteSummary describes one configured remote returned by remote listing.
type RemoteSummary struct {
	Name               string
	FetchURLs          []string
	PushURLs           []string
	PartialCloneFilter string
	SkipFetchAll       bool
}

// ResolvedRemoteOperand holds the resolved definition of a remote name, legacy
// remote file, or direct URL operand.
type ResolvedRemoteOperand struct {
	Name                string
	SourceKind          OperandSourceKind
	RawFetchURLs        []string
	EffectiveFetchURLs  []string
	EffectivePushURLs   []string
	FetchSpecs          []refspec.Spec
	PushSpecs           []refspec.Spec
	TagMode             TagFollowMode
	HasTagMode          bool
	Prune               bool
	HasPrune            bool
	PruneTags           bool
	HasPruneTags        bool
	Mirror              bool
	Promisor            bool
	PartialFilter       string
	FollowRemoteHead    FollowRemoteHeadMode
	FollowWarnBranch    string
	HasFollowRemoteHead bool
	ServerOptions       []string
	URLOrigin           urlpolicy.Origin
}

// FetchConfigSnapshot holds repository-level fetch settings translated from
// configuration.
type FetchConfigSnapshot struct {
	FetchAll             bool
	Parallel             int
	HasParallel          bool
	Prune                bool
	HasPrune             bool
	PruneTags            bool
	HasPruneTags         bool
	WriteCommitGraph     bool
	RecurseSubmodules    FetchRecurseMode
	HasRecurseSubmodules bool
	BundleURIEnabled     bool
	ConfiguredBundleURI  string
	SavedBundleToken     uint64
	HasSavedBundleToken  bool
	PromisorAccept       transport.PromisorAcceptOptions
	ConfiguredPromisors  []transport.ConfiguredPromisorRemote
	GCAutoPackLimitZero  bool
	MaintIncrRepackZero  bool
}

// FetchTransferConfigSnapshot holds wire-negotiation and incoming-object
// verification settings translated for fetch.
type FetchTransferConfigSnapshot struct {
	Negotiation         transport.NegotiationAlgorithm
	ServerOptions       []string
	NegotiationRestrict []string
	NegotiationInclude  []string
	KeepPack            bool
	UnpackLimit         int
	ShowForcedUpdates   bool
	EnableObjectCheck   bool
	ObjectCheck         transport.ArrivedObjectCheckOptions
}

// PullConfigSnapshot holds repository- and branch-level integration settings
// translated for pull.
type PullConfigSnapshot struct {
	RebaseMode              PullRebaseMode
	HasRebaseMode           bool
	PullFastForward         FastForwardMode
	HasPullFastForward      bool
	MergeFastForward        FastForwardMode
	HasMergeFastForward     bool
	Autostash               bool
	HasAutostash            bool
	MergeAutostash          bool
	RebaseAutostash         bool
	TwoheadStrategies       []string
	SequenceTwoheadStrategy string
	OctopusStrategies       []string
	BranchStrategies        []string
	BranchStrategyOptions   []string
	Squash                  bool
	HasSquash               bool
	Commit                  bool
	HasCommit               bool
	AllowUnrelated          bool
	Signoff                 bool
	HasSignoff              bool
	NoVerify                bool
	HasNoVerify             bool
	LogCount                int
	VerifySignatures        bool
	RecurseSubmodules       bool
}

// PushConfigSnapshot holds repository- and remote-level push settings
// translated from configuration.
type PushConfigSnapshot struct {
	PushDefault         PushDefaultMode
	FollowTags          bool
	SignMode            transport.PushCertSignMode
	PushOptions         []string
	ForceIfIncludes     bool
	UseBitmaps          bool
	RecurseSubmodules   SubmodulePushMode
	Negotiate           bool
	NegotiationRestrict []string
	NegotiationInclude  []string
	AutoSetupRemote     bool
}

// BranchTrackingMapSnapshot holds all branch remote/merge/rebase mappings and
// `remote.pushDefault` provenance for remote inspection and management.
type BranchTrackingMapSnapshot struct {
	BranchRemote      map[string]string
	BranchPushRemote  map[string]string
	BranchMerge       map[string][]reference.Name
	BranchRebase      map[string]PullRebaseMode
	PushDefaultRemote string
	PushDefaultScope  config.Scope
}

// WriteRemoteURLsRequest specifies an atomic update to a remote's fetch or push
// URL list.
type WriteRemoteURLsRequest struct {
	RemoteName string
	PushMode   bool
	ReplaceAll bool
	URLs       []string
	WaitBound  time.Duration
}

// AddRemoteConfigRequest specifies an atomic remote addition in configuration.
type AddRemoteConfigRequest struct {
	Name       string
	URL        string
	FetchSpecs []refspec.Spec
	PushMirror bool
	TagMode    opt.Val[TagFollowMode]
	WaitBound  time.Duration
}

// RenameRemoteConfigRequest specifies an atomic remote rename or legacy-file
// migration in configuration.
type RenameRemoteConfigRequest struct {
	OldName                  string
	NewName                  string
	IsLegacySelf             bool
	LegacyURLs               []string
	LegacyPushSpecs          []refspec.Spec
	LegacyFetchSpecs         []refspec.Spec
	RewrittenFetchSpecs      []refspec.Spec
	ReplaceFetch             bool
	UpdatedBranchRemotes     []string
	UpdatedBranchPushRemotes []string
	UpdateLocalPushDefault   bool
	WaitBound                time.Duration
}

// RemoveRemoteConfigRequest specifies an atomic remote removal in
// configuration.
type RemoveRemoteConfigRequest struct {
	Name                   string
	IsLegacyFile           bool
	ClearBranchRemotes     []string
	ClearBranchPushRemotes []string
	UnsetLocalPushDefault  bool
	WaitBound              time.Duration
}

// SetRemoteBranchesRequest specifies an atomic update to a remote's fetch
// refspec list.
type SetRemoteBranchesRequest struct {
	RemoteName string
	Specs      []refspec.Spec
	AppendMode bool
	WaitBound  time.Duration
}

// SetBranchUpstreamRequest specifies an atomic single-branch upstream edit
// written by fetch or push.
type SetBranchUpstreamRequest struct {
	Branch     string
	RemoteName string
	MergeRef   reference.Name
	WaitBound  time.Duration
}

// PromisorAndBundleEditRequest specifies atomic promisor-remote, partial-clone
// filter, and bundle-URI configuration edits after fetch.
type PromisorAndBundleEditRequest struct {
	PromisorEdits         []transport.ProposedPromisorEdit
	RegisterPartialRemote string
	PartialFilter         string
	BundleURI             string
	BundleCreationToken   opt.Val[uint64]
	WaitBound             time.Duration
}
