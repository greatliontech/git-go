// Package settings defines backend-agnostic repository configuration
// snapshots, policy enums, reference sort criteria, and mutation requests
// shared between configuration translators and porcelain operations, decoupled
// from .gitconfig files and OS directory paths.
package settings

import (
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/reference"
)

// AutoMergePolicy classifies automatic upstream tracking setup policies.
type AutoMergePolicy uint8

const (
	// AutoMergeDefault defers to configured branch auto-setup merge policy
	// (defaulting to [AutoMergeTrue] when unconfigured).
	AutoMergeDefault AutoMergePolicy = iota
	// AutoMergeFalse disables automatic upstream tracking configuration.
	AutoMergeFalse
	// AutoMergeTrue configures upstream tracking when branching from a remote-tracking branch.
	AutoMergeTrue
	// AutoMergeAlways configures upstream tracking when branching from either a local or remote-tracking branch.
	AutoMergeAlways
	// AutoMergeSimple configures upstream tracking only when branching from a same-named remote-tracking branch.
	AutoMergeSimple
	// AutoMergeInherit copies the upstream tracking configuration of the starting branch.
	AutoMergeInherit
)

// Valid reports whether p is a defined [AutoMergePolicy].
func (p AutoMergePolicy) Valid() bool {
	return p <= AutoMergeInherit
}

// String returns the canonical token for p.
func (p AutoMergePolicy) String() string {
	switch p {
	case AutoMergeDefault:
		return "default"
	case AutoMergeFalse:
		return "false"
	case AutoMergeTrue:
		return "true"
	case AutoMergeAlways:
		return "always"
	case AutoMergeSimple:
		return "simple"
	case AutoMergeInherit:
		return "inherit"
	default:
		return fmt.Sprintf("AutoMergePolicy(%d)", uint8(p))
	}
}

// ParseAutoMergePolicy parses an auto-setup-merge configuration token or
// boolean into an [AutoMergePolicy].
func ParseAutoMergePolicy(raw string, valueless bool) (AutoMergePolicy, bool) {
	if valueless {
		return AutoMergeTrue, true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "always":
		return AutoMergeAlways, true
	case "inherit":
		return AutoMergeInherit, true
	case "simple":
		return AutoMergeSimple, true
	}
	if b, ok := config.ParseBool(raw, false); ok {
		if b {
			return AutoMergeTrue, true
		}
		return AutoMergeFalse, true
	}
	return AutoMergeDefault, false
}

// AutoRebasePolicy classifies automatic rebase-on-pull setup policies when
// configuring branch upstream tracking.
type AutoRebasePolicy uint8

const (
	// AutoRebaseDefault defers to configured branch auto-setup rebase policy
	// (defaulting to [AutoRebaseNever] when unconfigured).
	AutoRebaseDefault AutoRebasePolicy = iota
	// AutoRebaseNever leaves `branch.<name>.rebase` unconfigured when setting upstream tracking.
	AutoRebaseNever
	// AutoRebaseLocal sets `branch.<name>.rebase = true` when tracking a local branch.
	AutoRebaseLocal
	// AutoRebaseRemote sets `branch.<name>.rebase = true` when tracking a remote-tracking branch.
	AutoRebaseRemote
	// AutoRebaseAlways sets `branch.<name>.rebase = true` for both local and remote-tracking upstreams.
	AutoRebaseAlways
)

// Valid reports whether p is a defined [AutoRebasePolicy].
func (p AutoRebasePolicy) Valid() bool {
	return p <= AutoRebaseAlways
}

// String returns the canonical token for p.
func (p AutoRebasePolicy) String() string {
	switch p {
	case AutoRebaseDefault:
		return "default"
	case AutoRebaseNever:
		return "never"
	case AutoRebaseLocal:
		return "local"
	case AutoRebaseRemote:
		return "remote"
	case AutoRebaseAlways:
		return "always"
	default:
		return fmt.Sprintf("AutoRebasePolicy(%d)", uint8(p))
	}
}

// ParseAutoRebasePolicy parses an auto-setup-rebase token into an
// [AutoRebasePolicy].
func ParseAutoRebasePolicy(raw string, valueless bool) (AutoRebasePolicy, bool) {
	if valueless {
		return AutoRebaseDefault, false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "never":
		return AutoRebaseNever, true
	case "local":
		return AutoRebaseLocal, true
	case "remote":
		return AutoRebaseRemote, true
	case "always":
		return AutoRebaseAlways, true
	default:
		return AutoRebaseDefault, false
	}
}

