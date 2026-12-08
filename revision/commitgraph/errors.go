// Package commitgraph implements Git commit-graph version 1 wire codecs,
// multi-layer split-chain composition and merge planning, MurmurHash3
// changed-path Bloom filters, verified and checksum-trusting [object.Reader]
// acceleration, pure graph construction, and structural and object-level
// verification.
package commitgraph

import (
	"context"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/object"
)

func checkContext(ctx context.Context) error {
	if ctx == nil {
		panic("commitgraph: nil context.Context is misuse")
	}
	return ctx.Err()
}

// ErrorKind classifies domain errors originating in the commitgraph package.
type ErrorKind string

// Error returns the human-readable description of k.
func (k ErrorKind) Error() string { return string(k) }

const (
	// ErrInvalidOptions matches [*InvalidOptionsError].
	ErrInvalidOptions ErrorKind = "commitgraph: invalid options"
	// ErrUnrepresentableGraph matches [*UnrepresentableGraphError].
	ErrUnrepresentableGraph ErrorKind = "commitgraph: unrepresentable graph data"
	// ErrGraphReplaced matches [*GraphReplacedError].
	ErrGraphReplaced ErrorKind = "commitgraph: graph file replaced"
)

// InvalidOptionsError reports an invalid commit-graph reader or write option,
// such as an unknown trust, damage, selection, split, or changed-path mode, a
// negative size multiple or maximum commit count, an unsupported Bloom hash
// version, or an unreadable pack index selection.
type InvalidOptionsError struct {
	Option string
	Value  string
	Reason string
	Cause  error
}

// Error returns the formatted error message.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return string(ErrInvalidOptions)
	}
	if e.Option != "" && e.Value != "" && e.Reason != "" {
		return fmt.Sprintf("commitgraph: invalid option %s (%s): %s", e.Option, e.Value, e.Reason)
	}
	if e.Option != "" && e.Reason != "" {
		return fmt.Sprintf("commitgraph: invalid option %s: %s", e.Option, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("commitgraph: invalid options: %s", e.Reason)
	}
	return string(ErrInvalidOptions)
}

// Is reports whether target matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns e.Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// UnrepresentableGraphError reports commit-graph data that cannot be encoded in
// the version 1 format, including committer timestamps outside unsigned 34
// bits, commit counts or parent positions exceeding format bounds, directed
// parent cycles, or unsigned 64-bit corrected-date overflow.
type UnrepresentableGraphError struct {
	ID               object.ID
	CommitterTime    int64
	HasCommitterTime bool
	Limit            string
	Value            uint64
	Max              uint64
	Cycle            []object.ID
	Reason           string
}

// Error returns the formatted error message.
func (e *UnrepresentableGraphError) Error() string {
	if e == nil {
		return string(ErrUnrepresentableGraph)
	}
	if len(e.Cycle) > 0 {
		parts := make([]string, len(e.Cycle))
		for i, id := range e.Cycle {
			parts[i] = id.String()
		}
		return fmt.Sprintf("commitgraph: unrepresentable cycle: %s", strings.Join(parts, " -> "))
	}
	if e.HasCommitterTime && e.ID.IsSet() {
		return fmt.Sprintf("commitgraph: unrepresentable committer time %d on commit %s: %s", e.CommitterTime, e.ID, e.Reason)
	}
	if e.ID.IsSet() && e.Reason != "" {
		return fmt.Sprintf("commitgraph: unrepresentable graph data for %s: %s", e.ID, e.Reason)
	}
	if e.Reason != "" {
		return fmt.Sprintf("commitgraph: unrepresentable graph data: %s", e.Reason)
	}
	return string(ErrUnrepresentableGraph)
}

// Is reports whether target matches [ErrUnrepresentableGraph].
func (e *UnrepresentableGraphError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrUnrepresentableGraph
}

// GraphReplacedError reports that an existing commit-graph file selected as a
// conversion or maintenance base was replaced before publication completed.
type GraphReplacedError struct {
	Path     string
	Expected object.ID
	Actual   object.ID
	Reason   string
}

// Error returns the formatted error message.
func (e *GraphReplacedError) Error() string {
	if e == nil {
		return string(ErrGraphReplaced)
	}
	if e.Path != "" && e.Reason != "" {
		return fmt.Sprintf("commitgraph: graph replaced at %q: %s", e.Path, e.Reason)
	}
	if e.Path != "" {
		return fmt.Sprintf("commitgraph: graph replaced at %q", e.Path)
	}
	if e.Reason != "" {
		return fmt.Sprintf("commitgraph: graph replaced: %s", e.Reason)
	}
	return string(ErrGraphReplaced)
}

// Is reports whether target matches [ErrGraphReplaced].
func (e *GraphReplacedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrGraphReplaced
}
