package remote_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestPlanAndExecutePushDefaultsLeasesIncludesFollowTagsNegotiateAndTracking(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-urls",
		"REQ-remote-push-direct-cas",
		"REQ-remote-push-compile-commands",
		"REQ-remote-push-default",
		"REQ-remote-push-default-context",
		"REQ-remote-push-selections",
		"REQ-remote-push-follow-tags",
		"REQ-remote-push-local-check",
		"REQ-remote-push-force",
		"REQ-remote-push-lease",
		"REQ-remote-push-includes",
		"REQ-remote-push-atomic-local",
		"REQ-remote-push-client",
		"REQ-remote-push-refused",
		"REQ-remote-push-tracking",
		"REQ-remote-push-history",
		"REQ-remote-push-tracking-expect",
		"REQ-remote-push-dry",
		"REQ-remote-push-guarantee",
		"REQ-remote-no-config-write",
		"REQ-remote-push-negotiation",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)
	b1 := srv.objs.putBlob(ctx, "base\n")
	t1 := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	c1 := srv.objs.putCommit(ctx, t1, nil, 1700010000, "c1\n")

	bRem := srv.objs.putBlob(ctx, "remote-diverged\n")
	tRem := srv.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bRem})
	cRem := srv.objs.putCommit(ctx, tRem, []object.ID{c1}, 1700010100, "cRem\n")
	srv.refs.putDirect("refs/heads/main", cRem)

	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV0)

	// Local repository has `c1`, `cRem`, and new forced commit `cLoc` (branched from `c1`, NOT `cRem`),
	// plus an annotated tag `v1.0` on `cLoc` and a lightweight tag `lw-tag` on `cLoc`!
	loc := newTestRepo(object.SHA1)
	_ = loc.objs.putBlob(ctx, "base\n")
	_ = loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	_ = loc.objs.putCommit(ctx, t1, nil, 1700010000, "c1\n")
	_ = loc.objs.putBlob(ctx, "remote-diverged\n")
	_ = loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bRem})
	_ = loc.objs.putCommit(ctx, tRem, []object.ID{c1}, 1700010100, "cRem\n")

	bLoc := loc.objs.putBlob(ctx, "local-new\n")
	tLoc := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bLoc})
	cLoc := loc.objs.putCommit(ctx, tLoc, []object.ID{c1}, 1700010200, "cLoc\n")
	annTag := loc.objs.putAnnotatedTag(ctx, cLoc, object.KindCommit, "v1.0")

	loc.refs.putDirect("refs/heads/main", cLoc)
	loc.refs.putSymbolic("HEAD", "refs/heads/main")
	// Shorthand destination in `FetchSpecs` (`remotes/origin/*`) to verify qualification!
	loc.refs.putDirect("refs/remotes/origin/main", cRem)
	loc.refs.putDirect("refs/tags/v1.0", annTag)
	loc.refs.putDirect("refs/tags/lw-tag", cLoc)

	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchURLs = []string{rawURL}
	rem.FetchSpecs = []refspec.Spec{
		mustParseSpec(t, "+refs/heads/*:remotes/origin/*", refspec.ModeFetch, object.SHA1),
	}
	rem.NegotiationRestrict = []string{"heads/*"}

	// 1. Cross-remote upstream (`refs/remotes/other/main`) MUST fail under `PushDefaultUpstream`!
	badUpOpts := remote.DefaultPushOptions()
	badUpOpts.Format = object.SHA1
	badUpOpts.Remote = rem
	badUpOpts.Dial = dialOpts
	badUpOpts.PushDefault = settings.PushDefaultUpstream
	badUpOpts.Objects = loc.objs
	badUpOpts.LocalReferences = loc.refs
	badUpOpts.Tracking = revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
		return revision.BranchTracking{Upstream: reference.MustNewName("refs/remotes/other/main")}, true
	})
	if _, err := remote.PlanPush(ctx, badUpOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan for cross-remote upstream, got %v", err)
	}

	// ExecutePush preflight validates local options BEFORE dialing or checking ctx.Err() (`REQ-remote-precedence`)!
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	badPreflight := remote.DefaultPushOptions()
	badPreflight.RemoteURL = "https://unreachable.invalid/repo.git"
	badPreflight.Mirror = true
	badPreflight.AllBranches = true
	if _, err := remote.ExecutePush(cancCtx, badPreflight); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan before dial/ctx.Err() on contradictory selection flags, got %v", err)
	}

	// 2. `AutoSetupRemote` returns typed `ProposedUpstreamTracking` and redacts `plan.RemoteURL`!
	autoOpts := remote.DefaultPushOptions()
	autoOpts.Format = object.SHA1
	autoOpts.Remote = rem
	autoOpts.Dial = dialOpts
	autoOpts.PushDefault = settings.PushDefaultSimple
	autoOpts.AutoSetupRemote = true
	autoOpts.Force = true
	autoOpts.Objects = loc.objs
	autoOpts.LocalReferences = loc.refs
	autoPlan, err := remote.PlanPush(ctx, autoOpts)
	if err != nil {
		t.Fatalf("PlanPush(AutoSetupRemote): %v", err)
	}
	if strings.Contains(autoPlan.RemoteURL, "s3cr3t") || strings.Contains(autoPlan.RemoteURL, "topsecret") {
		t.Fatalf("secret leaked in PushPlan.RemoteURL: %q", autoPlan.RemoteURL)
	}
	if len(autoPlan.ProposedTracking) != 1 || autoPlan.ProposedTracking[0].Branch.String() != "refs/heads/main" || autoPlan.ProposedTracking[0].Remote != "origin" {
		t.Fatalf("unexpected ProposedTracking: %+v", autoPlan.ProposedTracking)
	}

	// 3. Tracking-derived `force-with-lease` + `force-if-includes` refuses when `cRem` was never in local branch reflog,
	// then succeeds once `cRem` is recorded in local branch reflog after tracking timestamp!
	leaseOpts := remote.DefaultPushOptions()
	leaseOpts.Format = object.SHA1
	leaseOpts.Remote = rem
	leaseOpts.Dial = dialOpts
	leaseOpts.PushDefault = settings.PushDefaultUpstream
	leaseOpts.FollowTags = true
	leaseOpts.Leases = []remote.LeaseSpec{{Kind: remote.LeaseFromTracking}}
	leaseOpts.ForceIfIncludes = true
	leaseOpts.Atomic = true
	leaseOpts.Objects = loc.objs
	leaseOpts.LocalReferences = loc.refs
	leaseOpts.Updater = loc.refs
	leaseOpts.GlobCompiler = testWildmatchCompiler()
	leaseOpts.Transfer.Negotiate = true
	leaseOpts.Committer = object.Identity{Name: "Pusher", Email: "p@example.com", When: object.RecordedTime{Seconds: 1700010500}}
	leaseOpts.Tracking = revision.TrackingSourceFunc(func(branch string) (revision.BranchTracking, bool) {
		return revision.BranchTracking{Upstream: reference.MustNewName("refs/remotes/origin/main")}, true
	})

	if _, err := remote.ExecutePush(ctx, leaseOpts); !errors.Is(err, remote.ErrApplicationRefused) {
		t.Fatalf("expected atomic ErrApplicationRefused when force-if-includes lacks reflog entry, got %v", err)
	}

	// Record reflog entries on `refs/remotes/origin/main` (ts=100) and `refs/heads/main` visiting `cRem` (ts=200), then `cLoc` (ts=300)!
	_, _ = reflog.Update(ctx, loc.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    reference.MustNewName("refs/remotes/origin/main"),
			Old:     reference.ExpectID(cRem),
			New:     reference.SetDirect(cRem),
			NoDeref: true,
			Log:     opt.Of(reflog.Input{Committer: object.Identity{Name: "F", Email: "f@e", When: object.RecordedTime{Seconds: 100}}, Message: "fetch"}),
		}},
	})
	_, _ = reflog.Update(ctx, loc.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    reference.MustNewName("refs/heads/main"),
			Old:     reference.ExpectID(cLoc),
			New:     reference.SetDirect(cRem),
			NoDeref: true,
			Log:     opt.Of(reflog.Input{Committer: object.Identity{Name: "P", Email: "p@e", When: object.RecordedTime{Seconds: 200}}, Message: "checkout"}),
		}},
	})
	_, _ = reflog.Update(ctx, loc.refs, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    reference.MustNewName("refs/heads/main"),
			Old:     reference.ExpectID(cRem),
			New:     reference.SetDirect(cLoc),
			NoDeref: true,
			Log:     opt.Of(reflog.Input{Committer: object.Identity{Name: "P", Email: "p@e", When: object.RecordedTime{Seconds: 300}}, Message: "reset"}),
		}},
	})

	pRes, err := remote.ExecutePush(ctx, leaseOpts)
	if err != nil {
		t.Fatalf("ExecutePush(lease + force-if-includes + follow-tags + negotiate): %v", err)
	}
	if gotSrvMain, err := srv.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); err != nil || gotSrvMain.TargetID() != cLoc {
		t.Fatalf("server refs/heads/main = (%v, %v), want %s", gotSrvMain, err, cLoc)
	}
	// Annotated tag `v1.0` followed, lightweight tag `lw-tag` NOT followed (`REQ-remote-push-follow-tags`)!
	if gotTag, err := srv.refs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0")); err != nil || gotTag.TargetID() != annTag {
		t.Fatalf("server refs/tags/v1.0 = (%v, %v), want %s", gotTag, err, annTag)
	}
	if _, err := srv.refs.Lookup(ctx, reference.MustNewName("refs/tags/lw-tag")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("lightweight tag lw-tag should not be pushed by FollowTags, got %v", err)
	}
	// Post-push tracking ref `refs/remotes/origin/main` updated via shorthand `remotes/origin/*` fetch spec + reflog `"update by push"`!
	if gotTrack, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); err != nil || gotTrack.TargetID() != cLoc {
		t.Fatalf("local tracking refs/remotes/origin/main = (%v, %v), want %s", gotTrack, err, cLoc)
	}
	if len(pRes.TrackingOutcomes) == 0 || !pRes.TrackingOutcomes[0].HistoryRecorded {
		t.Fatalf("expected TrackingOutcomes with HistoryRecorded=true, got %+v", pRes.TrackingOutcomes)
	}
	hist, _ := loc.refs.History(ctx, reference.MustNewName("refs/remotes/origin/main"))
	if len(hist) == 0 || hist[0].Message != "update by push" {
		t.Fatalf("expected post-push reflog 'update by push', got %+v", hist)
	}

	// 4. Unchanged ref (`remRef == cLoc`) with `ForceIfIncludes: true` and empty reflog classifies as `ChangeUnchanged` (never false refusal!),
	// shorthand `LeaseSpec{Ref: "main"}` matches `refs/heads/main`, and `ExecutePushAll` pushes to all effective `PushURLs` (`REQ-remote-urls`)!
	noopLoc := newTestRepo(object.SHA1)
	_ = noopLoc.objs.putBlob(ctx, "base\n")
	_ = noopLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	_ = noopLoc.objs.putCommit(ctx, t1, nil, 1700010000, "c1\n")
	_ = noopLoc.objs.putBlob(ctx, "local-new\n")
	_ = noopLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bLoc})
	_ = noopLoc.objs.putCommit(ctx, tLoc, []object.ID{c1}, 1700010200, "cLoc\n")
	noopLoc.refs.putDirect("refs/heads/main", cLoc)
	noopLoc.refs.putSymbolic("HEAD", "refs/heads/main")
	noopLoc.refs.putDirect("refs/remotes/origin/main", cLoc)

	noopOpts := remote.DefaultPushOptions()
	noopOpts.Format = object.SHA1
	noopOpts.Remote = rem
	noopOpts.Dial = dialOpts
	noopOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)}
	noopOpts.Leases = []remote.LeaseSpec{{Kind: remote.LeaseFromTracking}}
	noopOpts.ForceIfIncludes = true
	noopOpts.Objects = noopLoc.objs
	noopOpts.LocalReferences = noopLoc.refs
	noopPlan, err := remote.PlanPush(ctx, noopOpts)
	if err != nil || len(noopPlan.Candidates) != 1 || noopPlan.Candidates[0].Kind != remote.ChangeUnchanged {
		t.Fatalf("unchanged push with ForceIfIncludes = (%+v, %v), want ChangeUnchanged", noopPlan.Candidates, err)
	}

	// Shorthand LeaseSpec{Ref: "main"} mismatch against `cLoc` is caught as `ChangeRefused ("stale info")`!
	shortLeaseOpts := noopOpts
	shortLeaseOpts.Leases = []remote.LeaseSpec{{Ref: reference.MustNewName("main"), Kind: remote.LeaseExpectID, ExpectedID: c1}}
	shortLeasePlan, err := remote.PlanPush(ctx, shortLeaseOpts)
	if err != nil || len(shortLeasePlan.Candidates) != 1 || shortLeasePlan.Candidates[0].Kind != remote.ChangeRefused {
		t.Fatalf("shorthand LeaseSpec{Ref: main} did not match refs/heads/main: (%+v, %v)", shortLeasePlan.Candidates, err)
	}

	// Multi-URL `ExecutePushAll` pushes independently to each configured `PushURLs` destination!
	srvMirror2 := newTestRepo(object.SHA1)
	url2, dial2 := newInMemUploadAndReceivePeer(t, srvMirror2, transport.ProtocolV0)
	// Combine both servers under distinct schemes (`mem1://` and `mem2://`) in one CarrierSet!
	inMem1 := transport.DefaultInMemoryDialerOptions()
	inMem1.Format = object.SHA1
	inMem1.ReceivePack = transport.ReceivePackOptions{Format: object.SHA1, Objects: srv.objs, Persister: srv.objs, References: srv.refs, Updater: srv.refs, IDPolicy: transport.IDPolicyWithinView, ProofPolicy: transport.ProofPolicyExact, MembershipBounds: transport.DefaultMembershipBounds(), Features: transport.DefaultReceivePackFeatures(), Limits: transport.DefaultReceivePackLimits(), TargetKindRule: transport.DefaultTargetKindRule}
	inMem2 := inMem1
	inMem2.ReceivePack.Objects = srvMirror2.objs
	inMem2.ReceivePack.Persister = srvMirror2.objs
	inMem2.ReceivePack.References = srvMirror2.refs
	inMem2.ReceivePack.Updater = srvMirror2.refs
	_, _ = url2, dial2

	multiDial := transport.DefaultDialOptions()
	multiDial.Format = object.SHA1
	multiDial.Carriers = transport.NewCarrierSet(
		transport.CarrierEntry{Name: "http", Carrier: transport.NewInMemoryCarrier(inMem1)},
		transport.CarrierEntry{Name: "https", Carrier: transport.NewInMemoryCarrier(inMem2)},
	)
	multiRem := remote.Default()
	multiRem.Name = "multi"
	multiRem.PushURLs = []string{"http://host/r1.git", "https://host/r2.git"}
	multiOpts := remote.DefaultPushOptions()
	multiOpts.Format = object.SHA1
	multiOpts.Remote = multiRem
	multiOpts.Dial = multiDial
	multiOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)}
	multiOpts.Objects = noopLoc.objs
	multiOpts.LocalReferences = noopLoc.refs
	allRes, err := remote.ExecutePushAll(ctx, multiOpts)
	if err != nil || len(allRes) != 2 {
		t.Fatalf("ExecutePushAll = (len=%d, err=%v), want 2 destination results", len(allRes), err)
	}
	if got2, lErr := srvMirror2.refs.Lookup(ctx, reference.MustNewName("refs/heads/main")); lErr != nil || got2.TargetID() != cLoc {
		t.Fatalf("second PushURL destination was not updated: (%v, %v)", got2, lErr)
	}

	// Empty subsequent PushURL in ExecutePushAll fails preflight BEFORE contacting earlier destinations!
	badMultiOpts := multiOpts
	badMultiOpts.Remote.PushURLs = []string{"https://unreachable.invalid/r1.git", ""}
	if gotNil, badMultiErr := remote.ExecutePushAll(ctx, badMultiOpts); !errors.Is(badMultiErr, refspec.ErrInvalidRemotePlan) || len(gotNil) != 0 {
		t.Fatalf("expected (nil, ErrInvalidRemotePlan) on empty second PushURL before dialing, got (%+v, %v)", gotNil, badMultiErr)
	}

	// Expression/OID push (`<oid>:refs/heads/main`) with `ForceIfIncludes: true` MUST STILL enforce local reflog inclusion!
	srv.refs.putDirect("refs/heads/main", cRem)
	exprLoc := newTestRepo(object.SHA1)
	_ = exprLoc.objs.putBlob(ctx, "base\n")
	_ = exprLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	_ = exprLoc.objs.putCommit(ctx, t1, nil, 1700010000, "c1\n")
	_ = exprLoc.objs.putBlob(ctx, "remote-diverged\n")
	_ = exprLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bRem})
	_ = exprLoc.objs.putCommit(ctx, tRem, []object.ID{c1}, 1700010100, "cRem\n")
	_ = exprLoc.objs.putBlob(ctx, "local-new\n")
	_ = exprLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bLoc})
	_ = exprLoc.objs.putCommit(ctx, tLoc, []object.ID{c1}, 1700010200, "cLoc\n")
	exprLoc.refs.putDirect("refs/heads/main", cLoc)
	exprLoc.refs.putDirect("refs/remotes/origin/main", cRem)

	exprOpts := remote.DefaultPushOptions()
	exprOpts.Format = object.SHA1
	exprOpts.Remote = rem
	exprOpts.Dial = dialOpts
	exprOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, cLoc.String()+":refs/heads/main", refspec.ModePush, object.SHA1)}
	exprOpts.Leases = []remote.LeaseSpec{{Kind: remote.LeaseFromTracking}}
	exprOpts.ForceIfIncludes = true
	exprOpts.Objects = exprLoc.objs
	exprOpts.LocalReferences = exprLoc.refs
	exprPlan, err := remote.PlanPush(ctx, exprOpts)
	if err != nil || len(exprPlan.Candidates) != 1 || exprPlan.Candidates[0].Kind != remote.ChangeRefused {
		t.Fatalf("OID push with ForceIfIncludes and empty reflog bypassed ForceIfIncludes: (%+v, %v)", exprPlan.Candidates, err)
	}

	// Helper `export` push via porcelain/remote: ordinary push leaves ExpectKind omitted so export succeeds without `cas`,
	// while explicit `LeaseExpectAbsent` on `? refs/heads/main` (unknown remote tip) is rejected as stale!
	helperLoc := newTestRepo(object.SHA1)
	hb := helperLoc.objs.putBlob(ctx, "helper-push\n")
	ht := helperLoc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "h.txt", id: hb})
	hc := helperLoc.objs.putCommit(ctx, ht, nil, 1700020000, "helper\n")
	helperLoc.refs.putDirect("refs/heads/main", hc)

	cHelp := remotehelper.DefaultCarrierOptions()
	cHelp.RemoteName = "origin"
	cHelp.Format = object.SHA1
	cHelp.Objects = helperLoc.objs
	cHelp.LocalReferences = helperLoc.refs
	cHelp.Updater = helperLoc.refs
	cHelp.Authorizer = transport.ProgramAuthorizerFunc(func(context.Context, transport.ProcessRequest) (bool, error) { return true, nil })
	var sawExportForceOpt bool
	cHelp.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startHelperScriptedProcess(t, func(br *bufio.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/main\n\n")
				case line == "option force true\n":
					sawExportForceOpt = true
					_, _ = io.WriteString(w, "ok\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case line == "export\n":
					for {
						sl, _ := br.ReadString('\n')
						if sl == "done\n" || sl == "" {
							break
						}
					}
					_, _ = io.WriteString(w, "ok refs/heads/main\n\n")
				}
			}
		}), nil
	})
	hDial := transport.DefaultDialOptions()
	hDial.Format = object.SHA1
	hDial.SchemePolicy = transport.AllowSchemes("testgit")
	hDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: remotehelper.NewCarrier(cHelp)})

	staleLeaseOpts := remote.DefaultPushOptions()
	staleLeaseOpts.Format = object.SHA1
	staleLeaseOpts.RemoteURL = "testgit::/tmp/remote"
	staleLeaseOpts.Dial = hDial
	staleLeaseOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)}
	staleLeaseOpts.Leases = []remote.LeaseSpec{{Kind: remote.LeaseExpectAbsent, Ref: reference.MustNewName("refs/heads/main")}}
	staleLeaseOpts.Objects = helperLoc.objs
	staleLeaseOpts.LocalReferences = helperLoc.refs
	stalePlan, err := remote.PlanPush(ctx, staleLeaseOpts)
	if err != nil || len(stalePlan.Candidates) != 1 || stalePlan.Candidates[0].Kind != remote.ChangeRefused {
		t.Fatalf("expected stale LeaseExpectAbsent on ? unknown remote ref to refuse candidate, got (%+v, %v)", stalePlan.Candidates, err)
	}

	ordHelperOpts := staleLeaseOpts
	ordHelperOpts.Leases = nil
	ordHelperOpts.Updater = helperLoc.refs
	hPushRes, err := remote.ExecutePush(ctx, ordHelperOpts)
	if err != nil {
		t.Fatalf("ExecutePush over export helper: %v", err)
	}
	if sawExportForceOpt {
		t.Fatal("unforced ExecutePush over export helper must NOT send 'option force true'")
	}
	if len(hPushRes.Transfer.Commands) != 1 || hPushRes.Transfer.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("unexpected helper ExecutePush result: %+v", hPushRes.Transfer)
	}

	forcedHelperOpts := ordHelperOpts
	forcedHelperOpts.Force = true
	if _, err := remote.ExecutePush(ctx, forcedHelperOpts); err != nil {
		t.Fatalf("forced ExecutePush over export helper: %v", err)
	}
	if !sawExportForceOpt {
		t.Fatal("forced ExecutePush over export helper expected 'option force true'")
	}

	fiiHelperOpts := ordHelperOpts
	fiiHelperOpts.ForceIfIncludes = true
	var sawFII bool
	cFII := cHelp
	cFII.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startHelperScriptedProcess(t, func(br *bufio.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/main\n\n")
				case line == "option force-if-includes true\n":
					sawFII = true
					_, _ = io.WriteString(w, "ok\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case line == "export\n":
					for {
						sl, _ := br.ReadString('\n')
						if sl == "done\n" || sl == "" {
							break
						}
					}
					_, _ = io.WriteString(w, "ok refs/heads/main\n\n")
				}
			}
		}), nil
	})
	fiiHelperOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: remotehelper.NewCarrier(cFII)})
	if _, err := remote.ExecutePush(ctx, fiiHelperOpts); err != nil || !sawFII {
		t.Fatalf("ForceIfIncludes ExecutePush over helper = %v, sawFII=%v", err, sawFII)
	}

	// Explicit `+` refspec (`opts.Force == false`) on `ChangeNew` over export helper sends `option force true`!
	var sawPlusNewForceOpt bool
	cPlusNew := cHelp
	cPlusNew.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startHelperScriptedProcess(t, func(br *bufio.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "\n")
				case line == "option force true\n":
					sawPlusNewForceOpt = true
					_, _ = io.WriteString(w, "ok\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case line == "export\n":
					for {
						sl, _ := br.ReadString('\n')
						if sl == "done\n" || sl == "" {
							break
						}
					}
					_, _ = io.WriteString(w, "ok refs/heads/main\n\n")
				}
			}
		}), nil
	})
	plusNewOpts := ordHelperOpts
	plusNewOpts.Force = false
	plusNewOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)}
	plusNewOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: remotehelper.NewCarrier(cPlusNew)})
	if _, err := remote.ExecutePush(ctx, plusNewOpts); err != nil || !sawPlusNewForceOpt {
		t.Fatalf("+refspec ChangeNew ExecutePush over export helper = %v, sawPlusNewForceOpt=%v", err, sawPlusNewForceOpt)
	}

	// Fast-forward candidate (`ChangeFastForward`) over push-mode helper preserves `+` on `+refspec` and satisfied lease,
	// while omitting `+` when neither `Force`, `+refspec`, nor a lease authorizes force!
	hc2 := helperLoc.objs.putCommit(ctx, ht, []object.ID{hc}, 1700020100, "helper-ff\n")
	helperLoc.refs.putDirect("refs/heads/main", hc2)
	runPushHelperLine := func(specStr string, leases []remote.LeaseSpec) string {
		var gotPushLine string
		cPushFF := cHelp
		cPushFF.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(func(_ context.Context, _ remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
			return stubPushQuarantineSession{}, nil
		})
		cPushFF.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
			return startHelperScriptedProcess(t, func(br *bufio.Reader, w io.Writer) int {
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil || line == "\n" {
						return 0
					}
					switch {
					case line == "capabilities\n":
						_, _ = io.WriteString(w, "push\noption\n\n")
					case line == "list for-push\n":
						_, _ = io.WriteString(w, hc.String()+" refs/heads/main\n\n")
					case strings.HasPrefix(line, "option "):
						_, _ = io.WriteString(w, "ok\n")
					case strings.HasPrefix(line, "push "):
						gotPushLine = strings.TrimSuffix(line, "\n")
						_, _ = br.ReadString('\n')
						_, _ = io.WriteString(w, "ok refs/heads/main\n\n")
					}
				}
			}), nil
		})
		ffOpts := ordHelperOpts
		ffOpts.Force = false
		ffOpts.Leases = leases
		ffOpts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, specStr, refspec.ModePush, object.SHA1)}
		ffOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: remotehelper.NewCarrier(cPushFF)})
		if _, pErr := remote.ExecutePush(ctx, ffOpts); pErr != nil {
			t.Fatalf("ExecutePush(%q, leases=%d) over push helper: %v", specStr, len(leases), pErr)
		}
		return gotPushLine
	}
	if got, want := runPushHelperLine("refs/heads/main:refs/heads/main", nil), "push "+hc2.String()+":refs/heads/main"; got != want {
		t.Fatalf("unforced ChangeFastForward push line = %q, want %q", got, want)
	}
	if got, want := runPushHelperLine("+refs/heads/main:refs/heads/main", nil), "push +"+hc2.String()+":refs/heads/main"; got != want {
		t.Fatalf("+refspec ChangeFastForward push line = %q, want %q", got, want)
	}
	satisfiedLease := []remote.LeaseSpec{{Kind: remote.LeaseExpectID, Ref: reference.MustNewName("refs/heads/main"), ExpectedID: hc}}
	if got, want := runPushHelperLine("refs/heads/main:refs/heads/main", satisfiedLease), "push +"+hc2.String()+":refs/heads/main"; got != want {
		t.Fatalf("leased ChangeFastForward push line = %q, want %q", got, want)
	}
}

