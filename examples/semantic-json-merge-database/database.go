package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

const (
	configRefName = "refs/db/config"
	maxCASRetries = 32
)

var errScalarConflict = errors.New("conflicting concurrent JSON scalar edits")

// AuditEntry records one phase transition observed by a reference.TransactionHook.
type AuditEntry struct {
	Phase    reference.TransactionPhase
	HookLine string
}

// AuditLog collects reference transaction lifecycle events across MVCC commits.
type AuditLog struct {
	mu      sync.Mutex
	format  object.Format
	entries []AuditEntry
}

func newAuditLog(format object.Format) *AuditLog {
	return &AuditLog{format: format}
}

// Hook returns a reference.TransactionHook that records preparing, prepared,
// committed, and aborted transitions for every ref batch attempt.
func (l *AuditLog) Hook() reference.TransactionHook {
	return reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
		line := strings.TrimSpace(string(reference.FormatHookLines(l.format, ev.Phase, ev.Updates)))
		l.mu.Lock()
		l.entries = append(l.entries, AuditEntry{
			Phase:    ev.Phase,
			HookLine: line,
		})
		l.mu.Unlock()
		return nil
	})
}

func (l *AuditLog) Entries() []AuditEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}

// Snapshot represents an immutable point-in-time read view of the JSON database.
type Snapshot struct {
	CommitID object.ID
	Commit   object.Commit
	Tree     object.Tree
}

// CommitOutcome describes how a transaction was published.
type CommitOutcome struct {
	CommitID      object.ID
	Merged        bool
	CASRetries    int
	ConflictPaths []string
}

// ConfigDB is an in-memory MVCC JSON document store backed by Git Merkle trees,
// compare-and-swap reference transactions, and a structured 3-way JSON merge driver.
type ConfigDB struct {
	objs      object.Store
	refs      reference.Store
	refName   reference.Name
	audit     *AuditLog
	treeOpts  merge.TreeOptions
	timestamp atomic.Int64
}

func newConfigDB() (*ConfigDB, error) {
	objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	// A non-zero LockTimeout lets concurrent goroutines queue cleanly behind
	// an active CAS transaction instead of failing immediately with lock contention.
	refOpts := refmem.DefaultOptions()
	refOpts.LockTimeout = 5 * time.Second
	refs, err := refmem.New(object.SHA256, refOpts)
	if err != nil {
		return nil, err
	}
	refName, err := reference.NewName(configRefName)
	if err != nil {
		return nil, err
	}

	// Replace the default line-based text merge driver with our structured
	// 3-way JSON driver so merge.Trees reconciles concurrent key edits cleanly.
	contentOpts, err := mergetext.WithDefaultDriver(
		merge.DefaultTreeContentOptions(),
		"json-3way",
		mergetext.DriverFunc(mergeJSON3Way),
	)
	if err != nil {
		return nil, err
	}
	treeOpts := merge.DefaultTreeOptions()
	treeOpts.Content = contentOpts

	db := &ConfigDB{
		objs:     objs,
		refs:     refs,
		refName:  refName,
		audit:    newAuditLog(object.SHA256),
		treeOpts: treeOpts,
	}
	db.timestamp.Store(1730000000)
	return db, nil
}

func (db *ConfigDB) nextIdentity(actor string) object.Identity {
	ts := db.timestamp.Add(1)
	return object.Identity{
		Name:  actor,
		Email: actor + "@configdb.internal",
		When: object.RecordedTime{
			Seconds:       ts,
			OffsetMinutes: 0,
		},
	}
}

// ReadSnapshot loads the current head commit and bound root tree at refs/db/config.
func (db *ConfigDB) ReadSnapshot(ctx context.Context) (Snapshot, error) {
	val, err := db.refs.Lookup(ctx, db.refName)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return Snapshot{}, nil
		}
		return Snapshot{}, err
	}
	rawCommit, err := db.objs.Object(ctx, val.TargetID())
	if err != nil {
		return Snapshot{}, err
	}
	// BindReader attaches db.objs so lazy tree/entry lookups traverse the store.
	commit := object.BindReader(rawCommit, db.objs).(object.Commit)
	tree, err := commit.Tree(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		CommitID: commit.ID(),
		Commit:   commit,
		Tree:     object.BindReader(tree, db.objs).(object.Tree),
	}, nil
}

// ReadDocument reads and decodes a JSON object stored at path in snap.
func (db *ConfigDB) ReadDocument(ctx context.Context, snap Snapshot, path string) (map[string]any, []byte, error) {
	entry, err := object.LookupPath(ctx, snap.Tree, path)
	if err != nil {
		return nil, nil, err
	}
	obj, ok := entry.Object()
	if !ok {
		obj, err = db.objs.Object(ctx, entry.TargetID())
		if err != nil {
			return nil, nil, err
		}
	}
	raw, err := object.ReadAll(ctx, obj)
	if err != nil {
		return nil, nil, err
	}
	parsed, err := decodeJSONMap(raw)
	if err != nil {
		return nil, nil, err
	}
	return parsed, raw, nil
}

