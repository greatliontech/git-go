package stores_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgprofile "github.com/greatliontech/git-go/config/file"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateConfigObjectAndReferenceStoreOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-lock-timeout",
		"REQ-config-lock-pid",
		"REQ-config-isolated-reads",
		"REQ-host-core-resolved",
		"REQ-host-nothing-ambient",
		"REQ-config-core",
		"REQ-config-typed-options",
		"REQ-config-prefer-symlink-refs",
		"REQ-config-files-ref-timeouts",
		"REQ-config-reftable-translation",
		"REQ-config-shared-translation",
		"REQ-config-reverse-read-choice",
		"REQ-config-index-version-choice",
		"REQ-repository-durability-translation",
		"REQ-commit-graph-config",
		"REQ-bitmap-boundary-traversal",
	)

	fixedTime := time.Date(2026, 11, 9, 15, 0, 0, 0, time.UTC)
	fixedClock := func() time.Time { return fixedTime }
	objClock := object.ClockFunc(fixedClock)

	// 1. Default config lock timeout (1000ms) and lockfilePid (false).
	timeout, origin, err := cfgstores.TranslateConfigLockTimeout(nil)
	if err != nil || origin != nil || timeout != cfgstores.DefaultConfigLockTimeout {
		t.Fatalf("TranslateConfigLockTimeout(nil) = (%v, %+v, %v)", timeout, origin, err)
	}
	lockPID, pidOrigin, err := cfgstores.TranslateLockfilePID(nil)
	if err != nil || pidOrigin != nil || lockPID {
		t.Fatalf("TranslateLockfilePID(nil) = (%v, %+v, %v)", lockPID, pidOrigin, err)
	}
	editOpts, err := cfgstores.TranslateConfigEditOptions(nil, 1234)
	if err != nil || editOpts.WaitBound != 1000*time.Millisecond || editOpts.LockfilePID || editOpts.PID != 1234 {
		t.Fatalf("TranslateConfigEditOptions(nil) = %+v, err=%v", editOpts, err)
	}

	// 2. Configured non-negative values and zero (meaning one attempt) succeed.
	validView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	configLockTimeout = 0
	lockfilePid = true
	sharedRepository = group
	preferSymlinkRefs = true
	filesRefLockTimeout = 250
	packedRefsTimeout = 0
[pack]
	readReverseIndex = false
	island = refs/remotes/([^/]+)/heads/.*
	islandCore = origin
[reftable]
	blockSize = 8192
	restartInterval = 32
	indexObjects = false
	geometricFactor = 4
	lockTimeout = 500
