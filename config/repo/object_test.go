package repo_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubAbbrevPrefixResolver struct {
	id  object.ID
	err error
}

func (s stubAbbrevPrefixResolver) ResolvePrefix(_ context.Context, _ string) (object.ID, error) {
	return s.id, s.err
}

func TestTranslateSharedRepository(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-shared-translation",
		"REQ-config-core",
		"REQ-config-typed-options",
		"REQ-host-core-resolved",
	)

	if perm, orig, err := repo.TranslateSharedRepository(nil); err != nil || orig != nil || perm.Kind != fsio.SharedPermUmask {
		t.Fatalf("TranslateSharedRepository(nil) = (%+v, %+v, %v)", perm, orig, err)
	}

	cases := []struct {
		raw      string
		wantKind fsio.SharedPermKind
		wantMode fs.FileMode
		wantErr  error
	}{
		{raw: "[core]\n\tsharedRepository = umask\n", wantKind: fsio.SharedPermUmask},
		{raw: "[core]\n\tsharedRepository = false\n", wantKind: fsio.SharedPermUmask},
		{raw: "[core]\n\tsharedRepository = 0\n", wantKind: fsio.SharedPermUmask},
		{raw: "[core]\n\tsharedRepository =\n", wantKind: fsio.SharedPermUmask},
		{raw: "[core]\n\tsharedRepository = group\n", wantKind: fsio.SharedPermGroup},
		{raw: "[core]\n\tsharedRepository = true\n", wantKind: fsio.SharedPermGroup},
		{raw: "[core]\n\tsharedRepository\n", wantKind: fsio.SharedPermGroup},
		{raw: "[core]\n\tsharedRepository = 1\n", wantKind: fsio.SharedPermGroup},
		{raw: "[core]\n\tsharedRepository = all\n", wantKind: fsio.SharedPermEverybody},
		{raw: "[core]\n\tsharedRepository = world\n", wantKind: fsio.SharedPermEverybody},
		{raw: "[core]\n\tsharedRepository = everybody\n", wantKind: fsio.SharedPermEverybody},
		{raw: "[core]\n\tsharedRepository = 2\n", wantKind: fsio.SharedPermEverybody},
		{raw: "[core]\n\tsharedRepository = 0640\n", wantKind: fsio.SharedPermExact, wantMode: 0o640},
		{raw: "[core]\n\tsharedRepository = 0666\n", wantKind: fsio.SharedPermExact, wantMode: 0o666},
		{raw: "[core]\n\tsharedRepository = 0775\n", wantKind: fsio.SharedPermExact, wantMode: 0o664},
		{raw: "[core]\n\tsharedRepository = 0444\n", wantErr: config.ErrInvalidConfig},
		{raw: "[core]\n\tsharedRepository = 0200\n", wantErr: config.ErrInvalidConfig},
		{raw: "[core]\n\tsharedRepository = 01600\n", wantErr: config.ErrInvalidConfig},
		{raw: "[core]\n\tsharedRepository = invalid-perm\n", wantErr: config.ErrInvalidConfig},
	}

	for _, tc := range cases {
		view := mustParseConfigView(t, config.ScopeLocal, tc.raw)
		perm, origin, err := repo.TranslateSharedRepository(view)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("TranslateSharedRepository(%q) err = %v, want %v", tc.raw, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("TranslateSharedRepository(%q) unexpected err: %v", tc.raw, err)
		}
		if origin == nil || origin.Name != "test.cfg" {
			t.Fatalf("TranslateSharedRepository(%q) origin = %+v", tc.raw, origin)
		}
		if perm.Kind != tc.wantKind || perm.Mode != tc.wantMode {
			t.Fatalf("TranslateSharedRepository(%q) = %+v, want Kind=%v Mode=%o", tc.raw, perm, tc.wantKind, tc.wantMode)
		}
	}
}

func TestTranslateDurabilityCreationMemoryAndReverseIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-durability-translation",
		"REQ-config-creation-translation",
		"REQ-config-memory-translation",
		"REQ-config-index-version-choice",
		"REQ-config-reverse-read-choice",
		"REQ-config-compat-format",
		"REQ-config-expiry-shared",
		"REQ-config-core",
		"REQ-config-typed-options",
		"REQ-host-core-resolved",
	)

	// 1. Durability translation (REQ-config-durability-translation).
	defDur, err := repo.TranslateDurability(nil)
	if err != nil || defDur.Method != repo.FsyncMethodFsync || defDur.Components != repo.FsyncComponentsPlatformDefault {
		t.Fatalf("TranslateDurability(nil) = %+v, err=%v", defDur, err)
	}
	durView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	fsync = none,pack,reference,-pack
	fsyncMethod = writeout-only
	fsyncObjectFiles = true
