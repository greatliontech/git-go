package reffiles_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
	"pgregory.net/rapid"
)

func TestZeroOptionCustomNamespacesAndOptInHooks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	peeled := oid(t, object.SHA1, '3')
	ident := testIdent(1700000100)

	t.Run("zero-option custom namespaces pruning transfer and packing", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}

		mainSym := reference.MustNewName("MAIN")
		chanA := reference.MustNewName("channels/a")
		chanAB := reference.MustNewName("channels/a/b")
		headDirect := reference.MustNewName("HEAD")

		if _, err := s.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: chanA, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "init a"})},
				{Name: mainSym, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(chanA), Log: opt.Of(reflog.Input{Committer: ident, Message: "point MAIN"})},
				{Name: headDirect, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
			},
		}); err != nil {
			t.Fatalf("Update custom namespaces: %v", err)
		}

		// Prefix-conflicting Transfer on custom hierarchy channels/a -> channels/a/b works without logs/refs/.
		if _, err := s.Transfer(ctx, reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:         chanA,
				Destination:    chanAB,
				OldSource:      reference.ExpectID(c1),
				OldDestination: reference.ExpectNoRef(),
				Committer:      ident,
				RecordLog:      true,
			},
		}); err != nil {
			t.Fatalf("Transfer channels/a -> channels/a/b: %v", err)
		}

		var gotEach []string
		if err := s.Each(ctx, "", func(r reference.Ref) error {
			gotEach = append(gotEach, r.Name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(gotEach, []string{"HEAD", "MAIN", "channels/a/b"}) {
			t.Fatalf("Each = %v, want [HEAD MAIN channels/a/b]", gotEach)
		}

		hNames, err := s.HistoryNames(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(hNames, []reference.Name{mainSym, chanAB}) {
			t.Fatalf("HistoryNames = %v, want [MAIN channels/a/b]", hNames)
		}

		// Without ExcludePackedNames, both HEAD (direct) and channels/a/b are eligible for MeasurePackRefs and PackRefs.
		meas, err := s.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
			Objects: setObjectChecker{c1: true},
		})
		if err != nil || meas.EligibleLoose != 2 {
			t.Fatalf("MeasurePackRefs = (%+v, %v), want EligibleLoose=2 (HEAD + channels/a/b)", meas, err)
		}
		pRes, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true})
		if err != nil || pRes.PackedRecords != 2 {
			t.Fatalf("PackRefs = (%+v, %v), want PackedRecords=2", pRes, err)
		}
		// Empty channels/ directory pruned after loose pruning while root and logs/ remain intact.
		if _, stErr := os.Stat(filepath.Join(root, "channels")); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("expected empty channels/ directory pruned after PackRefs(Prune: true), stat err = %v", stErr)
		}
		if _, err := s.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: chanAB, Old: reference.ExpectID(c1), New: reference.Delete()},
			},
		}); err != nil {
			t.Fatalf("Delete channels/a/b: %v", err)
		}
		if _, stErr := os.Stat(filepath.Join(root, "logs", "channels")); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("expected empty logs/channels/ pruned after ref delete, stat err = %v", stErr)
		}
		if _, stErr := os.Stat(filepath.Join(root, "logs")); stErr != nil {
			t.Fatalf("expected logs/ root retained, stat err = %v", stErr)
		}
	})

	t.Run("PeelTraitMatcher MemberFilter and SymlinkTargetMatcher are opt-in", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()

		// Seed a pruned directory "ignored_blob_store/nested" and root file "ignored_meta"
		// to verify O(1) MemberFilter directory pruning and Validator==nil file exclusion.
		ignoredNested := filepath.Join(root, "ignored_blob_store", "nested")
		if err := os.MkdirAll(ignoredNested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ignoredNested, "not-a-ref"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "ignored_meta"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var visitedPaths []string
		memberFilter := func(relPath string, isDir bool) bool {
			visitedPaths = append(visitedPaths, relPath)
			if isDir {
				return relPath != "ignored_blob_store"
			}
			return relPath != "ignored_meta"
		}

		// 1. Default SymlinkTargetMatcher == nil does NOT treat "refs/heads/main" link text as a symbolic ref,
		// and MemberFilter protects excluded files/subtrees across Lookup, Update, History, Transfer, Expire, and packed-refs scans.
		rawStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			MemberFilter:     memberFilter,
		})
		if err != nil {
			t.Fatal(err)
		}
		var rawEach []string
		if err := rawStore.Each(ctx, "", func(r reference.Ref) error {
			rawEach = append(rawEach, r.Name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(rawEach) != 0 {
			t.Fatalf("rawStore.Each with MemberFilter = %v, want empty", rawEach)
		}
		if slices.Contains(visitedPaths, "ignored_blob_store/nested") {
			t.Fatalf("MemberFilter failed to prune ignored_blob_store in O(1); visited %v", visitedPaths)
		}
		for _, excludedRaw := range []string{"ignored_meta", "ignored_blob_store/nested/not-a-ref"} {
			exName := reference.MustNewName(excludedRaw)
			if _, lErr := rawStore.Lookup(ctx, exName); !errors.Is(lErr, reference.ErrInvalidName) {
				t.Fatalf("rawStore.Lookup(%q) = %v, want ErrInvalidName", excludedRaw, lErr)
			}
			if _, hErr := rawStore.History(ctx, exName); !errors.Is(hErr, reference.ErrInvalidName) {
				t.Fatalf("rawStore.History(%q) = %v, want ErrInvalidName", excludedRaw, hErr)
			}
			if _, hhErr := rawStore.HasHistory(ctx, exName); !errors.Is(hhErr, reference.ErrInvalidName) {
				t.Fatalf("rawStore.HasHistory(%q) = %v, want ErrInvalidName", excludedRaw, hhErr)
			}
			if _, uErr := rawStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: exName, New: reference.SetDirect(c2)}},
			}); !errors.Is(uErr, reference.ErrInvalidName) {
				t.Fatalf("rawStore.Update(%q) = %v, want ErrInvalidName", excludedRaw, uErr)
			}
			if _, sErr := rawStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: reference.MustNewName("HEAD"), NoDeref: true, New: reference.SetSymbolic(exName)}},
			}); !errors.Is(sErr, reference.ErrInvalidNewValue) {
				t.Fatalf("rawStore.Update(HEAD -> %q) = %v, want ErrInvalidNewValue", excludedRaw, sErr)
			}
			if _, dErr := rawStore.DeleteHistory(ctx, reflog.DeleteRequest{
				Name:      exName,
				RemoveAll: true,
				DeleteRef: true,
			}); !errors.Is(dErr, reference.ErrInvalidName) {
				t.Fatalf("rawStore.DeleteHistory(%q) = %v, want ErrInvalidName", excludedRaw, dErr)
			}
		}
		// Seed packed-refs with an excluded record and verify Each and RefsForObject do not expose it.
		packedWithExcluded, fErr := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
			{Name: reference.MustNewName("ignored_meta"), ID: c1},
		}, true, true)
		if fErr != nil {
			t.Fatal(fErr)
		}
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), packedWithExcluded, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := rawStore.Each(ctx, "", func(r reference.Ref) error {
			t.Fatalf("rawStore.Each yielded packed excluded record %+v", r)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if gotRefs, rfoErr := rawStore.RefsForObject(ctx, c1); rfoErr != nil || len(gotRefs) != 0 {
			t.Fatalf("rawStore.RefsForObject(c1) = (%v, %v), want empty", gotRefs, rfoErr)
		}
		_ = os.Remove(filepath.Join(root, "packed-refs"))
		if err := os.Symlink("refs/heads/missing", filepath.Join(root, "HEAD")); err != nil {
			t.Fatal(err)
		}
		if _, lErr := rawStore.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lErr, reference.ErrNotExist) {
			t.Fatalf("Lookup(HEAD -> dangling refs/heads/missing) with nil SymlinkTargetMatcher = %v, want ErrNotExist", lErr)
		}
		_ = os.Remove(filepath.Join(root, "HEAD"))

		// Custom SymlinkTargetMatcher recognizes "channels/" symlink targets as symbolic references.
		customSymStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			MemberFilter:     memberFilter,
			SymlinkTargetMatcher: func(raw string) bool {
				return strings.HasPrefix(raw, "channels/")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("channels/stable", filepath.Join(root, "MAIN")); err != nil {
			t.Fatal(err)
		}
		vMain, err := customSymStore.Lookup(ctx, reference.MustNewName("MAIN"))
		if err != nil || !vMain.IsSymbolic() || vMain.Target().String() != "channels/stable" {
			t.Fatalf("custom SymlinkTargetMatcher Lookup(MAIN) = (%v, %v), want Symbolic(channels/stable)", vMain, err)
		}

		// 2. PeelTraitMatcher == nil clears peeled trait when packing any unpeeled loose ref without Peel;
		// custom PeelTraitMatcher ("releases/*") preserves peeled when packing "channels/stable" and clears it on "releases/v2".
		relV1 := reference.MustNewName("releases/v1")
		relV2 := reference.MustNewName("releases/v2")
		chanStable := reference.MustNewName("channels/stable")
		seedPacked := func() {
			t.Helper()
			b, fErr := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
				{Name: relV1, ID: c1, PeeledID: peeled},
			}, true, true)
			if fErr != nil {
				t.Fatal(fErr)
			}
			if wErr := os.WriteFile(filepath.Join(root, "packed-refs"), b, 0o644); wErr != nil {
				t.Fatal(wErr)
			}
		}

		seedPacked()
		if _, err := customSymStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: chanStable, New: reference.SetDirect(c2)}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := customSymStore.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
			t.Fatal(err)
		}
		headerNilMatcher, err := os.ReadFile(filepath.Join(root, "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		firstLineNil, _, _ := strings.Cut(string(headerNilMatcher), "\n")
		if strings.Contains(firstLineNil, "peeled") {
			t.Fatalf("PackRefs with nil PeelTraitMatcher retained peeled trait: %q", firstLineNil)
		}

		// Re-seed with peeled + fully-peeled and pack loose channels/stable with PeelTraitMatcher("releases/*").
		seedPacked()
		if _, err := customSymStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: chanStable, New: reference.SetDirect(c2)}},
		}); err != nil {
			t.Fatal(err)
		}
		releaseMatcher := pattern.Func(func(raw string) bool { return strings.HasPrefix(raw, "releases/") })
		if _, err := customSymStore.PackRefs(ctx, reffiles.PackOptions{
			Prune:            true,
			PeelTraitMatcher: releaseMatcher,
		}); err != nil {
			t.Fatal(err)
		}
		headerCustomKeep, err := os.ReadFile(filepath.Join(root, "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		firstLineKeep, _, _ := strings.Cut(string(headerCustomKeep), "\n")
		if !strings.Contains(firstLineKeep, " peeled ") || strings.Contains(firstLineKeep, "fully-peeled") {
			t.Fatalf("PackRefs with PeelTraitMatcher(releases/*) on channels/stable header = %q, want peeled retained and fully-peeled cleared", firstLineKeep)
		}

		// Packing unpeeled releases/v2 clears peeled trait under PeelTraitMatcher("releases/*").
		if _, err := customSymStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: relV2, New: reference.SetDirect(c2)}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := customSymStore.PackRefs(ctx, reffiles.PackOptions{
			Prune:            true,
			PeelTraitMatcher: releaseMatcher,
		}); err != nil {
			t.Fatal(err)
		}
		headerCustomClear, err := os.ReadFile(filepath.Join(root, "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		firstLineClear, _, _ := strings.Cut(string(headerCustomClear), "\n")
		if strings.Contains(firstLineClear, "peeled") {
			t.Fatalf("PackRefs with PeelTraitMatcher(releases/*) on releases/v2 header = %q, want peeled cleared", firstLineClear)
		}

		// Empty store without packed-refs and Peel==nil / PeelTraitMatcher==nil writes "# pack-refs with: sorted ".
		emptyPackRoot := t.TempDir()
		emptyPackStore, err := reffiles.Open(ctx, emptyPackRoot, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := emptyPackStore.PackRefs(ctx, reffiles.PackOptions{}); err != nil {
			t.Fatal(err)
		}
		emptyPackedBytes, err := os.ReadFile(filepath.Join(emptyPackRoot, "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		emptyFirstLine, _, _ := strings.Cut(string(emptyPackedBytes), "\n")
		if strings.Contains(emptyFirstLine, "peeled") {
			t.Fatalf("empty PackRefs with Peel==nil emitted peel traits: %q", emptyFirstLine)
		}

		// Changing PeelTraitMatcher across unpeeled PackRefs runs never inherits a stale "peeled" trait
		// when existing packed records matching the new matcher lack verified peeled state; and PeelTraitMatcher==nil
		// clears "peeled" even when zero new loose refs are packed.
		stalePackRoot := t.TempDir()
		stalePackStore, err := reffiles.Open(ctx, stalePackRoot, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}
		tagV1 := reference.MustNewName("refs/tags/v1")
		if _, err := stalePackStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: tagV1, New: reference.SetDirect(c1)}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := stalePackStore.PackRefs(ctx, reffiles.PackOptions{
			Prune:            true,
			PeelTraitMatcher: releaseMatcher,
		}); err != nil {
			t.Fatal(err)
		}
		tagsMatcher := pattern.Func(func(raw string) bool { return strings.HasPrefix(raw, "refs/tags/") })
		if _, err := stalePackStore.PackRefs(ctx, reffiles.PackOptions{
			Prune:            true,
			PeelTraitMatcher: tagsMatcher,
		}); err != nil {
			t.Fatal(err)
		}
		staleAfterSwitch, err := os.ReadFile(filepath.Join(stalePackRoot, "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		staleSwitchLine, _, _ := strings.Cut(string(staleAfterSwitch), "\n")
		if strings.Contains(staleSwitchLine, "peeled") {
			t.Fatalf("PackRefs after switching PeelTraitMatcher retained unverified peeled trait: %q", staleSwitchLine)
		}

		// Re-seed with peeled-only header and zero loose refs; PackRefs with PeelTraitMatcher==nil must clear peeled.
		bPeeledOnly, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
			{Name: chanStable, ID: c2},
		}, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stalePackRoot, "packed-refs"), bPeeledOnly, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := stalePackStore.PackRefs(ctx, reffiles.PackOptions{}); err != nil {
			t.Fatal(err)
		}
		afterNilOnExisting, err := os.ReadFile(filepath.Join(stalePackRoot, "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		afterNilLine, _, _ := strings.Cut(string(afterNilOnExisting), "\n")
		if strings.Contains(afterNilLine, "peeled") {
			t.Fatalf("PackRefs with PeelTraitMatcher==nil and zero loose refs retained peeled trait: %q", afterNilLine)
		}
	})

	t.Run("UnsafeLayoutPathsRejectedUpfrontAndUnrelatedRefsFileDoesNotBlockTransfer", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}

		okName := reference.MustNewName("channels/ok")
		badPaths := []string{
			"packed-refs",
			"packed-refs.new",
			"logs",
			"logs/channels/ok",
			".hidden",
			"refs/.tmp-renamed-log",
			"refs/.tmp-renamed-log-deadbeef",
			"channels/.dot",
			"channels/foo.lock",
			"../escape",
			"/abs",
			"channels//double",
			"channels/trailing/",
		}
		for _, raw := range badPaths {
			bad := reference.RawName(raw)
			if _, err := s.Lookup(ctx, bad); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Lookup(%q) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.History(ctx, bad); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("History(%q) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.HasHistory(ctx, bad); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("HasHistory(%q) = %v, want ErrInvalidName", raw, err)
			}
			if err := s.AppendHistory(ctx, reflog.AppendRequest{
				Name:      bad,
				NewID:     c1,
				Committer: testIdent(1),
				Message:   "bad",
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("AppendHistory(%q) = %v, want ErrInvalidName", raw, err)
			}
			if err := s.ImportHistory(ctx, bad, nil); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("ImportHistory(%q) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.DeleteHistory(ctx, reflog.DeleteRequest{
				Name:      bad,
				RemoveAll: true,
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("DeleteHistory(%q) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.Expire(ctx, reffiles.ExpireOptions{Name: bad}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Expire(%q) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.TransferHistory(ctx, reflog.TransferRequest{
				Source:      okName,
				Destination: bad,
				Committer:   testIdent(2),
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("TransferHistory(ok -> %q) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.Update(ctx, reference.Batch{
				Updates: []reference.Update{{Name: bad, Old: reference.ExpectAny(), New: reference.Unchanged()}},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Update(Unchanged %q) = %v, want ErrInvalidName", raw, err)
			}
			// Multi-step batch with an unsafe second operand must reject upfront before step 0 writes to disk.
			if _, err := s.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: okName, New: reference.SetDirect(c1)},
					{Name: bad, New: reference.SetDirect(c2)},
				},
			}); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("Update([ok, %q]) = %v, want ErrInvalidName", raw, err)
			}
			if _, err := s.Lookup(ctx, okName); !errors.Is(err, reference.ErrNotExist) {
				t.Fatalf("okName written before rejecting %q: Lookup = %v", raw, err)
			}
			if _, err := s.Update(ctx, reference.Batch{
				Updates: []reference.Update{
					{Name: okName, NoDeref: true, New: reference.SetSymbolic(bad)},
				},
			}); !errors.Is(err, reference.ErrInvalidNewValue) {
				t.Fatalf("Update(ok -> Symbolic(%q)) = %v, want ErrInvalidNewValue", raw, err)
			}
		}

		// Corrupt packed-refs containing a reserved/unsafe path fails with ErrCorrupt.
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte(c1.String()+" refs/.dot\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Lookup(ctx, okName); !errors.Is(err, reference.ErrCorrupt) {
			t.Fatalf("Lookup with unsafe packed-refs record = %v, want ErrCorrupt", err)
		}
		_ = os.Remove(filepath.Join(root, "packed-refs"))

		// When an unrelated custom reference literally named "refs" exists on disk,
		// transferring channels/alpha -> channels/beta falls back to logs/ without ENOTDIR.
		refsFileRef := reference.MustNewName("refs")
		alpha := reference.MustNewName("channels/alpha")
		beta := reference.MustNewName("channels/beta")
		logIn := reflog.Input{Committer: testIdent(10), Message: "seed"}
		if _, err := s.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: refsFileRef, New: reference.SetDirect(c1), Log: opt.Of(logIn)},
				{Name: alpha, New: reference.SetDirect(c2), Log: opt.Of(logIn)},
			},
		}); err != nil {
			t.Fatalf("seed custom 'refs' file and channels/alpha: %v", err)
		}
		if _, err := s.TransferHistory(ctx, reflog.TransferRequest{
			Source:      alpha,
			Destination: beta,
			RecordLog:   true,
			Committer:   testIdent(20),
		}); err != nil {
			t.Fatalf("TransferHistory(channels/alpha -> channels/beta) with unrelated 'refs' file failed: %v", err)
		}
		if val, err := s.Lookup(ctx, beta); err != nil || val.TargetID() != c2 {
			t.Fatalf("Lookup(channels/beta) = (%v, %v), want %s", val, err, c2)
		}

		// When a compatibility validator (ProfileNativeUpdateRef) admits non-member
		// paths and packed-refs holds a non-member record, loose still shadows packed
		// during Update (REQ-reference-files-loose-first, REQ-reference-files-broken-shadow).
		compatDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(compatDir, "packed-refs"), []byte(c1.String()+" foo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(compatDir, "foo"), []byte(c2.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		compatStore, err := reffiles.Open(ctx, compatDir, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			MemberFilter:     testIsGitDirMember,
			Validator:        testNativeUpdateRefValidator{},
		})
		if err != nil {
			t.Fatal(err)
		}
		head := reference.MustNewName("HEAD")
		foo := reference.MustNewName("foo")
		if _, err := compatStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: head, NoDeref: true, New: reference.SetSymbolic(foo)}},
		}); err != nil {
			t.Fatal(err)
		}
		// ExpectID(c1) must fail because loose foo=c2 shadows packed foo=c1.
		if _, err := compatStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: head, Old: reference.ExpectID(c1), New: reference.SetDirect(c1)}},
		}); !errors.Is(err, reference.ErrWrongOldValue) {
			t.Fatalf("dereferenced HEAD -> foo with stale packed c1 = %v, want ErrWrongOldValue", err)
		}
		if _, err := compatStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: head, Old: reference.ExpectID(c2), New: reference.SetDirect(c1)}},
		}); err != nil {
			t.Fatalf("dereferenced HEAD -> foo with current loose c2 failed: %v", err)
		}
	})
}

