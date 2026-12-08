package fsio

// ErrorKind classifies filesystem fencing errors returned by package fsio via [errors.Is].
type ErrorKind string

// Error returns the string representation of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrBrokenFence indicates that an owned file or directory entry was
	// unlinked or replaced out of band (inode/device mismatch or disappearance)
	// before an atomic operation or timestamp update completed.
	ErrBrokenFence ErrorKind = "fsio: owned file or directory entry was removed or replaced"

	// ErrDestinationDisplaced indicates that a backup-swap replacement moved the
	// existing destination entry aside, failed to move the new entry into place,
	// and then also failed to restore the backup onto the destination path.
	ErrDestinationDisplaced ErrorKind = "fsio: destination displaced and backup rollback failed"
)
