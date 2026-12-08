package reference

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/greatliontech/git-go/object"
)

// PlannedBatch holds the validated, conflict-checked execution plan for a [Batch].
type PlannedBatch struct {
	Profile       string
	Outcomes      []UpdateOutcome
	Effects       []WriteEffect
	TargetNames   []Name
	EffExisting   map[string]SnapshotEntry
	FinalState    map[string]SnapshotEntry
	EffFinalState map[string]SnapshotEntry
	TxUpdates     []TransactionUpdate
}

// BatchPlanHooks provides optional stage callbacks for [PlanBatchWithHooks] so
// co-committed layers (such as reference/reflog) can participate in exact batch
// validation order without coupling package reference to history types.
type BatchPlanHooks struct {
	PreCancel     func() error
	ValidateTier2 func(effExisting map[string]SnapshotEntry, targetNames []Name, resErrs []error) error
	ValidateTier4 func(effExisting map[string]SnapshotEntry, targetNames []Name) error
}

func compareResolvedOnNoDeref(v Validator) bool {
	if nr, ok := v.(NoDerefResolvedExpectationer); ok {
		return nr.CompareResolvedOnNoDeref()
	}
	return false
}

// PlanBatch validates and plans a [Batch] against an existing snapshot in exact
// batch validation priority order, handling both atomic/all-or-nothing and
// partial batches, and name/case conflicts.
func PlanBatch(
	ctx context.Context,
	format object.Format,
	props StoreProperties,
	existing map[string]SnapshotEntry,
	batch Batch,
	v Validator,
) (PlannedBatch, error) {
	return PlanBatchWithHooks(ctx, format, props, existing, batch, v, BatchPlanHooks{})
}

