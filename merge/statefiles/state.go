// Package statefiles decodes Git's native per-worktree operation-state files
// and reference projections over caller-supplied tree and reference readers.
//
// [ReadNative] inspects a worktree repository directory through [StateTree]
// alongside an optional [reference.Reader] view, applying canonical display
// precedence while retaining all coexisting operation records (merge, rebase,
// cherry-pick, revert, am, bisect, and notes-merge). It distinguishes corrupt
// or incomplete state ([ErrCorrupt]) from unsupported future or option-bearing
// operation records ([ErrUnknownOperation]), and projects active kinds,
// checkout-blocking ownership, protected branch and reference targets, and
// garbage-collection reachability roots.
package statefiles

import (
	"bytes"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Kind identifies a native multi-step worktree operation kind.
type Kind string

const (
	// KindMerge identifies an active merge operation (`MERGE_HEAD`).
	KindMerge Kind = "merge"
	// KindRebase identifies an active rebase operation (`rebase-merge/` or `rebase-apply/`).
	KindRebase Kind = "rebase"
	// KindCherryPick identifies an active cherry-pick operation (`CHERRY_PICK_HEAD`).
	KindCherryPick Kind = "cherry-pick"
	// KindRevert identifies an active revert operation (`REVERT_HEAD`).
	KindRevert Kind = "revert"
	// KindAM identifies an active mailbox patch-application operation (`rebase-apply/applying`).
	KindAM Kind = "am"
	// KindBisect identifies an active bisect session (`BISECT_START`).
	KindBisect Kind = "bisect"
	// KindNotesMerge identifies an active notes-merge operation (`NOTES_MERGE_PARTIAL`).
	KindNotesMerge Kind = "notes-merge"
)

// Valid reports whether k is one of the defined native operation [Kind] constants.
func (k Kind) Valid() bool {
	switch k {
	case KindMerge, KindRebase, KindCherryPick, KindRevert, KindAM, KindBisect, KindNotesMerge:
		return true
	default:
		return false
	}
}

// String returns the wire string name of k.
func (k Kind) String() string { return string(k) }

// RebaseBackend identifies the on-disk backend directory of an active rebase.
type RebaseBackend uint8

const (
	// RebaseBackendMerge denotes a merge/sequencer-backend rebase in rebase-merge/.
	RebaseBackendMerge RebaseBackend = 1
	// RebaseBackendApply denotes an apply-backend rebase in rebase-apply/.
	RebaseBackendApply RebaseBackend = 2
)

// String returns the human-readable backend name.
func (b RebaseBackend) String() string {
	switch b {
	case RebaseBackendMerge:
		return "merge"
	case RebaseBackendApply:
		return "apply"
	default:
		return "unknown"
	}
}

// MergeState holds decoded native merge state from MERGE_HEAD, MERGE_MODE,
// MERGE_MSG, SQUASH_MSG, AUTO_MERGE, MERGE_AUTOSTASH, and ORIG_HEAD.
type MergeState struct {
	Heads         []object.ID
	NoFF          bool
	HasMode       bool
	Message       []byte
	HasMessage    bool
	AutoMerge     object.ID
	AutoStash     object.ID
	OrigHead      object.ID
	SquashMessage []byte
}

// AuthorScript holds the three decoded author identity fields from an
// author-script state file.
type AuthorScript struct {
	Name  string
	Email string
	Date  string
}

// FixupKind classifies a record in rebase-merge/current-fixups.
type FixupKind uint8

const (
	// FixupSquash denotes a "squash <full-id>" record.
	FixupSquash FixupKind = 1
	// FixupFixup denotes an unflagged "fixup <full-id>" record (including -C).
	FixupFixup FixupKind = 2
	// FixupFixupAmendMessage denotes a "fixup -c <full-id>" record.
	FixupFixupAmendMessage FixupKind = 3
)

// String returns the wire command prefix of k.
func (k FixupKind) String() string {
	switch k {
	case FixupSquash:
		return "squash"
	case FixupFixup:
		return "fixup"
	case FixupFixupAmendMessage:
		return "fixup -c"
	default:
		return "unknown"
	}
}

// FixupRecord represents one accumulated squash or fixup step in current-fixups.
type FixupRecord struct {
	Kind FixupKind
	ID   object.ID
}

// RewrittenPair maps an original commit ID to its rewritten commit ID.
type RewrittenPair struct {
	OldID object.ID
	NewID object.ID
}

// UpdateRefRecord represents one three-line entry in rebase-merge/update-refs.
type UpdateRefRecord struct {
	Ref      reference.Name
	BeforeID object.ID
	AfterID  object.ID
}

// RebaseOptions holds typed option files persisted inside rebase-merge/ or rebase-apply/.
type RebaseOptions struct {
	Quiet                 bool
	Verbose               bool
	CDateIsADate          bool
	IgnoreDate            bool
	DropRedundantCommits  bool
	KeepRedundantCommits  bool
	RescheduleFailedExec  bool
	HasRescheduleChoice   bool
	AllowRerereAutoUpdate bool
	HasRerereChoice       bool
	// GPGSignOpt holds the signing key bytes following "-S" in gpg_sign_opt
	// (empty when "-S\n" selects the default key; see HasGPGSign).
	GPGSignOpt   string
	HasGPGSign   bool
	Signoff      bool
	Trailers     []string
	Dropped      bool
	Strategy     string
	StrategyOpts []string
}

// RebaseState holds decoded state for an active merge-backend or apply-backend rebase.
type RebaseState struct {
	Backend          RebaseBackend
	Interactive      bool
	HeadName         string
	DetachedHead     bool
	Onto             object.ID
	OrigHead         object.ID
	Done             []byte
	Todo             []byte
	TodoBackup       []byte
	MsgNum           int
	End              int
	HasCounts        bool
	Message          []byte
	MessageSquash    []byte
	MessageFixup     []byte
	Author           *AuthorScript
	Amend            object.ID
	StoppedSHA       object.ID
	Patch            []byte
	CurrentFixups    []FixupRecord
	RewrittenList    []RewrittenPair
	RewrittenPending []object.ID
	AutoStash        object.ID
	SquashOnto       object.ID
	UpdateRefs       []UpdateRefRecord
	RefsToDelete     []reference.Name
	RebaseHead       object.ID
	Options          RebaseOptions
	AM               *AMState
}

// SequencerAction identifies whether a cherry-pick/revert sequencer session is
// picking or reverting commits.
type SequencerAction uint8

const (
	// SequencerPick denotes a cherry-pick sequence.
	SequencerPick SequencerAction = 1
	// SequencerRevert denotes a revert sequence.
	SequencerRevert SequencerAction = 2
)

// String returns the human-readable action name.
func (a SequencerAction) String() string {
	switch a {
	case SequencerPick:
		return "pick"
	case SequencerRevert:
		return "revert"
	default:
		return "unknown"
	}
}

// SequencerOptions holds decoded options from sequencer/opts.
type SequencerOptions struct {
	NoCommit             bool
	Edit                 bool
	HasEdit              bool
	AllowEmpty           bool
	AllowEmptyMessage    bool
	DropRedundantCommits bool
	KeepRedundantCommits bool
	Signoff              bool
	RecordOrigin         bool
	AllowFF              bool
	AllowRerereAuto      bool
	HasAllowRerereAuto   bool
	Mainline             int
	Strategy             string
	GPGSign              string
	HasGPGSign           bool
	StrategyOptions      []string
	DefaultMsgCleanup    string
}

// SequencerState holds decoded state from sequencer/ and/or standalone
// CHERRY_PICK_HEAD and REVERT_HEAD step files.
type SequencerState struct {
	Action          SequencerAction
	HasDir          bool
	Head            object.ID
	AbortSafety     object.ID
	HasAbortSafety  bool
	Todo            []byte
	CherryPickHead  object.ID
	RevertHead      object.ID
	MergeMsg        []byte
	Opts            SequencerOptions
	HasOpts         bool
	AuxQuiet        []byte
	HasAuxQuiet     bool
	AuxAuthorScript []byte
}

// AMState holds decoded patch-application state from rebase-apply/.
type AMState struct {
	Next                int
	Last                int
	Applying            bool
	Rebasing            bool
	DirtyIndex          bool
	ThreeWay            bool
	Quiet               bool
	Sign                bool
	UTF8                bool
	HasUTF8             bool
	MessageID           bool
	RerereAutoUpdate    bool
	HasRerereAutoUpdate bool
	Keep                string
	Scissors            string
	QuotedCR            string
	ApplyOpt            []string
	Author              *AuthorScript
	AbortSafety         object.ID
	OriginalCommit      object.ID
	Rewritten           []RewrittenPair
	Patch               []byte
	HasPatch            bool
	PatchMergeIndex     []byte
	Msg                 []byte
	Info                []byte
	FinalCommit         []byte
	Mails               map[int][]byte
}

// BisectState holds decoded bisection state from BISECT_* files and references.
type BisectState struct {
	Start          string
	StartBranch    reference.Name
	StartCommit    object.ID
	Names          []string
	HasNames       bool
	BadTerm        string
	GoodTerm       string
	HasTerms       bool
	Log            []byte
	AncestorsOK    bool
	FirstParent    bool
	ExpectedRev    object.ID
	BisectHead     object.ID
	ResetWhenFound string
	Run            []byte
}

// NotesMergeState holds decoded notes-merge state from NOTES_MERGE_REF,
// NOTES_MERGE_PARTIAL, and NOTES_MERGE_WORKTREE.
//
// When Incomplete is true (NOTES_MERGE_PARTIAL or a non-empty
// NOTES_MERGE_WORKTREE exists without NOTES_MERGE_REF), only notes-merge
// abandonment or another notes-merge conflict installation is affected;
// [State.Kinds] omits [KindNotesMerge] while [State.HasIncompleteNotesMerge]
// reports true and [State.ReachabilityRoots] retains Partial.
type NotesMergeState struct {
	Incomplete          bool
	Destination         reference.Name
	Partial             object.ID
	WorktreeConflictIDs []object.ID
}

// State holds the complete native operation-state snapshot of a worktree.
type State struct {
	DisplayKind    Kind
	Merge          *MergeState
	Rebase         *RebaseState
	CherryPickHead object.ID
	RevertHead     object.ID
	Sequencer      *SequencerState
	AM             *AMState
	Bisect         *BisectState
	NotesMerge     *NotesMergeState
	AutoMerge      object.ID
	OrigHead       object.ID
	RebaseHead     object.ID
}

// Kinds returns all active operation kinds in canonical display precedence
// order.
//
// An incomplete notes merge ([NotesMergeState.Incomplete] == true) is omitted
// from Kinds because it blocks nothing except installing another notes-merge
// conflict; inspect [State.HasIncompleteNotesMerge] when starting or aborting a
// notes merge.
func (s State) Kinds() []Kind {
	var out []Kind
	if s.Merge != nil {
		out = append(out, KindMerge)
	}
	if s.AM != nil {
		out = append(out, KindAM)
	}
	if s.Rebase != nil {
		out = append(out, KindRebase)
	}
	if s.CherryPickHead.IsSet() || (s.Sequencer != nil && s.Sequencer.Action == SequencerPick) {
		out = append(out, KindCherryPick)
	}
	if s.RevertHead.IsSet() || (s.Sequencer != nil && s.Sequencer.Action == SequencerRevert) {
		out = append(out, KindRevert)
	}
	if s.Bisect != nil {
		out = append(out, KindBisect)
	}
	if s.NotesMerge != nil && !s.NotesMerge.Incomplete {
		out = append(out, KindNotesMerge)
	}
	return out
}

// InProgress reports whether at least one ready native operation is active.
func (s State) InProgress() bool {
	return len(s.Kinds()) > 0
}

// HasIncompleteNotesMerge reports whether residual NOTES_MERGE_PARTIAL or
// non-empty NOTES_MERGE_WORKTREE state exists without NOTES_MERGE_REF.
func (s State) HasIncompleteNotesMerge() bool {
	return s.NotesMerge != nil && s.NotesMerge.Incomplete
}

// BlocksCheckout reports whether an active operation owns worktree/index state
// that forbids ordinary branch switching or checkout (true for merge, rebase,
// am, cherry-pick, revert, and sequencer; false when only bisect or notes-merge
// is active).
func (s State) BlocksCheckout() bool {
	return s.Merge != nil ||
		s.Rebase != nil ||
		s.AM != nil ||
		s.CherryPickHead.IsSet() ||
		s.RevertHead.IsSet() ||
		s.Sequencer != nil
}

// ProtectedRefs returns the sorted, deduplicated reference names owned or
// targeted by active rebase (`head-name` when attached and `update-refs`
// targets) and bisection (`BISECT_START` when naming a branch).
func (s State) ProtectedRefs() []reference.Name {
	var refs []reference.Name
	if s.Rebase != nil {
		if !s.Rebase.DetachedHead && s.Rebase.HeadName != "" && s.Rebase.HeadName != "detached HEAD" {
			if n, err := reference.NewName(s.Rebase.HeadName); err == nil {
				refs = append(refs, n)
			}
		}
		for _, rec := range s.Rebase.UpdateRefs {
			if !rec.Ref.IsZero() {
				refs = append(refs, rec.Ref)
			}
		}
	}
	if s.Bisect != nil && !s.Bisect.StartBranch.IsZero() {
		refs = append(refs, s.Bisect.StartBranch)
	}
	if len(refs) == 0 {
		return nil
	}
	slices.SortFunc(refs, reference.Compare)
	return slices.Compact(refs)
}

// ReachabilityRoots returns all valid non-null [object.ID] values referenced
// across s in sorted, deduplicated order so garbage collection retains every
// commit, tree, or stash referenced by active or residual state files.
func (s State) ReachabilityRoots() []object.ID {
	var ids []object.ID
	add := func(id object.ID) {
		if id.IsSet() && !id.IsNull() {
			ids = append(ids, id)
		}
	}
	addSlice := func(list []object.ID) {
		for _, id := range list {
			add(id)
		}
	}
	addAM := func(am *AMState) {
		if am == nil {
			return
		}
		add(am.AbortSafety)
		add(am.OriginalCommit)
		for _, pair := range am.Rewritten {
			add(pair.OldID)
			add(pair.NewID)
		}
	}

	add(s.CherryPickHead)
	add(s.RevertHead)
	add(s.RebaseHead)
	add(s.AutoMerge)
	add(s.OrigHead)

	if s.Merge != nil {
		addSlice(s.Merge.Heads)
		add(s.Merge.AutoMerge)
		add(s.Merge.AutoStash)
		add(s.Merge.OrigHead)
	}
	if s.Rebase != nil {
		add(s.Rebase.Onto)
		add(s.Rebase.OrigHead)
		add(s.Rebase.Amend)
		add(s.Rebase.StoppedSHA)
		for _, fx := range s.Rebase.CurrentFixups {
			add(fx.ID)
		}
		for _, pair := range s.Rebase.RewrittenList {
			add(pair.OldID)
			add(pair.NewID)
		}
		addSlice(s.Rebase.RewrittenPending)
		add(s.Rebase.AutoStash)
		add(s.Rebase.SquashOnto)
		for _, rec := range s.Rebase.UpdateRefs {
			add(rec.BeforeID)
			add(rec.AfterID)
		}
		add(s.Rebase.RebaseHead)
		addAM(s.Rebase.AM)
	}
	if s.Sequencer != nil {
		add(s.Sequencer.Head)
		add(s.Sequencer.AbortSafety)
		add(s.Sequencer.CherryPickHead)
		add(s.Sequencer.RevertHead)
	}
	addAM(s.AM)
	if s.Bisect != nil {
		add(s.Bisect.StartCommit)
		add(s.Bisect.ExpectedRev)
		add(s.Bisect.BisectHead)
	}
	if s.NotesMerge != nil {
		add(s.NotesMerge.Partial)
	}

	return object.NormalizeIDSet(ids)
}

func cloneAMState(am *AMState) *AMState {
	if am == nil {
		return nil
	}
	cp := *am
	cp.ApplyOpt = slices.Clone(am.ApplyOpt)
	if am.Author != nil {
		ac := *am.Author
		cp.Author = &ac
	}
	cp.Rewritten = slices.Clone(am.Rewritten)
	cp.Patch = bytes.Clone(am.Patch)
	cp.Msg = bytes.Clone(am.Msg)
	cp.Info = bytes.Clone(am.Info)
	cp.FinalCommit = bytes.Clone(am.FinalCommit)
	cp.PatchMergeIndex = bytes.Clone(am.PatchMergeIndex)
	if am.Mails != nil {
		cp.Mails = make(map[int][]byte, len(am.Mails))
		for k, v := range am.Mails {
			cp.Mails[k] = bytes.Clone(v)
		}
	}
	return &cp
}

// Clone returns a deep copy of s with independent nested structs, slices, and
// byte buffers, or nil when s is nil.
func (s *State) Clone() *State {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Merge != nil {
		mc := *s.Merge
		mc.Heads = slices.Clone(s.Merge.Heads)
		mc.Message = bytes.Clone(s.Merge.Message)
		mc.SquashMessage = bytes.Clone(s.Merge.SquashMessage)
		cp.Merge = &mc
	}
	if s.Rebase != nil {
		rc := *s.Rebase
		rc.Done = bytes.Clone(s.Rebase.Done)
		rc.Todo = bytes.Clone(s.Rebase.Todo)
		rc.TodoBackup = bytes.Clone(s.Rebase.TodoBackup)
		rc.Message = bytes.Clone(s.Rebase.Message)
		rc.MessageSquash = bytes.Clone(s.Rebase.MessageSquash)
		rc.MessageFixup = bytes.Clone(s.Rebase.MessageFixup)
		if s.Rebase.Author != nil {
			ac := *s.Rebase.Author
			rc.Author = &ac
		}
		rc.Patch = bytes.Clone(s.Rebase.Patch)
		rc.CurrentFixups = slices.Clone(s.Rebase.CurrentFixups)
		rc.RewrittenList = slices.Clone(s.Rebase.RewrittenList)
		rc.RewrittenPending = slices.Clone(s.Rebase.RewrittenPending)
		rc.UpdateRefs = slices.Clone(s.Rebase.UpdateRefs)
		rc.RefsToDelete = slices.Clone(s.Rebase.RefsToDelete)
		rc.Options.Trailers = slices.Clone(s.Rebase.Options.Trailers)
		rc.Options.StrategyOpts = slices.Clone(s.Rebase.Options.StrategyOpts)
		rc.AM = cloneAMState(s.Rebase.AM)
		cp.Rebase = &rc
	}
	if s.Sequencer != nil {
		sc := *s.Sequencer
		sc.Todo = bytes.Clone(s.Sequencer.Todo)
		sc.MergeMsg = bytes.Clone(s.Sequencer.MergeMsg)
		sc.Opts.StrategyOptions = slices.Clone(s.Sequencer.Opts.StrategyOptions)
		sc.AuxQuiet = bytes.Clone(s.Sequencer.AuxQuiet)
		sc.AuxAuthorScript = bytes.Clone(s.Sequencer.AuxAuthorScript)
		cp.Sequencer = &sc
	}
	cp.AM = cloneAMState(s.AM)
	if s.Bisect != nil {
		bc := *s.Bisect
		bc.Names = slices.Clone(s.Bisect.Names)
		bc.Log = bytes.Clone(s.Bisect.Log)
		bc.Run = bytes.Clone(s.Bisect.Run)
		cp.Bisect = &bc
	}
	if s.NotesMerge != nil {
		nc := *s.NotesMerge
		nc.WorktreeConflictIDs = slices.Clone(s.NotesMerge.WorktreeConflictIDs)
		cp.NotesMerge = &nc
	}
	return &cp
}
