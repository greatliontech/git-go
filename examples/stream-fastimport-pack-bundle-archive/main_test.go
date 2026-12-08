package main

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/transport/bundle"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()

	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	rendered := out.String()
	if strings.TrimSpace(rendered) == "" {
		t.Fatal("expected non-empty output")
	}
	for _, want := range []string{
		"fast-import -> stores:",
		"pack.WriteTo stream:",
		"bundle v3 round-trip:  version=v3",
		"archive.Generate:      tar_files=3 zip_files=3",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("output missing %q:\n%s", want, rendered)
		}
	}

	_, wantCfgV2, wantCodeV1 := buildFastImportStream()
	sum, err := runPipeline(ctx)
	if err != nil {
		t.Fatalf("runPipeline: %v", err)
	}
	if sum.PackDeltaCount < 1 {
		t.Fatalf("expected at least 1 delta-compressed entry in pack stream, got %d", sum.PackDeltaCount)
	}
	if sum.BundleVersion != bundle.Version3 {
		t.Fatalf("expected bundle version v3, got %s", sum.BundleVersion)
	}
	if sum.UnbundledCount != sum.ImportedObjects {
		t.Fatalf("expected all %d imported objects in full bundle, got %d", sum.ImportedObjects, sum.UnbundledCount)
	}
	if !maps.Equal(sum.TarFiles, sum.ZipFiles) {
		t.Fatalf("tar and zip regular file maps differ:\ntar=%v\nzip=%v", sum.TarFiles, sum.ZipFiles)
	}
	if got := sum.TarFiles["release-v1.0.0/config/service.conf"]; got != wantCfgV2 {
		t.Fatalf("unexpected archived config/service.conf: %q", got)
	}
	if got := sum.TarFiles["release-v1.0.0/src/version.go"]; got != wantCodeV1 {
		t.Fatalf("unexpected archived src/version.go: %q", got)
	}
	if wantStamp := "commit=" + sum.TipCommitID.String() + "\n"; sum.TarFiles["release-v1.0.0/BUILD_INFO"] != wantStamp {
		t.Fatalf("unexpected BUILD_INFO %q, want %q", sum.TarFiles["release-v1.0.0/BUILD_INFO"], wantStamp)
	}

	// Verify incremental bundle v3 prerequisite enforcement against an empty store.
	emptyStore, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		t.Fatalf("objmem.New: %v", err)
	}
	_, prereqErr := bundle.VerifyPrerequisites(ctx, emptyStore, bundle.Header{
		Version: bundle.Version3,
		Format:  object.SHA256,
		Prerequisites: []bundle.Prerequisite{
			{ID: sum.TipCommitID, Comment: "base commit"},
		},
		Heads: []bundle.Head{
			{ID: sum.TipCommitID, Name: "refs/heads/main"},
		},
	})
	var missingErr *bundle.PrerequisiteMissingError
	if !errors.As(prereqErr, &missingErr) {
		t.Fatalf("expected *bundle.PrerequisiteMissingError on empty receiver store, got %v", prereqErr)
	}
}