// PlanBatchWithHooks is like [PlanBatch] with optional stage callbacks for
// co-committed layers (such as reference/reflog).
func PlanBatchWithHooks(
	ctx context.Context,
	format object.Format,
	props StoreProperties,
	existing map[string]SnapshotEntry,
	batch Batch,
	v Validator,
	hooks BatchPlanHooks,
) (PlannedBatch, error) {
	isBrokenName := func(raw string) bool {
		e, ok := existing[raw]
		return ok && e.Broken && !e.ExcludedFromEach
	}
	isBrokenProbe := func(raw string) (bool, error) {
		return isBrokenName(raw), nil
	}
	if err := ValidateBatchOperandNames(ctx, batch.Updates, v, isBrokenProbe); err != nil {
		return PlannedBatch{}, err
	}
	if hooks.PreCancel != nil {
		if err := hooks.PreCancel(); err != nil {
			return PlannedBatch{}, err
		}
	}
	if err := checkContext(ctx); err != nil {
		return PlannedBatch{}, err
	}

	effExisting := make(map[string]SnapshotEntry, len(existing))
	for k, e := range existing {
		proj, pErr := EffectiveSnapshotEntry(ctx, k, e, v)
		if pErr != nil {
			return PlannedBatch{}, pErr
		}
		effExisting[k] = proj
	}
	isBrokenEntry := func(raw string) bool {
		e, ok := effExisting[raw]
		return ok && e.Broken && !e.ExcludedFromEach
	}

	n := len(batch.Updates)
	outcomes := make([]UpdateOutcome, n)
	targetNames := make([]Name, n)
	resErrs := make([]error, n)
	noDerefResolvedIDs := make([]object.ID, n)
	useResolvedNoDeref := compareResolvedOnNoDeref(v)

	// Pre-resolve each update's target name against effExisting.
	for i := range batch.Updates {
		u := batch.Updates[i]
		uCloned := CloneUpdate(u)
		outcomes[i] = UpdateOutcome{Index: i, Update: uCloned}
		isBrokenDel := u.New.Kind() == UpdateDelete && u.Old.Kind() == ExpectAnything && isBrokenEntry(u.Name.String())
		if u.NoDeref || isBrokenDel {
			targetNames[i] = u.Name
			outcomes[i].Target = u.Name
			if u.NoDeref && useResolvedNoDeref && u.Old.Kind() == ExpectDirect {
				if cur, ok := effExisting[u.Name.String()]; ok && !cur.Broken && cur.Value.IsSymbolic() {
					resID, err := resolveSymbolicIDForExpectation(format, effExisting, u, i, batch.MaxSymrefDepth)
					if err != nil {
						if !errors.Is(err, ErrUnresolvable) && !errors.Is(err, ErrCorrupt) {
							return PlannedBatch{}, err
						}
						resErrs[i] = err
					} else {
						noDerefResolvedIDs[i] = resID
					}
				}
			}
			continue
		}
		tName, err := resolveUpdateTargetInSnapshot(effExisting, u, i, batch.MaxSymrefDepth)
		if !tName.IsZero() {
			targetNames[i] = tName
			outcomes[i].Target = tName
		}
		if err != nil {
			if !errors.Is(err, ErrUnresolvable) && !errors.Is(err, ErrCorrupt) {
				return PlannedBatch{}, err
			}
			resErrs[i] = err
			continue
		}
	}

	// Validate resolved target names and protected-metadata authority before Tier 1
	// across all UpdateKinds so unauthorized dereferenced targets fail whole with
	// ErrInvalidName.
	if v != nil {
		for i := range batch.Updates {
			u := batch.Updates[i]
			if targetNames[i].IsZero() || (u.New.Kind() == UpdateDelete && u.Old.Kind() == ExpectAnything && isBrokenEntry(u.Name.String())) {
				continue
			}
			if err := v.Validate(ctx, ValidationRequest{
				Op:              ValidateOpUpdateTarget,
				OriginalName:    u.Name,
				TargetName:      targetNames[i],
				Old:             u.Old,
				New:             Unchanged(),
				NoDeref:         u.NoDeref,
				SkipObjectCheck: true,
			}); err != nil {
				return PlannedBatch{}, attachUpdateMeta(err, u, i)
			}
		}
	}

	rejectOrFail := func(i int, kind ErrorKind, err error, found Value, hasFound bool) error {
		if !batch.Partial {
			return err
		}
		outcomes[i].Rejected = true
		outcomes[i].Kind = kind
		outcomes[i].Found = found
		outcomes[i].HasFound = hasFound
		outcomes[i].Err = err
		return nil
	}

	// Tier 1: invalid new value.
	for i := range batch.Updates {
		u := batch.Updates[i]
		if err := CheckBatchNewValue(ctx, format, u, targetNames[i], !targetNames[i].IsZero(), batch.SkipObjectCheck, i, v); err != nil {
			if !errors.Is(err, ErrInvalidNewValue) {
				return PlannedBatch{}, err
			}
			if fErr := rejectOrFail(i, ErrInvalidNewValue, err, Value{}, false); fErr != nil {
				return PlannedBatch{}, fErr
			}
		}
	}

	// Tier 2: optional co-committed history entry validation (fails whole even in partial mode).
	if hooks.ValidateTier2 != nil {
		if err := hooks.ValidateTier2(effExisting, targetNames, resErrs); err != nil {
			return PlannedBatch{}, err
		}
	}

	// Tier 3: unresolvable (fails whole even in partial mode).
	for i := range batch.Updates {
		if resErrs[i] != nil && errors.Is(resErrs[i], ErrUnresolvable) {
			return PlannedBatch{}, resErrs[i]
		}
	}

	// Tier 4: duplicate update (fails whole even in partial mode).
	if hooks.ValidateTier4 != nil {
		if err := hooks.ValidateTier4(effExisting, targetNames); err != nil {
			return PlannedBatch{}, err
		}
	} else {
		if err := CheckBatchDuplicates(batch.Updates, targetNames); err != nil {
			return PlannedBatch{}, err
		}
	}

	// Tier 5: Old expectations and corrupt stored references in batch order.
	for i := range batch.Updates {
		if resErrs[i] != nil {
			return PlannedBatch{}, resErrs[i]
		}
	}
	for i := range batch.Updates {
		if outcomes[i].Rejected {
			continue
		}
		u := batch.Updates[i]
		tName := targetNames[i]
		cur, exists := effExisting[tName.String()]

		if u.NoDeref && useResolvedNoDeref && u.Old.Kind() == ExpectDirect && exists && !cur.Broken && cur.Value.IsSymbolic() {
			if noDerefResolvedIDs[i] != u.Old.ID() {
				err := &WrongOldValueError{Name: tName, Expected: u.Old, Found: cur.Value, Update: CloneUpdatePtr(u), Index: i}
				if fErr := rejectOrFail(i, ErrWrongOldValue, err, cur.Value, true); fErr != nil {
					return PlannedBatch{}, fErr
				}
			}
			continue
		}

		if err := CheckExpectation(tName, u.Old, cur, exists, format, &u, i); err != nil {
			switch {
			case errors.Is(err, ErrNotExist):
				if fErr := rejectOrFail(i, ErrNotExist, err, Value{}, false); fErr != nil {
					return PlannedBatch{}, fErr
				}
			case errors.Is(err, ErrAlreadyExists):
				if fErr := rejectOrFail(i, ErrAlreadyExists, err, cur.Value, !cur.Broken); fErr != nil {
					return PlannedBatch{}, fErr
				}
			case errors.Is(err, ErrExpectedSymbolic):
				if fErr := rejectOrFail(i, ErrExpectedSymbolic, err, cur.Value, true); fErr != nil {
					return PlannedBatch{}, fErr
				}
			case errors.Is(err, ErrWrongOldValue):
				if fErr := rejectOrFail(i, ErrWrongOldValue, err, cur.Value, true); fErr != nil {
					return PlannedBatch{}, fErr
				}
			default:
				return PlannedBatch{}, err
			}
		}
	}

	// Tier 6 & Tier 7: name conflicts and (when Props.CaseConflictsPossible)
	// component-level case conflicts on the proposed final state.
	var finalState map[string]SnapshotEntry
	if batch.Partial {
		resolvePartialConflicts(effExisting, batch.Updates, targetNames, outcomes, props.CaseConflictsPossible)
		finalState = buildProposedState(existing, batch.Updates, targetNames, outcomes)
	} else {
		finalState = buildProposedState(existing, batch.Updates, targetNames, outcomes)
		if conflictErr := findBatchPrefixConflict(finalState, batch.Updates, targetNames, outcomes); conflictErr != nil {
			return PlannedBatch{}, conflictErr
		}
		if props.CaseConflictsPossible {
			if caseErr := findBatchCaseConflict(finalState, batch.Updates, targetNames, outcomes); caseErr != nil {
				return PlannedBatch{}, caseErr
			}
		}
	}
	effFinalState := buildProposedState(effExisting, batch.Updates, targetNames, outcomes)

	for i := range outcomes {
		if !outcomes[i].Rejected {
			outcomes[i].Applied = true
		}
	}

	// Build transaction phase updates & write effects.
	var profileName string
	if pr, ok := v.(ValidationProfileReporter); ok {
		profileName = pr.ProfileName()
	}
	txUpdates := make([]TransactionUpdate, n)
	var effects []WriteEffect
	for i := range batch.Updates {
		u := CloneUpdate(batch.Updates[i])
		tName := targetNames[i]
		cur, exists := effExisting[tName.String()]
		txUpdates[i] = TransactionUpdate{
			Original:      u,
			TargetName:    tName,
			CurrentValue:  cur.Value,
			CurrentExists: exists && !cur.Broken,
			Rejected:      outcomes[i].Rejected,
		}
		if outcomes[i].Rejected {
			continue
		}
		eff := WriteEffect{
			Original:             u.Name,
			Target:               tName,
			Value:                u.New.Value(),
			Deleted:              u.New.Kind() == UpdateDelete,
			Unchanged:            u.New.Kind() == UpdateUnchanged,
			NonReferenceMetadata: IsNonReferenceMetadata(v, tName.String()),
		}
		effects = append(effects, eff)
	}

	return PlannedBatch{
		Profile:       profileName,
		Outcomes:      outcomes,
		Effects:       effects,
		TargetNames:   targetNames,
		EffExisting:   effExisting,
		FinalState:    finalState,
		EffFinalState: effFinalState,
		TxUpdates:     txUpdates,
	}, nil
}

