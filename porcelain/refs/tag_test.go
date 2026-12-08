package refs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	porcrefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/stipulator/stipulate"
)

type readOnlyObjectReader struct {
	inner object.Reader
}

func (r readOnlyObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

func TestCreateAndDeleteLightweightAnnotatedAndSignedTags(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-tag-compose",
		"REQ-porcelain-tag-config",
		"REQ-porcelain-ref-management-guarantee",
	)

	rig := newRefsRig(t)
	c1 := rig.putCommit(t, map[string]string{"a.txt": "v1\n"}, nil, "init\n", 1700000100)
	c2 := rig.putCommit(t, map[string]string{"a.txt": "v2\n"}, []object.Commit{c1}, "next\n", 1700000200)
	rig.setRef(t, "refs/heads/main", c1.ID())

	tgt := rig.target(t)

	// 1. Lightweight tag.
	lwOpts := porcrefs.DefaultCreateTagOptions()
	lwOpts.Name = "v0.1.0"
	lwRes, err := porcrefs.CreateTag(rig.ctx, tgt, lwOpts)
	if err != nil || lwRes.TagResult.Annotated || lwRes.TagResult.RefTargetID() != c1.ID() {
		t.Fatalf("CreateTag(lightweight) = (%+v, %v)", lwRes, err)
	}

	// Duplicate refused without Force, replaced with Force.
	if _, err := porcrefs.CreateTag(rig.ctx, tgt, lwOpts); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("CreateTag(duplicate without Force) = %v, want ErrPreconditionFailed", err)
	}
	lwOpts.Force = true
	lwOpts.TargetID = c2.ID()
	lwForce, err := porcrefs.CreateTag(rig.ctx, tgt, lwOpts)
	if err != nil || !lwForce.Replaced || lwForce.OldRefID != c1.ID() || lwForce.TagResult.RefTargetID() != c2.ID() {
		t.Fatalf("CreateTag(Force) = (%+v, %v)", lwForce, err)
	}

	// 2. Annotated & signed tag with comment stripping.
	fakeSigner := signature.SignerFunc(func(_ context.Context, payload []byte) ([]byte, error) {
		if len(payload) == 0 {
			return nil, errors.New("empty payload")
		}
		return []byte("-----BEGIN SSH SIGNATURE-----\nU1NIU0lH\n-----END SSH SIGNATURE-----\n"), nil
	})
	tagger := merge.ActorFromIdentity(object.Identity{
		Name:  "Release Bot",
		Email: "bot@example.com",
		When:  object.RecordedTime{Seconds: 1700000300},
	})
	annOpts := porcrefs.DefaultCreateTagOptions()
	annOpts.Name = "v1.0.0"
	annOpts.Annotated = true
	annOpts.Sign = true
	annOpts.Signer = fakeSigner
	annOpts.Tagger = tagger
	annOpts.Message = []byte("Release 1.0.0\n# comment stripped\nBody line\n")

	annRes, err := porcrefs.CreateTag(rig.ctx, tgt, annOpts)
	if err != nil || !annRes.TagResult.Annotated || annRes.TagResult.Prepared == nil || !annRes.TagResult.Prepared.Signed {
		t.Fatalf("CreateTag(signed annotated) = (%+v, %v)", annRes, err)
	}
	if string(annRes.TagResult.Prepared.FinalMessage) != "Release 1.0.0\nBody line\n" {
		t.Fatalf("FinalMessage = %q", string(annRes.TagResult.Prepared.FinalMessage))
	}

	// 3. DeleteTag removes refs/tags/v0.1.0 and refuses missing tags.
	delRes, err := porcrefs.DeleteTag(rig.ctx, tgt, porcrefs.DeleteTagOptions{Name: "v0.1.0"})
	if err != nil || delRes.DeletedID != c2.ID() {
		t.Fatalf("DeleteTag = (%+v, %v)", delRes, err)
	}
	if _, lErr := rig.refs.Lookup(rig.ctx, reference.MustNewName("refs/tags/v0.1.0")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("deleted tag still exists: %v", lErr)
	}
	if _, err := porcrefs.DeleteTag(rig.ctx, tgt, porcrefs.DeleteTagOptions{Name: "v0.1.0"}); !errors.Is(err, porcrefs.ErrPreconditionFailed) {
		t.Fatalf("second DeleteTag = %v, want ErrPreconditionFailed", err)
	}

	// 4. Negative TargetAbbrevLen fails with ErrInvalidOptions, and zero-value CreateTagOptions{}
	// preserves zero CleanupMode/CommentPrefix (retaining # lines instead of silently injecting CleanupStrip).
	if _, err := porcrefs.CreateTag(rig.ctx, tgt, porcrefs.CreateTagOptions{Name: "bad-abbrev", TargetAbbrevLen: -1}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateTag(TargetAbbrevLen=-1) = %v, want ErrInvalidOptions", err)
	}
	zeroRes, err := porcrefs.CreateTag(rig.ctx, tgt, porcrefs.CreateTagOptions{
		Name:      "v-zero",
		Annotated: true,
		Tagger:    tagger,
		Message:   []byte("Title\n# kept in zero-value options\n"),
	})
	if err != nil || string(zeroRes.TagResult.Prepared.FinalMessage) != "Title\n# kept in zero-value options\n" {
		t.Fatalf("zero-value CreateTagOptions FinalMessage = (%q, %v)", zeroRes.TagResult.Prepared.FinalMessage, err)
	}

	// 5. Lightweight CreateTag succeeds over a strictly read-only object.Reader +
	// reference.Store, whereas annotated CreateTag refuses with ErrCapabilityUnavailable.
	roTgt, err := porcrefs.ForStores(readOnlyObjectReader{inner: rig.objs}, rig.refs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(read-only object.Reader): %v", err)
	}
	roLW := porcrefs.DefaultCreateTagOptions()
	roLW.Name = "v-readonly-lw"
	roLW.TargetID = c1.ID()
	if roRes, rErr := porcrefs.CreateTag(rig.ctx, roTgt, roLW); rErr != nil || roRes.TagResult.RefTargetID() != c1.ID() {
		t.Fatalf("CreateTag(lightweight over object.Reader) = (%+v, %v)", roRes, rErr)
	}
	roAnn := porcrefs.DefaultCreateTagOptions()
	roAnn.Name = "v-readonly-ann"
	roAnn.TargetID = c1.ID()
	roAnn.Annotated = true
	roAnn.Tagger = tagger
	roAnn.Message = []byte("annotated\n")
	if _, rErr := porcrefs.CreateTag(rig.ctx, roTgt, roAnn); !errors.Is(rErr, object.ErrCapabilityUnavailable) {
		t.Fatalf("CreateTag(annotated over object.Reader) = %v, want ErrCapabilityUnavailable", rErr)
	}

	// 6. Typed TagRef + TargetRef on CreateTag & DeleteTag, plus deterministic clockless
	// timestamps for lightweight reflog (`HistoryAlways`) and annotated tags (`Tagger.When == nil`).
	if _, err := porcrefs.CreateTag(rig.ctx, tgt, porcrefs.CreateTagOptions{
		Name:   "dup-name",
		TagRef: reference.MustNewName("refs/tags/dup-name"),
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateTag(Name + TagRef) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.CreateTag(rig.ctx, tgt, porcrefs.CreateTagOptions{
		Name:      "dup-target",
		Target:    "main",
		TargetRef: reference.MustNewName("refs/heads/main"),
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateTag(Target + TargetRef) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.CreateTag(rig.ctx, tgt, porcrefs.CreateTagOptions{
		Name:  "nil-clock",
		Clock: object.ClockFunc(nil),
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateTag(typed-nil ClockFunc) = %v, want ErrInvalidOptions", err)
	}

	lwTypedOpts := porcrefs.DefaultCreateTagOptions()
	lwTypedOpts.TagRef = reference.MustNewName("refs/tags/v-typed-lw")
	lwTypedOpts.TargetRef = reference.MustNewName("refs/heads/main")
	lwTypedOpts.HistoryMode = reflog.HistoryAlways
	lwTypedRes, err := porcrefs.CreateTag(rig.ctx, tgt, lwTypedOpts)
	if err != nil || lwTypedRes.TagResult.Ref.String() != "refs/tags/v-typed-lw" || lwTypedRes.TagResult.RefTargetID() != c1.ID() {
		t.Fatalf("CreateTag(TagRef + TargetRef) = (%+v, %v)", lwTypedRes, err)
	}
	lwTagLog, err := rig.refs.History(rig.ctx, reference.MustNewName("refs/tags/v-typed-lw"))
	if err != nil || len(lwTagLog) != 1 || lwTagLog[0].Committer.When.Seconds != 1 {
		t.Fatalf("v-typed-lw clockless reflog = (%+v, %v)", lwTagLog, err)
	}

	annClocklessOpts := porcrefs.DefaultCreateTagOptions()
	annClocklessOpts.TagRef = reference.MustNewName("refs/tags/v-typed-ann")
	annClocklessOpts.TargetRef = reference.MustNewName("refs/heads/main")
	annClocklessOpts.Annotated = true
	annClocklessOpts.Tagger = &merge.Actor{Name: "Clockless Bot", Email: "bot@example.com"}
	annClocklessOpts.Message = []byte("deterministic annotated tag\n")
	annClocklessRes, err := porcrefs.CreateTag(rig.ctx, tgt, annClocklessOpts)
	if err != nil || annClocklessRes.TagResult.Prepared == nil || annClocklessRes.TagResult.Prepared.Tagger.When.Seconds != 1 {
		t.Fatalf("CreateTag(clockless annotated) = (%+v, %v)", annClocklessRes, err)
	}

	delTypedRes, err := porcrefs.DeleteTag(rig.ctx, tgt, porcrefs.DeleteTagOptions{
		TagRef: reference.MustNewName("refs/tags/v-typed-lw"),
	})
	if err != nil || delTypedRes.Name != "v-typed-lw" || delTypedRes.DeletedID != c1.ID() {
		t.Fatalf("DeleteTag(TagRef) = (%+v, %v)", delTypedRes, err)
	}

	// Static option validation runs BEFORE canceled ctx and BEFORE IdentityResolver.
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	spyCalls := 0
	spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		spyCalls++
		return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
	})
	sha256ID, _ := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if _, err := porcrefs.CreateTag(canceledCtx, tgt, porcrefs.CreateTagOptions{
		Name:             "v-bad-fmt",
		TargetID:         sha256ID,
		IdentityResolver: spyResolver,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("CreateTag(canceled, SHA256 TargetID) = %v, want ErrFormatMismatch", err)
	}
	if _, err := porcrefs.CreateTag(canceledCtx, tgt, porcrefs.CreateTagOptions{
		Name:             "v-null",
		TargetID:         reference.NullID(object.SHA1),
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("CreateTag(canceled, null TargetID) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcrefs.DeleteTag(canceledCtx, tgt, porcrefs.DeleteTagOptions{
		Name:             "-bad",
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcrefs.ErrInvalidOptions) {
		t.Fatalf("DeleteTag(canceled, -bad) = %v, want ErrInvalidOptions", err)
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid options, want 0", spyCalls)
	}
}
