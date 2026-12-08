package git_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type appendOnlyCopyObjects struct {
	inner *objmem.Store
}

func (a appendOnlyCopyObjects) Format() object.Format {
	return a.inner.Format()
}

func (a appendOnlyCopyObjects) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return a.inner.Object(ctx, id)
}

func (a appendOnlyCopyObjects) Persist(ctx context.Context, objs ...object.Object) error {
	return a.inner.Persist(ctx, objs...)
}

func TestCopyAppendOnlyObjectDestinationAndStaging(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-root-facade",
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()
	root := t.TempDir()

	originA := filepath.Join(root, "origin-a.git")
	wantTip := seedBareRootRepo(t, originA)

	// 1. Replicate into an append-only destination implementing neither Scanner nor Deleter.
	rawDstObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatalf("objmem.New: %v", err)
	}
	dstObjs := appendOnlyCopyObjects{inner: rawDstObjs}
	dstRefs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	res, err := git.Copy(ctx, remote.FromURL("file://"+originA), remote.ToStores(dstObjs, dstRefs), git.DefaultCopyOptions())
	if err != nil {
		t.Fatalf("git.Copy into append-only destination: %v", err)
	}
	if res.ObjectsCopied == 0 {
		t.Fatalf("expected ObjectsCopied > 0, got %+v", res)
	}
	gotTip, err := dstRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotTip.TargetID() != wantTip {
		t.Fatalf("dstRefs refs/heads/main = (%+v, %v), want %s", gotTip, err, wantTip)
	}

	// 2. Peer -> Peer relay using an append-only StagingObjects store.
	originB := filepath.Join(root, "origin-b.git")
	initB := git.DefaultInitOptions()
	initB.Bare = true
	repoB, err := git.Init(ctx, originB, initB)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(repoB)
	httpSrvB := startSmartHTTPRepoServer(t, originB)

	stagingObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatalf("objmem.New: %v", err)
	}
	cpOpts := git.DefaultCopyOptions()
	cpOpts.StagingObjects = appendOnlyCopyObjects{inner: stagingObjs}
	if _, err := git.Copy(ctx, remote.FromURL("file://"+originA), remote.ToURL(httpSrvB.URL), cpOpts); err != nil {
		t.Fatalf("git.Copy relay with append-only StagingObjects: %v", err)
	}
}

