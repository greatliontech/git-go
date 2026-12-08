package describe_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestScopePriorityAndSliceScanner(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-inputs",
		"REQ-describe-names",
		"REQ-describe-read-only",
	)

	scopes := []struct {
		s     describe.NameScope
		valid bool
		str   string
	}{
		{describe.ScopeAnnotatedTags, true, "annotated-tags"},
		{describe.ScopeAllTags, true, "all-tags"},
		{describe.ScopeAllRefs, true, "all-refs"},
		{describe.NameScope(99), false, "NameScope(99)"},
	}
	for _, tc := range scopes {
		if tc.s.Valid() != tc.valid || tc.s.String() != tc.str {
			t.Fatalf("NameScope(%d) = (%v, %q), want (%v, %q)", tc.s, tc.s.Valid(), tc.s.String(), tc.valid, tc.str)
		}
	}

	prios := []struct {
		p     describe.CandidatePriority
		valid bool
		str   string
	}{
		{describe.PriorityOtherRef, true, "other-ref"},
		{describe.PriorityLightweightTag, true, "lightweight-tag"},
		{describe.PriorityAnnotatedTag, true, "annotated-tag"},
		{describe.CandidatePriority(77), false, "CandidatePriority(77)"},
	}
	for _, tc := range prios {
		if tc.p.Valid() != tc.valid || tc.p.String() != tc.str {
			t.Fatalf("CandidatePriority(%d) = (%v, %q), want (%v, %q)", tc.p, tc.p.Valid(), tc.p.String(), tc.valid, tc.str)
		}
	}

	// Nil/empty SliceScanner and defensive cloning + deduplication.
	ctx := context.Background()
	emptyScan := describe.SliceScanner(nil)
	var seenEmpty []string
	if err := emptyScan.Each(ctx, "refs/", func(r reference.Ref) error {
		seenEmpty = append(seenEmpty, r.Name)
		return nil
	}); err != nil || len(seenEmpty) != 0 {
		t.Fatalf("empty SliceScanner.Each = (%v, %v)", seenEmpty, err)
	}

	id1 := mustHexID(t, object.SHA1, 0x01)
	id2 := mustHexID(t, object.SHA1, 0x02)
	rawBuf := []byte("raw-payload")
	rDupOld := makeDirectRef("refs/tags/b", id1)
	rDupNew := makeDirectRef("refs/tags/b", id2)
	rDupNew.RawBytes = rawBuf
	rA := makeDirectRef("refs/tags/a", id1)
	rHead := makeDirectRef("refs/heads/main", id2)

	inputSlice := []reference.Ref{rHead, rDupOld, rA, rDupNew}
	sc := describe.SliceScanner(inputSlice)
	// Mutate caller slice & RawBytes after construction to prove defensive cloning.
	inputSlice[0].Name = "refs/tags/mutated"
	rawBuf[0] = 'X'

	var names []string
	var gotB reference.Ref
	if err := sc.Each(ctx, "refs/tags/", func(r reference.Ref) error {
		names = append(names, r.Name)
		if r.Name == "refs/tags/b" {
			rCopy := r
			rCopy.RawBytes = slices.Clone(r.RawBytes)
			gotB = rCopy
			r.RawBytes[0] = 'Z'
		}
		return nil
	}); err != nil {
		t.Fatalf("SliceScanner.Each: %v", err)
	}
	if !slices.Equal(names, []string{"refs/tags/a", "refs/tags/b"}) {
		t.Fatalf("SliceScanner order = %v, want [refs/tags/a refs/tags/b]", names)
	}
	if gotB.Value.TargetID() != id2 || !bytes.Equal(gotB.RawBytes, []byte("raw-payload")) {
		t.Fatalf("SliceScanner deduplication/cloning failed: %+v", gotB)
	}

	// Verify second scan still sees unmutated RawBytes.
	if err := sc.Each(ctx, "refs/tags/b", func(r reference.Ref) error {
		if !bytes.Equal(r.RawBytes, []byte("raw-payload")) {
			t.Fatalf("RawBytes mutated across scans: %q", r.RawBytes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Callback error and context cancellation and nil misuse panics.
	sentinel := errors.New("stop-scan")
	if err := sc.Each(ctx, "refs/", func(reference.Ref) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("SliceScanner callback error = %v, want %v", err, sentinel)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := sc.Each(canceledCtx, "refs/", func(reference.Ref) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("SliceScanner canceled = %v, want context.Canceled", err)
	}
	mustPanicNilContext(t, "SliceScanner.Each(nil ctx)", func() {
		_ = sc.Each(nil, "refs/", func(reference.Ref) error { return nil })
	})
	mustPanicNilContext(t, "SliceScanner.Each(nil fn)", func() {
		_ = sc.Each(ctx, "refs/", nil)
	})
	mustPanicNilContext(t, "SliceScanner.Lookup(nil ctx)", func() {
		_, _ = sc.Lookup(nil, reference.MustNewName("refs/heads/main"))
	})

	// SliceScanner implements describe.ReferenceView (both Scanner and Reader),
	// so reference.Resolve works directly without wrapping.
	resolvedMain, err := reference.Resolve(ctx, sc, reference.MustNewName("refs/heads/main"))
	if err != nil || resolvedMain.ID != id2 {
		t.Fatalf("reference.Resolve(SliceScanner) = (%+v, %v), want %s", resolvedMain, err, id2)
	}
	if _, err := sc.Lookup(ctx, reference.MustNewName("refs/heads/missing")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("SliceScanner.Lookup(missing) = %v, want ErrNotExist", err)
	}

	// Normalization & CorruptError checks on SliceScanner:
	// - omitted ValidName is populated from Name when valid
	// - zero Value or invalid wire Name is normalized to Broken=true in Each
	// - Lookup on Broken or zero-Value entry returns *reference.CorruptError (never ErrNotExist)
	normScan := describe.SliceScanner([]reference.Ref{
		{Name: "refs/tags/valid", Value: reference.MustDirect(id2)},
		{Name: "refs/tags/broken-explicit", Broken: true, BrokenDetail: "corrupt ref"},
		{Name: "refs/tags/zero-val"},
		{Name: "refs/bad\nname", Value: reference.MustDirect(id2)},
	})
	var scanned []reference.Ref
	if err := normScan.Each(ctx, "refs/", func(r reference.Ref) error {
		scanned = append(scanned, r)
		return nil
	}); err != nil {
		t.Fatalf("normScan.Each: %v", err)
	}
	if len(scanned) != 4 {
		t.Fatalf("normScan.Each len = %d, want 4", len(scanned))
	}
	for _, r := range scanned {
		switch r.Name {
		case "refs/tags/valid":
			if r.Broken || r.ValidName.String() != "refs/tags/valid" {
				t.Fatalf("expected populated ValidName on valid entry, got %+v", r)
			}
		default:
			if !r.Broken || !r.ValidName.IsZero() || !r.Value.IsZero() {
				t.Fatalf("expected normalized Broken entry, got %+v", r)
			}
		}
	}
	for _, brokenLookup := range []string{"refs/tags/broken-explicit", "refs/tags/zero-val"} {
		_, lErr := normScan.Lookup(ctx, reference.MustNewName(brokenLookup))
		if !errors.Is(lErr, reference.ErrCorrupt) || errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("SliceScanner.Lookup(%q) = %v, want ErrCorrupt (not ErrNotExist)", brokenLookup, lErr)
		}
	}
}

func TestCandidateNamesPatternsAndNamespaces(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-names",
		"REQ-describe-patterns",
		"REQ-describe-display-name",
		"REQ-describe-read-only",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, "c1", map[string]string{"f.txt": "1\n"})
	c2 := makeCommit(t, store, 2000, "c2", map[string]string{"f.txt": "2\n"}, c1)

	tSec := int64(1500)
	annRel := makeAnnotatedTag(t, store, "rel/v1.0", c1, &tSec, "release 1.0")
	blobTarget := makeBlob(t, store, "not-a-commit")
	annBlob := makeAnnotatedTag(t, store, "blob-tag", blobTarget, &tSec, "points to blob")

	// Include root refs ("HEAD", "ORIG_HEAD"), broken refs, dangling symrefs,
	// valid symrefs, notes refs, remote refs, heads, lightweight and annotated tags.
	refs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("HEAD", c2.ID()),
		makeDirectRef("ORIG_HEAD", c2.ID()),
		{Name: "refs/tags/broken", Broken: true, BrokenDetail: "bad hex"},
		makeSymbolicRef("refs/tags/dangling-sym", "refs/tags/nonexistent"),
		makeSymbolicRef("refs/tags/sym-to-rel", "refs/tags/rel/v1.0"),
		makeDirectRef("refs/tags/rel/v1.0", annRel.ID()),
		makeDirectRef("refs/tags/blob-tag", annBlob.ID()),
		makeDirectRef("refs/tags/lw-v1", c1.ID()),
		makeDirectRef("refs/notes/commits", c2.ID()),
		makeDirectRef("refs/heads/feature/x", c2.ID()),
		makeDirectRef("refs/remotes/origin/main", c1.ID()),
	})

	// 1. Root refs outside "refs/" ("HEAD", "ORIG_HEAD") are NEVER selected,
	// even in ScopeAllRefs on exact commit c2! Instead "refs/heads/feature/x"
	// or "refs/notes/commits" wins when no patterns are supplied.
	allNoPat := describe.DefaultOptions()
	allNoPat.Scope = describe.ScopeAllRefs
	resAllNoPat, err := describe.Describe(ctx, store, refs, c2, allNoPat)
	if err != nil {
		t.Fatalf("Describe(ScopeAllRefs no patterns): %v", err)
	}
	if resAllNoPat.Identifier != "heads/feature/x" || resAllNoPat.Distance != 0 {
		t.Fatalf("ScopeAllRefs no patterns = %+v, want heads/feature/x", resAllNoPat)
	}

	// 2. When patterns ARE supplied in ScopeAllRefs, namespaces outside
	// refs/{tags,heads,remotes}/ (such as refs/notes/commits) MUST be excluded!
	refsNotesOnlyOnC2 := describe.SliceScanner([]reference.Ref{
		makeDirectRef("HEAD", c2.ID()),
		makeDirectRef("refs/notes/commits", c2.ID()),
		makeDirectRef("refs/remotes/origin/release/1", c1.ID()),
	})
	// Without patterns, refs/notes/commits describes c2 directly.
	resNotes, err := describe.Describe(ctx, store, refsNotesOnlyOnC2, c2, allNoPat)
	if err != nil || resNotes.Identifier != "notes/commits" {
		t.Fatalf("ScopeAllRefs without patterns = (%+v, %v), want notes/commits", resNotes, err)
	}
	// With Include: ["*"] (non-pathname wildmatch so '*' matches '/'),
	// refs/notes/commits is excluded because it is outside tags/heads/remotes,
	// so remotes/origin/release/1 on ancestor c1 wins at distance 1!
	allWithStar := allNoPat
	allWithStar.Include = mustCompilePatterns(t, "*")
	allWithStar.SuppressSuffix = true
	resFiltered, err := describe.Describe(ctx, store, refsNotesOnlyOnC2, c2, allWithStar)
	if err != nil || resFiltered.Identifier != "remotes/origin/release/1" || resFiltered.Distance != 1 {
		t.Fatalf("ScopeAllRefs with Include=[*] = (%+v, %v), want remotes/origin/release/1 distance 1", resFiltered, err)
	}
	// Opt-in AllowCustomRefNamespaces admits custom namespaces under refs/ (matching against r.Name[len("refs/"):]).
	allWithCustom := allWithStar
	allWithCustom.AllowCustomRefNamespaces = true
	allWithCustom.Include = mustCompilePatterns(t, "notes/*")
	resCustom, err := describe.Describe(ctx, store, refsNotesOnlyOnC2, c2, allWithCustom)
	if err != nil || resCustom.Identifier != "notes/commits" || resCustom.Distance != 0 {
		t.Fatalf("ScopeAllRefs with AllowCustomRefNamespaces=true = (%+v, %v), want notes/commits distance 0", resCustom, err)
	}

	// 3. Wildmatch is case-sensitive and WITHOUT pathname mode ('*' matches '/'),
	// Exclude rejects before Include accepts, and CompilePatterns supports
	// custom GlobCompiler implementations including compiler error propagation.
	if emptyPat, err := describe.CompilePatterns(wildmatch.Compiler()); err != nil || emptyPat != nil {
		t.Fatalf("CompilePatterns(wildmatch) = (%v, %v), want (nil, nil)", emptyPat, err)
	}
	if _, err := describe.CompilePatterns(wildmatch.Compiler(), "bad\x00pat"); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("CompilePatterns(NUL) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.CompilePatterns(nil, "*"); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("CompilePatterns(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.CompilePatterns(pattern.GlobCompilerFunc(nil)); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("CompilePatterns(nil GlobCompilerFunc) = %v, want ErrInvalidOptions", err)
	}
	if _, err := describe.CompilePatterns(pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return nil, nil
	}), "*"); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("CompilePatterns(returning nil) = %v, want ErrInvalidOptions", err)
	}
	compileBoom := errors.New("glob compile boom")
	if _, err := describe.CompilePatterns(pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return nil, compileBoom
	}), "*"); !errors.Is(err, describe.ErrInvalidOptions) || !errors.Is(err, compileBoom) {
		t.Fatalf("CompilePatterns(returning error) = %v, want ErrInvalidOptions wrapping compileBoom", err)
	}
	if _, err := describe.CompilePatterns(pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return pattern.Func(nil), nil
	}), "*"); !errors.Is(err, describe.ErrInvalidOptions) {
		t.Fatalf("CompilePatterns(returning nil pattern.Func) = %v, want ErrInvalidOptions", err)
	}
	var gotGlobOpts pattern.GlobOptions
	customCompiled, err := describe.CompilePatterns(pattern.GlobCompilerFunc(func(expr string, gOpts pattern.GlobOptions) (pattern.Matcher, error) {
		gotGlobOpts = gOpts
		return pattern.Func(func(in string) bool { return strings.HasPrefix(in, expr) }), nil
	}), "rel/")
	if err != nil || len(customCompiled) != 1 || gotGlobOpts.Pathname || gotGlobOpts.CaseFold {
		t.Fatalf("CompilePatterns(custom) = (%v, %+v, %v)", customCompiled, gotGlobOpts, err)
	}

	patOpts := describe.DefaultOptions()
	patOpts.SuppressSuffix = true
	patOpts.Include = mustCompilePatterns(t, "REL/*") // uppercase does not match "rel/v1.0"
	if _, err := describe.Describe(ctx, store, refs, c2, patOpts); !errors.Is(err, describe.ErrCannotDescribe) {
		t.Fatalf("case-sensitive Include REL/* = %v, want ErrCannotDescribe", err)
	}

	patOpts.Include = mustCompilePatterns(t, "rel*") // '*' matches across '/' because Pathname=false!
	resSlashMatch, err := describe.Describe(ctx, store, refs, c2, patOpts)
	if err != nil || resSlashMatch.Identifier != "rel/v1.0" {
		t.Fatalf("non-pathname Include rel* = (%+v, %v), want rel/v1.0", resSlashMatch, err)
	}

	patOpts.Exclude = mustCompilePatterns(t, "*/v1.*")
	if _, err := describe.Describe(ctx, store, refs, c2, patOpts); !errors.Is(err, describe.ErrCannotDescribe) {
		t.Fatalf("Exclude */v1.* = %v, want ErrCannotDescribe", err)
	}

	// 4. Symbolic ref under refs/tags/ resolves when Scanner also implements Reader,
	// and is skipped cleanly when Scanner does NOT implement Reader.
	symOnlySlice := describe.SliceScanner([]reference.Ref{
		makeSymbolicRef("refs/tags/sym-only", "refs/tags/target"),
		makeDirectRef("refs/tags/target", annRel.ID()),
	})
	symOpts := describe.DefaultOptions()
	symOpts.Include = mustCompilePatterns(t, "sym-*")
	symOpts.SuppressSuffix = true
	resSym, err := describe.Describe(ctx, store, symOnlySlice, c2, symOpts)
	if err != nil || resSym.Match == nil || resSym.Match.RefName.String() != "refs/tags/sym-only" || !resSym.Match.TagNameMismatch {
		t.Fatalf("symbolic tag candidate = (%+v, %v)", resSym, err)
	}

	scannerOnly := scannerWithoutReader{base: symOnlySlice}
	if _, err := describe.Describe(ctx, store, scannerOnly, c2, symOpts); !errors.Is(err, describe.ErrCannotDescribe) {
		t.Fatalf("scanner without Reader on symref = %v, want ErrCannotDescribe", err)
	}

	// 5. Annotated tag mismatch under ScopeAllRefs on non-tag ref (including short storedPath < 5 bytes!).
	shortRef := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/x", annRel.ID()),
	})
	allLongZero := describe.DefaultOptions()
	allLongZero.Scope = describe.ScopeAllRefs
	allLongZero.SuppressSuffix = true
	resShort, err := describe.Describe(ctx, store, shortRef, c1, allLongZero)
	if err != nil {
		t.Fatalf("Describe short ref: %v", err)
	}
	// Mismatched annotated tag forces "-0-g<full-id>" even when SuppressSuffix is true!
	wantShort := fmt.Sprintf("tags/rel/v1.0-0-g%s", c1.ID())
	if resShort.Identifier != wantShort || !resShort.Match.TagNameMismatch {
		t.Fatalf("short non-tag ref mismatch = %+v, want %q", resShort, wantShort)
	}

	// 6. Tag cycle fails with revision.ErrGraphCycle.
	cycID1 := mustHexID(t, object.SHA1, 0x91)
	cycID2 := mustHexID(t, object.SHA1, 0x92)
	rawTag1 := fmt.Sprintf("object %s\ntype tag\ntag cyc1\n\ncycle 1\n", cycID2)
	rawTag2 := fmt.Sprintf("object %s\ntype tag\ntag cyc2\n\ncycle 2\n", cycID1)
	lt1, err := object.NewLazyObject(cycID1, object.KindTag, object.NewStringContent(rawTag1), store)
	if err != nil {
		t.Fatal(err)
	}
	lt2, err := object.NewLazyObject(cycID2, object.KindTag, object.NewStringContent(rawTag2), store)
	if err != nil {
		t.Fatal(err)
	}
	store.put(lt1, lt2)
	cycRefs := describe.SliceScanner([]reference.Ref{makeDirectRef("refs/tags/cyc1", cycID1)})
	if _, err := describe.Describe(ctx, store, cycRefs, c2, describe.DefaultOptions()); !errors.Is(err, revision.ErrGraphCycle) {
		t.Fatalf("tag cycle Describe = %v, want revision.ErrGraphCycle", err)
	}

	// 7. Missing and promised candidate targets (direct ref -> missing/promised,
	// tag -> missing nested tag, tag -> missing commit) are tolerated without
	// aborting valid candidates, whereas malformed tag objects fail cleanly.
	missingTargetID := mustHexID(t, object.SHA1, 0x95)
	promisedTargetID := mustHexID(t, object.SHA1, 0x96)
	store.markPromised(promisedTargetID, "origin")

	tagToMissingTagID := mustHexID(t, object.SHA1, 0x97)
	rawToMissingTag := fmt.Sprintf("object %s\ntype tag\ntag broken-nested\n\nmissing inner\n", missingTargetID)
	ltMissingTag, _ := object.NewLazyObject(tagToMissingTagID, object.KindTag, object.NewStringContent(rawToMissingTag), store)

	tagToMissingCommitID := mustHexID(t, object.SHA1, 0x98)
	rawToMissingCommit := fmt.Sprintf("object %s\ntype commit\ntag broken-commit\n\nmissing commit\n", missingTargetID)
	ltMissingCommit, _ := object.NewLazyObject(tagToMissingCommitID, object.KindTag, object.NewStringContent(rawToMissingCommit), store)
	store.put(ltMissingTag, ltMissingCommit)

	danglingTargetRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/dangling-direct", missingTargetID),
		makeDirectRef("refs/tags/promised-direct", promisedTargetID),
		makeDirectRef("refs/tags/dangling-nested", tagToMissingTagID),
		makeDirectRef("refs/tags/dangling-commit", tagToMissingCommitID),
		makeDirectRef("refs/tags/rel/v1.0", annRel.ID()),
	})
	noAbbrevOpts := describe.DefaultOptions()
	noAbbrevOpts.SuppressSuffix = true
	resWithDangling, err := describe.Describe(ctx, store, danglingTargetRefs, c2, noAbbrevOpts)
	if err != nil || resWithDangling.Identifier != "rel/v1.0" {
		t.Fatalf("Describe with dangling tag targets = (%+v, %v), want rel/v1.0", resWithDangling, err)
	}

	malformedTagID := mustHexID(t, object.SHA1, 0x99)
	ltMalformed, _ := object.NewLazyObject(malformedTagID, object.KindTag, object.NewStringContent("object bad-hex\ntype commit\ntag bad\n\n"), store)
	store.put(ltMalformed)
	malformedRefs := describe.SliceScanner([]reference.Ref{
		makeDirectRef("refs/tags/malformed", malformedTagID),
	})
	if _, err := describe.Describe(ctx, store, malformedRefs, c2, describe.DefaultOptions()); !errors.Is(err, object.ErrMalformedObject) {
		t.Fatalf("Describe with malformed tag = %v, want object.ErrMalformedObject", err)
	}
}

