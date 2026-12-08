// Command stream-fastimport-pack-bundle-archive demonstrates repository-free
// streaming ingestion and export: fast-import stream parsing, delta-compressed
// pack streaming, v3 bundle round-tripping, and deterministic tar/zip archive
// generation directly over bare stores.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/fastimport"
)

// PipelineSummary captures concrete metrics across all four repository-free stages.
type PipelineSummary struct {
	ImportedObjects int
	TipCommitID     object.ID
	TagID           object.ID
	PackBytes       uint64
	PackDeltaCount  int
	BundleBytes     int64
	BundleVersion   bundle.Version
	UnbundledCount  int
	TarFiles        map[string]string
	ZipFiles        map[string]string
}

func buildFastImportStream() (string, string, string) {
	sharedSection := strings.Repeat("telemetry. flush_interval_ms = 250\n", 32)
	cfgV1 := "# Service Configuration v1\nmode = bootstrap\n" + sharedSection
	cfgV2 := "# Service Configuration v2\nmode = production\n" + sharedSection
	codeV1 := "package service\n\nfunc Version() string { return \"v1.0.0\" }\n"

	var b strings.Builder
	writeData := func(payload string) {
		fmt.Fprintf(&b, "data %d\n%s\n", len(payload), payload)
	}

	b.WriteString("blob\nmark :1\n")
	writeData(cfgV1)

	b.WriteString("blob\nmark :2\n")
	writeData(codeV1)

	b.WriteString("commit refs/heads/main\nmark :3\n")
	b.WriteString("author Pipeline Bot <bot@pipeline.internal> 1730000000 +0000\n")
	b.WriteString("committer Pipeline Bot <bot@pipeline.internal> 1730000000 +0000\n")
	writeData("initial configuration and service code\n")
	b.WriteString("M 100644 :1 config/service.conf\n")
	b.WriteString("M 100644 :2 src/version.go\n\n")

	b.WriteString("blob\nmark :4\n")
	writeData(cfgV2)

	b.WriteString("commit refs/heads/main\nmark :5\n")
	b.WriteString("author Pipeline Bot <bot@pipeline.internal> 1730000060 +0000\n")
	b.WriteString("committer Pipeline Bot <bot@pipeline.internal> 1730000060 +0000\n")
	writeData("promote configuration to production\n")
	b.WriteString("from :3\n")
	b.WriteString("M 100644 :4 config/service.conf\n\n")

	b.WriteString("tag v1.0.0\nfrom :5\n")
	b.WriteString("tagger Pipeline Bot <bot@pipeline.internal> 1730000120 +0000\n")
	writeData("release v1.0.0\n")

	b.WriteString("done\n")
	return b.String(), cfgV2, codeV1
}