type stubPushQuarantineSession struct{}

func (stubPushQuarantineSession) WorkingDir() string                { return "/repo" }
func (stubPushQuarantineSession) PrivateGitDir() string             { return "/repo/.git/priv" }
func (stubPushQuarantineSession) Environment(env []string) []string { return env }
func (stubPushQuarantineSession) Discard() error                    { return nil }
func (stubPushQuarantineSession) InspectReceipt(context.Context, remotehelper.VerificationBounds) (remotehelper.DirectoryQuarantineReceipt, error) {
	return remotehelper.DirectoryQuarantineReceipt{}, nil
}
func (stubPushQuarantineSession) ApplyConfigChanges(context.Context) ([]remotehelper.HelperConfigChange, error) {
	return nil, nil
}

type listCountingPeer struct {
	transport.Peer
	listCalls int
	pushCalls int
}

func (p *listCountingPeer) ListRefs(ctx context.Context, opts transport.ListRefsOptions) (transport.ListResult, error) {
	p.listCalls++
	return p.Peer.ListRefs(ctx, opts)
}

func (p *listCountingPeer) Push(ctx context.Context, opts transport.PushOptions) (transport.PushResult, error) {
	p.pushCalls++
	return p.Peer.Push(ctx, opts)
}

func TestApplyPushPlanSingleSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	loc := newTestRepo(object.SHA1)
	b1 := loc.objs.putBlob(ctx, "apply-plan\n")
	t1 := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	c1 := loc.objs.putCommit(ctx, t1, nil, 1700000100, "init\n")
	loc.refs.putDirect("refs/heads/main", c1)

	srv := newTestRepo(object.SHA1)
	rawURL, dOpts := newInMemUploadAndReceivePeer(t, srv, transport.ProtocolV2)
	basePeer, err := transport.Dial(ctx, rawURL, dOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = basePeer.Close() }()

	cp := &listCountingPeer{Peer: basePeer}
	opts := remote.DefaultPushOptions()
	opts.Format = object.SHA1
	opts.Peer = cp
	opts.Remote = remote.Default()
	opts.Remote.Name = "origin"
	opts.Remote.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)}
	opts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush, object.SHA1)}
	opts.Objects = loc.objs
	opts.LocalReferences = loc.refs
	opts.Updater = loc.refs

	plan, err := remote.PlanPush(ctx, opts)
	if err != nil {
		t.Fatalf("PlanPush: %v", err)
	}
	res, err := remote.ApplyPushPlan(ctx, plan, opts)
	if err != nil {
		t.Fatalf("ApplyPushPlan: %v", err)
	}
	if cp.listCalls != 1 || cp.pushCalls != 1 {
		t.Fatalf("listCalls=%d pushCalls=%d, want 1 and 1", cp.listCalls, cp.pushCalls)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].State != remote.CandidateApplied {
		t.Fatalf("unexpected ApplyPushPlan outcomes: %+v", res.Outcomes)
	}
	if trVal, lErr := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); lErr != nil || trVal.TargetID() != c1 {
		t.Fatalf("expected tracking ref updated by ApplyPushPlan, got (%v, %v)", trVal, lErr)
	}

	// Verify typed `DeleteRefs []reference.Name` and custom `HeadRef` resolution under `PushDefaultCurrent`.
	loc.refs.putDirect("refs/heads/wt-feature", c1)
	loc.refs.putSymbolic("worktrees/wt1/HEAD", "refs/heads/wt-feature")
	headOpts := remote.DefaultPushOptions()
	headOpts.Format = object.SHA1
	headOpts.Peer = basePeer
	headOpts.Remote = opts.Remote
	headOpts.PushDefault = settings.PushDefaultCurrent
	headOpts.HeadRef = reference.MustNewName("worktrees/wt1/HEAD")
	headOpts.Objects = loc.objs
	headOpts.LocalReferences = loc.refs
	headOpts.Updater = loc.refs
	if _, err := remote.ExecutePush(ctx, headOpts); err != nil {
		t.Fatalf("ExecutePush(custom HeadRef): %v", err)
	}
	if remVal, lErr := srv.refs.Lookup(ctx, reference.MustNewName("refs/heads/wt-feature")); lErr != nil || remVal.TargetID() != c1 {
		t.Fatalf("expected remote refs/heads/wt-feature = %s, got (%v, %v)", c1, remVal, lErr)
	}

	delOpts := remote.DefaultPushOptions()
	delOpts.Format = object.SHA1
	delOpts.Peer = basePeer
	delOpts.Remote = opts.Remote
	delOpts.DeleteRefs = []reference.Name{reference.MustNewName("refs/heads/wt-feature")}
	delOpts.Objects = loc.objs
	delOpts.LocalReferences = loc.refs
	delOpts.Updater = loc.refs
	if _, err := remote.ExecutePush(ctx, delOpts); err != nil {
		t.Fatalf("ExecutePush(DeleteRefs): %v", err)
	}
	if _, lErr := srv.refs.Lookup(ctx, reference.MustNewName("refs/heads/wt-feature")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("expected remote refs/heads/wt-feature deleted, got %v", lErr)
	}
	delOpts.DeleteRefs = []reference.Name{{}}
	if _, err := remote.PlanPush(ctx, delOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("expected ErrInvalidRemotePlan on zero DeleteRefs entry, got %v", err)
	}
}

