package namespace_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
	"slices"
	"strings"
	"testing"
)

func TestNamespaceCompositionAndSubstitution(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-architecture-compose",
		"REQ-architecture-substitution",
		"REQ-reference-namespace-prefix",
		"REQ-reference-namespace-isolation",
	)

	for _, mode := range []string{"bindable", "custom-provider"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			hostHead := reference.MustNewName("HEAD")
			core := newTestFakeCore(object.SHA1, reference.StoreProperties{
				AtomicScope:           reference.AtomicWholeStore,
				CaseConflictsPossible: true,
			}, reflog.Properties{
				Retention:      reflog.RetentionSurvivesAllDeletes,
				TrackedSymref:  hostHead,
				RetargetSymref: hostHead,
			})
			core.extras = []object.ID{testSHA1ID(0xee)}

			var backing reference.Store
			if mode == "bindable" {
				// Attach a strict root validator to backing to prove Wrap detaches it
				// when writing "<prefix>HEAD".
				backing = (&bindableStore{core: core}).WithValidator(tenantPolicyValidator{allowOneLevel: false})
			} else {
				backing = customNonBindableStore{
					core:        core,
					uncompField: map[string]int{"custom": 1},
				}
			}

			idRoot := testSHA1ID(0x01)
			idA1 := testSHA1ID(0xa1)
			idA2 := testSHA1ID(0xa2)
			idB1 := testSHA1ID(0xb1)
			idPeeled := testSHA1ID(0xcc)

			// Seed host root HEAD + refs/heads/main so we verify host TrackedSymref /
			// RetargetSymref and ExtraRoots never leak or trigger on tenant operations.
			core.setRaw("HEAD", reference.SnapshotEntry{Value: reference.MustSymbolic(reference.MustNewName("refs/heads/main"))})
			core.setRaw("refs/heads/main", reference.SnapshotEntry{Value: reference.MustDirect(idRoot)})

			nsA := namespace.Wrap(backing, namespace.MustNewPrefix("tenants/acme"))
			nsB := namespace.Wrap(backing, namespace.MustNewPrefix("tenants/beta"))

			// UnwrapStore MUST NOT be implemented (preventing ExtraRootSource bypass).
			if _, ok := any(nsA).(reference.StoreUnwrapper); ok {
				t.Fatalf("nsA implements StoreUnwrapper; raw multi-tenant unwrap must be blocked")
			}
			if _, ok := reference.UnwrapAs[reference.ExtraRootSource](nsA); ok {
				t.Fatalf("ExtraRootSource leaked across namespace boundary")
			}

			// Out-of-namespace host TrackedSymref/RetargetSymref are stripped from reflog.PropertiesOf.
			propsA, ok := reference.PropertiesOf(nsA)
			if !ok {
				t.Fatalf("PropertiesOf(nsA) = false, want true")
			}
			_ = propsA
			logPropsA, ok := reflog.PropertiesOf(nsA)
			if !ok {
				t.Fatalf("reflog.PropertiesOf(nsA) = false, want true")
			}
			if !logPropsA.TrackedSymref.IsZero() || !logPropsA.RetargetSymref.IsZero() {
				t.Fatalf("host symrefs leaked into tenant ReflogProperties: %+v", logPropsA)
			}

			mainRef := reference.MustNewName("refs/heads/main")
			devRef := reference.MustNewName("refs/heads/dev")
			tagRef := reference.MustNewName("refs/tags/v1")
			headRef := reference.MustNewName("HEAD")
			committer := testCommitter(1700000000)

			// Populate tenant A (HEAD -> refs/heads/main -> idA1, tag v1 with peeled ID) and tenant B.
			var cbEvents []reference.TransactionEvent
			peeledVal, err := reference.NewDirectPeeled(idA1, idPeeled)
			if err != nil {
				t.Fatalf("NewDirectPeeled: %v", err)
			}
			resA, err := reflog.Update(ctx, nsA, reflog.Batch{
				Updates: []reflog.BatchUpdate{
					{
						Name:    headRef,
						Old:     reference.ExpectNoRef(),
						New:     reference.SetSymbolic(mainRef),
						NoDeref: true,
					},
					{
						Name: mainRef,
						Old:  reference.ExpectNoRef(),
						New:  reference.SetDirect(idA1),
						Log:  opt.Of(reflog.Input{Committer: committer, Message: "init main"}),
					},
					{
						Name: tagRef,
						Old:  reference.ExpectNoRef(),
						New:  reference.SetValue(peeledVal),
					},
				},
				Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
					cbEvents = append(cbEvents, ev)
					return nil
				}),
			})
			if err != nil {
				t.Fatalf("nsA initial Update: %v", err)
			}
			if len(resA.Effects) != 3 || resA.Effects[0].Target != headRef || !resA.Effects[0].Value.IsSymbolic() || resA.Effects[0].Value.Target() != mainRef {
				t.Fatalf("unexpected resA.Effects: %+v", resA.Effects)
			}
			// Host HEAD log must stay untouched (0 entries).
			if len(core.logs["HEAD"]) != 0 {
				t.Fatalf("host HEAD dual-logged on tenant update: %+v", core.logs["HEAD"])
			}
			// TransactionHook events and FormatHookLines must use tenant-relative names.
			if len(cbEvents) != 3 {
				t.Fatalf("callback phases = %d, want 3 (preparing, prepared, committed)", len(cbEvents))
			}
			hookText := string(reference.FormatHookLines(object.SHA1, reference.PhasePrepared, cbEvents[1].Updates))
			if strings.Contains(hookText, "tenants/acme/") || !strings.Contains(hookText, "ref:refs/heads/main HEAD\n") {
				t.Fatalf("unexpected prepared FormatHookLines:\n%s", hookText)
			}

			// Populate tenant B with the same reference names pointing to idB1.
			if err := reflog.Apply(ctx, nsB,
				reflog.BatchUpdate{Name: headRef, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef), NoDeref: true},
				reflog.BatchUpdate{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(idB1), Log: opt.Of(reflog.Input{Committer: committer, Message: "init beta"})},
			); err != nil {
				t.Fatalf("nsB initial Update: %v", err)
			}

			// Lookup & Resolve in tenant A see only tenant A's targets and names.
			headVal, err := nsA.Lookup(ctx, headRef)
			if err != nil || !headVal.IsSymbolic() || headVal.Target() != mainRef {
				t.Fatalf("nsA.Lookup(HEAD) = (%v, %v), want Symbolic(refs/heads/main)", headVal, err)
			}
			resolved, err := reference.Resolve(ctx, nsA, headRef)
			if err != nil || resolved.Name != mainRef || resolved.ID != idA1 || len(resolved.Chain) != 2 || resolved.Chain[0] != headRef || resolved.Chain[1] != mainRef {
				t.Fatalf("Resolve(nsA, HEAD) = (%+v, %v)", resolved, err)
			}

			// Dereferencing update through HEAD with explicit TrackedSymref = HEAD updates
			// refs/heads/main and dual-logs both refs/heads/main and HEAD inside tenant A.
			symOverride := "commit via HEAD"
			resDeref, err := reflog.Update(ctx, nsA, reflog.Batch{
				TrackedSymref: opt.Of(headRef),
				Updates: []reflog.BatchUpdate{{
					Name: headRef,
					Old:  reference.ExpectID(idA1),
					New:  reference.SetDirect(idA2),
					Log:  opt.Of(reflog.Input{Committer: committer, Message: "advance", SymrefMessage: opt.Of(symOverride)}),
				}},
			})
			if err != nil {
				t.Fatalf("nsA deref Update(HEAD): %v", err)
			}
			if len(resDeref.Effects) != 1 || resDeref.Effects[0].Target != mainRef || !slices.Equal(resDeref.Effects[0].LogTargets, []reference.Name{mainRef, headRef}) {
				t.Fatalf("unexpected deref Effects: %+v", resDeref.Effects)
			}

			// Duplicate history entry for TrackedSymref scrubs prefix from DuplicateUpdateError.Reason.
			_, dupErr := reflog.Update(ctx, nsA, reflog.Batch{
				TrackedSymref: opt.Of(headRef),
				Updates: []reflog.BatchUpdate{
					{
						Name:    headRef,
						NoDeref: true,
						Old:     reference.ExpectTarget(mainRef),
						New:     reference.SetSymbolic(devRef),
						Log:     opt.Of(reflog.Input{Committer: committer, Message: "m1"}),
					},
					{
						Name: mainRef,
						Old:  reference.ExpectID(idA2),
						New:  reference.SetDirect(idA1),
						Log:  opt.Of(reflog.Input{Committer: committer, Message: "m2"}),
					},
				},
			})
			var dupTyped *reference.DuplicateUpdateError
			if !errors.As(dupErr, &dupTyped) || dupTyped.Target != headRef || strings.Contains(dupTyped.Reason, "tenants/acme/") || dupTyped.Reason != "duplicate history entry for HEAD" {
				t.Fatalf("unexpected DuplicateUpdateError: %+v (%v)", dupTyped, dupErr)
			}

			// ObjectIndexReader filters to tenant A and strips prefix.
			oiA, ok := reference.UnwrapAs[reference.ObjectIndexReader](nsA)
			if !ok {
				t.Fatalf("ObjectIndexReader not exposed on nsA")
			}
			refsPeeled, err := oiA.RefsForObject(ctx, idPeeled)
			if err != nil || !slices.Equal(refsPeeled, []reference.Name{tagRef}) {
				t.Fatalf("RefsForObject(idPeeled) = (%v, %v), want [refs/tags/v1]", refsPeeled, err)
			}
			refsBeta, err := oiA.RefsForObject(ctx, idB1)
			if err != nil || len(refsBeta) != 0 {
				t.Fatalf("RefsForObject(idB1) leaked sibling tenant refs: (%v, %v)", refsBeta, err)
			}

			// NewRootSource yields only tenant A's direct, peeled, and history IDs (never tenant B, host, or ExtraRoots).
			rootsA, err := reflog.NewRootSource(nsA).Roots(ctx)
			if err != nil {
				t.Fatalf("NewRootSource(nsA).Roots: %v", err)
			}
			for _, wantID := range []object.ID{idA1, idA2, idPeeled} {
				if !slices.Contains(rootsA, wantID) {
					t.Fatalf("rootsA %v missing %s", rootsA, wantID)
				}
			}
			for _, forbiddenID := range []object.ID{idRoot, idB1, testSHA1ID(0xee)} {
				if slices.Contains(rootsA, forbiddenID) {
					t.Fatalf("rootsA %v leaked out-of-tenant object ID %s", rootsA, forbiddenID)
				}
			}

			// reflog.Store capabilities: HistoryNames, History, HasHistory, AppendHistory, TransferHistory (with RetargetSymref), DeleteHistory.
			hsA, ok := reference.UnwrapAs[reflog.Store](nsA)
			if !ok {
				t.Fatalf("reflog.Store not exposed on nsA")
			}
			hNames, err := hsA.HistoryNames(ctx)
			if err != nil || !slices.Equal(hNames, []reference.Name{headRef, mainRef}) {
				t.Fatalf("HistoryNames(nsA) = (%v, %v), want [HEAD, refs/heads/main]", hNames, err)
			}
			if err := hsA.AppendHistory(ctx, reflog.AppendRequest{
				Name:      mainRef,
				OldID:     idA2,
				NewID:     idA2,
				Committer: committer,
				Message:   "  manual\nappend  ",
			}); err != nil {
				t.Fatalf("AppendHistory: %v", err)
			}
			xferRes, err := hsA.TransferHistory(ctx, reflog.TransferRequest{
				Source:         mainRef,
				Destination:    devRef,
				OldSource:      reference.ExpectID(idA2),
				OldDestination: reference.ExpectNoRef(),
				Committer:      committer,
				Message:        "rename main to dev",
				RetargetSymref: opt.Of(headRef),
			})
			if err != nil {
				t.Fatalf("TransferHistory: %v", err)
			}
			if xferRes.Source != mainRef || xferRes.Destination != devRef {
				t.Fatalf("TransferHistory result names = (%q, %q)", xferRes.Source, xferRes.Destination)
			}
			for _, step := range xferRes.CompletedSteps {
				if strings.Contains(step.Name.String(), "tenants/acme/") {
					t.Fatalf("CompletedSteps leaked prefix: %+v", xferRes.CompletedSteps)
				}
			}
			headAfterRename, err := nsA.Lookup(ctx, headRef)
			if err != nil || !headAfterRename.IsSymbolic() || headAfterRename.Target() != devRef {
				t.Fatalf("HEAD after rename = (%v, %v), want Symbolic(refs/heads/dev)", headAfterRename, err)
			}
			// Host HEAD must still point to refs/heads/main!
			if core.refs["HEAD"].Value.Target().String() != "refs/heads/main" {
				t.Fatalf("host HEAD was retargeted by tenant TransferHistory: %+v", core.refs["HEAD"])
			}

			devEntries, err := hsA.History(ctx, devRef)
			if err != nil || len(devEntries) < 2 {
				t.Fatalf("History(dev) = (%v, %v)", devEntries, err)
			}
			delRes, err := hsA.DeleteHistory(ctx, reflog.DeleteRequest{
				Name:            devRef,
				Ordinals:        []int{0},
				ExpectedHistory: reflog.ExpectEntries(devEntries),
				Rewrite:         true,
			})
			if err != nil || delRes.Source != devRef {
				t.Fatalf("DeleteHistory: (%+v, %v)", delRes, err)
			}

			// Cross-tenant Migrate (nsA -> fresh nsC on the same backing store) succeeds,
			// while self/view/overlapping Migrate is refused without panicking!
			nsC := namespace.Wrap(backing, namespace.MustNewPrefix("tenants/gamma"))
			if err := reference.Migrate(ctx, nsA, nsA); !errors.Is(err, reference.ErrMigrationRefused) {
				t.Fatalf("self Migrate(nsA, nsA) = %v, want ErrMigrationRefused", err)
			}
			nsAVal := nsA.(reference.ValidatorBindable).WithValidator(tenantPolicyValidator{allowOneLevel: true})
			if err := reference.Migrate(ctx, nsA, nsAVal); !errors.Is(err, reference.ErrMigrationRefused) {
				t.Fatalf("view Migrate(nsA, nsAVal) = %v, want ErrMigrationRefused", err)
			}
			nsSub := namespace.Wrap(nsA, namespace.MustNewPrefix("nested"))
			if err := reference.Migrate(ctx, nsA, nsSub); !errors.Is(err, reference.ErrMigrationRefused) {
				t.Fatalf("overlapping child Migrate(nsA, nsSub) = %v, want ErrMigrationRefused", err)
			}
			if mode == "bindable" {
				if err := reference.Migrate(ctx, backing, nsC); !errors.Is(err, reference.ErrMigrationRefused) {
					t.Fatalf("overlapping root Migrate(backing, nsC) = %v, want ErrMigrationRefused", err)
				}
			}
			if err := reflog.Migrate(ctx, nsA, nsC, reflog.MigrateOptions{}); err != nil {
				t.Fatalf("cross-tenant Migrate(nsA, nsC) = %v, want nil", err)
			}
			cDev, err := nsC.Lookup(ctx, devRef)
			if err != nil || !cDev.IsDirect() || cDev.TargetID() != idA2 {
				t.Fatalf("nsC.Lookup(dev) after Migrate = (%v, %v), want %s", cDev, err, idA2)
			}
			hsC, _ := reference.UnwrapAs[reflog.Reader](nsC)
			if cLogs, err := hsC.History(ctx, devRef); err != nil || len(cLogs) != len(devEntries)-1 {
				t.Fatalf("nsC.History(dev) after Migrate = (%d, %v), want %d", len(cLogs), err, len(devEntries)-1)
			}
		})
	}
}

