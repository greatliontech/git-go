package object_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"pgregory.net/rapid"
)

type plainStubReader struct{}

func (plainStubReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	return nil, &object.MissingObjectError{ID: id}
}

type stubPhysicalReader struct {
	plainStubReader
	rep object.VerifyReport
	err error
}

func (s *stubPhysicalReader) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	if err := ctx.Err(); err != nil {
		return object.VerifyReport{}, err
	}
	return s.rep, s.err
}

func TestVerifyReportAndVerifyPhysical(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("valid\n"))
	if err != nil {
		t.Fatal(err)
	}

	plain := plainStubReader{}
	if _, err := object.VerifyPhysical(ctx, plain); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyPhysical(plain) = %v, want ErrCapabilityUnavailable", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	for _, fn := range []func(){
		func() { _, _ = object.VerifyPhysical(nil, plain) },
		func() { _, _ = object.VerifyPhysical(cctx, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected misuse call to panic")
				}
			}()
			fn()
		}()
	}

	var rep object.VerifyReport
	if !rep.OK() {
		t.Fatal("empty VerifyReport.OK() = false, want true")
	}
	rep.Findings = append(rep.Findings,
		object.VerificationFinding{
			Path: "aa/01", Offset: 7, IndexRow: -1, ClaimedID: b1.ID(),
			Check: "loose-open", Status: object.StatusConcurrentlyReplaced,
			Expected: "present", Observed: "ENOENT", DeclaredType: []byte("blob"),
		},
		object.VerificationFinding{
			Path: "pack-1.pack", Offset: 12, IndexRow: 3, ClaimedID: b1.ID(),
			Check: "pack-open", Status: object.StatusUnavailable,
			Expected: "readable", Observed: "EIO", DeclaredType: []byte("tree"),
		},
	)
	if !rep.OK() || len(rep.Findings) != 2 {
		t.Fatalf("VerifyReport with notice/unavailable findings should be OK, got OK=%v len=%d", rep.OK(), len(rep.Findings))
	}
	rep.Findings = append(rep.Findings, object.VerificationFinding{
		Path: "aa/bb", Status: object.StatusDamaged, Check: "loose-header",
	})
	if rep.OK() || len(rep.Findings) != 3 {
		t.Fatalf("VerifyReport after StatusDamaged = %+v", rep)
	}

	phys := &stubPhysicalReader{rep: rep}
	decorated := object.NewVerifyingReader(phys)
	if _, err := object.VerifyPhysical(cctx, decorated); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyPhysical(canceled) = %v, want context.Canceled", err)
	}
	gotRep, err := object.VerifyPhysical(ctx, decorated)
	if err != nil || gotRep.OK() || len(gotRep.Findings) != 3 {
		t.Fatalf("VerifyPhysical(decorated) = (%+v, %v)", gotRep, err)
	}

	var nilRep *object.VerifyReport
	nilRep.Merge(rep)

	var merged object.VerifyReport
	merged.Merge(object.VerifyReport{
		CheckedPacks: []string{"pack-1.pack"},
		CheckedLoose: []string{"aa/01"},
		Findings:     rep.Findings[:1],
	})
	merged.Merge(object.VerifyReport{
		CheckedPacks: []string{"pack-2.pack"},
		CheckedLoose: []string{"bb/02"},
		Findings:     rep.Findings[1:],
	})
	if len(merged.CheckedPacks) != 2 || len(merged.CheckedLoose) != 2 || len(merged.Findings) != 3 || merged.OK() {
		t.Fatalf("VerifyReport.Merge = %+v", merged)
	}

	rapid.Check(t, func(rt *rapid.T) {
		statusesA := rapid.SliceOf(rapid.SampledFrom([]object.VerificationStatus{
			object.StatusChecked,
			object.StatusDamaged,
			object.StatusUnavailable,
			object.StatusConcurrentlyReplaced,
		})).Draw(rt, "statusesA")
		statusesB := rapid.SliceOf(rapid.SampledFrom([]object.VerificationStatus{
			object.StatusChecked,
			object.StatusDamaged,
			object.StatusUnavailable,
			object.StatusConcurrentlyReplaced,
		})).Draw(rt, "statusesB")
		packsA := rapid.SliceOf(rapid.String()).Draw(rt, "packsA")
		packsB := rapid.SliceOf(rapid.String()).Draw(rt, "packsB")
		looseA := rapid.SliceOf(rapid.String()).Draw(rt, "looseA")
		looseB := rapid.SliceOf(rapid.String()).Draw(rt, "looseB")

		rA := object.VerifyReport{CheckedPacks: packsA, CheckedLoose: looseA}
		rB := object.VerifyReport{CheckedPacks: packsB, CheckedLoose: looseB}
		hasDamaged := false
		for _, st := range statusesA {
			if st == object.StatusDamaged {
				hasDamaged = true
			}
			rA.Findings = append(rA.Findings, object.VerificationFinding{Status: st})
		}
		for _, st := range statusesB {
			if st == object.StatusDamaged {
				hasDamaged = true
			}
			rB.Findings = append(rB.Findings, object.VerificationFinding{Status: st})
		}
		rA.Merge(rB)
		if rA.OK() == hasDamaged {
			rt.Fatalf("VerifyReport.OK() = %v, hasDamaged = %v", rA.OK(), hasDamaged)
		}
		if len(rA.CheckedPacks) != len(packsA)+len(packsB) || len(rA.CheckedLoose) != len(looseA)+len(looseB) || len(rA.Findings) != len(statusesA)+len(statusesB) {
			rt.Fatalf("VerifyReport.Merge counts mismatch: %+v", rA)
		}
	})
}

type stubOptionsVerifierStore struct {
	plainStubReader
	called bool
}

func (s *stubOptionsVerifierStore) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	s.called = true
	if opts.OnRawCopy != nil {
		if err := opts.OnRawCopy(ctx, "pack-x", 12, object.ID{}, []byte("blob"), []byte("hi")); err != nil {
			return object.VerifyReport{}, err
		}
	}
	return object.VerifyReport{CheckedPacks: []string{"pack-x"}}, nil
}

func TestVerifyPhysicalWithOptionsDispatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st := &stubOptionsVerifierStore{}
	var seenPayload string
	rep, err := object.VerifyPhysicalWithOptions(ctx, st, object.VerifyOptions{
		OnRawCopy: func(_ context.Context, _ string, _ uint64, _ object.ID, _ []byte, payload []byte) error {
			seenPayload = string(payload)
			return nil
		},
	})
	if err != nil || !st.called || seenPayload != "hi" || len(rep.CheckedPacks) != 1 {
		t.Fatalf("VerifyPhysicalWithOptions = (%+v, %v), called=%v payload=%q", rep, err, st.called, seenPayload)
	}

	// Plain reader without PhysicalOptionsVerifier fails with ErrCapabilityUnavailable when OnRawCopy != nil.
	if _, err := object.VerifyPhysicalWithOptions(ctx, plainStubReader{}, object.VerifyOptions{
		OnRawCopy: func(context.Context, string, uint64, object.ID, []byte, []byte) error { return nil },
	}); err == nil {
		t.Fatal("expected ErrCapabilityUnavailable when store lacks PhysicalOptionsVerifier")
	}
}
