package archive_test

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-endings",
		"REQ-archive-failure-data",
		"REQ-archive-output-error",
		"REQ-remote-archive-outcomes",
		"REQ-remote-archive-error-data",
	)

	var nilOpt *archive.InvalidOptionsError
	if nilOpt.Error() != "<nil>" || nilOpt.Kind() != "" || nilOpt.Is(archive.ErrInvalidOptions) || nilOpt.Unwrap() != nil {
		t.Fatalf("unexpected nil InvalidOptionsError behavior")
	}

	optErr := &archive.InvalidOptionsError{
		Option: "Format",
		Value:  "rar",
		Reason: "unknown format",
		Cause:  io.ErrUnexpectedEOF,
	}
	if optErr.Kind() != archive.ErrInvalidOptions || !errors.Is(optErr, archive.ErrInvalidOptions) || !errors.Is(optErr, io.ErrUnexpectedEOF) {
		t.Fatalf("InvalidOptionsError Is/Unwrap mismatch: %v", optErr)
	}
	if !strings.Contains(optErr.Error(), `"rar"`) {
		t.Fatalf("expected option value in Error(): %q", optErr.Error())
	}

	var nilFilter *archive.FilterFailedError
	if nilFilter.Error() != "<nil>" || nilFilter.Kind() != "" || nilFilter.Is(archive.ErrFilterFailed) || nilFilter.Unwrap() != nil {
		t.Fatalf("unexpected nil FilterFailedError behavior")
	}
	filterErr := &archive.FilterFailedError{
		Filter:         "xz",
		Phase:          "wait",
		ExitCode:       2,
		BytesDelivered: 1024,
	}
	if filterErr.Kind() != archive.ErrFilterFailed || !errors.Is(filterErr, archive.ErrFilterFailed) || !strings.Contains(filterErr.Error(), "1024 bytes") {
		t.Fatalf("FilterFailedError mismatch: %v", filterErr)
	}

	var nilStream *archive.StreamFailureError
	if nilStream.Error() != "<nil>" || nilStream.Unwrap() != nil {
		t.Fatalf("unexpected nil StreamFailureError behavior")
	}
	streamErr := &archive.StreamFailureError{
		Phase:            "write-entry",
		BytesDelivered:   512,
		CompletedEntries: []archive.CompletedEntryRecord{{Ordinal: 0, Path: "a.txt"}},
		Cause:            io.ErrShortWrite,
	}
	if !errors.Is(streamErr, io.ErrShortWrite) || !strings.Contains(streamErr.Error(), "512 bytes") {
		t.Fatalf("StreamFailureError mismatch: %v", streamErr)
	}

	secretURL := "https://alice:topsecret123@example.com/repo.git?token=xyz987"
	var nilReq *archive.InvalidRemoteArchiveRequestError
	if nilReq.Error() != "<nil>" || nilReq.Kind() != "" || nilReq.Is(archive.ErrInvalidRemoteArchiveRequest) || nilReq.Unwrap() != nil || !strings.Contains(nilReq.GoString(), "nil") {
		t.Fatalf("unexpected nil InvalidRemoteArchiveRequestError behavior")
	}
	reqErr := &archive.InvalidRemoteArchiveRequestError{
		Destination: secretURL,
		Phase:       "decode",
		Option:      "--exec",
		Reason:      "Authorization: Bearer supersecret for https://inline:inlinepw99@host.local/a?tok=inlinetok",
	}
	if reqErr.Kind() != archive.ErrInvalidRemoteArchiveRequest || !errors.Is(reqErr, archive.ErrInvalidRemoteArchiveRequest) {
		t.Fatalf("expected ErrInvalidRemoteArchiveRequest")
	}
	for _, s := range []string{reqErr.Error(), fmt.Sprintf("%#v", reqErr)} {
		if strings.Contains(s, "topsecret123") || strings.Contains(s, "xyz987") || strings.Contains(s, "supersecret") || strings.Contains(s, "inlinepw99") || strings.Contains(s, "inlinetok") {
			t.Fatalf("secret leaked in formatted error: %s", s)
		}
	}

	var nilRemote *archive.RemoteArchiveFailedError
	if nilRemote.Error() != "<nil>" || nilRemote.Kind() != "" || nilRemote.Is(archive.ErrRemoteArchiveFailed) || !strings.Contains(nilRemote.GoString(), "nil") {
		t.Fatalf("unexpected nil RemoteArchiveFailedError behavior")
	}
	remErr := &archive.RemoteArchiveFailedError{
		Destination:  secretURL,
		Phase:        "sideband",
		ReplyKind:    "band-3",
		RemoteReason: "failed fetching https://bob:pw456@internal.local/x",
		EmittedBytes: 4096,
	}
	if remErr.Kind() != archive.ErrRemoteArchiveFailed || !errors.Is(remErr, archive.ErrRemoteArchiveFailed) {
		t.Fatalf("expected ErrRemoteArchiveFailed")
	}
	for _, s := range []string{remErr.Error(), fmt.Sprintf("%#v", remErr)} {
		if strings.Contains(s, "topsecret123") || strings.Contains(s, "pw456") {
			t.Fatalf("secret leaked in RemoteArchiveFailedError: %s", s)
		}
	}

	var nilWrap *archive.RemoteArchiveError
	if nilWrap.Error() != "<nil>" || nilWrap.Unwrap() != nil || !strings.Contains(nilWrap.GoString(), "nil") {
		t.Fatalf("unexpected nil RemoteArchiveError behavior")
	}
	wrapErr := &archive.RemoteArchiveError{
		Destination:  secretURL,
		Phase:        "connect",
		EmittedBytes: 0,
		Cause:        io.EOF,
	}
	if !errors.Is(wrapErr, io.EOF) {
		t.Fatalf("expected unwrapped io.EOF")
	}
	for _, s := range []string{wrapErr.Error(), fmt.Sprintf("%#v", wrapErr)} {
		if strings.Contains(s, "topsecret123") || strings.Contains(s, "xyz987") {
			t.Fatalf("secret leaked in RemoteArchiveError: %s", s)
		}
	}

	var nilSF *archive.StorageFailureError
	if nilSF.Error() != archive.ErrStorageFailure.Error() || nilSF.Kind() != "" || nilSF.Is(archive.ErrStorageFailure) || nilSF.Unwrap() != nil {
		t.Fatalf("unexpected nil StorageFailureError behavior")
	}
	sfErr := &archive.StorageFailureError{Op: "tar.Write", Path: "a.txt", Cause: io.ErrClosedPipe}
	if sfErr.Kind() != archive.ErrStorageFailure || !errors.Is(sfErr, archive.ErrStorageFailure) || !errors.Is(sfErr, io.ErrClosedPipe) {
		t.Fatalf("StorageFailureError mismatch: %v", sfErr)
	}

	var nilUnsafe *archive.UnsafePathError
	if nilUnsafe.Error() != archive.ErrUnsafePath.Error() || nilUnsafe.Kind() != "" || nilUnsafe.Is(archive.ErrUnsafePath) || nilUnsafe.Unwrap() != nil {
		t.Fatalf("unexpected nil UnsafePathError behavior")
	}
	for _, bad := range []string{"", "/abs", "trail/", "a//b", "./a", "a/../b", "a\x00b", strings.Repeat("x", archive.MaxPathComponentBytes+1)} {
		if err := archive.CheckArchivePath(bad, object.ModeRegular, nil); !errors.Is(err, archive.ErrUnsafePath) {
			t.Fatalf("CheckArchivePath(%q) = %v, want ErrUnsafePath", bad, err)
		}
	}
	if err := archive.CheckArchivePath("ok/path.txt", object.ModeRegular, index.EntryValidatorFunc(nil)); err != nil {
		t.Fatalf("typed-nil EntryValidatorFunc must be treated as absent, got %v", err)
	}
	vReject := index.EntryValidatorFunc(func(path string, _ object.Mode, _ index.Stage) error {
		return fmt.Errorf("custom policy rejected %s", path)
	})
	if err := archive.CheckArchivePath("ok/path.txt", 0, vReject); !errors.Is(err, archive.ErrUnsafePath) {
		t.Fatalf("custom EntryValidator rejection = %v, want ErrUnsafePath", err)
	}

	var nilNR *archive.NotRepresentableError
	if nilNR.Kind() != "" || nilNR.Is(archive.ErrNotRepresentable) {
		t.Fatalf("nil NotRepresentableError must not match ErrNotRepresentable")
	}
	nrErr := &archive.NotRepresentableError{Paths: []string{"z"}, Property: "zip-path-length", Reason: "too long"}
	if nrErr.Kind() != archive.ErrNotRepresentable || !errors.Is(nrErr, archive.ErrNotRepresentable) {
		t.Fatalf("expected ErrNotRepresentable")
	}

	var nilPC *archive.PathConflictError
	if nilPC.Kind() != "" || nilPC.Is(archive.ErrPathConflict) {
		t.Fatalf("nil PathConflictError must not match ErrPathConflict")
	}
	pcErr := &archive.PathConflictError{Conflicts: []archive.PathConflict{{Path: "dup.txt", Detail: "duplicate"}}}
	if pcErr.Kind() != archive.ErrPathConflict || !errors.Is(pcErr, archive.ErrPathConflict) || !strings.Contains(pcErr.Error(), "dup.txt") {
		t.Fatalf("PathConflictError mismatch: %v", pcErr)
	}

	var nilNM *archive.NothingMatchedError
	if nilNM.Kind() != "" || nilNM.Is(archive.ErrNothingMatched) {
		t.Fatalf("nil NothingMatchedError must not match ErrNothingMatched")
	}
	nmErr := &archive.NothingMatchedError{Items: []string{"missing.txt"}}
	if nmErr.Kind() != archive.ErrNothingMatched || !errors.Is(nmErr, archive.ErrNothingMatched) || !strings.Contains(nmErr.Error(), "missing.txt") {
		t.Fatalf("NothingMatchedError mismatch: %v", nmErr)
	}
}
