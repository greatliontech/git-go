package mailmap_test

import (
	"bytes"
	"context"
	"github.com/greatliontech/git-go/lib/opt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNilMailmapEmptyMailmapAndMapperFunc(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-inputs",
		"REQ-mailmap-stable",
		"REQ-mailmap-original",
		"REQ-mailmap-success",
		"REQ-mailmap-finite",
	)

	var nilMap *mailmap.Mailmap
	if nilMap.Len() != 0 || nilMap.Entries() != nil {
		t.Fatalf("nil *Mailmap = (Len=%d, Entries=%v)", nilMap.Len(), nilMap.Entries())
	}
	if got := nilMap.MapIdentity("Orig", "orig@x"); got != (mailmap.Identity{Name: "Orig", Email: "orig@x"}) {
		t.Fatalf("nilMap.MapIdentity = %+v", got)
	}
	origObjID := object.Identity{
		Name:  "Orig",
		Email: "orig@x",
		When:  object.RecordedTime{Seconds: 1_700_000_123, OffsetMinutes: -300},
	}
	if got := nilMap.MapObjectIdentity(origObjID); got != origObjID {
		t.Fatalf("nilMap.MapObjectIdentity = %+v, want %+v", got, origObjID)
	}

	emptyMap := mailmap.NewFromEntries(nil)
	if emptyMap.Len() != 0 || emptyMap.Entries() != nil {
		t.Fatalf("empty Mailmap = (Len=%d, Entries=%v)", emptyMap.Len(), emptyMap.Entries())
	}
	if got := emptyMap.MapIdentity("Orig", "orig@x"); got != (mailmap.Identity{Name: "Orig", Email: "orig@x"}) {
		t.Fatalf("emptyMap.MapIdentity = %+v", got)
	}

	var nilFn mailmap.IdentityMapperFunc
	if got := nilFn.MapIdentity("Orig", "orig@x"); got != (mailmap.Identity{Name: "Orig", Email: "orig@x"}) {
		t.Fatalf("nil IdentityMapperFunc.MapIdentity = %+v", got)
	}
	fn := mailmap.IdentityMapperFunc(func(name, email string) mailmap.Identity {
		return mailmap.Identity{Name: name + "!", Email: "mapped+" + email}
	})
	if got := fn.MapIdentity("A", "a@x"); got != (mailmap.Identity{Name: "A!", Email: "mapped+a@x"}) {
		t.Fatalf("IdentityMapperFunc.MapIdentity = %+v", got)
	}
}