func TestPushCustomHeadRefAliasesByNameHEADForForceIfIncludesAndAbsentHead(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-push-includes",
		"REQ-remote-push-selections",
	)

	ctx := context.Background()
	srv := newTestRepo(object.SHA1)
	loc := newTestRepo(object.SHA1)

	bBase := loc.objs.putBlob(ctx, "base\n")
	tBase := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bBase})
	cBase := loc.objs.putCommit(ctx, tBase, nil, 1700000100, "base\n")

	bRem := loc.objs.putBlob(ctx, "remote-tip\n")
	tRem := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bRem})
	cRem := loc.objs.putCommit(ctx, tRem, []object.ID{cBase}, 1700000200, "remote\n")

	bRebased := loc.objs.putBlob(ctx, "rebased-feature\n")
	tRebased := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bRebased})
	cRebased := loc.objs.putCommit(ctx, tRebased, []object.ID{cBase}, 1700000300, "rebased\n")

	bOtherRem := loc.objs.putBlob(ctx, "unseen-remote\n")
	tOtherRem := loc.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: bOtherRem})
	cOtherRem := loc.objs.putCommit(ctx, tOtherRem, []object.ID{cBase}, 1700000400, "unseen\n")

	_ = loc.objs.Each(ctx, func(id object.ID) error {
		o, _ := loc.objs.Object(ctx, id)
		return srv.objs.Persist(ctx, o)
	})
	srv.refs.putDirect("refs/heads/feature", cRem)

	ident := object.Identity{
		Name:  "Pusher",
		Email: "pusher@example.com",
		When:  object.RecordedTime{Seconds: 1700000500},
	}

	// Root `"HEAD"` points to `refs/heads/main` (whose reflog does NOT include cRem, but DOES include cOtherRem).
	// Custom `HeadRef` (`worktrees/wt1/HEAD`) points to `refs/heads/feature` (whose reflog DOES include cRem, NOT cOtherRem).
	loc.refs.putDirect("refs/heads/main", cBase)
	loc.refs.putSymbolic("HEAD", "refs/heads/main")
	_, _ = loc.refs.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cOtherRem),
				Log:  opt.Of(reflog.Input{Committer: ident, Message: "main saw cOtherRem"}),
			},
			{
				Name: reference.MustNewName("refs/heads/main"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cBase),
				Log:  opt.Of(reflog.Input{Committer: ident, Message: "main reset"}),
			},
			{
				Name: reference.MustNewName("refs/heads/feature"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cRem),
				Log:  opt.Of(reflog.Input{Committer: ident, Message: "feature saw cRem"}),
			},
			{
				Name: reference.MustNewName("refs/heads/feature"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cRebased),
				Log:  opt.Of(reflog.Input{Committer: ident, Message: "feature rebased"}),
			},
		},
	})
	loc.refs.putDirect("refs/remotes/origin/feature", cRem)
	loc.refs.putSymbolic("worktrees/wt1/HEAD", "refs/heads/feature")

	peer, err := transport.Local(transport.LocalPeerOptions{
		Format:        object.SHA1,
		Objects:       srv.objs,
		Persister:     srv.objs,
		References:    srv.refs,
		AllReferences: srv.refs,
		Updater:       srv.refs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()

	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)}

	opts := remote.DefaultPushOptions()
	opts.Format = object.SHA1
	opts.Peer = peer
	opts.Remote = rem
	opts.HeadRef = reference.MustNewName("worktrees/wt1/HEAD")
	opts.ExplicitSpecs = []refspec.Spec{mustParseSpec(t, "+HEAD:refs/heads/feature", refspec.ModePush, object.SHA1)}
	opts.Leases = []remote.LeaseSpec{{Kind: remote.LeaseFromTracking}}
	opts.ForceIfIncludes = true
	opts.Objects = loc.objs
	opts.LocalReferences = loc.refs
	opts.Updater = loc.refs
	opts.Reflogs = loc.refs

	// 1. Pushing `HEAD:refs/heads/feature` resolves `SourceName == "refs/heads/feature"` (NOT `"refs/heads/main"`)
	//    and satisfies `ForceIfIncludes` via `refs/heads/feature`'s reflog!
	plan, err := remote.PlanPush(ctx, opts)
	if err != nil {
		t.Fatalf("PlanPush(custom HeadRef + ForceIfIncludes): %v", err)
	}
	if len(plan.Candidates) != 1 || plan.Candidates[0].SourceName != "refs/heads/feature" || plan.Candidates[0].Kind != remote.ChangeForced {
		t.Fatalf("expected ChangeForced with SourceName=refs/heads/feature, got %+v", plan.Candidates)
	}

	// 2. When remote moves to cOtherRem (present in main's reflog, absent from feature's reflog),
	//    `ForceIfIncludes` MUST refuse rather than consulting root HEAD's `refs/heads/main` reflog!
	srv.refs.putDirect("refs/heads/feature", cOtherRem)
	loc.refs.putDirect("refs/remotes/origin/feature", cOtherRem)
	planRefused, err := remote.PlanPush(ctx, opts)
	if err != nil {
		t.Fatalf("PlanPush(unseen remote commit): %v", err)
	}
	if len(planRefused.Candidates) != 1 || planRefused.Candidates[0].Kind != remote.ChangeRefused {
		t.Fatalf("expected ForceIfIncludes refusal against feature reflog, got %+v", planRefused.Candidates)
	}

	// 3. When custom `HeadRef` is absent from the store, `byName["HEAD"]` is deleted so `"HEAD"` does not resolve to root `"HEAD"`!
	absentOpts := opts
	absentOpts.HeadRef = reference.MustNewName("worktrees/absent/HEAD")
	if _, err := remote.PlanPush(ctx, absentOpts); err == nil {
		t.Fatal("expected PlanPush(HEAD:refs/heads/feature) with absent custom HeadRef to fail rather than reading root HEAD")
	}
}
