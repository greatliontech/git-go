package transport_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

type stubStaticTransferHandler struct {
	listRes  transport.ListResult
	listErr  error
	fetchFn  func(ctx context.Context, req transport.StaticFetchRequest) (transport.StaticFetchOutcome, error)
	pushRes  transport.PushResult
	pushErr  error
	closeCnt atomic.Int32
}

func (h *stubStaticTransferHandler) ListRefsStatic(_ context.Context, _ transport.Service, _ object.Format, _ transport.ListRefsOptions) (transport.ListResult, error) {
	return h.listRes, h.listErr
}

func (h *stubStaticTransferHandler) FetchStatic(ctx context.Context, req transport.StaticFetchRequest) (transport.StaticFetchOutcome, error) {
	if h.fetchFn != nil {
		return h.fetchFn(ctx, req)
	}
	return transport.StaticFetchOutcome{}, nil
}

func (h *stubStaticTransferHandler) PushStatic(_ context.Context, _ object.Format, _ transport.PushOptions) (transport.PushResult, error) {
	return h.pushRes, h.pushErr
}

func (h *stubStaticTransferHandler) Close() error {
	h.closeCnt.Add(1)
	return nil
}

func TestStaticFallbackSeamOptInAndCustomHandlerSubstitution(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-static-dispatch",
		"REQ-transport-client-static-result",
		"REQ-architecture-substitution-evidence",
	)

	ctx := context.Background()

	// Plain-text non-smart HTTP server triggers HTTPStaticFallback.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(""))
	}))
	defer srv.Close()

	// 1. Default HTTPCarrier with nil StaticFallback leaves static opt-in disabled and surfaces *StaticFallbackError directly.
	defaultCarrier := transport.NewHTTPCarrier(srv.Client(), transport.DefaultHTTPCarrierOptions())
	noStaticDial := transport.DefaultDialOptions()
	noStaticDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: defaultCarrier})
	noStaticDial.UserInitiated = true

	if _, err := transport.ListRefs(ctx, srv.URL+"/repo.git", noStaticDial, transport.DefaultListRefsOptions()); !errors.Is(err, transport.ErrStaticFallbackSelected) {
		t.Fatalf("ListRefs without StaticFallback handler = %v, want ErrStaticFallbackSelected", err)
	}
	var nilStaticErr *transport.StaticFallbackError
	if err := nilStaticErr.Close(); err != nil {
		t.Fatalf("nil (*StaticFallbackError).Close() = %v, want nil", err)
	}

	// 2. Custom StaticTransferHandler via HTTPCarrierOptions.StaticFallback executes ListRefs, Fetch (with quarantine stage + promotion), Push, and closes handler on every path (including ObjectInfo).
	src := newServingMemObjectStore(object.SHA1)
	b1 := src.putBlob(ctx, "stub static payload\n")
	b1Obj, _ := src.Object(ctx, b1)
	mainRef := reference.MustNewName("refs/heads/main")

	handler := &stubStaticTransferHandler{
		listRes: transport.ListResult{
			Recognition: transport.RecognitionPresent,
			Mode:        transport.TransferModeStatic,
			Format:      object.SHA1,
			Refs:        []transport.ServedRef{{Name: mainRef, ID: b1}},
		},
		fetchFn: func(fCtx context.Context, req transport.StaticFetchRequest) (transport.StaticFetchOutcome, error) {
			stage, err := req.StageOpener.OpenStage(object.SHA1)
			if err != nil {
				return transport.StaticFetchOutcome{}, err
			}
			if err := stage.StagingStore().Persist(fCtx, b1Obj); err != nil {
				return transport.StaticFetchOutcome{}, err
			}
			return transport.StaticFetchOutcome{
				Format: object.SHA1,
				Listing: transport.ListResult{
					Recognition: transport.RecognitionPresent,
					Mode:        transport.TransferModeStatic,
					Format:      object.SHA1,
					Refs:        []transport.ServedRef{{Name: mainRef, ID: b1}},
				},
				ObtainedIDs: []object.ID{b1},
			}, nil
		},
		pushRes: transport.PushResult{
			Format: object.SHA1,
			Commands: []transport.PushCommandResult{{
				Command: transport.ClientPushCommand{Ref: mainRef, NewID: b1},
				State:   transport.CommandStateAppliedOrdinary,
				Sent:    true,
			}},
		},
	}

	httpOpts := transport.DefaultHTTPCarrierOptions()
	httpOpts.StaticFallback = transport.HTTPStaticFallbackHandlerFunc(func(_ context.Context, sel transport.HTTPStaticSelection) (transport.Conversation, error) {
		return nil, &transport.StaticFallbackError{
			Selection: sel,
			Handler:   handler,
		}
	})
	optInCarrier := transport.NewHTTPCarrier(srv.Client(), httpOpts)
	optInDial := transport.DefaultDialOptions()
	optInDial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "http", Carrier: optInCarrier})
	optInDial.UserInitiated = true

	listRes, err := transport.ListRefs(ctx, srv.URL+"/repo.git", optInDial, transport.DefaultListRefsOptions())
	if err != nil || listRes.Mode != transport.TransferModeStatic || len(listRes.Refs) != 1 || listRes.Refs[0].ID != b1 {
		t.Fatalf("ListRefs(stub static) = (%+v, %v)", listRes, err)
	}

	dst := newServingMemObjectStore(object.SHA1)
	fOpts := transport.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Objects = dst
	fOpts.Persister = dst
	fOpts.WantIDs = []object.ID{b1}
	fRes, err := transport.Fetch(ctx, srv.URL+"/repo.git", optInDial, fOpts)
	if err != nil || fRes.Mode != transport.TransferModeStatic || !fRes.ObjectsPublished {
		t.Fatalf("Fetch(stub static) = (%+v, %v)", fRes, err)
	}
	if ok, _ := dst.Has(ctx, b1); !ok {
		t.Fatalf("Fetch(stub static) did not promote staged object %s", b1)
	}

	pOpts := transport.DefaultPushOptions()
	pOpts.Format = object.SHA1
	pOpts.Objects = src
	pOpts.Commands = []transport.ClientPushCommand{{Ref: mainRef, ExpectKind: transport.PushExpectAbsent, NewID: b1}}
	pRes, err := transport.Push(ctx, srv.URL+"/repo.git", optInDial, pOpts)
	if err != nil || pRes.Mode != transport.TransferModeStatic || len(pRes.Commands) != 1 || pRes.Commands[0].State != transport.CommandStateAppliedOrdinary {
		t.Fatalf("Push(stub static) = (%+v, %v)", pRes, err)
	}

	// ObjectInfo against static fallback closes the returned StaticFallbackError.Handler cleanly.
	infoOpts := transport.DefaultObjectInfoOptions()
	infoOpts.IDs = []object.ID{b1}
	if _, err := transport.ObjectInfo(ctx, srv.URL+"/repo.git", optInDial, infoOpts); !errors.Is(err, transport.ErrStaticFallbackSelected) {
		t.Fatalf("ObjectInfo(stub static) = %v, want ErrStaticFallbackSelected", err)
	}
	if got := handler.closeCnt.Load(); got != 4 {
		t.Fatalf("StaticTransferHandler.Close() count = %d, want 4 (ListRefs + Fetch + Push + ObjectInfo)", got)
	}
}