// TransactFrom applies docs onto base, attempting direct CAS publication first.
// On concurrent CAS contention, it repeatedly reloads the latest head, runs a
// 3-way tree merge using the structured JSON merge driver, and retries CAS.
func (db *ConfigDB) TransactFrom(
	ctx context.Context,
	actor, message string,
	base Snapshot,
	docs map[string]map[string]any,
) (CommitOutcome, error) {
	paths := make([]string, 0, len(docs))
	for p := range docs {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	edits := make([]object.TreeEdit, 0, len(paths))
	for _, p := range paths {
		encoded, err := encodeCompactJSONMap(docs[p])
		if err != nil {
			return CommitOutcome{}, err
		}
		blob, err := object.NewBlob(ctx, db.objs.Format(), object.NewBytesContent(encoded))
		if err != nil {
			return CommitOutcome{}, err
		}
		edit, err := object.NewTreeEdit(p, object.ModeRegular, blob)
		if err != nil {
			return CommitOutcome{}, err
		}
		edits = append(edits, edit)
	}

	proposedTree, err := object.ModifyTree(ctx, db.objs.Format(), base.Tree, edits...)
	if err != nil {
		return CommitOutcome{}, err
	}

	var parents []object.Commit
	expected := reference.ExpectNoRef()
	if base.Commit != nil {
		parents = []object.Commit{base.Commit}
		expected = reference.ExpectID(base.CommitID)
	}

	ident := db.nextIdentity(actor)
	candidate, err := object.NewCommit(ctx, db.objs.Format(), object.CommitSpec{
		Tree:      proposedTree,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(message + "\n"),
	})
	if err != nil {
		return CommitOutcome{}, err
	}
	if err := persistRoot(ctx, db.objs, candidate); err != nil {
		return CommitOutcome{}, err
	}

	// Optimistic CAS: succeed in one write if nobody else moved refs/db/config.
	_, err = db.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name: db.refName,
			Old:  expected,
			New:  reference.SetDirect(candidate.ID()),
		}},
		Callback: db.audit.Hook(),
	})
	if err == nil {
		return CommitOutcome{CommitID: candidate.ID()}, nil
	}
	if !errors.Is(err, reference.ErrWrongOldValue) && !errors.Is(err, reference.ErrAlreadyExists) {
		return CommitOutcome{}, err
	}

	// Another writer won the race: reload head and 3-way merge using base.Tree
	// as the common ancestor so disjoint JSON key changes reconcile automatically.
	boundProposed := object.BindReader(proposedTree, db.objs).(object.Tree)
	for retry := 1; retry <= maxCASRetries; retry++ {
		current, err := db.ReadSnapshot(ctx)
		if err != nil {
			return CommitOutcome{}, err
		}
		mergeRes, err := merge.Trees(ctx, db.objs, base.Tree, current.Tree, boundProposed, db.treeOpts)
		if err != nil {
			return CommitOutcome{}, err
		}
		if !mergeRes.Clean() {
			conflictPaths := make([]string, 0, len(mergeRes.Conflicts))
			for _, c := range mergeRes.Conflicts {
				conflictPaths = append(conflictPaths, c.Path)
			}
			return CommitOutcome{
				Merged:        false,
				CASRetries:    retry,
				ConflictPaths: conflictPaths,
			}, fmt.Errorf("%w on paths %v", errScalarConflict, conflictPaths)
		}

		mergeIdent := db.nextIdentity(actor)
		mergedCommit, err := object.NewCommit(ctx, db.objs.Format(), object.CommitSpec{
			Tree:      mergeRes.Tree,
			Parents:   []object.Commit{current.Commit, candidate},
			Author:    ident,
			Committer: mergeIdent,
			Message:   object.NewStringContent("auto-merge: " + message + "\n"),
		})
		if err != nil {
			return CommitOutcome{}, err
		}
		if err := persistRoot(ctx, db.objs, mergedCommit); err != nil {
			return CommitOutcome{}, err
		}

		_, err = db.refs.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name: db.refName,
				Old:  reference.ExpectID(current.CommitID),
				New:  reference.SetDirect(mergedCommit.ID()),
			}},
			Callback: db.audit.Hook(),
		})
		if err == nil {
			return CommitOutcome{
				CommitID:   mergedCommit.ID(),
				Merged:     true,
				CASRetries: retry,
			}, nil
		}
		if !errors.Is(err, reference.ErrWrongOldValue) && !errors.Is(err, reference.ErrAlreadyExists) {
			return CommitOutcome{}, err
		}
	}
	return CommitOutcome{}, fmt.Errorf("exceeded %d MVCC CAS retries", maxCASRetries)
}

// persistRoot walks from root and persists only objects not already held by store.
func persistRoot(ctx context.Context, store object.Store, root object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, store.Format(), store, nil, root)
	if err != nil {
		return err
	}
	objs := make([]object.Object, len(batch))
	for i, pe := range batch {
		objs[i] = pe.Object
	}
	return store.Persist(ctx, objs...)
}