// ChaseSnapshot follows symbolic references starting at start inside an
// [EffectiveSnapshotEntry]-normalized snapshot, detecting cycles and hop limits.
// When a broken entry is encountered at cur, cur is returned as leaf alongside
// [*CorruptError].
func ChaseSnapshot(snap map[string]SnapshotEntry, start Name, hopLimit int) (leaf Name, directID object.ID, hasDirect bool, steps int, err error) {
	visited := map[string]struct{}{start.String(): {}}
	chain := []Name{start}
	cur := start
	for {
		entry, exists := snap[cur.String()]
		if !exists {
			return cur, object.ID{}, false, steps, nil
		}
		if entry.Broken {
			return cur, object.ID{}, false, steps, &CorruptError{Location: cur.String(), Detail: entry.BrokenDetail}
		}
		if entry.Value.IsDirect() {
			return cur, entry.Value.TargetID(), true, steps, nil
		}
		next := entry.Value.Target()
		chain = append(chain, next)
		steps++
		if _, seen := visited[next.String()]; seen {
			return Name{}, object.ID{}, false, steps, &UnresolvableError{
				Start:   start,
				Chain:   chain,
				IsCycle: true,
			}
		}
		if hopLimit > 0 && steps > hopLimit {
			return Name{}, object.ID{}, false, steps, &UnresolvableError{
				Start:    start,
				Chain:    chain,
				HopLimit: hopLimit,
			}
		}
		visited[next.String()] = struct{}{}
		cur = next
	}
}

