package object

import (
	"bytes"
	"context"
	"errors"
)

// PersistEntry holds a validated unpersisted object and its materialized payload
// bytes collected in bottom-up dependency order by [CollectPersistBatch].
type PersistEntry struct {
	Object Object
	Kind   Kind
	Data   []byte
}

// WalkUnpersisted traverses the object graph rooted at roots in bottom-up
// topological order, pruning branches where c.Has(ctx, id) is true.
func WalkUnpersisted(ctx context.Context, c Checker, fn func(Object) error, roots ...Object) error {
	return WalkObjectGraph(ctx, c, fn, nil, roots...)
}

func isAbsentLinkError(err error) bool {
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var p interface{ IsPromised() bool }
	return errors.As(err, &p) && p.IsPromised()
}

// WalkObjectGraph traverses the object graph rooted at roots in bottom-up topological order.
func WalkObjectGraph(
	ctx context.Context,
	c Checker,
	onUnpersisted func(Object) error,
	onHeldOrDuplicate func(obj Object, alreadyHeld bool) error,
	roots ...Object,
) error {
	return walkObjectGraph(ctx, c, onHeldOrDuplicate == nil, FormatUnset, onUnpersisted, onHeldOrDuplicate, roots...)
}

func walkObjectGraph(
	ctx context.Context,
	c Checker,
	skipHeldLinkAlloc bool,
	expectedFmt Format,
	onUnpersisted func(Object) error,
	onHeldOrDuplicate func(obj Object, alreadyHeld bool) error,
	roots ...Object,
) error {
	if c == nil || onUnpersisted == nil {
		panic("object: nil Checker or callback in WalkObjectGraph is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	state := make(map[ID]int8) // 1=inStack, 2=unpersisted, 3=held
	var visit func(obj Object, depth int, knownUnheld bool) error
	visit = func(obj Object, depth int, knownUnheld bool) error {
		if obj == nil {
			panic("object: nil Object in WalkObjectGraph is misuse")
		}
		id := obj.ID()
		if id.IsAbsent() {
			return &InvalidLookupArgumentError{ID: id}
		}
		if err := ValidateKind(obj.Kind()); err != nil {
			return err
		}
		if state[id] == 1 {
			return &MalformedObjectError{ID: id, Field: "object"}
		}
		if state[id] >= 2 {
			if onHeldOrDuplicate != nil {
				return onHeldOrDuplicate(obj, state[id] == 3)
			}
			return nil
		}
		if !knownUnheld {
			exists, err := c.Has(ctx, id)
			if err != nil || exists {
				if err == nil {
					state[id] = 3
					if onHeldOrDuplicate != nil {
						return onHeldOrDuplicate(obj, true)
					}
				}
				return err
			}
		}
		state[id] = 1
		var (
			treeEntries []Entry
			children    []Object
			err         error
		)
		if HasBoundLinks(obj) {
			switch o := obj.(type) {
			case Tree:
				treeEntries, err = o.Entries(ctx)
			case Commit:
				var tree Tree
				if tree, err = o.Tree(ctx); err == nil {
					var parents []Commit
					parents, err = o.Parents(ctx)
					children = make([]Object, 1, 1+len(parents))
					children[0] = tree
					for _, p := range parents {
						children = append(children, p)
					}
				}
			case Tag:
				var target Object
				target, err = o.Target(ctx)
				children = []Object{target}
			}
		}
		if err != nil {
			if depth > 0 && !HasInMemoryPayload(obj) && isAbsentLinkError(err) {
				treeEntries = nil
				children = nil
				err = nil
			} else {
				return err
			}
		}
		if len(treeEntries) > 0 {
			checkFmt := expectedFmt
			if !checkFmt.Valid() {
				checkFmt = obj.Format()
			}
			for _, e := range treeEntries {
				if skipHeldLinkAlloc {
					if ie, isInternal := e.(*entry); isInternal && ie.target == nil {
						if ie.mode == ModeGitlink {
							continue
						}
						childKind, kindOK := ie.mode.TargetKind()
						if !kindOK {
							continue
						}
						cid := ie.targetID
						if !cid.IsAbsent() && cid.Format().Valid() && (!checkFmt.Valid() || cid.Format() == checkFmt) {
							st := state[cid]
							if st == 3 {
								continue
							}
							if st == 0 {
								exists, hErr := c.Has(ctx, cid)
								if hErr != nil {
									return hErr
								}
								if exists {
									state[cid] = 3
									continue
								}
								if err := visit(newLinkObject(cid, childKind, nil, ie.reader), depth+1, true); err != nil {
									return err
								}
								continue
							}
						}
					}
				}
				if child, ok := e.Object(); ok {
					if err := visit(child, depth+1, false); err != nil {
						return err
					}
				}
			}
		}
		for _, child := range children {
			if err := visit(child, depth+1, false); err != nil {
				return err
			}
		}
		state[id] = 2
		return onUnpersisted(obj)
	}
	for _, root := range roots {
		if err := visit(root, 0, false); err != nil {
			return err
		}
	}
	return nil
}

func hasImmutableMemoryBytes(b *baseObj) bool {
	if b == nil {
		return false
	}
	switch c := b.content.(type) {
	case stringContent:
		return true
	case *framedContent:
		_, ok := c.body.(stringContent)
		return ok
	default:
		return false
	}
}

// CollectPersistBatch validates roots, traverses unpersisted object subgraphs in
// bottom-up topological order via [WalkObjectGraph], verifies object hashes
// and intra-batch duplicates, invokes onAlreadyHeld for objects already present
// in checker, and returns the ordered batch of unpersisted objects to write.
func CollectPersistBatch(
	ctx context.Context,
	format Format,
	checker Checker,
	onAlreadyHeld func(ctx context.Context, obj Object) error,
	roots ...Object,
) ([]PersistEntry, error) {
	rootSet := make(map[ID]bool, len(roots))
	for _, obj := range roots {
		if obj == nil {
			panic("object: nil Object in CollectPersistBatch is misuse")
		}
		if !obj.Format().Valid() {
			return nil, &InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != format {
			return nil, &FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
		}
		if err := ValidateKind(obj.Kind()); err != nil {
			return nil, err
		}
		rootSet[obj.ID()] = true
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, nil
	}

	var batch []PersistEntry
	byID := make(map[ID]PersistEntry)
	var mismatchIDs []ID

	checkFormat := func(obj Object) error {
		if !obj.Format().Valid() {
			return &InvalidIDError{Format: obj.Format()}
		}
		if obj.Format() != format {
			return &FormatMismatchError{Expected: format, Actual: obj.Format(), ID: obj.ID()}
		}
		return nil
	}

	err := walkObjectGraph(ctx, checker, onAlreadyHeld == nil, format, func(obj Object) error {
		if err := checkFormat(obj); err != nil {
			return err
		}
		data, err := ReadAll(ctx, obj)
		if err != nil {
			if !rootSet[obj.ID()] && isAbsentLinkError(err) {
				return nil
			}
			return err
		}
		computedID, err := HashObject(ctx, format, obj.Kind(), int64(len(data)), bytes.NewReader(data))
		if err != nil {
			return AttachSourceErrorID(obj.ID(), err)
		}
		if computedID != obj.ID() {
			mismatchIDs = append(mismatchIDs, obj.ID())
		}
		entry := PersistEntry{Object: obj, Kind: obj.Kind(), Data: data}
		batch = append(batch, entry)
		byID[obj.ID()] = entry
		return nil
	}, func(obj Object, alreadyHeld bool) error {
		if err := checkFormat(obj); err != nil {
			return err
		}
		if !alreadyHeld {
			prev, ok := byID[obj.ID()]
			if !ok {
				return nil
			}
			if obj.Kind() != prev.Kind {
				return &IDCollisionError{ID: obj.ID(), ExpectedKind: prev.Kind, ActualKind: obj.Kind()}
			}
			if bo := rawBaseObj(obj); bo != nil && bo == rawBaseObj(prev.Object) && hasImmutableMemoryBytes(bo) {
				return nil
			}
			data, err := ReadAll(ctx, obj)
			if err != nil {
				if !rootSet[obj.ID()] && isAbsentLinkError(err) {
					return nil
				}
				return err
			}
			if !bytes.Equal(data, prev.Data) {
				return &IDCollisionError{ID: obj.ID(), ExpectedKind: prev.Kind, ActualKind: obj.Kind()}
			}
			return nil
		}
		if onAlreadyHeld != nil {
			return onAlreadyHeld(ctx, obj)
		}
		return nil
	}, roots...)
	if err != nil {
		return nil, err
	}
	if len(mismatchIDs) > 0 {
		return nil, &CorruptError{ID: mismatchIDs[0], Detail: "persisted object digest mismatch"}
	}
	return batch, nil
}
