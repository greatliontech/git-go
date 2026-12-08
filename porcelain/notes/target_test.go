package notes_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/worktree"
)

func TestTargetConstructorsAndRefResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sha1Objs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	sha1Refs, err := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	sha256Refs, err := refmem.NewPure(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	// Nil capability rejections:
	if _, err := pnotes.ForStores(nil, sha1Refs, object.SHA1); err == nil {
		t.Fatal("expected ForStores(nil, ...) error")
	}
	if _, err := pnotes.ForStores(sha1Objs, nil, object.SHA1); err == nil {
		t.Fatal("expected ForStores(..., nil) error")
	}
	if _, err := pnotes.ForStores(sha1Objs, sha1Refs, object.Format(99)); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("ForStores invalid format err = %v, want ErrInvalidOptions", err)
	}
	if _, err := pnotes.ForRepository(nil); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) err = %v, want ErrInvalidOptions", err)
	}
	if _, err := pnotes.ForWorktree(nil); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) err = %v, want ErrInvalidOptions", err)
	}
	if _, err := pnotes.ForWorktree(&worktree.Worktree{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("ForWorktree(&worktree.Worktree{}) err = %v, want ErrCapabilityUnavailable", err)
	}

	// Format mismatch between object and reference stores or explicit format:
	if _, err := pnotes.ForStores(sha1Objs, sha256Refs, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("mismatched formats err = %v, want ErrFormatMismatch", err)
	}
	if _, err := pnotes.ForStores(sha1Objs, sha1Refs, object.SHA256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("mismatched explicit format err = %v, want ErrFormatMismatch", err)
	}

	env := newNotesEnv(t, ctx, object.SHA1, 1)
	if _, err := env.wtTarget.WithStateTree(env.state); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("WithStateTree on worktree target err = %v, want ErrInvalidOptions", err)
	}
	if _, err := env.stTarget.WithStateTree(nil); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("WithStateTree(nil) err = %v, want ErrInvalidOptions", err)
	}
	if _, err := env.roTarget.WithStateTree(env.state); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WithStateTree on read-only target err = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := env.stTarget.WithStateTree(env.state); err != nil {
		t.Fatalf("WithStateTree on stores target failed: %v", err)
	}

	// Zero Target refuses read and write operations cleanly:
	var zero pnotes.Target
	if _, err := pnotes.Show(ctx, zero, pnotes.ShowRequest{}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Show on zero Target err = %v", err)
	}
	if _, err := pnotes.Add(ctx, env.roTarget, pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("hi")))); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Add on read-only Target err = %v", err)
	}

	// ExpandRefName & ResolveRefName precedence (REQ-notes-reference):
	cases := []struct {
		raw  string
		want string
	}{
		{"commits", "refs/notes/commits"},
		{"review/v1", "refs/notes/review/v1"},
		{"notes/bugs", "refs/notes/bugs"},
		{"refs/notes/custom", "refs/notes/custom"},
	}
	for _, tc := range cases {
		got, err := pnotes.ExpandRefName(tc.raw)
		if err != nil || got.String() != tc.want {
			t.Fatalf("ExpandRefName(%q) = (%q, %v), want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := pnotes.ExpandRefName(""); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("ExpandRefName(\"\") err = %v", err)
	}
	if _, err := pnotes.ExpandRefName("bad..ref"); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("ExpandRefName(\"bad..ref\") err = %v", err)
	}

	// Precedence: Ref > Explicit > EnvNotesRef > ConfiguredRef > DefaultNotesRef
	defName, err := pnotes.ResolveRefName(pnotes.RefSelection{})
	if err != nil || defName.String() != pnotes.DefaultNotesRef {
		t.Fatalf("default ResolveRefName = (%q, %v)", defName, err)
	}
	cfgRef := reference.MustNewName("refs/notes/from-cfg")
	gotCfg, err := pnotes.ResolveRefName(pnotes.RefSelection{ConfiguredRef: cfgRef})
	if err != nil || gotCfg != cfgRef {
		t.Fatalf("ConfiguredRef = (%q, %v)", gotCfg, err)
	}
	gotEnv, err := pnotes.ResolveRefName(pnotes.RefSelection{
		EnvNotesRef:   "refs/notes/from-env",
		ConfiguredRef: cfgRef,
	})
	if err != nil || gotEnv.String() != "refs/notes/from-env" {
		t.Fatalf("EnvNotesRef = (%q, %v)", gotEnv, err)
	}
	if _, err := pnotes.ResolveRefName(pnotes.RefSelection{EnvNotesRef: "not a valid ref"}); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("invalid EnvNotesRef err = %v", err)
	}
	gotExp, err := pnotes.ResolveRefName(pnotes.RefSelection{
		Explicit:      "short",
		EnvNotesRef:   "refs/notes/from-env",
		ConfiguredRef: cfgRef,
	})
	if err != nil || gotExp.String() != "refs/notes/short" {
		t.Fatalf("Explicit = (%q, %v)", gotExp, err)
	}
	explicitTyped := reference.MustNewName("refs/notes/typed")
	gotTyped, err := pnotes.ResolveRefName(pnotes.RefSelection{
		Ref:           explicitTyped,
		EnvNotesRef:   "refs/notes/from-env",
		ConfiguredRef: cfgRef,
	})
	if err != nil || gotTyped != explicitTyped {
		t.Fatalf("Ref = (%q, %v)", gotTyped, err)
	}
	if _, err := pnotes.ResolveRefName(pnotes.RefSelection{
		Ref:      explicitTyped,
		Explicit: "short",
	}); !errors.Is(err, pnotes.ErrInvalidOptions) {
		t.Fatalf("ResolveRefName(Ref + Explicit) = %v, want ErrInvalidOptions", err)
	}

	// Write scope vs read scope (REQ-notes-write-scope):
	outsideRef := reference.MustNewName("refs/heads/main")
	addReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("body")))
	addReq.Selection.Ref = outsideRef
	if _, err := pnotes.Add(ctx, env.stTarget, addReq); !errors.Is(err, pnotes.ErrPreconditionFailed) {
		t.Fatalf("Add outside refs/notes/ err = %v, want ErrPreconditionFailed", err)
	}
	// Read-only Show on a non-refs/notes/ ref is permitted (REQ-notes-write-scope):
	showRes, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{
		Selection: pnotes.RefSelection{Ref: outsideRef},
	})
	if err != nil || showRes.Outcome != pnotes.OutcomeAbsentNote {
		t.Fatalf("Show outside refs/notes/ = (%+v, %v)", showRes, err)
	}

	// Direct tree target on a notes ref is permitted on read (`REQ-notes-read-root`)
	// and refused as UnexpectedObjectTypeError on write (`REQ-notes-write-parent`):
	emptyTree := mustPersistTree(t, ctx, env.objs, nil)
	treeNotesRef := reference.MustNewName("refs/notes/direct-tree")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: treeNotesRef, New: reference.SetDirect(emptyTree.ID())}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pnotes.List(ctx, env.roTarget, pnotes.ListRequest{
		Selection: pnotes.RefSelection{Ref: treeNotesRef},
	}); err != nil {
		t.Fatalf("List on direct tree notes ref failed: %v", err)
	}
	addTreeReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("note")))
	addTreeReq.Selection.Ref = treeNotesRef
	addTreeReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, env.stTarget, addTreeReq); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("Add on direct tree notes ref err = %v, want ErrUnexpectedObjectType", err)
	}

	// Nil EventSinkFunc guard:
	var nilSink pnotes.EventSinkFunc
	nilSink.OnNotesEvent(pnotes.Event{Step: pnotes.StepUpdateReference})
	called := 0
	nonNilSink := pnotes.EventSinkFunc(func(_ pnotes.Event) { called++ })
	nonNilSink.OnNotesEvent(pnotes.Event{Step: pnotes.StepUpdateReference})
	if called != 1 {
		t.Fatalf("called = %d, want 1", called)
	}
}

