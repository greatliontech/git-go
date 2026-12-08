package remotehelper_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestHelperFetchQuarantineVerifyDryRunAndShallowPromisor(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-helper-inputs",
		"REQ-transport-helper-permission",
		"REQ-transport-helper-select",
		"REQ-transport-helper-directory",
		"REQ-transport-helper-quarantine",
		"REQ-transport-helper-quarantine-view",
		"REQ-transport-helper-quarantine-settings",
		"REQ-transport-helper-quarantine-shallow",
		"REQ-transport-helper-quarantine-promisor",
		"REQ-transport-helper-list",
		"REQ-transport-helper-list-unknown",
		"REQ-transport-helper-options",
		"REQ-transport-helper-connectivity",
		"REQ-transport-helper-fetch-order",
		"REQ-transport-helper-fetch-dry",
		"REQ-transport-helper-fetch-mode",
		"REQ-transport-helper-quarantine-delivery",
		"REQ-transport-helper-receipt-verify",
		"REQ-transport-helper-receipt-closure",
		"REQ-transport-helper-fetch-guarantee",
		"REQ-transport-helper-quarantine-release",
		"REQ-transport-helper-precedence",
		"REQ-transport-helper-release",
	)

	ctx := context.Background()
	remoteObjs := newMemObjStore(object.SHA1)
	c1 := putCommitWithFile(ctx, remoteObjs, "hello.txt", "v1\n", nil, "commit 1\n")
	c2 := putCommitWithFile(ctx, remoteObjs, "hello.txt", "v2\n", []object.Commit{c1}, "commit 2\n")
	looseBlob := putBlob(ctx, remoteObjs, "extra-loose\n")

	tr1, _ := c1.Tree(ctx)
	e1, _ := tr1.Entries(ctx)
	tr2, _ := c2.Tree(ctx)
	e2, _ := tr2.Entries(ctx)

	// Build a version-1 `.idx` pack (no CRCs!) to prove v1 `.idx` lack of CRCs is retained rather than rejected (`REQ-transport-helper-receipt-verify`)!
	packBytes, idxV1Bytes, _ := buildSelfContainedPackAndIdx(ctx, object.SHA1, remoteObjs, []object.ID{
		c1.ID(), tr1.ID(), e1[0].TargetID(),
		c2.ID(), tr2.ID(), e2[0].TargetID(),
	}, true)
	looseBytes := encodeLooseObjectBytes(ctx, looseBlob)
	shallowRaw, _ := shallow.FormatFile(object.SHA1, []object.ID{c2.ID()})

	// 1. Missing directory capability (including typed-nil DirectoryQuarantineProviderFunc) fails with CapabilityMissingError naming "directory" BEFORE sending `fetch` (`REQ-transport-helper-directory`, `REQ-transport-helper-precedence`).
	noDirOpts := remotehelper.DefaultTransferFetchOptions()
	noDirOpts.Destination = "myfetch::/tmp/remote"
	noDirOpts.SchemePolicy = transport.AllowSchemes("myfetch")
	noDirOpts.RequireDirectoryMode = true
	noDirOpts.Helper.Authorizer = allowAllPrograms()
	noDirOpts.Fetch.Format = object.SHA1
	noDirOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	_, err := remotehelper.Fetch(ctx, noDirOpts)
	var capErr *transport.CapabilityMissingError
	if !errors.As(err, &capErr) || capErr.Feature != "directory" {
		t.Fatalf("expected preflight directory CapabilityMissingError, got %v", err)
	}
	typedNilDirOpts := noDirOpts
	typedNilDirOpts.Helper.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(nil)
	_, err = remotehelper.Fetch(ctx, typedNilDirOpts)
	if !errors.As(err, &capErr) || capErr.Feature != "directory" {
		t.Fatalf("expected preflight directory CapabilityMissingError on typed-nil provider, got %v", err)
	}

	// 2. Program permission refusal (`REQ-transport-helper-permission`).
	deniedOpts := noDirOpts
	deniedOpts.RequireDirectoryMode = false
	deniedOpts.Helper.Authorizer = denyAllPrograms()
	_, err = remotehelper.Fetch(ctx, deniedOpts)
	if !errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused, got %v", err)
	}

	// 3. Full `helper fetch` with `connect -> fallback`, v1 `.idx` + loose object + `.promisor` + `.keep` lock + shallow update + config change + `option no-dependents true`!
	localObjs := newMemObjStore(object.SHA1)
	qSess := &mockQuarantineSession{
		workDir:    "/repo",
		privGitDir: "/repo/.git/priv-view",
		receipt: remotehelper.DirectoryQuarantineReceipt{
			Packs: []remotehelper.QuarantinePackItem{{
				Stem:     "pack-1",
				PackPath: "pack/pack-1.pack",
				IdxPath:  "pack/pack-1.idx",
				Pack:     bytes.NewReader(packBytes),
				PackSize: int64(len(packBytes)),
				IdxBytes: idxV1Bytes,
				Promisor: true,
			}},
			Loose: []remotehelper.QuarantineLooseItem{{
				ID:   looseBlob.ID(),
				Path: "aa/loose",
				Data: bytes.NewReader(looseBytes),
				Size: int64(len(looseBytes)),
			}},
			ShallowBytes: shallowRaw,
			ConfigChanges: []remotehelper.HelperConfigChange{
				{Op: remotehelper.ConfigChangeSet, Key: "remote.origin.helperState", Value: "synced"},
			},
		},
	}

	var sawDryRunOption bool
	var sawNoDependentsOption bool
	makeStreamer := func() transport.ProcessStreamer {
		return transport.ProcessStreamerFunc(func(_ context.Context, req transport.ProcessRequest) (transport.RunningProcess, error) {
			if slices.ContainsFunc(req.Env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_PROTOCOL=") }) {
				return nil, fmt.Errorf("GIT_PROTOCOL leaked into helper env: %v", req.Env)
			}
			return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil {
						return 0
					}
					switch {
					case line == "capabilities\n":
						_, _ = io.WriteString(w, "connect\nfetch\noption\ncheck-connectivity\nobject-format\n\n")
					case strings.HasPrefix(line, "connect "):
						_, _ = io.WriteString(w, "fallback\n")
					case strings.HasPrefix(line, "option "):
						if strings.HasPrefix(line, "option dry-run ") {
							sawDryRunOption = true
						}
						if line == "option no-dependents true\n" {
							sawNoDependentsOption = true
						}
						_, _ = io.WriteString(w, "ok\n")
					case line == "list\n":
						_, _ = fmt.Fprintf(w, ":object-format sha1\n%s refs/heads/main\n@refs/heads/main HEAD\n\n", c2.ID())
					case strings.HasPrefix(line, "fetch "):
						// Drain remaining fetch lines until blank line
						for {
							fl, _ := br.ReadString('\n')
							if fl == "\n" || fl == "" {
								break
							}
						}
						_, _ = io.WriteString(w, "lock /repo/.git/priv-view/quarantine-objects/pack/pack-1.keep\nconnectivity-ok\n\n")
					case line == "\n":
						return 0
					}
				}
			}), nil
		})
	}

	// First test DryRun: receives & verifies in quarantine, NEVER sends `option dry-run`, NEVER applies config changes or promotes objects, and discards quarantine (`REQ-transport-helper-fetch-dry`, `REQ-transport-helper-quarantine-settings`)!
	dryOpts := remotehelper.DefaultTransferFetchOptions()
	dryOpts.Destination = "myfetch::/tmp/remote"
	dryOpts.SchemePolicy = transport.AllowSchemes("myfetch")
	dryOpts.Helper.RemoteName = "origin"
	dryOpts.Helper.Authorizer = allowAllPrograms()
	dryOpts.Helper.Streamer = makeStreamer()
	dryOpts.Helper.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(func(_ context.Context, _ remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
		return qSess, nil
	})
	dryOpts.Fetch.Format = object.SHA1
	dryOpts.Fetch.Objects = localObjs
	dryOpts.Fetch.Persister = localObjs
	dryOpts.Fetch.Shallow = localObjs
	dryOpts.Fetch.Promisor = localObjs
	dryOpts.Fetch.DryRun = true
	dryOpts.Fetch.NoDependents = true
	dryOpts.Fetch.UpdateShallow = true
	dryOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("HEAD")}

	dryRes, err := remotehelper.Fetch(ctx, dryOpts)
	if err != nil {
		t.Fatalf("DryRun Fetch: %v", err)
	}
	if sawDryRunOption {
		t.Fatalf("helper fetch must NEVER send option dry-run")
	}
	if !sawNoDependentsOption {
		t.Fatalf("expected option no-dependents true sent to helper")
	}
	if qSess.applyCalls != 0 || len(dryRes.ConfigChanges) != 1 || dryRes.Client.Quarantine != nil {
		t.Fatalf("dry-run must return config changes as data without applying them and discard quarantine: apply=%d cfg=%v quar=%v", qSess.applyCalls, dryRes.ConfigChanges, dryRes.Client.Quarantine)
	}
	if hasC2, _ := localObjs.Has(ctx, c2.ID()); hasC2 {
		t.Fatalf("dry-run fetch must not promote objects into localObjs")
	}

	// Second test real promotion: promotes objects with promisor mark, updates shallow boundary to [c2], applies config changes, retains lock path as data!
	realOpts := dryOpts
	realOpts.Fetch.DryRun = false
	realRes, err := remotehelper.Fetch(ctx, realOpts)
	if err != nil {
		t.Fatalf("Real Fetch: %v", err)
	}
	if !realRes.ConnectivityOK || len(realRes.LockPaths) != 1 || qSess.applyCalls != 1 {
		t.Fatalf("unexpected real fetch metadata: conn=%v locks=%v applyCalls=%d", realRes.ConnectivityOK, realRes.LockPaths, qSess.applyCalls)
	}
	if hasC2, _ := localObjs.Has(ctx, c2.ID()); !hasC2 {
		t.Fatalf("expected c2 promoted into localObjs")
	}
	if isProm, _ := localObjs.IsPromisorObject(ctx, c2.ID()); !isProm {
		t.Fatalf("expected .promisor pack to mark promoted objects as promisor")
	}
	shBound, _ := localObjs.ShallowBoundary(ctx)
	if len(shBound) != 1 || shBound[0] != c2.ID() {
		t.Fatalf("expected shallow boundary [%s], got %v", c2.ID(), shBound)
	}

	// 4. Unknown `?` tip in `helper fetch` sent as null ID fails as `ErrFetchIncomplete` (`REQ-transport-helper-list-unknown`)!
	unkOpts := realOpts
	unkOpts.Fetch.NoDependents = false
	unkOpts.Fetch.UpdateShallow = false
	unkOpts.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "fetch\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/unknown\n\n")
				case strings.HasPrefix(line, "fetch "):
					if line != "fetch "+strings.Repeat("0", 40)+" refs/heads/unknown\n" {
						return 2
					}
					_, _ = br.ReadString('\n')
					_, _ = io.WriteString(w, "\n")
				}
			}
		}), nil
	})
	unkOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("refs/heads/unknown")}
	_, err = remotehelper.Fetch(ctx, unkOpts)
	if !errors.Is(err, transport.ErrFetchIncomplete) {
		t.Fatalf("unknown fetch tip expected ErrFetchIncomplete, got %v", err)
	}

	// 5. Damaged quarantine pack trailer prevents quarantine delivery (`REQ-transport-helper-receipt-verify`),
	//    and nil ShallowBytes preserves existing ObservedShallow without spurious Unshallow!
	unchangedShOut, _, uErr := remotehelper.VerifyQuarantineReceipt(ctx, remotehelper.VerifyReceiptOptions{
		Format:          object.SHA1,
		Bounds:          remotehelper.DefaultVerificationBounds(),
		ObservedShallow: []object.ID{c1.ID()},
		Receipt: remotehelper.DirectoryQuarantineReceipt{
			ShallowBytes: nil,
		},
	})
	if uErr != nil || len(unchangedShOut.ShallowUpdate.Unshallow) != 0 || len(unchangedShOut.ShallowUpdate.Shallow) != 0 {
		t.Fatalf("nil ShallowBytes must leave ShallowUpdate empty, got out=%+v err=%v", unchangedShOut.ShallowUpdate, uErr)
	}
	_ = unchangedShOut.Quarantine.Discard()

	emptiedShOut, _, eErr := remotehelper.VerifyQuarantineReceipt(ctx, remotehelper.VerifyReceiptOptions{
		Format:          object.SHA1,
		Bounds:          remotehelper.DefaultVerificationBounds(),
		ObservedShallow: []object.ID{c1.ID()},
		Receipt: remotehelper.DirectoryQuarantineReceipt{
			ShallowBytes: []byte{},
		},
	})
	if eErr != nil || !slices.Equal(emptiedShOut.ShallowUpdate.Unshallow, []object.ID{c1.ID()}) {
		t.Fatalf("non-nil empty ShallowBytes must unshallow ObservedShallow, got out=%+v err=%v", emptiedShOut.ShallowUpdate, eErr)
	}
	_ = emptiedShOut.Quarantine.Discard()

	corruptPack := slices.Clone(packBytes)
	corruptPack[len(corruptPack)-1] ^= 0xff
	_, _, vErr := remotehelper.VerifyQuarantineReceipt(ctx, remotehelper.VerifyReceiptOptions{
		Format: object.SHA1,
		Bounds: remotehelper.DefaultVerificationBounds(),
		Receipt: remotehelper.DirectoryQuarantineReceipt{
			Packs: []remotehelper.QuarantinePackItem{{
				Stem:     "bad",
				Pack:     bytes.NewReader(corruptPack),
				PackSize: int64(len(corruptPack)),
				IdxBytes: idxV1Bytes,
			}},
		},
	})
	if !isErrHelperFailure(vErr) {
		t.Fatalf("corrupted pack trailer expected ErrHelperFailure, got %v", vErr)
	}

	// Early-error Cleanup and sharedQuar Cleanup chaining must never drop Cleanup!
	earlyCleanups := 0
	_, _, badFmtErr := remotehelper.VerifyQuarantineReceipt(ctx, remotehelper.VerifyReceiptOptions{
		Format:  object.Format(99),
		Bounds:  remotehelper.DefaultVerificationBounds(),
		Cleanup: func() error { earlyCleanups++; return nil },
	})
	if !isErrHelperFailure(badFmtErr) || earlyCleanups != 1 {
		t.Fatalf("expected early format error to invoke Cleanup once: err=%v cleanups=%d", badFmtErr, earlyCleanups)
	}

	sharedQuar, qOpenErr := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format:  object.SHA1,
		Objects: newMemObjStore(object.SHA1),
	})
	if qOpenErr != nil {
		t.Fatal(qOpenErr)
	}
	sharedSess := &mockQuarantineSession{
		workDir:    "/repo",
		privGitDir: "/repo/.git/priv-shared",
		receipt:    qSess.receipt,
	}
	sharedFetchOpts := dryOpts
	sharedFetchOpts.Fetch.DryRun = false
	sharedFetchOpts.Fetch.UnpromotedDelivery = true
	sharedFetchOpts.Fetch.Quarantine = sharedQuar
	sharedFetchOpts.Helper.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(func(_ context.Context, _ remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
		return sharedSess, nil
	})
	if _, sfErr := remotehelper.Fetch(ctx, sharedFetchOpts); sfErr != nil {
		t.Fatalf("Fetch with sharedQuar failed: %v", sfErr)
	}
	if sharedSess.discarded {
		t.Fatalf("sharedQuar Cleanup ran prematurely before Discard")
	}
	if err := sharedQuar.Discard(); err != nil || !sharedSess.discarded {
		t.Fatalf("sharedQuar.Discard failed to run helper quarantine Cleanup: err=%v discarded=%v", err, sharedSess.discarded)
	}
}