func runPipeline(ctx context.Context) (PipelineSummary, error) {
	streamText, _, _ := buildFastImportStream()

	// Stage 1: Ingest a fast-import stream directly into bare SHA-256 stores.
	srcObjs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return PipelineSummary{}, err
	}
	srcRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return PipelineSummary{}, err
	}

	fiOpts := fastimport.DefaultImportOptions()
	fiOpts.Format = object.SHA256
	fiOpts.Objects = srcObjs
	fiOpts.Persister = srcObjs
	fiOpts.Refs = srcRefs
	fiOpts.Updater = srcRefs
	fiOpts.Input = strings.NewReader(streamText)
	fiOpts.RequireDone = true

	fiRes, err := fastimport.Import(ctx, fiOpts)
	if err != nil {
		return PipelineSummary{}, err
	}

	mainVal, err := srcRefs.Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil {
		return PipelineSummary{}, err
	}
	tagVal, err := srcRefs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0.0"))
	if err != nil {
		return PipelineSummary{}, err
	}

	// Stage 2: Stream a delta-compressed packfile directly from srcObjs.
	var packBuf bytes.Buffer
	pwOpts := pack.DefaultWriteOptions()
	pwOpts.PathWalk = true
	pwOpts.AllowOFSDelta = true

	packRes, err := pack.WriteTo(ctx, &packBuf, srcObjs, fiRes.ObjectIDs, pwOpts)
	if err != nil {
		return PipelineSummary{}, err
	}
	deltaCount := 0
	for _, we := range packRes.Entries {
		if we.IsDelta {
			deltaCount++
		}
	}

	// Stage 3: Package a SHA-256 Git bundle v3 stream and unbundle into a fresh store.
	var bundleBuf bytes.Buffer
	bwOpts := bundle.DefaultWriteOptions()
	bwOpts.ExpectedFormat = object.SHA256
	bwOpts.Objects = srcObjs
	bwOpts.Header = bundle.Header{
		Version: bundle.Version3,
		Format:  object.SHA256,
		Heads: []bundle.Head{
			{ID: mainVal.TargetID(), Name: "refs/heads/main"},
			{ID: tagVal.TargetID(), Name: "refs/tags/v1.0.0"},
		},
	}
	bundleWriteRes, err := bundle.WriteBundle(ctx, &bundleBuf, bwOpts)
	if err != nil {
		return PipelineSummary{}, err
	}

	dstObjs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return PipelineSummary{}, err
	}
	unbundleOpts := bundle.DefaultUnbundleOptions()
	unbundleOpts.Format = object.SHA256
	unbundleOpts.Objects = dstObjs
	unbundleOpts.Store = dstObjs
	unbundleRes, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBuf.Bytes()), unbundleOpts)
	if err != nil {
		return PipelineSummary{}, err
	}

	// Stage 4: Export deterministic .tar and .zip archives from the unbundled tip tree
	// without opening a repository.Repository.
	rawCommit, err := dstObjs.Object(ctx, mainVal.TargetID())
	if err != nil {
		return PipelineSummary{}, err
	}
	tipCommit := object.BindReader(rawCommit, dstObjs).(object.Commit)
	tipTree, err := tipCommit.Tree(ctx)
	if err != nil {
		return PipelineSummary{}, err
	}
	tipTree = object.BindReader(tipTree, dstObjs).(object.Tree)

	buildStamp := []byte("commit=" + tipCommit.ID().String() + "\n")

	var tarBuf bytes.Buffer
	tarOpts := archive.DefaultGenerateOptions()
	tarOpts.Format = archive.FormatTar
	tarOpts.Tree = tipTree
	tarOpts.Commit = tipCommit
	tarOpts.Objects = dstObjs
	tarOpts.Output = &tarBuf
	tarOpts.Prefix = "release-v1.0.0/"
	tarOpts.Timestamp = opt.Of(int64(1730000120))
	tarOpts.AddedEntries = []archive.AddedEntry{{
		Path:        "BUILD_INFO",
		Mode:        object.ModeRegular,
		Content:     buildStamp,
		ApplyPrefix: true,
	}}
	if _, err := archive.Generate(ctx, tarOpts); err != nil {
		return PipelineSummary{}, err
	}

	var zipBuf bytes.Buffer
	zipOpts := archive.DefaultGenerateOptions()
	zipOpts.Format = archive.FormatZip
	zipOpts.Tree = tipTree
	zipOpts.Commit = tipCommit
	zipOpts.Objects = dstObjs
	zipOpts.Output = &zipBuf
	zipOpts.Prefix = "release-v1.0.0/"
	zipOpts.Timestamp = opt.Of(int64(1730000120))
	zipOpts.AddedEntries = []archive.AddedEntry{{
		Path:        "BUILD_INFO",
		Mode:        object.ModeRegular,
		Content:     buildStamp,
		ApplyPrefix: true,
	}}
	if _, err := archive.Generate(ctx, zipOpts); err != nil {
		return PipelineSummary{}, err
	}

	tarFiles, err := readTarRegularFiles(tarBuf.Bytes())
	if err != nil {
		return PipelineSummary{}, err
	}
	zipFiles, err := readZipRegularFiles(zipBuf.Bytes())
	if err != nil {
		return PipelineSummary{}, err
	}

	return PipelineSummary{
		ImportedObjects: len(fiRes.ObjectIDs),
		TipCommitID:     mainVal.TargetID(),
		TagID:           tagVal.TargetID(),
		PackBytes:       packRes.ByteCount,
		PackDeltaCount:  deltaCount,
		BundleBytes:     bundleWriteRes.BytesWritten,
		BundleVersion:   unbundleRes.Header.Version,
		UnbundledCount:  len(unbundleRes.Pack.Entries),
		TarFiles:        tarFiles,
		ZipFiles:        zipFiles,
	}, nil
}

func readTarRegularFiles(raw []byte) (map[string]string, error) {
	out := make(map[string]string)
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out[hdr.Name] = string(data)
	}
}

func readZipRegularFiles(raw []byte) (map[string]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil {
			return nil, rErr
		}
		out[f.Name] = string(data)
	}
	return out, nil
}

func run(ctx context.Context, out io.Writer) error {
	sum, err := runPipeline(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "1. fast-import -> stores: objects=%d main=%s tag=%s\n",
		sum.ImportedObjects, sum.TipCommitID, sum.TagID)
	fmt.Fprintf(out, "2. pack.WriteTo stream:   bytes=%d deltas=%d\n",
		sum.PackBytes, sum.PackDeltaCount)
	fmt.Fprintf(out, "3. bundle v3 round-trip:  version=%s bytes=%d unbundled_entries=%d\n",
		sum.BundleVersion, sum.BundleBytes, sum.UnbundledCount)
	fmt.Fprintf(out, "4. archive.Generate:      tar_files=%d zip_files=%d\n",
		len(sum.TarFiles), len(sum.ZipFiles))
	return nil
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