func TestMailmapEntryImmutabilityAndOriginalObjectPreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-stable",
		"REQ-mailmap-no-write",
		"REQ-mailmap-original",
	)

	input := []mailmap.Entry{
		{
			OldEmail:    "author@old.example",
			NewName:     "Canonical Author",
			HasNewName:  true,
			NewEmail:    "author@new.example",
			HasNewEmail: true,
			Origin:      mailmap.SourceOrigin{Kind: mailmap.SourceBytes, Name: "inline"},
			Unit:        1,
		},
	}
	m := mailmap.NewFromEntries(input)

	// Mutating caller input slice after NewFromEntries must not affect m.
	input[0].NewName = "Mutated Caller Name"
	input[0].OldEmail = "mutated@example"

	// Mutating returned Entries() slice must not affect m.
	copied := m.Entries()
	if len(copied) != 1 {
		t.Fatalf("len(Entries()) = %d, want 1", len(copied))
	}
	copied[0].NewName = "Mutated Returned Copy"

	if got := m.MapIdentity("Old", "author@old.example"); got != (mailmap.Identity{
		Name:  "Canonical Author",
		Email: "author@new.example",
	}) {
		t.Fatalf("MapIdentity after slice mutations = %+v", got)
	}

	// Stored commit and tag objects remain completely unchanged when mapping
	// their parsed object.Identity views.
	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	tree := mustBuildTree(t, store)
	origAuthor := object.Identity{
		Name:  "Legacy Name",
		Email: "AUTHOR@OLD.EXAMPLE",
		When:  object.RecordedTime{Seconds: 1_650_000_000, OffsetMinutes: 120},
	}
	origCommitter := object.Identity{
		Name:  "Unmapped Committer",
		Email: "committer@example",
		When:  object.RecordedTime{Seconds: 1_650_000_050, OffsetMinutes: -420},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree,
		Author:    origAuthor,
		Committer: origCommitter,
		Message:   object.NewStringContent("subject\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit: %v", err)
	}
	rawBefore, err := object.ReadAll(ctx, commit)
	if err != nil {
		t.Fatalf("ReadAll(commit): %v", err)
	}
	idBefore := commit.ID()

	taggerIdent := origAuthor
	tag, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(taggerIdent),
		Message: object.NewStringContent("tag\n"),
	})
	if err != nil {
		t.Fatalf("NewTag: %v", err)
	}

	parsedAuthor, err := commit.Author(ctx)
	if err != nil {
		t.Fatalf("commit.Author: %v", err)
	}
	mappedAuthor := m.MapObjectIdentity(parsedAuthor)
	if mappedAuthor != (object.Identity{
		Name:  "Canonical Author",
		Email: "author@new.example",
		When:  origAuthor.When,
	}) {
		t.Fatalf("mappedAuthor = %+v", mappedAuthor)
	}

	parsedCommitter, err := commit.Committer(ctx)
	if err != nil {
		t.Fatalf("commit.Committer: %v", err)
	}
	if got := m.MapObjectIdentity(parsedCommitter); got != origCommitter {
		t.Fatalf("unmapped committer changed: %+v", got)
	}

	parsedTagger, hasTagger, err := tag.Tagger(ctx)
	if err != nil || !hasTagger {
		t.Fatalf("tag.Tagger = (%+v, %v, %v)", parsedTagger, hasTagger, err)
	}
	if got := m.MapObjectIdentity(parsedTagger); got.Name != "Canonical Author" || got.When != origAuthor.When {
		t.Fatalf("mapped tagger = %+v", got)
	}

	rawAfter, err := object.ReadAll(ctx, commit)
	if err != nil {
		t.Fatalf("ReadAll(commit) after mapping: %v", err)
	}
	authorAfter, err := commit.Author(ctx)
	if err != nil {
		t.Fatalf("commit.Author after mapping: %v", err)
	}
	if commit.ID() != idBefore || !bytes.Equal(rawBefore, rawAfter) || authorAfter != origAuthor {
		t.Fatal("stored commit content, ID, or parsed Author view mutated by mailmap")
	}
}

func TestMailmapASCIICaseMatchingWithoutUnicodeFolding(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-match",
		"REQ-mailmap-once",
	)

	raw := strings.Join([]string{
		"PreservedCase <CANON@Example.COM> OldAscii <old.user@example.com>",
		"Accented <accent@x> Émile <é@x>",
		"KelvinRule <kelvin@x> kname <k@x>",
		"LongSRule <longs@x> sname <s@x>",
		"DotlessIRule <dotless@x> iname <i@x>",
	}, "\n") + "\n"

	entries := mailmap.ParseBytes([]byte(raw), mailmap.SourceOrigin{})
	m := mailmap.NewFromEntries(entries)

	// ASCII letters fold case-insensitively while preserving replacement case.
	if got := m.MapIdentity("OLDASCII", "OLD.USER@EXAMPLE.COM"); got != (mailmap.Identity{
		Name:  "PreservedCase",
		Email: "CANON@Example.COM",
	}) {
		t.Fatalf("ASCII fold lookup = %+v", got)
	}

	// Exact UTF-8 byte match succeeds, including ASCII letters mixed with UTF-8.
	if got := m.MapIdentity("ÉMILE", "é@X"); got != (mailmap.Identity{
		Name:  "Accented",
		Email: "accent@x",
	}) {
		t.Fatalf("exact UTF-8 + ASCII fold lookup = %+v", got)
	}

	// Non-ASCII UTF-8 letters must NOT Unicode-fold (é != É, Kelvin sign U+212A
	// != k, long s U+017F != s, Turkish dotless U+0131 / dotted U+0130 != i/I).
	unicodeNonMatches := []mailmap.Identity{
		{Name: "émile", Email: "é@x"},
		{Name: "Émile", Email: "É@x"},
		{Name: "\u212aname", Email: "k@x"},
		{Name: "kname", Email: "\u212a@x"},
		{Name: "\u017fname", Email: "s@x"},
		{Name: "sname", Email: "\u017f@x"},
		{Name: "\u0131name", Email: "i@x"},
		{Name: "\u0130name", Email: "i@x"},
	}
	for _, id := range unicodeNonMatches {
		if got := m.MapIdentity(id.Name, id.Email); got != id {
			t.Fatalf("Unicode-folded false match for (%q, %q): got %+v", id.Name, id.Email, got)
		}
	}
}

