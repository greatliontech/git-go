package describe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

const (
	// DefaultMaxCandidates is the default number of candidate references
	// discovered before completing exact commit distances.
	DefaultMaxCandidates = 10
	// DefaultDirtySuffix is the default suffix appended when a probed worktree
	// has tracked index or worktree modifications.
	DefaultDirtySuffix = "-dirty"
	// DefaultBrokenSuffix is the default suffix appended when worktree status
	// probing fails while CheckBroken is enabled.
	DefaultBrokenSuffix = "-broken"
)

// NameScope selects which reference namespaces and tag kinds are eligible to
// describe commits.
type NameScope uint8

const (
	// ScopeAnnotatedTags (the default) admits only annotated tag objects under
	// "refs/tags/", while tracking encountered lightweight tags for diagnostics.
	ScopeAnnotatedTags NameScope = iota
	// ScopeAllTags admits both annotated and lightweight tags under "refs/tags/".
	ScopeAllTags
	// ScopeAllRefs admits references under "refs/" (excluding root references
	// outside "refs/" such as "HEAD").
	ScopeAllRefs
)

// Valid reports whether s is a recognized [NameScope].
func (s NameScope) Valid() bool {
	return s <= ScopeAllRefs
}

// String returns the human-readable name of s.
func (s NameScope) String() string {
	switch s {
	case ScopeAnnotatedTags:
		return "annotated-tags"
	case ScopeAllTags:
		return "all-tags"
	case ScopeAllRefs:
		return "all-refs"
	default:
		return fmt.Sprintf("NameScope(%d)", uint8(s))
	}
}

// CandidatePriority ranks candidate references that peel to the same commit.
type CandidatePriority uint8

const (
	// PriorityOtherRef identifies a non-tag reference under "refs/" (such as a
	// branch or remote-tracking reference in ScopeAllRefs).
	PriorityOtherRef CandidatePriority = iota
	// PriorityLightweightTag identifies a direct (unannotated) tag reference
	// under "refs/tags/".
	PriorityLightweightTag
	// PriorityAnnotatedTag identifies a reference pointing to an annotated tag
	// object that peels to the target commit.
	PriorityAnnotatedTag
)

// Valid reports whether p is a recognized [CandidatePriority].
func (p CandidatePriority) Valid() bool {
	return p <= PriorityAnnotatedTag
}

// String returns the human-readable priority label of p.
func (p CandidatePriority) String() string {
	switch p {
	case PriorityOtherRef:
		return "other-ref"
	case PriorityLightweightTag:
		return "lightweight-tag"
	case PriorityAnnotatedTag:
		return "annotated-tag"
	default:
		return fmt.Sprintf("CandidatePriority(%d)", uint8(p))
	}
}

type sliceScanner struct {
	refs []reference.Ref
}

var (
	_ ReferenceView = (*sliceScanner)(nil)
)

func normalizeSliceRefEntry(r reference.Ref) reference.Ref {
	cloned := reference.Ref{
		Name:     r.Name,
		RawBytes: slices.Clone(r.RawBytes),
	}
	if r.Broken {
		cloned.Broken = true
		cloned.BrokenDetail = r.BrokenDetail
		return cloned
	}
	vName, err := reference.NewName(r.Name)
	if err != nil {
		detail := r.BrokenDetail
		if detail == "" {
			detail = err.Error()
		}
		cloned.Broken = true
		cloned.BrokenDetail = detail
		return cloned
	}
	if r.Value.IsZero() {
		detail := r.BrokenDetail
		if detail == "" {
			detail = "unset reference value"
		}
		cloned.Broken = true
		cloned.BrokenDetail = detail
		return cloned
	}
	cloned.ValidName = vName
	cloned.Value = r.Value
	return cloned
}