`)
	dur, err := repo.TranslateDurability(durView)
	if err != nil {
		t.Fatalf("TranslateDurability: %v", err)
	}
	if dur.Method != repo.FsyncMethodWriteoutOnly {
		t.Fatalf("dur.Method = %q, want writeout-only", dur.Method)
	}
	if dur.Has(repo.FsyncComponentPack) || !dur.Has(repo.FsyncComponentReference) || !dur.Has(repo.FsyncComponentLooseObject) {
		t.Fatalf("unexpected dur.Components: %b", dur.Components)
	}
	batchView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	fsync = ,-,all,-loose-object,unknown-comp
	fsyncMethod = batch
	fsyncObjectFiles = false
`)
	durBatch, err := repo.TranslateDurability(batchView)
	if err != nil || durBatch.Method != repo.FsyncMethodBatch || durBatch.Has(repo.FsyncComponentLooseObject) || !durBatch.Has(repo.FsyncComponentIndex) {
		t.Fatalf("TranslateDurability(batch) = %+v, err=%v", durBatch, err)
	}
	for _, tc := range []struct {
		token string
		want  repo.FsyncComponent
	}{
		{token: "loose-object", want: repo.FsyncComponentLooseObject},
		{token: "pack", want: repo.FsyncComponentPack},
		{token: "pack-metadata", want: repo.FsyncComponentPackMetadata},
		{token: "commit-graph", want: repo.FsyncComponentCommitGraph},
		{token: "index", want: repo.FsyncComponentIndex},
		{token: "objects", want: repo.FsyncComponentsObjects},
		{token: "reference", want: repo.FsyncComponentReference},
		{token: "derived-metadata", want: repo.FsyncComponentsDerivedMetadata},
		{token: "committed", want: repo.FsyncComponentsCommitted},
		{token: "added", want: repo.FsyncComponentsAdded},
		{token: "all", want: repo.FsyncComponentsAll},
	} {
		v := mustParseConfigView(t, config.ScopeLocal, fmt.Sprintf("[core]\n\tfsync = none,%s\n\tfsyncMethod = fsync\n", tc.token))
		d, err := repo.TranslateDurability(v)
		if err != nil || d.Components != tc.want || d.Method != repo.FsyncMethodFsync {
			t.Fatalf("TranslateDurability(none,%s) = %+v, err=%v, want %b", tc.token, d, err, tc.want)
		}
	}
	for _, badDur := range []string{
		"[core]\n\tfsync\n",
		"[core]\n\tfsyncMethod\n",
		"[core]\n\tfsyncObjectFiles = invalid-bool\n",
	} {
		if _, dErr := repo.TranslateDurability(mustParseConfigView(t, config.ScopeLocal, badDur)); !errors.Is(dErr, config.ErrInvalidConfig) {
			t.Fatalf("TranslateDurability(%q) err = %v, want ErrInvalidConfig", badDur, dErr)
		}
	}

	// 2. Object creation mode (REQ-config-creation-translation).
	if defMode, orig, err := repo.TranslateObjectCreationMode(nil); err != nil || orig != nil || defMode != repo.ObjectCreateLink {
		t.Fatalf("TranslateObjectCreationMode(nil) = (%q, %+v, %v)", defMode, orig, err)
	}
	for _, mode := range []string{"link", "rename"} {
		v := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tcreateObject = "+mode+"\n")
		got, orig, err := repo.TranslateObjectCreationMode(v)
		if err != nil || orig == nil || string(got) != mode {
			t.Fatalf("TranslateObjectCreationMode(%q) = (%q, %+v, %v)", mode, got, orig, err)
		}
	}
	for _, badCreate := range []string{
		"[core]\n\tcreateObject = copy\n",
		"[core]\n\tcreateObject\n",
	} {
		if _, _, err := repo.TranslateObjectCreationMode(mustParseConfigView(t, config.ScopeLocal, badCreate)); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateObjectCreationMode(%q) err = %v, want ErrInvalidConfig", badCreate, err)
		}
	}

	// 3. Memory limits (REQ-config-memory-translation): defaults 1 GiB, 32 TiB, 96 MiB, and unit suffixes.
	defMem, err := repo.TranslatePackMemoryLimits(nil)
	if err != nil || defMem.PackedGitWindowSize != (1<<30) || defMem.PackedGitLimit != (32<<40) || defMem.DeltaBaseCacheLimit != (96<<20) {
		t.Fatalf("TranslatePackMemoryLimits(nil) = %+v, err=%v", defMem, err)
	}
	customMemView := mustParseConfigView(t, config.ScopeLocal, `
[core]
	packedGitWindowSize = 64m
	packedGitLimit = 4g
	deltaBaseCacheLimit = 128k
`)
	customMem, err := repo.TranslatePackMemoryLimits(customMemView)
	if err != nil || customMem.PackedGitWindowSize != (64<<20) || customMem.PackedGitLimit != (4<<30) || customMem.DeltaBaseCacheLimit != (128<<10) {
		t.Fatalf("TranslatePackMemoryLimits(custom) = %+v, err=%v", customMem, err)
	}
	for _, badMem := range []string{
		"[core]\n\tpackedGitWindowSize = -1\n",
		"[core]\n\tpackedGitLimit = -1\n",
		"[core]\n\tdeltaBaseCacheLimit = bogus\n",
	} {
		if _, mErr := repo.TranslatePackMemoryLimits(mustParseConfigView(t, config.ScopeLocal, badMem)); !errors.Is(mErr, config.ErrInvalidConfig) {
			t.Fatalf("TranslatePackMemoryLimits(%q) err = %v, want ErrInvalidConfig", badMem, mErr)
		}
	}

	// 4. Pack index version choice (REQ-config-index-version-choice).
	choiceDefault, err := repo.TranslatePackIndexVersion(nil)
	if err != nil || choiceDefault.Version != 2 {
		t.Fatalf("TranslatePackIndexVersion(nil) = %+v, err=%v", choiceDefault, err)
	}
	idxV1View := mustParseConfigView(t, config.ScopeLocal, "[pack]\n\tindexVersion = 1\n")
	choice1, err := repo.TranslatePackIndexVersion(idxV1View)
	if err != nil || choice1.Version != 2 {
		t.Fatalf("TranslatePackIndexVersion(1) = %+v, err=%v", choice1, err)
	}
	idxV2View := mustParseConfigView(t, config.ScopeLocal, "[pack]\n\tindexVersion = 2\n")
	choice2, err := repo.TranslatePackIndexVersion(idxV2View)
	if err != nil || choice2.Version != 2 {
		t.Fatalf("TranslatePackIndexVersion(2) = %+v, err=%v", choice2, err)
	}
	for _, badIdx := range []string{
		"[pack]\n\tindexVersion = 3\n",
		"[pack]\n\tindexVersion = 0\n",
		"[pack]\n\tindexVersion = bogus\n",
	} {
		if _, err := repo.TranslatePackIndexVersion(mustParseConfigView(t, config.ScopeLocal, badIdx)); !errors.Is(err, pack.ErrInvalidOptions) {
			t.Fatalf("TranslatePackIndexVersion(%q) err = %v, want ErrInvalidPackOptions", badIdx, err)
		}
	}

	// 5. Reverse index read choice (REQ-config-reverse-read-choice).
	if readRev, orig, err := repo.TranslateReadReverseIndex(nil); err != nil || orig != nil || !readRev {
		t.Fatalf("TranslateReadReverseIndex(nil) = (%v, %+v, %v)", readRev, orig, err)
	}
	revFalseView := mustParseConfigView(t, config.ScopeLocal, "[pack]\n\treadReverseIndex = false\n")
	if readRev, orig, err := repo.TranslateReadReverseIndex(revFalseView); err != nil || orig == nil || readRev {
		t.Fatalf("TranslateReadReverseIndex(false) = (%v, %+v, %v)", readRev, orig, err)
	}
	if _, _, err := repo.TranslateReadReverseIndex(mustParseConfigView(t, config.ScopeLocal, "[pack]\n\treadReverseIndex = bogus\n")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateReadReverseIndex(bogus) err = %v, want ErrInvalidConfig", err)
	}

	// 6. Compatibility hash format validation (REQ-config-compat-format).
	if fmtOut, enabled, err := repo.ValidateCompatObjectFormat(0, object.SHA1, nil); err != nil || enabled || fmtOut != object.FormatUnset {
		t.Fatalf("ValidateCompatObjectFormat(nil) = (%v, %v, %v)", fmtOut, enabled, err)
	}
	sha256Entry := &config.Entry{
		Key:    config.MustNewKey("extensions", "", "compatObjectFormat"),
		Value:  "sha256",
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config", Line: 7},
	}
	if fmtOut, enabled, err := repo.ValidateCompatObjectFormat(1, object.SHA1, sha256Entry); err != nil || !enabled || fmtOut != object.SHA256 {
		t.Fatalf("ValidateCompatObjectFormat(v1, sha1, sha256) = (%v, %v, %v)", fmtOut, enabled, err)
	}
	_, _, err = repo.ValidateCompatObjectFormat(0, object.SHA1, sha256Entry)
	var unsup *repository.UnsupportedFormatError
	if !errors.Is(err, repository.ErrUnsupportedFormat) || !errors.As(err, &unsup) ||
		unsup.Declaration != "extensions.compatObjectFormat" || unsup.Location != ".git/config" || unsup.Line != 7 {
		t.Fatalf("ValidateCompatObjectFormat(v0) err = %v (%+v), want UnsupportedFormatError", err, unsup)
	}
	for _, badCompat := range []*config.Entry{
		{Key: config.MustNewKey("extensions", "", "compatObjectFormat"), Valueless: true},
		{Key: config.MustNewKey("extensions", "", "compatObjectFormat"), Value: "   "},
		{Key: config.MustNewKey("extensions", "", "compatObjectFormat"), Value: "md5"},
		{Key: config.MustNewKey("extensions", "", "compatObjectFormat"), Value: "sha1"},
	} {
		if _, _, cErr := repo.ValidateCompatObjectFormat(1, object.SHA1, badCompat); !errors.Is(cErr, repository.ErrUnsupportedFormat) {
			t.Fatalf("ValidateCompatObjectFormat(%+v) err = %v, want ErrUnsupportedFormat", badCompat, cErr)
		}
	}
	sha1CompatEntry := &config.Entry{
		Key:   config.MustNewKey("extensions", "", "compatObjectFormat"),
		Value: "sha1",
	}
	if _, _, err := repo.ValidateCompatObjectFormat(1, object.FormatUnset, sha1CompatEntry); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("ValidateCompatObjectFormat(FormatUnset) err = %v, want ErrUnsupportedFormat", err)
	}

	// 7. GC expiry translation (REQ-config-expiry-shared): never-expire maps WorktreePruneTime to epoch 0.
	now := time.Unix(1700000000, 0).UTC()
	if _, err := repo.TranslateGCExpiry(nil, time.Time{}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateGCExpiry(nil, zero) err = %v, want ErrInvalidConfig", err)
	}
	defGC, err := repo.TranslateGCExpiry(nil, now)
	if err != nil || defGC.PruneExpire.Unix != 1698790400 || defGC.LogExpiry.Unix != 1699913600 {
		t.Fatalf("TranslateGCExpiry(nil) = %+v, err=%v", defGC, err)
	}
	gcView := mustParseConfigView(t, config.ScopeLocal, `
[gc]
	pruneExpire = 2.weeks.ago
	worktreePruneExpire = never
	logExpiry = now
`)
	gcExp, err := repo.TranslateGCExpiry(gcView, now)
	if err != nil {
		t.Fatalf("TranslateGCExpiry: %v", err)
	}
	if gcExp.PruneExpire.Unix != 1698790400 {
		t.Fatalf("PruneExpire.Unix = %d, want 1698790400", gcExp.PruneExpire.Unix)
	}
	if gcExp.WorktreePruneExpire.Kind != gitdate.ExpiryNever || !gcExp.WorktreePruneTime.Equal(time.Unix(0, 0).UTC()) {
		t.Fatalf("WorktreePruneExpire = %+v, WorktreePruneTime = %v, want epoch 0", gcExp.WorktreePruneExpire, gcExp.WorktreePruneTime)
	}
	if gcExp.LogExpiry.Kind != gitdate.ExpiryAll {
		t.Fatalf("LogExpiry = %+v, want ExpiryAll", gcExp.LogExpiry)
	}
	for _, allWord := range []string{"now", "all"} {
		gcAllView := mustParseConfigView(t, config.ScopeLocal, "[gc]\n\tworktreePruneExpire = "+allWord+"\n")
		gcAll, aErr := repo.TranslateGCExpiry(gcAllView, now)
		if aErr != nil {
			t.Fatalf("TranslateGCExpiry(%q): %v", allWord, aErr)
		}
		if gcAll.WorktreePruneExpire.Kind != gitdate.ExpiryAll || !gcAll.WorktreePruneTime.After(now) {
			t.Fatalf("TranslateGCExpiry(%q) WorktreePruneTime = %v, want > %v (no overflow)", allWord, gcAll.WorktreePruneTime, now)
		}
	}
	for _, badGC := range []string{
		"[gc]\n\tpruneExpire = bogus\n",
		"[gc]\n\tworktreePruneExpire = bogus\n",
		"[gc]\n\tlogExpiry = bogus\n",
	} {
		if _, gErr := repo.TranslateGCExpiry(mustParseConfigView(t, config.ScopeLocal, badGC), now); !errors.Is(gErr, config.ErrInvalidConfig) {
			t.Fatalf("TranslateGCExpiry(%q) err = %v, want ErrInvalidConfig", badGC, gErr)
		}
	}

	// 8. ParseFsckSeverity accepts exact "error", "warn", and "ignore" and rejects "warning".
	for _, tc := range []struct {
		raw    string
		want   check.Severity
		wantOK bool
	}{
		{raw: "warn", want: check.SeverityWarning, wantOK: true},
		{raw: "WARN", wantOK: false},
		{raw: "warning", wantOK: false},
		{raw: "error", want: check.SeverityError, wantOK: true},
		{raw: "ERROR", wantOK: false},
		{raw: "ignore", want: check.SeverityIgnore, wantOK: true},
		{raw: "IGNORE", wantOK: false},
		{raw: "", wantOK: false},
		{raw: "fatal", wantOK: false},
	} {
		got, ok := repo.ParseFsckSeverity(tc.raw)
		if ok != tc.wantOK || (ok && got != tc.want) {
			t.Fatalf("ParseFsckSeverity(%q) = (%v, %v), want (%v, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestTranslatePackIslands(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-typed-options")

	// 1. Nil and empty views yield zero rules and HasCoreIsland=false.
	nilCfg, err := repo.TranslatePackIslands(nil)
	if err != nil || len(nilCfg.Rules) != 0 || nilCfg.HasCoreIsland || nilCfg.CoreIsland != "" {
		t.Fatalf("TranslatePackIslands(nil) = (%+v, %v), want empty", nilCfg, err)
	}
	emptyView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tbare = true\n")
	emptyCfg, err := repo.TranslatePackIslands(emptyView)
	if err != nil || len(emptyCfg.Rules) != 0 || emptyCfg.HasCoreIsland || emptyCfg.CoreIsland != "" {
		t.Fatalf("TranslatePackIslands(empty) = (%+v, %v), want empty", emptyCfg, err)
	}

	// 2. Multi-valued pack.island left-anchors "" -> "^" and unanchored patterns while keeping "^"-prefixed patterns intact;
	//    pack.islandCore uses last-value-wins and preserves empty string "".
	view := mustParseConfigView(t, config.ScopeLocal, `
[pack]
	island =
	island = refs/heads/(.*)
	island = ^refs/tags/(.*)
	islandCore = ignored-earlier
	islandCore =
`)
	got, err := repo.TranslatePackIslands(view)
	if err != nil {
		t.Fatalf("TranslatePackIslands: %v", err)
	}
	wantRules := []island.Rule{
		{Pattern: "^", Origin: "pack.island"},
		{Pattern: "^refs/heads/(.*)", Origin: "pack.island"},
		{Pattern: "^refs/tags/(.*)", Origin: "pack.island"},
	}
	if len(got.Rules) != len(wantRules) {
		t.Fatalf("Rules = %+v, want %+v", got.Rules, wantRules)
	}
	for i := range wantRules {
		if got.Rules[i] != wantRules[i] {
			t.Fatalf("Rules[%d] = %+v, want %+v", i, got.Rules[i], wantRules[i])
		}
	}
	if !got.HasCoreIsland || got.CoreIsland != "" {
		t.Fatalf("CoreIsland = (%q, %v), want (\"\", true)", got.CoreIsland, got.HasCoreIsland)
	}

	// 3. Explicit non-empty CoreIsland.
	coreView := mustParseConfigView(t, config.ScopeLocal, `
[pack]
	island = refs/remotes/([^/]+)/heads/.*
	islandCore = origin
`)
	gotCore, err := repo.TranslatePackIslands(coreView)
	if err != nil {
		t.Fatalf("TranslatePackIslands(core): %v", err)
	}
	if len(gotCore.Rules) != 1 || gotCore.Rules[0].Pattern != "^refs/remotes/([^/]+)/heads/.*" {
		t.Fatalf("gotCore.Rules = %+v", gotCore.Rules)
	}
	if !gotCore.HasCoreIsland || gotCore.CoreIsland != "origin" {
		t.Fatalf("gotCore.CoreIsland = (%q, %v), want (\"origin\", true)", gotCore.CoreIsland, gotCore.HasCoreIsland)
	}

	// 4. Valueless pack.island and valueless pack.islandCore (even when overridden later) fail with ErrInvalidConfig (*config.ConversionError).
	for _, raw := range []string{
		"[pack]\n\tisland\n",
		"[pack]\n\tislandCore\n",
		"[pack]\n\tislandCore\n\tislandCore = later\n",
	} {
		badView := mustParseConfigView(t, config.ScopeLocal, raw)
		_, err := repo.TranslatePackIslands(badView)
		var convErr *config.ConversionError
		if !errors.Is(err, config.ErrInvalidConfig) || !errors.As(err, &convErr) {
			t.Fatalf("TranslatePackIslands(%q) err = %v, want config.ErrInvalidConfig (*ConversionError)", raw, err)
		}
	}
}

func TestTranslateAbbrevConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-abbrev-config",
		"REQ-config-typed-options",
	)

	sampleID, _ := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	resolver := stubAbbrevPrefixResolver{id: sampleID}
	ctx := context.Background()

	// 1. Default omitted -> auto abbreviator (unset format defaults to SHA-1).
	abbr, effLen, orig, err := repo.TranslateAbbrevConfig(nil, resolver, 100, object.FormatUnset)
	if err != nil || orig != nil || effLen != -1 {
		t.Fatalf("default TranslateAbbrevConfig: len=%d orig=%v err=%v", effLen, orig, err)
	}
	s, err := abbr.AbbreviateID(ctx, sampleID)
	if err != nil || len(s) != 7 {
		t.Fatalf("default abbreviate = %q (len %d), err=%v", s, len(s), err)
	}

	// 2. `core.abbrev = no` and `core.abbrev = 0` -> full 40-char hex (64-char for SHA-256).
	for _, raw := range []string{"[core]\n\tabbrev = no\n", "[core]\n\tabbrev = 0\n"} {
		noView := mustParseConfigView(t, config.ScopeLocal, raw)
		abbrNo, effNo, origNo, err := repo.TranslateAbbrevConfig(noView, resolver, 100, object.SHA1)
		if err != nil || origNo == nil || effNo != 40 {
			t.Fatalf("%q: len=%d orig=%v err=%v", raw, effNo, origNo, err)
		}
		sNo, err := abbrNo.AbbreviateID(ctx, sampleID)
		if err != nil || len(sNo) != 40 {
			t.Fatalf("%q abbreviate len=%d, want 40", raw, len(sNo))
		}
		_, effNo256, _, err := repo.TranslateAbbrevConfig(noView, resolver, 100, object.SHA256)
		if err != nil || effNo256 != 64 {
			t.Fatalf("%q SHA-256 effLen=%d, err=%v, want 64", raw, effNo256, err)
		}
	}

	// 3. `core.abbrev = auto` and `core.abbrev = 10` -> 10-char prefix.
	autoView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tabbrev = auto\n")
	_, effAuto, origAuto, err := repo.TranslateAbbrevConfig(autoView, resolver, 100, object.SHA1)
	if err != nil || origAuto == nil || effAuto != -1 {
		t.Fatalf("core.abbrev=auto: len=%d orig=%v err=%v", effAuto, origAuto, err)
	}

	tenView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tabbrev = 10\n")
	abbr10, eff10, _, err := repo.TranslateAbbrevConfig(tenView, resolver, 100, object.SHA1)
	if err != nil || eff10 != 10 {
		t.Fatalf("core.abbrev=10: len=%d err=%v", eff10, err)
	}
	s10, _ := abbr10.AbbreviateID(ctx, sampleID)
	if len(s10) != 10 {
		t.Fatalf("len(s10) = %d, want 10", len(s10))
	}

	// Out-of-range or invalid config values fail.
	for _, raw := range []string{
		"[core]\n\tabbrev = 3\n",
		"[core]\n\tabbrev = 41\n",
		"[core]\n\tabbrev\n",
		"[core]\n\tabbrev = bogus\n",
	} {
		v := mustParseConfigView(t, config.ScopeLocal, raw)
		_, _, _, cErr := repo.TranslateAbbrevConfig(v, resolver, 100, object.SHA1)
		if !errors.Is(cErr, config.ErrInvalidConfig) {
			t.Fatalf("raw %q expected ErrInvalidConfig, got %v", raw, cErr)
		}
	}
}