func attachUnresolvableUpdate(err error, u Update, idx int) error {
	var ur *UnresolvableError
	if errors.As(err, &ur) {
		ur.Update = CloneUpdatePtr(u)
		ur.Index = idx
	}
	return err
}

// ResolveTrackedTargetInSnapshot follows trackedSymref inside snap when
// hasTracked is true, returning its resolved leaf Name and true when
// trackedSymref exists as a symbolic reference that resolves without error.
func ResolveTrackedTargetInSnapshot(snap map[string]SnapshotEntry, trackedSymref Name, hasTracked bool, hopLimit int) (Name, bool) {
	if !hasTracked {
		return Name{}, false
	}
	leaf, _, _, steps, err := ChaseSnapshot(snap, trackedSymref, hopLimit)
	if err != nil || steps == 0 {
		return Name{}, false
	}
	return leaf, true
}

func resolveUpdateTargetInSnapshot(snap map[string]SnapshotEntry, u Update, idx, hopLimit int) (Name, error) {
	leaf, _, _, _, err := ChaseSnapshot(snap, u.Name, hopLimit)
	if err != nil {
		return leaf, attachUnresolvableUpdate(err, u, idx)
	}
	return leaf, nil
}

func resolveSymbolicIDForExpectation(format object.Format, snap map[string]SnapshotEntry, u Update, idx, hopLimit int) (object.ID, error) {
	_, id, hasDirect, _, err := ChaseSnapshot(snap, u.Name, hopLimit)
	if err != nil {
		return object.ID{}, attachUnresolvableUpdate(err, u, idx)
	}
	if !hasDirect {
		return NullID(format), nil
	}
	return id, nil
}

// ResolveIDInSnapshot resolves start inside snap up to hopLimit, returning its
// direct object ID or format's null ID when unborn or unresolvable.
func ResolveIDInSnapshot(format object.Format, snap map[string]SnapshotEntry, start Name, hopLimit int) object.ID {
	_, id, hasDirect, _, err := ChaseSnapshot(snap, start, hopLimit)
	if err != nil || !hasDirect {
		return NullID(format)
	}
	return id
}

func buildProposedState(existing map[string]SnapshotEntry, updates []Update, targets []Name, outcomes []UpdateOutcome) map[string]SnapshotEntry {
	out := make(map[string]SnapshotEntry, len(existing)+len(updates))
	for k, v := range existing {
		out[k] = v
	}
	for i, u := range updates {
		if outcomes[i].Rejected {
			continue
		}
		tStr := targets[i].String()
		switch u.New.Kind() {
		case UpdateSet:
			out[tStr] = SnapshotEntry{Value: u.New.Value()}
		case UpdateDelete:
			delete(out, tStr)
		case UpdateUnchanged:
			// Keep existing state.
		}
	}
	return out
}

// HasPrefixPair reports whether distinct names a and b have a '/'-delimited
// directory/file prefix conflict in either direction.
func HasPrefixPair(a, b string) bool {
	if a == b {
		return false
	}
	return (strings.HasPrefix(a, b) && len(a) > len(b) && a[len(b)] == '/') ||
		(strings.HasPrefix(b, a) && len(b) > len(a) && b[len(a)] == '/')
}