type readerPersisterOnly struct {
	r object.Reader
	p object.Persister
}

func (rp readerPersisterOnly) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return rp.r.Object(ctx, id)
}

func (rp readerPersisterOnly) Persist(ctx context.Context, objs ...object.Object) error {
	return rp.p.Persist(ctx, objs...)
}

func TestTargetNarrowCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newNotesEnv(t, ctx, object.SHA1, 2)

	// 1. Add and Show succeed over narrow {object.Reader, object.Persister} + reference.Store
	// without Scanner, Deleter, Checker, or PrefixResolver.
	narrowObjs := readerPersisterOnly{r: env.objs, p: env.objs}
	narrowTarget, err := pnotes.ForStores(narrowObjs, env.refs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(narrow): %v", err)
	}
	if !narrowTarget.Valid() || narrowTarget.Format() != object.SHA1 || narrowTarget.Objects() == nil || narrowTarget.References() == nil {
		t.Fatalf("unexpected narrowTarget accessors: Valid=%v Format=%v", narrowTarget.Valid(), narrowTarget.Format())
	}
	addReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("narrow note\n")))
	addReq.Object = pnotes.ObjectSpec{ID: env.commits[0].ID()}
	addReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, narrowTarget, addReq); err != nil {
		t.Fatalf("Add over narrow {Reader, Persister}: %v", err)
	}
	sh, err := pnotes.Show(ctx, narrowTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{ID: env.commits[0].ID()}})
	if err != nil || !sh.Found || string(sh.Content) != "narrow note\n" {
		t.Fatalf("Show over narrow target = (%+v, %v)", sh, err)
	}

	// 2. MergeAbort requires only reference.Store + WritableStateTree without object.Persister!
	abortState := newMemStateTree(object.SHA1, env.refs)
	if err := statefiles.WriteNotesMergeState(
		ctx,
		abortState,
		env.refs,
		statefiles.NotesMergeState{
			Destination: reference.MustNewName(pnotes.DefaultNotesRef),
			Partial:     env.commits[0].ID(),
		},
		nil,
		statefiles.WriteOptions{Format: object.SHA1},
	); err != nil {
		t.Fatalf("WriteNotesMergeState: %v", err)
	}
	abortBase, err := pnotes.ForStores(pureObjectReader{r: env.objs}, env.refs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(pureObjectReader, refStore): %v", err)
	}
	abortTarget, err := abortBase.WithStateTree(abortState)
	if err != nil {
		t.Fatalf("WithStateTree without object.Persister: %v", err)
	}
	if err := pnotes.MergeAbort(ctx, abortTarget, pnotes.MergeAbortOptions{}); err != nil {
		t.Fatalf("MergeAbort without object.Persister: %v", err)
	}
	natAfter, err := statefiles.ReadNative(ctx, abortState, env.refs, statefiles.ReadOptions{Format: object.SHA1})
	if err != nil || natAfter.NotesMerge != nil {
		t.Fatalf("expected NOTES_MERGE state cleared, got (%+v, %v)", natAfter.NotesMerge, err)
	}
}