func TestRapidTranslatePackIslands(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		rawPatterns := rapid.SliceOfN(rapid.StringMatching(`(?:\^){0,2}[a-z0-9/().*]{0,20}`), 0, 6).Draw(rt, "patterns")
		coreValues := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9-]{0,10}`), 0, 4).Draw(rt, "cores")

		var sb strings.Builder
		sb.WriteString("[pack]\n")
		for _, p := range rawPatterns {
			fmt.Fprintf(&sb, "\tisland = %q\n", p)
		}
		for _, c := range coreValues {
			fmt.Fprintf(&sb, "\tislandCore = %q\n", c)
		}

		src, err := config.Parse([]byte(sb.String()), config.Origin{
			Scope: config.ScopeLocal,
			Kind:  config.OriginKindFile,
			Name:  "test.cfg",
		})
		if err != nil {
			rt.Fatalf("Parse: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		got, err := repo.TranslatePackIslands(&view)
		if err != nil {
			rt.Fatalf("TranslatePackIslands: %v", err)
		}
		if len(got.Rules) != len(rawPatterns) {
			rt.Fatalf("len(Rules) = %d, want %d", len(got.Rules), len(rawPatterns))
		}
		for i, p := range rawPatterns {
			want := p
			if !strings.HasPrefix(want, "^") {
				want = "^" + want
			}
			if got.Rules[i].Pattern != want || got.Rules[i].Prefix != "" || got.Rules[i].Origin != "pack.island" {
				rt.Fatalf("Rules[%d] = %+v, want Pattern=%q Prefix=\"\" Origin=\"pack.island\"", i, got.Rules[i], want)
			}
		}
		if len(coreValues) == 0 {
			if got.HasCoreIsland || got.CoreIsland != "" {
				rt.Fatalf("CoreIsland = (%q, %v), want (\"\", false)", got.CoreIsland, got.HasCoreIsland)
			}
		} else {
			wantCore := coreValues[len(coreValues)-1]
			if !got.HasCoreIsland || got.CoreIsland != wantCore {
				rt.Fatalf("CoreIsland = (%q, %v), want (%q, true)", got.CoreIsland, got.HasCoreIsland, wantCore)
			}
		}
	})
}

func TestRapidTranslateObjectOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-shared-translation",
		"REQ-config-durability-translation",
		"REQ-config-creation-translation",
		"REQ-config-memory-translation",
		"REQ-config-reverse-read-choice",
		"REQ-patch-abbrev-config",
	)

	sampleID, _ := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	resolver := stubAbbrevPrefixResolver{id: sampleID}

	rapid.Check(t, func(rt *rapid.T) {
		groupR := rapid.IntRange(0, 7).Draw(rt, "groupPerm")
		otherR := rapid.IntRange(0, 7).Draw(rt, "otherPerm")
		octalPerm := 0o600 | (groupR << 3) | otherR
		createMode := rapid.SampledFrom([]string{"link", "rename"}).Draw(rt, "createMode")
		fsyncMethod := rapid.SampledFrom([]repo.FsyncMethod{
			repo.FsyncMethodFsync,
			repo.FsyncMethodWriteoutOnly,
			repo.FsyncMethodBatch,
		}).Draw(rt, "fsyncMethod")
		fsyncObjFiles := rapid.Bool().Draw(rt, "fsyncObjFiles")
		winMiB := rapid.IntRange(1, 2048).Draw(rt, "winMiB")
		limitGiB := rapid.IntRange(1, 64).Draw(rt, "limitGiB")
		cacheKiB := rapid.IntRange(1, 4096).Draw(rt, "cacheKiB")
		readRev := rapid.Bool().Draw(rt, "readRev")
		abbrevLen := rapid.IntRange(object.MinAbbrevLen, 40).Draw(rt, "abbrevLen")

		raw := fmt.Sprintf(
			"[core]\n\tsharedRepository = 0%03o\n\tcreateObject = %s\n\tfsyncMethod = %s\n\tfsyncObjectFiles = %v\n\tpackedGitWindowSize = %dm\n\tpackedGitLimit = %dg\n\tdeltaBaseCacheLimit = %dk\n\tabbrev = %d\n[pack]\n\treadReverseIndex = %v\n",
			octalPerm, createMode, fsyncMethod, fsyncObjFiles, winMiB, limitGiB, cacheKiB, abbrevLen, readRev,
		)
		src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "rapid.cfg"})
		if err != nil {
			rt.Fatalf("Parse: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		perm, _, err := repo.TranslateSharedRepository(&view)
		if err != nil {
			rt.Fatalf("TranslateSharedRepository: %v", err)
		}
		wantMode := fs.FileMode(octalPerm) & 0o666
		if perm.Kind != fsio.SharedPermExact || perm.Mode != wantMode {
			rt.Fatalf("perm = %+v, want Exact(0%03o)", perm, wantMode)
		}

		dur, err := repo.TranslateDurability(&view)
		if err != nil || dur.Method != fsyncMethod || dur.Has(repo.FsyncComponentLooseObject) != fsyncObjFiles {
			rt.Fatalf("TranslateDurability = %+v, err=%v", dur, err)
		}

		cm, _, err := repo.TranslateObjectCreationMode(&view)
		if err != nil || string(cm) != createMode {
			rt.Fatalf("TranslateObjectCreationMode = (%q, %v)", cm, err)
		}

		mem, err := repo.TranslatePackMemoryLimits(&view)
		if err != nil ||
			mem.PackedGitWindowSize != uint64(winMiB)<<20 ||
			mem.PackedGitLimit != uint64(limitGiB)<<30 ||
			mem.DeltaBaseCacheLimit != uint64(cacheKiB)<<10 {
			rt.Fatalf("TranslatePackMemoryLimits = %+v, err=%v", mem, err)
		}

		gotRev, _, err := repo.TranslateReadReverseIndex(&view)
		if err != nil || gotRev != readRev {
			rt.Fatalf("TranslateReadReverseIndex = (%v, %v), want %v", gotRev, err, readRev)
		}

		_, effLen, orig, err := repo.TranslateAbbrevConfig(&view, resolver, 100, object.SHA1)
		if err != nil || orig == nil || effLen != abbrevLen {
			rt.Fatalf("TranslateAbbrevConfig = (len=%d, orig=%v, err=%v), want %d", effLen, orig, err, abbrevLen)
		}
	})
}

func TestTranslateMultiPackIndexObjectWalkAndUseReplaceRefs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-object-walk-depth",
		"REQ-replace-disable",
		"REQ-config-core",
		"REQ-config-typed-options",
	)

	// 1. core.multiPackIndex defaults to true and rejects invalid booleans.
	if useMIDX, orig, err := repo.TranslateMultiPackIndex(nil); err != nil || orig != nil || !useMIDX {
		t.Fatalf("TranslateMultiPackIndex(nil) = (%v, %+v, %v)", useMIDX, orig, err)
	}
	midxFalseView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tmultiPackIndex = false\n")
	if useMIDX, orig, err := repo.TranslateMultiPackIndex(midxFalseView); err != nil || orig == nil || useMIDX {
		t.Fatalf("TranslateMultiPackIndex(false) = (%v, %+v, %v)", useMIDX, orig, err)
	}
	if _, _, err := repo.TranslateMultiPackIndex(mustParseConfigView(t, config.ScopeLocal, "[core]\n\tmultiPackIndex = bogus\n")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateMultiPackIndex(bogus) = %v, want ErrInvalidConfig", err)
	}

	// 2. core.maxTreeDepth (default 2048) and pack.useSparse (default true) (`REQ-object-walk-depth`).
	var zeroWalk repo.ObjectWalkConfig
	if zeroWalk.MaxTreeDepth != 0 || zeroWalk.UseSparse {
		t.Fatalf("expected plain scalar zero values, got %+v", zeroWalk)
	}
	defWalk := repo.DefaultObjectWalkConfig()
	if defWalk.MaxTreeDepth != repo.DefaultMaxTreeDepth || !defWalk.UseSparse {
		t.Fatalf("unexpected DefaultObjectWalkConfig: %+v", defWalk)
	}
	if gotNil, err := repo.TranslateObjectWalkConfig(nil); err != nil || gotNil != defWalk {
		t.Fatalf("TranslateObjectWalkConfig(nil) = (%+v, %v), want (%+v, nil)", gotNil, err, defWalk)
	}

	appliedDef := defWalk.ApplyTo(revision.DefaultObjectWalkOptions())
	if appliedDef.MaxTreeDepth != opt.Of(2048) || appliedDef.Exclusion != revision.ExclusionSparse {
		t.Fatalf("defWalk.ApplyTo(default) = %+v", appliedDef)
	}
	// Explicit caller MaxTreeDepth and ExclusionExact are preserved by ApplyTo.
	appliedExplicit := defWalk.ApplyTo(revision.ObjectWalkOptions{
		MaxTreeDepth: opt.Of(3),
		Exclusion:    revision.ExclusionExact,
	})
	if appliedExplicit.MaxTreeDepth != opt.Of(3) || appliedExplicit.Exclusion != revision.ExclusionExact {
		t.Fatalf("defWalk.ApplyTo(explicit) = %+v", appliedExplicit)
	}

	customWalkView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tmaxTreeDepth = 0\n[pack]\n\tuseSparse = false\n")
	customWalk, err := repo.TranslateObjectWalkConfig(customWalkView)
	if err != nil || customWalk.MaxTreeDepth != 0 || customWalk.UseSparse {
		t.Fatalf("TranslateObjectWalkConfig(custom) = (%+v, %v)", customWalk, err)
	}
	appliedZero := customWalk.ApplyTo(revision.DefaultObjectWalkOptions())
	if appliedZero.MaxTreeDepth != opt.Of(0) || appliedZero.Exclusion != revision.ExclusionPlain {
		t.Fatalf("customWalk.ApplyTo = %+v", appliedZero)
	}
	if err := revision.ValidateObjectWalkOptions(appliedZero); err != nil {
		t.Fatalf("ValidateObjectWalkOptions(appliedZero): %v", err)
	}

	negDepthView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tmaxTreeDepth = -1\n")
	_, negErr := repo.TranslateObjectWalkConfig(negDepthView)
	var convErr *config.ConversionError
	var walkErr *revision.InvalidWalkOptionsError
	if !errors.Is(negErr, config.ErrInvalidConfig) ||
		!errors.Is(negErr, revision.ErrInvalidWalkOptions) ||
		!errors.As(negErr, &convErr) ||
		!errors.As(negErr, &walkErr) ||
		convErr.Origin.Name != "test.cfg" {
		t.Fatalf("TranslateObjectWalkConfig(maxTreeDepth=-1) = %v, want ConversionError wrapping InvalidWalkOptionsError", negErr)
	}
	for _, badRaw := range []string{
		"[core]\n\tmaxTreeDepth = not-an-int\n",
		"[core]\n\tmaxTreeDepth\n",
		"[pack]\n\tuseSparse = not-a-bool\n",
	} {
		if _, err := repo.TranslateObjectWalkConfig(mustParseConfigView(t, config.ScopeLocal, badRaw)); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateObjectWalkConfig(%q) = %v, want ErrInvalidConfig", badRaw, err)
		}
	}

	// 3. core.useReplaceRefs defaults to true and rejects invalid booleans (`REQ-replace-disable`).
	if useRepl, orig, err := repo.TranslateUseReplaceRefs(nil); err != nil || orig != nil || !useRepl {
		t.Fatalf("TranslateUseReplaceRefs(nil) = (%v, %+v, %v)", useRepl, orig, err)
	}
	replFalseView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tuseReplaceRefs = false\n")
	if useRepl, orig, err := repo.TranslateUseReplaceRefs(replFalseView); err != nil || orig == nil || useRepl {
		t.Fatalf("TranslateUseReplaceRefs(false) = (%v, %+v, %v)", useRepl, orig, err)
	}
	if _, _, err := repo.TranslateUseReplaceRefs(mustParseConfigView(t, config.ScopeLocal, "[core]\n\tuseReplaceRefs = bogus\n")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateUseReplaceRefs(bogus) = %v, want ErrInvalidConfig", err)
	}
}

func TestValidateCompatObjectFormatRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-compat-format",
		"REQ-config-identity-error",
	)
	rapid.Check(t, func(rt *rapid.T) {
		version := rapid.IntRange(-2, 4).Draw(rt, "version")
		native := rapid.SampledFrom([]object.Format{object.FormatUnset, object.SHA1, object.SHA256, object.Format(9)}).Draw(rt, "native")
		valueless := rapid.Bool().Draw(rt, "valueless")
		raw := rapid.OneOf(
			rapid.SampledFrom([]string{"sha1", "sha256", "", "   ", "md5", "SHA1"}),
			rapid.StringMatching(`[a-zA-Z0-9 _-]{0,12}`),
		).Draw(rt, "raw")
		line := rapid.IntRange(0, 500).Draw(rt, "line")

		entry := &config.Entry{
			Key:       config.MustNewKey("extensions", "", "compatObjectFormat"),
			Value:     raw,
			Valueless: valueless,
			Origin:    config.Origin{Name: "cfg", Line: line},
		}
		got, enabled, err := repo.ValidateCompatObjectFormat(version, native, entry)
		wantOK := version == 1 &&
			native.Valid() &&
			!valueless &&
			((native == object.SHA1 && raw == "sha256") || (native == object.SHA256 && raw == "sha1"))

		if wantOK {
			if err != nil || !enabled || !got.Valid() || got == native {
				rt.Fatalf("expected valid compat format, got (%v, %v, %v)", got, enabled, err)
			}
		} else {
			if !errors.Is(err, repository.ErrUnsupportedFormat) || enabled || got != object.FormatUnset {
				rt.Fatalf("expected ErrUnsupportedFormat, got (%v, %v, %v)", got, enabled, err)
			}
		}
	})
}
