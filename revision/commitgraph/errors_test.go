package commitgraph_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsAndSentinels(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-error-data",
		"REQ-commit-graph-outcomes",
	)

	sentinels := []error{
		commitgraph.ErrInvalidOptions,
		commitgraph.ErrUnrepresentableGraph,
		commitgraph.ErrGraphReplaced,
		object.ErrCorrupt,
		object.ErrFormatMismatch,
		object.ErrInvalidLookupArgument,
	}
	for i, a := range sentinels {
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %v falsely matched %v", a, b)
			}
		}
	}

	cause := errors.New("underlying pack index read error")
	optErr := &commitgraph.InvalidOptionsError{
		Option: "PackIndexes",
		Value:  "pack-missing.idx",
		Reason: "pack index not found",
		Cause:  cause,
	}
	if !errors.Is(optErr, commitgraph.ErrInvalidOptions) || !errors.Is(optErr, cause) {
		t.Fatalf("InvalidOptionsError Is/Unwrap failed: %v", optErr)
	}
	if !strings.Contains(optErr.Error(), "PackIndexes") || !strings.Contains(optErr.Error(), "pack-missing.idx") {
		t.Fatalf("unexpected InvalidOptionsError.Error(): %q", optErr.Error())
	}

	var nilOptErr *commitgraph.InvalidOptionsError
	if errors.Is(nilOptErr, commitgraph.ErrInvalidOptions) || nilOptErr.Unwrap() != nil || nilOptErr.Error() != string(commitgraph.ErrInvalidOptions) {
		t.Fatalf("typed-nil InvalidOptionsError misbehaved")
	}

	idA := makeSeedID(t, object.SHA1, 0x11)
	idB := makeSeedID(t, object.SHA1, 0x22)

	timeErr := &commitgraph.UnrepresentableGraphError{
		ID:               idA,
		CommitterTime:    1 << 34,
		HasCommitterTime: true,
		Limit:            "committer_time",
		Max:              commitgraph.MaxCommitterTime,
		Reason:           "exceeds 34 bits",
	}
	if !errors.Is(timeErr, commitgraph.ErrUnrepresentableGraph) {
		t.Fatalf("UnrepresentableGraphError did not match ErrUnrepresentableGraph")
	}
	if !strings.Contains(timeErr.Error(), idA.String()) {
		t.Fatalf("UnrepresentableGraphError missing commit ID: %q", timeErr.Error())
	}

	cycErr := &commitgraph.UnrepresentableGraphError{
		ID:     idA,
		Limit:  "cycle",
		Cycle:  []object.ID{idA, idB, idA},
		Reason: "cycle",
	}
	if !strings.Contains(cycErr.Error(), "->") {
		t.Fatalf("cycle UnrepresentableGraphError missing cycle arrow: %q", cycErr.Error())
	}

	var nilUnrep *commitgraph.UnrepresentableGraphError
	if errors.Is(nilUnrep, commitgraph.ErrUnrepresentableGraph) || nilUnrep.Error() != string(commitgraph.ErrUnrepresentableGraph) {
		t.Fatalf("typed-nil UnrepresentableGraphError misbehaved")
	}

	repErr := &commitgraph.GraphReplacedError{
		Path:     "info/commit-graph",
		Expected: idA,
		Actual:   idB,
		Reason:   "digest changed before unlink",
	}
	if !errors.Is(repErr, commitgraph.ErrGraphReplaced) || !strings.Contains(repErr.Error(), "info/commit-graph") {
		t.Fatalf("GraphReplacedError misbehaved: %v", repErr)
	}

	var nilRep *commitgraph.GraphReplacedError
	if errors.Is(nilRep, commitgraph.ErrGraphReplaced) || nilRep.Error() != string(commitgraph.ErrGraphReplaced) {
		t.Fatalf("typed-nil GraphReplacedError misbehaved")
	}
}