type scannerWithoutReader struct {
	base reference.Scanner
}

func (s scannerWithoutReader) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.base.Each(ctx, prefix, fn)
}

func TestSameCommitTieBreakingRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-describe-same-commit",
		"REQ-describe-display-name",
	)

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		store := newMemObjectStore(object.SHA1)
		c1 := makeCommit(t, store, 1000, "target", map[string]string{"a.txt": "v1\n"})

		type spec struct {
			refName    string
			prio       describe.CandidatePriority
			hasTagger  bool
			taggerTime int64
			ref        reference.Ref
		}

		n := rapid.IntRange(2, 8).Draw(rt, "numRefs")
		usedNames := make(map[string]bool, n)
		specs := make([]spec, 0, n)

		for i := range n {
			kind := rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("kind_%d", i))
			suffix := rapid.StringMatching(`[a-z][a-z0-9_-]{0,5}`).Draw(rt, fmt.Sprintf("sfx_%d", i))
			var fullRef string
			var prio describe.CandidatePriority
			switch kind {
			case 0:
				fullRef = "refs/heads/" + suffix
				prio = describe.PriorityOtherRef
			case 1:
				fullRef = "refs/tags/" + suffix
				prio = describe.PriorityLightweightTag
			default:
				fullRef = "refs/tags/" + suffix
				prio = describe.PriorityAnnotatedTag
			}
			if usedNames[fullRef] {
				continue
			}
			usedNames[fullRef] = true

			s := spec{refName: fullRef, prio: prio}
			if prio == describe.PriorityAnnotatedTag {
				hasTagger := rapid.Bool().Draw(rt, fmt.Sprintf("hasTagger_%d", i))
				var tPtr *int64
				if hasTagger {
					sec := rapid.Int64Range(100, 500).Draw(rt, fmt.Sprintf("tSec_%d", i))
					s.hasTagger = true
					s.taggerTime = sec
					tPtr = &sec
				}
				tg := makeAnnotatedTag(t, store, suffix, c1, tPtr, "tag "+suffix)
				s.ref = makeDirectRef(fullRef, tg.ID())
			} else {
				s.ref = makeDirectRef(fullRef, c1.ID())
			}
			specs = append(specs, s)
		}
		if len(specs) == 0 {
			return
		}

		// Compute oracle winner from first principles:
		// 1. Highest priority (Annotated > Lightweight > Other)
		// 2. Strictly newest taggerTime among Annotated (0 when tagless)
		// 3. Smallest unsigned-byte refName
		best := specs[0]
		for _, cur := range specs[1:] {
			better := false
			if cur.prio != best.prio {
				better = cur.prio > best.prio
			} else if cur.prio == describe.PriorityAnnotatedTag && cur.taggerTime != best.taggerTime {
				better = cur.taggerTime > best.taggerTime
			} else {
				better = strings.Compare(cur.refName, best.refName) < 0
			}
			if better {
				best = cur
			}
		}

		// Shuffle input order into an unsorted custom Scanner to prove
		// order-independence even when a custom Scanner does not pre-sort!
		perm := rapid.Permutation(specs).Draw(rt, "perm")
		unsortedRefs := make([]reference.Ref, len(perm))
		for i, sp := range perm {
			unsortedRefs[i] = sp.ref
		}

		opts := describe.DefaultOptions()
		opts.Scope = describe.ScopeAllRefs
		res, err := describe.Describe(ctx, store, unsortedRefScanner(unsortedRefs), c1, opts)
		if err != nil {
			rt.Fatalf("Describe failed: %v", err)
		}
		if res.Match == nil || res.Match.RefName.String() != best.refName || res.Match.Priority != best.prio {
			rt.Fatalf("winner = %+v, want ref=%s prio=%s", res.Match, best.refName, best.prio)
		}
	})
}