func TestMailmapPrecedenceSimpleOrderSpecificOrderAndSinglePass(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-simple-order",
		"REQ-mailmap-specific-order",
		"REQ-mailmap-specific",
		"REQ-mailmap-once",
		"REQ-mailmap-success",
	)

	raw := strings.Join([]string{
		// 1. Earlier specific entry must beat later generic simple entry.
		"SpecificEarly <spec@x> Old Name <old@x>",
		// 2. Repeated simple entries update canonical name and email independently.
		"File <file@x> <old@x>",
		"OnlyName <old@x>",
		"<old@x>",
		// 3. Name-only simple followed by email-only simple merges both fields.
		"FirstSimpleName <merge@x>",
		"<merged-new@x> <MERGE@x>",
		// 4. Repeated specific entries overwrite the entire mapping, clearing an
		//    earlier canonical name when the later specific entry omits it.
		"InitialSpecName <init-spec@x> SpecTarget <overwrite@x>",
		"<final-spec@x> spectarget <OVERWRITE@x>",
		"GenericForOverwrite <gen-over@x> <overwrite@x>",
		// 5. Specific no-op entry? Note: pair 1 requires non-empty email, so a
		//    specific entry always sets HasNewEmail=true via ParseBytes; test
		//    synthetic HasOldName=true && !HasNewName && !HasNewEmail via
		//    NewFromEntries below as well.
		// 6. Chained A -> B -> C rules must apply once, never transitively.
		"StepB <b@chain.x> StepA <a@chain.x>",
		"StepC <c@chain.x> StepB <b@chain.x>",
		"StepCGeneric <cg@chain.x> <b@chain.x>",
	}, "\n") + "\n"

	entries := mailmap.ParseBytes([]byte(raw), mailmap.SourceOrigin{})
	m := mailmap.NewFromEntries(entries)

	// Specific entry beats later simple entries even across ASCII case differences.
	if got := m.MapIdentity("old name", "OLD@X"); got != (mailmap.Identity{
		Name:  "SpecificEarly",
		Email: "spec@x",
	}) {
		t.Fatalf("specific vs later simple = %+v", got)
	}

	// Non-matching name falls back to merged simple entry (OnlyName + file@x).
	if got := m.MapIdentity("Other Person", "OLD@X"); got != (mailmap.Identity{
		Name:  "OnlyName",
		Email: "file@x",
	}) {
		t.Fatalf("merged simple fallback = %+v", got)
	}

	// Independent simple updates: name from entry 1 + email from entry 2.
	if got := m.MapIdentity("Anyone", "merge@x"); got != (mailmap.Identity{
		Name:  "FirstSimpleName",
		Email: "merged-new@x",
	}) {
		t.Fatalf("independent simple merge = %+v", got)
	}

	// Repeated specific entry replaced InitialSpecName with absent name; must
	// retain original input name ("SpecTarget") rather than inheriting either
	// InitialSpecName or GenericForOverwrite!
	if got := m.MapIdentity("SpecTarget", "overwrite@x"); got != (mailmap.Identity{
		Name:  "SpecTarget",
		Email: "final-spec@x",
	}) {
		t.Fatalf("repeated specific full overwrite = %+v", got)
	}
	if got := m.MapIdentity("Unmatched", "overwrite@x"); got != (mailmap.Identity{
		Name:  "GenericForOverwrite",
		Email: "gen-over@x",
	}) {
		t.Fatalf("overwrite fallback to simple = %+v", got)
	}

	// Single-pass lookup: StepA <a@chain.x> -> StepB <b@chain.x> (never StepC!).
	if got := m.MapIdentity("StepA", "a@chain.x"); got != (mailmap.Identity{
		Name:  "StepB",
		Email: "b@chain.x",
	}) {
		t.Fatalf("single-pass chain lookup = %+v", got)
	}

	// Synthetic specific entry with neither canonical field set overrides a
	// generic entry and leaves the matched identity untouched.
	synth := mailmap.NewFromEntries([]mailmap.Entry{
		{
			OldEmail:    "synth@x",
			NewName:     "GenericSynth",
			HasNewName:  true,
			NewEmail:    "gen@synth.x",
			HasNewEmail: true,
		},
		{
			OldEmail:   "synth@x",
			OldName:    "KeepExact",
			HasOldName: true,
		},
	})
	if got := synth.MapIdentity("keepexact", "SYNTH@X"); got != (mailmap.Identity{
		Name:  "keepexact",
		Email: "SYNTH@X",
	}) {
		t.Fatalf("synthetic empty specific entry = %+v", got)
	}
}

