package remotesync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

// RemoteDescriptor describes one configured remote returned by [List].
type RemoteDescriptor struct {
	Name               string
	FetchURLs          []string
	PushURLs           []string
	PartialCloneFilter string
	SkipFetchAll       bool
}

// ListOptions configures [List].
type ListOptions struct {
	Config ConfigReader
}

// DefaultListOptions returns zero-initialized [ListOptions].
func DefaultListOptions() ListOptions {
	return ListOptions{}
}

// List returns structured remote descriptors in bytewise name order.
func List(ctx context.Context, target Target, opts ListOptions) ([]RemoteDescriptor, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in List is misuse")
	}
	if err := target.requireFormat("List"); err != nil {
		return nil, err
	}
	cfg, err := target.resolveConfigReader("List", opts.Config)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	summaries, err := cfg.ListRemotes(ctx, target.Format())
	if err != nil {
		return nil, err
	}
	out := make([]RemoteDescriptor, 0, len(summaries))
	for _, s := range summaries {
		out = append(out, RemoteDescriptor{
			Name:               s.Name,
			FetchURLs:          slices.Clone(s.FetchURLs),
			PushURLs:           slices.Clone(s.PushURLs),
			PartialCloneFilter: s.PartialCloneFilter,
			SkipFetchAll:       s.SkipFetchAll,
		})
	}
	return out, nil
}

// AddMirrorMode selects mirror setup during [Add].
type AddMirrorMode uint8

const (
	// AddMirrorNone configures standard remote-tracking fetch mappings without mirror mode.
	AddMirrorNone AddMirrorMode = iota
	// AddMirrorFetch configures a fetch mirror mapping all remote references 1:1 locally.
	AddMirrorFetch
	// AddMirrorPush configures the remote as a push mirror.
	AddMirrorPush
)

// Valid reports whether m is a defined [AddMirrorMode].
func (m AddMirrorMode) Valid() bool {
	return m <= AddMirrorPush
}

// String returns `"none"`, `"fetch"`, or `"push"`.
func (m AddMirrorMode) String() string {
	switch m {
	case AddMirrorNone:
		return "none"
	case AddMirrorFetch:
		return "fetch"
	case AddMirrorPush:
		return "push"
	default:
		return fmt.Sprintf("add-mirror-mode(%d)", uint8(m))
	}
}

// AddOptions configures [Add] using plain scalar toggles paired with
// [DefaultAddOptions].
type AddOptions struct {
	Config          ConfigStore
	Name            string
	URL             string
	TrackedBranches []string
	DefaultBranch   string
	Mirror          AddMirrorMode
	TagMode         settings.TagFollowMode
	ImmediateFetch  bool
	Dial            transport.DialOptions
	Peer            transport.Peer
	Committer       object.Identity
	LockWaitBound   time.Duration
	Events          EventSink
}

// DefaultAddOptions returns standard [AddOptions] initialized with
// [transport.DefaultDialOptions].
func DefaultAddOptions() AddOptions {
	return AddOptions{
		Dial: transport.DefaultDialOptions(),
	}
}

// AddResult summarizes the completed phases of [Add].
type AddResult struct {
	Name         string
	URL          string
	FetchSpecs   []string
	SymbolicHead reference.Name
	Fetch        *FetchResult
	Steps        []StepRecord
	Notices      []string
}

func validateRemoteNameForRefspec(op, optName, name string, format object.Format) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, ": \t\r\n\x00\\") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		return &InvalidOptionsError{
			Operation: op,
			Option:    optName,
			Value:     name,
			Reason:    "invalid remote name",
		}
	}
	probe := "+refs/heads/*:refs/remotes/" + name + "/*"
	if _, err := refspec.Parse(probe, refspec.ModeFetch, cmp.Or(format, object.SHA1)); err != nil {
		return &InvalidOptionsError{
			Operation: op,
			Option:    optName,
			Value:     name,
			Reason:    "remote name cannot form a valid fetch refspec",
			Cause:     err,
		}
	}
	return nil
}

// Add configures a new remote, optionally fetches it immediately, and
// optionally installs `refs/remotes/<Name>/HEAD`.
func Add(ctx context.Context, target Target, opts AddOptions) (AddResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Add is misuse")
	}
	if err := target.requireFormat("Add"); err != nil {
		return AddResult{}, err
	}
	cfg, err := target.resolveConfigStore("Add", opts.Config)
	if err != nil {
		return AddResult{}, err
	}
	if !opts.Mirror.Valid() {
		return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "Mirror", Value: opts.Mirror.String(), Reason: "unknown AddMirrorMode"}
	}
	if !opts.TagMode.Valid() {
		return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "TagMode", Reason: "unknown TagMode"}
	}
	if opts.LockWaitBound < 0 {
		return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if opts.URL == "" {
		return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "URL", Reason: "remote URL must not be empty"}
	}
	format := target.Format()
	if err := validateRemoteNameForRefspec("Add", "Name", opts.Name, format); err != nil {
		return AddResult{}, err
	}
	if opts.DefaultBranch != "" && opts.Mirror != AddMirrorNone {
		return AddResult{}, &InvalidOptionsError{
			Operation: "Add",
			Option:    "DefaultBranch",
			Reason:    "DefaultBranch symref setup cannot be combined with mirror mode",
		}
	}
	if len(opts.TrackedBranches) > 0 && opts.Mirror == AddMirrorPush {
		return AddResult{}, &InvalidOptionsError{
			Operation: "Add",
			Option:    "TrackedBranches",
			Reason:    "TrackedBranches cannot be combined with push-only mirror mode",
		}
	}
	var symHeadName, symHeadTarget reference.Name
	if opts.DefaultBranch != "" {
		var nErr error
		symHeadName, nErr = reference.NewName("refs/remotes/" + opts.Name + "/HEAD")
		if nErr != nil {
			return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "Name", Value: opts.Name, Cause: nErr}
		}
		branchShort := strings.TrimPrefix(opts.DefaultBranch, "refs/heads/")
		symHeadTarget, nErr = reference.NewName("refs/remotes/" + opts.Name + "/" + branchShort)
		if nErr != nil {
			return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "DefaultBranch", Value: opts.DefaultBranch, Cause: nErr}
		}
	}

	var refStore reference.Store
	if opts.ImmediateFetch {
		if err := target.requireReadStores("Add"); err != nil {
			return AddResult{}, err
		}
		if _, err := target.requireObjPersister("Add"); err != nil {
			return AddResult{}, err
		}
		var rErr error
		refStore, rErr = target.requireRefStore("Add")
		if rErr != nil {
			return AddResult{}, rErr
		}
	} else if !symHeadName.IsZero() {
		var rErr error
		refStore, rErr = target.requireRefStore("Add")
		if rErr != nil {
			return AddResult{}, rErr
		}
	}

	var fetchSpecs []string
	var parsedFetchSpecs []refspec.Spec
	if opts.Mirror != AddMirrorPush {
		branches := opts.TrackedBranches
		if len(branches) == 0 {
			branches = []string{"*"}
		}
		for _, b := range branches {
			bClean := strings.TrimPrefix(b, "refs/heads/")
			var raw string
			if opts.Mirror == AddMirrorFetch {
				raw = "+refs/" + bClean + ":refs/" + bClean
			} else {
				raw = "+refs/heads/" + bClean + ":refs/remotes/" + opts.Name + "/" + bClean
			}
			sp, pErr := refspec.Parse(raw, refspec.ModeFetch, format)
			if pErr != nil {
				return AddResult{}, &InvalidOptionsError{Operation: "Add", Option: "TrackedBranches", Value: b, Cause: pErr}
			}
			fetchSpecs = append(fetchSpecs, raw)
			parsedFetchSpecs = append(parsedFetchSpecs, sp)
		}
	}

	if err := ctx.Err(); err != nil {
		return AddResult{}, err
	}

	existingSummaries, err := cfg.ListRemotes(ctx, format)
	if err != nil {
		return AddResult{}, err
	}
	for _, ex := range existingSummaries {
		if ex.Name == opts.Name {
			return AddResult{}, &PreconditionFailedError{
				Operation: "Add",
				Check:     "remote-exists",
				Subject:   opts.Name,
				Observed:  ex.Name,
				Reason:    fmt.Sprintf("remote %s already exists", opts.Name),
			}
		}
		if strings.HasPrefix(ex.Name, opts.Name+"/") || strings.HasPrefix(opts.Name, ex.Name+"/") {
			return AddResult{}, &PreconditionFailedError{
				Operation: "Add",
				Check:     "remote-prefix-conflict",
				Subject:   opts.Name,
				Observed:  ex.Name,
				Reason:    fmt.Sprintf("remote %s conflicts with existing remote %s", opts.Name, ex.Name),
			}
		}
	}

	var cfgTagMode settings.TagFollowMode
	hasCfgTagMode := opts.TagMode == settings.TagsNone || opts.TagMode == settings.TagsAll
	if hasCfgTagMode {
		cfgTagMode = opts.TagMode
	}
	if err := cfg.AddRemoteConfig(ctx, settings.AddRemoteConfigRequest{
		Name:       opts.Name,
		URL:        opts.URL,
		FetchSpecs: parsedFetchSpecs,
		PushMirror: opts.Mirror == AddMirrorPush,
		TagMode:    opt.FromCond(cfgTagMode, hasCfgTagMode),
		WaitBound:  opts.LockWaitBound,
	}); err != nil {
		return AddResult{}, err
	}

	res := AddResult{
		Name:       opts.Name,
		URL:        opts.URL,
		FetchSpecs: fetchSpecs,
		Steps:      []StepRecord{{Phase: "config", Target: opts.Name, Status: StepCompleted}},
	}

	if opts.ImmediateFetch {
		fOpts := DefaultFetchOptions()
		fOpts.Config = cfg
		fOpts.Target = FetchOperand(opts.Name)
		fOpts.Dial = opts.Dial
		fOpts.Peer = opts.Peer
		if hasCfgTagMode {
			fOpts.TagMode = remote.TagOverrideFromFollowMode(opts.TagMode)
		}
		fOpts.Committer = opts.Committer
		fOpts.LockWaitBound = opts.LockWaitBound
		fOpts.Events = opts.Events
		fRes, fErr := Fetch(ctx, target, fOpts)
		res.Fetch = &fRes
		res.Notices = append(res.Notices, fRes.Notices...)
		if fErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "fetch", Target: opts.Name, Status: StepFailed, Detail: fErr.Error()})
			return res, fErr
		}
		res.Steps = append(res.Steps, StepRecord{Phase: "fetch", Target: opts.Name, Status: StepCompleted})
	}

	if !symHeadName.IsZero() {
		var logIn opt.Val[reflog.Input]
		if hasCommitterIdentity(opts.Committer) {
			logIn = opt.Of(reflog.Input{
				Committer: opts.Committer,
				Message:   "remote add",
			})
		}
		if uErr := reflog.Apply(ctx, refStore, reflog.BatchUpdate{
			Name:    symHeadName,
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(symHeadTarget),
			NoDeref: true,
			Log:     logIn,
		}); uErr != nil {
			res.Steps = append(res.Steps, StepRecord{Phase: "set-head", Target: symHeadName.String(), Status: StepFailed, Detail: uErr.Error()})
			return res, uErr
		}
		res.SymbolicHead = symHeadTarget
		res.Steps = append(res.Steps, StepRecord{Phase: "set-head", Target: symHeadName.String(), Status: StepCompleted})
	}

	return res, nil
}

