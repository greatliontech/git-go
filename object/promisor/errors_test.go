package promisor_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
)

func TestPromisorErrorTypesAndAttachment(t *testing.T) {
	t.Parallel()
	id1, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	id2, _ := object.ParseID(object.SHA1, strings.Repeat("b", 40))
	cause := errors.New("network unavailable")

	refErr := &promisor.InvalidRefError{RefName: "bad\nref", Reason: "contains LF"}
	if !errors.Is(refErr, promisor.ErrInvalidRef) || refErr.Error() == "" {
		t.Fatalf("unexpected InvalidPromisorRefError: %v", refErr)
	}

	pe := &promisor.PromisedError{SourceID: id2, Reason: "filter=blob:none", Cause: cause}
	if !errors.Is(pe, promisor.ErrPromised) || !errors.Is(pe, cause) || !strings.Contains(pe.Error(), "filter=blob:none") {
		t.Fatalf("unexpected PromisedError: %v", pe)
	}

	attached := object.AttachSourceErrorID(id1, pe)
	var gotPE *promisor.PromisedError
	if !errors.As(attached, &gotPE) || gotPE.ID != id1 || gotPE.SourceID != id2 {
		t.Fatalf("AttachSourceErrorID(PromisedError) = %+v, want ID=%s", gotPE, id1)
	}
	if _, changed := gotPE.WithSourceID(id2); changed {
		t.Fatal("WithSourceID overwrote already-set ID")
	}

	baseAttached := object.AttachBaseErrorID(id1, id2, &promisor.PromisedError{})
	if !errors.As(baseAttached, &gotPE) || gotPE.ID != id1 || gotPE.BaseID != id2 {
		t.Fatalf("AttachBaseErrorID(PromisedError) = %+v, want ID=%s BaseID=%s", gotPE, id1, id2)
	}

	fe := &promisor.FetchError{Cause: cause}
	if !errors.Is(fe, promisor.ErrFetchFailed) || !errors.Is(fe, cause) || !strings.Contains(fe.Error(), "network unavailable") {
		t.Fatalf("unexpected FetchError: %v", fe)
	}
	feAttached := object.AttachSourceErrorID(id1, fe)
	var gotFE *promisor.FetchError
	if !errors.As(feAttached, &gotFE) || gotFE.ID != id1 {
		t.Fatalf("AttachSourceErrorID(FetchError) = %+v, want ID=%s", gotFE, id1)
	}

	inc := &promisor.IncompleteFetchError{Reason: "missing from hydration pack"}
	if !errors.Is(inc, promisor.ErrIncompleteFetch) || !strings.Contains(inc.Error(), "missing from hydration pack") {
		t.Fatalf("unexpected IncompleteFetchError: %v", inc)
	}
	incAttached := object.AttachSourceErrorID(id1, inc)
	var gotInc *promisor.IncompleteFetchError
	if !errors.As(incAttached, &gotInc) || gotInc.ID != id1 {
		t.Fatalf("AttachSourceErrorID(IncompleteFetchError) = %+v, want ID=%s", gotInc, id1)
	}

	var nilRef *promisor.InvalidRefError
	var nilPE *promisor.PromisedError
	var nilFE *promisor.FetchError
	var nilInc *promisor.IncompleteFetchError
	if nilRef.Error() == "" || nilRef.Is(promisor.ErrInvalidRef) {
		t.Fatal("typed-nil InvalidPromisorRefError misbehaved")
	}
	if nilPE.Error() == "" || nilPE.Is(promisor.ErrPromised) || nilPE.Unwrap() != nil {
		t.Fatal("typed-nil PromisedError misbehaved")
	}
	if out, ok := nilPE.WithSourceID(id1); out != nil || ok {
		t.Fatalf("typed-nil PromisedError.WithSourceID = (%v, %v), want (nil, false)", out, ok)
	}
	if nilFE.Error() == "" || nilFE.Is(promisor.ErrFetchFailed) || nilFE.Unwrap() != nil {
		t.Fatal("typed-nil FetchError misbehaved")
	}
	if out, ok := nilFE.WithSourceID(id1); out != nil || ok {
		t.Fatalf("typed-nil FetchError.WithSourceID = (%v, %v), want (nil, false)", out, ok)
	}
	if nilInc.Error() == "" || nilInc.Is(promisor.ErrIncompleteFetch) {
		t.Fatal("typed-nil IncompleteFetchError misbehaved")
	}
	if out, ok := nilInc.WithSourceID(id1); out != nil || ok {
		t.Fatalf("typed-nil IncompleteFetchError.WithSourceID = (%v, %v), want (nil, false)", out, ok)
	}
}
