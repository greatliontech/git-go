package archive_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/archive"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestGenerateConfinedExportSafetyAttributesSubstAndAddedEntries(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-inputs",
		"REQ-archive-export",
		"REQ-archive-capabilities",
		"REQ-archive-properties",
		"REQ-archive-metadata",
		"REQ-archive-tree-only",
		"REQ-archive-prefix",
		"REQ-archive-safety",
		"REQ-archive-order",
		"REQ-archive-submodules",
		"REQ-archive-ignore",
		"REQ-archive-convert",
		"REQ-archive-substitute",
		"REQ-archive-reference-scope",
		"REQ-archive-format-expander",
		"REQ-archive-extra-file",
		"REQ-archive-extra-virtual",
		"REQ-archive-extra-bytes",
		"REQ-archive-compression",
		"REQ-archive-command-refusal",
		"REQ-archive-no-temporary",
		"REQ-archive-stream-guarantee",
		"REQ-archive-option-error",
		"REQ-archive-live",
		"REQ-archive-finite",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	submodID := hashBlobID(object.SHA1, []byte("submodule-commit"))

	tree := mustBuildTree(t, store, []treeFileSpec{
		{path: "README.md", mode: object.ModeRegular, data: []byte("ref=$Format:%D$ recursive=$Format:$Format:%H$$ unclosed=$Format:tail\n")},
		{path: "ignored-dir/secret.txt", mode: object.ModeRegular, data: []byte("omit-whole-dir")},
		{path: "kept-dir/ignored-leaf.txt", mode: object.ModeRegular, data: []byte("omit-leaf-only")},
		{path: "sub/run-tool", mode: object.ModeExecutable, data: []byte("#!/bin/sh\necho hi\n")},
		{path: "vendor/mod", mode: object.ModeGitlink, id: submodID},
	})
	cm := mustBuildCommit(t, store, tree, nil, 1700001234, "initial release\n")

	refs := newMemRefStore()
	v1Ref, _ := reference.NewDirect(cm.ID())
	refs.Set("refs/tags/v1.0.0", v1Ref)

	attrs := archive.EntryAttributeResolverFunc(func(_ context.Context, path string, isDir bool) (archive.EntryAttributes, error) {
		switch {
		case isDir && path == "ignored-dir/":
			return archive.EntryAttributes{ExportIgnore: true}, nil
		case !isDir && path == "kept-dir/ignored-leaf.txt":
			return archive.EntryAttributes{ExportIgnore: true}, nil
		case !isDir && path == "README.md":
			return archive.EntryAttributes{ExportSubst: true}, nil
		default:
			return archive.EntryAttributes{}, nil
		}
	})

	converter := archive.ContentConverterFunc(func(_ context.Context, path string, content []byte, _ archive.ContentConvertMetadata) ([]byte, error) {
		if path == "README.md" {
			return bytes.ReplaceAll(content, []byte("\n"), []byte("\r\n")), nil
		}
		return content, nil
	})

	// Expander inspects ONLY the supplied `req.References` inventory and injects
	// `$Format:SHOULD_NOT_RESCAN$` to verify single-pass non-rescanning (`REQ-archive-substitute`, `REQ-archive-reference-scope`).
	expander := archive.FormatExpanderFunc(func(eCtx context.Context, req archive.FormatExpandRequest) ([]byte, error) {
		switch req.Spec {
		case "%D":
			var tagNames []string
			if req.References != nil {
				_ = req.References.Each(eCtx, "refs/tags/", func(r reference.Ref) error {
					if r.Value.IsDirect() && r.Value.TargetID() == req.Commit.ID() {
						tagNames = append(tagNames, strings.TrimPrefix(r.Name, "refs/tags/"))
					}
					return nil
				})
			}
			return []byte(strings.Join(tagNames, ",")), nil
		default:
			return []byte("$Format:SHOULD_NOT_RESCAN$"), nil
		}
	})

	var tgzOut bytes.Buffer
	opts := archive.DefaultGenerateOptions()
	opts.Tree = tree
	opts.Commit = cm
	opts.Objects = store
	opts.Output = &tgzOut
	opts.Format = archive.FormatTGZ
	opts.Prefix = "proj-1.0/"
	opts.Attributes = attrs
	opts.Converter = converter
	opts.Expander = expander
	opts.References = refs
	opts.AddedEntries = []archive.AddedEntry{
		{Path: "EXTRA.txt", Content: []byte("$Format:%H$ stays literal\n"), ApplyPrefix: true},
		{Path: "VIRTUAL.txt", Content: []byte("unprefixed virtual entry\n"), ApplyPrefix: false},
	}

	genRes, err := archive.Generate(ctx, opts)
	if err != nil {
		t.Fatalf("Generate(tgz): %v", err)
	}
	if genRes.BytesDelivered == 0 || int64(tgzOut.Len()) != genRes.BytesDelivered {
		t.Fatalf("unexpected BytesDelivered=%d len=%d", genRes.BytesDelivered, tgzOut.Len())
	}

	gz, err := gzip.NewReader(bytes.NewReader(tgzOut.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	if gz.Header.OS != 3 {
		t.Fatalf("expected reproducible Unix OS byte (3) in gzip header, got %d", gz.Header.OS)
	}
	tarBytes, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil {
		t.Fatal(err)
	}

	rd := tar.NewReader(bytes.NewReader(tarBytes))
	var gotPaths []string
	bodies := make(map[string]string)
	for {
		hdr, rErr := rd.Next()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatal(rErr)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		gotPaths = append(gotPaths, hdr.Name)
		b, _ := io.ReadAll(rd)
		bodies[hdr.Name] = string(b)
	}

	// Verify exact directory & tree order:
	// 1. leading prefix directory `proj-1.0/`
	// 2. `proj-1.0/README.md`
	// 3. `proj-1.0/kept-dir/` (emitted because `ignored-leaf.txt` triggered dir flush before leaf `export-ignore`!)
	// 4. `proj-1.0/sub/` then `proj-1.0/sub/run-tool`
	// 5. `proj-1.0/vendor/` then `proj-1.0/vendor/mod/` (gitlink becomes empty dir ending in `/`)
	// 6. `proj-1.0/EXTRA.txt` (prefixed) and `VIRTUAL.txt` (unprefixed)
	// And `ignored-dir/` + `ignored-dir/secret.txt` are completely pruned!
	wantPaths := []string{
		"proj-1.0/",
		"proj-1.0/README.md",
		"proj-1.0/kept-dir/",
		"proj-1.0/sub/",
		"proj-1.0/sub/run-tool",
		"proj-1.0/vendor/",
		"proj-1.0/vendor/mod/",
		"proj-1.0/EXTRA.txt",
		"VIRTUAL.txt",
	}
	if strings.Join(gotPaths, "|") != strings.Join(wantPaths, "|") {
		t.Fatalf("got paths %v, want %v", gotPaths, wantPaths)
	}

	wantReadme := "ref=v1.0.0 recursive=$Format:SHOULD_NOT_RESCAN$Format:%H$$ unclosed=$Format:tail\r\n"
	if bodies["proj-1.0/README.md"] != wantReadme {
		t.Fatalf("README.md=%q, want %q", bodies["proj-1.0/README.md"], wantReadme)
	}
	if bodies["proj-1.0/EXTRA.txt"] != "$Format:%H$ stays literal\n" {
		t.Fatalf("added entry underwent unexpected substitution: %q", bodies["proj-1.0/EXTRA.txt"])
	}

	// Tree-only archive omits commit comment, leaves export-subst literal, and uses Clock (`REQ-archive-tree-only`, `REQ-archive-reference-scope`).
	var treeOnlyOut bytes.Buffer
	treeOpts := opts
	treeOpts.Commit = nil
	treeOpts.Format = archive.FormatTar
	treeOpts.Clock = fixedClock(1700009999)
	treeOpts.Output = &treeOnlyOut
	treeOpts.References = nil
	if _, err := archive.Generate(ctx, treeOpts); err != nil {
		t.Fatalf("Generate(tree-only): %v", err)
	}
	tr2 := tar.NewReader(bytes.NewReader(treeOnlyOut.Bytes()))
	firstHdr, err := tr2.Next()
	if err != nil {
		t.Fatal(err)
	}
	if firstHdr.Typeflag == tar.TypeXGlobalHeader {
		t.Fatalf("tree-only archive with ordinary timestamp must omit pax_global_header")
	}

	// Confined export refuses duplicate added paths and file/descendant collisions BEFORE writing a single byte (`REQ-archive-safety`).
	var conflictOut bytes.Buffer
	dupOpts := archive.DefaultGenerateOptions()
	dupOpts.Tree = tree
	dupOpts.Commit = cm
	dupOpts.Objects = store
	dupOpts.Output = &conflictOut
	dupOpts.AddedEntries = []archive.AddedEntry{
		{Path: "README.md", Content: []byte("dup")},
	}
	if _, err := archive.Generate(ctx, dupOpts); !errors.Is(err, archive.ErrPathConflict) || conflictOut.Len() != 0 {
		t.Fatalf("expected ErrPathConflict with 0 bytes written, got err=%v len=%d", err, conflictOut.Len())
	}

	descOpts := dupOpts
	descOpts.AddedEntries = []archive.AddedEntry{
		{Path: "README.md/nested", Content: []byte("under-file")},
	}
	if _, err := archive.Generate(ctx, descOpts); !errors.Is(err, archive.ErrPathConflict) || conflictOut.Len() != 0 {
		t.Fatalf("expected ErrPathConflict for file/descendant with 0 bytes written, got err=%v len=%d", err, conflictOut.Len())
	}

	// Confined export refuses non-directory entries ending with '/' upfront (0 bytes written) for both tar and zip.
	for _, fmtName := range []string{archive.FormatTar, archive.FormatZip} {
		var slashOut bytes.Buffer
		slashOpts := dupOpts
		slashOpts.Format = fmtName
		slashOpts.Output = &slashOut
		slashOpts.AddedEntries = []archive.AddedEntry{
			{Path: "weird/", Mode: object.ModeRegular, Content: []byte("abc")},
		}
		if _, err := archive.Generate(ctx, slashOpts); !errors.Is(err, archive.ErrUnsafePath) || slashOut.Len() != 0 {
			t.Fatalf("confined %s non-directory trailing-slash = (%v, len=%d), want ErrUnsafePath with 0 bytes", fmtName, err, slashOut.Len())
		}
	}

	dupDirOpts := dupOpts
	dupDirOpts.Prefix = "proj/"
	dupDirOpts.AddedEntries = []archive.AddedEntry{
		{Path: "proj", Mode: object.ModeDir},
	}
	if _, err := archive.Generate(ctx, dupDirOpts); !errors.Is(err, archive.ErrPathConflict) || conflictOut.Len() != 0 {
		t.Fatalf("expected ErrPathConflict for duplicate explicit ModeDir under confined export, got err=%v len=%d", err, conflictOut.Len())
	}

	dirOverFileOpts := dupOpts
	dirOverFileOpts.AddedEntries = []archive.AddedEntry{
		{Path: "README.md", Mode: object.ModeDir},
	}
	var pcErr *archive.PathConflictError
	if _, err := archive.Generate(ctx, dirOverFileOpts); !errors.As(err, &pcErr) || len(pcErr.Conflicts) != 1 || pcErr.Conflicts[0].Detail != "directory collides with regular file or symlink in archive" {
		t.Fatalf("expected single direct file-vs-dir PathConflict, got err=%v conflicts=%+v", err, pcErr)
	}

	unsafeOpts := dupOpts
	unsafeOpts.AddedEntries = []archive.AddedEntry{
		{Path: "../escape.txt", Content: []byte("bad")},
	}
	if _, err := archive.Generate(ctx, unsafeOpts); !errors.Is(err, archive.ErrUnsafePath) || conflictOut.Len() != 0 {
		t.Fatalf("expected ErrUnsafePath with 0 bytes written, got err=%v len=%d", err, conflictOut.Len())
	}

	// Confined export refuses configured command filters (`REQ-archive-command-refusal`).
	cmdRefuseOpts := dupOpts
	cmdRefuseOpts.AddedEntries = nil
	cmdRefuseOpts.Format = "txz"
	cmdRefuseOpts.CustomFilters = []archive.CustomTarFilter{
		{Name: "txz", Command: "xz -c"},
	}
	if _, err := archive.Generate(ctx, cmdRefuseOpts); !errors.Is(err, archive.ErrInvalidOptions) || conflictOut.Len() != 0 {
		t.Fatalf("expected ErrInvalidOptions refusing command filter under confined export, got %v", err)
	}

	// Generate and GenerateSequence detect Objects format mismatch via object.UnwrapAs[object.Formatter] ahead of ctx.Err().
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	sha256Store := newMemObjectStore(object.SHA256)
	misGen := dupOpts
	misGen.AddedEntries = nil
	misGen.Objects = unwrappedObjReader{inner: sha256Store}
	if _, err := archive.Generate(cancelledCtx, misGen); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Generate(SHA-1 Tree, decorated SHA-256 Objects) = %v, want ErrFormatMismatch", err)
	}
	seqEnc, _ := archive.NewTarEncoder(&conflictOut, archive.DefaultTarEncoderOptions())
	seqOpts := archive.DefaultGenerateSequenceOptions()
	seqOpts.Tree = tree
	seqOpts.Commit = cm
	seqOpts.Objects = unwrappedObjReader{inner: sha256Store}
	if _, err := archive.GenerateSequence(cancelledCtx, seqEnc, seqOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("GenerateSequence(SHA-1 Tree, decorated SHA-256 Objects) = %v, want ErrFormatMismatch", err)
	}
}