`)
	editOpts, err = cfgstores.TranslateConfigEditOptions(validView, 99)
	if err != nil || editOpts.WaitBound != 0 || !editOpts.LockfilePID || editOpts.PID != 99 || editOpts.Perm.Kind != fsio.SharedPermGroup {
		t.Fatalf("TranslateConfigEditOptions(validView) = %+v, err=%v", editOpts, err)
	}

	// 3. TranslateObjectStoreOptions with zero PIDLockOptions (or IsolatedProfile.PIDLockOptions)
	// leaves GitDir.PIDLock completely zero without probing live host PID/hostname/kill.
	iso := cfgprofile.IsolatedProfile(cfgprofile.IsolatedOptions{Clock: fixedClock})
	isoBundle, err := cfgstores.TranslateObjectStoreOptions(validView, iso.ObjectClock(), iso.PIDLockOptions())
	if err != nil {
		t.Fatalf("TranslateObjectStoreOptions(isolated): %v", err)
	}
	if isoBundle.GitDir.PIDLock.PID != 0 ||
		isoBundle.GitDir.PIDLock.CompanionPID != 0 ||
		isoBundle.GitDir.PIDLock.Hostname != "" ||
		isoBundle.GitDir.PIDLock.BreakStaleLocalPID ||
		isoBundle.GitDir.PIDLock.IsProcessAlive != nil ||
		isoBundle.GitDir.PIDLock.Now != nil ||
		isoBundle.GitDir.CompanionPID != 0 {
		t.Fatalf("isoBundle.GitDir = %+v, want zero PIDLockOptions and CompanionPID=0", isoBundle.GitDir)
	}
	if isoBundle.Pack.ReadReverseIndex || isoBundle.GitDir.ReadReverseIndex || isoBundle.Pack.IndexVersion != 2 {
		t.Fatalf("unexpected isoBundle Pack/GitDir flags: %+v", isoBundle)
	}
	if isoBundle.Loose.SharedPerm.Kind != fsio.SharedPermGroup || isoBundle.Pack.SharedPerm.Kind != fsio.SharedPermGroup || isoBundle.GitDir.SharedPerm.Kind != fsio.SharedPermGroup {
		t.Fatalf("unexpected SharedPerm in isoBundle: %+v", isoBundle)
	}
	if len(isoBundle.Islands.Rules) != 1 || isoBundle.Islands.Rules[0].Pattern != "^refs/remotes/([^/]+)/heads/.*" || !isoBundle.Islands.HasCoreIsland || isoBundle.Islands.CoreIsland != "origin" {
		t.Fatalf("unexpected isoBundle.Islands: %+v", isoBundle.Islands)
	}

	// 4. TranslateObjectStoreOptions with Environment.PIDLockOptions preserves explicit PID/Hostname/PIDAlive
	// and fills Now from clock when pidLock.PID > 0 && pidLock.Now == nil.
	aliveFn := func(pid int) bool { return pid == 4242 }
	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		PID:      4242,
		Hostname: "builder.local",
		PIDAlive: aliveFn,
		Clock:    fixedClock,
	})
	lgBundle, err := cfgstores.TranslateObjectStoreOptions(validView, objClock, hostEnv.PIDLockOptions())
	if err != nil {
		t.Fatalf("TranslateObjectStoreOptions(hostEnv): %v", err)
	}
	if lgBundle.GitDir.PIDLock.PID != 4242 ||
		lgBundle.GitDir.PIDLock.CompanionPID != 4242 ||
		lgBundle.GitDir.CompanionPID != 4242 ||
		lgBundle.GitDir.PIDLock.Hostname != "builder.local" ||
		!lgBundle.GitDir.PIDLock.BreakStaleLocalPID ||
		lgBundle.GitDir.PIDLock.IsProcessAlive == nil ||
		!lgBundle.GitDir.PIDLock.IsProcessAlive(4242) {
		t.Fatalf("lgBundle.GitDir = %+v", lgBundle.GitDir)
	}

	manualPIDBundle, err := cfgstores.TranslateObjectStoreOptions(validView, objClock, lockfile.PIDLockOptions{
		PID:      77,
		Hostname: "worker.local",
	})
	if err != nil {
		t.Fatalf("TranslateObjectStoreOptions(manualPID): %v", err)
	}
	if manualPIDBundle.GitDir.PIDLock.PID != 77 ||
		manualPIDBundle.GitDir.CompanionPID != 77 ||
		manualPIDBundle.GitDir.PIDLock.Hostname != "worker.local" ||
		manualPIDBundle.GitDir.PIDLock.Now == nil ||
		!manualPIDBundle.GitDir.PIDLock.Now().Equal(fixedTime) {
		t.Fatalf("manualPIDBundle.GitDir = %+v", manualPIDBundle.GitDir)
	}

	// 5. TranslateReferenceStoreOptions wires files and reftable options, CompanionPID, and policy hooks.
	filesOpts, rtOpts, err := cfgstores.TranslateReferenceStoreOptions(validView, fixedClock, 4242)
	if err != nil {
		t.Fatalf("TranslateReferenceStoreOptions: %v", err)
	}
	if !filesOpts.EnablePackedRefs || filesOpts.CompanionPID != 4242 || filesOpts.LooseLockTimeout != 250*time.Millisecond || filesOpts.PackedLockTimeout != 0 || filesOpts.Perm.Kind != fsio.SharedPermGroup {
		t.Fatalf("filesOpts = %+v", filesOpts)
	}
	if filesOpts.Now == nil || !filesOpts.Now().Equal(fixedTime) {
		t.Fatalf("filesOpts.Now not wired to clock")
	}
	if filesOpts.MemberFilter == nil || !filesOpts.MemberFilter("HEAD", false) || !filesOpts.MemberFilter("refs/heads/main", false) || filesOpts.MemberFilter("meta/x", false) {
		t.Fatalf("filesOpts.MemberFilter not wired to Git directory policy")
	}
	if filesOpts.SymlinkTargetMatcher == nil || !filesOpts.SymlinkTargetMatcher("refs/heads/main") || filesOpts.SymlinkTargetMatcher("HEAD") {
		t.Fatalf("filesOpts.SymlinkTargetMatcher not wired to legacy symlink ref target policy")
	}
	if filesOpts.VerifyRefName == nil ||
		!filesOpts.VerifyRefName("HEAD", false) ||
		filesOpts.VerifyRefName("HEAD", true) ||
		!filesOpts.VerifyRefName("refs/heads/main", true) ||
		filesOpts.VerifyRefName("FOO", false) {
		t.Fatalf("filesOpts.VerifyRefName did not distinguish loose root vs packed refname policy")
	}
	if filesOpts.RetainEmptyDir == nil ||
		!filesOpts.RetainEmptyDir("refs") ||
		!filesOpts.RetainEmptyDir("refs/heads") ||
		filesOpts.RetainEmptyDir("refs/heads/topic") ||
		filesOpts.RetainEmptyDir("meta") {
		t.Fatalf("filesOpts.RetainEmptyDir did not retain only refs and refs/<top>")
	}
	if rtOpts.Writer.BlockSize != 8192 || rtOpts.Writer.RestartInterval != 32 || rtOpts.Writer.WriteObjectIndex ||
		rtOpts.CompactionFactor != 4 || rtOpts.LockTimeout != 500*time.Millisecond || rtOpts.Perm.Kind != fsio.SharedPermGroup || rtOpts.CompanionPID != 4242 {
		t.Fatalf("rtOpts = %+v", rtOpts)
	}
	isoFilesOpts, isoRtOpts, err := cfgstores.TranslateReferenceStoreOptions(validView, fixedClock, 0)
	if err != nil || isoFilesOpts.CompanionPID != 0 || isoRtOpts.CompanionPID != 0 {
		t.Fatalf("TranslateReferenceStoreOptions(pid=0) = (%+v, %+v, %v), want CompanionPID=0", isoFilesOpts, isoRtOpts, err)
	}

	// 6. Negative timeouts, invalid modes, and out-of-range settings fail cleanly.
	for _, raw := range []string{
		"[core]\n\tconfigLockTimeout = -1\n",
		"[core]\n\tlockfilePid = invalid-bool\n",
		"[core]\n\tsharedRepository = 0444\n",
	} {
		v := mustParseConfigView(t, config.ScopeLocal, raw)
		if _, err := cfgstores.TranslateConfigEditOptions(v, 1); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateConfigEditOptions(%q) err = %v, want ErrInvalidConfig", raw, err)
		}
	}

	for _, raw := range []string{
		"[core]\n\tfilesRefLockTimeout = -1\n",
		"[core]\n\tpackedRefsTimeout = -1\n",
		"[core]\n\tlockfilePid = invalid-bool\n",
		"[core]\n\tpreferSymlinkRefs = invalid-bool\n",
		"[reftable]\n\tlockTimeout = -1\n",
		"[reftable]\n\tblockSize = 16777216\n",
		"[reftable]\n\tblockSize = -1\n",
		"[reftable]\n\trestartInterval = 65536\n",
		"[reftable]\n\tgeometricFactor = 256\n",
	} {
		v := mustParseConfigView(t, config.ScopeLocal, raw)
		if _, _, err := cfgstores.TranslateReferenceStoreOptions(v, fixedClock, 1); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateReferenceStoreOptions(%q) err = %v, want ErrInvalidConfig", raw, err)
		}
	}

	badPackIdxView := mustParseConfigView(t, config.ScopeLocal, "[pack]\n\tindexVersion = 3\n")
	if _, err := cfgstores.TranslateObjectStoreOptions(badPackIdxView, objClock, lockfile.PIDLockOptions{}); !errors.Is(err, pack.ErrInvalidOptions) {
		t.Fatalf("TranslateObjectStoreOptions(pack.indexVersion=3) err = %v, want pack.ErrInvalidOptions", err)
	}

	// 7. Commit-graph, bitmap, and multi-pack-index wiring in TranslateObjectStoreOptions.
	defObjBundle, err := cfgstores.TranslateObjectStoreOptions(nil, objClock, lockfile.PIDLockOptions{})
	if err != nil {
		t.Fatalf("TranslateObjectStoreOptions(nil): %v", err)
	}
	if !defObjBundle.GitDir.ReadCommitGraph ||
		!defObjBundle.GitDir.ReadBitmaps ||
		defObjBundle.GitDir.DisableMultiPackIndex ||
		!defObjBundle.MultiPackIndex ||
		defObjBundle.GitDir.CommitGraph != gitdir.DefaultCommitGraphOptions() ||
		defObjBundle.GitDir.Bitmap != gitdir.DefaultBitmapOptions() {
		t.Fatalf("unexpected default accelerator options in ObjectStoreBundle: %+v", defObjBundle)
	}

	accelView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	commitGraph = false
	multiPackIndex = false
[commitGraph]
	generationVersion = 1
	changedPathsVersion = 2
[feature]
	experimental = true
[pack]
	useBitmaps = false
`)
	accelBundle, err := cfgstores.TranslateObjectStoreOptions(accelView, objClock, lockfile.PIDLockOptions{})
	if err != nil {
		t.Fatalf("TranslateObjectStoreOptions(accelView): %v", err)
	}
	if accelBundle.GitDir.ReadCommitGraph ||
		accelBundle.GitDir.ReadBitmaps ||
		!accelBundle.GitDir.DisableMultiPackIndex ||
		accelBundle.MultiPackIndex ||
		accelBundle.GitDir.CommitGraph.Trust != commitgraph.TrustNativeChecksum ||
		accelBundle.GitDir.CommitGraph.Damage != commitgraph.DamageFallback ||
		accelBundle.GitDir.CommitGraph.BloomVersion != commitgraph.BloomVersion2 ||
		accelBundle.GitDir.CommitGraph.DisableBloom ||
		!accelBundle.GitDir.CommitGraph.DisableCorrectedDate ||
		accelBundle.GitDir.Bitmap.Trust != bitmap.TrustNativeChecksum ||
		accelBundle.GitDir.Bitmap.Damage != bitmap.DamageFallback ||
		!accelBundle.GitDir.Bitmap.BoundaryTraversal {
		t.Fatalf("unexpected accelBundle.GitDir = %+v", accelBundle.GitDir)
	}

	for _, badAccel := range []string{
		"[commitGraph]\n\tgenerationVersion = 3\n",
		"[pack]\n\tuseBitmaps = bogus\n",
		"[core]\n\tmultiPackIndex = bogus\n",
	} {
		if _, err := cfgstores.TranslateObjectStoreOptions(mustParseConfigView(t, config.ScopeLocal, badAccel), objClock, lockfile.PIDLockOptions{}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateObjectStoreOptions(%q) = %v, want ErrInvalidConfig", badAccel, err)
		}
	}
}

func TestTranslateStoreOptionsProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-lock-timeout",
		"REQ-config-lock-pid",
		"REQ-config-isolated-reads",
		"REQ-host-nothing-ambient",
	)

	fixedNow := time.Unix(1700000000, 0).UTC()
	clock := func() time.Time { return fixedNow }
	objClock := object.ClockFunc(clock)

	rapid.Check(t, func(rt *rapid.T) {
		cfgLockMS := rapid.IntRange(-10, 5000).Draw(rt, "cfgLockMS")
		lockPID := rapid.Bool().Draw(rt, "lockPID")
		readRev := rapid.Bool().Draw(rt, "readRev")
		readCG := rapid.Bool().Draw(rt, "readCG")
		readBM := rapid.Bool().Draw(rt, "readBM")
		useMIDX := rapid.Bool().Draw(rt, "useMIDX")
		boundary := rapid.Bool().Draw(rt, "boundary")
		withPIDLock := rapid.Bool().Draw(rt, "withPIDLock")
		pid := rapid.IntRange(1, 99999).Draw(rt, "pid")

		raw := fmt.Sprintf("[core]\n\tconfigLockTimeout = %d\n\tlockfilePid = %v\n\tcommitGraph = %v\n\tmultiPackIndex = %v\n[pack]\n\treadReverseIndex = %v\n\tuseBitmaps = %v\n\tuseBitmapBoundaryTraversal = %v\n",
			cfgLockMS, lockPID, readCG, useMIDX, readRev, readBM, boundary)
		view := mustParseConfigView(rt, config.ScopeLocal, raw)

		editOpts, editErr := cfgstores.TranslateConfigEditOptions(view, pid)
		if cfgLockMS < 0 {
			if !errors.Is(editErr, config.ErrInvalidConfig) {
				rt.Fatalf("cfgLockMS=%d editErr=%v, want ErrInvalidConfig", cfgLockMS, editErr)
			}
		} else {
			if editErr != nil {
				rt.Fatalf("TranslateConfigEditOptions: %v", editErr)
			}
			if editOpts.WaitBound != time.Duration(cfgLockMS)*time.Millisecond || editOpts.LockfilePID != lockPID || editOpts.PID != pid {
				rt.Fatalf("unexpected editOpts = %+v", editOpts)
			}
		}

		var pidOpts lockfile.PIDLockOptions
		if withPIDLock {
			pidOpts = lockfile.PIDLockOptions{PID: pid, Hostname: "node"}
		}
		bundle, err := cfgstores.TranslateObjectStoreOptions(view, objClock, pidOpts)
		if err != nil {
			rt.Fatalf("TranslateObjectStoreOptions: %v", err)
		}
		if bundle.Pack.ReadReverseIndex != readRev || bundle.GitDir.ReadReverseIndex != readRev {
			rt.Fatalf("ReadReverseIndex mismatch: %+v", bundle)
		}
		if bundle.GitDir.ReadCommitGraph != readCG ||
			bundle.GitDir.ReadBitmaps != readBM ||
			bundle.GitDir.DisableMultiPackIndex != !useMIDX ||
			bundle.MultiPackIndex != useMIDX ||
			bundle.GitDir.Bitmap.BoundaryTraversal != boundary {
			rt.Fatalf("accelerator bundle mismatch: %+v", bundle)
		}
		if !withPIDLock {
			if bundle.GitDir.PIDLock.PID != 0 || bundle.GitDir.PIDLock.IsProcessAlive != nil || bundle.GitDir.PIDLock.Now != nil {
				rt.Fatalf("isolated PIDLockOptions mutated: %+v", bundle.GitDir.PIDLock)
			}
		} else {
			if bundle.GitDir.PIDLock.PID != pid || bundle.GitDir.PIDLock.Hostname != "node" || bundle.GitDir.PIDLock.Now == nil {
				rt.Fatalf("explicit PIDLockOptions not preserved: %+v", bundle.GitDir.PIDLock)
			}
		}
	})
}