// SliceScanner constructs a pure, read-only [ReferenceView] (satisfying both
// [reference.Scanner] and [reference.Reader] for symbolic-reference and HEAD
// resolution within the slice) over a cloned, normalized, unsigned-byte-sorted,
// deduplicated copy of refs. When refs contains duplicate Name entries, the
// last entry for that Name wins.
func SliceScanner(refs []reference.Ref) ReferenceView {
	if len(refs) == 0 {
		return &sliceScanner{}
	}
	byName := make(map[string]reference.Ref, len(refs))
	for _, r := range refs {
		byName[r.Name] = normalizeSliceRefEntry(r)
	}
	sorted := make([]reference.Ref, 0, len(byName))
	for _, r := range byName {
		sorted = append(sorted, r)
	}
	slices.SortFunc(sorted, func(a, b reference.Ref) int {
		return strings.Compare(a.Name, b.Name)
	})
	return &sliceScanner{refs: sorted}
}

func (s *sliceScanner) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	assertContext(ctx)
	if fn == nil {
		panic("describe: nil callback in SliceScanner.Each is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	startIdx, _ := slices.BinarySearchFunc(s.refs, prefix, func(r reference.Ref, p string) int {
		return strings.Compare(r.Name, p)
	})
	for i := startIdx; i < len(s.refs); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := s.refs[i]
		if !strings.HasPrefix(r.Name, prefix) {
			break
		}
		item := r
		item.RawBytes = slices.Clone(r.RawBytes)
		if err := fn(item); err != nil {
			return err
		}
	}
	return nil
}

