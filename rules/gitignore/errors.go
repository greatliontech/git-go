package gitignore

import "fmt"

// ErrorKind classifies ignore rule assembly and evaluation failure categories.
type ErrorKind string

// Error returns the error message for k.
func (k ErrorKind) Error() string { return string(k) }

// String returns the error message for k.
func (k ErrorKind) String() string { return string(k) }

const (
	// ErrLimitExceeded indicates that a repository-local, user, or explicitly
	// requested external ignore source exceeded [MaxIgnoreSourceSize].
	ErrLimitExceeded ErrorKind = "gitignore: rule limit exceeded"
)

// LimitExceededError reports an oversized repository-local, user, or explicitly
// requested external ignore source.
type LimitExceededError struct {
	Source string
	Size   int64
	Limit  int64
}

// Kind returns [ErrLimitExceeded], or "" when e is nil.
func (e *LimitExceededError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLimitExceeded
}

// Error formats the rule-size limit exceeded error message.
func (e *LimitExceededError) Error() string {
	if e == nil {
		return ErrLimitExceeded.Error()
	}
	if e.Source != "" {
		return fmt.Sprintf("gitignore: %q exceeds rule size limit (%d > %d bytes)", e.Source, e.Size, e.Limit)
	}
	return fmt.Sprintf("gitignore: source exceeds rule size limit (%d > %d bytes)", e.Size, e.Limit)
}

// Is matches [ErrLimitExceeded].
func (e *LimitExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLimitExceeded
}