func TestEachPeeledShadowingValidationAndRapid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	tagObj1 := oid(t, object.SHA1, '3')
	tagObj2 := oid(t, object.SHA1, '4')
	peeled1 := oid(t, object.SHA1, '5')
	peeled2 := oid(t, object.SHA1, '6')

	root := t.TempDir()
	packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
		{Name: reference.MustNewName("refs/heads/packed"), ID: c1},
		{Name: reference.MustNewName("refs/tags/bad..packed"), ID: tagObj1, PeeledID: peeled1},
		{Name: reference.MustNewName("refs/tags/shadowed"), ID: tagObj1, PeeledID: peeled1},
		{Name: reference.MustNewName("refs/tags/unpeeled"), ID: tagObj2},
		{Name: reference.MustNewName("refs/tags/v1"), ID: tagObj2, PeeledID: peeled2},
	}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "packed-refs"), packedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "refs", "tags"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Loose shadowed tag overrides packed peeled entry with unpeeled loose direct value.
	if err := os.WriteFile(filepath.Join(root, "refs", "tags", "shadowed"), []byte(c2.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-IncludeInScan root file FOO and forbidden symbolic target in refs/heads/bad-sym.
	if err := os.WriteFile(filepath.Join(root, "FOO"), []byte("corrupt-non-scan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "refs", "heads", "bad-sym"), []byte("ref: FOO\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rawStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	ps, ok := reference.UnwrapAs[reference.PeeledScanner](rawStore)
	if !ok {
		t.Fatalf("*reffiles.Store does not satisfy reference.PeeledScanner")
	}

	// Unvalidated store: refs/tags/bad..packed and refs/tags/v1 keep PeeledID, shadowed and unpeeled have none.
	gotRaw := make(map[string]reference.Ref)
	if err := ps.EachPeeled(ctx, "refs/tags/", func(r reference.Ref) error {
		gotRaw[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("rawStore.EachPeeled: %v", err)
	}
	if p, ok := gotRaw["refs/tags/v1"].Value.PeeledID(); !ok || p != peeled2 {
		t.Fatalf("raw v1 PeeledID = (%s, %v), want (%s, true)", p, ok, peeled2)
	}
	if p, ok := gotRaw["refs/tags/bad..packed"].Value.PeeledID(); !ok || p != peeled1 {
		t.Fatalf("raw bad..packed PeeledID = (%s, %v), want (%s, true)", p, ok, peeled1)
	}
	if p, ok := gotRaw["refs/tags/shadowed"].Value.PeeledID(); ok || p.IsSet() {
		t.Fatalf("shadowed loose tag leaked packed PeeledID: (%s, %v)", p, ok)
	}
	if p, ok := gotRaw["refs/tags/unpeeled"].Value.PeeledID(); ok || p.IsSet() {
		t.Fatalf("unpeeled packed tag reported PeeledID: (%s, %v)", p, ok)
	}

	// Validated store: routes through EachPeeledValidated, omitting FOO, coercing bad..packed and bad-sym to Broken,
	// and preserving peeled2 on refs/tags/v1.
	valStore := rawStore.BindValidator(testDefaultValidator{})
	gotVal := make(map[string]reference.Ref)
	if err := valStore.EachPeeled(ctx, "", func(r reference.Ref) error {
		gotVal[r.Name] = r
		return nil
	}); err != nil {
		t.Fatalf("valStore.EachPeeled: %v", err)
	}
	if _, leaked := gotVal["FOO"]; leaked {
		t.Fatalf("valStore.EachPeeled leaked non-IncludeInScan FOO")
	}
	if b := gotVal["refs/tags/bad..packed"]; !b.Broken || !b.Value.IsZero() {
		t.Fatalf("valStore bad..packed = %+v, want Broken with zero Value", b)
	}
	if bs := gotVal["refs/heads/bad-sym"]; !bs.Broken || !bs.Value.IsZero() {
		t.Fatalf("valStore bad-sym = %+v, want Broken with zero Value", bs)
	}
	if v1 := gotVal["refs/tags/v1"]; v1.Broken {
		t.Fatalf("valStore v1 Broken: %+v", v1)
	} else if p, ok := v1.Value.PeeledID(); !ok || p != peeled2 {
		t.Fatalf("valStore v1 PeeledID = (%s, %v), want (%s, true)", p, ok, peeled2)
	}

	// NUL prefix returns nil without error; operational validator error propagates.
	if err := valStore.EachPeeled(ctx, "refs/\x00bad", func(reference.Ref) error {
		t.Fatalf("unexpected callback on NUL prefix")
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled(NUL prefix) = %v, want nil", err)
	}
	opErr := errors.New("validator backend fault")
	errStore := rawStore.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return opErr
		}
		return nil
	}))
	if err := errStore.EachPeeled(ctx, "", func(reference.Ref) error { return nil }); !errors.Is(err, opErr) {
		t.Fatalf("errStore.EachPeeled = %v, want %v", err, opErr)
	}

	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()
		var recs []files.PackedRecord
		wantPeeled := make(map[string]object.ID)
		names := []string{"refs/tags/a", "refs/tags/b", "refs/tags/c"}
		for _, n := range names {
			if rapid.Bool().Draw(rt, "inPacked_"+n) {
				hasPeel := rapid.Bool().Draw(rt, "hasPeel_"+n)
				rec := files.PackedRecord{Name: reference.MustNewName(n), ID: tagObj1}
				if hasPeel {
					rec.PeeledID = peeled1
				}
				recs = append(recs, rec)
				if hasPeel {
					wantPeeled[n] = peeled1
				}
			}
		}
		fullyPeeled := rapid.Bool().Draw(rt, "fullyPeeled")
		wantCertified := make(map[string]bool, len(recs))
		for _, rec := range recs {
			if rec.PeeledID.IsSet() || fullyPeeled {
				wantCertified[rec.Name.String()] = true
			}
		}
		if len(recs) > 0 {
			pb, fErr := files.FormatPackedRefs(object.SHA1, recs, true, fullyPeeled)
			if fErr != nil {
				rt.Fatal(fErr)
			}
			if wErr := os.WriteFile(filepath.Join(dir, "packed-refs"), pb, 0o644); wErr != nil {
				rt.Fatal(wErr)
			}
		}
		st, oErr := reffiles.Open(ctx, dir, object.SHA1, reffiles.DefaultOptions())
		if oErr != nil {
			rt.Fatal(oErr)
		}
		for _, n := range names {
			if rapid.Bool().Draw(rt, "looseShadow_"+n) {
				if uErr := reference.Apply(ctx, st, reference.Update{
					Name: reference.MustNewName(n),
					New:  reference.SetDirect(c1),
				}); uErr != nil {
					rt.Fatal(uErr)
				}
				delete(wantPeeled, n)
				delete(wantCertified, n)
			}
		}
		if sErr := st.BindValidator(testDefaultValidator{}).EachPeeled(ctx, "refs/tags/", func(r reference.Ref) error {
			gotP, hasP := r.Value.PeeledID()
			expP, expHas := wantPeeled[r.Name]
			if hasP != expHas || gotP != expP {
				rt.Fatalf("%s PeeledID = (%s, %v), want (%s, %v)", r.Name, gotP, hasP, expP, expHas)
			}
			if r.PeelCertified != wantCertified[r.Name] {
				rt.Fatalf("%s PeelCertified = %v, want %v", r.Name, r.PeelCertified, wantCertified[r.Name])
			}
			return nil
		}); sErr != nil {
			rt.Fatal(sErr)
		}
	})
}