// HasCaseConflict reports whether distinct names a and b without a bytewise
// '/'-prefix conflict collide at their first differing '/'-delimited path
// component under case-folding.
func HasCaseConflict(a, b string) bool {
	if a == b || HasPrefixPair(a, b) {
		return false
	}
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		sa := strings.IndexByte(a[ia:], '/')
		var compA string
		if sa < 0 {
			compA = a[ia:]
			ia = len(a)
		} else {
			compA = a[ia : ia+sa]
			ia += sa + 1
		}

		sb := strings.IndexByte(b[ib:], '/')
		var compB string
		if sb < 0 {
			compB = b[ib:]
			ib = len(b)
		} else {
			compB = b[ib : ib+sb]
			ib += sb + 1
		}

		if compA != compB {
			return strings.EqualFold(compA, compB)
		}
	}
	return false
}

// FindPrefixConflictForName checks whether name has a '/'-delimited directory
// prefix conflict against any other key in names, returning the lexicographically
// first conflicting peer if found.
func FindPrefixConflictForName[V any](names map[string]V, name string) (string, bool) {
	for i := 0; i < len(name); i++ {
		if name[i] == '/' {
			p := name[:i]
			if _, ok := names[p]; ok {
				return p, true
			}
		}
	}
	prefix := name + "/"
	var match string
	for k := range names {
		if strings.HasPrefix(k, prefix) {
			if match == "" || k < match {
				match = k
			}
		}
	}
	return match, match != ""
}

// FindCaseConflictForName checks whether name has a component-level case
// collision against any other key in names, returning the lexicographically
// first conflicting peer if found.
func FindCaseConflictForName[V any](names map[string]V, name string) (string, bool) {
	var match string
	for k := range names {
		if HasCaseConflict(name, k) {
			if match == "" || k < match {
				match = k
			}
		}
	}
	return match, match != ""
}

// FindPrefixConflict checks whether names contains two reference names where one
// is a '/'-delimited directory prefix of the other, returning the conflicting
// pair (prefix, descendant) if found.
func FindPrefixConflict[V any](names map[string]V) (prefix string, descendant string, conflict bool) {
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		for i := 0; i < len(k); i++ {
			if k[i] == '/' {
				p := k[:i]
				if _, ok := names[p]; ok {
					return p, k, true
				}
			}
		}
	}
	return "", "", false
}

type prefixKeyIndex struct {
	sorted []string
}

func newPrefixKeyIndex(names map[string]SnapshotEntry) prefixKeyIndex {
	keys := make([]string, 0, len(names))
	for k := range names {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return prefixKeyIndex{sorted: keys}
}

func (idx prefixKeyIndex) findDescendant(name string) (string, bool) {
	prefix := name + "/"
	pos, _ := slices.BinarySearch(idx.sorted, prefix)
	if pos < len(idx.sorted) && strings.HasPrefix(idx.sorted[pos], prefix) {
		return idx.sorted[pos], true
	}
	return "", false
}

func (idx prefixKeyIndex) findConflict(names map[string]SnapshotEntry, name string) (string, bool) {
	for i := 0; i < len(name); i++ {
		if name[i] == '/' {
			p := name[:i]
			if _, ok := names[p]; ok {
				return p, true
			}
		}
	}
	return idx.findDescendant(name)
}

type caseBucketKey struct {
	parent   string
	foldComp string
}

// caseBucket tracks the global lexicographically smallest key (minKey) and its
// exact component at this depth (minComp), plus the smallest key whose exact
// component differs from minComp (altMinKey). This answers O(depth) exact
// lexicographically-first case-conflict queries even when a bucket holds three
// or more distinct casings.
type caseBucket struct {
	minKey    string
	minComp   string
	altMinKey string
}

type caseKeyIndex struct {
	buckets map[caseBucketKey]caseBucket
}

func newCaseKeyIndex(names map[string]SnapshotEntry) caseKeyIndex {
	idx := caseKeyIndex{
		buckets: make(map[caseBucketKey]caseBucket, len(names)*2),
	}
	for k := range names {
		idx.add(k)
	}
	return idx
}

func (idx caseKeyIndex) add(name string) {
	pos := 0
	for pos < len(name) {
		parent := name[:pos]
		slash := strings.IndexByte(name[pos:], '/')
		var comp string
		if slash < 0 {
			comp = name[pos:]
			pos = len(name)
		} else {
			comp = name[pos : pos+slash]
			pos += slash + 1
		}
		bk := caseBucketKey{
			parent:   parent,
			foldComp: foldCaseComponent(comp),
		}
		b, ok := idx.buckets[bk]
		if !ok {
			idx.buckets[bk] = caseBucket{
				minKey:  name,
				minComp: comp,
			}
			continue
		}
		if name < b.minKey {
			if comp != b.minComp {
				b.altMinKey = b.minKey
			}
			b.minKey = name
			b.minComp = comp
			idx.buckets[bk] = b
		} else if comp != b.minComp && (b.altMinKey == "" || name < b.altMinKey) {
			b.altMinKey = name
			idx.buckets[bk] = b
		}
	}
}

func (idx caseKeyIndex) findConflict(name string) (string, bool) {
	var best string
	pos := 0
	for pos < len(name) {
		parent := name[:pos]
		slash := strings.IndexByte(name[pos:], '/')
		var comp string
		if slash < 0 {
			comp = name[pos:]
			pos = len(name)
		} else {
			comp = name[pos : pos+slash]
			pos += slash + 1
		}
		bk := caseBucketKey{
			parent:   parent,
			foldComp: foldCaseComponent(comp),
		}
		b, ok := idx.buckets[bk]
		if !ok {
			continue
		}
		var cand string
		if comp != b.minComp {
			cand = b.minKey
		} else {
			cand = b.altMinKey
		}
		if cand != "" && (best == "" || cand < best) {
			best = cand
		}
	}
	return best, best != ""
}

// foldCaseComponent maps s to a canonical string under [strings.EqualFold]
// equivalence: foldCaseComponent(a) == foldCaseComponent(b) iff
// strings.EqualFold(a, b) (mapping every rune to the minimum rune in its
// unicode.SimpleFold cycle, where ASCII 'a'..'z' fold to 'A'..'Z').
func foldCaseComponent(s string) string {
	allASCII := true
	hasLower := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			allASCII = false
			break
		}
		if c >= 'a' && c <= 'z' {
			hasLower = true
		}
	}
	if allASCII {
		if !hasLower {
			return s
		}
		buf := make([]byte, len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			buf[i] = c
		}
		return string(buf)
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		b.WriteRune(canonicalFoldRune(r))
	}
	return b.String()
}

