package fastimport_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestAnonymizerSeedsDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-fast-import-anonymize",
		"REQ-fast-import-anonymize-content",
		"REQ-fast-import-anonymize-seeds",
	)

	// ParseAnonymizeSeed splits on first colon and rejects empty source or explicit empty target.
	if parsed, err := fastimport.ParseAnonymizeSeed("main:public-main"); err != nil || parsed.From != "main" || !parsed.To.IsSet() || parsed.To.ValueOrZero() != "public-main" {
		t.Fatalf("ParseAnonymizeSeed(main:public-main) = (%+v, %v)", parsed, err)
	}
	if selfSeed, err := fastimport.ParseAnonymizeSeed("keep-as-is"); err != nil || selfSeed.From != "keep-as-is" || selfSeed.To.IsSet() {
		t.Fatalf("ParseAnonymizeSeed(keep-as-is) = (%+v, %v)", selfSeed, err)
	}
	for _, bad := range []string{"", ":target", "main:"} {
		if _, err := fastimport.ParseAnonymizeSeed(bad); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("ParseAnonymizeSeed(%q) = %v, want ErrInvalidExportRequest", bad, err)
		}
	}

	// NewAnonymizer validates structured seeds (admitting colons in From, last seed wins).
	if _, err := fastimport.NewAnonymizer(fastimport.AnonymizeSeed{From: ""}); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
		t.Fatalf("NewAnonymizer(empty From) = %v, want ErrInvalidExportRequest", err)
	}
	if _, err := fastimport.NewAnonymizer(fastimport.AnonymizeSeed{From: "k", To: opt.Of("")}); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
		t.Fatalf("NewAnonymizer(empty explicit To) = %v, want ErrInvalidExportRequest", err)
	}

	sha1Orig, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	sha1Seed, _ := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	sha256Orig, _ := object.ParseID(object.SHA256, strings.Repeat("c", 64))

	anon, err := fastimport.NewAnonymizer(
		fastimport.AnonymizeSeed{From: "main", To: opt.Of("first-main")},
		fastimport.AnonymizeSeed{From: "main", To: opt.Of("final-main")}, // last wins
		fastimport.AnonymizeSeed{From: "keepdir"},                        // preserve unchanged
		fastimport.AnonymizeSeed{From: "https://corp:8443", To: opt.Of("https://anon:443")},
		fastimport.AnonymizeSeed{From: "Alice <alice@corp.internal>", To: opt.Of("Maintainer <maint@example.invalid>")},
		fastimport.AnonymizeSeed{From: "<noname@corp.internal>", To: opt.Of("Named <named@example.invalid>")},
		fastimport.AnonymizeSeed{From: "secret-tag\n", To: opt.Of("public-tag\n")},
		fastimport.AnonymizeSeed{From: sha1Orig.String(), To: opt.Of(sha1Seed.String())},
	)
	if err != nil {
		t.Fatalf("NewAnonymizer: %v", err)
	}

	if got := anon.AnonymizeRefSegment("main"); got != "final-main" {
		t.Fatalf("AnonymizeRefSegment(main) = %q, want final-main", got)
	}
	if got := anon.AnonymizePathSegment("keepdir"); got != "keepdir" {
		t.Fatalf("AnonymizePathSegment(keepdir) = %q, want keepdir", got)
	}
	if got := anon.AnonymizePathSegment("https://corp:8443"); got != "https://anon:443" {
		t.Fatalf("AnonymizePathSegment(colon seed) = %q", got)
	}
	p1 := anon.AnonymizePathSegment("secret.txt")
	if p1 != anon.AnonymizePathSegment("secret.txt") || strings.Contains(p1, "secret") {
		t.Fatalf("AnonymizePathSegment stability/concealment failed: %q", p1)
	}
	if n, e := anon.AnonymizeIdentity("Alice", "alice@corp.internal"); n != "Maintainer" || e != "maint@example.invalid" {
		t.Fatalf("seeded identity = (%q, %q)", n, e)
	}
	if n, e := anon.AnonymizeIdentity("", "noname@corp.internal"); n != "Named" || e != "named@example.invalid" {
		t.Fatalf("empty-name seeded identity = (%q, %q)", n, e)
	}
	// AnonymizeBlob returns an independent slice copy on every call.
	blob1 := anon.AnonymizeBlob(sha1Orig)
	origBlob := string(blob1)
	blob1[0] ^= 0xff
	if got := string(anon.AnonymizeBlob(sha1Orig)); got != origBlob {
		t.Fatalf("AnonymizeBlob aliased internal cache: got %q, want %q", got, origBlob)
	}
	bn, be := anon.AnonymizeIdentity("Bob", "bob@corp.internal")
	bn2, be2 := anon.AnonymizeIdentity("Bob", "bob@corp.internal")
	if bn != bn2 || be != be2 || strings.Contains(bn+be, "bob") || strings.Contains(bn+be, "corp") {
		t.Fatalf("generated identity = (%q, %q)", bn, be)
	}
	if got := string(anon.AnonymizeTagMessage([]byte("secret-tag\n"))); got != "public-tag\n" {
		t.Fatalf("seeded tag message = %q", got)
	}
	if got := anon.AnonymizeObjectID(sha1Orig); got != sha1Seed {
		t.Fatalf("seeded OID = %s, want %s", got, sha1Seed)
	}
	mapped256 := anon.AnonymizeObjectID(sha256Orig)
	if !mapped256.IsSet() || mapped256.IsNull() || mapped256.Format() != object.SHA256 || mapped256 == sha256Orig {
		t.Fatalf("SHA-256 synthetic OID invalid: %v", mapped256)
	}
	if anon.AnonymizeObjectID(sha256Orig) != mapped256 {
		t.Fatalf("SHA-256 synthetic OID not stable")
	}

	// Zero-value &DefaultAnonymizer{} works without panicking.
	var zero fastimport.DefaultAnonymizer
	if zero.AnonymizePathSegment("a") == "" || zero.AnonymizeRefSegment("b") == "" || len(zero.AnonymizeBlob(sha1Orig)) == 0 {
		t.Fatalf("zero-value DefaultAnonymizer failed")
	}
}