// RenameOptions configures [Rename].
type RenameOptions struct {
	Config        ConfigStore
	OldName       string
	NewName       string
	Committer     object.Identity
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultRenameOptions returns zero-initialized [RenameOptions].
func DefaultRenameOptions() RenameOptions {
	return RenameOptions{}
}

// RenamedReference records one remote-tracking reference moved during [Rename].
type RenamedReference struct {
	Old reference.Name
	New reference.Name
}

// RenameResult summarizes the configuration and reference changes of [Rename].
type RenameResult struct {
	OldName           string
	NewName           string
	MigratedLegacy    bool
	RewrittenSpecs    []string
	RenamedReferences []RenamedReference
	UpdatedBranches   []string
	Notices           []string
	Steps             []StepRecord
}

// Rename renames a configured remote and moves its `refs/remotes/<OldName>/*`
// references with preserved reflog history.
func Rename(ctx context.Context, target Target, opts RenameOptions) (RenameResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Rename is misuse")
	}
	if err := target.requireFormat("Rename"); err != nil {
		return RenameResult{}, err
	}
	cfg, err := target.resolveConfigStore("Rename", opts.Config)
	if err != nil {
		return RenameResult{}, err
	}
	if opts.OldName == "" {
		return RenameResult{}, &InvalidOptionsError{Operation: "Rename", Option: "OldName", Reason: "OldName must not be empty"}
	}
	if opts.LockWaitBound < 0 {
		return RenameResult{}, &InvalidOptionsError{Operation: "Rename", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	format := target.Format()
	if err := validateRemoteNameForRefspec("Rename", "NewName", opts.NewName, format); err != nil {
		return RenameResult{}, err
	}
	refs, err := target.requireRefStore("Rename")
	if err != nil {
		return RenameResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return RenameResult{}, err
	}

	oldExists, oldIsLegacy, err := cfg.HasConfiguredRemote(ctx, opts.OldName, format)
	if err != nil {
		return RenameResult{}, err
	}
	if !oldExists {
		return RenameResult{}, &PreconditionFailedError{
			Operation: "Rename",
			Check:     "remote-configured",
			Subject:   opts.OldName,
			Reason:    fmt.Sprintf("no such remote %q", opts.OldName),
		}
	}

	if opts.OldName == opts.NewName {
		if !oldIsLegacy {
			return RenameResult{}, &PreconditionFailedError{
				Operation: "Rename",
				Check:     "remote-exists",
				Subject:   opts.NewName,
				Reason:    fmt.Sprintf("remote %q already exists", opts.NewName),
			}
		}
		oldOp, rErr := cfg.ResolveOperand(ctx, opts.OldName, format)
		if rErr != nil {
			return RenameResult{}, rErr
		}
		if err := cfg.RenameRemoteConfig(ctx, settings.RenameRemoteConfigRequest{
			OldName:          opts.OldName,
			NewName:          opts.NewName,
			IsLegacySelf:     true,
			LegacyURLs:       oldOp.RawFetchURLs,
			LegacyPushSpecs:  oldOp.PushSpecs,
			LegacyFetchSpecs: oldOp.FetchSpecs,
			WaitBound:        opts.LockWaitBound,
		}); err != nil {
			return RenameResult{}, err
		}
		return RenameResult{
			OldName:        opts.OldName,
			NewName:        opts.NewName,
			MigratedLegacy: true,
			Steps:          []StepRecord{{Phase: "config", Target: opts.NewName, Status: StepCompleted}},
		}, nil
	}

	newExists, _, err := cfg.HasConfiguredRemote(ctx, opts.NewName, format)
	if err != nil {
		return RenameResult{}, err
	}
	if newExists {
		return RenameResult{}, &PreconditionFailedError{
			Operation: "Rename",
			Check:     "remote-exists",
			Subject:   opts.NewName,
			Reason:    fmt.Sprintf("remote %q already exists", opts.NewName),
		}
	}

	oldOp, err := cfg.ResolveOperand(ctx, opts.OldName, format)
	if err != nil {
		return RenameResult{}, err
	}
	rawFetch := oldOp.RawFetchURLs
	fSpecs := oldOp.FetchSpecs
	pSpecs := oldOp.PushSpecs

	oldTrackPrefix := "refs/remotes/" + opts.OldName + "/"
	newTrackPrefix := "refs/remotes/" + opts.NewName + "/"
	colonOldPrefix := ":" + oldTrackPrefix
	colonNewPrefix := ":" + newTrackPrefix

	var rewrittenSpecs []string
	var parsedRewrittenSpecs []refspec.Spec
	var notices []string
	anyFetchRewritten := false
	for _, sp := range fSpecs {
		canon := sp.CanonicalString()
		if strings.Contains(canon, colonOldPrefix) {
			rewritten := strings.Replace(canon, colonOldPrefix, colonNewPrefix, 1)
			parsed, pErr := refspec.Parse(rewritten, refspec.ModeFetch, format)
			if pErr != nil {
				return RenameResult{}, &InvalidOptionsError{Operation: "Rename", Option: "NewName", Value: opts.NewName, Cause: pErr}
			}
			rewrittenSpecs = append(rewrittenSpecs, rewritten)
			parsedRewrittenSpecs = append(parsedRewrittenSpecs, parsed)
			anyFetchRewritten = true
		} else {
			rewrittenSpecs = append(rewrittenSpecs, canon)
			parsedRewrittenSpecs = append(parsedRewrittenSpecs, sp)
			note := fmt.Sprintf("keeping non-default fetch refspec %q unchanged", canon)
			notices = append(notices, note)
			emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Rename", Phase: "config", Remote: opts.NewName, Message: note})
		}
	}

	rawRefs := reference.RawView(refs)
	if rawRefs == nil {
		rawRefs = refs
	}

	type pendingRefMove struct {
		oldName       reference.Name
		newName       reference.Name
		oldVal        reference.Value
		newVal        reference.Value
		resolvedID    object.ID
		priorChronLog []reflog.Entry
	}
	var moves []pendingRefMove

	if anyFetchRewritten {
		deletedSet := make(map[string]bool)
		histReader, hasHistReader := reference.UnwrapAs[reflog.Reader](refs)
		if eErr := rawRefs.Each(ctx, oldTrackPrefix, func(ent reference.Ref) error {
			suffix := strings.TrimPrefix(ent.Name, oldTrackPrefix)
			dstRef, nErr := reference.NewName(newTrackPrefix + suffix)
			if nErr != nil {
				return nErr
			}
			deletedSet[ent.Name] = true
			newVal := ent.Value
			var resolvedID object.ID
			if ent.Value.IsSymbolic() {
				symTgt := ent.Value.Target().String()
				if strings.HasPrefix(symTgt, oldTrackPrefix) {
					mappedTgt, mErr := reference.NewName(newTrackPrefix + strings.TrimPrefix(symTgt, oldTrackPrefix))
					if mErr != nil {
						return mErr
					}
					newVal = reference.MustSymbolic(mappedTgt)
				}
				if rRes, rErr := reference.Resolve(ctx, rawRefs, ent.ValidName); rErr == nil && !rRes.Unborn {
					resolvedID = rRes.ID
				}
			} else {
				resolvedID = ent.Value.TargetID()
			}

			var chron []reflog.Entry
			if hasHistReader {
				if newestFirst, hErr := histReader.History(ctx, ent.ValidName); hErr == nil && len(newestFirst) > 0 {
					chron = slices.Clone(newestFirst)
					slices.Reverse(chron)
				}
			}
			moves = append(moves, pendingRefMove{
				oldName:       ent.ValidName,
				newName:       dstRef,
				oldVal:        ent.Value,
				newVal:        newVal,
				resolvedID:    resolvedID,
				priorChronLog: chron,
			})
			return nil
		}); eErr != nil {
			return RenameResult{}, eErr
		}

		// Simulate the post-rename namespace (`existing \ deletedSet`) and check exact
		// and directory/file ancestor-descendant collisions BEFORE mutating config.
		checkConflict := func(a, b string) bool {
			return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
		}
		for i := range moves {
			for j := i + 1; j < len(moves); j++ {
				if checkConflict(moves[i].newName.String(), moves[j].newName.String()) {
					return RenameResult{}, &PreconditionFailedError{
						Operation: "Rename",
						Check:     "reference-conflict",
						Subject:   moves[i].newName.String(),
						Observed:  moves[j].newName.String(),
						Reason:    fmt.Sprintf("renamed reference %s conflicts with %s", moves[i].newName, moves[j].newName),
					}
				}
			}
		}
		newContainer := "refs/remotes/" + opts.NewName
		var conflictRef *PreconditionFailedError
		if eErr := rawRefs.Each(ctx, "refs/remotes/", func(ent reference.Ref) error {
			if deletedSet[ent.Name] {
				return nil
			}
			if len(moves) == 0 {
				if ent.Name == newContainer || strings.HasPrefix(ent.Name, newTrackPrefix) || strings.HasPrefix(newContainer, ent.Name+"/") {
					conflictRef = &PreconditionFailedError{
						Operation: "Rename",
						Check:     "reference-conflict",
						Subject:   ent.Name,
						Reason:    fmt.Sprintf("existing reference %s conflicts with %s", ent.Name, newTrackPrefix),
					}
					return nil
				}
				return nil
			}
			for _, mv := range moves {
				if checkConflict(ent.Name, mv.newName.String()) {
					conflictRef = &PreconditionFailedError{
						Operation: "Rename",
						Check:     "reference-conflict",
						Subject:   ent.Name,
						Observed:  mv.newName.String(),
						Reason:    fmt.Sprintf("existing reference %s conflicts with %s", ent.Name, mv.newName),
					}
					return nil
				}
			}
			return nil
		}); eErr != nil {
			return RenameResult{}, eErr
		}
		if conflictRef != nil {
			return RenameResult{}, conflictRef
		}
	}

	trSnap, err := cfg.ResolveBranchTracking(ctx)
	if err != nil {
		return RenameResult{}, err
	}
	var updBrRemotes []string
	for br, r := range trSnap.BranchRemote {
		if r == opts.OldName {
			updBrRemotes = append(updBrRemotes, br)
		}
	}
	slices.Sort(updBrRemotes)

	var updBrPush []string
	for br, r := range trSnap.BranchPushRemote {
		if r == opts.OldName {
			updBrPush = append(updBrPush, br)
		}
	}
	slices.Sort(updBrPush)

	updLocalPD := false
	if anyFetchRewritten && trSnap.PushDefaultRemote == opts.OldName {
		if trSnap.PushDefaultScope == config.ScopeLocal || trSnap.PushDefaultScope == config.ScopeWorktree || trSnap.PushDefaultScope == config.ScopeUnknown {
			updLocalPD = true
		} else {
			note := fmt.Sprintf("non-local remote.pushDefault (%s scope) still names %q", trSnap.PushDefaultScope, opts.OldName)
			notices = append(notices, note)
			emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Rename", Phase: "config", Remote: opts.NewName, Message: note})
		}
	}

	if oldIsLegacy {
		if err := cfg.RenameRemoteConfig(ctx, settings.RenameRemoteConfigRequest{
			OldName:          opts.OldName,
			NewName:          opts.NewName,
			IsLegacySelf:     true,
			LegacyURLs:       rawFetch,
			LegacyPushSpecs:  pSpecs,
			LegacyFetchSpecs: parsedRewrittenSpecs,
			WaitBound:        opts.LockWaitBound,
		}); err != nil {
			return RenameResult{}, err
		}
		if len(updBrRemotes) > 0 || len(updBrPush) > 0 || updLocalPD {
			if err := cfg.RenameRemoteConfig(ctx, settings.RenameRemoteConfigRequest{
				OldName:                  opts.NewName,
				NewName:                  opts.NewName,
				UpdatedBranchRemotes:     updBrRemotes,
				UpdatedBranchPushRemotes: updBrPush,
				UpdateLocalPushDefault:   updLocalPD,
				WaitBound:                opts.LockWaitBound,
			}); err != nil {
				return RenameResult{}, err
			}
		}
	} else {
		if err := cfg.RenameRemoteConfig(ctx, settings.RenameRemoteConfigRequest{
			OldName:                  opts.OldName,
			NewName:                  opts.NewName,
			RewrittenFetchSpecs:      parsedRewrittenSpecs,
			ReplaceFetch:             len(fSpecs) > 0,
			UpdatedBranchRemotes:     updBrRemotes,
			UpdatedBranchPushRemotes: updBrPush,
			UpdateLocalPushDefault:   updLocalPD,
			WaitBound:                opts.LockWaitBound,
		}); err != nil {
			return RenameResult{}, err
		}
	}

	out := RenameResult{
		OldName:         opts.OldName,
		NewName:         opts.NewName,
		MigratedLegacy:  oldIsLegacy,
		RewrittenSpecs:  rewrittenSpecs,
		UpdatedBranches: updBrRemotes,
		Notices:         notices,
		Steps:           []StepRecord{{Phase: "config", Target: opts.NewName, Status: StepCompleted}},
	}

	if len(moves) > 0 {
		logImporter, hasLogImporter := reference.UnwrapAs[reflog.Importer](refs)
		batchUpdates := make([]reflog.BatchUpdate, 0, len(moves)*2)
		for _, mv := range moves {
			var oldExp reference.Expectation
			if mv.oldVal.IsSymbolic() {
				oldExp = reference.ExpectTarget(mv.oldVal.Target())
			} else {
				oldExp = reference.ExpectID(mv.oldVal.TargetID())
			}
			batchUpdates = append(batchUpdates, reflog.BatchUpdate{
				Name:    mv.oldName,
				Old:     oldExp,
				New:     reference.Delete(),
				NoDeref: true,
			})

			msg := fmt.Sprintf("remote: renamed %s to %s", mv.oldName, mv.newName)
			var createLog opt.Val[reflog.Input]
			if !(hasLogImporter && len(mv.priorChronLog) > 0) && hasCommitterIdentity(opts.Committer) {
				createLog = opt.Of(reflog.Input{
					Committer: opts.Committer,
					Message:   msg,
				})
			}
			var newSpec reference.NewState
			if mv.newVal.IsSymbolic() {
				newSpec = reference.SetSymbolic(mv.newVal.Target())
			} else {
				newSpec = reference.SetDirect(mv.newVal.TargetID())
			}
			batchUpdates = append(batchUpdates, reflog.BatchUpdate{
				Name:    mv.newName,
				Old:     reference.ExpectNoRef(),
				New:     newSpec,
				NoDeref: true,
				Log:     createLog,
			})
		}

		if _, bErr := reflog.Update(ctx, refs, reflog.Batch{Updates: batchUpdates}); bErr != nil {
			out.Steps = append(out.Steps, StepRecord{Phase: "rename-refs", Target: opts.NewName, Status: StepFailed, Detail: bErr.Error()})
			return out, bErr
		}

		if hasLogImporter {
			for _, mv := range moves {
				if len(mv.priorChronLog) == 0 {
					continue
				}
				entries := slices.Clone(mv.priorChronLog)
				committer := opts.Committer
				if !hasCommitterIdentity(opts.Committer) {
					committer = entries[len(entries)-1].Committer
				}
				tipID := mv.resolvedID
				if !tipID.IsSet() {
					tipID = entries[len(entries)-1].NewID
				}
				if tipID.IsSet() && committer.Name != "" {
					entries = append(entries, reflog.Entry{
						OldID:     tipID,
						NewID:     tipID,
						Committer: committer,
						Message:   fmt.Sprintf("remote: renamed %s to %s", mv.oldName, mv.newName),
					})
				}
				if iErr := logImporter.ImportHistory(ctx, mv.newName, entries); iErr != nil {
					return out, iErr
				}
			}
		}

		for _, mv := range moves {
			out.RenamedReferences = append(out.RenamedReferences, RenamedReference{
				Old: mv.oldName,
				New: mv.newName,
			})
		}
		out.Steps = append(out.Steps, StepRecord{Phase: "rename-refs", Target: opts.NewName, Status: StepCompleted})
	}

	return out, nil
}

// RemoveOptions configures [Remove].
type RemoveOptions struct {
	Config        ConfigStore
	Name          string
	Committer     object.Identity
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultRemoveOptions returns zero-initialized [RemoveOptions].
func DefaultRemoveOptions() RemoveOptions {
	return RemoveOptions{}
}

// RemoveResult summarizes the references deleted and configuration cleared by
// [Remove].
type RemoveResult struct {
	Name              string
	DeletedReferences []reference.Name
	KeptReferences    []reference.Name
	ClearedBranches   []string
	Notices           []string
	Steps             []StepRecord
}

func specMapsLocalRef(specs []refspec.Spec, localRef string) bool {
	for _, s := range specs {
		if s.Negative() {
			continue
		}
		src, ok := s.MapDestinationToSource(localRef)
		if ok && !refspec.IsExcludedByNegative(specs, src) {
			return true
		}
	}
	return false
}

// Remove deletes a configured remote's exclusive remote-tracking references and
// removes its configuration.
func Remove(ctx context.Context, target Target, opts RemoveOptions) (RemoveResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Remove is misuse")
	}
	if err := target.requireFormat("Remove"); err != nil {
		return RemoveResult{}, err
	}
	cfg, err := target.resolveConfigStore("Remove", opts.Config)
	if err != nil {
		return RemoveResult{}, err
	}
	if opts.Name == "" {
		return RemoveResult{}, &InvalidOptionsError{Operation: "Remove", Option: "Name", Reason: "Name must not be empty"}
	}
	if opts.LockWaitBound < 0 {
		return RemoveResult{}, &InvalidOptionsError{Operation: "Remove", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	refs, err := target.requireRefStore("Remove")
	if err != nil {
		return RemoveResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return RemoveResult{}, err
	}

	format := target.Format()
	exists, isLegacy, err := cfg.HasConfiguredRemote(ctx, opts.Name, format)
	if err != nil {
		return RemoveResult{}, err
	}
	if !exists {
		return RemoveResult{}, &PreconditionFailedError{
			Operation: "Remove",
			Check:     "remote-configured",
			Subject:   opts.Name,
			Reason:    fmt.Sprintf("no such remote %q", opts.Name),
		}
	}

	remTarget, _, err := resolveOperandToRemote(ctx, cfg, opts.Name, format)
	if err != nil {
		return RemoveResult{}, err
	}
	allSummaries, err := cfg.ListRemotes(ctx, format)
	if err != nil {
		return RemoveResult{}, err
	}
	var otherFetchSpecs [][]refspec.Spec
	for _, other := range allSummaries {
		if other.Name == opts.Name {
			continue
		}
		if oRem, _, oErr := resolveOperandToRemote(ctx, cfg, other.Name, format); oErr == nil {
			otherFetchSpecs = append(otherFetchSpecs, oRem.FetchSpecs)
		}
	}

	rawRefs := reference.RawView(refs)
	if rawRefs == nil {
		rawRefs = refs
	}

	remoteHeadName := "refs/remotes/" + opts.Name + "/HEAD"
	var toDelete []reference.Ref
	var keptRefs []reference.Name
	var notices []string

	if eErr := rawRefs.Each(ctx, "refs/", func(ent reference.Ref) error {
		mappedByTarget := specMapsLocalRef(remTarget.FetchSpecs, ent.Name) || ent.Name == remoteHeadName
		if !mappedByTarget {
			return nil
		}
		if !strings.HasPrefix(ent.Name, "refs/remotes/") {
			keptRefs = append(keptRefs, ent.ValidName)
			note := fmt.Sprintf("not deleting non-remote-tracking reference %s", ent.Name)
			notices = append(notices, note)
			emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Remove", Phase: "refs", Remote: opts.Name, Message: note})
			return nil
		}
		for _, oSpecs := range otherFetchSpecs {
			if specMapsLocalRef(oSpecs, ent.Name) {
				return nil
			}
		}
		toDelete = append(toDelete, ent)
		return nil
	}); eErr != nil {
		return RemoveResult{}, eErr
	}

	trSnap, err := cfg.ResolveBranchTracking(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	var clearBrRem []string
	for br, r := range trSnap.BranchRemote {
		if r == opts.Name {
			clearBrRem = append(clearBrRem, br)
		}
	}
	slices.Sort(clearBrRem)

	var clearBrPush []string
	for br, r := range trSnap.BranchPushRemote {
		if r == opts.Name {
			clearBrPush = append(clearBrPush, br)
		}
	}
	slices.Sort(clearBrPush)

	unsetLocalPD := false
	if trSnap.PushDefaultRemote == opts.Name {
		if trSnap.PushDefaultScope == config.ScopeLocal || trSnap.PushDefaultScope == config.ScopeWorktree || trSnap.PushDefaultScope == config.ScopeUnknown {
			unsetLocalPD = true
		} else {
			note := fmt.Sprintf("non-local remote.pushDefault (%s scope) still names %q", trSnap.PushDefaultScope, opts.Name)
			notices = append(notices, note)
			emitSyncEvent(ctx, opts.Events, Event{Kind: EventNotice, Operation: "Remove", Phase: "config", Remote: opts.Name, Message: note})
		}
	}

	out := RemoveResult{
		Name:            opts.Name,
		KeptReferences:  keptRefs,
		ClearedBranches: clearBrRem,
		Notices:         notices,
	}

	if len(toDelete) > 0 {
		var logIn opt.Val[reflog.Input]
		if hasCommitterIdentity(opts.Committer) {
			logIn = opt.Of(reflog.Input{
				Committer: opts.Committer,
				Message:   "remote: remove",
			})
		}
		updates := make([]reflog.BatchUpdate, 0, len(toDelete))
		for _, ent := range toDelete {
			var oldExp reference.Expectation
			if ent.Value.IsSymbolic() {
				oldExp = reference.ExpectTarget(ent.Value.Target())
			} else {
				oldExp = reference.ExpectID(ent.Value.TargetID())
			}
			updates = append(updates, reflog.BatchUpdate{
				Name:    ent.ValidName,
				Old:     oldExp,
				New:     reference.Delete(),
				NoDeref: true,
				Log:     logIn,
			})
			out.DeletedReferences = append(out.DeletedReferences, ent.ValidName)
		}
		if _, bErr := reflog.Update(ctx, refs, reflog.Batch{Updates: updates}); bErr != nil {
			out.Steps = append(out.Steps, StepRecord{Phase: "delete-refs", Target: opts.Name, Status: StepFailed, Detail: bErr.Error()})
			return out, bErr
		}
		out.Steps = append(out.Steps, StepRecord{Phase: "delete-refs", Target: opts.Name, Status: StepCompleted})
	}

	if err := cfg.RemoveRemoteConfig(ctx, settings.RemoveRemoteConfigRequest{
		Name:                   opts.Name,
		IsLegacyFile:           isLegacy,
		ClearBranchRemotes:     clearBrRem,
		ClearBranchPushRemotes: clearBrPush,
		UnsetLocalPushDefault:  unsetLocalPD,
		WaitBound:              opts.LockWaitBound,
	}); err != nil {
		out.Steps = append(out.Steps, StepRecord{Phase: "config", Target: opts.Name, Status: StepFailed, Detail: err.Error()})
		return out, err
	}
	out.Steps = append(out.Steps, StepRecord{Phase: "config", Target: opts.Name, Status: StepCompleted})
	return out, nil
}

// SetHeadMode selects the mode of [SetHead].
type SetHeadMode uint8

const (
	// SetHeadExplicit points the remote HEAD symbolic reference to an explicit branch.
	SetHeadExplicit SetHeadMode = iota
	// SetHeadAuto queries the remote to determine and record its default branch.
	SetHeadAuto
	// SetHeadDelete removes the remote HEAD symbolic reference.
	SetHeadDelete
)

// Valid reports whether m is a defined [SetHeadMode].
func (m SetHeadMode) Valid() bool {
	return m <= SetHeadDelete
}

// String returns `"explicit"`, `"auto"`, or `"delete"`.
func (m SetHeadMode) String() string {
	switch m {
	case SetHeadExplicit:
		return "explicit"
	case SetHeadAuto:
		return "auto"
	case SetHeadDelete:
		return "delete"
	default:
		return fmt.Sprintf("set-head-mode(%d)", uint8(m))
	}
}

// SetHeadOptions configures [SetHead].
type SetHeadOptions struct {
	Config        ConfigStore
	Name          string
	Mode          SetHeadMode
	Branch        string
	Dial          transport.DialOptions
	Peer          transport.Peer
	Committer     object.Identity
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultSetHeadOptions returns standard [SetHeadOptions].
func DefaultSetHeadOptions() SetHeadOptions {
	return SetHeadOptions{
		Dial: transport.DefaultDialOptions(),
	}
}

// SetHeadResult summarizes the symbolic `refs/remotes/<Name>/HEAD` update of
// [SetHead].
type SetHeadResult struct {
	Name                   string
	HeadRef                reference.Name
	Target                 reference.Name
	Deleted                bool
	DowngradedFollowPolicy bool
	Steps                  []StepRecord
}

func listPeerForRemote(ctx context.Context, rem remote.Remote, peerOverride transport.Peer, dial transport.DialOptions, ev transport.EventSink) (transport.ListResult, error) {
	peer := peerOverride
	if peer == nil {
		if len(rem.FetchURLs) == 0 {
			return transport.ListResult{}, &InvalidOptionsError{Operation: "ListRemote", Option: "FetchURLs", Reason: "remote has no fetch URL"}
		}
		dOpts := dial
		if dOpts.Origin.Kind == "" && rem.Origin.Kind != "" {
			dOpts.Origin = rem.Origin
		}
		dOpts.Events = ev
		opened, err := transport.Dial(ctx, rem.FetchURLs[0], dOpts)
		if err != nil {
			return transport.ListResult{}, err
		}
		defer func() { _ = opened.Close() }()
		peer = opened
	}
	lsOpts := transport.DefaultListRefsOptions()
	lsOpts.Service = transport.ServiceUploadPack
	lsOpts.Symrefs = true
	lsOpts.Peel = true
	lsOpts.Events = ev
	return peer.ListRefs(ctx, lsOpts)
}

func guessRemoteHeadCandidates(listing transport.ListResult) []string {
	var symTarget string
	var headID object.ID
	for _, r := range listing.Refs {
		if r.Name.String() == "HEAD" {
			if !r.SymrefTarget.IsZero() {
				symTarget = r.SymrefTarget.String()
			}
			headID = r.ID
			break
		}
	}
	if strings.HasPrefix(symTarget, "refs/heads/") {
		return []string{strings.TrimPrefix(symTarget, "refs/heads/")}
	}
	if headID.IsAbsent() {
		return nil
	}
	var matches []string
	for _, r := range listing.Refs {
		if strings.HasPrefix(r.Name.String(), "refs/heads/") && r.ID == headID {
			matches = append(matches, strings.TrimPrefix(r.Name.String(), "refs/heads/"))
		}
	}
	slices.Sort(matches)
	return matches
}

// SetHead updates or deletes `refs/remotes/<Name>/HEAD`.
func SetHead(ctx context.Context, target Target, opts SetHeadOptions) (SetHeadResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in SetHead is misuse")
	}
	if err := target.requireFormat("SetHead"); err != nil {
		return SetHeadResult{}, err
	}
	cfg, err := target.resolveConfigStore("SetHead", opts.Config)
	if err != nil {
		return SetHeadResult{}, err
	}
	if opts.Name == "" {
		return SetHeadResult{}, &InvalidOptionsError{Operation: "SetHead", Option: "Name", Reason: "Name must not be empty"}
	}
	if !opts.Mode.Valid() {
		return SetHeadResult{}, &InvalidOptionsError{Operation: "SetHead", Option: "Mode", Value: opts.Mode.String(), Reason: "unknown SetHeadMode"}
	}
	if opts.Mode == SetHeadExplicit && opts.Branch == "" {
		return SetHeadResult{}, &InvalidOptionsError{Operation: "SetHead", Option: "Branch", Reason: "Branch is required for SetHeadExplicit"}
	}
	if opts.Mode != SetHeadExplicit && opts.Branch != "" {
		return SetHeadResult{}, &InvalidOptionsError{Operation: "SetHead", Option: "Branch", Reason: "Branch cannot be combined with auto or delete mode"}
	}
	if opts.LockWaitBound < 0 {
		return SetHeadResult{}, &InvalidOptionsError{Operation: "SetHead", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	headRef, err := reference.NewName("refs/remotes/" + opts.Name + "/HEAD")
	if err != nil {
		return SetHeadResult{}, &InvalidOptionsError{Operation: "SetHead", Option: "Name", Value: opts.Name, Cause: err}
	}
	refs, err := target.requireRefStore("SetHead")
	if err != nil {
		return SetHeadResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SetHeadResult{}, err
	}

	format := target.Format()
	exists, _, err := cfg.HasConfiguredRemote(ctx, opts.Name, format)
	if err != nil {
		return SetHeadResult{}, err
	}
	if !exists {
		return SetHeadResult{}, &PreconditionFailedError{
			Operation: "SetHead",
			Check:     "remote-configured",
			Subject:   opts.Name,
			Reason:    fmt.Sprintf("no such remote %q", opts.Name),
		}
	}

	rawRefs := reference.RawView(refs)
	if rawRefs == nil {
		rawRefs = refs
	}

	var logIn opt.Val[reflog.Input]
	if hasCommitterIdentity(opts.Committer) {
		logIn = opt.Of(reflog.Input{
			Committer: opts.Committer,
			Message:   "remote set-head",
		})
	}

	out := SetHeadResult{
		Name:    opts.Name,
		HeadRef: headRef,
	}

	if opts.Mode == SetHeadDelete {
		if err := reflog.Apply(ctx, refs, reflog.BatchUpdate{
			Name:    headRef,
			Old:     reference.ExpectAny(),
			New:     reference.Delete(),
			NoDeref: true,
			Log:     logIn,
		}); err != nil {
			return out, err
		}
		out.Deleted = true
		out.Steps = append(out.Steps, StepRecord{Phase: "refs", Target: headRef.String(), Status: StepCompleted})
	} else {
		var branchShort string
		if opts.Mode == SetHeadExplicit {
			branchShort = strings.TrimPrefix(opts.Branch, "refs/heads/")
		} else {
			rem, _, rErr := resolveOperandToRemote(ctx, cfg, opts.Name, format)
			if rErr != nil {
				return out, rErr
			}
			var notices []string
			listing, lErr := listPeerForRemote(ctx, rem, opts.Peer, opts.Dial, adaptTransportEvents(ctx, "SetHead", "list-refs", opts.Name, opts.Events, &notices))
			if lErr != nil {
				return out, lErr
			}
			cands := guessRemoteHeadCandidates(listing)
			if len(cands) == 0 {
				return out, &PreconditionFailedError{
					Operation: "SetHead",
					Check:     "remote-head-guess",
					Subject:   opts.Name,
					Reason:    "could not determine remote HEAD branch (no candidate)",
				}
			}
			if len(cands) > 1 {
				return out, &PreconditionFailedError{
					Operation: "SetHead",
					Check:     "remote-head-guess",
					Subject:   opts.Name,
					Observed:  strings.Join(cands, ", "),
					Reason:    fmt.Sprintf("multiple remote branches match HEAD (%s)", strings.Join(cands, ", ")),
				}
			}
			branchShort = cands[0]
		}

		targetRef, tErr := reference.NewName("refs/remotes/" + opts.Name + "/" + branchShort)
		if tErr != nil {
			return out, &InvalidOptionsError{Operation: "SetHead", Option: "Branch", Value: branchShort, Cause: tErr}
		}
		if _, lErr := rawRefs.Lookup(ctx, targetRef); lErr != nil {
			if errors.Is(lErr, reference.ErrNotExist) {
				return out, &PreconditionFailedError{
					Operation: "SetHead",
					Check:     "tracking-branch-exists",
					Subject:   targetRef.String(),
					Reason:    fmt.Sprintf("tracking reference %s does not exist", targetRef),
				}
			}
			return out, lErr
		}
		if err := reflog.Apply(ctx, refs, reflog.BatchUpdate{
			Name:    headRef,
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(targetRef),
			NoDeref: true,
			Log:     logIn,
		}); err != nil {
			return out, err
		}
		out.Target = targetRef
		out.Steps = append(out.Steps, StepRecord{Phase: "refs", Target: headRef.String(), Status: StepCompleted})
	}

	downgraded, dErr := cfg.DowngradeFollowRemoteHEAD(ctx, opts.Name, opts.LockWaitBound)
	if dErr != nil {
		return out, dErr
	}
	out.DowngradedFollowPolicy = downgraded
	if downgraded {
		out.Steps = append(out.Steps, StepRecord{Phase: "config", Target: opts.Name, Status: StepCompleted})
	}
	return out, nil
}

// SetBranchesOptions configures [SetBranches].
type SetBranchesOptions struct {
	Config        ConfigStore
	Name          string
	Branches      []string
	Append        bool
	LockWaitBound time.Duration
}

// DefaultSetBranchesOptions returns zero-initialized [SetBranchesOptions].
func DefaultSetBranchesOptions() SetBranchesOptions {
	return SetBranchesOptions{}
}

// SetBranchesResult reports the refspecs written by [SetBranches].
type SetBranchesResult struct {
	Name       string
	FetchSpecs []string
	Steps      []StepRecord
}

// SetBranches replaces or appends `remote.<Name>.fetch` refspecs.
func SetBranches(ctx context.Context, target Target, opts SetBranchesOptions) (SetBranchesResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in SetBranches is misuse")
	}
	if err := target.requireFormat("SetBranches"); err != nil {
		return SetBranchesResult{}, err
	}
	cfg, err := target.resolveConfigStore("SetBranches", opts.Config)
	if err != nil {
		return SetBranchesResult{}, err
	}
	if opts.Name == "" {
		return SetBranchesResult{}, &InvalidOptionsError{Operation: "SetBranches", Option: "Name", Reason: "Name must not be empty"}
	}
	if opts.LockWaitBound < 0 {
		return SetBranchesResult{}, &InvalidOptionsError{Operation: "SetBranches", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if err := ctx.Err(); err != nil {
		return SetBranchesResult{}, err
	}

	format := target.Format()
	exists, _, err := cfg.HasConfiguredRemote(ctx, opts.Name, format)
	if err != nil {
		return SetBranchesResult{}, err
	}
	if !exists {
		return SetBranchesResult{}, &PreconditionFailedError{
			Operation: "SetBranches",
			Check:     "remote-configured",
			Subject:   opts.Name,
			Reason:    fmt.Sprintf("no such remote %q", opts.Name),
		}
	}

	rem, _, err := resolveOperandToRemote(ctx, cfg, opts.Name, format)
	if err != nil {
		return SetBranchesResult{}, err
	}

	var specs []string
	var parsedSpecs []refspec.Spec
	for _, b := range opts.Branches {
		bClean := strings.TrimPrefix(b, "refs/heads/")
		var raw string
		if rem.Mirror {
			raw = "+refs/" + bClean + ":refs/" + bClean
		} else {
			raw = "+refs/heads/" + bClean + ":refs/remotes/" + opts.Name + "/" + bClean
		}
		sp, pErr := refspec.Parse(raw, refspec.ModeFetch, format)
		if pErr != nil {
			return SetBranchesResult{}, &InvalidOptionsError{Operation: "SetBranches", Option: "Branches", Value: b, Cause: pErr}
		}
		specs = append(specs, raw)
		parsedSpecs = append(parsedSpecs, sp)
	}

	if err := cfg.SetRemoteBranchesConfig(ctx, settings.SetRemoteBranchesRequest{
		RemoteName: opts.Name,
		Specs:      parsedSpecs,
		AppendMode: opts.Append,
		WaitBound:  opts.LockWaitBound,
	}); err != nil {
		return SetBranchesResult{}, err
	}
	return SetBranchesResult{
		Name:       opts.Name,
		FetchSpecs: specs,
		Steps:      []StepRecord{{Phase: "config", Target: opts.Name, Status: StepCompleted}},
	}, nil
}

// GetURLOptions configures [GetURL].
type GetURLOptions struct {
	Config ConfigReader
	Name   string
	Push   bool
	All    bool
}

// DefaultGetURLOptions returns zero-initialized [GetURLOptions].
func DefaultGetURLOptions() GetURLOptions {
	return GetURLOptions{}
}

// GetURL returns the rewritten fetch or push URLs of a configured remote.
func GetURL(ctx context.Context, target Target, opts GetURLOptions) ([]string, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in GetURL is misuse")
	}
	if err := target.requireFormat("GetURL"); err != nil {
		return nil, err
	}
	cfg, err := target.resolveConfigReader("GetURL", opts.Config)
	if err != nil {
		return nil, err
	}
	if opts.Name == "" {
		return nil, &InvalidOptionsError{Operation: "GetURL", Option: "Name", Reason: "Name must not be empty"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	format := target.Format()
	exists, _, err := cfg.HasConfiguredRemote(ctx, opts.Name, format)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, &PreconditionFailedError{
			Operation: "GetURL",
			Check:     "remote-configured",
			Subject:   opts.Name,
			Reason:    fmt.Sprintf("no such remote %q", opts.Name),
		}
	}
	rem, _, err := resolveOperandToRemote(ctx, cfg, opts.Name, format)
	if err != nil {
		return nil, err
	}
	urls := rem.FetchURLs
	if opts.Push {
		urls = remote.EffectivePushURLs(rem)
	}
	if len(urls) == 0 {
		return nil, nil
	}
	if !opts.All {
		return []string{urls[0]}, nil
	}
	return slices.Clone(urls), nil
}

// SetURLMode selects the edit operation of [SetURL].
type SetURLMode uint8

const (
	// SetURLReplace replaces a matching configured remote URL.
	SetURLReplace SetURLMode = iota
	// SetURLAdd appends an additional remote URL.
	SetURLAdd
	// SetURLDelete deletes matching configured remote URLs.
	SetURLDelete
)

// Valid reports whether m is a defined [SetURLMode].
func (m SetURLMode) Valid() bool {
	return m <= SetURLDelete
}

// String returns `"replace"`, `"add"`, or `"delete"`.
func (m SetURLMode) String() string {
	switch m {
	case SetURLReplace:
		return "replace"
	case SetURLAdd:
		return "add"
	case SetURLDelete:
		return "delete"
	default:
		return fmt.Sprintf("set-url-mode(%d)", uint8(m))
	}
}

// SetURLOptions configures [SetURL].
type SetURLOptions struct {
	Config        ConfigStore
	Name          string
	Mode          SetURLMode
	Push          bool
	URL           string
	OldURLPattern string
	OldURLMatcher regex.Matcher
	RegexCompiler regex.Compiler
	LockWaitBound time.Duration
}

// DefaultSetURLOptions returns zero-initialized [SetURLOptions].
func DefaultSetURLOptions() SetURLOptions {
	return SetURLOptions{}
}

// SetURL edits `remote.<Name>.url` or `remote.<Name>.pushurl`.
func SetURL(ctx context.Context, target Target, opts SetURLOptions) error {
	if ctx == nil {
		panic("remotesync: nil context.Context in SetURL is misuse")
	}
	if err := target.requireFormat("SetURL"); err != nil {
		return err
	}
	cfg, err := target.resolveConfigStore("SetURL", opts.Config)
	if err != nil {
		return err
	}
	if opts.Name == "" {
		return &InvalidOptionsError{Operation: "SetURL", Option: "Name", Reason: "Name must not be empty"}
	}
	if !opts.Mode.Valid() {
		return &InvalidOptionsError{Operation: "SetURL", Option: "Mode", Value: opts.Mode.String(), Reason: "unknown SetURLMode"}
	}
	if opts.LockWaitBound < 0 {
		return &InvalidOptionsError{Operation: "SetURL", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	if opts.OldURLMatcher != nil && opts.OldURLPattern != "" {
		return &InvalidOptionsError{Operation: "SetURL", Option: "OldURLMatcher", Reason: "OldURLMatcher and OldURLPattern are mutually exclusive"}
	}
	switch opts.Mode {
	case SetURLAdd:
		if opts.OldURLPattern != "" || opts.OldURLMatcher != nil {
			return &InvalidOptionsError{Operation: "SetURL", Option: "OldURLPattern", Reason: "OldURLPattern or OldURLMatcher cannot be combined with SetURLAdd"}
		}
		if opts.URL == "" {
			return &InvalidOptionsError{Operation: "SetURL", Option: "URL", Reason: "URL must not be empty for SetURLAdd"}
		}
	case SetURLDelete:
		if opts.URL != "" {
			return &InvalidOptionsError{Operation: "SetURL", Option: "URL", Reason: "SetURLDelete takes a pattern in OldURLPattern or OldURLMatcher, not URL"}
		}
		if opts.OldURLPattern == "" && opts.OldURLMatcher == nil {
			return &InvalidOptionsError{Operation: "SetURL", Option: "OldURLPattern", Reason: "OldURLPattern or OldURLMatcher is required for SetURLDelete"}
		}
	case SetURLReplace:
		if opts.URL == "" {
			return &InvalidOptionsError{Operation: "SetURL", Option: "URL", Reason: "new URL must not be empty for SetURLReplace"}
		}
	}

	var matcher regex.Matcher
	if opts.OldURLMatcher != nil {
		matcher = opts.OldURLMatcher
	} else if opts.OldURLPattern != "" {
		if opts.RegexCompiler == nil {
			return &regex.CapabilityUnavailableError{
				Capability: "compiler",
				Dialect:    regex.DialectERE,
				Detail:     "no regex.Compiler supplied for SetURL OldURLPattern",
			}
		}
		var cErr error
		matcher, cErr = opts.RegexCompiler.Compile(ctx, opts.OldURLPattern, regex.CompileOptions{Dialect: regex.DialectERE})
		if cErr != nil {
			if errors.Is(cErr, regex.ErrCapabilityUnavailable) || errors.Is(cErr, regex.ErrPatternTooCostly) || (ctx.Err() != nil && errors.Is(cErr, ctx.Err())) {
				return cErr
			}
			return &InvalidOptionsError{Operation: "SetURL", Option: "OldURLPattern", Value: opts.OldURLPattern, Cause: cErr}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	format := target.Format()
	exists, _, err := cfg.HasConfiguredRemote(ctx, opts.Name, format)
	if err != nil {
		return err
	}
	if !exists {
		return &PreconditionFailedError{
			Operation: "SetURL",
			Check:     "remote-configured",
			Subject:   opts.Name,
			Reason:    fmt.Sprintf("no such remote %q", opts.Name),
		}
	}

	if opts.Mode == SetURLAdd {
		return cfg.WriteRawRemoteURLs(ctx, settings.WriteRemoteURLsRequest{
			RemoteName: opts.Name,
			PushMode:   opts.Push,
			ReplaceAll: false,
			URLs:       []string{opts.URL},
			WaitBound:  opts.LockWaitBound,
		})
	}

	current, err := cfg.ReadRawRemoteURLs(ctx, opts.Name, opts.Push)
	if err != nil {
		return err
	}

	switch opts.Mode {
	case SetURLReplace:
		if matcher == nil {
			if len(current) > 1 {
				return &PreconditionFailedError{
					Operation: "SetURL",
					Check:     "single-url-without-pattern",
					Subject:   opts.Name,
					Observed:  fmt.Sprintf("%d URLs", len(current)),
					Reason:    "trying to replace multi-valued URL without OldURLPattern",
				}
			}
			return cfg.WriteRawRemoteURLs(ctx, settings.WriteRemoteURLsRequest{
				RemoteName: opts.Name,
				PushMode:   opts.Push,
				ReplaceAll: true,
				URLs:       []string{opts.URL},
				WaitBound:  opts.LockWaitBound,
			})
		}
		var matchIndices []int
		for i, u := range current {
			m, mErr := matcher.Search(ctx, regex.Request{Subject: u})
			if mErr != nil {
				return mErr
			}
			if m.Matched {
				matchIndices = append(matchIndices, i)
			}
		}
		patternDesc := "supplied OldURLMatcher"
		if opts.OldURLPattern != "" {
			patternDesc = fmt.Sprintf("pattern %q", opts.OldURLPattern)
		}
		if len(matchIndices) == 0 {
			return &PreconditionFailedError{
				Operation: "SetURL",
				Check:     "old-url-match",
				Subject:   opts.Name,
				Observed:  "0 matches",
				Reason:    "no URL matches " + patternDesc,
			}
		}
		if len(matchIndices) > 1 {
			return &PreconditionFailedError{
				Operation: "SetURL",
				Check:     "old-url-match",
				Subject:   opts.Name,
				Observed:  fmt.Sprintf("%d matches", len(matchIndices)),
				Reason:    "multiple URLs match " + patternDesc,
			}
		}
		next := slices.Clone(current)
		next[matchIndices[0]] = opts.URL
		return cfg.WriteRawRemoteURLs(ctx, settings.WriteRemoteURLsRequest{
			RemoteName: opts.Name,
			PushMode:   opts.Push,
			ReplaceAll: true,
			URLs:       next,
			WaitBound:  opts.LockWaitBound,
		})

	case SetURLDelete:
		var kept []string
		matchedCount := 0
		for _, u := range current {
			m, mErr := matcher.Search(ctx, regex.Request{Subject: u})
			if mErr != nil {
				return mErr
			}
			if m.Matched {
				matchedCount++
			} else {
				kept = append(kept, u)
			}
		}
		if matchedCount == 0 {
			patternDesc := "supplied OldURLMatcher"
			if opts.OldURLPattern != "" {
				patternDesc = fmt.Sprintf("pattern %q", opts.OldURLPattern)
			}
			return &PreconditionFailedError{
				Operation: "SetURL",
				Check:     "delete-url-match",
				Subject:   opts.Name,
				Observed:  "0 matches",
				Reason:    "no URL matches " + patternDesc,
			}
		}
		if !opts.Push && len(kept) == 0 {
			return &PreconditionFailedError{
				Operation: "SetURL",
				Check:     "non-empty-fetch-urls",
				Subject:   opts.Name,
				Reason:    "will not delete all non-push URLs",
			}
		}
		return cfg.WriteRawRemoteURLs(ctx, settings.WriteRemoteURLsRequest{
			RemoteName: opts.Name,
			PushMode:   opts.Push,
			ReplaceAll: true,
			URLs:       kept,
			WaitBound:  opts.LockWaitBound,
		})
	}
	return nil
}

// RemoteBranchStatus classifies a remote branch in [Show] when remote querying
// is enabled.
type RemoteBranchStatus string

const (
	// RemoteBranchTracked indicates the remote branch already has a local tracking reference.
	RemoteBranchTracked RemoteBranchStatus = "tracked"
	// RemoteBranchNew indicates the remote branch has not yet been fetched into a tracking reference.
	RemoteBranchNew RemoteBranchStatus = "new"
	// RemoteBranchSkipped indicates the remote branch is excluded by negative fetch refspecs.
	RemoteBranchSkipped RemoteBranchStatus = "skipped"
	// RemoteBranchStale indicates a local tracking reference whose remote counterpart no longer exists.
	RemoteBranchStale RemoteBranchStatus = "stale"
)

// RemoteBranchReport describes one remote or stale tracking branch in [Show].
type RemoteBranchReport struct {
	Name        string
	TrackingRef reference.Name
	Status      RemoteBranchStatus
}

// LocalBranchShowReport describes one local branch configured for `pull`
// against a remote in [Show].
type LocalBranchShowReport struct {
	Branch       string
	MergeSources []string
	RebaseMode   string
}

// PushMappingStatus classifies a push mapping in [Show].
type PushMappingStatus string

const (
	// PushShowCreate indicates pushing would create a new branch on the remote.
	PushShowCreate PushMappingStatus = "create"
	// PushShowDelete indicates pushing would delete an existing branch on the remote.
	PushShowDelete PushMappingStatus = "delete"
	// PushShowUpToDate indicates the local and remote branches point to the same commit.
	PushShowUpToDate PushMappingStatus = "up-to-date"
	// PushShowFastForward indicates the remote branch can be fast-forwarded to the local branch.
	PushShowFastForward PushMappingStatus = "fast-forwardable"
	// PushShowLocalOutOfDate indicates the local branch is not a descendant of the remote branch.
	PushShowLocalOutOfDate PushMappingStatus = "local-out-of-date"
)

// PushShowReport describes one local-to-remote push mapping in [Show].
type PushShowReport struct {
	Source      string
	Destination string
	Force       bool
	Status      PushMappingStatus
}

// RemoteShowReport summarizes one remote inspected by [Show].
type RemoteShowReport struct {
	Name           string
	FetchURL       string
	PushURLs       []string
	Queried        bool
	HeadCandidates []string
	TrackedLocal   []string
	RemoteBranches []RemoteBranchReport
	LocalBranches  []LocalBranchShowReport
	PushSpecs      []string
	PushMappings   []PushShowReport
}

// ShowOptions configures [Show].
type ShowOptions struct {
	Config  ConfigReader
	Names   []string
	NoQuery bool
	Dial    transport.DialOptions
	Peer    transport.Peer
	Events  EventSink
}

// DefaultShowOptions returns standard [ShowOptions].
func DefaultShowOptions() ShowOptions {
	return ShowOptions{
		Dial: transport.DefaultDialOptions(),
	}
}

// Show inspects one or more configured remotes.
func Show(ctx context.Context, target Target, opts ShowOptions) ([]RemoteShowReport, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Show is misuse")
	}
	if err := target.requireRefReader("Show"); err != nil {
		return nil, err
	}
	cfg, err := target.resolveConfigReader("Show", opts.Config)
	if err != nil {
		return nil, err
	}
	_, rawScanner, err := target.requireRefScanner("Show")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	format := target.Format()
	names := opts.Names
	if len(names) == 0 {
		summaries, lErr := cfg.ListRemotes(ctx, format)
		if lErr != nil {
			return nil, lErr
		}
		if len(summaries) == 0 {
			return nil, nil
		}
		names = make([]string, 0, len(summaries))
		for _, s := range summaries {
			names = append(names, s.Name)
		}
	}
	for _, name := range names {
		exists, _, hErr := cfg.HasConfiguredRemote(ctx, name, format)
		if hErr != nil {
			return nil, hErr
		}
		if !exists {
			return nil, &PreconditionFailedError{
				Operation: "Show",
				Check:     "remote-configured",
				Subject:   name,
				Reason:    fmt.Sprintf("no such remote %q", name),
			}
		}
	}

	trSnap, err := cfg.ResolveBranchTracking(ctx)
	if err != nil {
		return nil, err
	}

	localHeads := make(map[string]object.ID)
	localTracking := make(map[string]object.ID)
	if eErr := rawScanner.Each(ctx, "refs/", func(ent reference.Ref) error {
		if ent.Value.IsSymbolic() {
			return nil
		}
		if strings.HasPrefix(ent.Name, "refs/heads/") {
			localHeads[ent.Name] = ent.Value.TargetID()
		} else if strings.HasPrefix(ent.Name, "refs/remotes/") {
			localTracking[ent.Name] = ent.Value.TargetID()
		}
		return nil
	}); eErr != nil {
		return nil, eErr
	}

	out := make([]RemoteShowReport, 0, len(names))
	for _, name := range names {
		rem, _, rErr := resolveOperandToRemote(ctx, cfg, name, format)
		if rErr != nil {
			return nil, rErr
		}
		rep := RemoteShowReport{
			Name:     rem.Name,
			PushURLs: remote.EffectivePushURLs(rem),
			Queried:  !opts.NoQuery,
		}
		if len(rem.FetchURLs) > 0 {
			rep.FetchURL = rem.FetchURLs[0]
		}
		for _, ps := range rem.PushSpecs {
			rep.PushSpecs = append(rep.PushSpecs, ps.CanonicalString())
		}

		var localBrs []string
		for br, rName := range trSnap.BranchRemote {
			if rName == rem.Name {
				localBrs = append(localBrs, br)
			}
		}
		slices.Sort(localBrs)
		for _, br := range localBrs {
			var mergeStrs []string
			if len(trSnap.BranchMerge[br]) > 0 {
				mergeStrs = make([]string, 0, len(trSnap.BranchMerge[br]))
				for _, mr := range trSnap.BranchMerge[br] {
					mergeStrs = append(mergeStrs, mr.String())
				}
			}
			var rebaseStr string
			if rm, hasRM := trSnap.BranchRebase[br]; hasRM {
				rebaseStr = rm.String()
			}
			rep.LocalBranches = append(rep.LocalBranches, LocalBranchShowReport{
				Branch:       br,
				MergeSources: mergeStrs,
				RebaseMode:   rebaseStr,
			})
		}

		trackPrefix := "refs/remotes/" + rem.Name + "/"
		if opts.NoQuery {
			for trName := range localTracking {
				if strings.HasPrefix(trName, trackPrefix) && trName != trackPrefix+"HEAD" {
					rep.TrackedLocal = append(rep.TrackedLocal, strings.TrimPrefix(trName, trackPrefix))
				}
			}
			slices.Sort(rep.TrackedLocal)
			out = append(out, rep)
			continue
		}

		var notices []string
		listing, lErr := listPeerForRemote(ctx, rem, opts.Peer, opts.Dial, adaptTransportEvents(ctx, "Show", "list-refs", rem.Name, opts.Events, &notices))
		if lErr != nil {
			return nil, lErr
		}
		rep.HeadCandidates = guessRemoteHeadCandidates(listing)

		var remoteListed []refspec.ListedRef
		remoteHeadsByFull := make(map[string]object.ID)
		for _, sr := range listing.Refs {
			if sr.Name.String() == "HEAD" || sr.ID.IsAbsent() {
				continue
			}
			remoteListed = append(remoteListed, refspec.ListedRef{Name: sr.Name.String(), ID: sr.ID})
			if strings.HasPrefix(sr.Name.String(), "refs/heads/") {
				remoteHeadsByFull[sr.Name.String()] = sr.ID
			}
		}

		var localTrackListed []refspec.ListedRef
		for trName, id := range localTracking {
			localTrackListed = append(localTrackListed, refspec.ListedRef{Name: trName, ID: id})
		}

		for _, sr := range listing.Refs {
			full := sr.Name.String()
			if !strings.HasPrefix(full, "refs/heads/") || sr.ID.IsAbsent() {
				continue
			}
			short := strings.TrimPrefix(full, "refs/heads/")
			if refspec.IsExcludedByNegative(rem.FetchSpecs, full) {
				rep.RemoteBranches = append(rep.RemoteBranches, RemoteBranchReport{
					Name:   short,
					Status: RemoteBranchSkipped,
				})
				continue
			}
			var mappedDst string
			for _, fs := range rem.FetchSpecs {
				if !fs.Negative() {
					if dst, ok := fs.MapSourceToDestination(full); ok && dst != "" {
						mappedDst = dst
						break
					}
				}
			}
			if mappedDst == "" {
				continue
			}
			dstName, _ := reference.NewName(mappedDst)
			if _, tracked := localTracking[mappedDst]; tracked {
				rep.RemoteBranches = append(rep.RemoteBranches, RemoteBranchReport{
					Name:        short,
					TrackingRef: dstName,
					Status:      RemoteBranchTracked,
				})
			} else {
				rep.RemoteBranches = append(rep.RemoteBranches, RemoteBranchReport{
					Name:        short,
					TrackingRef: dstName,
					Status:      RemoteBranchNew,
				})
			}
		}

		for _, pc := range refspec.PlanFetchPrune(rem.FetchSpecs, remoteListed, localTrackListed) {
			short := strings.TrimPrefix(pc.LocalRef.String(), trackPrefix)
			rep.RemoteBranches = append(rep.RemoteBranches, RemoteBranchReport{
				Name:        short,
				TrackingRef: pc.LocalRef,
				Status:      RemoteBranchStale,
			})
		}

		// Compute push mappings:
		var localHeadListed []refspec.ListedRef
		for hName, hID := range localHeads {
			localHeadListed = append(localHeadListed, refspec.ListedRef{Name: hName, ID: hID})
		}
		pushSpecs := rem.PushSpecs
		if len(pushSpecs) == 0 {
			// Matching branches (`:`): every local branch matching a remote branch of the same name.
			for hName, locID := range localHeads {
				remID, existsOnRemote := remoteHeadsByFull[hName]
				if !existsOnRemote {
					continue
				}
				rep.PushMappings = append(rep.PushMappings, classifyPushShow(ctx, target.Objects(), hName, hName, locID, remID, true, false))
			}
		} else {
			mappedPush, mErr := refspec.MapPush(ctx, refspec.PushMapRequest{
				Format:     format,
				Specs:      pushSpecs,
				LocalRefs:  localHeadListed,
				RemoteRefs: remoteListed,
			})
			if mErr == nil {
				for _, mp := range mappedPush {
					dstFull := mp.Destination.String()
					if mp.Delete {
						rep.PushMappings = append(rep.PushMappings, PushShowReport{
							Destination: dstFull,
							Force:       true,
							Status:      PushShowDelete,
						})
						continue
					}
					remID, hasRem := remoteHeadsByFull[dstFull]
					rep.PushMappings = append(rep.PushMappings, classifyPushShow(ctx, target.Objects(), mp.SourceName, dstFull, mp.SourceID, remID, hasRem, mp.Force))
				}
			}
		}
		slices.SortFunc(rep.PushMappings, func(a, b PushShowReport) int {
			return cmp.Compare(a.Destination, b.Destination)
		})

		out = append(out, rep)
	}
	return out, nil
}

func classifyPushShow(ctx context.Context, objs object.Reader, src, dst string, locID, remID object.ID, hasRem, force bool) PushShowReport {
	shortSrc := strings.TrimPrefix(src, "refs/heads/")
	shortDst := strings.TrimPrefix(dst, "refs/heads/")
	if !hasRem {
		return PushShowReport{Source: shortSrc, Destination: shortDst, Force: force, Status: PushShowCreate}
	}
	if locID == remID {
		return PushShowReport{Source: shortSrc, Destination: shortDst, Force: force, Status: PushShowUpToDate}
	}
	if objs != nil {
		remObj, err1 := objs.Object(ctx, remID)
		locObj, err2 := objs.Object(ctx, locID)
		if err1 == nil && err2 == nil {
			remC, ok1 := remObj.(object.Commit)
			locC, ok2 := locObj.(object.Commit)
			if ok1 && ok2 {
				if anc, aErr := revision.IsAncestor(ctx, remC, locC); aErr == nil && anc.IsAncestor {
					return PushShowReport{Source: shortSrc, Destination: shortDst, Force: force, Status: PushShowFastForward}
				}
			}
		}
	}
	return PushShowReport{Source: shortSrc, Destination: shortDst, Force: force, Status: PushShowLocalOutOfDate}
}

// PruneOptions configures [Prune].
type PruneOptions struct {
	Config    ConfigReader
	Name      string
	DryRun    bool
	Dial      transport.DialOptions
	Peer      transport.Peer
	Committer object.Identity
	Events    EventSink
}

// DefaultPruneOptions returns standard [PruneOptions].
func DefaultPruneOptions() PruneOptions {
	return PruneOptions{
		Dial: transport.DefaultDialOptions(),
	}
}

// PruneResult summarizes the pruned or dry-run stale tracking references and
// any symbolic references left dangling.
type PruneResult struct {
	Name            string
	DryRun          bool
	Pruned          []reference.Name
	DanglingSymrefs []reference.Name
	Steps           []StepRecord
}

// Prune lists a remote and deletes stale remote-tracking references in one
// repository batch.
func Prune(ctx context.Context, target Target, opts PruneOptions) (PruneResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Prune is misuse")
	}
	if err := target.requireRefReader("Prune"); err != nil {
		return PruneResult{}, err
	}
	cfg, err := target.resolveConfigReader("Prune", opts.Config)
	if err != nil {
		return PruneResult{}, err
	}
	if opts.Name == "" {
		return PruneResult{}, &InvalidOptionsError{Operation: "Prune", Option: "Name", Reason: "Name must not be empty"}
	}
	rawReader, rawScanner, err := target.requireRefScanner("Prune")
	if err != nil {
		return PruneResult{}, err
	}
	var refStore reference.Store
	if !opts.DryRun {
		refStore, err = target.requireRefStore("Prune")
		if err != nil {
			return PruneResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return PruneResult{}, err
	}

	format := target.Format()
	exists, _, err := cfg.HasConfiguredRemote(ctx, opts.Name, format)
	if err != nil {
		return PruneResult{}, err
	}
	if !exists {
		return PruneResult{}, &PreconditionFailedError{
			Operation: "Prune",
			Check:     "remote-configured",
			Subject:   opts.Name,
			Reason:    fmt.Sprintf("no such remote %q", opts.Name),
		}
	}

	rem, _, err := resolveOperandToRemote(ctx, cfg, opts.Name, format)
	if err != nil {
		return PruneResult{}, err
	}
	var notices []string
	listing, err := listPeerForRemote(ctx, rem, opts.Peer, opts.Dial, adaptTransportEvents(ctx, "Prune", "list-refs", rem.Name, opts.Events, &notices))
	if err != nil {
		return PruneResult{}, err
	}

	var remoteListed []refspec.ListedRef
	for _, sr := range listing.Refs {
		if sr.Name.String() != "HEAD" && !sr.ID.IsAbsent() {
			remoteListed = append(remoteListed, refspec.ListedRef{Name: sr.Name.String(), ID: sr.ID})
		}
	}

	var localListed []refspec.ListedRef
	localOldIDs := make(map[reference.Name]object.ID)
	localSymrefs := make(map[reference.Name]reference.Name)
	if eErr := rawScanner.Each(ctx, "refs/remotes/", func(ent reference.Ref) error {
		if ent.Value.IsSymbolic() {
			localSymrefs[ent.ValidName] = ent.Value.Target()
			return nil
		}
		localListed = append(localListed, refspec.ListedRef{Name: ent.Name, ID: ent.Value.TargetID()})
		localOldIDs[ent.ValidName] = ent.Value.TargetID()
		return nil
	}); eErr != nil {
		return PruneResult{}, eErr
	}

	cands := refspec.PlanFetchPrune(rem.FetchSpecs, remoteListed, localListed)
	out := PruneResult{
		Name:   rem.Name,
		DryRun: opts.DryRun,
	}
	prunedSet := make(map[reference.Name]bool, len(cands))
	for _, c := range cands {
		out.Pruned = append(out.Pruned, c.LocalRef)
		prunedSet[c.LocalRef] = true
	}

	for symName, symTgt := range localSymrefs {
		if prunedSet[symTgt] {
			out.DanglingSymrefs = append(out.DanglingSymrefs, symName)
		} else if _, lErr := rawReader.Lookup(ctx, symTgt); errors.Is(lErr, reference.ErrNotExist) {
			if strings.HasPrefix(symName.String(), "refs/remotes/"+rem.Name+"/") {
				out.DanglingSymrefs = append(out.DanglingSymrefs, symName)
			}
		}
	}
	slices.SortFunc(out.DanglingSymrefs, func(a, b reference.Name) int {
		return cmp.Compare(a.String(), b.String())
	})

	if !opts.DryRun && len(cands) > 0 {
		var logIn opt.Val[reflog.Input]
		if hasCommitterIdentity(opts.Committer) {
			logIn = opt.Of(reflog.Input{
				Committer: opts.Committer,
				Message:   "remote: prune",
			})
		}
		updates := make([]reflog.BatchUpdate, 0, len(cands))
		for _, c := range cands {
			updates = append(updates, reflog.BatchUpdate{
				Name:    c.LocalRef,
				Old:     reference.ExpectID(localOldIDs[c.LocalRef]),
				New:     reference.Delete(),
				NoDeref: true,
				Log:     logIn,
			})
		}
		if _, bErr := reflog.Update(ctx, refStore, reflog.Batch{Updates: updates}); bErr != nil {
			out.Steps = append(out.Steps, StepRecord{Phase: "prune-refs", Target: rem.Name, Status: StepFailed, Detail: bErr.Error()})
			return out, bErr
		}
		out.Steps = append(out.Steps, StepRecord{Phase: "prune-refs", Target: rem.Name, Status: StepCompleted})
	}
	return out, nil
}

// UpdateOptions configures [Update].
type UpdateOptions struct {
	Config              ConfigReader
	Remotes             []remote.Remote
	Targets             []string
	Prune               PolicyMode
	Parallelism         int
	ParallelismHostCPUs bool
	HostCPUs            int
	FetchHeadSink       FetchHeadSink
	Dial                transport.DialOptions
	PeersByRemote       map[string]transport.Peer
	Transfer            remote.FetchTransferOptions
	Committer           object.Identity
	LockWaitBound       time.Duration
	Events              EventSink
}

// DefaultUpdateOptions returns standard [UpdateOptions].
func DefaultUpdateOptions() UpdateOptions {
	return UpdateOptions{
		Dial:     transport.DefaultDialOptions(),
		Transfer: remote.DefaultFetchTransferOptions(),
	}
}

// Update runs the multi-remote fetch composition over `opts.Targets`,
// defaulting an empty target list to the `"default"` group (`remotes.default`
// when configured, otherwise every remote with `skipFetchAll == false`).
func Update(ctx context.Context, target Target, opts UpdateOptions) (FetchResult, error) {
	if ctx == nil {
		panic("remotesync: nil context.Context in Update is misuse")
	}
	if err := target.requireReadStores("Update"); err != nil {
		return FetchResult{}, err
	}
	if !opts.Prune.Valid() {
		return FetchResult{}, &InvalidOptionsError{Operation: "Update", Option: "Prune", Value: opts.Prune.String(), Reason: "unknown PolicyMode"}
	}
	if opts.Parallelism < 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Update", Option: "Parallelism", Value: fmt.Sprintf("%d", opts.Parallelism), Reason: "Parallelism must be non-negative"}
	}
	if opts.ParallelismHostCPUs && opts.Parallelism != 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Update", Option: "ParallelismHostCPUs", Reason: "ParallelismHostCPUs and non-zero Parallelism are mutually exclusive"}
	}
	if opts.LockWaitBound < 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Update", Option: "LockWaitBound", Reason: "LockWaitBound must be non-negative"}
	}
	effCfg := opts.Config
	if effCfg == nil {
		effCfg = target.cfg
	}
	if effCfg == nil && len(opts.Remotes) == 0 {
		return FetchResult{}, &InvalidOptionsError{Operation: "Update", Option: "Config", Reason: "ConfigReader or Remotes is required"}
	}
	if _, err := target.requireObjPersister("Update"); err != nil {
		return FetchResult{}, err
	}
	if _, err := target.requireRefStore("Update"); err != nil {
		return FetchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}

	fOpts := DefaultFetchOptions()
	fOpts.Config = effCfg
	fOpts.Prune = opts.Prune
	fOpts.Parallelism = opts.Parallelism
	fOpts.ParallelismHostCPUs = opts.ParallelismHostCPUs
	fOpts.HostCPUs = opts.HostCPUs
	fOpts.FetchHeadSink = opts.FetchHeadSink
	fOpts.Dial = opts.Dial
	fOpts.PeersByRemote = opts.PeersByRemote
	fOpts.Transfer = opts.Transfer
	fOpts.Committer = opts.Committer
	fOpts.LockWaitBound = opts.LockWaitBound
	fOpts.Events = opts.Events

	if len(opts.Remotes) > 0 {
		sel := slices.Clone(opts.Remotes)
		if len(opts.Targets) > 0 {
			remByName := make(map[string]remote.Remote, len(opts.Remotes))
			for _, r := range opts.Remotes {
				remByName[r.Name] = r
			}
			sel = nil
			for _, tName := range opts.Targets {
				r, ok := remByName[tName]
				if !ok {
					return FetchResult{}, &PreconditionFailedError{
						Operation: "Update",
						Check:     "remote-configured",
						Subject:   tName,
						Reason:    fmt.Sprintf("no such remote %q", tName),
					}
				}
				sel = append(sel, r)
			}
		}
		fOpts.Target = FetchRemotes(sel...)
		return Fetch(ctx, target, fOpts)
	}

	format := target.Format()
	rawTargets := opts.Targets
	if len(rawTargets) == 0 {
		rawTargets = []string{"default"}
	}
	var resolved []string
	for _, tName := range rawTargets {
		members, isGrp, gErr := effCfg.LookupRemoteGroup(ctx, tName)
		if gErr != nil {
			return FetchResult{}, gErr
		}
		if isGrp {
			for _, m := range members {
				exists, _, hErr := effCfg.HasConfiguredRemote(ctx, m, format)
				if hErr != nil {
					return FetchResult{}, hErr
				}
				if !exists {
					return FetchResult{}, &PreconditionFailedError{
						Operation: "Update",
						Check:     "remote-configured",
						Subject:   m,
						Reason:    fmt.Sprintf("no such remote %q in group %q", m, tName),
					}
				}
				resolved = append(resolved, m)
			}
			continue
		}
		if tName == "default" {
			summaries, lErr := effCfg.ListRemotes(ctx, format)
			if lErr != nil {
				return FetchResult{}, lErr
			}
			for _, s := range summaries {
				if !s.SkipFetchAll {
					resolved = append(resolved, s.Name)
				}
			}
			continue
		}
		exists, _, hErr := effCfg.HasConfiguredRemote(ctx, tName, format)
		if hErr != nil {
			return FetchResult{}, hErr
		}
		if !exists {
			return FetchResult{}, &PreconditionFailedError{
				Operation: "Update",
				Check:     "remote-configured",
				Subject:   tName,
				Reason:    fmt.Sprintf("no such remote %q", tName),
			}
		}
		resolved = append(resolved, tName)
	}
	if len(resolved) == 0 {
		return FetchResult{}, nil
	}
	fOpts.Target = FetchTargets(resolved...)
	return Fetch(ctx, target, fOpts)
}