// ShouldSetupRebase reports whether `rebase = true` should be configured when
// setting up upstream tracking for a local (`isRemote == false`) or remote
// (`isRemote == true`) upstream.
func (p AutoRebasePolicy) ShouldSetupRebase(isRemote bool) bool {
	switch p {
	case AutoRebaseLocal:
		return !isRemote
	case AutoRebaseRemote:
		return isRemote
	case AutoRebaseAlways:
		return true
	default:
		return false
	}
}

// PullRebaseMode classifies pull rebase integration policy.
type PullRebaseMode uint8

const (
	// PullRebaseFalse integrates upstream changes via merge rather than rebase.
	PullRebaseFalse PullRebaseMode = iota
	// PullRebaseTrue rebases local commits onto the fetched upstream tip.
	PullRebaseTrue
	// PullRebaseMerges rebases while preserving local merge topology (`--rebase-merges`).
	PullRebaseMerges
	// PullRebaseInteractive selects interactive rebase integration during pull.
	PullRebaseInteractive
)

// Valid reports whether m is a defined [PullRebaseMode].
func (m PullRebaseMode) Valid() bool {
	return m <= PullRebaseInteractive
}

// String returns `"false"`, `"true"`, `"merges"`, or `"interactive"`.
func (m PullRebaseMode) String() string {
	switch m {
	case PullRebaseFalse:
		return "false"
	case PullRebaseTrue:
		return "true"
	case PullRebaseMerges:
		return "merges"
	case PullRebaseInteractive:
		return "interactive"
	default:
		return fmt.Sprintf("PullRebaseMode(%d)", uint8(m))
	}
}

// ParsePullRebaseMode parses a pull/branch rebase token or boolean into a
// [PullRebaseMode].
func ParsePullRebaseMode(raw string, valueless bool) (PullRebaseMode, bool) {
	if valueless {
		return PullRebaseTrue, true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "merges", "r":
		return PullRebaseMerges, true
	case "interactive", "i":
		return PullRebaseInteractive, true
	}
	if b, ok := config.ParseBool(raw, false); ok {
		if b {
			return PullRebaseTrue, true
		}
		return PullRebaseFalse, true
	}
	return PullRebaseFalse, false
}

// BranchSettings holds translated branch tracking, deletion opt-out, and
// reference sort defaults.
type BranchSettings struct {
	AutoMerge           AutoMergePolicy
	AutoRebase          AutoRebasePolicy
	BranchSort          []SortKey
	TagSort             []SortKey
	VersionSortSuffixes []string
	DeleteMergedOptOut  map[string]bool
}

// BranchTrackingInfo describes configured and resolved upstream/push tracking
// metadata for a local branch.
type BranchTrackingInfo struct {
	RemoteName       string
	MergeRefs        []reference.Name
	RebaseMode       PullRebaseMode
	HasRebaseMode    bool
	UpstreamRef      reference.Name
	HasTracking      bool
	PushesToUpstream bool
}

// RemoteTrackingMatch pairs a configured remote name with the remote source
// reference mapped to a local remote-tracking reference.
type RemoteTrackingMatch struct {
	RemoteName string
	SourceRef  reference.Name
}

// SetBranchTrackingRequest specifies an atomic branch upstream tracking edit.
type SetBranchTrackingRequest struct {
	Branch     string
	RemoteName string
	MergeRefs  []reference.Name
	SetRebase  bool
	WaitBound  time.Duration
}

// ProposedBranchTracking records computed branch upstream tracking settings
// alongside whether they were persisted to a backing ConfigStore.
type ProposedBranchTracking struct {
	Branch    string
	Remote    string
	MergeRefs []reference.Name
	Rebase    bool
	Applied   bool
}

// CheckoutRemoteCandidate pairs a remote name with its local remote-tracking
// reference matched during DWIM branch checkout guessing.
type CheckoutRemoteCandidate struct {
	RemoteName  string
	TrackingRef reference.Name
}

// CheckoutRemoteGuess holds resolved checkout remote-branch guessing settings
// and matched remote-tracking candidates.
type CheckoutRemoteGuess struct {
	Guess             bool
	DefaultRemote     string
	RecurseSubmodules bool
	Candidates        []CheckoutRemoteCandidate
}