func TestCopySymmetricStoreURLRelayAndCrossFormatTranslation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-root-facade",
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	ctx := context.Background()
	root := t.TempDir()

	originA := filepath.Join(root, "origin-a.git")
	wantTip := seedBareRootRepo(t, originA)

	originB := filepath.Join(root, "origin-b.git")
	initB := git.DefaultInitOptions()
	initB.Bare = true
	repoB, err := git.Init(ctx, originB, initB)
	if err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(repoB)
	httpSrvB := startSmartHTTPRepoServer(t, originB)

	// 1. `file://` URL -> smart-HTTP URL stateless relay via `git.Copy` using unmodified `DefaultCopyOptions()`!
	cpOpts := git.DefaultCopyOptions()

	if _, err := git.Copy(ctx, remote.FromURL("file://"+originA), remote.ToURL(httpSrvB.URL), cpOpts); err != nil {
		t.Fatalf("git.Copy(file:// -> http://): %v", err)
	}

	// 2. smart-HTTP URL -> In-Memory SHA-1 Store (`git.Copy`), then SHA-1 Store -> SHA-256 Store (`Translated == true`)!
	sha1Objs, storeErr2 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("objmem.New: %v", storeErr2)
	}
	sha1Refs, storeErr3 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	if _, err := git.Copy(ctx, remote.FromURL(httpSrvB.URL), remote.ToStores(sha1Objs, sha1Refs), cpOpts); err != nil {
		t.Fatalf("git.Copy(http:// -> Store): %v", err)
	}
	gotSHA1, err := sha1Refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotSHA1.TargetID() != wantTip {
		t.Fatalf("sha1Refs refs/heads/main = (%+v, %v), want %s", gotSHA1, err, wantTip)
	}

	sha256Objs, storeErr4 := objmem.New(object.SHA256, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	sha256Refs, storeErr5 := refmem.New(object.SHA256, refmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("refmem.New: %v", storeErr5)
	}
	tbl, err := translate.NewMemoryTable(object.SHA256, "root-copy-map")
	if err != nil {
		t.Fatal(err)
	}
	cpTransOpts := cpOpts
	cpTransOpts.MappingTable = tbl
	transRes, err := git.Copy(ctx, remote.FromStores(sha1Objs, sha1Refs), remote.ToStores(sha256Objs, sha256Refs), cpTransOpts)
	if err != nil {
		t.Fatalf("git.Copy(SHA1 -> SHA256): %v", err)
	}
	if !transRes.Translated || transRes.SourceFormat != object.SHA1 || transRes.DestFormat != object.SHA256 {
		t.Fatalf("unexpected translation result: %+v", transRes)
	}
	gotSHA256, err := sha256Refs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || gotSHA256.TargetID().Format() != object.SHA256 {
		t.Fatalf("sha256Refs refs/heads/main = (%+v, %v)", gotSHA256, err)
	}

	// 3. Custom HeadRef (`WithHeadRef`) on CopySource and CopyDestination copies non-"HEAD" worktree head reference!
	_ = reference.Apply(ctx, sha1Refs, reference.Update{
		Name:    reference.MustNewName("worktrees/src/HEAD"),
		Old:     reference.ExpectAny(),
		New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
		NoDeref: true,
	})
	wtCopyObjs, storeErr6 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("objmem.New: %v", storeErr6)
	}
	wtCopyRefs, storeErr7 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr7 != nil {
		t.Fatalf("refmem.New: %v", storeErr7)
	}
	wtHeadDst := reference.MustNewName("worktrees/dst/HEAD")
	wtCopyRes, err := git.Copy(
		ctx,
		remote.FromStores(sha1Objs, sha1Refs).WithHeadRef(reference.MustNewName("worktrees/src/HEAD")),
		remote.ToStores(wtCopyObjs, wtCopyRefs).WithHeadRef(wtHeadDst),
		git.DefaultCopyOptions(),
	)
	if err != nil {
		t.Fatalf("git.Copy(custom HeadRef): %v", err)
	}
	if wtCopyRes.SymbolicHead.String() != "refs/heads/main" {
		t.Fatalf("SymbolicHead = %q, want refs/heads/main", wtCopyRes.SymbolicHead)
	}
	gotWTHead, err := wtCopyRefs.Lookup(ctx, wtHeadDst)
	if err != nil || gotWTHead.Target().String() != "refs/heads/main" {
		t.Fatalf("worktrees/dst/HEAD = (%+v, %v), want symbolic refs/heads/main", gotWTHead, err)
	}
}

