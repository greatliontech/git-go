package repo_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustParseFsckConfigView(t *testing.T, raw string, origin config.Origin) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), origin)
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func TestTranslateFsckConfigOverridesLargePathnameSkipListAndIsolation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-overrides",
		"REQ-integrity-skip-config",
		"REQ-integrity-config-isolation",
	)
	ctx := context.Background()

	def := repo.DefaultFsckConfig()
	if def.LargePathnameLimit != objpolicy.DefaultLargePathnameLimit || def.HasLargePathnameLimit || !def.MultiPackIndex || !def.CommitGraph {
		t.Fatalf("DefaultFsckConfig() = %+v", def)
	}
	// Plain-scalar zero-value FsckConfig{} must keep LargePathnameLimit == 0 (`Design Law 7`).
	if zeroObj := (repo.FsckConfig{}).ToObjectPolicyOptions(false); zeroObj.LargePathnameLimit != 0 {
		t.Fatalf("zero FsckConfig.ToObjectPolicyOptions LargePathnameLimit = %d, want 0", zeroObj.LargePathnameLimit)
	}

	nilCfg, err := repo.TranslateFsckConfig(ctx, nil, repo.FsckConfigInput{})
	if err != nil || nilCfg.LargePathnameLimit != objpolicy.DefaultLargePathnameLimit {
		t.Fatalf("TranslateFsckConfig(nil) = (%+v, %v)", nilCfg, err)
	}

	id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	id3, _ := object.ParseID(object.SHA1, "abcdef0123456789abcdef0123456789abcdef01")

	memTree := filetree.NewMem(filetree.MemOptions{})
	skipContent := []byte(
		"# Leading comment\n" +
			"\n" +
			"  " + strings.ToUpper(id2.String()) + "   # inline comment\n" +
			id1.String() + "\n" +
			id2.String() + "\n", // duplicate + out-of-order
	)
	if err := memTree.AddFile(ctx, "skip-a.txt", skipContent, filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.AddFile(ctx, "sub/skip-b.txt", []byte(id3.String()+"\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}

	origin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"}
	view := mustParseFsckConfigView(t, `
[receive "fsck"]
	badTimezone = ignore
[receive]
	fsckObjects = true
[fetch "fsck"]
	missingEmail = ignore
[fsck]
	missingAuthor = warn
	GITMODULESPARSE = error
	refMissingNewline = ignore
	nulInHeader = error
	largePathname = warn:2k
	skipList = skip-a.txt
	skipList = :(optional)does-not-exist.txt
	skipList = sub/skip-b.txt
`, origin)

	got, err := repo.TranslateFsckConfig(ctx, view, repo.FsckConfigInput{
		Format:    object.SHA1,
		HostFiles: cfgfile.NewTreeHostFileReader(memTree),
	})
	if err != nil {
		t.Fatalf("TranslateFsckConfig error: %v", err)
	}
	// receive.fsck.* and fetch.fsck.* MUST be strictly isolated (`REQ-integrity-config-isolation`).
	if _, leaked := got.Overrides[objpolicy.CheckBadTimezone]; leaked {
		t.Fatal("receive.fsck.badTimezone leaked into fsck config")
	}
	if _, leaked := got.Overrides[objpolicy.CheckMissingEmail]; leaked {
		t.Fatal("fetch.fsck.missingEmail leaked into fsck config")
	}
	if got.Overrides[objpolicy.CheckMissingAuthor] != check.SeverityWarning ||
		got.Overrides[fsck.CheckGitmodulesParse] != check.SeverityError ||
		got.Overrides[fsck.CheckRefMissingNewline] != check.SeverityIgnore ||
		got.Overrides[objpolicy.CheckNulInHeader] != check.SeverityFatal {
		t.Fatalf("unexpected Overrides: %+v", got.Overrides)
	}
	if !got.HasLargePathnameLimit || got.LargePathnameLimit != 2048 || got.LargePathnameOrigin == nil || got.LargePathnameOrigin.Name != ".git/config" {
		t.Fatalf("LargePathnameLimit = (%d, %v, %+v)", got.LargePathnameLimit, got.HasLargePathnameLimit, got.LargePathnameOrigin)
	}
	if len(got.SkipIDs) != 3 || got.SkipIDs[0] != id1 || got.SkipIDs[1] != id2 || got.SkipIDs[2] != id3 {
		t.Fatalf("SkipIDs = %v, want [%s %s %s]", got.SkipIDs, id1, id2, id3)
	}
	if len(got.SkipListOrigins) != 2 {
		t.Fatalf("SkipListOrigins len = %d, want 2 (existing files)", len(got.SkipListOrigins))
	}

	// ApplyTo & ApplyWithOverrides & core.multiPackIndex / core.commitGraph gates (`REQ-integrity-midx-selection`, `REQ-integrity-graph-selection`, `REQ-porcelain-config`)
	applied := got.ApplyTo(fsck.DefaultOptions())
	if applied.LargePathnameLimit != 2048 || len(applied.SkipIDs) != 3 || applied.Overrides[fsck.CheckGitmodulesParse] != check.SeverityError {
		t.Fatalf("ApplyTo = %+v", applied)
	}
	explicitOpts := fsck.DefaultOptions()
	explicitOpts.LargePathnameLimit = 1024
	if gotExplicit := got.ApplyTo(explicitOpts); gotExplicit.LargePathnameLimit != 1024 {
		t.Fatalf("ApplyTo overwrote explicit LargePathnameLimit: got %d, want 1024", gotExplicit.LargePathnameLimit)
	}
	gateView := mustParseFsckConfigView(t, "[core]\n\tmultiPackIndex = false\n\tcommitGraph = false\n", origin)
	gateCfg, err := repo.TranslateFsckConfig(ctx, gateView, repo.FsckConfigInput{Format: object.SHA1})
	if err != nil || gateCfg.MultiPackIndex || gateCfg.CommitGraph {
		t.Fatalf("gateCfg = (%+v, %v)", gateCfg, err)
	}
	gatedOpts := gateCfg.ApplyTo(fsck.DefaultOptions())
	if gatedOpts.CheckMultiPackIndex || gatedOpts.CheckCommitGraph {
		t.Fatalf("core.multiPackIndex=false / core.commitGraph=false failed to gate options: %+v", gatedOpts)
	}
	badGateView := mustParseFsckConfigView(t, "[core]\n\tmultiPackIndex = maybe\n", origin)
	if _, bErr := repo.TranslateFsckConfig(ctx, badGateView, repo.FsckConfigInput{Format: object.SHA1}); !errors.Is(bErr, config.ErrInvalidConfig) {
		t.Fatalf("invalid core.multiPackIndex = %v, want ErrInvalidConfig", bErr)
	}
	objOpts := got.ToObjectPolicyOptions(true)
	if !objOpts.Strict || objOpts.LargePathnameLimit != 2048 || objOpts.Overrides[objpolicy.CheckMissingAuthor] != check.SeverityWarning {
		t.Fatalf("ToObjectPolicyOptions = %+v", objOpts)
	}
	// Reference/metadata-only IDs must NOT be copied into objpolicy.Options.Overrides!
	if err := objpolicy.ValidateSeverityPolicy(objOpts); err != nil {
		t.Fatalf("ValidateSeverityPolicy(ToObjectPolicyOptions) = %v", err)
	}

	cloned := got.Clone()
	cloned.Overrides[objpolicy.CheckMissingAuthor] = check.SeverityIgnore
	if got.Overrides[objpolicy.CheckMissingAuthor] != check.SeverityWarning {
		t.Fatal("FsckConfig.Clone aliased Overrides")
	}

	// Error precedence & origin retention cases (`REQ-integrity-overrides`, `REQ-integrity-skip-config`).
	if err := memTree.AddFile(ctx, "bad-short.txt", []byte("1234567\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := memTree.AddFile(ctx, "bad-null.txt", []byte(strings.Repeat("0", 40)+"\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	errCases := []struct {
		name string
		ini  string
	}{
		{"unknown-id", "[fsck]\n\tnoSuchCheck = ignore\n"},
		{"subsection", "[fsck \"sub\"]\n\tmissingEmail = ignore\n"},
		{"valueless-override", "[fsck]\n\tmissingEmail\n"},
		{"valueless-skiplist", "[fsck]\n\tskipList\n"},
		{"empty-skiplist", "[fsck]\n\tskipList = \"\"\n"},
		{"invalid-severity", "[fsck]\n\tmissingEmail = notice\n"},
		{"demote-nulInHeader-warn", "[fsck]\n\tnulInHeader = warn\n"},
		{"demote-unterminatedHeader-ignore", "[fsck]\n\tunterminatedHeader = ignore\n"},
		{"negative-largePathname", "[fsck]\n\tlargePathname = warn:-5\n"},
		{"bad-largePathname-size", "[fsck]\n\tlargePathname = error:notanumber\n"},
		{"short-oid-in-skiplist", "[fsck]\n\tskipList = bad-short.txt\n"},
		{"outside-root-skiplist", "[fsck]\n\tskipList = ../escape.txt\n"},
	}
	for _, tc := range errCases {
		v := mustParseFsckConfigView(t, tc.ini, origin)
		_, cErr := repo.TranslateFsckConfig(ctx, v, repo.FsckConfigInput{
			Format:    object.SHA1,
			HostFiles: cfgfile.NewTreeHostFileReader(memTree),
		})
		var convErr *config.ConversionError
		if !errors.As(cErr, &convErr) || convErr.Origin.Name != ".git/config" {
			t.Fatalf("%s: got %v, want *config.ConversionError with origin .git/config", tc.name, cErr)
		}
	}

	// Same-format full-length null OID in fsck.skipList is valid (`REQ-integrity-skip-config`).
	nullSkipView := mustParseFsckConfigView(t, "[fsck]\n\tskipList = bad-null.txt\n", origin)
	nullSkipCfg, err := repo.TranslateFsckConfig(ctx, nullSkipView, repo.FsckConfigInput{
		Format:    object.SHA1,
		HostFiles: cfgfile.NewTreeHostFileReader(memTree),
	})
	if err != nil || len(nullSkipCfg.SkipIDs) != 1 || !nullSkipCfg.SkipIDs[0].IsNull() {
		t.Fatalf("null OID skipList = (%+v, %v), want 1 null SHA-1 ID", nullSkipCfg, err)
	}

	// Missing HostFiles when fsck.skipList is configured -> ErrCapabilityUnavailable.
	skipView := mustParseFsckConfigView(t, "[fsck]\n\tskipList = skip-a.txt\n", origin)
	if _, err := repo.TranslateFsckConfig(ctx, skipView, repo.FsckConfigInput{Format: object.SHA1}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nil HostFiles = %v, want ErrCapabilityUnavailable", err)
	}

	// Absolute and ~/ expanded fsck.skipList paths work via HostFileReader (`REQ-integrity-skip-config`).
	idAbs, _ := object.ParseID(object.SHA1, strings.Repeat("ef", 20))
	idHome, _ := object.ParseID(object.SHA1, strings.Repeat("cd", 20))
	absHomeView := mustParseFsckConfigView(t, "[fsck]\n\tskipList = /etc/git-skiplist\n\tskipList = ~/user-skiplist\n", origin)
	absHomeCfg, err := repo.TranslateFsckConfig(ctx, absHomeView, repo.FsckConfigInput{
		Format: object.SHA1,
		PathContext: config.PathContext{
			Home: opt.Of("/home/tester"),
		},
		HostFiles: config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
			switch p {
			case "/etc/git-skiplist":
				return []byte(idAbs.String() + "\n"), true, nil
			case "/home/tester/user-skiplist":
				return []byte(idHome.String() + "\n"), true, nil
			default:
				return nil, false, nil
			}
		}),
	})
	if err != nil || len(absHomeCfg.SkipIDs) != 2 {
		t.Fatalf("abs/home skipList = (%+v, %v), want 2 skipped IDs", absHomeCfg, err)
	}

	// SHA-256 skipList rejects 40-char SHA-1 hex and accepts 64-char SHA-256 hex.
	sha256ID, _ := object.ParseID(object.SHA256, strings.Repeat("ab", 32))
	if err := memTree.AddFile(ctx, "sha256-skip.txt", []byte(sha256ID.String()+"\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.TranslateFsckConfig(ctx, skipView, repo.FsckConfigInput{
		Format:    object.SHA256,
		HostFiles: cfgfile.NewTreeHostFileReader(memTree),
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("SHA-1 skipList under SHA-256 format = %v, want ErrInvalidConfig", err)
	}
	sha256View := mustParseFsckConfigView(t, "[fsck]\n\tskipList = sha256-skip.txt\n", origin)
	sha256Cfg, err := repo.TranslateFsckConfig(ctx, sha256View, repo.FsckConfigInput{
		Format:    object.SHA256,
		HostFiles: cfgfile.NewTreeHostFileReader(memTree),
	})
	if err != nil || len(sha256Cfg.SkipIDs) != 1 || sha256Cfg.SkipIDs[0] != sha256ID {
		t.Fatalf("SHA-256 skipList = (%+v, %v)", sha256Cfg, err)
	}

	// Property: every non-fatal check ID in fsck.Catalog() accepts error/warn/ignore case-insensitively.
	rapid.Check(t, func(rt *rapid.T) {
		allIDs := fsck.Catalog().IDs()
		id := allIDs[rapid.IntRange(0, len(allIDs)-1).Draw(rt, "idIdx")]
		if fsck.IsFatalCheck(id) {
			return
		}
		rawSev := rapid.SampledFrom([]string{"error", "warn", "ignore"}).Draw(rt, "sev")
		otherID := allIDs[rapid.IntRange(0, len(allIDs)-1).Draw(rt, "otherIdx")]
		iniRaw := "[receive \"fsck\"]\n\t" + string(otherID) + " = ignore\n" +
			"[fetch \"fsck\"]\n\t" + string(otherID) + " = warn\n" +
			"[fsck]\n\t" + strings.ToUpper(string(id)) + " = " + rawSev + "\n"
		v := mustParseFsckConfigView(t, iniRaw, origin)
		cfg, err := repo.TranslateFsckConfig(ctx, v, repo.FsckConfigInput{Format: object.SHA1})
		if err != nil {
			rt.Fatalf("TranslateFsckConfig(%s=%s): %v", id, rawSev, err)
		}
		if _, ok := cfg.Overrides[id]; !ok {
			rt.Fatalf("missing canonical override %q in %+v", id, cfg.Overrides)
		}
		if otherID != id {
			if _, leaked := cfg.Overrides[otherID]; leaked {
				rt.Fatalf("receive/fetch.fsck.%s leaked into FsckConfig.Overrides: %+v", otherID, cfg.Overrides)
			}
		}
	})
}