func canonicalFoldRune(r rune) rune {
	minR := r
	for cur := unicode.SimpleFold(r); cur != r; cur = unicode.SimpleFold(cur) {
		if cur < minR {
			minR = cur
		}
	}
	return minR
}

func countActiveSets(finalState map[string]SnapshotEntry, updates []Update, targets []Name, outcomes []UpdateOutcome) int {
	n := 0
	for i := range updates {
		if outcomes[i].Rejected || updates[i].New.Kind() != UpdateSet {
			continue
		}
		if finalState != nil {
			if _, ok := finalState[targets[i].String()]; !ok {
				continue
			}
		}
		n++
	}
	return n
}

func findBatchPrefixConflict(
	finalState map[string]SnapshotEntry,
	updates []Update,
	targets []Name,
	outcomes []UpdateOutcome,
) *NameConflictError {
	// Only report conflicts not already preexisting untouched in existing, naming
	// the first surviving update in batch order involved in a final-state conflict.
	setCount := countActiveSets(finalState, updates, targets, outcomes)
	if setCount == 0 {
		return nil
	}

	var pIdx prefixKeyIndex
	if setCount > 1 {
		pIdx = newPrefixKeyIndex(finalState)
	}

	for i := range updates {
		if outcomes[i].Rejected || updates[i].New.Kind() != UpdateSet {
			continue
		}
		tStr := targets[i].String()
		if _, ok := finalState[tStr]; !ok {
			continue
		}
		var other string
		var ok bool
		if setCount > 1 {
			other, ok = pIdx.findConflict(finalState, tStr)
		} else {
			other, ok = FindPrefixConflictForName(finalState, tStr)
		}
		if ok {
			return &NameConflictError{
				Name:        targets[i],
				Conflicting: RawName(other),
				Update:      CloneUpdatePtr(updates[i]),
				Index:       i,
			}
		}
	}
	return nil
}