type badAnonymizer struct {
	badPath          bool
	badRef           bool
	badIdent         bool
	badIdentTrailing bool
	badOID           bool
}

func (b badAnonymizer) AnonymizePathSegment(seg string) string {
	if b.badPath {
		return "bad/seg"
	}
	return "ok-" + seg
}

func (b badAnonymizer) AnonymizeRefSegment(seg string) string {
	if b.badRef {
		return "bad ref"
	}
	return "ok-" + seg
}

func (b badAnonymizer) AnonymizeIdentity(_, _ string) (string, string) {
	if b.badIdent {
		return "bad\nname", "bad>email"
	}
	if b.badIdentTrailing {
		return "Trailing ", "anon@example.invalid"
	}
	return "Anon", "anon@example.invalid"
}

func (b badAnonymizer) AnonymizeBlob(_ object.ID) []byte       { return []byte("x\n") }
func (b badAnonymizer) AnonymizeCommitMessage(_ []byte) []byte { return []byte("m\n") }
func (b badAnonymizer) AnonymizeTagMessage(_ []byte) []byte    { return []byte("t\n") }
func (b badAnonymizer) AnonymizeObjectID(id object.ID) object.ID {
	if b.badOID {
		return reference.NullID(id.Format())
	}
	mapped, _ := object.ParseID(id.Format(), strings.Repeat("9", id.Format().HexSize()))
	return mapped
}

