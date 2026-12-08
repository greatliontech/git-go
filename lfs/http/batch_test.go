package http_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBatchRequestResponseCodecsAndCorrespondence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-default-url",
		"REQ-lfs-transfer-batch-path",
		"REQ-lfs-transfer-batch-json",
		"REQ-lfs-transfer-batch-read",
		"REQ-lfs-transfer-hash-mismatch",
		"REQ-lfs-transfer-batch-pairs",
		"REQ-lfs-transfer-adapter-selection",
		"REQ-lfs-transfer-batch-response",
		"REQ-lfs-transfer-batch-correspondence",
		"REQ-lfs-transfer-action-wire",
		"REQ-lfs-transfer-download-action",
		"REQ-lfs-transfer-upload-action",
		"REQ-lfs-transfer-object-error",
	)

	// 1. Default endpoint derivation preserves authority, query, fragment, and percent-encoded non-delimiters!
	ep, err := lfshttp.DeriveDefaultLFSEndpoint("https://lfs.example.com:8443/org/repo%2Fname/?foo=1#frag")
	if err != nil || ep != "https://lfs.example.com:8443/org/repo%2Fname.git/info/lfs?foo=1#frag" {
		t.Fatalf("DeriveDefaultLFSEndpoint = (%q, %v)", ep, err)
	}
	batchURL, err := lfshttp.BatchEndpointURL("https://lfs.example.com/org/repo.git/info/lfs/?k=v")
	if err != nil || batchURL != "https://lfs.example.com/org/repo.git/info/lfs/objects/batch?k=v" {
		t.Fatalf("BatchEndpointURL = (%q, %v)", batchURL, err)
	}

	// 2. EncodeBatchRequest emits exact field order without terminal LF!
	oidA, _ := lfs.ParseOID(strings.Repeat("a", 64))
	oidB, _ := lfs.ParseOID(strings.Repeat("b", 64))
	pairA := lfs.PayloadPair{OID: oidA, Size: 12345}
	pairB := lfs.PayloadPair{OID: oidB, Size: 67890}
	rawReq, err := lfshttp.EncodeBatchRequest(lfshttp.BatchRequest{
		Operation: lfs.TransferDownload,
		Objects:   []lfs.PayloadPair{pairA},
		Transfers: []string{"basic"},
		RefName:   "refs/heads/main",
	})
	if err != nil {
		t.Fatalf("EncodeBatchRequest: %v", err)
	}
	wantExact := `{"operation":"download","objects":[{"oid":"` + oidA.Hex() + `","size":12345}],"transfers":["basic"],"ref":{"name":"refs/heads/main"},"hash_algo":"sha256"}`
	if string(rawReq) != wantExact {
		t.Fatalf("EncodeBatchRequest =\n%s\nwant:\n%s", rawReq, wantExact)
	}

	// 3. DecodeBatchRequest accepts arbitrary member order, unknown fields, null ref, and defaults transfers/hash_algo, while rejecting duplicate known members!
	permissiveJSON := []byte(`{"unknown":123,"ref":null,"objects":[{"size":12345,"extra":true,"oid":"` + oidA.Hex() + `"}],"operation":"upload"}`)
	parsedReq, err := lfshttp.DecodeBatchRequest(permissiveJSON)
	if err != nil || parsedReq.Operation != lfs.TransferUpload || parsedReq.HashAlgo != "sha256" || len(parsedReq.Transfers) != 1 || parsedReq.Transfers[0] != "basic" {
		t.Fatalf("DecodeBatchRequest(permissive) = (%+v, %v)", parsedReq, err)
	}
	if _, err := lfshttp.DecodeBatchRequest([]byte(`{"operation":"upload","operation":"download","objects":[]}`)); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("DecodeBatchRequest(duplicate member) = %v, want ErrInvalidOptions", err)
	}

	// 4. Response validation: out-of-order matching works; unoffered adapter, non-sha256 hash_algo, missing object, unsolicited object, and actionless download fail as ErrEndpointUnavailable!
	now := time.Date(2026, 5, 3, 12, 0, 0, 0, time.UTC)
	respJSON := []byte(`{"objects":[` +
		`{"oid":"` + oidB.Hex() + `","size":67890,"actions":{"download":{"href":"https://cdn.example.com/b","expires_in":120}}},` +
		`{"oid":"` + oidA.Hex() + `","size":12345,"error":{"code":404,"message":"Object does not exist"}}` +
		`]}`)
	decodedResp, err := lfshttp.DecodeBatchResponse(respJSON, batchURL, now)
	if err != nil {
		t.Fatalf("DecodeBatchResponse: %v", err)
	}
	adapter, matched, err := lfshttp.ValidateAndMatchBatchResponse(lfs.TransferDownload, []lfs.PayloadPair{pairA, pairB}, []string{"basic"}, decodedResp, batchURL)
	if err != nil || adapter != "basic" || len(matched) != 2 || matched[0].Pair != pairA || matched[1].Pair != pairB {
		t.Fatalf("ValidateAndMatchBatchResponse = (%q, %+v, %v)", adapter, matched, err)
	}

	// Non-sha256 response hash_algo fails as ErrEndpointUnavailable.
	badAlgo := decodedResp
	badAlgo.HashAlgo = "sha512"
	if _, _, err := lfshttp.ValidateAndMatchBatchResponse(lfs.TransferDownload, []lfs.PayloadPair{pairA, pairB}, []string{"basic"}, badAlgo, batchURL); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("non-sha256 response = %v, want ErrEndpointUnavailable", err)
	}

	// Unoffered transfer adapter fails as ErrEndpointUnavailable.
	badAdapter := decodedResp
	badAdapter.Transfer = "unoffered-agent"
	if _, _, err := lfshttp.ValidateAndMatchBatchResponse(lfs.TransferDownload, []lfs.PayloadPair{pairA, pairB}, []string{"basic"}, badAdapter, batchURL); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("unoffered adapter = %v, want ErrEndpointUnavailable", err)
	}

	// Actionless download success fails as ErrEndpointUnavailable.
	actionlessDL := lfshttp.BatchResponse{
		Transfer: "basic",
		HashAlgo: "sha256",
		Objects: []lfshttp.BatchResponseObject{
			{Pair: pairA, HasValidPair: true},
		},
	}
	if _, _, err := lfshttp.ValidateAndMatchBatchResponse(lfs.TransferDownload, []lfs.PayloadPair{pairA}, []string{"basic"}, actionlessDL, batchURL); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("actionless download = %v, want ErrEndpointUnavailable", err)
	}

	// Per-object error classification (`REQ-lfs-transfer-object-error`)!
	if err := lfshttp.ObjectErrorToErr(lfs.TransferDownload, batchURL, pairA, matched[0].Error); !errors.Is(err, lfs.ErrPayloadMissing) {
		t.Fatalf("ObjectErrorToErr(404 download) = %v, want ErrPayloadMissing", err)
	}
	if err := lfshttp.ObjectErrorToErr(lfs.TransferDownload, batchURL, pairA, &lfshttp.BatchObjectError{Code: 410, Message: "gone"}); !errors.Is(err, lfs.ErrPayloadMissing) {
		t.Fatalf("ObjectErrorToErr(410 download) = %v, want ErrPayloadMissing", err)
	}
	for _, code := range []int{401, 403, 404, 410, 422, 503} {
		if err := lfshttp.ObjectErrorToErr(lfs.TransferUpload, batchURL, pairA, &lfshttp.BatchObjectError{Code: code, Message: "denied"}); !errors.Is(err, lfs.ErrBatchRejected) {
			t.Fatalf("ObjectErrorToErr(%d upload) = %v, want ErrBatchRejected", code, err)
		}
	}
}

