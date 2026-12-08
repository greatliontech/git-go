package fastimport_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/fastimport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorKindsAndNilGuards(t *testing.T) {
	stipulate.Covers(t, "REQ-fast-import-outcomes")
	if fastimport.ErrInvalidImportStream.Error() != "fastimport: invalid import stream" {
		t.Fatalf("unexpected ErrInvalidImportStream text: %q", fastimport.ErrInvalidImportStream.Error())
	}
	if fastimport.ErrInvalidExportRequest.Error() != "fastimport: invalid export request" {
		t.Fatalf("unexpected ErrInvalidExportRequest text: %q", fastimport.ErrInvalidExportRequest.Error())
	}
	if fastimport.ErrCheckedOutBranch.Error() != "fastimport: checked-out branch" || !fastimport.ErrCheckedOutBranch.IsCheckedOutBranch() {
		t.Fatalf("unexpected ErrCheckedOutBranch sentinel: %q", fastimport.ErrCheckedOutBranch.Error())
	}
	if got := fastimport.ErrorKind("fastimport: custom").Error(); !strings.Contains(got, "custom") {
		t.Fatalf("unexpected custom ErrorKind text: %q", got)
	}
	if errors.Is(fastimport.ErrCheckedOutBranch, repository.ErrCheckedOutBranch) {
		t.Fatalf("scalar sentinels fastimport.ErrCheckedOutBranch and repository.ErrCheckedOutBranch must remain distinct")
	}

	var nilImportErr *fastimport.InvalidImportStreamError
	if nilImportErr.Error() != "<nil>" || nilImportErr.Is(fastimport.ErrInvalidImportStream) || nilImportErr.Unwrap() != nil || nilImportErr.Kind() != "" {
		t.Fatalf("nil InvalidImportStreamError guard failed")
	}

	var nilExportErr *fastimport.InvalidExportRequestError
	if nilExportErr.Error() != "<nil>" || nilExportErr.Is(fastimport.ErrInvalidExportRequest) || nilExportErr.Unwrap() != nil || nilExportErr.Kind() != "" {
		t.Fatalf("nil InvalidExportRequestError guard failed")
	}

	var nilCheckedErr *fastimport.CheckedOutBranchError
	if nilCheckedErr.Error() != "<nil>" || nilCheckedErr.Is(fastimport.ErrCheckedOutBranch) || nilCheckedErr.IsCheckedOutBranch() || nilCheckedErr.Kind() != "" || nilCheckedErr.Unwrap() != nil {
		t.Fatalf("nil CheckedOutBranchError guard failed")
	}

	var nilDepErr *fastimport.ImportDependencyError
	if nilDepErr.Error() != "<nil>" || nilDepErr.Unwrap() != nil {
		t.Fatalf("nil ImportDependencyError guard failed")
	}

	ie := &fastimport.InvalidImportStreamError{
		Command:  "commit",
		Offset:   42,
		Field:    "committer",
		Bound:    "MaxLineBytes",
		Limit:    100,
		Observed: 120,
		Reason:   "line too long",
		Cause:    io.ErrUnexpectedEOF,
	}
	if ie.Kind() != fastimport.ErrInvalidImportStream || !errors.Is(ie, fastimport.ErrInvalidImportStream) || !errors.Is(ie, io.ErrUnexpectedEOF) {
		t.Fatalf("InvalidImportStreamError Kind/Is/Unwrap mismatch")
	}
	if !strings.Contains(ie.Error(), "MaxLineBytes") || !strings.Contains(ie.Error(), "42") {
		t.Fatalf("unexpected InvalidImportStreamError message: %q", ie.Error())
	}

	ee := &fastimport.InvalidExportRequestError{
		Field:  "SignedTags",
		Reason: "signed tag refused",
		Cause:  io.EOF,
	}
	if ee.Kind() != fastimport.ErrInvalidExportRequest || !errors.Is(ee, fastimport.ErrInvalidExportRequest) || !errors.Is(ee, io.EOF) {
		t.Fatalf("InvalidExportRequestError Kind/Is/Unwrap mismatch")
	}
	if !strings.Contains(ee.Error(), "SignedTags") {
		t.Fatalf("unexpected InvalidExportRequestError message: %q", ee.Error())
	}

	repoCO := &repository.CheckedOutBranchError{
		Update: reference.Update{Name: reference.MustNewName("refs/heads/main")},
	}
	co := &fastimport.CheckedOutBranchError{
		Update:       reference.Update{Name: reference.MustNewName("refs/heads/main")},
		WorktreeID:   "wt1",
		WorktreePath: "/wt1",
		Reason:       "active",
		Cause:        repoCO,
	}
	if co.Kind() != fastimport.ErrCheckedOutBranch || !errors.Is(co, fastimport.ErrCheckedOutBranch) || !errors.Is(co, repository.ErrCheckedOutBranch) || co.Unwrap() != repoCO {
		t.Fatalf("CheckedOutBranchError Kind/Is/Unwrap mismatch: %v", co)
	}

	de := &fastimport.ImportDependencyError{
		Phase:   "reference-batch",
		Command: "publish",
		Offset:  128,
		Cause:   io.ErrClosedPipe,
	}
	if !errors.Is(de, io.ErrClosedPipe) || !strings.Contains(de.Error(), "reference-batch") {
		t.Fatalf("ImportDependencyError Unwrap/Error mismatch: %q", de.Error())
	}
}
