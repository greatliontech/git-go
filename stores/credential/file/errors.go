// Package credfile implements Git's lockfile-backed .git-credentials
// persistence brick over lib/filetree, lib/lockfile, and credential.
package credfile

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/lockfile"
)

func classifyReadError(sourceName string, dest credential.Destination, err error) (missingOrInaccessible bool, retErr error) {
	if err == nil {
		return false, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	// Missing or permission-denied files are skipped on lookup.
	if errors.Is(err, filetree.ErrNoEntry) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return true, nil
	}
	return false, &credential.SourceFailedError{
		Destination: dest,
		Phase:       credential.PhaseGet,
		Source:      sourceName,
		Cause:       credential.RedactError(err),
	}
}

func classifyWriteError(sourceName string, phase credential.Phase, dest credential.Destination, waitBound time.Duration, err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, lockfile.ErrLockHeld) || errors.Is(err, filetree.ErrLockHeld) {
		var limitMS int64
		if waitBound > 0 && waitBound < time.Duration(1<<62) {
			limitMS = waitBound.Milliseconds()
		}
		return &credential.SourceFailedError{
			Destination: dest,
			Phase:       phase,
			Source:      sourceName,
			LimitName:   "lock-timeout",
			Limit:       limitMS,
			Reason:      "unable to acquire credential store lock within timeout",
			Cause:       credential.RedactError(err, secrets...),
		}
	}
	return &credential.SourceFailedError{
		Destination: dest,
		Phase:       phase,
		Source:      sourceName,
		Cause:       credential.RedactError(err, secrets...),
	}
}
