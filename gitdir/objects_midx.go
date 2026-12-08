package gitdir

import (
	"context"
	"os"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/repack"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
)

// WriteMIDX writes or updates the local multi-pack-index over candidate packs
// under the shared repository maintenance lock.
func (s *ObjectStore) WriteMIDX(ctx context.Context, opts midx.CandidateWriteOptions) (midx.CandidateWriteResult, error) {
	if err := checkContext(ctx); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	if _, _, err := midx.ValidateCandidateWriteOptions(opts, objectStoreSubjectName); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return midx.CandidateWriteResult{}, err
	}
	if s.locker.HeldInContext(ctx) {
		return s.midxStore.WriteWithSubject(ctx, opts, objectStoreSubjectName)
	}
	var res midx.CandidateWriteResult
	err := s.HoldMaintenanceLock(ctx, gc.LockShared, opts.MaintWaitBound, s.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		var wErr error
		res, wErr = s.midxStore.WriteWithSubject(lockCtx, opts, objectStoreSubjectName)
		return wErr
	})
	return res, err
}

// MeasureUncovered measures local packfiles not covered by the active
// multi-pack-index.
func (s *ObjectStore) MeasureUncovered(ctx context.Context) (objmidx.UncoveredDirMeasurement, error) {
	if err := checkContext(ctx); err != nil {
		return objmidx.UncoveredDirMeasurement{}, err
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return objmidx.UncoveredDirMeasurement{}, err
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return objmidx.UncoveredDirMeasurement{}, &object.StorageFailureError{Cause: err}
	}
	return s.midxStore.MeasureUncovered(ctx)
}

// VerifyMIDX verifies the physical integrity of the local multi-pack-index and
// its referenced packfiles.
func (s *ObjectStore) VerifyMIDX(ctx context.Context) (object.VerifyReport, error) {
	if err := checkContext(ctx); err != nil {
		return object.VerifyReport{}, err
	}
	if s == nil {
		return object.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "verify.MIDXVerifier",
			Subject:    "gitdir.ObjectStore.VerifyMIDX",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return object.VerifyReport{}, err
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return object.VerifyReport{}, &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	return s.midxStore.VerifyPhysical(ctx)
}

// ExpireMIDX removes redundant packfiles that contain zero selected multi-pack-index
// entries and updates the local multi-pack-index accordingly.
func (s *ObjectStore) ExpireMIDX(ctx context.Context, opts repack.RemovalRoundOptions) (repack.MIDXExpireResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.MIDXExpireResult{}, err
		}
	}
	return repack.ExpireMIDX(ctx, s.repHost, opts)
}

// RepackMIDXBatch repacks a batch of multi-pack-index covered packs within
// budgetBytes and rewrites the local multi-pack-index.
func (s *ObjectStore) RepackMIDXBatch(ctx context.Context, budgetBytes uint64, opts repack.RemovalRoundOptions) (repack.MIDXRepackResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.MIDXRepackResult{}, err
		}
	}
	return repack.MIDXBatch(ctx, s.repHost, budgetBytes, opts)
}
