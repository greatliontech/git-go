package http_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLockWireCodecsStrictDecodingAndEmptyArrays(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-lock-create",
		"REQ-lfs-transfer-lock-list",
		"REQ-lfs-transfer-lock-verify",
		"REQ-lfs-transfer-lock-unlock",
		"REQ-lfs-transfer-redaction",
	)

	// 1. Create request compact JSON without terminal LF and strict path/duplicate checks.
	rawCreate, err := http.EncodeCreateLockRequest("assets/texture.png", "refs/heads/main")
	if err != nil {
		t.Fatalf("EncodeCreateLockRequest: %v", err)
	}
	if bytes.HasSuffix(rawCreate, []byte("\n")) {
		t.Fatalf("EncodeCreateLockRequest appended trailing LF: %q", rawCreate)
	}
	path, refName, err := http.DecodeCreateLockRequest(rawCreate)
	if err != nil || path != "assets/texture.png" || refName != "refs/heads/main" {
		t.Fatalf("DecodeCreateLockRequest = (%q, %q, %v)", path, refName, err)
	}

	if _, err := http.EncodeCreateLockRequest("../escape.bin", ""); !errors.Is(err, lfs.ErrOutsideRoot) {
		t.Fatalf("EncodeCreateLockRequest(../escape.bin) = %v, want ErrOutsideRoot", err)
	}
	for _, bad := range []string{
		``,
		`[]`,
		`{}`,
		`{"path":"a","path":"b"}`,
		`{"path":"../escape"}`,
		`{"path":123}`,
		`{"path":"a","ref":"bad"}`,
		`{"path":"a"} trailing`,
	} {
		if _, _, err := http.DecodeCreateLockRequest([]byte(bad)); err == nil {
			t.Fatalf("DecodeCreateLockRequest(%q) unexpectedly succeeded", bad)
		}
	}

	// 2. Verify request & response: empty arrays MUST emit both `"ours":[]` and `"theirs":[]` (`REQ-lfs-transfer-lock-verify`).
	emptyVerify := http.EncodeVerifyLocksResponse(nil, nil, "")
	if string(emptyVerify) != `{"ours":[],"theirs":[]}` {
		t.Fatalf("EncodeVerifyLocksResponse(nil, nil) = %s, want {\"ours\":[],\"theirs\":[]}", emptyVerify)
	}
	ours, theirs, nextCur, err := http.DecodeVerifyLocksResponse(emptyVerify, "https://example.com/repo.git/info/lfs")
	if err != nil || len(ours) != 0 || len(theirs) != 0 || nextCur != "" {
		t.Fatalf("DecodeVerifyLocksResponse(empty) = (%v, %v, %q, %v)", ours, theirs, nextCur, err)
	}
	// Missing either array or null array fails as ErrEndpointUnavailable.
	for _, badVerify := range []string{
		`{"ours":[]}`,
		`{"theirs":[]}`,
		`{"ours":null,"theirs":[]}`,
		`{"ours":[],"theirs":[],"ours":[]}`,
		`{"ours":[null],"theirs":[]}`,
	} {
		if _, _, _, err := http.DecodeVerifyLocksResponse([]byte(badVerify), "https://example.com"); !errors.Is(err, lfs.ErrEndpointUnavailable) {
			t.Fatalf("DecodeVerifyLocksResponse(%s) = %v, want ErrEndpointUnavailable", badVerify, err)
		}
	}

	// 3. List response always emits `"locks":[]` when empty and rejects missing/null `locks`.
	emptyList := http.EncodeListLocksResponse(nil, "")
	if string(emptyList) != `{"locks":[]}` {
		t.Fatalf("EncodeListLocksResponse(nil) = %s, want {\"locks\":[]}", emptyList)
	}
	if _, _, err := http.DecodeListLocksResponse([]byte(`{}`), "https://example.com"); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("DecodeListLocksResponse({}) = %v, want ErrEndpointUnavailable", err)
	}

	// 4. Single lock response redacts credentials embedded in conflict `message` (`REQ-lfs-transfer-redaction`).
	ts := time.Date(2026, 5, 4, 15, 4, 5, 123000000, time.UTC)
	conflictBody := http.EncodeSingleLockResponse(lfs.Lock{
		ID:        lfs.NewLockID("id-1"),
		Path:      "dir/file.dat",
		LockedAt:  ts,
		OwnerName: "Alice",
	}, "locked on https://alice:supersecret@example.com/repo with Authorization: Bearer tok123")
	decLk, hasLk, msg, err := http.DecodeSingleLockResponse(conflictBody, "https://example.com")
	if err != nil || !hasLk || decLk.ID != lfs.NewLockID("id-1") || decLk.OwnerName != "Alice" {
		t.Fatalf("DecodeSingleLockResponse = (%+v, %v, %q, %v)", decLk, hasLk, msg, err)
	}
	if strings.Contains(msg, "supersecret") || strings.Contains(msg, "tok123") {
		t.Fatalf("DecodeSingleLockResponse leaked secret in message: %q", msg)
	}
}

func TestLockWireRoundTripRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		seg1 := rapid.StringMatching(`[a-z0-9][a-z0-9_-]{0,7}`).Draw(rt, "seg1")
		seg2 := rapid.StringMatching(`[a-z0-9][a-z0-9_.-]{0,7}`).Draw(rt, "seg2")
		path := seg1 + "/" + seg2
		ref := rapid.SampledFrom([]string{"", "refs/heads/main", "refs/heads/feature/x"}).Draw(rt, "ref")
		force := rapid.Bool().Draw(rt, "force")
		cursor := rapid.SampledFrom([]string{"", "0", "next-token-42"}).Draw(rt, "cursor")
		limit := rapid.IntRange(0, 200).Draw(rt, "limit")

		cRaw, err := http.EncodeCreateLockRequest(path, ref)
		if err != nil {
			rt.Fatalf("EncodeCreateLockRequest: %v", err)
		}
		gotPath, gotRef, err := http.DecodeCreateLockRequest(cRaw)
		if err != nil || gotPath != path || gotRef != ref {
			rt.Fatalf("CreateLock round-trip mismatch: (%q,%q,%v)", gotPath, gotRef, err)
		}

		vRaw, err := http.EncodeVerifyLocksRequest(cursor, limit, ref)
		if err != nil {
			rt.Fatalf("EncodeVerifyLocksRequest: %v", err)
		}
		gotCur, gotLim, gotVRef, err := http.DecodeVerifyLocksRequest(vRaw)
		if err != nil || gotCur != cursor || gotLim != limit || gotVRef != ref {
			rt.Fatalf("VerifyLocks request round-trip mismatch: (%q,%d,%q,%v)", gotCur, gotLim, gotVRef, err)
		}

		uRaw := http.EncodeUnlockRequest(force, ref)
		gotForce, gotURef, err := http.DecodeUnlockRequest(uRaw)
		if err != nil || gotForce != force || gotURef != ref {
			rt.Fatalf("Unlock request round-trip mismatch: (%v,%q,%v)", gotForce, gotURef, err)
		}

		lk := lfs.Lock{
			ID:        lfs.NewLockID("id/" + seg1),
			Path:      path,
			LockedAt:  time.Unix(rapid.Int64Range(1, 2_000_000_000).Draw(rt, "sec"), 0).UTC(),
			OwnerName: rapid.StringMatching(`[A-Za-z ]{0,12}`).Draw(rt, "owner"),
		}
		sRaw := http.EncodeSingleLockResponse(lk, "")
		decLk, present, _, err := http.DecodeSingleLockResponse(sRaw, "https://example.com")
		if err != nil || !present || decLk.ID != lk.ID || decLk.Path != lk.Path || !decLk.LockedAt.Equal(lk.LockedAt) || decLk.OwnerName != lk.OwnerName {
			rt.Fatalf("SingleLock round-trip mismatch: got %+v (err=%v), want %+v", decLk, err, lk)
		}
	})
}