func TestHelperImportBidiExportPushAndGetTransfers(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-helper-option-required",
		"REQ-carrier-helper-stream-selection",
		"REQ-transport-helper-push-plan",
		"REQ-transport-helper-push-objects",
		"REQ-transport-helper-push-expect",
		"REQ-transport-helper-push-send",
		"REQ-transport-helper-push-report",
		"REQ-transport-helper-private-update",
		"REQ-transport-helper-push-guarantee",
		"REQ-transport-helper-import-command",
		"REQ-transport-helper-import-quarantine",
		"REQ-transport-helper-import-scope",
		"REQ-transport-helper-bidi",
		"REQ-transport-helper-export-command",
		"REQ-transport-helper-export-options",
		"REQ-transport-helper-marks-authority",
		"REQ-transport-helper-get",
		"REQ-transport-helper-success",
		"REQ-transport-helper-live",
	)

	ctx := context.Background()
	localObjs := newMemObjStore(object.SHA1)
	localRefs := newMemRefStore()
	marks := newMemMarksAuthority(".git/testgit/git.marks")

	// 1. `bidi-import` (`REQ-transport-helper-import-command`, `REQ-transport-helper-import-quarantine`, `REQ-transport-helper-bidi`, `REQ-transport-helper-marks-authority`):
	// Helper reads `import refs/heads/main\n\n`, emits a fast-import stream with `get-mark :1`, reads the resolved OID on stdin, and finishes with `done\n`!
	makeImportStreamer := func() transport.ProcessStreamer {
		return transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
			return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil || line == "\n" {
						return 0
					}
					switch {
					case line == "capabilities\n":
						_, _ = io.WriteString(w, "import\nbidi-import\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n*export-marks .git/testgit/git.marks\n\n")
					case line == "list\n":
						_, _ = io.WriteString(w, "? refs/heads/main\n@refs/heads/main HEAD\n\n")
					case line == "import refs/heads/main\n":
						// Must read blank line ending import batch BEFORE sending stream (`REQ-transport-helper-bidi`)!
						blank, _ := br.ReadString('\n')
						if blank != "\n" {
							return 2
						}
						_, _ = io.WriteString(w, "feature export-marks=.git/testgit/git.marks\nfeature done\nblob\nmark :1\ndata 6\nhello\nget-mark :1\n")
						oidReply, _ := br.ReadString('\n')
						if len(strings.TrimSuffix(oidReply, "\n")) != 40 {
							return 3
						}
						_, _ = fmt.Fprintf(w, "commit refs/testgit/origin/heads/main\nmark :2\ncommitter Test <t@example.com> 1700000000 +0000\ndata 5\ninit\nM 100644 :1 hello.txt\n\ndone\n")
					}
				}
			}), nil
		})
	}

	impOpts := remotehelper.DefaultTransferFetchOptions()
	impOpts.Destination = "testgit::/tmp/remote"
	impOpts.SchemePolicy = transport.AllowSchemes("testgit")
	impOpts.Helper.RemoteName = "origin"
	impOpts.Helper.LocalReferences = localRefs
	impOpts.Helper.Updater = localRefs
	impOpts.Helper.Marks = marks
	impOpts.Helper.Authorizer = allowAllPrograms()
	impOpts.Helper.Streamer = makeImportStreamer()
	impOpts.Fetch.Format = object.SHA1
	impOpts.Fetch.Objects = localObjs
	impOpts.Fetch.Persister = localObjs
	impOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("HEAD")}

	// 1a-pre. Standalone `remotehelper.List` symmetric around `ListOptions.Helper` + `Format`, and failed quarantine finalization when `UnpromotedDelivery: false` leaves `export-marks` untouched!
	listOpts := remotehelper.DefaultListOptions()
	listOpts.Destination = "testgit::/tmp/remote"
	listOpts.SchemePolicy = transport.AllowSchemes("testgit")
	listOpts.Format = object.SHA1
	listOpts.Helper = impOpts.Helper
	listRes, err := remotehelper.List(ctx, listOpts)
	if err != nil || len(listRes.Refs) == 0 {
		t.Fatalf("remotehelper.List = (%+v, %v)", listRes, err)
	}

	failFinOpts := impOpts
	failFinOpts.Fetch.UnpromotedDelivery = false
	failFinOpts.Fetch.Persister = failingPersister{err: errors.New("synthetic persist failure")}
	if _, err := remotehelper.Fetch(ctx, failFinOpts); err == nil {
		t.Fatalf("expected Fetch with failing Persister to fail finalization")
	}
	if _, exists, _ := marks.LoadMarks(ctx, ".git/testgit/git.marks", object.SHA1); exists {
		t.Fatalf("failed FinalizeHelperFetchQuarantine must not persist export-marks before promotion")
	}
	if _, lErr := localRefs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("failed FinalizeHelperFetchQuarantine must not publish private refs, got %v", lErr)
	}

	// 1a. UnpromotedDelivery + Discard leaves BOTH private refs and marks untouched; UnpromotedDelivery + PromoteFetchQuarantine applies both!
	unpromImpOpts := impOpts
	unpromImpOpts.Fetch.UnpromotedDelivery = true
	unpromDiscardRes, err := remotehelper.Fetch(ctx, unpromImpOpts)
	if err != nil {
		t.Fatalf("UnpromotedDelivery+Discard Fetch: %v", err)
	}
	if _, lErr := localRefs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("unpromoted import must defer private ref update until PromoteFetchQuarantine, got %v", lErr)
	}
	if _, exists, _ := marks.LoadMarks(ctx, ".git/testgit/git.marks", object.SHA1); exists {
		t.Fatalf("unpromoted import must defer marks write until PromoteFetchQuarantine")
	}
	_ = unpromDiscardRes.Client.Quarantine.Discard()
	if _, lErr := localRefs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("discarded quarantine must never publish private refs")
	}

	// Now UnpromotedDelivery + PromoteFetchQuarantine publishes objects, private refs, and marks!
	unpromPromRes, err := remotehelper.Fetch(ctx, unpromImpOpts)
	if err != nil {
		t.Fatalf("UnpromotedDelivery+Promote Fetch: %v", err)
	}
	if pErr := transport.PromoteFetchQuarantine(ctx, unpromPromRes.Client.Quarantine, transport.PromoteQuarantineOptions{Persister: localObjs}, &unpromPromRes.Client); pErr != nil {
		t.Fatalf("PromoteFetchQuarantine: %v", pErr)
	}
	resolvedMain := unpromPromRes.Client.WantedRefs[reference.MustNewName("HEAD")]
	if !resolvedMain.IsSet() {
		t.Fatalf("expected resolved HEAD tip, got %s", resolvedMain)
	}
	privVal, err := localRefs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main"))
	if err != nil || privVal.TargetID() != resolvedMain {
		t.Fatalf("expected private ref refs/testgit/origin/heads/main = %s after PromoteFetchQuarantine, got (%v, %v)", resolvedMain, privVal, err)
	}
	if savedMap, exists, _ := marks.LoadMarks(ctx, ".git/testgit/git.marks", object.SHA1); !exists || len(savedMap) == 0 {
		t.Fatalf("expected saved marks after PromoteFetchQuarantine, got exists=%v map=%v", exists, savedMap)
	}

	// 1b. `? refs/heads/main unchanged` resolves via mapped private ref into WantedRefs (and fails with ErrFetchIncomplete if unresolvable)!
	unchangedOpts := impOpts
	unchangedOpts.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "import\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/main unchanged\n? refs/heads/missing unchanged\n\n")
				}
			}
		}), nil
	})
	unchangedOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	unchRes, err := remotehelper.Fetch(ctx, unchangedOpts)
	if err != nil || unchRes.Client.WantedRefs[reference.MustNewName("refs/heads/main")] != resolvedMain {
		t.Fatalf("unchanged ref via private ref = (%v, %v), want %s", unchRes.Client.WantedRefs, err, resolvedMain)
	}
	unchangedMissingOpts := unchangedOpts
	unchangedMissingOpts.Fetch.WantRefs = []reference.Name{reference.MustNewName("refs/heads/missing")}
	if _, err := remotehelper.Fetch(ctx, unchangedMissingOpts); !errors.Is(err, transport.ErrFetchIncomplete) {
		t.Fatalf("unresolvable unchanged ? ref expected ErrFetchIncomplete, got %v", err)
	}

	// 1c. `Peer.ListRefs` -> `Peer.Fetch` on a single `import` helper session reuses `s.lastList` without issuing a second `list\n`!
	var listCount int
	cReuse := remotehelper.DefaultCarrierOptions()
	cReuse.RemoteName = "origin"
	cReuse.Format = object.SHA1
	cReuse.Objects = localObjs
	cReuse.Persister = localObjs
	cReuse.LocalReferences = localRefs
	cReuse.Updater = localRefs
	cReuse.Authorizer = allowAllPrograms()
	cReuse.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "import\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case line == "list\n":
					listCount++
					_, _ = io.WriteString(w, "? refs/heads/main unchanged\n\n")
				}
			}
		}), nil
	})
	dReuse := transport.DefaultDialOptions()
	dReuse.Format = object.SHA1
	dReuse.SchemePolicy = transport.AllowSchemes("testgit")
	dReuse.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "testgit", Carrier: remotehelper.NewCarrier(cReuse)})
	peerReuse, err := transport.Dial(ctx, "testgit::/tmp/remote", dReuse)
	if err != nil {
		t.Fatalf("Dial(helper reuse): %v", err)
	}
	if _, err := peerReuse.ListRefs(ctx, transport.DefaultListRefsOptions()); err != nil {
		_ = peerReuse.Close()
		t.Fatalf("peerReuse.ListRefs: %v", err)
	}
	fReuse := transport.DefaultFetchOptions()
	fReuse.Format = object.SHA1
	fReuse.Objects = localObjs
	fReuse.Persister = localObjs
	fReuse.WantRefs = []reference.Name{reference.MustNewName("refs/heads/main")}
	if _, err := peerReuse.Fetch(ctx, fReuse); err != nil {
		_ = peerReuse.Close()
		t.Fatalf("peerReuse.Fetch: %v", err)
	}
	_ = peerReuse.Close()
	if listCount != 1 {
		t.Fatalf("expected single list\\n across ListRefs+Fetch on live helper session, got %d", listCount)
	}

	// 2. `export` push: saves `export-marks` and updates private ref (`update by helper`) ONLY on success (`REQ-transport-helper-export-command`, `REQ-transport-helper-export-options`, `REQ-transport-helper-private-update`)!
	cNext := putCommitWithFile(ctx, localObjs, "hello.txt", "next\n", nil, "next\n")
	expPushOpts := remotehelper.DefaultTransferPushOptions()
	expPushOpts.Destination = "testgit::/tmp/remote"
	expPushOpts.SchemePolicy = transport.AllowSchemes("testgit")
	expPushOpts.Helper = impOpts.Helper
	expPushOpts.Push.Format = object.SHA1
	expPushOpts.Push.Objects = localObjs
	expPushOpts.Push.Commands = []transport.ClientPushCommand{{
		Ref:   reference.MustNewName("refs/heads/main"),
		NewID: cNext.ID(),
	}}

	// First simulate remote rejection -> marks and private ref MUST remain at `resolvedMain`!
	expPushFail := expPushOpts
	expPushFail.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "export\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n*import-marks .git/testgit/git.marks\n*export-marks .git/testgit/git.marks\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/main\n\n")
				case line == "export\n":
					for {
						sl, _ := br.ReadString('\n')
						if sl == "done\n" || sl == "" {
							break
						}
					}
					_, _ = io.WriteString(w, "error refs/heads/main \"non-fast forward\"\n\n")
				}
			}
		}), nil
	})
	_, err = remotehelper.Push(ctx, expPushFail)
	if !errors.Is(err, transport.ErrPushRejected) {
		t.Fatalf("expected ErrPushRejected on rejected export, got %v", err)
	}
	privAfterFail, _ := localRefs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main"))
	if privAfterFail.TargetID() != resolvedMain {
		t.Fatalf("rejected export must not advance private ref: got %s, want %s", privAfterFail.TargetID(), resolvedMain)
	}

	// Now succeed -> private ref advances with reason `"update by helper"` and marks update!
	expPushOK := expPushOpts
	expPushOK.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "export\nsigned-tags\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n*import-marks .git/testgit/git.marks\n*export-marks .git/testgit/git.marks\n\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/main\n\n")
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
	okRes, err := remotehelper.Push(ctx, expPushOK)
	if err != nil {
		t.Fatalf("export Push: %v", err)
	}
	if !okRes.MarksUpdated || len(okRes.PrivateUpdates) != 1 {
		t.Fatalf("expected MarksUpdated and 1 private update, got %+v", okRes)
	}
	privAfterOK, _ := localRefs.Lookup(ctx, reference.MustNewName("refs/testgit/origin/heads/main"))
	if privAfterOK.TargetID() != cNext.ID() || localRefs.reasons["refs/testgit/origin/heads/main"] != "update by helper" {
		t.Fatalf("expected private ref %s with reason 'update by helper', got (%s, %q)", cNext.ID(), privAfterOK.TargetID(), localRefs.reasons["refs/testgit/origin/heads/main"])
	}

	// 3. `helper push` requiring `option cas` fails as CapabilityMissingError when `cas` is unsupported (`REQ-transport-helper-push-expect`), and typed-nil DirectoryQuarantineProviderFunc fails preflight when RequireDirectoryMode=true!
	qPush := &mockQuarantineSession{workDir: "/repo", privGitDir: "/repo/.git/priv"}
	casPushOpts := remotehelper.DefaultTransferPushOptions()
	casPushOpts.Destination = "mypush::/tmp/remote"
	casPushOpts.SchemePolicy = transport.AllowSchemes("mypush")
	casPushOpts.Helper.Authorizer = allowAllPrograms()
	casPushOpts.Helper.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(func(_ context.Context, _ remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
		return qPush, nil
	})
	casPushOpts.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "push\noption\n\n")
				case line == "list for-push\n":
					_, _ = fmt.Fprintf(w, "%s refs/heads/main\n\n", resolvedMain)
				case strings.HasPrefix(line, "option cas "):
					_, _ = io.WriteString(w, "unsupported\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				}
			}
		}), nil
	})
	casPushOpts.Push.Format = object.SHA1
	casPushOpts.Push.Objects = localObjs
	casPushOpts.Push.Commands = []transport.ClientPushCommand{{
		Ref:        reference.MustNewName("refs/heads/main"),
		ExpectKind: transport.PushExpectID,
		ExpectedID: resolvedMain,
		NewID:      cNext.ID(),
	}}
	_, err = remotehelper.Push(ctx, casPushOpts)
	if !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("unsupported cas option expected ErrCapabilityMissing, got %v", err)
	}
	typedNilPush := casPushOpts
	typedNilPush.RequireDirectoryMode = true
	typedNilPush.Helper.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(nil)
	if _, err := remotehelper.Push(ctx, typedNilPush); !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("typed-nil DirectoryQuarantineProviderFunc in Push expected ErrCapabilityMissing, got %v", err)
	}

	// 4. `get <uri> <path>` with spaces in path, URL policy enforcement, and `.temp` continuation (`REQ-transport-helper-get`)!
	var gotGetLine string
	getOpts := remotehelper.DefaultGetOptions()
	getOpts.Destination = "mycdn::https://example.com/repo.git"
	getOpts.URI = "https://cdn.example.com/packs/pack-1.pack"
	getOpts.Path = "downloads/my pack.pack"
	getOpts.SchemePolicy = transport.AllowSchemes("mycdn", "https")
	getOpts.Helper.Authorizer = allowAllPrograms()
	getOpts.Helper.Downloads = remotehelper.DownloadAuthorityFunc(func(_ context.Context, callerPath string) (remotehelper.DownloadApproval, error) {
		return remotehelper.DownloadApproval{
			HostPath: "/var/cache/" + callerPath,
			TempPath: "/var/cache/" + callerPath + ".temp",
		}, nil
	})
	getOpts.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "get\n\n")
				case strings.HasPrefix(line, "get "):
					gotGetLine = line
					_, _ = io.WriteString(w, "\n")
				}
			}
		}), nil
	})
	getRes, err := remotehelper.Get(ctx, getOpts)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotGetLine != "get https://cdn.example.com/packs/pack-1.pack /var/cache/downloads/my pack.pack\n" ||
		!getRes.HasTempContinuation || !strings.HasSuffix(getRes.TempPath, ".temp") {
		t.Fatalf("unexpected Get result: line=%q res=%+v", gotGetLine, getRes)
	}
	typedNilGet := getOpts
	typedNilGet.Helper.Downloads = remotehelper.DownloadAuthorityFunc(nil)
	if _, err := remotehelper.Get(ctx, typedNilGet); !isErrHelperFailure(err) {
		t.Fatalf("typed-nil DownloadAuthorityFunc in Get expected ErrHelperFailure, got %v", err)
	}

	// Indirect URL policy refusal on `get` URI prevents helper invocation!
	deniedGet := getOpts
	deniedGet.URIOrigin = urlpolicy.Origin{Kind: urlpolicy.OriginPackURI, Base: "https://example.com/repo.git"}
	deniedGet.URLPolicy = urlpolicy.DenyAll()
	_, err = remotehelper.Get(ctx, deniedGet)
	if !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("expected ErrURLRefused on unapproved get URI, got %v", err)
	}

	// Nil adapter guards (`DirectoryQuarantineProviderFunc`, `DownloadAuthorityFunc`)
	var nilDQ remotehelper.DirectoryQuarantineProviderFunc
	if _, err := nilDQ.OpenDirectoryQuarantine(ctx, remotehelper.DirectoryQuarantineRequest{}); !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("nil DirectoryQuarantineProviderFunc expected ErrCapabilityMissing, got %v", err)
	}
	var nilDA remotehelper.DownloadAuthorityFunc
	if _, err := nilDA.ApproveDownload(ctx, "x"); !isErrHelperFailure(err) {
		t.Fatalf("nil DownloadAuthorityFunc expected ErrHelperFailure, got %v", err)
	}

	// 5. Pure-CAS Peer.Push over remotehelper.NewCarrier sends `option cas` (even for PushExpectOmitted!) + `+src:dst` (and `:dst` for delete),
	// refuses `?` unknown remote refs and export-mode helpers with ErrCapabilityMissing,
	// while standalone remotehelper.Push defaults to Helper.RequireFastForward: true (`src:dst` without `+`)!
	var gotPeerPushLines []string
	var gotCASLines []string
	peerPushCarrier := remotehelper.DefaultCarrierOptions()
	peerPushCarrier.RemoteName = "origin"
	peerPushCarrier.Format = object.SHA1
	peerPushCarrier.Objects = localObjs
	peerPushCarrier.Authorizer = allowAllPrograms()
	peerPushCarrier.DirectoryQuarantine = remotehelper.DirectoryQuarantineProviderFunc(func(_ context.Context, _ remotehelper.DirectoryQuarantineRequest) (remotehelper.DirectoryQuarantineSession, error) {
		return qPush, nil
	})
	peerPushCarrier.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "push\noption\n\n")
				case line == "list for-push\n":
					_, _ = fmt.Fprintf(w, "%s refs/heads/main\n%s refs/heads/old\n\n", resolvedMain, resolvedMain)
				case strings.HasPrefix(line, "option cas "):
					gotCASLines = append(gotCASLines, strings.TrimSuffix(line, "\n"))
					_, _ = io.WriteString(w, "ok\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case strings.HasPrefix(line, "push "):
					gotPeerPushLines = append(gotPeerPushLines, strings.TrimSuffix(line, "\n"))
					for {
						pl, _ := br.ReadString('\n')
						if pl == "\n" || pl == "" {
							break
						}
						gotPeerPushLines = append(gotPeerPushLines, strings.TrimSuffix(pl, "\n"))
					}
					_, _ = io.WriteString(w, "ok refs/heads/main \"forced update\"\nok refs/heads/old\n\n")
				}
			}
		}), nil
	})
	dPeerPush := transport.DefaultDialOptions()
	dPeerPush.Format = object.SHA1
	dPeerPush.SchemePolicy = transport.AllowSchemes("mypush")
	dPeerPush.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "mypush", Carrier: remotehelper.NewCarrier(peerPushCarrier)})
	pPushOpts := transport.DefaultPushOptions()
	pPushOpts.Format = object.SHA1
	pPushOpts.Objects = localObjs
	pPushOpts.Commands = []transport.ClientPushCommand{
		{Ref: reference.MustNewName("refs/heads/main"), ExpectKind: transport.PushExpectOmitted, NewID: cNext.ID()},
		{Ref: reference.MustNewName("refs/heads/old"), ExpectKind: transport.PushExpectID, ExpectedID: resolvedMain, Delete: true},
	}
	if _, err := transport.Push(ctx, "mypush::/tmp/remote", dPeerPush, pPushOpts); err != nil {
		t.Fatalf("Peer.Push over helper carrier: %v", err)
	}
	wantCASLines := []string{
		fmt.Sprintf("option cas refs/heads/main:%s", resolvedMain),
		fmt.Sprintf("option cas refs/heads/old:%s", resolvedMain),
	}
	if !slices.Equal(gotCASLines, wantCASLines) {
		t.Fatalf("Peer.Push cas lines = %v, want %v", gotCASLines, wantCASLines)
	}
	wantPushLines := []string{
		fmt.Sprintf("push +%s:refs/heads/main", cNext.ID()),
		"push :refs/heads/old",
	}
	if !slices.Equal(gotPeerPushLines, wantPushLines) {
		t.Fatalf("Peer.Push helper lines = %v, want %v", gotPeerPushLines, wantPushLines)
	}

	// Pure-CAS Peer.Push against `?` unknown remote tip or export-mode helper fails with ErrCapabilityMissing!
	unknownTipCarrier := peerPushCarrier
	unknownTipCarrier.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "push\noption\n\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case line == "list for-push\n":
					_, _ = io.WriteString(w, "? refs/heads/main\n\n")
				}
			}
		}), nil
	})
	dUnknown := dPeerPush
	dUnknown.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "mypush", Carrier: remotehelper.NewCarrier(unknownTipCarrier)})
	singleOmitted := pPushOpts
	singleOmitted.Commands = pPushOpts.Commands[:1]
	if _, err := transport.Push(ctx, "mypush::/tmp/remote", dUnknown, singleOmitted); !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("pure-CAS Peer.Push on ? unknown tip = %v, want ErrCapabilityMissing", err)
	}

	exportCASCarrier := peerPushCarrier
	exportCASCarrier.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case line == "list\n":
					_, _ = io.WriteString(w, "? refs/heads/main\n\n")
				}
			}
		}), nil
	})
	dExportCAS := dPeerPush
	dExportCAS.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "mypush", Carrier: remotehelper.NewCarrier(exportCASCarrier)})
	if _, err := transport.Push(ctx, "mypush::/tmp/remote", dExportCAS, singleOmitted); !errors.Is(err, transport.ErrCapabilityMissing) {
		t.Fatalf("pure-CAS Peer.Push over export helper = %v, want ErrCapabilityMissing", err)
	}

	var gotStandalonePushLine string
	stPush := remotehelper.DefaultTransferPushOptions()
	stPush.Destination = "mypush::/tmp/remote"
	stPush.SchemePolicy = transport.AllowSchemes("mypush")
	stPush.Helper.Authorizer = allowAllPrograms()
	stPush.Helper.DirectoryQuarantine = peerPushCarrier.DirectoryQuarantine
	stPush.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return startScriptedProcess(t, 0, "", func(br *bufio.Reader, _ io.Reader, w io.Writer) int {
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil || line == "\n" {
					return 0
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(w, "push\noption\n\n")
				case line == "list for-push\n":
					_, _ = fmt.Fprintf(w, "%s refs/heads/main\n\n", resolvedMain)
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(w, "ok\n")
				case strings.HasPrefix(line, "push "):
					gotStandalonePushLine = strings.TrimSuffix(line, "\n")
					_, _ = br.ReadString('\n')
					_, _ = io.WriteString(w, "ok refs/heads/main\n\n")
				}
			}
		}), nil
	})
	stPush.Push.Format = object.SHA1
	stPush.Push.Objects = localObjs
	stPush.Push.Commands = []transport.ClientPushCommand{{
		Ref:   reference.MustNewName("refs/heads/main"),
		NewID: cNext.ID(),
	}}
	if _, err := remotehelper.Push(ctx, stPush); err != nil {
		t.Fatalf("standalone remotehelper.Push: %v", err)
	}
	if gotStandalonePushLine != fmt.Sprintf("push %s:refs/heads/main", cNext.ID()) {
		t.Fatalf("standalone RequireFastForward=true helper line = %q, want unforced push line", gotStandalonePushLine)
	}

	// Export helper writing `error refs/heads/main <why>` and closing stdin early on >128 KiB fast-export stream surfaces structured ref rejection!
	largeCommit := putCommitWithFile(ctx, localObjs, "big.bin", strings.Repeat("large-export-payload-", 8000), []object.Commit{cNext}, "large export\n")

	earlyExportPush := remotehelper.DefaultTransferPushOptions()
	earlyExportPush.Destination = "mypush::/tmp/remote"
	earlyExportPush.SchemePolicy = transport.AllowSchemes("mypush")
	earlyExportPush.Helper.Authorizer = allowAllPrograms()
	earlyExportPush.Helper.DirectoryQuarantine = peerPushCarrier.DirectoryQuarantine
	earlyExportPush.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		p := &rawPipeHelperProcess{inR: inR, inW: inW, outR: outR, outW: outW, done: done}
		go func() {
			close(started)
			defer close(done)
			br := bufio.NewReader(inR)
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil {
					return
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(outW, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(outW, "ok\n")
				case line == "list\n":
					_, _ = fmt.Fprintf(outW, "%s refs/heads/main\n\n", cNext.ID())
				case line == "export\n":
					// Close stdin early so fast-export sees broken pipe while we emit error status on stdout!
					_ = inR.Close()
					_, _ = io.WriteString(outW, "error refs/heads/main quota exceeded on remote\n\n")
					_ = outW.Close()
					return
				}
			}
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-done
		})
		return p, nil
	})
	earlyExportPush.Push.Format = object.SHA1
	earlyExportPush.Push.Objects = localObjs
	earlyExportPush.Push.Commands = []transport.ClientPushCommand{{
		Ref:   reference.MustNewName("refs/heads/main"),
		NewID: largeCommit.ID(),
	}}
	earlyRes, earlyErr := remotehelper.Push(ctx, earlyExportPush)
	if !errors.Is(earlyErr, transport.ErrPushRejected) || len(earlyRes.Client.Commands) != 1 || !strings.Contains(earlyRes.Client.Commands[0].Reason, "quota exceeded on remote") {
		t.Fatalf("early export EPIPE = (res=%+v, err=%v), want ErrPushRejected with 'quota exceeded on remote'", earlyRes.Client.Commands, earlyErr)
	}

	// Multi-ref early EPIPE (`[refs/heads/main, :refs/heads/stale]`) marks unreported second command OutcomeUnknown and preserves its local private tracking ref!
	stalePrivRef := reference.MustNewName("refs/testgit/origin/heads/stale")
	localRefs.refs[stalePrivRef.String()] = reference.MustDirect(cNext.ID())
	multiEarlyOpts := earlyExportPush
	multiEarlyOpts.Helper.Updater = localRefs
	multiEarlyOpts.Helper.LocalReferences = localRefs
	multiEarlyOpts.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		p := &rawPipeHelperProcess{inR: inR, inW: inW, outR: outR, outW: outW, done: done}
		go func() {
			close(started)
			defer close(done)
			br := bufio.NewReader(inR)
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil {
					return
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(outW, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(outW, "ok\n")
				case line == "list\n":
					_, _ = fmt.Fprintf(outW, "%s refs/heads/main\n%s refs/heads/stale\n\n", cNext.ID(), cNext.ID())
				case line == "export\n":
					_ = inR.Close()
					_, _ = io.WriteString(outW, "error refs/heads/main quota exceeded on remote\n\n")
					_ = outW.Close()
					return
				}
			}
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-done
		})
		return p, nil
	})
	multiEarlyOpts.Push.Commands = []transport.ClientPushCommand{
		{Ref: reference.MustNewName("refs/heads/main"), NewID: largeCommit.ID()},
		{Ref: reference.MustNewName("refs/heads/stale"), Delete: true},
	}
	multiEarlyRes, multiEarlyErr := remotehelper.Push(ctx, multiEarlyOpts)
	var multiHFE *remotehelper.HelperFailureError
	if !errors.As(multiEarlyErr, &multiHFE) || len(multiHFE.UncertainRefs) != 1 || multiHFE.UncertainRefs[0].String() != "refs/heads/stale" {
		t.Fatalf("multi-ref early export EPIPE err = %v (hfe=%+v), want HelperFailureError with UncertainRefs=[refs/heads/stale]", multiEarlyErr, multiHFE)
	}
	if len(multiEarlyRes.Client.Commands) != 2 ||
		multiEarlyRes.Client.Commands[0].State != transport.CommandStateRejectedBuiltIn ||
		multiEarlyRes.Client.Commands[1].State != transport.CommandStateOutcomeUnknown {
		t.Fatalf("multi-ref early export EPIPE commands = %+v", multiEarlyRes.Client.Commands)
	}
	if _, rErr := localRefs.Lookup(ctx, stalePrivRef); rErr != nil {
		t.Fatalf("unconfirmed export deletion wiped private tracking ref %s (err=%v)", stalePrivRef, rErr)
	}

	// Early `ok refs/heads/gone no match` reply before closing stdin on export deletion is honored rather than dropped!
	noMatchOpts := earlyExportPush
	noMatchOpts.Helper.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		started := make(chan struct{})
		p := &rawPipeHelperProcess{inR: inR, inW: inW, outR: outR, outW: outW, done: done}
		go func() {
			close(started)
			defer close(done)
			br := bufio.NewReader(inR)
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil {
					return
				}
				switch {
				case line == "capabilities\n":
					_, _ = io.WriteString(outW, "export\noption\nrefspec refs/heads/*:refs/testgit/origin/heads/*\n\n")
				case strings.HasPrefix(line, "option "):
					_, _ = io.WriteString(outW, "ok\n")
				case line == "list\n":
					_, _ = fmt.Fprintf(outW, "%s refs/heads/gone\n\n", cNext.ID())
				case line == "export\n":
					_ = inR.Close()
					_, _ = io.WriteString(outW, "ok refs/heads/gone no match\n\n")
					_ = outW.Close()
					return
				}
			}
		}()
		<-started
		t.Cleanup(func() {
			_ = p.Close()
			<-done
		})
		return p, nil
	})
	noMatchOpts.Push.Commands = []transport.ClientPushCommand{{
		Ref:   reference.MustNewName("refs/heads/gone"),
		NewID: largeCommit.ID(),
	}}
	noMatchRes, noMatchErr := remotehelper.Push(ctx, noMatchOpts)
	if !errors.Is(noMatchErr, transport.ErrPushRejected) || len(noMatchRes.Client.Commands) != 1 || noMatchRes.Client.Commands[0].State != transport.CommandStateRejectedBuiltIn || noMatchRes.Client.Commands[0].Reason != "no match" {
		t.Fatalf("early export ok no match = (%+v, %v), want ErrPushRejected with Reason='no match'", noMatchRes.Client.Commands, noMatchErr)
	}

	_ = bytes.Buffer{}
	_ = fastimport.DefaultStreamBounds()
}

type rawPipeHelperProcess struct {
	inR     *io.PipeReader
	inW     *io.PipeWriter
	outR    *io.PipeReader
	outW    *io.PipeWriter
	done    chan struct{}
	closeMu sync.Once
}

func (p *rawPipeHelperProcess) Stdin() io.WriteCloser { return p.inW }
func (p *rawPipeHelperProcess) Stdout() io.ReadCloser { return p.outR }
func (p *rawPipeHelperProcess) Stderr() []byte        { return nil }
func (p *rawPipeHelperProcess) Wait() (int, error) {
	<-p.done
	return 0, nil
}
func (p *rawPipeHelperProcess) Close() error {
	p.closeMu.Do(func() {
		_ = p.inR.Close()
		_ = p.inW.Close()
		_ = p.outR.Close()
		_ = p.outW.Close()
	})
	return nil
}