func TestGenerateNativeProfileDuplicatesBigFileAndFilters(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-archive-native-inputs",
		"REQ-archive-native-entries",
		"REQ-archive-native-authority",
		"REQ-archive-native-conversion",
		"REQ-archive-native-filter",
		"REQ-archive-native-filter-permission",
		"REQ-archive-native-filter-completion",
		"REQ-archive-native-filter-lifetime",
		"REQ-archive-native-guarantee",
		"REQ-archive-profile-record",
		"REQ-archive-native-evidence",
		"REQ-archive-cancel",
		"REQ-archive-release",
		"REQ-archive-terminal",
	)

	ctx := context.Background()
	store := newMemObjectStore(object.SHA1)
	tree := mustBuildTree(t, store, []treeFileSpec{
		{path: "small.txt", mode: object.ModeRegular, data: []byte("line\n")},
		{path: "big.txt", mode: object.ModeRegular, data: bytes.Repeat([]byte("big\n"), 64)},
	})
	cm := mustBuildCommit(t, store, tree, nil, 1700002222, "native\n")

	converter := archive.ContentConverterFunc(func(_ context.Context, _ string, content []byte, _ archive.ContentConvertMetadata) ([]byte, error) {
		return bytes.ReplaceAll(content, []byte("\n"), []byte("\r\n")), nil
	})

	// 1. Confined export converts BOTH small.txt and big.txt regardless of BigFileThreshold.
	var confinedBuf bytes.Buffer
	confOpts := archive.DefaultGenerateOptions()
	confOpts.Tree = tree
	confOpts.Commit = cm
	confOpts.Objects = store
	confOpts.Output = &confinedBuf
	confOpts.Converter = converter
	confOpts.BigFileThreshold = 32
	if _, err := archive.Generate(ctx, confOpts); err != nil {
		t.Fatalf("confined Generate: %v", err)
	}

	// 2. Native profile skips conversion on `big.txt` (> 32 bytes without export-subst) AND allows duplicate + descendant added paths!
	var nativeBuf bytes.Buffer
	natOpts := confOpts
	natOpts.Profile = archive.ProfileNative
	natOpts.Output = &nativeBuf
	natOpts.AddedEntries = []archive.AddedEntry{
		{Path: "small.txt", Content: []byte("duplicate-small\n")},
		{Path: "small.txt/child.txt", Content: []byte("descendant-of-file\n")},
	}
	natRes, err := archive.Generate(ctx, natOpts)
	if err != nil {
		t.Fatalf("native Generate: %v", err)
	}
	if len(natRes.UnconvertedLargePaths) != 1 || natRes.UnconvertedLargePaths[0] != "big.txt" {
		t.Fatalf("expected UnconvertedLargePaths=[big.txt], got %v", natRes.UnconvertedLargePaths)
	}
	if len(natRes.CompletedEntries) != 4 {
		t.Fatalf("expected 4 completed entry records with distinct ordinals, got %v", natRes.CompletedEntries)
	}

	tr := tar.NewReader(bytes.NewReader(nativeBuf.Bytes()))
	var seenEntries []string
	var bigContent []byte
	for {
		hdr, rErr := tr.Next()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatal(rErr)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		b, _ := io.ReadAll(tr)
		seenEntries = append(seenEntries, hdr.Name)
		if hdr.Name == "big.txt" {
			bigContent = b
		}
	}
	if bytes.Contains(bigContent, []byte("\r\n")) {
		t.Fatalf("expected big.txt to stream unconverted under ProfileNative")
	}
	if strings.Join(seenEntries, ",") != "big.txt,small.txt,small.txt,small.txt/child.txt" {
		t.Fatalf("unexpected native entry sequence: %v", seenEntries)
	}

	// 3. External tar filter permission refusal (`ErrProgramRefused`), failure (`ErrArchiveFilterFailed`), and success.
	var filterOut bytes.Buffer
	refusedOpts := natOpts
	refusedOpts.AddedEntries = nil
	refusedOpts.Output = &filterOut
	refusedOpts.Format = "custom"
	refusedOpts.CustomFilters = []archive.CustomTarFilter{
		{
			Name:    "custom",
			Command: "my-compressor",
			Filter: archive.TarStreamFilterFunc(func(_ context.Context, _ archive.TarStreamFilterRequest) error {
				return &transport.ProgramRefusedError{Program: "my-compressor", Role: "archive-filter", Reason: "denied"}
			}),
		},
	}
	if _, err := archive.Generate(ctx, refusedOpts); !errors.Is(err, transport.ErrProgramRefused) || filterOut.Len() != 0 {
		t.Fatalf("expected ErrProgramRefused with 0 bytes delivered, got err=%v len=%d", err, filterOut.Len())
	}

	failFilterOpts := refusedOpts
	failFilterOpts.CompressionLevel = opt.Of(19) // high compression level allowed on custom filter!
	failFilterOpts.CustomFilters = []archive.CustomTarFilter{
		{
			Name:    "custom",
			Command: "zstd",
			Filter: archive.TarStreamFilterFunc(func(fCtx context.Context, req archive.TarStreamFilterRequest) error {
				if !req.CompressionLevel.IsSet() || req.CompressionLevel.ValueOrZero() != 19 {
					t.Errorf("unexpected CompressionLevel on filter request: %+v", req.CompressionLevel)
				}
				var sink bytes.Buffer
				if err := req.WriteTar(fCtx, &sink); err != nil {
					return err
				}
				_, _ = req.Output.Write([]byte("partial-compressed"))
				return errors.New("zstd exited 1")
			}),
		},
	}
	failRes, err := archive.Generate(ctx, failFilterOpts)
	if !errors.Is(err, archive.ErrFilterFailed) {
		t.Fatalf("expected ErrFilterFailed, got %v", err)
	}
	if failRes.BytesDelivered != int64(len("partial-compressed")) {
		t.Fatalf("expected partial BytesDelivered=%d, got %d", len("partial-compressed"), failRes.BytesDelivered)
	}

	// 4. Dedicated GenerateSequence drives a caller-supplied SequenceEncoder directly without Output/Format competition,
	//    streaming regular blobs by default when BigFileThreshold == 0 without populating UnconvertedLargePaths.
	recEnc := &recordingSequenceEncoder{}
	seqOpts := archive.DefaultGenerateSequenceOptions()
	seqOpts.Tree = tree
	seqOpts.Commit = cm
	seqOpts.Objects = store
	seqRes, err := archive.GenerateSequence(ctx, recEnc, seqOpts)
	if err != nil || seqRes.BytesDelivered == 0 || recEnc.bytes != seqRes.BytesDelivered {
		t.Fatalf("GenerateSequence failed: res=%+v err=%v", seqRes, err)
	}
	if len(seqRes.UnconvertedLargePaths) != 0 {
		t.Fatalf("expected empty UnconvertedLargePaths without Converter, got %v", seqRes.UnconvertedLargePaths)
	}
	if recEnc.streamedEntries != 2 || recEnc.bufferedEntries != 0 {
		t.Fatalf("expected 2 streamed regular entries and 0 buffered entries for tar with BigFileThreshold=0, got streamed=%d buffered=%d", recEnc.streamedEntries, recEnc.bufferedEntries)
	}
}

type recordingSequenceEncoder struct {
	bytes           int64
	streamedEntries int
	bufferedEntries int
}

func (e *recordingSequenceEncoder) WriteHeader(_ context.Context, _ object.ID, _ int64) error {
	e.bytes += 512
	return nil
}

func (e *recordingSequenceEncoder) WriteEntry(_ context.Context, entry archive.SequenceEntry) error {
	if entry.Stream != nil {
		e.streamedEntries++
		n, err := io.Copy(io.Discard, entry.Stream)
		if err != nil {
			return err
		}
		e.bytes += n
		return nil
	}
	e.bufferedEntries++
	e.bytes += int64(len(entry.Data))
	return nil
}

func (e *recordingSequenceEncoder) Finish(_ context.Context) error {
	e.bytes += 1024
	return nil
}

func (e *recordingSequenceEncoder) BytesWritten() int64 {
	return e.bytes
}