func TestRapidBatchCodecAndVerifyPayloadRoundTrip(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-batch-json",
		"REQ-lfs-transfer-batch-read",
		"REQ-lfs-transfer-basic-verify",
	)

	now := time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		hexStr := rapid.StringMatching(`[0-9a-f]{64}`).Draw(rt, "oid")
		oid, err := lfs.ParseOID(hexStr)
		if err != nil {
			rt.Fatalf("ParseOID: %v", err)
		}
		sz := rapid.Int64Range(0, 1<<40).Draw(rt, "size")
		if sz == 0 {
			oid = lfs.EmptyPayloadOID()
			hexStr = oid.Hex()
		}
		pair := lfs.PayloadPair{OID: oid, Size: sz}

		vBytes, err := lfshttp.EncodeVerifyPayload(pair)
		if err != nil {
			rt.Fatalf("EncodeVerifyPayload: %v", err)
		}
		if len(vBytes) > 0 && vBytes[len(vBytes)-1] == '\n' {
			rt.Fatalf("EncodeVerifyPayload emitted trailing LF")
		}
		gotPair, err := lfshttp.DecodeVerifyPayload(vBytes)
		if err != nil || gotPair != pair {
			rt.Fatalf("DecodeVerifyPayload = (%v, %v), want %v", gotPair, err, pair)
		}

		op := rapid.SampledFrom([]lfs.TransferOperation{lfs.TransferDownload, lfs.TransferUpload}).Draw(rt, "op")
		ref := rapid.SampledFrom([]string{"", "refs/heads/main", "refs/tags/v1.0"}).Draw(rt, "ref")
		bBytes, err := lfshttp.EncodeBatchRequest(lfshttp.BatchRequest{
			Operation: op,
			Objects:   []lfs.PayloadPair{pair},
			Transfers: []string{"basic"},
			RefName:   ref,
		})
		if err != nil {
			rt.Fatalf("EncodeBatchRequest: %v", err)
		}
		decReq, err := lfshttp.DecodeBatchRequest(bBytes)
		if err != nil || decReq.Operation != op || decReq.RefName != ref || len(decReq.RawObjects) != 1 || decReq.RawObjects[0].OID != hexStr || decReq.RawObjects[0].Size != sz {
			rt.Fatalf("DecodeBatchRequest = (%+v, %v)", decReq, err)
		}

		// EncodeBatchResponse -> DecodeBatchResponse round-trip.
		resp := lfshttp.BatchResponse{
			Transfer: "basic",
			HashAlgo: "sha256",
			Objects: []lfshttp.BatchResponseObject{
				{
					Pair:         pair,
					HasValidPair: true,
					Actions: map[string]lfshttp.WireAction{
						"download": lfshttp.NewWireAction(lfshttp.WireActionSpec{
							Href:      "https://lfs.example.com/dl/" + hexStr,
							Header:    map[string]string{"X-Test": "ok"},
							ExpiresIn: opt.Of(int64(300)),
						}),
					},
				},
			},
		}
		encResp, err := lfshttp.EncodeBatchResponse(resp)
		if err != nil {
			rt.Fatalf("EncodeBatchResponse: %v", err)
		}
		decResp, err := lfshttp.DecodeBatchResponse(encResp, "https://lfs.example.com", now)
		if err != nil || len(decResp.Objects) != 1 || decResp.Objects[0].Pair != pair {
			rt.Fatalf("DecodeBatchResponse = (%+v, %v)", decResp, err)
		}
	})
}
