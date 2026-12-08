package objloose

import (
	"cmp"
	"context"
	"errors"
	"os"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
)

// VerifyLooseFile verifies the loose object file at loosePath against
// expectedID and format, appending any findings to report.
func VerifyLooseFile(ctx context.Context, format object.Format, loosePath string, expectedID object.ID, report *object.VerifyReport) error {
	return VerifyLooseFileWithOptions(ctx, format, loosePath, expectedID, report, object.VerifyOptions{})
}

// VerifyLooseFileWithOptions verifies the loose object file at loosePath
// against expectedID and format, invoking opts.OnRawCopy on intact decoded
// payloads when non-nil.
func VerifyLooseFileWithOptions(ctx context.Context, format object.Format, loosePath string, expectedID object.ID, report *object.VerifyReport, opts object.VerifyOptions) error {
	if report == nil {
		panic("objloose: nil *VerifyReport in VerifyLooseFile is misuse")
	}
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if !expectedID.IsSet() || expectedID.IsNull() {
		return &object.InvalidLookupArgumentError{ID: expectedID}
	}
	if expectedID.Format() != format {
		return &object.FormatMismatchError{Expected: format, Actual: expectedID.Format(), ID: expectedID}
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	f, err := fsio.OpenSharedRead(loosePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.Findings = append(report.Findings, object.VerificationFinding{
				Subject:   object.PhysicalSubjectLooseObject,
				Path:      loosePath,
				IndexRow:  -1,
				ClaimedID: expectedID,
				Check:     "loose-presence",
				Status:    object.StatusConcurrentlyReplaced,
				Expected:  "present",
				Observed:  "absent",
			})
			return nil
		}
		return &object.StorageFailureError{ID: expectedID, Location: loosePath, Subject: object.PhysicalSubjectLooseObject, Cause: err}
	}
	defer func() { _ = f.Close() }()
	return loose.VerifyLooseStreamWithOptions(ctx, format, f, loosePath, expectedID, report, opts)
}

// VerifyPhysical verifies all loose object files in s and returns an [object.VerifyReport].
func (s *Store) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return s.VerifyPhysicalWithOptions(ctx, object.VerifyOptions{})
}

// VerifyPhysicalWithOptions verifies all loose object files in s with per-copy
// raw payload callbacks.
func (s *Store) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	var report object.VerifyReport
	err := s.walkShards(ctx, true, func(id object.ID, filePath string, _ func() (time.Time, bool, error)) error {
		report.CheckedLoose = append(report.CheckedLoose, filePath)
		if s.tree != nil {
			rc, err := s.tree.Open(ctx, filePath)
			if err != nil {
				if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) {
					report.Findings = append(report.Findings, object.VerificationFinding{
						Subject:   object.PhysicalSubjectLooseObject,
						Path:      filePath,
						IndexRow:  -1,
						ClaimedID: id,
						Check:     "loose-presence",
						Status:    object.StatusConcurrentlyReplaced,
						Expected:  "present",
						Observed:  "absent",
					})
					return nil
				}
				c := filetree.Classify(err)
				if c.Kind == filetree.KindCanceled {
					return c.Cause
				}
				if c.CleanupErr != nil && c.PriorErr != nil {
					return &object.StorageFailureError{ID: id, Location: filePath, Subject: object.PhysicalSubjectLooseObject, Cause: c.CleanupErr, PriorCause: c.PriorErr}
				}
				return &object.StorageFailureError{ID: id, Location: filePath, Subject: object.PhysicalSubjectLooseObject, Cause: cmp.Or(c.CombinedCause(), errors.New(err.Error()))}
			}
			defer func() { _ = rc.Close() }()
			return loose.VerifyLooseStreamWithOptions(ctx, s.format, rc, filePath, id, &report, opts)
		}
		return VerifyLooseFileWithOptions(ctx, s.format, filePath, id, &report, opts)
	})
	return report, err
}