func referenceResolveIdentity(entries []mailmap.Entry, name, email string) mailmap.Identity {
	asciiLower := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if c >= 'A' && c <= 'Z' {
				b[i] = c + ('a' - 'A')
			}
		}
		return string(b)
	}
	qEmail := asciiLower(email)
	qName := asciiLower(name)

	var emailMatched bool
	var simpleName string
	var hasSimpleName bool
	var simpleEmail string
	var hasSimpleEmail bool

	var hasSpecMatch bool
	var specName string
	var hasSpecName bool
	var specEmail string
	var hasSpecEmail bool

	for _, e := range entries {
		if asciiLower(e.OldEmail) != qEmail {
			continue
		}
		emailMatched = true
		if !e.HasOldName {
			if e.HasNewName {
				simpleName = e.NewName
				hasSimpleName = true
			}
			if e.HasNewEmail {
				simpleEmail = e.NewEmail
				hasSimpleEmail = true
			}
		} else if asciiLower(e.OldName) == qName {
			hasSpecMatch = true
			specName = e.NewName
			hasSpecName = e.HasNewName
			specEmail = e.NewEmail
			hasSpecEmail = e.HasNewEmail
		}
	}

	out := mailmap.Identity{Name: name, Email: email}
	if !emailMatched {
		return out
	}
	if hasSpecMatch {
		if hasSpecName {
			out.Name = specName
		}
		if hasSpecEmail {
			out.Email = specEmail
		}
		return out
	}
	if hasSimpleName {
		out.Name = simpleName
	}
	if hasSimpleEmail {
		out.Email = simpleEmail
	}
	return out
}

func TestMailmapDifferentialReferenceModelRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-mailmap-match",
		"REQ-mailmap-simple-order",
		"REQ-mailmap-specific-order",
		"REQ-mailmap-specific",
		"REQ-mailmap-once",
		"REQ-mailmap-finite",
	)

	emailPool := []string{
		"",
		"a@x",
		"A@X",
		"b@x",
		"B@X",
		"é@x",
		"É@x",
		" space@x ",
	}
	namePool := []string{
		"",
		"Alice",
		"ALICE",
		"Bob",
		"bob",
		"Émile",
		"émile",
		"\vTab\f",
	}

	rapid.Check(t, func(t *rapid.T) {
		nEntries := rapid.IntRange(0, 20).Draw(t, "nEntries")
		entries := make([]mailmap.Entry, nEntries)
		for i := range nEntries {
			hasOldName := rapid.Bool().Draw(t, "hasOldName")
			oldName := ""
			if hasOldName {
				oldName = rapid.SampledFrom(namePool).Draw(t, "oldName")
			}
			hasNewName := rapid.Bool().Draw(t, "hasNewName")
			newName := ""
			if hasNewName {
				newName = rapid.SampledFrom(namePool).Draw(t, "newName")
			}
			hasNewEmail := rapid.Bool().Draw(t, "hasNewEmail")
			newEmail := ""
			if hasNewEmail {
				newEmail = rapid.SampledFrom(emailPool).Draw(t, "newEmail")
			}
			entries[i] = mailmap.Entry{
				OldEmail:    rapid.SampledFrom(emailPool).Draw(t, "oldEmail"),
				OldName:     oldName,
				HasOldName:  hasOldName,
				NewName:     newName,
				HasNewName:  hasNewName,
				NewEmail:    newEmail,
				HasNewEmail: hasNewEmail,
				Unit:        i + 1,
			}
		}

		m := mailmap.NewFromEntries(entries)
		if m.Len() != len(entries) {
			t.Fatalf("Len() = %d, want %d", m.Len(), len(entries))
		}

		for _, qName := range namePool {
			for _, qEmail := range emailPool {
				got := m.MapIdentity(qName, qEmail)
				want := referenceResolveIdentity(entries, qName, qEmail)
				if got != want {
					t.Fatalf("MapIdentity(%q, %q) = %+v, want %+v\nentries=%+v",
						qName, qEmail, got, want, entries)
				}
			}
		}
	})
}
