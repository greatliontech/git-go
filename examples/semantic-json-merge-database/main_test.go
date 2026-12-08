package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/reference"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	rendered := out.String()
	if strings.TrimSpace(rendered) == "" {
		t.Fatal("expected non-empty showcase output")
	}
	for _, want := range []string{
		"Concurrent disjoint JSON edits reconciled cleanly",
		`"host":"db-primary.internal"`,
		`"max_conns":120`,
		`"cache":true`,
		`"rate_limit":true`,
		"Genuine same-key scalar conflict rejected safely",
		"Head preserved at Carol: true",
		"TransactionHook audit events:",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("output missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "<<<<<<<") {
		t.Fatalf("unexpected text conflict markers in output:\n%s", rendered)
	}

	// Contrast directly with built-in line merge on the same single-line JSON inputs
	// (including key deletion of "legacy" and array update on "tags").
	baseRaw := []byte(`{"database":{"host":"db-seed.internal","max_conns":50},"features":{"cache":false},"legacy":"old","tags":["v1"]}` + "\n")
	oursRaw := []byte(`{"database":{"host":"db-seed.internal","max_conns":120},"features":{"cache":false,"rate_limit":true},"tags":["v1"]}` + "\n")
	theirsRaw := []byte(`{"database":{"host":"db-primary.internal","max_conns":50},"features":{"cache":true},"legacy":"old","tags":["v1","v2"]}` + "\n")

	lineRes, err := mergetext.Merge(ctx, mergetext.DefaultOptions(), mergetext.Request{
		Base:   baseRaw,
		Ours:   oursRaw,
		Theirs: theirsRaw,
		Path:   "services/gateway.json",
	})
	if err != nil {
		t.Fatalf("line merge failed: %v", err)
	}
	if lineRes.Clean {
		t.Fatal("expected line-based merge to conflict on concurrent single-line JSON edits")
	}

	jsonOpts, err := mergetext.WithDefaultDriver(
		mergetext.DefaultOptions(),
		"json-3way",
		mergetext.DriverFunc(mergeJSON3Way),
	)
	if err != nil {
		t.Fatalf("WithDefaultDriver failed: %v", err)
	}
	semRes, err := mergetext.Merge(ctx, jsonOpts, mergetext.Request{
		Base:   baseRaw,
		Ours:   oursRaw,
		Theirs: theirsRaw,
		Path:   "services/gateway.json",
	})
	if err != nil {
		t.Fatalf("semantic JSON merge failed: %v", err)
	}
	if !semRes.Clean || semRes.ConflictCount != 0 {
		t.Fatalf("expected clean semantic JSON merge, got clean=%v conflicts=%d", semRes.Clean, semRes.ConflictCount)
	}
	semMap, err := decodeJSONMap(semRes.Content)
	if err != nil {
		t.Fatalf("decodeJSONMap(semRes.Content): %v", err)
	}
	if _, stillHasLegacy := semMap["legacy"]; stillHasLegacy {
		t.Fatalf("expected deleted key 'legacy' to stay deleted, got %v", semMap)
	}
	if tags, ok := semMap["tags"].([]any); !ok || len(tags) != 2 || tags[1] != "v2" {
		t.Fatalf("expected updated array tags=[v1 v2], got %v", semMap["tags"])
	}

	// Verify decodeJSONMap / encodeCompactJSONMap boundary handling.
	if _, err := decodeJSONMap([]byte("null\n")); err == nil {
		t.Fatal("expected decodeJSONMap to reject top-level JSON null")
	}
	if _, err := decodeJSONMap([]byte(`{"a":1} {"b":2}`)); err == nil {
		t.Fatal("expected decodeJSONMap to reject trailing JSON tokens")
	}
	emptyEnc, err := encodeCompactJSONMap(nil)
	if err != nil || string(emptyEnc) != "{}\n" {
		t.Fatalf("expected encodeCompactJSONMap(nil) == \"{}\\n\", got %q (err=%v)", string(emptyEnc), err)
	}

	// Verify MVCC database convergence across 4 genuinely concurrent goroutines
	// racing from the exact same base snapshot under -race.
	db, err := newConfigDB()
	if err != nil {
		t.Fatalf("newConfigDB: %v", err)
	}
	s0, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if _, err := db.TransactFrom(ctx, "init", "seed", s0, map[string]map[string]any{
		"app.json": {"workers": map[string]any{}},
	}); err != nil {
		t.Fatalf("seed TransactFrom: %v", err)
	}

	sharedBase, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot base: %v", err)
	}

	const numWorkers = 4
	startGate := make(chan struct{})
	errs := make([]error, numWorkers)
	var wg sync.WaitGroup
	for i := range numWorkers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startGate
			key := fmt.Sprintf("w%d", id)
			_, errs[id] = db.TransactFrom(ctx, key, "set "+key, sharedBase, map[string]map[string]any{
				"app.json": {
					"workers": map[string]any{
						key: json.Number(fmt.Sprintf("%d", (id+1)*10)),
					},
				},
			})
		}(i)
	}
	close(startGate)
	wg.Wait()
	for i, wErr := range errs {
		if wErr != nil {
			t.Fatalf("concurrent worker %d failed: %v", i, wErr)
		}
	}

	convergedSnap, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot converged: %v", err)
	}
	doc, _, err := db.ReadDocument(ctx, convergedSnap, "app.json")
	if err != nil {
		t.Fatalf("ReadDocument: %v", err)
	}
	workersMap := doc["workers"].(map[string]any)
	for i := range numWorkers {
		key := fmt.Sprintf("w%d", i)
		want := json.Number(fmt.Sprintf("%d", (i+1)*10))
		if workersMap[key] != want {
			t.Fatalf("missing or wrong concurrent worker key %s: got %v, want %v", key, workersMap[key], want)
		}
	}

	// Verify conflicting scalar edits still fail and record committed/aborted phases.
	if _, err := db.TransactFrom(ctx, "c1", "scalar 1", convergedSnap, map[string]map[string]any{
		"app.json": {"workers": workersMap, "limit": json.Number("1")},
	}); err != nil {
		t.Fatalf("c1 TransactFrom: %v", err)
	}
	if _, err := db.TransactFrom(ctx, "c2", "scalar 2", convergedSnap, map[string]map[string]any{
		"app.json": {"workers": workersMap, "limit": json.Number("2")},
	}); !errors.Is(err, errScalarConflict) {
		t.Fatalf("expected errScalarConflict, got %v", err)
	}

	var committedCount, abortedCount int
	for _, ev := range db.audit.Entries() {
		switch ev.Phase {
		case reference.PhaseCommitted:
			committedCount++
		case reference.PhaseAborted:
			abortedCount++
		}
	}
	if committedCount != 1+numWorkers+1 {
		t.Fatalf("expected %d committed transactions, got %d", 1+numWorkers+1, committedCount)
	}
	if abortedCount < 1 {
		t.Fatalf("expected at least 1 aborted CAS attempt, got %d", abortedCount)
	}
}
