//go:build gitgo_oracle

package pack_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

func TestPackGitOracleInteroperation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			oracle := testoracle.NewHarness(t)
			srcStore, ids := buildSampleGraph(t, format)

			// 1. Write a pack with pack.Write and verify it with `git index-pack --stdin --strict`.
			wRes, err := pack.Write(ctx, srcStore, ids, pack.DefaultWriteOptions())
			if err != nil {
				t.Fatalf("pack.Write(%s): %v", format, err)
			}
			hasDelta := false
			for _, e := range wRes.Entries {
				if e.IsDelta {
					hasDelta = true
					break
				}
			}
			if !hasDelta {
				t.Fatalf("pack.Write(%s) emitted zero delta entries; expected at least one delta verified by git index-pack --strict", format)
			}

			repoDir := t.TempDir()
			oracle.Run(ctx, repoDir, "init", "--bare", "--object-format="+format.String(), repoDir)
			oracle.RunStdin(ctx, repoDir, wRes.PackBytes, "index-pack", "--stdin", "--strict")

			// Verify every object is readable via `git cat-file -t`.
			for _, id := range ids {
				oracle.Run(ctx, repoDir, "cat-file", "-t", id.String())
			}

			// 2. Generate a pack with `git pack-objects --stdout` and ingest it with `pack.Ingest`.
			var idLines bytes.Buffer
			for _, id := range ids {
				fmt.Fprintln(&idLines, id.String())
			}
			gitPackBytes := oracle.RunStdin(ctx, repoDir, idLines.Bytes(), "pack-objects", "--stdout", "--delta-base-offset")

			destStore := newStubPackStore(format)
			ingRes, err := pack.Ingest(ctx, format, bytes.NewReader(gitPackBytes), pack.IngestOptions{
				Store:         destStore,
				Policy:        stubObjectValidator{},
				RecordEntries: true,
			})
			if err != nil {
				t.Fatalf("pack.Ingest of git pack-objects output (%s): %v", format, err)
			}
			if len(ingRes.Entries) != len(ids) {
				t.Fatalf("expected %d entries from git pack, got %d", len(ids), len(ingRes.Entries))
			}
		})
	}
}