func TestCopyRapidStoreToStoreAndCrossFormatEquivalence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-root-facade",
		"REQ-porcelain-copy-endpoints",
		"REQ-porcelain-copy-semantics",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		srcObjs, storeErr8 := objmem.New(object.SHA1, objmem.DefaultOptions())
		if storeErr8 != nil {
			rt.Fatalf("objmem.New: %v", storeErr8)
		}
		srcRefs, storeErr9 := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr9 != nil {
			rt.Fatalf("refmem.New: %v", storeErr9)
		}
		actor := object.Identity{
			Name:  "Rapid",
			Email: "rapid@example.com",
			When:  object.RecordedTime{Seconds: 1700000000},
		}

		numBranches := rapid.IntRange(1, 3).Draw(rt, "numBranches")
		for i := range numBranches {
			blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(fmt.Sprintf("blob-%d\n", i)))
			if err != nil {
				rt.Fatal(err)
			}
			_ = srcObjs.Persist(ctx, blob)
			ent, _ := object.NewEntry("file.txt", object.ModeRegular, blob)
			tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
			_ = srcObjs.Persist(ctx, tr)
			cm, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
				Tree:      tr,
				Author:    actor,
				Committer: actor,
				Message:   object.NewStringContent(fmt.Sprintf("commit-%d\n", i)),
			})
			_ = srcObjs.Persist(ctx, cm)
			_ = reference.Apply(ctx, srcRefs, reference.Update{
				Name: reference.MustNewName(fmt.Sprintf("refs/heads/b%d", i)),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(cm.ID()),
			})
		}

		targetFmt := object.SHA1
		if rapid.Bool().Draw(rt, "crossFormat") {
			targetFmt = object.SHA256
		}
		dstObjs, storeErr10 := objmem.New(targetFmt, objmem.DefaultOptions())
		if storeErr10 != nil {
			rt.Fatalf("objmem.New: %v", storeErr10)
		}
		dstRefs, storeErr11 := refmem.New(targetFmt, refmem.DefaultOptions())
		if storeErr11 != nil {
			rt.Fatalf("refmem.New: %v", storeErr11)
		}

		cpOpts := git.DefaultCopyOptions()
		if targetFmt == object.SHA256 {
			tbl, tErr := translate.NewMemoryTable(object.SHA256, "rapid-map")
			if tErr != nil {
				rt.Fatal(tErr)
			}
			cpOpts.MappingTable = tbl
		}
		res, err := git.Copy(ctx, remote.FromStores(srcObjs, srcRefs), remote.ToStores(dstObjs, dstRefs), cpOpts)
		if err != nil {
			rt.Fatalf("git.Copy: %v", err)
		}
		if res.Translated != (targetFmt == object.SHA256) {
			rt.Fatalf("Translated = %v, want %v", res.Translated, targetFmt == object.SHA256)
		}
		for i := range numBranches {
			v, lErr := dstRefs.Lookup(ctx, reference.MustNewName(fmt.Sprintf("refs/heads/b%d", i)))
			if lErr != nil || v.TargetID().Format() != targetFmt {
				rt.Fatalf("dstRefs b%d = (%+v, %v), want format %v", i, v, lErr, targetFmt)
			}
		}
	})
}

func TestCopyFacadeCredentialAndProgramRefusalUnwrap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dstObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dstRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	credCause := &credential.SourceFailedError{Source: "copy-cred", Phase: credential.PhaseGet, Reason: "denied"}
	cpCred := git.DefaultCopyOptions()
	cpCred.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "https",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, credCause
		}),
	})
	_, err = git.Copy(ctx, remote.FromURL("https://git.example/src.git"), remote.ToStores(dstObjs, dstRefs), cpCred)
	var gotCred *credential.SourceFailedError
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &gotCred) || gotCred.Source != "copy-cred" {
		t.Fatalf("git.Copy(SourceFailedError) = %v, want *credential.SourceFailedError unwrap", err)
	}

	progCause := &transport.ProgramRefusedError{Program: "ssh", Reason: "ssh disabled"}
	cpProg := git.DefaultCopyOptions()
	cpProg.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name: "ssh",
		Carrier: transport.CarrierFunc(func(context.Context, transport.ServiceRequest) (transport.Conversation, error) {
			return nil, progCause
		}),
	})
	_, err = git.Copy(ctx, remote.FromStores(dstObjs, dstRefs), remote.ToURL("ssh://git.example/dst.git"), cpProg)
	var gotProg *transport.ProgramRefusedError
	if !errors.Is(err, transport.ErrProgramRefused) || !errors.As(err, &gotProg) || gotProg.Program != "ssh" {
		t.Fatalf("git.Copy(ProgramRefusedError) = %v, want *transport.ProgramRefusedError unwrap", err)
	}
}
