package submodule

import (
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// Choice holds the effective local configuration overrides and active decision
// resolved for a declared submodule.
//
// Update and Ignore use the zero values of [UpdateStrategy] and [IgnoreMode]
// (where Valid == false) when unset.
type Choice struct {
	Name                string
	Active              bool
	HasActive           bool
	URL                 string
	URLOrigin           urlpolicy.Origin
	HasURL              bool
	HasConfiguredURL    bool
	Update              UpdateStrategy
	HasConfiguredUpdate bool
	Ignore              IgnoreMode
	Branch              string
	HasBranch           bool
	HasConfiguredBranch bool
	RecommendShallow    bool
	HasRecommendShallow bool
	FetchRecurse        FetchRecurseMode
}

// LayoutFlags reports effective repository-layout flags governing submodule
// storage and path matching.
type LayoutFlags struct {
	SubmodulePathConfig bool
	WorktreeConfig      bool
	IgnoreCase          bool
}

// DefaultRemoteInfo describes the parent repository's resolved default remote
// for relative submodule URL resolution.
type DefaultRemoteInfo struct {
	Name      string
	URL       opt.Val[string]
	URLOrigin urlpolicy.Origin
}

// GitDirMapping holds a resolved `submodule.<name>.gitdir` configuration entry
// and its provenance.
type GitDirMapping struct {
	Mapping   string
	URLOrigin urlpolicy.Origin
}

// ValuesPatch specifies an atomic mutation of `submodule.<name>.*` keys in
// parent repository or worktree configuration.
type ValuesPatch struct {
	Name          string
	WorktreeScope bool
	URL           opt.Val[string]
	Update        opt.Val[UpdateStrategy]
	Active        opt.Toggle
	GitDir        opt.Val[string]
	WaitBound     time.Duration
}