func TestExportRejectsSyntaxBreakingCustomAnonymizer(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-fast-import-anonymize", "REQ-fast-import-anonymize-content")

	ctx := context.Background()
	objs := newTestMemObjectStore(object.SHA1)
	refs := newTestMemRefStore(object.SHA1)
	stream := strings.Join([]string{
		"commit refs/heads/main",
		"mark :1",
		"author Alice <alice@example.com> 1700000000 +0000",
		"committer Bob <bob@example.com> 1700000000 +0000",
		"data 5",
		"init",
		"M 100644 inline dir/file.txt",
		"data 3",
		"hi",
		"",
		"done",
		"",
	}, "\n")
	imp := fastimport.DefaultImportOptions()
	imp.Format = object.SHA1
	imp.Objects = objs
	imp.Persister = objs
	imp.Refs = refs
	imp.Updater = refs
	imp.Input = strings.NewReader(stream)
	res, err := fastimport.Import(ctx, imp)
	if err != nil {
		t.Fatalf("Import fixture: %v", err)
	}

	for name, tc := range map[string]struct {
		anon   fastimport.Anonymizer
		noData bool
	}{
		"badPath":          {anon: badAnonymizer{badPath: true}},
		"badRef":           {anon: badAnonymizer{badRef: true}},
		"badIdent":         {anon: badAnonymizer{badIdent: true}},
		"badIdentTrailing": {anon: badAnonymizer{badIdentTrailing: true}},
		"badOID":           {anon: badAnonymizer{badOID: true}, noData: true},
	} {
		var out bytes.Buffer
		exp := fastimport.DefaultExportOptions()
		exp.Format = object.SHA1
		exp.Objects = objs
		exp.Selected = []fastimport.ExportRefSelection{{Name: reference.MustNewName("refs/heads/main"), ID: res.Marks[1]}}
		exp.Anonymizer = tc.anon
		exp.NoData = tc.noData
		exp.Output = &out
		if _, err := fastimport.Export(ctx, exp); !errors.Is(err, fastimport.ErrInvalidExportRequest) {
			t.Fatalf("%s: Export err = %v, want ErrInvalidExportRequest", name, err)
		}
	}

	// Malformed commit headers (missing committer, extra spaces, trailing space/CR, bad minutes, epoch overflow)
	// fall back cleanly under anonymization so the exported stream imports cleanly via fastimport.Import.
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = objs.Persist(ctx, emptyTree)
	for name, rawCommit := range map[string]string{
		"missingCommitter": "tree " + emptyTree.ID().String() + "\nauthor Alice <a@e> 1700000000 +0000\n\nmsg\n",
		"extraSpacesDate":  "tree " + emptyTree.ID().String() + "\ncommitter Bob <b@e> 1700000000  +0000\n\nmsg\n",
		"trailingCRDate":   "tree " + emptyTree.ID().String() + "\ncommitter Bob <b@e> 1700000000 +0000\r\n\nmsg\n",
		"badMinutesDate":   "tree " + emptyTree.ID().String() + "\ncommitter Bob <b@e> 1700000000 +0099\n\nmsg\n",
		"overflowEpoch":    "tree " + emptyTree.ID().String() + "\ncommitter Bob <b@e> 999999999999999999999 +0000\n\nmsg\n",
	} {
		h, hErr := object.NewObjectHasher(object.SHA1, object.KindCommit, uint64(len(rawCommit)))
		if hErr != nil {
			t.Fatalf("%s hasher: %v", name, hErr)
		}
		_, _ = h.Write([]byte(rawCommit))
		cmID, sErr := h.SumID()
		if sErr != nil {
			t.Fatalf("%s SumID: %v", name, sErr)
		}
		rawObj, oErr := object.NewLazyObject(cmID, object.KindCommit, object.NewStringContent(rawCommit), objs)
		if oErr != nil {
			t.Fatalf("%s NewLazyObject: %v", name, oErr)
		}
		if pErr := objs.Persist(ctx, rawObj); pErr != nil {
			t.Fatalf("%s Persist: %v", name, pErr)
		}
		var out bytes.Buffer
		anon, _ := fastimport.NewAnonymizer()
		exp := fastimport.DefaultExportOptions()
		exp.Format = object.SHA1
		exp.Objects = objs
		exp.Selected = []fastimport.ExportRefSelection{{Name: reference.MustNewName("refs/heads/main"), ID: cmID}}
		exp.Anonymizer = anon
		exp.Output = &out
		if _, err := fastimport.Export(ctx, exp); err != nil {
			t.Fatalf("%s anonymized Export failed: %v", name, err)
		}
		rtObjs := newTestMemObjectStore(object.SHA1)
		rtRefs := newTestMemRefStore(object.SHA1)
		rtImp := fastimport.DefaultImportOptions()
		rtImp.Format = object.SHA1
		rtImp.Objects = rtObjs
		rtImp.Persister = rtObjs
		rtImp.Refs = rtRefs
		rtImp.Updater = rtRefs
		rtImp.Input = bytes.NewReader(out.Bytes())
		if _, err := fastimport.Import(ctx, rtImp); err != nil {
			t.Fatalf("%s round-trip Import of anonymized malformed commit failed: %v\n%s", name, err, out.String())
		}
	}
}