func (s *sliceScanner) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	assertContext(ctx)
	if _, err := reference.NewName(name.String()); err != nil {
		return reference.Value{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	raw := name.String()
	idx, found := slices.BinarySearchFunc(s.refs, raw, func(r reference.Ref, target string) int {
		return strings.Compare(r.Name, target)
	})
	if !found {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	r := s.refs[idx]
	if r.Broken || r.Value.IsZero() {
		return reference.Value{}, &reference.CorruptError{
			Location: raw,
			Detail:   r.BrokenDetail,
		}
	}
	return r.Value, nil
}

// CompilePatterns compiles glob patterns via compiler in case-sensitive
// non-pathname mode (`Pathname: false, CaseFold: false`) into reusable
// [pattern.Matcher] values for [Options.Include] and [Options.Exclude].
func CompilePatterns(compiler pattern.GlobCompiler, patterns ...string) ([]pattern.Matcher, error) {
	if compiler == nil {
		return nil, &InvalidOptionsError{
			Option: "Compiler",
			Reason: "nil pattern.GlobCompiler",
		}
	}
	if fn, ok := compiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return nil, &InvalidOptionsError{
			Option: "Compiler",
			Reason: "nil pattern.GlobCompilerFunc",
		}
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	compiled := make([]pattern.Matcher, len(patterns))
	for i, pat := range patterns {
		if strings.ContainsRune(pat, '\x00') {
			return nil, &InvalidOptionsError{
				Option: "Patterns",
				Value:  pat,
				Reason: "pattern must not contain NUL byte",
			}
		}
		m, err := compiler.CompileGlob(pat, pattern.GlobOptions{})
		if err != nil {
			return nil, &InvalidOptionsError{
				Option: "Patterns",
				Value:  pat,
				Reason: err.Error(),
				Cause:  err,
			}
		}
		if m == nil {
			return nil, &InvalidOptionsError{
				Option: "Patterns",
				Value:  pat,
				Reason: "compiler returned nil pattern.Matcher",
			}
		}
		if fn, ok := m.(pattern.Func); ok && fn == nil {
			return nil, &InvalidOptionsError{
				Option: "Patterns",
				Value:  pat,
				Reason: "compiler returned nil pattern.Func",
			}
		}
		compiled[i] = m
	}
	return compiled, nil
}

type knownCandidate struct {
	refName           reference.Name
	rawRefName        string
	storedPath        string
	displayName       string
	embeddedTagName   string
	tagID             object.ID
	immediateTargetID object.ID
	peeledID          object.ID
	priority          CandidatePriority
	tagNameMismatch   bool
	peeledIsCommit    bool

	outerTag      object.Tag
	hasTaggerTime bool
	taggerTime    int64
}

func (c *knownCandidate) loadTaggerTime(ctx context.Context) (int64, error) {
	if c.hasTaggerTime {
		return c.taggerTime, nil
	}
	if c.outerTag == nil {
		c.hasTaggerTime = true
		c.taggerTime = 0
		return 0, nil
	}
	ident, ok, err := c.outerTag.Tagger(ctx)
	if err != nil {
		return 0, object.AttachSourceErrorID(c.outerTag.ID(), err)
	}
	if ok {
		c.taggerTime = ident.When.Seconds
	}
	c.hasTaggerTime = true
	return c.taggerTime, nil
}

func (c *knownCandidate) toCandidateMatch(depth, discoveryOrder int) CandidateMatch {
	var commitID object.ID
	if c.peeledIsCommit {
		commitID = c.peeledID
	}
	return CandidateMatch{
		RefName:           c.refName,
		DisplayName:       c.displayName,
		EmbeddedTagName:   c.embeddedTagName,
		TagID:             c.tagID,
		ImmediateTargetID: c.immediateTargetID,
		CommitID:          commitID,
		Priority:          c.priority,
		TagNameMismatch:   c.tagNameMismatch,
		Depth:             depth,
		DiscoveryOrder:    discoveryOrder,
	}
}

type candidateInventory struct {
	// knownNames holds one winning entry per peeled object ID (including
	// non-commit or absent targets) so len(knownNames) equals the exact known
	// peeled-name count used to bound candidate discovery.
	knownNames map[object.ID]*knownCandidate
	// commitNames holds the subset of knownNames whose peeled target is an
	// existing commit object in objs.
	commitNames map[object.ID]*knownCandidate
}

func canonicalCycle(loop []object.ID) []object.ID {
	return revision.CanonicalCycle(loop)
}

func isAbsentOrPromised(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised)
}

func materializeObject(ctx context.Context, obj object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !object.HasInMemoryPayload(obj) {
		if _, err := obj.Size(ctx); err != nil {
			return object.AttachSourceErrorID(obj.ID(), err)
		}
	}
	return nil
}

func isUnpersistedKnownCommit(err error, targetID, knownCommitID object.ID) bool {
	if err == nil || !knownCommitID.IsSet() || targetID != knownCommitID {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, promisor.ErrPromised) {
		return false
	}
	return errors.Is(err, object.ErrNotFound)
}

// peelCandidateTarget resolves refTargetID against objs without implicit
// promisor fetches, peeling any annotated tag chain with cycle detection.
// Missing or absent-promised objects fall back to unannotated non-commit
// entries in knownNames (unless refTargetID or a peeled KindCommit target
// matches knownCommitID for an unpersisted in-memory query commit) while
// corrupt/malformed/cycle/storage errors fail.
func peelCandidateTarget(
	ctx context.Context,
	objs object.Reader,
	refTargetID object.ID,
	knownCommitID object.ID,
) (
	peeledID object.ID,
	outerTag object.Tag,
	embeddedName string,
	immediateTargetID object.ID,
	isAnnotated bool,
	peeledIsCommit bool,
	err error,
) {
	obj, oErr := objs.Object(ctx, refTargetID)
	if oErr != nil {
		if isUnpersistedKnownCommit(oErr, refTargetID, knownCommitID) {
			return refTargetID, nil, "", object.ID{}, false, true, nil
		}
		if isAbsentOrPromised(oErr) {
			return refTargetID, nil, "", object.ID{}, false, false, nil
		}
		return object.ID{}, nil, "", object.ID{}, false, false, object.AttachSourceErrorID(refTargetID, oErr)
	}
	if mErr := materializeObject(ctx, obj); mErr != nil {
		if isUnpersistedKnownCommit(mErr, refTargetID, knownCommitID) {
			return refTargetID, nil, "", object.ID{}, false, true, nil
		}
		if isAbsentOrPromised(mErr) {
			return refTargetID, nil, "", object.ID{}, false, false, nil
		}
		return object.ID{}, nil, "", object.ID{}, false, false, mErr
	}

	if obj.Kind() != object.KindTag {
		return refTargetID, nil, "", object.ID{}, false, obj.Kind() == object.KindCommit, nil
	}

	firstTag, ok := obj.(object.Tag)
	if !ok {
		upgraded, uErr := object.NewLazyObject(obj.ID(), object.KindTag, obj, objs)
		if uErr != nil {
			return object.ID{}, nil, "", object.ID{}, false, false, uErr
		}
		firstTag = upgraded.(object.Tag)
	}

	tagName, nErr := firstTag.Name(ctx)
	if nErr != nil {
		return object.ID{}, nil, "", object.ID{}, false, false, object.AttachSourceErrorID(firstTag.ID(), nErr)
	}
	firstTarget, tErr := firstTag.Target(ctx)
	if tErr != nil {
		return object.ID{}, nil, "", object.ID{}, false, false, object.AttachSourceErrorID(firstTag.ID(), tErr)
	}
	immID := firstTarget.ID()
	if !immID.IsSet() || immID.IsNull() {
		return object.ID{}, nil, "", object.ID{}, false, false, &object.InvalidLookupArgumentError{ID: immID}
	}
	if immID.Format() != refTargetID.Format() {
		return object.ID{}, nil, "", object.ID{}, false, false, &object.FormatMismatchError{
			Expected: refTargetID.Format(),
			Actual:   immID.Format(),
			ID:       immID,
		}
	}

	seenIDs := []object.ID{firstTag.ID()}
	seenIndex := map[object.ID]int{firstTag.ID(): 0}
	next := firstTarget

	for next.Kind() == object.KindTag {
		nid := next.ID()
		if startIdx, dup := seenIndex[nid]; dup {
			return object.ID{}, nil, "", object.ID{}, false, false, &revision.GraphCycleError{
				Cycle: canonicalCycle(seenIDs[startIdx:]),
			}
		}
		seenIndex[nid] = len(seenIDs)
		seenIDs = append(seenIDs, nid)

		nextObj, nextErr := objs.Object(ctx, nid)
		if nextErr != nil {
			if isAbsentOrPromised(nextErr) {
				return refTargetID, nil, "", object.ID{}, false, false, nil
			}
			return object.ID{}, nil, "", object.ID{}, false, false, object.AttachSourceErrorID(nid, nextErr)
		}
		if mErr := materializeObject(ctx, nextObj); mErr != nil {
			if isAbsentOrPromised(mErr) {
				return refTargetID, nil, "", object.ID{}, false, false, nil
			}
			return object.ID{}, nil, "", object.ID{}, false, false, mErr
		}
		if nextObj.Kind() != object.KindTag {
			return object.ID{}, nil, "", object.ID{}, false, false, &object.UnexpectedObjectTypeError{
				ID:       nid,
				Expected: object.KindTag,
				Actual:   nextObj.Kind(),
			}
		}
		tg, ok := nextObj.(object.Tag)
		if !ok {
			upgraded, uErr := object.NewLazyObject(nid, object.KindTag, nextObj, objs)
			if uErr != nil {
				return object.ID{}, nil, "", object.ID{}, false, false, uErr
			}
			tg = upgraded.(object.Tag)
		}
		stepTarget, sErr := tg.Target(ctx)
		if sErr != nil {
			return object.ID{}, nil, "", object.ID{}, false, false, object.AttachSourceErrorID(nid, sErr)
		}
		if !stepTarget.ID().IsSet() || stepTarget.ID().IsNull() {
			return object.ID{}, nil, "", object.ID{}, false, false, &object.InvalidLookupArgumentError{ID: stepTarget.ID()}
		}
		if stepTarget.ID().Format() != refTargetID.Format() {
			return object.ID{}, nil, "", object.ID{}, false, false, &object.FormatMismatchError{
				Expected: refTargetID.Format(),
				Actual:   stepTarget.ID().Format(),
				ID:       stepTarget.ID(),
			}
		}
		next = stepTarget
	}

	finalID := next.ID()
	isCommit := false
	if next.Kind() == object.KindCommit {
		cObj, cErr := objs.Object(ctx, finalID)
		if cErr != nil {
			if isUnpersistedKnownCommit(cErr, finalID, knownCommitID) {
				isCommit = true
			} else if !isAbsentOrPromised(cErr) {
				return object.ID{}, nil, "", object.ID{}, false, false, object.AttachSourceErrorID(finalID, cErr)
			}
		} else if mErr := materializeObject(ctx, cObj); mErr != nil {
			if isUnpersistedKnownCommit(mErr, finalID, knownCommitID) {
				isCommit = true
			} else if !isAbsentOrPromised(mErr) {
				return object.ID{}, nil, "", object.ID{}, false, false, mErr
			}
		} else if cObj.Kind() != object.KindCommit {
			return object.ID{}, nil, "", object.ID{}, false, false, &object.UnexpectedObjectTypeError{
				ID:       finalID,
				Expected: object.KindCommit,
				Actual:   cObj.Kind(),
			}
		} else {
			isCommit = true
		}
	}

	return finalID, firstTag, tagName, immID, finalID != refTargetID, isCommit, nil
}

func hasAnyActiveReplacement(objs object.Reader, expectedFmt object.Format) bool {
	return revision.HasActiveReplacements(objs, expectedFmt)
}

func collectCandidateInventory(
	ctx context.Context,
	objs object.Reader,
	refs reference.Scanner,
	scope NameScope,
	includeMatchers, excludeMatchers []pattern.Matcher,
	allowCustomRefNamespaces bool,
	expectedFmt object.Format,
	knownCommitID object.ID,
) (*candidateInventory, error) {
	readCtx := promisor.WithoutFetch(ctx)
	scanPrefix := "refs/tags/"
	if scope == ScopeAllRefs {
		scanPrefix = "refs/"
	}

	refReader, hasRefReader := reference.UnwrapAs[reference.Reader](refs)
	hasPatterns := len(includeMatchers) > 0 || len(excludeMatchers) > 0
	hasActiveReplace := hasAnyActiveReplacement(objs, expectedFmt)
	hasActivePromisor, promErr := promisor.HasActivePromisor(readCtx, objs)
	if promErr != nil {
		return nil, promErr
	}
	accel, hasAccel := object.UnwrapAs[revision.GraphAccelerator](objs)

	inv := &candidateInventory{
		knownNames:  make(map[object.ID]*knownCandidate),
		commitNames: make(map[object.ID]*knownCandidate),
	}

	scanFn := refs.Each
	if ps, ok := reference.UnwrapAs[reference.PeeledScanner](refs); ok {
		scanFn = ps.EachPeeled
	}

	err := scanFn(readCtx, scanPrefix, func(r reference.Ref) error {
		if err := readCtx.Err(); err != nil {
			return err
		}
		if r.Broken || !strings.HasPrefix(r.Name, scanPrefix) {
			return nil
		}

		isTag := strings.HasPrefix(r.Name, "refs/tags/")
		var matchTarget string
		if isTag {
			matchTarget = r.Name[len("refs/tags/"):]
		} else if scope == ScopeAllRefs {
			if hasPatterns {
				switch {
				case strings.HasPrefix(r.Name, "refs/heads/"):
					matchTarget = r.Name[len("refs/heads/"):]
				case strings.HasPrefix(r.Name, "refs/remotes/"):
					matchTarget = r.Name[len("refs/remotes/"):]
				case allowCustomRefNamespaces:
					matchTarget = r.Name[len("refs/"):]
				default:
					return nil
				}
			}
		} else {
			return nil
		}

		for _, ex := range excludeMatchers {
			if ex.Match(matchTarget) {
				return nil
			}
		}
		if len(includeMatchers) > 0 {
			matched := false
			for _, inc := range includeMatchers {
				if inc.Match(matchTarget) {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}

		refName := r.ValidName
		if refName.IsZero() {
			parsed, nErr := reference.NewName(r.Name)
			if nErr != nil {
				return nil
			}
			refName = parsed
		}

		var targetID object.ID
		switch {
		case r.Value.IsSymbolic():
			if !hasRefReader || refReader == nil {
				return nil
			}
			res, resErr := reference.Resolve(readCtx, refReader, refName)
			if resErr != nil {
				if errors.Is(resErr, reference.ErrNotExist) || errors.Is(resErr, reference.ErrUnresolvable) {
					return nil
				}
				return resErr
			}
			if res.Unborn || !res.ID.IsSet() || res.ID.IsNull() {
				return nil
			}
			targetID = res.ID
		case r.Value.IsDirect():
			targetID = r.Value.TargetID()
			if !targetID.IsSet() || targetID.IsNull() {
				return nil
			}
		default:
			return nil
		}

		if expectedFmt.Valid() && targetID.Format() != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   targetID.Format(),
				ID:       targetID,
			}
		}

		var (
			peeledID     object.ID
			outerTag     object.Tag
			embeddedName string
			immID        object.ID
			isAnnotated  bool
			isCommit     bool
			fastPathDone bool
		)
		if r.Value.IsDirect() && r.PeelCertified && !hasActiveReplace {
			if _, hasPeeled := r.Value.PeeledID(); !hasPeeled {
				if targetID == knownCommitID {
					peeledID = targetID
					isCommit = true
					fastPathDone = true
				} else if hasAccel && !hasActivePromisor {
					if _, present, gErr := accel.CommitterTime(readCtx, targetID); gErr == nil && present {
						peeledID = targetID
						isCommit = true
						fastPathDone = true
					}
				}
			}
		}
		if !fastPathDone {
			var pErr error
			peeledID, outerTag, embeddedName, immID, isAnnotated, isCommit, pErr = peelCandidateTarget(readCtx, objs, targetID, knownCommitID)
			if pErr != nil {
				return pErr
			}
		}

		var prio CandidatePriority
		switch {
		case isAnnotated:
			prio = PriorityAnnotatedTag
		case isTag:
			prio = PriorityLightweightTag
		default:
			prio = PriorityOtherRef
		}

		var storedPath string
		if scope == ScopeAllRefs {
			storedPath = r.Name[len("refs/"):]
		} else {
			storedPath = r.Name[len("refs/tags/"):]
		}

		cand := &knownCandidate{
			refName:        refName,
			rawRefName:     r.Name,
			storedPath:     storedPath,
			peeledID:       peeledID,
			priority:       prio,
			peeledIsCommit: isCommit,
			outerTag:       outerTag,
		}
		if isAnnotated {
			cand.tagID = targetID
			cand.embeddedTagName = embeddedName
			cand.immediateTargetID = immID
			if scope == ScopeAllRefs {
				cand.displayName = "tags/" + embeddedName
			} else {
				cand.displayName = embeddedName
			}
			if isTag {
				cand.tagNameMismatch = embeddedName != r.Name[len("refs/tags/"):]
			} else if len(storedPath) >= 5 {
				cand.tagNameMismatch = embeddedName != storedPath[5:]
			} else {
				cand.tagNameMismatch = true
			}
		} else {
			cand.displayName = storedPath
		}

		existing := inv.knownNames[peeledID]
		replace, rErr := shouldReplaceCandidate(readCtx, existing, cand)
		if rErr != nil {
			return rErr
		}
		if replace {
			inv.knownNames[peeledID] = cand
			if cand.peeledIsCommit {
				inv.commitNames[peeledID] = cand
			} else {
				delete(inv.commitNames, peeledID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inv, nil
}

func shouldReplaceCandidate(ctx context.Context, existing, incoming *knownCandidate) (bool, error) {
	if existing == nil {
		return true, nil
	}
	if incoming.priority != existing.priority {
		return incoming.priority > existing.priority, nil
	}
	if incoming.priority == PriorityAnnotatedTag {
		exTime, err := existing.loadTaggerTime(ctx)
		if err != nil {
			return false, err
		}
		inTime, err := incoming.loadTaggerTime(ctx)
		if err != nil {
			return false, err
		}
		if inTime != exTime {
			return inTime > exTime, nil
		}
	}
	return strings.Compare(incoming.rawRefName, existing.rawRefName) < 0, nil
}