type nsAuthHook struct {
	authErr error
	phases  *[]reference.TransactionPhase
}

func (h nsAuthHook) AuthorizeTransaction(context.Context) error { return h.authErr }

func (h nsAuthHook) OnTransaction(_ context.Context, ev reference.TransactionEvent) error {
	if h.phases != nil {
		*h.phases = append(*h.phases, ev.Phase)
	}
	return nil
}

func TestNamespaceTransactionAuthorizerAndSlotIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := testSHA1ID(0x11)
	mainRef := reference.MustNewName("refs/heads/main")

	for _, mode := range []string{"bindable", "custom-provider"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			core := newTestFakeCore(object.SHA1, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore}, reflog.Properties{})
			var backing reference.Store
			if mode == "bindable" {
				backing = &bindableStore{core: core}
			} else {
				backing = customNonBindableStore{core: core, uncompField: map[string]int{"x": 1}}
			}
			ns := namespace.Wrap(backing, namespace.MustNewPrefix("tenants/acme"))

			authDenied := errors.New("hook execution refused")
			var phases []reference.TransactionPhase
			_, err := ns.Update(ctx, reference.Batch{
				Updates:  []reference.Update{{Name: mainRef, New: reference.SetDirect(id1)}},
				Callback: nsAuthHook{authErr: authDenied, phases: &phases},
			})
			if !errors.Is(err, authDenied) || errors.Is(err, reference.ErrHookRefused) {
				t.Fatalf("ns.Update auth denied = %v, want exact authDenied", err)
			}
			if len(phases) != 0 {
				t.Fatalf("ns.Update delivered phases despite auth denial: %v", phases)
			}

			_, err = reflog.Update(ctx, ns, reflog.Batch{
				Updates: []reflog.BatchUpdate{{
					Name: mainRef,
					New:  reference.SetDirect(id1),
					Log:  opt.Of(reflog.Input{Committer: testCommitter(1700000000), Message: "denied"}),
				}},
				Callback: nsAuthHook{authErr: authDenied, phases: &phases},
			})
			if !errors.Is(err, authDenied) || errors.Is(err, reference.ErrHookRefused) {
				t.Fatalf("reflog.Update(ns) auth denied = %v, want exact authDenied", err)
			}
			if len(phases) != 0 {
				t.Fatalf("reflog.Update(ns) delivered phases despite auth denial: %v", phases)
			}

			// Chained hooks through namespace.Wrap: when hook 1 refuses PhasePreparing,
			// downstream hook 2 NEVER receives PhaseAborted!
			var trace []string
			refuseErr := errors.New("refuse preparing in ns")
			chained := reference.ChainTransactionHooks(
				reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
					trace = append(trace, "h1:"+string(ev.Phase))
					if ev.Phase == reference.PhasePreparing {
						return refuseErr
					}
					return nil
				}),
				reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
					trace = append(trace, "h2:"+string(ev.Phase))
					return nil
				}),
			)
			_, err = ns.Update(ctx, reference.Batch{
				Updates:  []reference.Update{{Name: mainRef, New: reference.SetDirect(id1)}},
				Callback: chained,
			})
			if !errors.Is(err, reference.ErrHookRefused) || !errors.Is(err, refuseErr) {
				t.Fatalf("ns.Update chained Preparing refusal = %v", err)
			}
			if !slices.Equal(trace, []string{"h1:preparing", "h1:aborted"}) {
				t.Fatalf("ns.Update chained Preparing refusal trace = %v, want [h1:preparing h1:aborted]", trace)
			}
		})
	}

	// ResolveSlotIdentity across namespace.Wrap and partition.Store.
	sharedCore := newTestFakeCore(object.SHA1, reference.StoreProperties{}, reflog.Properties{})
	privCore := newTestFakeCore(object.SHA1, reference.StoreProperties{}, reflog.Properties{})
	sharedNS := namespace.Wrap(&bindableStore{core: sharedCore}, namespace.MustNewPrefix("tenants/acme"))
	partView := partition.New(sharedNS, partition.Options{
		Private:      &bindableStore{core: privCore},
		PrivateNames: pattern.Func(func(raw string) bool { return raw == "HEAD" }),
	})

	if reference.ResolveSlotIdentity(partView, "HEAD") == reference.ResolveSlotIdentity(sharedNS, "HEAD") {
		t.Fatal("private worktree HEAD slot collided with shared tenant HEAD slot")
	}
	if got, want := reference.ResolveSlotIdentity(partView, "refs/heads/main"), reference.ResolveSlotIdentity(sharedNS, "refs/heads/main"); got != want {
		t.Fatalf("shared branch slot mismatch: got %+v, want %+v", got, want)
	}
}