func TestTargetCustomHeadRefAcrossOperations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newNotesEnv(t, ctx, object.SHA1, 2)
	c0, c1 := env.commits[0].ID(), env.commits[1].ID()

	// Note: env's `"HEAD"` points to `c1`, whereas custom head refs point to `c0`!
	sessionHead := reference.MustNewName("refs/worktree/session-head")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: sessionHead, New: reference.SetDirect(c0)}},
	}); err != nil {
		t.Fatal(err)
	}

	if (pnotes.Target{}).HeadRef().String() != "HEAD" || env.stTarget.WithHeadRef(reference.Name{}).HeadRef().String() != "HEAD" {
		t.Fatal("expected zero HeadRef / WithHeadRef(zero) to normalize to HEAD")
	}

	// 1. ForRepository captures repo.ImplicitHead():
	repoOpts := repository.DefaultOptions()
	repoOpts.ImplicitHead = sessionHead
	repo, err := repository.New(env.objs, env.refs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}
	repoTarget, err := pnotes.ForRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	if repoTarget.HeadRef() != sessionHead {
		t.Fatalf("repoTarget.HeadRef() = %q, want %q", repoTarget.HeadRef(), sessionHead)
	}
	addReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("on c0 via ImplicitHead")))
	addReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, repoTarget, addReq); err != nil {
		t.Fatalf("Add via repoTarget ImplicitHead: %v", err)
	}

	// 2. ForWorktree captures wt.HeadRef():
	customIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	customWT, err := worktree.OpenWithOptions(env.objs, env.refs, nil, customIdx, worktree.Options{
		HeadRef: sessionHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := pnotes.ForWorktree(customWT)
	if err != nil || wtTarget.HeadRef() != sessionHead {
		t.Fatalf("ForWorktree(custom HeadRef) = (%q, %v), want %q", wtTarget.HeadRef(), err, sessionHead)
	}
	appReq := pnotes.DefaultAppendRequest(pnotes.LiteralBytes([]byte("appended via wt.HeadRef")))
	appReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Append(ctx, wtTarget, appReq); err != nil {
		t.Fatalf("Append via wtTarget HeadRef: %v", err)
	}

	// 3. ForStores(...).WithHeadRef(...) across Show, Copy (omitted To), and Remove (omitted Objects):
	stCustom := env.stTarget.WithHeadRef(sessionHead)
	sh, err := pnotes.Show(ctx, stCustom, pnotes.ShowRequest{})
	if err != nil || !sh.Found || sh.AnnotatedID != c0 || !bytesContains(sh.Content, "appended via wt.HeadRef") {
		t.Fatalf("Show omitted Object via custom HeadRef = (%+v, %v)", sh, err)
	}
	// Default `"HEAD"` (`c1`) was NOT touched!
	shHead, err := pnotes.Show(ctx, env.roTarget, pnotes.ShowRequest{})
	if err != nil || shHead.Found {
		t.Fatalf("expected default HEAD (%s) untouched, got (%+v, %v)", c1, shHead, err)
	}

	altHead := reference.MustNewName("refs/worktree/alt-head")
	if _, err := env.refs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: altHead, New: reference.SetDirect(c1)}},
	}); err != nil {
		t.Fatal(err)
	}
	stAlt := env.stTarget.WithHeadRef(altHead)
	cpReq := pnotes.CopyRequest{
		From:     pnotes.ObjectSpec{ID: c0},
		Identity: probeIdentityOptions(),
	}
	if _, err := pnotes.Copy(ctx, stAlt, cpReq); err != nil {
		t.Fatalf("Copy omitted To via custom HeadRef: %v", err)
	}
	shAlt, err := pnotes.Show(ctx, stAlt, pnotes.ShowRequest{})
	if err != nil || !shAlt.Found || shAlt.AnnotatedID != c1 {
		t.Fatalf("Show after Copy to custom HeadRef = (%+v, %v)", shAlt, err)
	}
	rmReq := pnotes.RemoveRequest{Identity: probeIdentityOptions()}
	if _, err := pnotes.Remove(ctx, stAlt, rmReq); err != nil {
		t.Fatalf("Remove omitted Objects via custom HeadRef: %v", err)
	}
	shAltAfter, err := pnotes.Show(ctx, stAlt, pnotes.ShowRequest{})
	if err != nil || shAltAfter.Found {
		t.Fatalf("expected note on c1 removed via custom HeadRef, got (%+v, %v)", shAltAfter, err)
	}

	// Absent custom HeadRef returns revision.ErrUnknownRevision without DWIM fallback to tags/branches!
	absentHead := reference.MustNewName("refs/worktree/missing-head")
	if _, err := pnotes.Show(ctx, env.roTarget.WithHeadRef(absentHead), pnotes.ShowRequest{}); !errors.Is(err, revision.ErrUnknownRevision) {
		t.Fatalf("Show with absent custom HeadRef = %v, want revision.ErrUnknownRevision", err)
	}

	// 4. Explicit revparse expressions (`"@"` and `"HEAD~1"` and `"HEAD@{0}"` / `"HEAD@{1}"`) alias `"HEAD"` to Target.HeadRef()!
	// Root `"HEAD"` stays on c0 while altHead advances c0 -> c1 with reflog history.
	logRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	actor := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1_700_000_000, OffsetMinutes: 0},
	}
	if _, err := logRefs.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: reference.MustNewName("HEAD"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c0),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "seed HEAD"}),
			},
			{
				Name: altHead,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c0),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "seed altHead"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := logRefs.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: altHead,
				Old:  reference.ExpectID(c0),
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "advance altHead"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	aliasTarget, err := pnotes.ForStores(env.objs, logRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	aliasTarget = aliasTarget.WithHeadRef(altHead)
	addAtReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("note on c1 via @")))
	addAtReq.Object = pnotes.ObjectSpec{Revision: "@"}
	addAtReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, aliasTarget, addAtReq); err != nil {
		t.Fatalf("Add(Revision=@) on custom HeadRef: %v", err)
	}
	addParentReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("note on c0 via HEAD~1")))
	addParentReq.Object = pnotes.ObjectSpec{Revision: "HEAD~1"}
	addParentReq.Identity = probeIdentityOptions()
	if _, err := pnotes.Add(ctx, aliasTarget, addParentReq); err != nil {
		t.Fatalf("Add(Revision=HEAD~1) on custom HeadRef: %v", err)
	}
	shC1, err := pnotes.Show(ctx, aliasTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{Revision: "HEAD@{0}"}})
	if err != nil || !shC1.Found || shC1.AnnotatedID != c1 || !bytesContains(shC1.Content, "note on c1 via @") {
		t.Fatalf("Show(HEAD@{0}) on custom HeadRef = (%+v, %v)", shC1, err)
	}
	shC0, err := pnotes.Show(ctx, aliasTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{Revision: "HEAD@{1}"}})
	if err != nil || !shC0.Found || shC0.AnnotatedID != c0 || !bytesContains(shC0.Content, "note on c0 via HEAD~1") {
		t.Fatalf("Show(HEAD@{1}) on custom HeadRef = (%+v, %v)", shC0, err)
	}

	// Also verify Merge Remote="HEAD" / "@" resolves through custom HeadRef!
	notesCommitRes, err := reference.Resolve(ctx, logRefs, reference.MustNewName(pnotes.DefaultNotesRef))
	if err != nil {
		t.Fatal(err)
	}
	notesHead := reference.MustNewName("refs/worktree/notes-head")
	if _, err := logRefs.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: notesHead, New: reference.SetDirect(notesCommitRes.ID)}},
	}); err != nil {
		t.Fatal(err)
	}
	mergeReq := pnotes.DefaultMergeRequest("@")
	mergeReq.Selection = pnotes.RefSelection{Ref: reference.MustNewName("refs/notes/merged-from-custom-head")}
	mergeReq.Identity = probeIdentityOptions()
	mOut, err := pnotes.Merge(ctx, aliasTarget.WithHeadRef(notesHead), mergeReq)
	if err != nil || mOut.Outcome != pnotes.OutcomeComplete {
		t.Fatalf("Merge(Remote=@) on custom HeadRef = (%+v, %v)", mOut, err)
	}

	// 5. Validator-wrapped store admitting ONLY "refs/*" (rejecting root "HEAD"
	// on Lookup, History, and StoredTarget) with symbolic "refs/sessions/s1/head" -> "refs/heads/main":
	rawSessRefs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	sessHead := reference.MustNewName("refs/sessions/s1/head")
	mainBranch := reference.MustNewName("refs/heads/main")
	if _, err := rawSessRefs.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: mainBranch,
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(c0),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "seed main"}),
			},
			{
				Name:    sessHead,
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(mainBranch),
				NoDeref: true,
				Log:     opt.Of(reflog.Input{Committer: actor, Message: "attach session head"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rawSessRefs.UpdateWithLog(ctx, reflog.Batch{
		TrackedSymref: opt.Of(sessHead),
		Updates: []reflog.BatchUpdate{
			{
				Name: mainBranch,
				Old:  reference.ExpectID(c0),
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: actor, Message: "advance main"}),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	refsOnlyValidator := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		switch req.Op {
		case reference.ValidateOpLookup, reference.ValidateOpHistory, reference.ValidateOpUpdateOperand:
			if !strings.HasPrefix(req.OriginalName.String(), "refs/") {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "only refs/* admitted"}
			}
		case reference.ValidateOpStoredTarget:
			if !strings.HasPrefix(req.OriginalName.String(), "refs/") {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "only refs/* admitted"}
			}
			if !strings.HasPrefix(req.StoredTarget, "refs/") {
				return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "only refs/* targets admitted"}
			}
		case reference.ValidateOpUpdateTarget:
			if !req.TargetName.IsZero() && !strings.HasPrefix(req.TargetName.String(), "refs/") {
				return &reference.InvalidNameError{Name: req.TargetName.String(), Reason: "only refs/* admitted"}
			}
		}
		return nil
	})
	valSessRefs := reference.WrapValidator(rawSessRefs, refsOnlyValidator)
	valTarget, err := pnotes.ForStores(env.objs, valSessRefs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	valTarget = valTarget.WithHeadRef(sessHead)
	for _, tc := range []struct {
		rev  string
		want object.ID
	}{
		{"HEAD", c1},
		{"@", c1},
		{"HEAD~1", c0},
		{"HEAD@{0}", c1},
		{"HEAD@{1}", c0},
	} {
		addSpecReq := pnotes.DefaultAddRequest(pnotes.LiteralBytes([]byte("note-" + tc.rev)))
		addSpecReq.Object = pnotes.ObjectSpec{Revision: tc.rev}
		addSpecReq.Force = true
		addSpecReq.Identity = probeIdentityOptions()
		if _, err := pnotes.Add(ctx, valTarget, addSpecReq); err != nil {
			t.Fatalf("Add(Revision=%q) under refs/*-only validator: %v", tc.rev, err)
		}
		gotSh, err := pnotes.Show(ctx, valTarget, pnotes.ShowRequest{Object: pnotes.ObjectSpec{Revision: tc.rev}})
		if err != nil || !gotSh.Found || gotSh.AnnotatedID != tc.want {
			t.Fatalf("Show(Revision=%q) under refs/*-only validator = (%+v, %v), want %s", tc.rev, gotSh, err, tc.want)
		}
	}
}

func bytesContains(b []byte, sub string) bool {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == sub {
			return true
		}
	}
	return false
}