type unsortedRefScanner []reference.Ref

func (u unsortedRefScanner) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	for _, r := range u {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(r.Name, prefix) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

type peeledSpyScanner struct {
	refs       []reference.Ref
	eachCalled int
	peelCalled int
}

func (p *peeledSpyScanner) Each(context.Context, string, func(reference.Ref) error) error {
	p.eachCalled++
	return errors.New("Each called despite PeeledScanner")
}

func (p *peeledSpyScanner) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	p.peelCalled++
	for _, r := range p.refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.HasPrefix(r.Name, prefix) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestPeeledScannerPreferenceAndPeelCertifiedFastPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := newMemObjectStore(object.SHA1)
	c1 := makeCommit(t, store, 1000, "c1", map[string]string{"a.txt": "v1\n"})
	spy := &peeledSpyScanner{
		refs: []reference.Ref{{
			Name:          "refs/tags/v1.0-lw",
			ValidName:     reference.MustNewName("refs/tags/v1.0-lw"),
			Value:         reference.MustDirect(c1.ID()),
			PeelCertified: true,
		}},
	}
	opts := describe.DefaultOptions()
	opts.Scope = describe.ScopeAllTags
	res, err := describe.Describe(ctx, store, spy, c1, opts)
	if err != nil {
		t.Fatalf("Describe with PeeledScanner: %v", err)
	}
	if spy.eachCalled != 0 || spy.peelCalled != 1 || res.Identifier != "v1.0-lw" {
		t.Fatalf("PeeledScanner result = (%+v, each=%d, peel=%d), want v1.0-lw and peel=1", res, spy.eachCalled, spy.peelCalled)
	}

	// Nested inner replace.Reader under an empty outer replace.Reader MUST NOT be bypassed by PeelCertified:
	// peelCandidateTarget runs against stackedObjs and surfaces ErrReplacementTypeMismatch on commit->tag replacement!
	tagSec := int64(2000)
	annTag := makeAnnotatedTag(t, store, "v1.0-annotated", c1, &tagSec, "annotated\n")
	repMap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: c1.ID(), TargetID: annTag.ID()})
	if err != nil {
		t.Fatalf("replace.NewMap: %v", err)
	}
	stackedObjs := replace.MustNewReader(replace.MustNewReader(store, repMap), nil)
	spyStacked := &peeledSpyScanner{
		refs: []reference.Ref{{
			Name:          "refs/tags/v1.0-lw",
			ValidName:     reference.MustNewName("refs/tags/v1.0-lw"),
			Value:         reference.MustDirect(c1.ID()),
			PeelCertified: true,
		}},
	}
	if _, err := describe.Describe(ctx, stackedObjs, spyStacked, object.BindReader(c1, stackedObjs).(object.Commit), opts); !errors.Is(err, replace.ErrTypeMismatch) {
		t.Fatalf("Describe with nested inner commit->tag replacement = %v, want replace.ErrTypeMismatch (proving PeelCertified fast path did not bypass inner replace.Reader)", err)
	}
}