func findBatchCaseConflict(
	finalState map[string]SnapshotEntry,
	updates []Update,
	targets []Name,
	outcomes []UpdateOutcome,
) *CaseConflictError {
	setCount := countActiveSets(finalState, updates, targets, outcomes)
	if setCount == 0 {
		return nil
	}

	var cIdx caseKeyIndex
	if setCount > 1 {
		cIdx = newCaseKeyIndex(finalState)
	}

	for i := range updates {
		if outcomes[i].Rejected || updates[i].New.Kind() != UpdateSet {
			continue
		}
		tStr := targets[i].String()
		if _, ok := finalState[tStr]; !ok {
			continue
		}
		var other string
		var ok bool
		if setCount > 1 {
			other, ok = cIdx.findConflict(tStr)
		} else {
			other, ok = FindCaseConflictForName(finalState, tStr)
		}
		if ok {
			return &CaseConflictError{
				Name:        targets[i],
				Conflicting: RawName(other),
				Update:      CloneUpdatePtr(updates[i]),
				Index:       i,
			}
		}
	}
	return nil
}

func resolvePartialConflicts(
	existing map[string]SnapshotEntry,
	updates []Update,
	targets []Name,
	outcomes []UpdateOutcome,
	checkCase bool,
) {
	// Apply all non-rejected deletions first so conflict-free swaps (delete foo +
	// create foo/bar) succeed together, then evaluate prefix conflict (Tier 6)
	// before case conflict (Tier 7) in a single forward pass so rejected updates
	// never enter working to block later updates.
	setCount := countActiveSets(nil, updates, targets, outcomes)
	if setCount == 0 {
		return
	}

	working := make(map[string]SnapshotEntry, len(existing)+len(updates))
	for k, v := range existing {
		working[k] = v
	}
	for i, u := range updates {
		if !outcomes[i].Rejected && u.New.Kind() == UpdateDelete {
			delete(working, targets[i].String())
		}
	}

	var pIdx prefixKeyIndex
	var addedDescMin map[string]string
	var cIdx caseKeyIndex
	if setCount > 1 {
		pIdx = newPrefixKeyIndex(working)
		addedDescMin = make(map[string]string, setCount)
		if checkCase {
			cIdx = newCaseKeyIndex(working)
		}
	}

	for i, u := range updates {
		if outcomes[i].Rejected || u.New.Kind() != UpdateSet {
			continue
		}
		tStr := targets[i].String()
		var other string
		var conflict bool
		if setCount > 1 {
			other, conflict = findPartialPrefixConflict(working, pIdx, addedDescMin, tStr)
		} else {
			other, conflict = FindPrefixConflictForName(working, tStr)
		}
		if conflict {
			err := &NameConflictError{
				Name:        targets[i],
				Conflicting: RawName(other),
				Update:      CloneUpdatePtr(u),
				Index:       i,
			}
			outcomes[i].Rejected = true
			outcomes[i].Kind = ErrNameConflict
			outcomes[i].Err = err
			continue
		}
		if checkCase {
			if setCount > 1 {
				other, conflict = cIdx.findConflict(tStr)
			} else {
				other, conflict = FindCaseConflictForName(working, tStr)
			}
			if conflict {
				err := &CaseConflictError{
					Name:        targets[i],
					Conflicting: RawName(other),
					Update:      CloneUpdatePtr(u),
					Index:       i,
				}
				outcomes[i].Rejected = true
				outcomes[i].Kind = ErrCaseConflict
				outcomes[i].Err = err
				continue
			}
		}
		working[tStr] = SnapshotEntry{Value: u.New.Value()}
		if setCount > 1 {
			for j := 0; j < len(tStr); j++ {
				if tStr[j] == '/' {
					p := tStr[:j]
					if prev, ok := addedDescMin[p]; !ok || tStr < prev {
						addedDescMin[p] = tStr
					}
				}
			}
			if checkCase {
				cIdx.add(tStr)
			}
		}
	}
}

func findPartialPrefixConflict(
	working map[string]SnapshotEntry,
	baseIdx prefixKeyIndex,
	addedDescMin map[string]string,
	name string,
) (string, bool) {
	for i := 0; i < len(name); i++ {
		if name[i] == '/' {
			p := name[:i]
			if _, ok := working[p]; ok {
				return p, true
			}
		}
	}
	baseMatch, hasBase := baseIdx.findDescendant(name)
	addedMatch, hasAdded := addedDescMin[name]
	switch {
	case hasBase && hasAdded:
		if addedMatch < baseMatch {
			return addedMatch, true
		}
		return baseMatch, true
	case hasBase:
		return baseMatch, true
	case hasAdded:
		return addedMatch, true
	default:
		return "", false
	}
}
