package fsck_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/files"
	"pgregory.net/rapid"
)

func TestOptionsZeroValueVsDefaultOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	def := fsck.DefaultRefVerifyOptions()
	if !def.CheckNames || !def.CheckTargets || def.VerifyRefName != nil {
		t.Fatalf("DefaultOptions() = %+v, want CheckNames=true, CheckTargets=true, VerifyRefName=nil", def)
	}
	var zero fsck.RefVerifyOptions
	if zero.CheckNames || zero.CheckTargets || zero.VerifyRefName != nil {
		t.Fatalf("zero Options = %+v, want all false/nil", zero)
	}

	resolved, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatal(err)
	}

	// Zero Options skips CheckBadRefName, CheckBadHeadTarget, and CheckSymrefTargetIsNotARef
	// while still catching structural framing failure and null OIDs.
	customHead := reference.Ref{
		Name:      "HEAD",
		ValidName: reference.MustNewName("HEAD"),
		Value:     reference.MustSymbolic(reference.MustNewName("channels/stable")),
	}
	if fs := fsck.VerifyRef(resolved, customHead, zero); len(fs) != 0 {
		t.Fatalf("VerifyRef(zero, HEAD->channels/stable) = %+v, want empty", fs)
	}
	if fs := fsck.VerifyRef(resolved, customHead, def); len(fs) != 1 || fs[0].Check != fsck.CheckBadHeadTarget {
		t.Fatalf("VerifyRef(def, HEAD->channels/stable) = %+v, want [badHeadTarget]", fs)
	}

	customLeaf := reference.Ref{
		Name:      "FOO",
		ValidName: reference.MustNewName("FOO"),
		Value:     reference.MustSymbolic(reference.MustNewName("channels/stable")),
	}
	if fs := fsck.VerifyRef(resolved, customLeaf, zero); len(fs) != 0 {
		t.Fatalf("VerifyRef(zero, FOO->channels/stable) = %+v, want empty", fs)
	}
	defLeafFs := fsck.VerifyRef(resolved, customLeaf, def)
	if len(defLeafFs) != 2 || defLeafFs[0].Check != fsck.CheckBadRefName || defLeafFs[1].Check != fsck.CheckSymrefTargetIsNotARef {
		t.Fatalf("VerifyRef(def, FOO->channels/stable) = %+v, want [badRefName, symrefTargetIsNotARef]", defLeafFs)
	}

	// Structural framing failure (e.g. NUL or "../x") still emits CheckBadReferentName under zero Options.
	if fs := fsck.CheckRefTarget(resolved, "FOO", true, object.ID{}, "refs/heads/a\x00b", "FOO", zero); len(fs) != 1 || fs[0].Check != fsck.CheckBadReferentName {
		t.Fatalf("CheckRefTarget(zero, NUL target) = %+v, want [badReferentName]", fs)
	}
	nullID := reference.NullID(object.SHA1)
	if fs := fsck.CheckRefTarget(resolved, "FOO", false, nullID, "", "FOO", zero); len(fs) != 1 || fs[0].Check != fsck.CheckBadRefOid {
		t.Fatalf("CheckRefTarget(zero, null OID) = %+v, want [badRefOid]", fs)
	}

	// Physical store with VerifyRefName set: VerifyRefs(..., RefVerifyOptions{}) suppresses CheckBadRefName
	// and CheckSymrefTargetIsNotARef, whereas custom Options.VerifyRefName overrides the store's predicate.
	root := t.TempDir()
	c1 := hexID(t, object.SHA1, '1')
	if err := os.WriteFile(filepath.Join(root, "CUSTOM"), []byte("ref: channels/stable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte("# pack-refs with: sorted \n"+c1.String()+" PACKED_ONE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := reffiles.Open(ctx, root, object.SHA1, nativeFilesOptions())
	if err != nil {
		t.Fatal(err)
	}
	// Clear MemberFilter via RawStore so CUSTOM is visited while keeping store's VerifyRefName.
	rawStore := s.RawStore()

	repZero, err := fsck.VerifyRefs(ctx, rawStore, check.Policy{}, zero)
	if err != nil {
		t.Fatalf("VerifyRefs(zero): %v", err)
	}
	if len(repZero.Findings) != 0 {
		t.Fatalf("VerifyRefs(zero) emitted policy findings: %+v", repZero.Findings)
	}

	repCustomPred, err := fsck.VerifyRefs(ctx, rawStore, check.Policy{}, fsck.RefVerifyOptions{
		CheckNames:   true,
		CheckTargets: false,
		VerifyRefName: func(name string, packed bool) bool {
			if packed {
				return name == "PACKED_ONE"
			}
			return name == "CUSTOM"
		},
	})
	if err != nil {
		t.Fatalf("VerifyRefs(custom VerifyRefName): %v", err)
	}
	if len(repCustomPred.Findings) != 0 {
		t.Fatalf("VerifyRefs(custom VerifyRefName) findings = %+v, want empty", repCustomPred.Findings)
	}

	packedOneLevel := []byte("# pack-refs with: sorted \n" + c1.String() + " PACKED_ONE\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, resolved, "packed-refs", packedOneLevel, zero); !ex || len(fs) != 0 {
		t.Fatalf("VerifyPackedRefs(zero) = (%+v, %v), want empty & true", fs, ex)
	}
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, resolved, "packed-refs", packedOneLevel, def); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckBadRefName {
		t.Fatalf("VerifyPackedRefs(def) = (%+v, %v), want [badRefName] & true", fs, ex)
	}
}

func TestOptionsRapidProperties(t *testing.T) {
	t.Parallel()
	resolved, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		seg1 := rapid.StringMatching(`[a-zA-Z0-9_-]{1,8}`).Draw(rt, "seg1")
		seg2 := rapid.StringMatching(`[a-zA-Z0-9_-]{1,8}`).Draw(rt, "seg2")
		customName := seg1
		if rapid.Bool().Draw(rt, "twoComp") {
			customName = seg1 + "/" + seg2
		}
		target := seg2 + "/" + seg1

		ref := reference.Ref{
			Name:      customName,
			ValidName: reference.MustNewName(customName),
			Value:     reference.MustSymbolic(reference.MustNewName(target)),
		}
		fs := fsck.VerifyRef(resolved, ref, fsck.RefVerifyOptions{})
		for _, f := range fs {
			if f.Check == fsck.CheckBadRefName || f.Check == fsck.CheckSymrefTargetIsNotARef || f.Check == fsck.CheckBadHeadTarget {
				rt.Fatalf("Options{} emitted %s on structurally valid %q -> %q", f.Check, customName, target)
			}
		}
		if strings.HasPrefix(target, "refs/") {
			return
		}
		defFs := fsck.VerifyRef(resolved, ref, fsck.DefaultRefVerifyOptions())
		hasNotARef := false
		for _, f := range defFs {
			if f.Check == fsck.CheckSymrefTargetIsNotARef || f.Check == fsck.CheckBadHeadTarget {
				hasNotARef = true
			}
		}
		if !hasNotARef {
			rt.Fatalf("DefaultOptions() missed target policy finding on %q -> %q: %+v", customName, target, defFs)
		}
	})
}
