// Command semantic-json-merge-database demonstrates an in-memory MVCC JSON
// configuration store that reconciles concurrent disjoint edits via a custom
// structured merge/text.Driver, rejects conflicting same-key scalar edits, and
// records atomic reference transactions.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/greatliontech/git-go/reference"
)

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, out io.Writer) error {
	db, err := newConfigDB()
	if err != nil {
		return err
	}

	// 1. Seed an initial compact single-line JSON document at refs/db/config.
	// Single-line formatting is deliberate: line-based 3-way text merges would
	// conflict on any two concurrent edits to this file.
	seedSnap, err := db.ReadSnapshot(ctx)
	if err != nil {
		return err
	}
	seedOut, err := db.TransactFrom(ctx, "bootstrap", "seed gateway configuration", seedSnap, map[string]map[string]any{
		"services/gateway.json": initialGatewayConfig(),
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "1. Seeded %s at %s\n", configRefName, seedOut.CommitID)

	// 2. Two concurrent operators read the exact same MVCC snapshot and edit
	// different keys inside the same single-line JSON file.
	baseSnap, err := db.ReadSnapshot(ctx)
	if err != nil {
		return err
	}
	docA, rawBase, err := db.ReadDocument(ctx, baseSnap, "services/gateway.json")
	if err != nil {
		return err
	}
	docB, err := cloneJSONMap(docA)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "   Single-line base (%d lines): %s", bytes.Count(rawBase, []byte("\n")), string(rawBase))

	// Operator A scales max_conns and adds rate_limit.
	docA["database"].(map[string]any)["max_conns"] = json.Number("120")
	docA["features"].(map[string]any)["rate_limit"] = true

	// Operator B rotates database.host and enables features.cache from the same base.
	docB["database"].(map[string]any)["host"] = "db-primary.internal"
	docB["features"].(map[string]any)["cache"] = true

	outA, err := db.TransactFrom(ctx, "sre-alice", "scale pool and enable rate limiting", baseSnap, map[string]map[string]any{
		"services/gateway.json": docA,
	})
	if err != nil {
		return err
	}
	// Bob's direct CAS loses to Alice's commit, so ConfigDB reloads head, runs
	// the structured JSON 3-way merge driver, and publishes a clean merge commit.
	outB, err := db.TransactFrom(ctx, "sre-bob", "promote primary host and enable cache", baseSnap, map[string]map[string]any{
		"services/gateway.json": docB,
	})
	if err != nil {
		return err
	}

	mergedSnap, err := db.ReadSnapshot(ctx)
	if err != nil {
		return err
	}
	mergedDoc, rawMerged, err := db.ReadDocument(ctx, mergedSnap, "services/gateway.json")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "2. Concurrent disjoint JSON edits reconciled cleanly:\n")
	fmt.Fprintf(out, "   Alice commit: %s (merged=%v)\n", outA.CommitID, outA.Merged)
	fmt.Fprintf(out, "   Bob commit:   %s (merged=%v, cas_retries=%d)\n", outB.CommitID, outB.Merged, outB.CASRetries)
	fmt.Fprintf(out, "   Merged JSON:  %s", string(rawMerged))

	// 3. Two operators edit the same scalar key (database.max_conns) from the
	// same base snapshot: the merge driver reports a conflict and head stays intact.
	conflictBase := mergedSnap
	docC, err := cloneJSONMap(mergedDoc)
	if err != nil {
		return err
	}
	docD, err := cloneJSONMap(mergedDoc)
	if err != nil {
		return err
	}
	docC["database"].(map[string]any)["max_conns"] = json.Number("250")
	docD["database"].(map[string]any)["max_conns"] = json.Number("500")

	outC, err := db.TransactFrom(ctx, "sre-carol", "set max_conns to 250", conflictBase, map[string]map[string]any{
		"services/gateway.json": docC,
	})
	if err != nil {
		return err
	}
	outD, conflictErr := db.TransactFrom(ctx, "sre-dave", "set max_conns to 500", conflictBase, map[string]map[string]any{
		"services/gateway.json": docD,
	})
	if !errors.Is(conflictErr, errScalarConflict) {
		return fmt.Errorf("expected scalar conflict error, got %v", conflictErr)
	}

	finalSnap, err := db.ReadSnapshot(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "3. Genuine same-key scalar conflict rejected safely:\n")
	fmt.Fprintf(out, "   Carol commit: %s\n", outC.CommitID)
	fmt.Fprintf(out, "   Dave conflict paths: %v (%v)\n", outD.ConflictPaths, conflictErr)
	fmt.Fprintf(out, "   Head preserved at Carol: %v\n", finalSnap.CommitID == outC.CommitID)

	// 4. Summarize reference.TransactionHook lifecycle events across all attempts.
	entries := db.audit.Entries()
	phaseCounts := countAuditPhases(entries)
	fmt.Fprintf(out, "4. TransactionHook audit events: total=%d preparing=%d prepared=%d committed=%d aborted=%d\n",
		len(entries),
		phaseCounts[reference.PhasePreparing],
		phaseCounts[reference.PhasePrepared],
		phaseCounts[reference.PhaseCommitted],
		phaseCounts[reference.PhaseAborted],
	)
	return nil
}
