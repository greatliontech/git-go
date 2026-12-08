package transport_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type countingPeeledSource struct {
	refs      []reference.Ref
	eachCalls int
	peelCalls int
}

func (c *countingPeeledSource) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	for _, r := range c.refs {
		if r.Name == name.String() {
			return r.Value, nil
		}
	}
	return reference.Value{}, &reference.NotExistError{Name: name}
}

func (c *countingPeeledSource) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	c.eachCalls++
	for _, r := range c.refs {
		if strings.HasPrefix(r.Name, prefix) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *countingPeeledSource) EachPeeled(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	c.peelCalls++
	for _, r := range c.refs {
		if strings.HasPrefix(r.Name, prefix) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

type failingObjectLookupReader struct {
	format object.Format
	called int
}

func (f *failingObjectLookupReader) Format() object.Format { return f.format }
func (f *failingObjectLookupReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	f.called++
	return nil, &object.MissingObjectError{ID: id}
}

func TestServedViewPeeledScannerAndHiddenSymrefSafety(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-view-value",
		"REQ-upload-pack-peeled-scanner",
		"REQ-upload-pack-advertise",
		"REQ-upload-pack-no-fetch",
	)

	ctx := context.Background()
	c1 := testSHA1ID(0x11)
	t1 := testSHA1ID(0x22)
	src := &countingPeeledSource{
		refs: []reference.Ref{
			{
				Name:      "HEAD",
				ValidName: reference.MustNewName("HEAD"),
				Value:     reference.MustSymbolic(reference.MustNewName("refs/heads/secret")),
			},
			{
				Name:          "refs/heads/main",
				ValidName:     reference.MustNewName("refs/heads/main"),
				Value:         reference.MustDirect(c1),
				PeelCertified: true,
			},
			{
				Name:          "refs/heads/secret",
				ValidName:     reference.MustNewName("refs/heads/secret"),
				Value:         reference.MustDirect(c1),
				PeelCertified: true,
			},
			{
				Name:          "refs/tags/v1",
				ValidName:     reference.MustNewName("refs/tags/v1"),
				Value:         mustDirectPeeled(t1, c1),
				PeelCertified: true,
			},
		},
	}

	// Because EachPeeled emits PeelCertified refs, SnapshotServedView must make ZERO Object() reads on objs!
	failObjs := &failingObjectLookupReader{format: object.SHA1}
	view, err := transport.SnapshotServedView(ctx, object.SHA1, src, failObjs, true, transport.RefPredicateFunc(func(n reference.Name) bool {
		return n.String() == "refs/heads/secret"
	}))
	if err != nil {
		t.Fatalf("SnapshotServedView: %v", err)
	}
	if src.peelCalls != 1 || src.eachCalls != 0 || failObjs.called != 0 {
		t.Fatalf("expected PeeledScanner + Ref.PeelCertified with 0 Object reads: peel=%d each=%d objReads=%d", src.peelCalls, src.eachCalls, failObjs.called)
	}

	// HEAD resolved to c1, but because its immediate symbolic target refs/heads/secret is hidden,
	// HEAD MUST NOT advertise SymrefTarget (`symref=HEAD:refs/heads/secret`)!
	headEnt, ok := view.Entry(reference.MustNewName("HEAD"))
	if !ok || headEnt.ID != c1 || headEnt.HasSymref {
		t.Fatalf("HEAD must resolve to c1 without leaking hidden symref target: %+v", headEnt)
	}
	if _, hiddenOK := view.Entry(reference.MustNewName("refs/heads/secret")); hiddenOK {
		t.Fatalf("hidden ref must be excluded from ServedView")
	}
	tagEnt, ok := view.Entry(reference.MustNewName("refs/tags/v1"))
	if !ok || !tagEnt.HasPeeled || tagEnt.PeeledID != c1 {
		t.Fatalf("peeled tag entry mismatch: %+v", tagEnt)
	}

	// Multi-hop unborn HEAD (`HEAD -> refs/heads/alias -> refs/heads/unborn`) MUST NOT advertise
	// excluded intermediate symref `refs/heads/alias`, and hidden unborn HEAD must be omitted!
	unbornMulti := &countingPeeledSource{
		refs: []reference.Ref{
			{
				Name:      "HEAD",
				ValidName: reference.MustNewName("HEAD"),
				Value:     reference.MustSymbolic(reference.MustNewName("refs/heads/alias")),
			},
			{
				Name:      "refs/heads/alias",
				ValidName: reference.MustNewName("refs/heads/alias"),
				Value:     reference.MustSymbolic(reference.MustNewName("refs/heads/unborn")),
			},
		},
	}
	viewMulti, err := transport.SnapshotServedView(ctx, object.SHA1, unbornMulti, failObjs, false, nil)
	if err != nil {
		t.Fatalf("SnapshotServedView(unbornMulti): %v", err)
	}
	if _, hasHead := viewMulti.Entry(reference.MustNewName("HEAD")); hasHead {
		t.Fatalf("multi-hop unborn HEAD pointing to excluded symref must not advertise dangling symref target")
	}

	unbornSingle := &countingPeeledSource{
		refs: []reference.Ref{
			{
				Name:      "HEAD",
				ValidName: reference.MustNewName("HEAD"),
				Value:     reference.MustSymbolic(reference.MustNewName("refs/heads/main")),
			},
		},
	}
	viewSingleVis, err := transport.SnapshotServedView(ctx, object.SHA1, unbornSingle, failObjs, false, nil)
	if err != nil {
		t.Fatalf("SnapshotServedView(unbornSingle visible): %v", err)
	}
	if hEnt, ok := viewSingleVis.Entry(reference.MustNewName("HEAD")); !ok || !hEnt.Unborn || !hEnt.HasSymref || hEnt.SymrefTarget.String() != "refs/heads/main" {
		t.Fatalf("single-hop visible unborn HEAD mismatch: %+v (ok=%v)", hEnt, ok)
	}
	viewSingleHid, err := transport.SnapshotServedView(ctx, object.SHA1, unbornSingle, failObjs, false, transport.RefPredicateFunc(func(n reference.Name) bool {
		return n.String() == "refs/heads/main"
	}))
	if err != nil {
		t.Fatalf("SnapshotServedView(unbornSingle hidden): %v", err)
	}
	if _, hasHead := viewSingleHid.Entry(reference.MustNewName("HEAD")); hasHead {
		t.Fatalf("unborn HEAD targeting hidden ref must not be advertised")
	}
}

func mustDirectPeeled(id, peeled object.ID) reference.Value {
	v, err := reference.NewDirectPeeled(id, peeled)
	if err != nil {
		panic(err)
	}
	return v
}

func TestServeUploadPackPreflightPrecedenceAndTranslatingFormat(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-inputs",
		"REQ-upload-pack-format",
		"REQ-upload-pack-precedence",
		"REQ-upload-pack-errors",
	)

	// 1. Pre-cancelled context STILL reports format mismatch first, then invalid serving policy, then cancellation!
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	repo := newServingTestRepo(object.SHA256)
	tbl, err := translate.NewMemoryTable(object.SHA256, "mem")
	if err != nil {
		t.Fatalf("NewMemoryTable: %v", err)
	}
	tStore, err := translate.OpenTranslatingStore(context.Background(), repo.objs, translate.OpenOptions{Table: tbl})
	if err != nil {
		t.Fatalf("OpenTranslatingStore: %v", err)
	}

	// Requesting compatibility SHA-1 format on a SHA-256 storage store MUST fail with FormatMismatchError ahead of nil Writer/Reader and cancelled ctx!
	optsCompat := transport.DefaultUploadPackOptions()
	optsCompat.Format = object.SHA1
	optsCompat.Objects = tStore
	_, err = transport.ServeUploadPack(cancelledCtx, transport.ServerExchange{}, optsCompat)
	if !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch ahead of invalid policy and cancellation, got %v", err)
	}

	// Matching format with nil References fails with ErrInvalidServingPolicy ahead of cancelledCtx!
	optsNoRefs := transport.DefaultUploadPackOptions()
	optsNoRefs.Format = object.SHA256
	optsNoRefs.Objects = tStore
	_, err = transport.ServeUploadPack(cancelledCtx, transport.ServerExchange{
		Kind:          transport.ConversationStateless,
		AdvertiseOnly: true,
		Writer:        &bytes.Buffer{},
	}, optsNoRefs)
	if !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("expected ErrInvalidServingPolicy ahead of cancellation, got %v", err)
	}

	// Valid policy + cancelledCtx returns context.Canceled!
	optsValid := transport.DefaultUploadPackOptions()
	optsValid.Format = object.SHA256
	optsValid.Objects = tStore
	optsValid.References = repo.refs
	_, err = transport.ServeUploadPack(cancelledCtx, transport.ServerExchange{
		Kind:          transport.ConversationStateless,
		AdvertiseOnly: true,
		Writer:        &bytes.Buffer{},
	}, optsValid)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after preflight passes, got %v", err)
	}
}

func TestServeUploadPackV2LsRefsObjectInfoBundleURIAndFetch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-features",
		"REQ-upload-pack-call",
		"REQ-upload-pack-stateless",
		"REQ-upload-pack-readonly",
		"REQ-upload-pack-ls-refs",
		"REQ-upload-pack-capabilities",
		"REQ-upload-pack-approval",
		"REQ-upload-pack-approval-data",
		"REQ-upload-pack-denial",
		"REQ-upload-pack-info",
		"REQ-upload-pack-unavailable",
		"REQ-upload-pack-bundles",
		"REQ-upload-pack-content-assertion",
		"REQ-upload-pack-content-verification",
		"REQ-upload-pack-pack-uris",
		"REQ-upload-pack-v2-negotiation",
		"REQ-upload-pack-v2-ready",
		"REQ-upload-pack-walk",
		"REQ-upload-pack-pack",
		"REQ-upload-pack-progress",
		"REQ-upload-pack-record",
		"REQ-upload-pack-success",
		"REQ-upload-pack-live",
		"REQ-upload-pack-release",
	)

	ctx := context.Background()
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		repo := newServingTestRepo(format)
		blobA := repo.objs.putBlob(ctx, "alpha content\n")
		blobHidden := repo.objs.putBlob(ctx, "hidden secret blob\n")
		tree1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: blobA})
		c1 := repo.objs.putCommitFull(ctx, tree1, nil, 1700000100, "c1\n")

		blobB := repo.objs.putBlob(ctx, "alpha content\nbeta line\n")
		tree2 := repo.objs.putTreeEntries(ctx,
			treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: blobB},
			treeEntrySpec{mode: object.ModeRegular, name: ".sparse", id: repo.objs.putBlob(ctx, "a.txt\n")},
		)
		c2 := repo.objs.putCommitFull(ctx, tree2, []object.ID{c1}, 1700000200, "c2\n")
		tagV1 := repo.objs.putAnnotatedTag(ctx, c2, object.KindCommit, "v1.0")

		repo.refs.putSymbolic("HEAD", "refs/heads/main")
		repo.refs.putDirect("refs/heads/main", c2)
		repo.refs.putDirect("refs/tags/v1.0", tagV1)

		lim := transport.DefaultWireLimits()
		view, err := transport.SnapshotServedView(ctx, format, repo.refs, repo.objs, true, nil)
		if err != nil {
			t.Fatalf("[%s] SnapshotServedView: %v", format, err)
		}

		// Valid bundle content bytes (we verify VerifyOfferedContent over a real pack body inside a bundle header!).
		validPackBytes := buildTestPackBytes(ctx, repo.objs, []object.ID{c1, tree1, blobA}, nil)
		var bundleBuf bytes.Buffer
		bundleHeader := "# v2 git bundle\n"
		if format == object.SHA256 {
			bundleHeader = "# v3 git bundle\n@object-format=sha256\n"
		}
		bundleBuf.WriteString(bundleHeader)
		fmt.Fprintf(&bundleBuf, "%s refs/heads/main\n\n", c1)
		bundleBuf.Write(validPackBytes)

		blobAPackRes, err := pack.Write(ctx, repo.objs, []object.ID{blobA}, pack.DefaultWriteOptions())
		if err != nil {
			t.Fatalf("[%s] pack.Write(blobA): %v", format, err)
		}

		opts := transport.DefaultUploadPackOptions()
		opts.Format = format
		opts.Objects = repo.objs
		opts.References = view
		opts.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.DefaultPathPatternOptions())
		opts.Features.ObjectInfo = true
		opts.Features.BundleURI = true
		opts.Features.PackfileURIs = true
		opts.Features.WaitForDone = true
		opts.Features.ServerOptions = true
		opts.VerifyOfferedContent = true
		opts.OfferedBundles = []transport.OfferedBundle{
			{ID: "base", URI: "https://cdn.example.com/base.bundle", CreationToken: opt.Of[uint64](1), Asserted: true, Content: bundleBuf.Bytes()},
		}
		opts.OfferedPackfileURIs = []transport.OfferedPackfileURI{
			{
				Checksum:     blobAPackRes.PackChecksum,
				URI:          "https://cdn.example.com/blobA.pack",
				CoveredIDs:   []object.ID{blobA},
				Asserted:     true,
				PackContents: blobAPackRes.PackBytes,
			},
		}
		opts.ForwardProgressBand2 = true
		events := &eventCollector{}
		opts.Events = events

		// 1. V2 Advertisement
		var advBuf bytes.Buffer
		recAdv, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind:          transport.ConversationStateless,
			AdvertiseOnly: true,
			Version:       opt.Of(transport.ProtocolV2),
			Writer:        &advBuf,
		}, opts)
		if err != nil {
			t.Fatalf("[%s] v2 advertise: %v", format, err)
		}
		advRd, _ := transport.NewProtocolReader(&advBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
		v2Adv, err := transport.ReadV2Advertisement(ctx, advRd, transport.ServiceUploadPack, format, lim)
		if err != nil || !v2Adv.Capabilities.Has("object-info") || !v2Adv.Capabilities.Has("bundle-uri") || recAdv.Version != transport.ProtocolV2 {
			t.Fatalf("[%s] ReadV2Advertisement = (%+v, %v)", format, v2Adv, err)
		}

		// 2. ls-refs (symrefs + peel + prefix)
		var lsIn, lsOut bytes.Buffer
		lsWr, _ := transport.NewProtocolWriter(&lsIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls", lim)
		lsArgs, _ := transport.EncodeV2LsRefsArgs(transport.V2LsRefsArgs{
			Symrefs:     true,
			Peel:        true,
			RefPrefixes: []string{"HEAD", "refs/"},
		}, v2Adv.Capabilities)
		_ = transport.WriteV2CommandRequest(ctx, lsWr, transport.V2CommandRequest{
			Command: "ls-refs", Format: format, Args: lsArgs,
		}, v2Adv.Capabilities, lim)
		recLs, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2),
			Reader: &lsIn, Writer: &lsOut,
		}, opts)
		if err != nil || !recLs.Approved || len(recLs.ListedRefs) != 3 {
			t.Fatalf("[%s] ls-refs = (%+v, %v)", format, recLs, err)
		}
		lsOutRd, _ := transport.NewProtocolReader(&lsOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls", lim)
		lsRecs, err := transport.ReadV2LsRefsReply(ctx, lsOutRd, format, false, lim)
		if err != nil || len(lsRecs) != 3 || lsRecs[0].SymrefTarget.String() != "refs/heads/main" || lsRecs[2].PeeledID != c2 {
			t.Fatalf("[%s] ReadV2LsRefsReply = (%+v, %v)", format, lsRecs, err)
		}

		// 3. object-info: admitted blobA succeeds; hidden blobHidden fails identically to absent ID!
		var oiIn, oiOut bytes.Buffer
		oiWr, _ := transport.NewProtocolWriter(&oiIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "oi", lim)
		oiReqStruct := transport.V2ObjectInfoArgs{WantSize: true, WantType: true, IDs: []object.ID{blobA}}
		oiArgs, _ := transport.EncodeV2ObjectInfoArgs(format, oiReqStruct, v2Adv.Capabilities)
		_ = transport.WriteV2CommandRequest(ctx, oiWr, transport.V2CommandRequest{Command: "object-info", Format: format, Args: oiArgs}, v2Adv.Capabilities, lim)
		if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &oiIn, Writer: &oiOut,
		}, opts); err != nil {
			t.Fatalf("[%s] object-info(admitted): %v", format, err)
		}
		oiRd, _ := transport.NewProtocolReader(&oiOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "oi", lim)
		oiRecs, err := transport.ReadV2ObjectInfoReply(ctx, oiRd, format, oiReqStruct, lim)
		if err != nil || len(oiRecs) != 1 || oiRecs[0].Size != 14 {
			t.Fatalf("[%s] ReadV2ObjectInfoReply = (%+v, %v)", format, oiRecs, err)
		}

		// Hidden blob vs absent ID in object-info MUST return identical unavailable wire rows
		// while preserving distinct ProofOutsidePolicy vs ProofAbsent dispositions in host record
		// (REQ-upload-pack-info, REQ-upload-pack-unavailable)!
		absentID := testIDForFormat(format, 0xfe)
		var hiddenOut, absentOut bytes.Buffer
		for _, pair := range []struct {
			id       object.ID
			out      *bytes.Buffer
			wantDisp transport.ProofDisposition
		}{
			{blobHidden, &hiddenOut, transport.ProofOutsidePolicy},
			{absentID, &absentOut, transport.ProofAbsent},
		} {
			var reqBuf bytes.Buffer
			wr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "oi", lim)
			reqArgs := transport.V2ObjectInfoArgs{WantSize: true, IDs: []object.ID{pair.id}}
			args, _ := transport.EncodeV2ObjectInfoArgs(format, reqArgs, v2Adv.Capabilities)
			_ = transport.WriteV2CommandRequest(ctx, wr, transport.V2CommandRequest{Command: "object-info", Format: format, Args: args}, v2Adv.Capabilities, lim)
			oRec, oErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &reqBuf, Writer: pair.out,
			}, opts)
			if oErr != nil {
				t.Fatalf("[%s] expected unavailable object-info row without error on %s, got %v", format, pair.id, oErr)
			}
			if len(oRec.MembershipRecords) != 1 || oRec.MembershipRecords[0].Disposition != pair.wantDisp {
				t.Fatalf("[%s] expected disposition %s in host record for %s, got %+v", format, pair.wantDisp, pair.id, oRec.MembershipRecords)
			}
			rowBytes := slices.Clone(pair.out.Bytes())
			rowRd, _ := transport.NewProtocolReader(bytes.NewReader(rowBytes), transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "oi", lim)
			rows, rErr := transport.ReadV2ObjectInfoReply(ctx, rowRd, format, reqArgs, lim)
			if rErr != nil || len(rows) != 1 || rows[0].Available {
				t.Fatalf("[%s] expected unavailable object-info row for %s, got (%+v, %v)", format, pair.id, rows, rErr)
			}
		}
		if strings.ReplaceAll(hiddenOut.String(), blobHidden.String(), "<OID>") != strings.ReplaceAll(absentOut.String(), absentID.String(), "<OID>") {
			t.Fatalf("[%s] hidden vs absent object-info wire output leaked distinction: %q vs %q", format, hiddenOut.String(), absentOut.String())
		}

		// Hidden blob vs absent ID in fetch want MUST fail with ErrOutsideView and identical wire ERR text
		// (REQ-upload-pack-required-id, REQ-upload-pack-unavailable)!
		var hiddenWantOut, absentWantOut bytes.Buffer
		for _, pair := range []struct {
			id  object.ID
			out *bytes.Buffer
		}{
			{blobHidden, &hiddenWantOut},
			{absentID, &absentWantOut},
		} {
			var reqBuf bytes.Buffer
			wr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
			args, _ := transport.EncodeV2FetchArgs(format, transport.V2FetchArgs{Wants: []object.ID{pair.id}, Done: true}, v2Adv.Capabilities)
			_ = transport.WriteV2CommandRequest(ctx, wr, transport.V2CommandRequest{Command: "fetch", Format: format, Args: args}, v2Adv.Capabilities, lim)
			_, wErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &reqBuf, Writer: pair.out,
			}, opts)
			if !errors.Is(wErr, transport.ErrOutsideView) {
				t.Fatalf("[%s] expected ErrOutsideView on want %s, got %v", format, pair.id, wErr)
			}
		}
		if strings.ReplaceAll(hiddenWantOut.String(), blobHidden.String(), "<OID>") != strings.ReplaceAll(absentWantOut.String(), absentID.String(), "<OID>") {
			t.Fatalf("[%s] hidden vs absent want wire error leaked distinction: %q vs %q", format, hiddenWantOut.String(), absentWantOut.String())
		}

		// 4. bundle-uri with VerifyOfferedContent
		var buIn, buOut bytes.Buffer
		buWr, _ := transport.NewProtocolWriter(&buIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "bu", lim)
		_ = transport.WriteV2CommandRequest(ctx, buWr, transport.V2CommandRequest{Command: "bundle-uri", Format: format}, v2Adv.Capabilities, lim)
		recBu, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &buIn, Writer: &buOut,
		}, opts)
		if err != nil || len(recBu.ContentAssertions) != 1 || !recBu.ContentAssertions[0].Verified {
			t.Fatalf("[%s] bundle-uri VerifyOfferedContent = (%+v, %v)", format, recBu, err)
		}

		// Tampered bundle containing hidden blobHidden MUST be rejected before sending bundle-uri!
		badOpts := opts
		var badBundle bytes.Buffer
		badBundle.WriteString(bundleHeader)
		fmt.Fprintf(&badBundle, "%s refs/heads/main\n\n", c1)
		badBundle.Write(buildTestPackBytes(ctx, repo.objs, []object.ID{blobHidden}, nil))
		badOpts.OfferedBundles = []transport.OfferedBundle{
			{ID: "leak", URI: "https://cdn.example.com/leak.bundle", Asserted: true, Content: badBundle.Bytes()},
		}
		buIn.Reset()
		buOut.Reset()
		buWr, _ = transport.NewProtocolWriter(&buIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "bu", lim)
		_ = transport.WriteV2CommandRequest(ctx, buWr, transport.V2CommandRequest{Command: "bundle-uri", Format: format}, v2Adv.Capabilities, lim)
		if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &buIn, Writer: &buOut,
		}, badOpts); !errors.Is(err, transport.ErrServingFunctionFailed) {
			t.Fatalf("[%s] expected ErrServingFunctionFailed on bundle containing hidden blob, got %v", format, err)
		}

		// 5. V2 fetch with want-ref + sparse:oid=HEAD:.sparse + packfile-uris + no-haves implicit done!
		fArgs := transport.V2FetchArgs{
			WantRefs:             []reference.Name{reference.MustNewName("refs/heads/main")},
			Done:                 true,
			IncludeTag:           true,
			ThinPack:             true,
			OFSDelta:             true,
			FilterSpec:           "sparse:oid=HEAD:.sparse",
			PackfileURIProtocols: []string{"https"},
		}
		rawFArgs, err := transport.EncodeV2FetchArgs(format, fArgs, v2Adv.Capabilities)
		if err != nil {
			t.Fatalf("[%s] EncodeV2FetchArgs: %v", format, err)
		}
		// Strip "done" on the wire to ALSO verify server's wants-with-no-haves implicit-done rule (REQ-upload-pack-v2-negotiation)!
		rawNoDoneArgs := slices.DeleteFunc(slices.Clone(rawFArgs), func(s string) bool { return s == "done" })
		var fIn, fOut bytes.Buffer
		fWr, _ := transport.NewProtocolWriter(&fIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
		_ = transport.WriteV2CommandRequest(ctx, fWr, transport.V2CommandRequest{Command: "fetch", Format: format, Args: rawNoDoneArgs}, v2Adv.Capabilities, lim)
		recFetch, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &fIn, Writer: &fOut,
		}, opts)
		if err != nil || !recFetch.TransferCompleted || !slices.Contains(recFetch.SelectedIDs, tagV1) {
			t.Fatalf("[%s] v2 fetch = (%+v, %v)", format, recFetch, err)
		}
		fArgsNoDone := fArgs
		fArgsNoDone.Done = false
		fOutRd, _ := transport.NewProtocolReader(&fOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
		fResp, err := transport.ReadV2FetchResponse(ctx, fOutRd, format, fArgsNoDone, nil, lim, nil)
		if err != nil || fResp.HasAcknowledgments || !fResp.HasWantedRefs || !fResp.HasPackfileURIs || !fResp.HasPackfile() {
			t.Fatalf("[%s] ReadV2FetchResponse = (%+v, %v)", format, fResp, err)
		}
		gotPack, err := io.ReadAll(fResp.Pack)
		if err != nil || len(gotPack) == 0 || fResp.Pack.VerifyComplete() != nil {
			t.Fatalf("[%s] read v2 pack failed: %v", format, err)
		}

		// 6. Disallowed or malformed sparse:oid expressions MUST fail with ErrProtocol (NOT ErrOutsideView)!
		zeroOID, _ := format.NullID()
		for _, badFilter := range []string{
			"sparse:oid=HEAD@{0}:.sparse",
			"sparse:oid=:a.txt",
			"sparse:oid=HEAD~abc:.sparse",
			"sparse:oid=HEAD^abc",
			"sparse:oid=HEAD^{unclosed",
			"sparse:oid=" + zeroOID.String(),
		} {
			bfArgs := transport.V2FetchArgs{Wants: []object.ID{c2}, Done: true, FilterSpec: badFilter}
			bfRaw, _ := transport.EncodeV2FetchArgs(format, bfArgs, v2Adv.Capabilities)
			var bfIn, bfOut bytes.Buffer
			bfWr, _ := transport.NewProtocolWriter(&bfIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
			_ = transport.WriteV2CommandRequest(ctx, bfWr, transport.V2CommandRequest{Command: "fetch", Format: format, Args: bfRaw}, v2Adv.Capabilities, lim)
			_, bfErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &bfIn, Writer: &bfOut,
			}, opts)
			if !errors.Is(bfErr, transport.ErrProtocol) {
				t.Fatalf("[%s] disallowed/malformed filter %q must fail with ErrProtocol, got %v", format, badFilter, bfErr)
			}
		}

		// Valid tree-path containing ".." / "@{" / "^-" when targeting an unknown path inside admitted HEAD
		// MUST NOT be falsely rejected with ErrProtocol (it evaluates tree path and returns ErrOutsideView)!
		for _, validPathFilter := range []string{
			"sparse:oid=HEAD:v1..v2/sparse",
			"sparse:oid=HEAD:cfg@{default}",
			"sparse:oid=HEAD:foo^-bar",
		} {
			vpArgs := transport.V2FetchArgs{Wants: []object.ID{c2}, Done: true, FilterSpec: validPathFilter}
			vpRaw, _ := transport.EncodeV2FetchArgs(format, vpArgs, v2Adv.Capabilities)
			var vpIn, vpOut bytes.Buffer
			vpWr, _ := transport.NewProtocolWriter(&vpIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
			_ = transport.WriteV2CommandRequest(ctx, vpWr, transport.V2CommandRequest{Command: "fetch", Format: format, Args: vpRaw}, v2Adv.Capabilities, lim)
			_, vpErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
				Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &vpIn, Writer: &vpOut,
			}, opts)
			if !errors.Is(vpErr, transport.ErrOutsideView) {
				t.Fatalf("[%s] valid tree-path filter %q = %v, want ErrOutsideView (not ErrProtocol)", format, validPathFilter, vpErr)
			}
		}

		// 7. RequestApprover denial returns ErrRequestDenied!
		denyOpts := opts
		denyOpts.Approver = transport.RequestApproverFunc(func(_ context.Context, req transport.UploadApprovalRequest) (transport.UploadApprovalDecision, error) {
			return transport.UploadApprovalDecision{Approved: false, Reason: "rate limited: " + req.Command}, nil
		})
		fIn.Reset()
		fOut.Reset()
		fWr, _ = transport.NewProtocolWriter(&fIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "fetch", lim)
		_ = transport.WriteV2CommandRequest(ctx, fWr, transport.V2CommandRequest{Command: "fetch", Format: format, Args: rawFArgs}, v2Adv.Capabilities, lim)
		if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &fIn, Writer: &fOut,
		}, denyOpts); !errors.Is(err, transport.ErrRequestDenied) {
			t.Fatalf("[%s] expected ErrRequestDenied, got %v", format, err)
		}
	}
}

func TestServeUploadPackAuthorityLevelsShallowAndAckModes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-policy-level",
		"REQ-upload-pack-policy-routes",
		"REQ-upload-pack-names",
		"REQ-upload-pack-sparse-forms",
		"REQ-upload-pack-commit-membership",
		"REQ-upload-pack-object-membership",
		"REQ-upload-pack-tag-membership",
		"REQ-upload-pack-have",
		"REQ-upload-pack-shallow-declaration",
		"REQ-upload-pack-required-id",
		"REQ-upload-pack-derived-objects",
		"REQ-upload-pack-tag",
		"REQ-upload-pack-bases",
		"REQ-upload-pack-base-fallback",
		"REQ-upload-pack-common",
		"REQ-upload-pack-ready",
		"REQ-upload-pack-ack-modes",
		"REQ-upload-pack-ack-private",
		"REQ-upload-pack-depth",
		"REQ-upload-pack-boundary-reply",
		"REQ-upload-pack-shallow-local",
		"REQ-upload-pack-depth-empty",
		"REQ-upload-pack-promised-cuts",
		"REQ-upload-pack-promisor-accepted",
		"REQ-upload-pack-round-accounting",
		"REQ-upload-pack-limit-stop",
		"REQ-upload-pack-internal-client",
		"REQ-upload-pack-native-authority",
		"REQ-upload-pack-native-authority-capabilities",
		"REQ-upload-pack-native-authority-scope",
		"REQ-upload-pack-native-authority-record",
		"REQ-upload-pack-native-authority-evidence",
	)

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "one\n")
	t1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	c1 := repo.objs.putCommitFull(ctx, t1, nil, 1700001000, "c1\n")

	b2 := repo.objs.putBlob(ctx, "two\n")
	t2 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b2})
	c2 := repo.objs.putCommitFull(ctx, t2, []object.ID{c1}, 1700002000, "c2\n")

	bHidden := repo.objs.putBlob(ctx, "hidden\n")
	tHidden := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "h.txt", id: bHidden})
	cHiddenAnc := repo.objs.putCommitFull(ctx, tHidden, nil, 1700001500, "h1\n")
	cHiddenTip := repo.objs.putCommitFull(ctx, tHidden, []object.ID{cHiddenAnc}, 1700002500, "h2\n")
	cDangling := repo.objs.putCommitFull(ctx, tHidden, nil, 1700003000, "dangling\n")

	allRefs := newServingMemRefStore(object.SHA1)
	allRefs.putDirect("refs/heads/main", c2)
	allRefs.putDirect("refs/hidden/branch", cHiddenTip)

	isHidden := transport.RefPredicateFunc(func(n reference.Name) bool {
		return strings.HasPrefix(n.String(), "refs/hidden/")
	})
	servedView, err := transport.SnapshotServedView(ctx, object.SHA1, allRefs, repo.objs, true, isHidden)
	if err != nil {
		t.Fatalf("SnapshotServedView: %v", err)
	}
	lim := transport.DefaultWireLimits()

	runV0StatelessWant := func(wantID object.ID, opts transport.UploadPackOptions) (transport.UploadPackRecord, error) {
		var advBuf bytes.Buffer
		_, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, AdvertiseOnly: true, Writer: &advBuf,
		}, opts)
		if err != nil {
			return transport.UploadPackRecord{}, err
		}
		advRd, _ := transport.NewProtocolReader(&advBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
		adv, err := transport.ReadV0Advertisement(ctx, advRd, transport.ServiceUploadPack, transport.ProtocolV0, object.SHA1, lim)
		if err != nil {
			return transport.UploadPackRecord{}, err
		}
		var reqBuf, respBuf bytes.Buffer
		wr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "req", lim)
		_ = transport.WriteV0FetchRequest(ctx, wr, transport.V0FetchRequest{
			Format: object.SHA1, Wants: []object.ID{wantID}, Features: transport.V0FetchFeatures{SideBand64k: true},
		}, adv.Capabilities, transport.ConversationStateless, transport.ProtocolV0, lim)
		_ = transport.WriteHaveBatch(ctx, wr, object.SHA1, transport.HaveBatch{Haves: []object.ID{c1, cHiddenTip}, Done: true}, transport.ProtocolV0, lim)
		return transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Reader: &reqBuf, Writer: &respBuf,
		}, opts)
	}

	// 1. Uniform IDPolicyTipsOnly vs IDPolicyWithinView vs IDPolicyAnythingInStore:
	baseOpts := transport.DefaultUploadPackOptions()
	baseOpts.Format = object.SHA1
	baseOpts.Objects = repo.objs
	baseOpts.References = servedView

	tipsOpts := baseOpts
	tipsOpts.IDPolicy = transport.IDPolicyTipsOnly
	if _, err := runV0StatelessWant(c2, tipsOpts); err != nil {
		t.Fatalf("IDPolicyTipsOnly must admit tip c2: %v", err)
	}
	if _, err := runV0StatelessWant(c1, tipsOpts); !errors.Is(err, transport.ErrOutsideView) {
		t.Fatalf("IDPolicyTipsOnly must reject non-tip c1: %v", err)
	}
	if _, err := runV0StatelessWant(c1, baseOpts); err != nil {
		t.Fatalf("IDPolicyWithinView must admit reachable c1: %v", err)
	}
	if _, err := runV0StatelessWant(cHiddenTip, baseOpts); !errors.Is(err, transport.ErrOutsideView) {
		t.Fatalf("IDPolicyWithinView must reject hidden tip cHiddenTip: %v", err)
	}
	anyOpts := baseOpts
	anyOpts.IDPolicy = transport.IDPolicyAnythingInStore
	if _, err := runV0StatelessWant(cDangling, anyOpts); err != nil {
		t.Fatalf("IDPolicyAnythingInStore must admit dangling commit: %v", err)
	}

	// 2. ProofPolicyIndexedOnly without accelerator fails non-tip reachability with ErrMembershipUnavailable!
	idxOnlyOpts := baseOpts
	idxOnlyOpts.ProofPolicy = transport.ProofPolicyIndexedOnly
	if _, err := runV0StatelessWant(c1, idxOnlyOpts); !errors.Is(err, transport.ErrMembershipUnavailable) {
		t.Fatalf("ProofPolicyIndexedOnly without accelerator must return ErrMembershipUnavailable, got %v", err)
	}

	// 3. NativeUploadAuthority 8-way matrix across (AllowTip, AllowReachable, AllowAny)!
	for mask := range 8 {
		allowTip := (mask & 1) != 0
		allowReach := (mask & 2) != 0
		allowAny := (mask & 4) != 0
		effTip := allowTip || allowAny
		effReach := allowReach || allowAny

		naOpts := baseOpts
		naOpts.NativeAuthority = &transport.NativeUploadAuthority{
			AllReferences:            allRefs,
			IsHidden:                 isHidden,
			AllowTipSHA1InWant:       allowTip,
			AllowReachableSHA1InWant: allowReach,
			AllowAnySHA1InWant:       allowAny,
		}

		// Hidden tip cHiddenTip in stateless v0: admitted iff effTip || effReach!
		recTip, errTip := runV0StatelessWant(cHiddenTip, naOpts)
		if effTip || effReach {
			if errTip != nil || recTip.EffectiveAllowTip != effTip || recTip.EffectiveAllowReachable != effReach {
				t.Fatalf("mask=%d hidden tip expected admitted, got (%+v, %v)", mask, recTip, errTip)
			}
		} else if !errors.Is(errTip, transport.ErrOutsideView) {
			t.Fatalf("mask=%d hidden tip expected ErrOutsideView, got %v", mask, errTip)
		}

		// Dangling commit cDangling: admitted iff allowAny!
		_, errDang := runV0StatelessWant(cDangling, naOpts)
		if allowAny {
			if errDang != nil {
				t.Fatalf("mask=%d dangling expected admitted under AllowAny, got %v", mask, errDang)
			}
		} else if !errors.Is(errDang, transport.ErrOutsideView) {
			t.Fatalf("mask=%d dangling expected ErrOutsideView without AllowAny, got %v", mask, errDang)
		}

		// V2 `want-ref` MUST still reject hidden ref `refs/hidden/branch` even under AllowAny!
		var v2In, v2Out bytes.Buffer
		wr2, _ := transport.NewProtocolWriter(&v2In, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		var v2Caps transport.CapabilityList
		v2Caps.AddValue("fetch", "ref-in-want")
		fRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
			WantRefs: []reference.Name{reference.MustNewName("refs/hidden/branch")},
			Done:     true,
		}, v2Caps)
		_ = transport.WriteV2CommandRequest(ctx, wr2, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: fRaw}, v2Caps, lim)
		_, wRefErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &v2In, Writer: &v2Out,
		}, naOpts)
		if !errors.Is(wRefErr, transport.ErrOutsideView) {
			t.Fatalf("mask=%d v2 want-ref on hidden ref must ALWAYS return ErrOutsideView, got %v", mask, wRefErr)
		}
	}

	// 4. Shallow declaration non-commit fails with ErrProtocol; deepen-since excluding all wants fails with ErrProtocol!
	var shIn, shOut bytes.Buffer
	var v2Caps transport.CapabilityList
	v2Caps.AddValue("fetch", "shallow")
	shWr, _ := transport.NewProtocolWriter(&shIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	shRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants:   []object.ID{c2},
		Shallow: []object.ID{b1}, // blob, not commit!
		Done:    true,
	}, v2Caps)
	_ = transport.WriteV2CommandRequest(ctx, shWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: shRaw}, v2Caps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &shIn, Writer: &shOut,
	}, baseOpts); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("non-commit shallow declaration must fail with ErrProtocol, got %v", err)
	}

	shIn.Reset()
	shOut.Reset()
	shWr, _ = transport.NewProtocolWriter(&shIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	emptyDepthRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants: []object.ID{c2},
		Depth: transport.DepthSpec{DeepenSince: opt.Of[int64](1900000000)},
		Done:  true,
	}, v2Caps)
	_ = transport.WriteV2CommandRequest(ctx, shWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: emptyDepthRaw}, v2Caps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &shIn, Writer: &shOut,
	}, baseOpts); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("deepen-since excluding all wants must fail with ErrProtocol, got %v", err)
	}

	// 5. multi_ack_detailed + no-done continuous/stateless round + PriorRounds limit!
	convClient, srvStream := transport.NewInMemoryStream(transport.ServiceUploadPack)
	srvDone := make(chan error, 1)
	go func() {
		_, sErr := transport.ServeUploadPack(ctx, transport.ServerExchangeFromStream(srvStream), baseOpts)
		srvDone <- sErr
		_ = srvStream.Close()
	}()
	cRd, _ := transport.NewProtocolReader(convClient.Reader(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
	cWr, _ := transport.NewProtocolWriter(convClient.Writer(), transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "req", lim)
	cAdv, err := transport.ReadV0Advertisement(ctx, cRd, transport.ServiceUploadPack, transport.ProtocolV0, object.SHA1, lim)
	if err != nil {
		t.Fatalf("stream ReadV0Advertisement: %v", err)
	}
	if wErr := transport.WriteV0FetchRequest(ctx, cWr, transport.V0FetchRequest{
		Format: object.SHA1,
		Wants:  []object.ID{c2},
		Features: transport.V0FetchFeatures{
			MultiAckDetailed: true,
			SideBand64k:      true,
			ThinPack:         true,
		},
	}, cAdv.Capabilities, transport.ConversationStream, transport.ProtocolV0, lim); wErr != nil {
		_ = convClient.Close()
		sErr := <-srvDone
		t.Fatalf("WriteV0FetchRequest: %v (srvErr=%v)", wErr, sErr)
	}
	// Round 1: have c1 (flushed, not done) -> server sends ACK c1 common, ACK c1 ready, NAK!
	if hErr := transport.WriteHaveBatch(ctx, cWr, object.SHA1, transport.HaveBatch{Haves: []object.ID{c1}}, transport.ProtocolV0, lim); hErr != nil {
		_ = convClient.Close()
		sErr := <-srvDone
		t.Fatalf("WriteHaveBatch: %v (srvErr=%v)", hErr, sErr)
	}
	ack1, aErr1 := transport.ReadAckPacket(ctx, cRd, object.SHA1, transport.AckModeDetailed, transport.ProtocolV0, lim)
	ack2, aErr2 := transport.ReadAckPacket(ctx, cRd, object.SHA1, transport.AckModeDetailed, transport.ProtocolV0, lim)
	ack3, aErr3 := transport.ReadAckPacket(ctx, cRd, object.SHA1, transport.AckModeDetailed, transport.ProtocolV0, lim)
	if aErr1 != nil || aErr2 != nil || aErr3 != nil || ack1.Kind != transport.AckCommon || ack2.Kind != transport.AckReady || ack3.Kind != transport.AckNAK {
		_ = convClient.Close()
		sErr := <-srvDone
		t.Fatalf("detailed ack sequence = (%+v/%v, %+v/%v, %+v/%v) srvErr=%v", ack1, aErr1, ack2, aErr2, ack3, aErr3, sErr)
	}
	// Round 2: done -> ACK c1 final + pack!
	_ = transport.WriteHaveBatch(ctx, cWr, object.SHA1, transport.HaveBatch{Done: true}, transport.ProtocolV0, lim)
	ackFinal, _ := transport.ReadAckPacket(ctx, cRd, object.SHA1, transport.AckModeDetailed, transport.ProtocolV0, lim)
	if ackFinal.Kind != transport.AckFinal || ackFinal.ID != c1 {
		t.Fatalf("expected AckFinal(c1), got %+v", ackFinal)
	}
	ps, err := transport.ReadV0PackStream(ctx, cRd, nil, pktline.Sideband64k, nil, transport.ProtocolV0, lim, nil)
	if err != nil {
		t.Fatalf("ReadV0PackStream: %v", err)
	}
	thinBytes, err := io.ReadAll(ps)
	if err != nil || ps.VerifyComplete() != nil {
		t.Fatalf("read thin pack failed: %v", err)
	}
	if sErr := <-srvDone; sErr != nil {
		t.Fatalf("ServeUploadPack stream error: %v", sErr)
	}
	_ = convClient.Close()

	// Verify thinBytes completes cleanly against repo.objs!
	if _, err := pack.Ingest(ctx, object.SHA1, bytes.NewReader(thinBytes), pack.IngestOptions{
		BaseSource: repo.objs, AllowThin: true, FixThin: true,
		MaxInputBytes: 1 << 20, MaxWholeObjectBytes: 1 << 20, MaxDeltaResultBytes: 1 << 20, MaxDeltaChainDepth: 50, MaxWorkspaceBytes: 1 << 20,
	}); err != nil {
		t.Fatalf("Ingest thin pack failed: %v", err)
	}

	// 6. Promisor cuts fail unless client announces matching promisor-remote!
	promBase := newServingMemObjectStore(object.SHA1)
	missingPromisedBlob := testSHA1ID(0x99)
	tProm := promBase.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "p.bin", id: missingPromisedBlob})
	cProm := promBase.putCommitFull(ctx, tProm, nil, 1700004000, "prom\n")
	promStore := promisor.WrapStore(promBase)
	tPromObj, _ := promBase.Object(ctx, tProm)
	cPromObj, _ := promBase.Object(ctx, cProm)
	if err := promStore.PersistPromisor(ctx, tPromObj, cPromObj); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}
	promReader := promisor.NewClassifierReader(promStore)
	promRefs := newServingMemRefStore(object.SHA1)
	promRefs.putDirect("refs/heads/main", cProm)
	promOpts := transport.DefaultUploadPackOptions()
	promOpts.Format = object.SHA1
	promOpts.Objects = promReader
	promOpts.References = promRefs
	promOpts.Features.PromisorRemotes = []transport.PromisorRemoteInfo{
		{Name: "origin", URL: "https://promisor.example.com/repo.git"},
	}

	var pIn, pOut bytes.Buffer
	var pCaps transport.CapabilityList
	pCaps.AddValue("fetch", "promisor-remote")
	pCaps.AddValue("promisor-remote", "name=origin,url=https%3A%2F%2Fpromisor.example.com%2Frepo.git")
	pWr, _ := transport.NewProtocolWriter(&pIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	pRawNoAccept, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{Wants: []object.ID{cProm}, Done: true}, pCaps)
	_ = transport.WriteV2CommandRequest(ctx, pWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: pRawNoAccept}, pCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &pIn, Writer: &pOut,
	}, promOpts); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("expected promisor.ErrPromised when client did not accept promisor-remote, got %v", err)
	}

	pIn.Reset()
	pOut.Reset()
	pWr, _ = transport.NewProtocolWriter(&pIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	pRawAccept, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{Wants: []object.ID{cProm}, Done: true}, pCaps)
	if wErr := transport.WriteV2CommandRequest(ctx, pWr, transport.V2CommandRequest{
		Command:               "fetch",
		Format:                object.SHA1,
		AcceptedPromisorNames: []string{"origin"},
		Args:                  pRawAccept,
	}, pCaps, lim); wErr != nil {
		t.Fatalf("WriteV2CommandRequest(promisor): %v", wErr)
	}
	recProm, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &pIn, Writer: &pOut,
	}, promOpts)
	if err != nil || !recProm.TransferCompleted {
		t.Fatalf("expected promisor-accepted fetch to succeed omitting promised blob, got (%+v, %v)", recProm, err)
	}
	_ = revision.ExclusionPlain
}

func TestServeUploadPackPackObjectsHookAndLimitsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-provider",
		"REQ-upload-pack-limits",
		"REQ-upload-pack-limit-stop",
	)

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	b := repo.objs.putBlob(ctx, "hooked blob\n")
	tr := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "b.txt", id: b})
	cm := repo.objs.putCommitFull(ctx, tr, nil, 1700005000, "cm\n")
	repo.refs.putDirect("refs/heads/main", cm)
	packBytes := buildTestPackBytes(ctx, repo.objs, []object.ID{cm, tr, b}, nil)

	// PackObjectsHookProvider authorized + verified against ServedView!
	var spawnedFP *bufferedFakeRunningProcess
	hookOpts := transport.DefaultPackObjectsHookOptions()
	hookOpts.Program = "/usr/lib/git-core/custom-pack-hook"
	hookOpts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) {
		return true, nil
	})
	hookOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		fp := newBufferedFakeRunningProcess(packBytes, nil, 0)
		spawnedFP = fp
		return fp, nil
	})

	opts := transport.DefaultUploadPackOptions()
	opts.Format = object.SHA1
	opts.Objects = repo.objs
	opts.References = repo.refs
	opts.PackProvider = transport.NewPackObjectsHookProvider(hookOpts)

	lim := transport.DefaultWireLimits()
	var v2Caps transport.CapabilityList
	v2Caps.AddValue("fetch", "shallow")
	var reqBuf, respBuf bytes.Buffer
	wr, _ := transport.NewProtocolWriter(&reqBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	fRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{Wants: []object.ID{cm}, Done: true}, v2Caps)
	_ = transport.WriteV2CommandRequest(ctx, wr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: fRaw}, v2Caps, lim)
	rec, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &reqBuf, Writer: &respBuf,
	}, opts)
	var sawStdin string
	if spawnedFP != nil {
		sawStdin = spawnedFP.stdin.String()
	}
	if err != nil || !rec.TransferCompleted || !strings.Contains(sawStdin, cm.String()) {
		t.Fatalf("PackObjectsHookProvider fetch = (%+v, %v), stdin=%q", rec, err, sawStdin)
	}

	// Rapid property check on MaxWantRecords / MaxHaveRecords bounds!
	rapid.Check(t, func(rt *rapid.T) {
		maxWants := rapid.IntRange(0, 4).Draw(rt, "maxWants")
		sendWants := rapid.IntRange(1, 6).Draw(rt, "sendWants")

		lOpts := transport.DefaultUploadPackOptions()
		lOpts.Format = object.SHA1
		lOpts.Objects = repo.objs
		lOpts.References = repo.refs
		lOpts.Limits.MaxWantRecords = maxWants

		var wants []object.ID
		for range sendWants {
			wants = append(wants, cm) // repeated wants count against MaxWantRecords!
		}
		var inBuf, outBuf bytes.Buffer
		w, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		raw, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{Wants: wants, Done: true}, v2Caps)
		_ = transport.WriteV2CommandRequest(ctx, w, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: raw}, v2Caps, lim)
		_, sErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &inBuf, Writer: &outBuf,
		}, lOpts)
		if sendWants > maxWants {
			if !errors.Is(sErr, transport.ErrProtocol) {
				rt.Fatalf("sendWants=%d > maxWants=%d must fail with ErrProtocol, got %v", sendWants, maxWants, sErr)
			}
		} else if sErr != nil {
			rt.Fatalf("sendWants=%d <= maxWants=%d failed unexpectedly: %v", sendWants, maxWants, sErr)
		}
	})
}

type payloadOpenSpyReader struct {
	format object.Format
	base   object.Reader
	opened map[object.ID]int
}

func (r *payloadOpenSpyReader) Format() object.Format { return r.format }

func (r *payloadOpenSpyReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(obj.ID(), obj.Kind(), &spyContent{
		id:     id,
		inner:  obj,
		opened: r.opened,
	}, r)
}

type spyContent struct {
	id     object.ID
	inner  object.Object
	opened map[object.ID]int
}

func (c *spyContent) Size(ctx context.Context) (uint64, error) {
	return c.inner.Size(ctx)
}

func (c *spyContent) Open(ctx context.Context) (io.ReadCloser, error) {
	c.opened[c.id]++
	return c.inner.Open(ctx)
}

func TestServeUploadPackPromisorShallowSidebandAllAndVerification(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-inputs",
		"REQ-upload-pack-unavailable",
		"REQ-upload-pack-sparse-forms",
		"REQ-upload-pack-depth",
		"REQ-upload-pack-boundary-reply",
		"REQ-upload-pack-shallow-local",
		"REQ-upload-pack-promised-cuts",
		"REQ-upload-pack-promisor-accepted",
		"REQ-upload-pack-content-verification",
		"REQ-upload-pack-pack-uris",
		"REQ-upload-pack-progress",
		"REQ-upload-pack-round-accounting",
		"REQ-upload-pack-limit-stop",
		"REQ-upload-pack-native-authority-inputs",
		"REQ-upload-pack-native-authority-scope",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	// 1. Typed-nil *Func adapters in UploadPackOptions fail preflight with ErrInvalidServingPolicy!
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "line1\n")
	t1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b1})
	c1 := repo.objs.putCommitFull(ctx, t1, nil, 1700100100, "c1\n")
	b2 := repo.objs.putBlob(ctx, "line1\nline2\n")
	t2 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b2})
	c2 := repo.objs.putCommitFull(ctx, t2, []object.ID{c1}, 1700100200, "c2\n")
	b3 := repo.objs.putBlob(ctx, "line1\nline2\nline3\n")
	t3 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "f.txt", id: b3})
	c3 := repo.objs.putCommitFull(ctx, t3, []object.ID{c2}, 1700100300, "c3\n")
	repo.refs.putDirect("refs/heads/main", c3)

	baseOpts := transport.DefaultUploadPackOptions()
	baseOpts.Format = object.SHA1
	baseOpts.Objects = repo.objs
	baseOpts.References = repo.refs

	for _, mutate := range []func(*transport.UploadPackOptions){
		func(o *transport.UploadPackOptions) { o.PackProvider = transport.PackProviderFunc(nil) },
		func(o *transport.UploadPackOptions) { o.MembershipProvider = transport.MembershipProviderFunc(nil) },
		func(o *transport.UploadPackOptions) { o.BlobResolver = revision.BlobExpressionResolverFunc(nil) },
		func(o *transport.UploadPackOptions) {
			o.ReachabilityAccelerator = revision.ObjectReachabilityAcceleratorFunc(nil)
		},
	} {
		bad := baseOpts
		mutate(&bad)
		if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, AdvertiseOnly: true, Writer: &bytes.Buffer{},
		}, bad); !errors.Is(err, transport.ErrInvalidServingPolicy) {
			t.Fatalf("expected ErrInvalidServingPolicy for typed-nil adapter, got %v", err)
		}
	}

	// 2. Standalone UploadPackOptions.Promisor (without pre-wrapping Objects in NewClassifierReader)
	// AND filter-omitted promised leaf succeeding without promisor-remote acceptance!
	promPlain := newServingMemObjectStore(object.SHA1)
	missingPromBlob := testSHA1ID(0x88)
	tProm := promPlain.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "large.bin", id: missingPromBlob})
	cProm := promPlain.putCommitFull(ctx, tProm, nil, 1700100400, "prom-commit\n")
	promSidecar := promisor.WrapStore(newServingMemObjectStore(object.SHA1))
	tPromObj, _ := promPlain.Object(ctx, tProm)
	cPromObj, _ := promPlain.Object(ctx, cProm)
	if err := promSidecar.PersistPromisor(ctx, tPromObj, cPromObj); err != nil {
		t.Fatalf("PersistPromisor: %v", err)
	}
	promRefs := newServingMemRefStore(object.SHA1)
	promRefs.putDirect("refs/heads/main", cProm)

	promOpts := transport.DefaultUploadPackOptions()
	promOpts.Format = object.SHA1
	promOpts.Objects = promPlain // plain reader with zero promisor capabilities!
	promOpts.Promisor = promSidecar
	promOpts.References = promRefs
	promOpts.Features.PromisorRemotes = []transport.PromisorRemoteInfo{
		{Name: "origin", URL: "https://promisor.example.com/r.git"},
	}

	var v2PromCaps transport.CapabilityList
	v2PromCaps.AddValue("fetch", "filter promisor-remote")
	v2PromCaps.AddValue("promisor-remote", "name=origin,url=https%3A%2F%2Fpromisor.example.com%2Fr.git")

	// 2a. Unfiltered fetch without accepting promisor-remote fails with promisor.ErrPromised (classified via opts.Promisor!):
	var pIn, pOut bytes.Buffer
	pWr, _ := transport.NewProtocolWriter(&pIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	unfilteredArgs, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{Wants: []object.ID{cProm}, Done: true}, v2PromCaps)
	_ = transport.WriteV2CommandRequest(ctx, pWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: unfilteredArgs}, v2PromCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &pIn, Writer: &pOut,
	}, promOpts); !errors.Is(err, promisor.ErrPromised) {
		t.Fatalf("expected promisor.ErrPromised via standalone opts.Promisor, got %v", err)
	}

	// 2b. Filtered fetch (`filter=blob:none`) omits missingPromBlob and SUCCEEDS without accepting promisor-remote!
	pIn.Reset()
	pOut.Reset()
	pWr, _ = transport.NewProtocolWriter(&pIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	blobNoneArgs, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants:      []object.ID{cProm},
		FilterSpec: "blob:none",
		Done:       true,
	}, v2PromCaps)
	_ = transport.WriteV2CommandRequest(ctx, pWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: blobNoneArgs}, v2PromCaps, lim)
	recBlobNone, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &pIn, Writer: &pOut,
	}, promOpts)
	if err != nil || !recBlobNone.TransferCompleted {
		t.Fatalf("expected filter=blob:none fetch with omitted promised blob to succeed without promisor acceptance, got (%+v, %v)", recBlobNone, err)
	}

	// 3. sparse:oid hidden commit/tag gate BEFORE payload open + uniform wire error + SidebandAll band-3 error & band-2 progress!
	hiddenSparseBlob := repo.objs.putBlob(ctx, "secret\n")
	hiddenTree := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: ".sparse", id: hiddenSparseBlob})
	hiddenCommit := repo.objs.putCommitFull(ctx, hiddenTree, nil, 1700100500, "hidden-cm\n")
	hiddenTag := repo.objs.putAnnotatedTag(ctx, hiddenSparseBlob, object.KindBlob, "hidden-tag")
	absentOID := testSHA1ID(0xd4)

	spy := &payloadOpenSpyReader{format: object.SHA1, base: repo.objs, opened: make(map[object.ID]int)}
	spyOpts := baseOpts
	spyOpts.Objects = spy

	var v2FullCaps transport.CapabilityList
	v2FullCaps.AddValue("fetch", "shallow filter sideband-all packfile-uris")

	var wireMsgs []string
	for _, spec := range []string{
		"sparse:oid=" + hiddenCommit.String() + ":.sparse",
		"sparse:oid=" + hiddenTag.String(),
		"sparse:oid=" + absentOID.String() + ":.sparse",
	} {
		var sIn, sOut bytes.Buffer
		sWr, _ := transport.NewProtocolWriter(&sIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		fArgs := transport.V2FetchArgs{Wants: []object.ID{c3}, FilterSpec: spec, SidebandAll: true, Done: true}
		rawArgs, _ := transport.EncodeV2FetchArgs(object.SHA1, fArgs, v2FullCaps)
		_ = transport.WriteV2CommandRequest(ctx, sWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: rawArgs}, v2FullCaps, lim)
		_, sErr := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &sIn, Writer: &sOut,
		}, spyOpts)
		if !errors.Is(sErr, transport.ErrOutsideView) {
			t.Fatalf("sparse spec %q expected ErrOutsideView, got %v", spec, sErr)
		}
		// Because SidebandAll=true, ReadV2FetchResponse must demultiplex band-3 RemoteError cleanly!
		sRd, _ := transport.NewProtocolReader(&sOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		_, rErr := transport.ReadV2FetchResponse(ctx, sRd, object.SHA1, fArgs, nil, lim, nil)
		var remErr *transport.RemoteError
		if !errors.As(rErr, &remErr) || remErr.Source != pktline.RemoteSourceSideband3 {
			t.Fatalf("SidebandAll error for %q must demux as band-3 RemoteError, got %v", spec, rErr)
		}
		wireMsgs = append(wireMsgs, remErr.Message)
	}
	if spy.opened[hiddenCommit] != 0 || spy.opened[hiddenTag] != 0 || spy.opened[hiddenTree] != 0 {
		t.Fatalf("sparse:oid opened hidden object payload before authority check: %+v", spy.opened)
	}
	if wireMsgs[0] != wireMsgs[1] || wireMsgs[1] != wireMsgs[2] {
		t.Fatalf("sparse:oid hidden vs absent leaked distinct wire messages: %q", wireMsgs)
	}

	// SidebandAll=true successful fetch emits band-2 progress!
	var sbIn, sbOut bytes.Buffer
	sbWr, _ := transport.NewProtocolWriter(&sbIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	sbArgs := transport.V2FetchArgs{Wants: []object.ID{c3}, SidebandAll: true, Done: true}
	sbRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, sbArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, sbWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: sbRaw}, v2FullCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &sbIn, Writer: &sbOut,
	}, baseOpts); err != nil {
		t.Fatalf("SidebandAll fetch failed: %v", err)
	}
	clientProgress := &eventCollector{}
	sbRd, _ := transport.NewProtocolReader(&sbOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	sbResp, err := transport.ReadV2FetchResponse(ctx, sbRd, object.SHA1, sbArgs, clientProgress, lim, nil)
	if err != nil {
		t.Fatalf("ReadV2FetchResponse(SidebandAll): %v", err)
	}
	_, _ = io.ReadAll(sbResp.Pack)
	sawProgress := false
	for _, ev := range clientProgress.snapshot() {
		if ev.Kind == transport.EventProgress && strings.Contains(string(ev.Message), "Counting objects:") {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Fatalf("expected band-2 progress event when SidebandAll=true, got %+v", clientProgress.snapshot())
	}

	// 4. Pre-filtered opts.References + NativeAuthority{AllReferences, IsHidden: nil}:
	// ls-refs only advertises opts.References, while explicit want of hidden tip in AllReferences succeeds!
	allRefs := newServingMemRefStore(object.SHA1)
	allRefs.putDirect("refs/heads/main", c3)
	allRefs.putDirect("refs/hidden/tip", hiddenCommit)
	naPreFiltered := baseOpts
	naPreFiltered.References = repo.refs // pre-filtered to refs/heads/main only!
	naPreFiltered.NativeAuthority = &transport.NativeUploadAuthority{
		AllReferences:      allRefs,
		AllowTipSHA1InWant: true,
	}
	var lsIn, lsOut bytes.Buffer
	lsWr, _ := transport.NewProtocolWriter(&lsIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "ls", lim)
	var lsCaps transport.CapabilityList
	lsCaps.Add("ls-refs")
	_ = transport.WriteV2CommandRequest(ctx, lsWr, transport.V2CommandRequest{Command: "ls-refs", Format: object.SHA1}, lsCaps, lim)
	recPreLs, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &lsIn, Writer: &lsOut,
	}, naPreFiltered)
	if err != nil || len(recPreLs.ListedRefs) != 1 || recPreLs.ListedRefs[0].Name.String() != "refs/heads/main" {
		t.Fatalf("pre-filtered opts.References leaked AllReferences in ls-refs: (%+v, %v)", recPreLs.ListedRefs, err)
	}
	var wantHidIn, wantHidOut bytes.Buffer
	whWr, _ := transport.NewProtocolWriter(&wantHidIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	whArgs := transport.V2FetchArgs{Wants: []object.ID{hiddenCommit}, Done: true}
	whRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, whArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, whWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: whRaw}, v2FullCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &wantHidIn, Writer: &wantHidOut,
	}, naPreFiltered); err != nil {
		t.Fatalf("expected AllowTipSHA1InWant over AllReferences with pre-filtered References to admit hidden tip: %v", err)
	}

	// 5. Shallow deepening/unshallowing (`have <clientShallow>`), `deepen-relative`, stateless v0 Round 1 depth-only clean EOF,
	// 1-commit root `--depth=1`, and v2 shallow-server `shallow-info` without client `deepen`!
	// 5a. Stateless v0 Round 1 depth-only (`want c3` + `deepen 1` + `0000` + clean EOF):
	var advV0Buf bytes.Buffer
	_, _ = transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, AdvertiseOnly: true, Writer: &advV0Buf,
	}, baseOpts)
	advV0Rd, _ := transport.NewProtocolReader(&advV0Buf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "adv", lim)
	advV0, _ := transport.ReadV0Advertisement(ctx, advV0Rd, transport.ServiceUploadPack, transport.ProtocolV0, object.SHA1, lim)

	var r1In, r1Out bytes.Buffer
	r1Wr, _ := transport.NewProtocolWriter(&r1In, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "req", lim)
	if err := transport.WriteV0FetchRequest(ctx, r1Wr, transport.V0FetchRequest{
		Format:   object.SHA1,
		Wants:    []object.ID{c3},
		Depth:    transport.DepthSpec{Deepen: 1},
		Features: transport.V0FetchFeatures{SideBand64k: true, Shallow: true},
	}, advV0.Capabilities, transport.ConversationStateless, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WriteV0FetchRequest(r1 depth-only): %v", err)
	}
	recR1, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Reader: &r1In, Writer: &r1Out,
	}, baseOpts)
	if err != nil || recR1.TransferCompleted || !slices.Equal(recR1.ShallowUpdate.Shallow, []object.ID{c3}) {
		t.Fatalf("stateless v0 depth-only Round 1 = (%+v, %v)", recR1, err)
	}
	r1Rd, _ := transport.NewProtocolReader(&r1Out, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "sh", lim)
	r1Shallow, err := transport.ReadShallowReply(ctx, r1Rd, object.SHA1, nil, transport.ProtocolV0, lim)
	if err != nil || !slices.Equal(r1Shallow.Shallow, []object.ID{c3}) {
		t.Fatalf("ReadShallowReply(Round 1) = (%+v, %v)", r1Shallow, err)
	}

	// 5b. Deepening/unshallowing (`want c3`, `shallow c2`, `have c2`, `deepen 3`, `done`):
	// Client currently has shallow boundary at c2 (`c3 -> c2` depth 2); deepening to depth 3 unshallows c2,
	// marks root c1 shallow (`bestDepth=3 >= maxDepth=3`), and delivers c1 in the pack without re-sending c2!
	var dpIn, dpOut bytes.Buffer
	dpWr, _ := transport.NewProtocolWriter(&dpIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	dpArgs := transport.V2FetchArgs{
		Wants:   []object.ID{c3},
		Shallow: []object.ID{c2},
		Haves:   []object.ID{c2},
		Depth:   transport.DepthSpec{Deepen: 3},
		Done:    true,
	}
	dpRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, dpArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, dpWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: dpRaw}, v2FullCaps, lim)
	recDp, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &dpIn, Writer: &dpOut,
	}, baseOpts)
	if err != nil || !slices.Contains(recDp.ShallowUpdate.Unshallow, c2) || !slices.Contains(recDp.SelectedIDs, c1) || slices.Contains(recDp.SelectedIDs, c2) {
		t.Fatalf("deepen/unshallow with have c2 = (unshallow=%v, shallow=%v, selected=%v, err=%v)", recDp.ShallowUpdate.Unshallow, recDp.ShallowUpdate.Shallow, recDp.SelectedIDs, err)
	}

	// 5c. `deepen-relative` (`want c3`, `shallow c2`, `have c2`, `deepen 1`, `deepen-relative`, `done`):
	// `c2` is at 1-based depth 2 from `c3`, so `maxDepth = 2 + 1 = 3` -> unshallows c2 and delivers c1!
	var drIn, drOut bytes.Buffer
	drWr, _ := transport.NewProtocolWriter(&drIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	drArgs := transport.V2FetchArgs{
		Wants:   []object.ID{c3},
		Shallow: []object.ID{c2},
		Haves:   []object.ID{c2},
		Depth:   transport.DepthSpec{Deepen: 1, DeepenRelative: true},
		Done:    true,
	}
	drRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, drArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, drWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: drRaw}, v2FullCaps, lim)
	recDr, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &drIn, Writer: &drOut,
	}, baseOpts)
	if err != nil || !slices.Contains(recDr.ShallowUpdate.Unshallow, c2) || !slices.Contains(recDr.SelectedIDs, c1) {
		t.Fatalf("deepen-relative = (unshallow=%v, shallow=%v, selected=%v, err=%v)", recDr.ShallowUpdate.Unshallow, recDr.ShallowUpdate.Shallow, recDr.SelectedIDs, err)
	}

	// 5d. 1-commit root repo with `deepen 1` marks root commit shallow:
	rootRepo := newServingTestRepo(object.SHA1)
	rb := rootRepo.objs.putBlob(ctx, "root\n")
	rt := rootRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "r.txt", id: rb})
	rcm := rootRepo.objs.putCommitFull(ctx, rt, nil, 1700100600, "root\n")
	rootRepo.refs.putDirect("refs/heads/main", rcm)
	rootOpts := transport.DefaultUploadPackOptions()
	rootOpts.Format = object.SHA1
	rootOpts.Objects = rootRepo.objs
	rootOpts.References = rootRepo.refs
	var rtIn, rtOut bytes.Buffer
	rtWr, _ := transport.NewProtocolWriter(&rtIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	rtArgs := transport.V2FetchArgs{Wants: []object.ID{rcm}, Depth: transport.DepthSpec{Deepen: 1}, Done: true}
	rtRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, rtArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, rtWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: rtRaw}, v2FullCaps, lim)
	recRoot, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &rtIn, Writer: &rtOut,
	}, rootOpts)
	if err != nil || !slices.Equal(recRoot.ShallowUpdate.Shallow, []object.ID{rcm}) {
		t.Fatalf("1-commit root deepen 1 must mark root shallow, got (%+v, %v)", recRoot.ShallowUpdate, err)
	}

	// 5e. Shallow server (`repoShallow = [c2]`) in Protocol v2 WITHOUT client `deepen` emits `shallow c2` in `shallow-info`!
	repo.objs.shallowBoundary = []object.ID{c2}
	shSrvOpts := baseOpts
	shSrvOpts.Shallow = repo.objs
	var ssIn, ssOut bytes.Buffer
	ssWr, _ := transport.NewProtocolWriter(&ssIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	ssArgs := transport.V2FetchArgs{Wants: []object.ID{c3}, Done: true}
	ssRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, ssArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, ssWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: ssRaw}, v2FullCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &ssIn, Writer: &ssOut,
	}, shSrvOpts); err != nil {
		t.Fatalf("v2 shallow server fetch without client deepen failed: %v", err)
	}
	ssRd, _ := transport.NewProtocolReader(&ssOut, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	ssResp, err := transport.ReadV2FetchResponse(ctx, ssRd, object.SHA1, ssArgs, nil, lim, nil)
	if err != nil || !ssResp.HasShallowInfo || !slices.Equal(ssResp.ShallowInfo.Shallow, []object.ID{c2}) {
		t.Fatalf("v2 shallow server response = (%+v, %v)", ssResp, err)
	}
	_, _ = io.ReadAll(ssResp.Pack)
	repo.objs.shallowBoundary = nil

	// 6. VerifyOfferedContent checks URI checksum mismatch, inline+URI union completeness, and hidden bundle head under NativeUploadAuthority!
	b1PackRes, _ := pack.Write(ctx, repo.objs, []object.ID{b1}, pack.DefaultWriteOptions())
	badChecksumOpts := baseOpts
	badChecksumOpts.Features.PackfileURIs = true
	badChecksumOpts.VerifyOfferedContent = true
	badChecksumOpts.OfferedPackfileURIs = []transport.OfferedPackfileURI{
		{
			Checksum:     testSHA1ID(0x55), // wrong checksum!
			URI:          "https://cdn.example.com/b1.pack",
			CoveredIDs:   []object.ID{b1},
			Asserted:     true,
			PackContents: b1PackRes.PackBytes,
		},
	}
	var vcIn, vcOut bytes.Buffer
	vcWr, _ := transport.NewProtocolWriter(&vcIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	vcArgs := transport.V2FetchArgs{Wants: []object.ID{c1}, PackfileURIProtocols: []string{"https"}, Done: true}
	vcRaw, _ := transport.EncodeV2FetchArgs(object.SHA1, vcArgs, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, vcWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: vcRaw}, v2FullCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &vcIn, Writer: &vcOut,
	}, badChecksumOpts); !errors.Is(err, transport.ErrServingFunctionFailed) {
		t.Fatalf("expected ErrServingFunctionFailed on mismatched OfferedPackfileURI checksum, got %v", err)
	}

	incompleteProviderOpts := baseOpts
	incompleteProviderOpts.VerifyOfferedContent = true
	incompleteProviderOpts.PackProvider = transport.PackProviderFunc(func(_ context.Context, _ transport.PackProviderRequest) (transport.PackProviderResult, error) {
		// Emit valid pack containing ONLY b1, omitting c1 and t1!
		return transport.PackProviderResult{
			Pack:     io.NopCloser(bytes.NewReader(b1PackRes.PackBytes)),
			Asserted: true,
		}, nil
	})
	vcIn.Reset()
	vcOut.Reset()
	vcWr, _ = transport.NewProtocolWriter(&vcIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
	vcNoURI, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{Wants: []object.ID{c1}, Done: true}, v2FullCaps)
	_ = transport.WriteV2CommandRequest(ctx, vcWr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: vcNoURI}, v2FullCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &vcIn, Writer: &vcOut,
	}, incompleteProviderOpts); !errors.Is(err, transport.ErrServingFunctionFailed) {
		t.Fatalf("expected ErrServingFunctionFailed when PackProvider omits selected objects under VerifyOfferedContent, got %v", err)
	}

	var hiddenBundle bytes.Buffer
	hiddenBundle.WriteString("# v2 git bundle\n")
	fmt.Fprintf(&hiddenBundle, "%s refs/hidden/tip\n\n", hiddenCommit)
	hiddenBundle.Write(buildTestPackBytes(ctx, repo.objs, []object.ID{hiddenCommit, hiddenTree, hiddenSparseBlob}, nil))
	naBundleOpts := naPreFiltered
	naBundleOpts.Features.BundleURI = true
	naBundleOpts.VerifyOfferedContent = true
	naBundleOpts.OfferedBundles = []transport.OfferedBundle{
		{ID: "h", URI: "https://cdn.example.com/h.bundle", Asserted: true, Content: hiddenBundle.Bytes()},
	}
	var hbIn, hbOut bytes.Buffer
	hbWr, _ := transport.NewProtocolWriter(&hbIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "bu", lim)
	var buCaps transport.CapabilityList
	buCaps.Add("bundle-uri")
	_ = transport.WriteV2CommandRequest(ctx, hbWr, transport.V2CommandRequest{Command: "bundle-uri", Format: object.SHA1}, buCaps, lim)
	if _, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &hbIn, Writer: &hbOut,
	}, naBundleOpts); !errors.Is(err, transport.ErrServingFunctionFailed) {
		t.Fatalf("expected ErrServingFunctionFailed when OfferedBundle advertises hidden tip under NativeUploadAuthority, got %v", err)
	}

	// 7. NewUploadPackHandler enforces MaxNegotiationRounds across multi-command Protocol v2 streams!
	multiOpts := baseOpts
	multiOpts.Limits.Wire.MaxNegotiationRounds = 1
	handler := transport.NewUploadPackHandler(multiOpts)
	var multiIn, multiOut bytes.Buffer
	mWr, _ := transport.NewProtocolWriter(&multiIn, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "m", lim)
	_ = transport.WriteV2CommandRequest(ctx, mWr, transport.V2CommandRequest{Command: "ls-refs", Format: object.SHA1}, lsCaps, lim)
	_ = transport.WriteV2CommandRequest(ctx, mWr, transport.V2CommandRequest{Command: "ls-refs", Format: object.SHA1}, lsCaps, lim)
	hErr := handler.ServeGitService(ctx, transport.ServiceServerRequest{
		Service: transport.ServiceUploadPack,
		Kind:    transport.ConversationStream,
		Version: transport.ProtocolV2,
	}, &transport.ServiceStreams{
		Reader: &multiIn,
		Writer: &multiOut,
	})
	if !errors.Is(hErr, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol when multi-command v2 stream exceeds MaxNegotiationRounds=1, got %v", hErr)
	}

	// 8. Multi-round Protocol v2 deepening/unshallowing negotiation does NOT emit premature ready on Round 1 (`have C4`) when `unshallowParents` (`C3`) are not yet covered by `theyHave`!
	deepRepo := newServingTestRepo(object.SHA1)
	db1 := deepRepo.objs.putBlob(ctx, "d1\n")
	dt1 := deepRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "d.txt", id: db1})
	dc1 := deepRepo.objs.putCommitFull(ctx, dt1, nil, 1700301000, "dc1\n")
	db2 := deepRepo.objs.putBlob(ctx, "d2\n")
	dt2 := deepRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "d.txt", id: db2})
	dc2 := deepRepo.objs.putCommitFull(ctx, dt2, []object.ID{dc1}, 1700302000, "dc2\n")
	db3 := deepRepo.objs.putBlob(ctx, "d3\n")
	dt3 := deepRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "d.txt", id: db3})
	dc3 := deepRepo.objs.putCommitFull(ctx, dt3, []object.ID{dc2}, 1700303000, "dc3\n")
	db4 := deepRepo.objs.putBlob(ctx, "d4\n")
	dt4 := deepRepo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "d.txt", id: db4})
	dc4 := deepRepo.objs.putCommitFull(ctx, dt4, []object.ID{dc3}, 1700304000, "dc4\n")
	deepRepo.refs.putDirect("refs/heads/main", dc4)
	deepRepo.refs.putDirect("refs/heads/old", dc1)

	deepOpts := transport.DefaultUploadPackOptions()
	deepOpts.Format = object.SHA1
	deepOpts.Objects = deepRepo.objs
	deepOpts.References = deepRepo.refs

	var v2DeepCaps transport.CapabilityList
	v2DeepCaps.AddValue("fetch", "shallow")

	// Round 1: client previously shallow-cloned at dc4 (`shallow dc4`), wants dc4 with `deepen 4`, and offers `have dc4` WITHOUT `done`.
	md1Args, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants:   []object.ID{dc4},
		Shallow: []object.ID{dc4},
		Depth:   transport.DepthSpec{Deepen: 4},
		Haves:   []object.ID{dc4},
	}, v2DeepCaps)
	var md1In, md1Out bytes.Buffer
	md1Wr, _ := transport.NewProtocolWriter(&md1In, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "md1", lim)
	_ = transport.WriteV2CommandRequest(ctx, md1Wr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: md1Args}, v2DeepCaps, lim)
	md1Rec, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &md1In, Writer: &md1Out,
	}, deepOpts)
	if err != nil {
		t.Fatalf("Round 1 deepening ServeUploadPack failed: %v", err)
	}
	if md1Rec.TransferCompleted {
		t.Fatalf("Round 1 deepening fetch with only `have dc4` (no done) must NOT signal premature ready or send pack: %+v", md1Rec)
	}
	md1Rd, _ := transport.NewProtocolReader(&md1Out, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "md1-resp", lim)
	md1Resp, err := transport.ReadV2FetchResponse(ctx, md1Rd, object.SHA1, transport.V2FetchArgs{Wants: []object.ID{dc4}, Haves: []object.ID{dc4}}, nil, lim, nil)
	if err != nil {
		t.Fatalf("ReadV2FetchResponse(Round 1): %v", err)
	}
	if !md1Resp.HasAcknowledgments || md1Resp.Acknowledgments.Ready || md1Resp.HasPackfile() || !slices.Equal(md1Resp.Acknowledgments.ACKs, []object.ID{dc4}) {
		t.Fatalf("Round 1 must ACK dc4 WITHOUT ready or packfile, got %+v", md1Resp)
	}

	// Round 2: client offers `have dc4` + `have dc1` WITHOUT `done` -> now all paths from `unshallowParents` (`dc3 -> dc2 -> dc1`) reach `theyHave`, signaling `ready` and delivering ONLY `dc3` and `dc2` (neither `dc4` nor `dc1`)!
	md2Args, _ := transport.EncodeV2FetchArgs(object.SHA1, transport.V2FetchArgs{
		Wants:   []object.ID{dc4},
		Shallow: []object.ID{dc4},
		Depth:   transport.DepthSpec{Deepen: 4},
		Haves:   []object.ID{dc4, dc1},
	}, v2DeepCaps)
	var md2In, md2Out bytes.Buffer
	md2Wr, _ := transport.NewProtocolWriter(&md2In, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "md2", lim)
	_ = transport.WriteV2CommandRequest(ctx, md2Wr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: md2Args}, v2DeepCaps, lim)
	md2Rec, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStateless, Version: opt.Of(transport.ProtocolV2), Reader: &md2In, Writer: &md2Out,
	}, deepOpts)
	if err != nil || !md2Rec.TransferCompleted {
		t.Fatalf("Round 2 deepening fetch with `have dc4, dc1` must signal ready and emit pack: (%+v, %v)", md2Rec, err)
	}
	if slices.Contains(md2Rec.SelectedIDs, dc4) || slices.Contains(md2Rec.SelectedIDs, dc1) || !slices.Contains(md2Rec.SelectedIDs, dc3) || !slices.Contains(md2Rec.SelectedIDs, dc2) {
		t.Fatalf("Round 2 deepening pack must contain dc3 & dc2 and exclude dc4 & dc1, got SelectedIDs=%v", md2Rec.SelectedIDs)
	}

	// Same invariant on Protocol v0/v1 (`multi_ack_detailed`): Round 1 (`have dc4` + flush) emits `ACK dc4 common` + `NAK` WITHOUT premature `ACK dc4 ready`!
	var v0AdvCaps transport.CapabilityList
	v0AdvCaps.Add("multi_ack_detailed")
	v0AdvCaps.Add("shallow")
	v0AdvCaps.Add("side-band-64k")
	var v0In, v0Out bytes.Buffer
	v0Wr, _ := transport.NewProtocolWriter(&v0In, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "v0-deep", lim)
	if wErr := transport.WriteV0FetchRequest(ctx, v0Wr, transport.V0FetchRequest{
		Format:   object.SHA1,
		Wants:    []object.ID{dc4},
		Shallow:  []object.ID{dc4},
		Depth:    transport.DepthSpec{Deepen: 4},
		Features: transport.V0FetchFeatures{MultiAckDetailed: true, SideBand64k: true, Shallow: true},
	}, v0AdvCaps, transport.ConversationStream, transport.ProtocolV0, lim); wErr != nil {
		t.Fatalf("WriteV0FetchRequest(v0-deep): %v", wErr)
	}
	if wErr := transport.WriteHaveBatch(ctx, v0Wr, object.SHA1, transport.HaveBatch{Haves: []object.ID{dc4}, Done: false}, transport.ProtocolV0, lim); wErr != nil {
		t.Fatalf("WriteHaveBatch(round 1): %v", wErr)
	}
	if wErr := transport.WriteHaveBatch(ctx, v0Wr, object.SHA1, transport.HaveBatch{Haves: []object.ID{dc1}, Done: true}, transport.ProtocolV0, lim); wErr != nil {
		t.Fatalf("WriteHaveBatch(round 2): %v", wErr)
	}
	recV0Deep, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
		Kind: transport.ConversationStream, Version: opt.Of(transport.ProtocolV0), AdvertiseOnly: false, Reader: &v0In, Writer: &v0Out,
	}, deepOpts)
	if err != nil || recV0Deep.NegotiationRounds != 2 || !recV0Deep.TransferCompleted {
		t.Fatalf("v0 multi-round deepening expected 2 negotiation rounds, got (%+v, %v)", recV0Deep, err)
	}
	if bytes.Contains(v0Out.Bytes(), []byte("ACK "+dc4.String()+" ready")) {
		t.Fatalf("v0 Round 1 must NOT emit premature `ACK %s ready` before `unshallowParents` are covered", dc4)
	}
	if slices.Contains(recV0Deep.SelectedIDs, dc4) || slices.Contains(recV0Deep.SelectedIDs, dc1) || !slices.Contains(recV0Deep.SelectedIDs, dc3) || !slices.Contains(recV0Deep.SelectedIDs, dc2) {
		t.Fatalf("v0 deepening pack must contain dc3 & dc2 and exclude dc4 & dc1, got SelectedIDs=%v", recV0Deep.SelectedIDs)
	}
}

func TestServedViewEvaluatorAndUnknownServedRefRejection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-view-value",
		"REQ-upload-pack-policy-routes",
		"REQ-upload-pack-object-membership",
	)

	ctx := context.Background()
	mainRef := reference.MustNewName("refs/heads/main")
	if _, err := transport.NewServedView(object.SHA1, transport.ServedRef{
		Name:      mainRef,
		UnknownID: true,
	}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("NewServedView with UnknownID expected ErrInvalidServingPolicy, got %v", err)
	}

	objs := newMemObjectReader(object.SHA1)
	blobID := objs.putRaw(ctx, object.KindBlob, []byte("visible\n"))
	unreachBlobID := objs.putRaw(ctx, object.KindBlob, []byte("hidden\n"))
	blobObj, err := objs.Object(ctx, blobID)
	if err != nil {
		t.Fatalf("Object(blob): %v", err)
	}
	ent, err := object.NewEntry("visible.txt", object.ModeRegular, blobObj)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	trObj, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
	if err != nil {
		t.Fatalf("NewTree: %v", err)
	}
	rawTr, err := object.ReadAll(ctx, trObj)
	if err != nil {
		t.Fatalf("ReadAll(tree): %v", err)
	}
	treeID := objs.putRaw(ctx, object.KindTree, rawTr)
	sig := "Test User <test@example.com> 1700000000 +0000"
	cmID := objs.putRaw(ctx, object.KindCommit, []byte(fmt.Sprintf("tree %s\nauthor %s\ncommitter %s\n\ninit\n", treeID, sig, sig)))

	view, err := transport.NewServedView(object.SHA1, transport.ServedRef{Name: mainRef, ID: cmID})
	if err != nil {
		t.Fatalf("NewServedView: %v", err)
	}

	eval := transport.NewServedViewEvaluator(
		transport.ServiceUploadArchive,
		transport.ProtocolV0,
		true,
		objs,
		view,
		transport.ProofPolicyExact,
		transport.DefaultMembershipBounds(),
		nil,
		nil,
	)
	gotObj, disp, err := eval.EvaluateNonWantRoute(ctx, "archive", blobID, transport.IDPolicyWithinView)
	if err != nil || !disp.Admitted() || gotObj == nil || gotObj.ID() != blobID {
		t.Fatalf("EvaluateNonWantRoute(reachable) = (%v, %v, %v)", gotObj, disp, err)
	}
	_, dispOut, errOut := eval.EvaluateNonWantRoute(ctx, "archive", unreachBlobID, transport.IDPolicyWithinView)
	if errOut != nil || dispOut.Admitted() {
		t.Fatalf("EvaluateNonWantRoute(unreachable) expected non-admitted, got (%v, %v)", dispOut, errOut)
	}
	if eval.VisitedObjects() <= 0 || len(eval.Records()) != 2 {
		t.Fatalf("expected VisitedObjects > 0 and 2 records, got visited=%d records=%d", eval.VisitedObjects(), len(eval.Records()))
	}
}

func TestUploadPackHandlerV2InterCommandAndMidPacketCancellationAndServingTimeout(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-git-adapter-timeouts",
		"REQ-carrier-git-adapter-endings",
		"REQ-operations-nothing-outlives",
	)

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "v2\n")
	t1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "v2.txt", id: b1})
	c1 := repo.objs.putCommitFull(ctx, t1, nil, 1700000200, "v2\n")
	repo.refs.putDirect("refs/heads/main", c1)

	opts := transport.DefaultUploadPackOptions()
	opts.Format = object.SHA1
	opts.Objects = repo.objs
	opts.References = repo.refs
	opts.Limits.Wire.IdleTimeout = 5 * time.Minute
	handler := transport.NewUploadPackHandler(opts)
	lim := transport.DefaultWireLimits()

	// 1. Cancellation between Protocol v2 commands wakes immediately despite 5m IdleTimeout.
	interClient, interSrv := net.Pipe()
	defer func() { _ = interClient.Close(); _ = interSrv.Close() }()
	interCtx, cancelInter := context.WithCancel(ctx)
	interDone := make(chan error, 1)
	go func() {
		interDone <- handler.ServeGitService(interCtx, transport.ServiceServerRequest{
			Service: transport.ServiceUploadPack,
			Kind:    transport.ConversationStream,
			Version: transport.ProtocolV2,
		}, &transport.ServiceStreams{
			Reader: interSrv,
			Writer: interSrv,
		})
	}()
	cRd, _ := transport.NewProtocolReader(interClient, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	adv, err := transport.ReadV2Advertisement(ctx, cRd, transport.ServiceUploadPack, object.FormatUnset, lim)
	if err != nil {
		t.Fatalf("ReadV2Advertisement: %v", err)
	}
	cWr, _ := transport.NewProtocolWriter(interClient, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "cmd", lim)
	if err := transport.WriteV2CommandRequest(ctx, cWr, transport.V2CommandRequest{Command: "ls-refs", Format: object.SHA1}, adv.Capabilities, lim); err != nil {
		t.Fatalf("WriteV2CommandRequest: %v", err)
	}
	cRd.ResetPhase("ls-refs")
	if _, err := transport.ReadV2LsRefsReply(ctx, cRd, object.SHA1, true, lim); err != nil {
		t.Fatalf("ReadV2LsRefsReply: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	startCancel := time.Now()
	cancelInter()
	if err := <-interDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("inter-command v2 cancel err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(startCancel); elapsed > 2*time.Second {
		t.Fatalf("inter-command v2 cancel blocked for %v", elapsed)
	}

	// 2. Mid-packet cancellation inside a second v2 command (through oneBytePrefixReader + countingReader) wakes immediately!
	midClient, midSrv := net.Pipe()
	defer func() { _ = midClient.Close(); _ = midSrv.Close() }()
	midCtx, cancelMid := context.WithCancel(ctx)
	midDone := make(chan error, 1)
	go func() {
		midDone <- handler.ServeGitService(midCtx, transport.ServiceServerRequest{
			Service: transport.ServiceUploadPack,
			Kind:    transport.ConversationStream,
			Version: transport.ProtocolV2,
		}, &transport.ServiceStreams{
			Reader: midSrv,
			Writer: midSrv,
		})
	}()
	midRd, _ := transport.NewProtocolReader(midClient, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "adv", lim)
	if _, err := transport.ReadV2Advertisement(ctx, midRd, transport.ServiceUploadPack, object.FormatUnset, lim); err != nil {
		t.Fatalf("ReadV2Advertisement(mid): %v", err)
	}
	// Write only 2 bytes of a 4-byte pkt-line header so NewProtocolReader blocks mid-header after consuming oneBytePrefixReader's first byte!
	if _, err := midClient.Write([]byte("00")); err != nil {
		t.Fatalf("write partial header: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	startMid := time.Now()
	cancelMid()
	if err := <-midDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-packet v2 cancel err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(startMid); elapsed > 2*time.Second {
		t.Fatalf("mid-packet v2 cancel blocked for %v", elapsed)
	}

	// 3. Negative Wire.IdleTimeout must fail preflight even when ServingTimeout > 0,
	// and explicit Wire.IdleTimeout == 0 ("permit no waiting") must NOT be widened by ServingTimeout > 0!
	negOpts := opts
	negOpts.Limits.Wire.IdleTimeout = -1 * time.Second
	negHandler := transport.NewUploadPackHandler(negOpts)
	if err := negHandler.ServeGitService(ctx, transport.ServiceServerRequest{
		Service:        transport.ServiceUploadPack,
		Kind:           transport.ConversationStream,
		Version:        transport.ProtocolV2,
		ServingTimeout: 5 * time.Second,
	}, &transport.ServiceStreams{Reader: bytes.NewReader(nil), Writer: io.Discard}); !errors.Is(err, transport.ErrInvalidServingPolicy) {
		t.Fatalf("negative IdleTimeout with ServingTimeout err = %v, want ErrInvalidServingPolicy", err)
	}

	zeroOpts := opts
	zeroOpts.Limits.Wire.IdleTimeout = 0
	zeroHandler := transport.NewUploadPackHandler(zeroOpts)
	zClient, zSrv := net.Pipe()
	defer func() { _ = zClient.Close(); _ = zSrv.Close() }()
	startZero := time.Now()
	zErr := zeroHandler.ServeGitService(ctx, transport.ServiceServerRequest{
		Service:        transport.ServiceUploadPack,
		Kind:           transport.ConversationStream,
		Version:        transport.ProtocolV2,
		ServingTimeout: 5 * time.Second,
	}, &transport.ServiceStreams{Reader: zSrv, Writer: io.Discard})
	if !errors.Is(zErr, transport.ErrProtocol) {
		t.Fatalf("explicit 0 IdleTimeout with 5s ServingTimeout err = %v, want ErrProtocol", zErr)
	}
	if elapsed := time.Since(startZero); elapsed > 2*time.Second {
		t.Fatalf("explicit 0 IdleTimeout was widened to %v", elapsed)
	}
}

type testPackPlanner struct {
	handle    bool
	packBytes []byte
	objCount  int
	planCalls int
	packCalls int
	lastPlan  transport.PackPlanRequest
}

func (p *testPackPlanner) ProvidePlannedPack(_ context.Context, req transport.PackPlanRequest) (transport.PackProviderResult, bool, error) {
	p.planCalls++
	p.lastPlan = req
	if !p.handle {
		return transport.PackProviderResult{}, false, nil
	}
	return transport.PackProviderResult{
		Pack:        io.NopCloser(bytes.NewReader(p.packBytes)),
		ObjectCount: p.objCount,
		Asserted:    true,
	}, true, nil
}

func (p *testPackPlanner) ProvidePack(ctx context.Context, req transport.PackProviderRequest) (transport.PackProviderResult, error) {
	p.packCalls++
	return transport.DefaultPackProvider().ProvidePack(ctx, req)
}

type pipeHookProcess struct {
	stdin    bytes.Buffer
	stdoutR  *io.PipeReader
	stderr   []byte
	exitCode int
	waitDone <-chan struct{}
}

func (p *pipeHookProcess) Stdin() io.WriteCloser { return nopWriteCloser{&p.stdin} }
func (p *pipeHookProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *pipeHookProcess) Stderr() []byte        { return p.stderr }
func (p *pipeHookProcess) Wait() (int, error) {
	<-p.waitDone
	return p.exitCode, nil
}
func (p *pipeHookProcess) Close() error { return p.stdoutR.Close() }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestUploadPackForgeMetadataWriteOptionsBitmapPlanAndHookStreaming(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := newServingTestRepo(object.SHA1)
	blob1 := repo.objs.putBlob(ctx, "island alpha payload\n")
	blob2 := repo.objs.putBlob(ctx, "island beta payload\n")
	tree1 := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: blob1})
	c1 := repo.objs.putCommitFull(ctx, tree1, nil, 1700001000, "c1\n")
	tree2 := repo.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: blob1},
		treeEntrySpec{mode: object.ModeRegular, name: "b.txt", id: blob2},
	)
	c2 := repo.objs.putCommitFull(ctx, tree2, []object.ID{c1}, 1700002000, "c2\n")
	repo.refs.putDirect("refs/heads/main", c2)
	repo.refs.putDirect("refs/heads/release", c1)

	lim := transport.DefaultWireLimits()
	var v2Caps transport.CapabilityList
	v2Caps.AddValue("fetch", "shallow filter sideband-all")

	runFetch := func(opts transport.UploadPackOptions, args transport.V2FetchArgs) (transport.UploadPackRecord, transport.V2FetchResponse, error) {
		var inBuf, outBuf bytes.Buffer
		wr, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		rawArgs, err := transport.EncodeV2FetchArgs(object.SHA1, args, v2Caps)
		if err != nil {
			t.Fatalf("EncodeV2FetchArgs: %v", err)
		}
		if err := transport.WriteV2CommandRequest(ctx, wr, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: rawArgs}, v2Caps, lim); err != nil {
			t.Fatalf("WriteV2CommandRequest: %v", err)
		}
		rec, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind:              transport.ConversationStateless,
			Version:           opt.Of(transport.ProtocolV2),
			AuthenticatedUser: "alice",
			PeerAddress:       "203.0.113.7:54321",
			RepositoryPath:    "/org/repo.git",
			Reader:            &inBuf,
			Writer:            &outBuf,
		}, opts)
		if err != nil {
			return rec, transport.V2FetchResponse{}, err
		}
		rd, _ := transport.NewProtocolReader(&outBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "f", lim)
		resp, rErr := transport.ReadV2FetchResponse(ctx, rd, object.SHA1, args, opts.Events, lim, nil)
		return rec, resp, rErr
	}

	// 1. AuthenticatedUser/PeerAddress/RepositoryPath propagation + DefaultPackProvider preserving caller WriteOptions when Version==0 + auto-populated IslandRefs + blob:none ReportOmitted==false!
	var sawApproval transport.UploadApprovalRequest
	var classifiedRefs []string
	var accelCalled bool
	var sawReportOmitted bool

	opts := transport.DefaultUploadPackOptions()
	opts.Format = object.SHA1
	opts.Objects = repo.objs
	opts.References = repo.refs
	// Deliberately leave WriteOptions.Version == 0 with a custom IslandClassifier!
	opts.WriteOptions = pack.WriteOptions{
		CompressionLevel: 1,
		IslandClassifier: pack.IslandClassifierFunc(func(_ context.Context, refName string) ([]string, error) {
			classifiedRefs = append(classifiedRefs, refName)
			return []string{"core"}, nil
		}),
	}
	opts.Approver = transport.RequestApproverFunc(func(_ context.Context, req transport.UploadApprovalRequest) (transport.UploadApprovalDecision, error) {
		sawApproval = req
		return transport.UploadApprovalDecision{Approved: true}, nil
	})
	opts.ReachabilityAccelerator = revision.ObjectReachabilityAcceleratorFunc(func(_ context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
		accelCalled = true
		sawReportOmitted = req.Options.ReportOmitted
		return revision.ObjectAccelerationPlan{}, false, nil
	})

	rec, resp, err := runFetch(opts, transport.V2FetchArgs{
		Wants:      []object.ID{c2},
		FilterSpec: "blob:none",
		Done:       true,
	})
	if err != nil {
		t.Fatalf("ServeUploadPack(blob:none + islands): %v", err)
	}
	packOut, _ := io.ReadAll(resp.Pack)
	if len(packOut) < 12 {
		t.Fatalf("expected non-empty pack output, got %d bytes", len(packOut))
	}
	if sawApproval.AuthenticatedUser != "alice" || sawApproval.PeerAddress != "203.0.113.7:54321" || sawApproval.RepositoryPath != "/org/repo.git" {
		t.Fatalf("UploadApprovalRequest metadata = (%q, %q, %q)", sawApproval.AuthenticatedUser, sawApproval.PeerAddress, sawApproval.RepositoryPath)
	}
	if rec.AuthenticatedUser != "alice" || rec.PeerAddress != "203.0.113.7:54321" || rec.RepositoryPath != "/org/repo.git" {
		t.Fatalf("UploadPackRecord metadata = (%q, %q, %q)", rec.AuthenticatedUser, rec.PeerAddress, rec.RepositoryPath)
	}
	if !slices.Contains(classifiedRefs, "refs/heads/main") || !slices.Contains(classifiedRefs, "refs/heads/release") {
		t.Fatalf("expected WriteOptions.IslandClassifier to be preserved when Version==0 and auto-fed IslandRefs, got %v", classifiedRefs)
	}
	if !accelCalled || sawReportOmitted {
		t.Fatalf("expected ReachabilityAccelerator called with ReportOmitted=false on non-promisor blob:none fetch, got called=%v reportOmitted=%v", accelCalled, sawReportOmitted)
	}

	// 2. PackPlanProvider verbatim pack-reuse seam bypasses selectFetchObjects & collectReceiverHasClosure when handled==true, and falls back when handled==false!
	plannedBytes := buildTestPackBytes(ctx, repo.objs, []object.ID{c2, tree2, blob2}, []object.ID{c1})
	planner := &testPackPlanner{handle: true, packBytes: plannedBytes, objCount: 3}
	planEvents := &eventCollector{}
	planOpts := transport.DefaultUploadPackOptions()
	planOpts.Format = object.SHA1
	planOpts.Objects = repo.objs
	planOpts.References = repo.refs
	planOpts.PackProvider = planner
	planOpts.ForwardProgressBand2 = true
	planOpts.Events = planEvents

	planRec, planResp, err := runFetch(planOpts, transport.V2FetchArgs{
		Wants:       []object.ID{c2},
		Haves:       []object.ID{c1},
		ThinPack:    true,
		SidebandAll: true,
		Done:        true,
	})
	if err != nil {
		t.Fatalf("ServeUploadPack(PackPlanProvider handled=true): %v", err)
	}
	gotPlanned, _ := io.ReadAll(planResp.Pack)
	if !bytes.Equal(gotPlanned, plannedBytes) {
		t.Fatalf("planned pack bytes mismatch: got %d, want %d", len(gotPlanned), len(plannedBytes))
	}
	if planner.planCalls != 1 || planner.packCalls != 0 || len(planRec.SelectedIDs) != 0 {
		t.Fatalf("expected PackPlanProvider to bypass selectFetchObjects and ProvidePack: planCalls=%d packCalls=%d selected=%d", planner.planCalls, planner.packCalls, len(planRec.SelectedIDs))
	}
	if planner.lastPlan.AuthenticatedUser != "alice" || planner.lastPlan.RepositoryPath != "/org/repo.git" {
		t.Fatalf("PackPlanRequest metadata = (%q, %q)", planner.lastPlan.AuthenticatedUser, planner.lastPlan.RepositoryPath)
	}

	planner.handle = false
	fbRec, fbResp, err := runFetch(planOpts, transport.V2FetchArgs{
		Wants: []object.ID{c2},
		Done:  true,
	})
	if err != nil {
		t.Fatalf("ServeUploadPack(PackPlanProvider fallback): %v", err)
	}
	_, _ = io.ReadAll(fbResp.Pack)
	if planner.planCalls != 2 || planner.packCalls != 1 || len(fbRec.SelectedIDs) == 0 {
		t.Fatalf("expected PackPlanProvider handled=false to fall back to ProvidePack: planCalls=%d packCalls=%d selected=%d", planner.planCalls, planner.packCalls, len(fbRec.SelectedIDs))
	}

	// 3. Streaming NewPackObjectsHookProvider streams stdout chunks and surfaces non-zero exit on Close/EOF!
	fullPack := buildTestPackBytes(ctx, repo.objs, []object.ID{c1, tree1, blob1}, nil)
	hookOpts := transport.DefaultPackObjectsHookOptions()
	hookOpts.Program = "/usr/libexec/git-core/pack-hook"
	hookOpts.Authorizer = transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) {
		return true, nil
	})
	var hookWG sync.WaitGroup
	defer hookWG.Wait()
	prOK, pwOK := io.Pipe()
	doneOK := make(chan struct{})
	hookWG.Add(1)
	go func() {
		defer hookWG.Done()
		defer close(doneOK)
		mid := len(fullPack) / 2
		_, _ = pwOK.Write(fullPack[:mid])
		_, _ = pwOK.Write(fullPack[mid:])
		_ = pwOK.Close()
	}()
	hookOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return &pipeHookProcess{stdoutR: prOK, exitCode: 0, waitDone: doneOK}, nil
	})
	streamHookOpts := transport.DefaultUploadPackOptions()
	streamHookOpts.Format = object.SHA1
	streamHookOpts.Objects = repo.objs
	streamHookOpts.References = repo.refs
	streamHookOpts.PackProvider = transport.NewPackObjectsHookProvider(hookOpts)
	_, hookResp, err := runFetch(streamHookOpts, transport.V2FetchArgs{Wants: []object.ID{c1}, Done: true})
	if err != nil {
		t.Fatalf("ServeUploadPack(streaming hook ok): %v", err)
	}
	gotHookBytes, rErr := io.ReadAll(hookResp.Pack)
	if rErr != nil || !bytes.Equal(gotHookBytes, fullPack) {
		t.Fatalf("streaming hook pack = (%d bytes, %v), want %d bytes", len(gotHookBytes), rErr, len(fullPack))
	}

	// Non-zero hook exit code surfaces ServingFunctionFailedError!
	prFail, pwFail := io.Pipe()
	doneFail := make(chan struct{})
	hookWG.Add(1)
	go func() {
		defer hookWG.Done()
		defer close(doneFail)
		_ = pwFail.Close()
	}()
	failHookOpts := hookOpts
	failHookOpts.Streamer = transport.ProcessStreamerFunc(func(_ context.Context, _ transport.ProcessRequest) (transport.RunningProcess, error) {
		return &pipeHookProcess{stdoutR: prFail, stderr: []byte("hook exploded\n"), exitCode: 2, waitDone: doneFail}, nil
	})
	streamHookOpts.PackProvider = transport.NewPackObjectsHookProvider(failHookOpts)
	if _, _, err := runFetch(streamHookOpts, transport.V2FetchArgs{Wants: []object.ID{c1}, Done: true}); !errors.Is(err, transport.ErrServingFunctionFailed) {
		t.Fatalf("non-zero hook exit err = %v, want ErrServingFunctionFailed", err)
	}
}

func TestUploadPackHaveOrderIndependenceAndAncestorReadiness(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-common",
		"REQ-upload-pack-ready",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	// Build DAG:
	//   A (1000) <- C (1200) <- H (1400)
	//            <- B (1300) <- W (1500)
	// Also keep an unrelated branch U (1100) so Round 1 with {H, C, H} is NOT yet ready
	// when wanting {W, U}, proving both H and its direct parent C are ACKed in first-seen
	// order without arrival-order suppression while exact duplicate H is deduplicated.
	repo := newServingTestRepo(object.SHA1)
	tr := repo.objs.putTreeEntries(ctx)
	cA := repo.objs.putCommitFull(ctx, tr, nil, 1700801000, "A")
	cC := repo.objs.putCommitFull(ctx, tr, []object.ID{cA}, 1700801200, "C")
	cH := repo.objs.putCommitFull(ctx, tr, []object.ID{cC}, 1700801400, "H")
	cB := repo.objs.putCommitFull(ctx, tr, []object.ID{cA}, 1700801300, "B")
	cW := repo.objs.putCommitFull(ctx, tr, []object.ID{cB}, 1700801500, "W")
	cU := repo.objs.putCommitFull(ctx, tr, nil, 1700801100, "U")
	repo.refs.putDirect("refs/heads/main", cW)
	repo.refs.putDirect("refs/heads/client", cH)
	repo.refs.putDirect("refs/heads/other", cU)

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = repo.objs
	upOpts.References = repo.refs

	var v2Caps transport.CapabilityList
	v2Caps.Add("fetch")

	runV2 := func(args transport.V2FetchArgs) (transport.UploadPackRecord, transport.V2FetchResponse) {
		t.Helper()
		rawArgs, err := transport.EncodeV2FetchArgs(object.SHA1, args, v2Caps)
		if err != nil {
			t.Fatalf("EncodeV2FetchArgs: %v", err)
		}
		var inBuf, outBuf bytes.Buffer
		pw, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "in", lim)
		if err := transport.WriteV2CommandRequest(ctx, pw, transport.V2CommandRequest{Command: "fetch", Format: object.SHA1, Args: rawArgs}, v2Caps, lim); err != nil {
			t.Fatalf("WriteV2CommandRequest: %v", err)
		}
		rec, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind:    transport.ConversationStateless,
			Version: opt.Of(transport.ProtocolV2),
			Reader:  &inBuf,
			Writer:  &outBuf,
		}, upOpts)
		if err != nil {
			t.Fatalf("ServeUploadPack: %v", err)
		}
		pr, _ := transport.NewProtocolReader(&outBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV2), "out", lim)
		resp, err := transport.ReadV2FetchResponse(ctx, pr, object.SHA1, args, nil, lim, nil)
		if err != nil {
			t.Fatalf("ReadV2FetchResponse: %v", err)
		}
		return rec, resp
	}

	// 1. Child-then-parent have order {H, C, H}: both H and C are ACKed in first-seen order
	//    without parent suppression, and duplicate H is deduplicated!
	rec1, resp1 := runV2(transport.V2FetchArgs{
		Wants: []object.ID{cW, cU},
		Haves: []object.ID{cH, cC, cH},
	})
	if rec1.TransferCompleted || !resp1.HasAcknowledgments || resp1.Acknowledgments.Ready {
		t.Fatalf("expected non-ready acknowledgment round, got rec=%+v resp=%+v", rec1, resp1)
	}
	wantACKs := []object.ID{cH, cC}
	if !slices.Equal(resp1.Acknowledgments.ACKs, wantACKs) {
		t.Fatalf("ACKs = %v, want %v (child-then-parent without suppression, duplicate deduped)", resp1.Acknowledgments.ACKs, wantACKs)
	}

	// 2. Multi-hop ancestor readiness: want W (W -> B -> A) with have {H, C} where A is a
	//    direct parent of C (and grandparent of H) with ts(A) < oldestHave(C)=1200 -> ready!
	rec2, resp2 := runV2(transport.V2FetchArgs{
		Wants: []object.ID{cW},
		Haves: []object.ID{cH, cC},
	})
	if !rec2.TransferCompleted || !resp2.HasAcknowledgments || !resp2.Acknowledgments.Ready || !resp2.HasPackfile() {
		t.Fatalf("expected ready + packfile when W reaches common ancestor A, got rec=%+v resp=%+v", rec2, resp2)
	}
	_, _ = io.ReadAll(resp2.Pack)
	if !slices.Contains(rec2.SelectedIDs, cW) || !slices.Contains(rec2.SelectedIDs, cB) || slices.Contains(rec2.SelectedIDs, cA) {
		t.Fatalf("expected pack to contain W and B and exclude common A, got %v", rec2.SelectedIDs)
	}

	// 3. V0/V1 continuous stream (`multi_ack` and `multi_ack_detailed`): duplicate `have` lines
	//    within one batch and across batches are deduplicated without emitting duplicate ACKs,
	//    while child-then-parent order `{H, C}` acknowledges BOTH without suppression.
	for _, tc := range []struct {
		name     string
		features transport.V0FetchFeatures
		ackMode  transport.AckMode
		wantTag  string
	}{
		{
			name:     "multi_ack",
			features: transport.V0FetchFeatures{MultiAck: true, SideBand64k: true},
			ackMode:  transport.AckModeMulti,
			wantTag:  "continue",
		},
		{
			name:     "multi_ack_detailed",
			features: transport.V0FetchFeatures{MultiAckDetailed: true, SideBand64k: true},
			ackMode:  transport.AckModeDetailed,
			wantTag:  "common",
		},
	} {
		var v0Caps transport.CapabilityList
		v0Caps.Add("multi_ack")
		v0Caps.Add("multi_ack_detailed")
		v0Caps.Add("side-band-64k")

		var inBuf, outBuf bytes.Buffer
		pw, _ := transport.NewProtocolWriter(&inBuf, transport.ServiceUploadPack, opt.Of(transport.ProtocolV0), "v0-dedup", lim)
		if err := transport.WriteV0FetchRequest(ctx, pw, transport.V0FetchRequest{
			Format:   object.SHA1,
			Wants:    []object.ID{cW, cU},
			Features: tc.features,
		}, v0Caps, transport.ConversationStream, transport.ProtocolV0, lim); err != nil {
			t.Fatalf("[%s] WriteV0FetchRequest: %v", tc.name, err)
		}
		// Batch 1: {H, C, H} -> only H and C ACKed once each.
		if err := transport.WriteHaveBatch(ctx, pw, object.SHA1, transport.HaveBatch{Haves: []object.ID{cH, cC, cH}, Done: false}, transport.ProtocolV0, lim); err != nil {
			t.Fatalf("[%s] WriteHaveBatch(1): %v", tc.name, err)
		}
		// Batch 2: repeat {H} + Done -> H must NOT be ACKed again before final ACK!
		if err := transport.WriteHaveBatch(ctx, pw, object.SHA1, transport.HaveBatch{Haves: []object.ID{cH}, Done: true}, transport.ProtocolV0, lim); err != nil {
			t.Fatalf("[%s] WriteHaveBatch(2): %v", tc.name, err)
		}
		v0Rec, err := transport.ServeUploadPack(ctx, transport.ServerExchange{
			Kind:    transport.ConversationStream,
			Version: opt.Of(transport.ProtocolV0),
			Reader:  &inBuf,
			Writer:  &outBuf,
		}, upOpts)
		if err != nil || !v0Rec.TransferCompleted {
			t.Fatalf("[%s] ServeUploadPack: (%+v, %v)", tc.name, v0Rec, err)
		}
		wantHLine := []byte("ACK " + cH.String() + " " + tc.wantTag + "\n")
		wantCLine := []byte("ACK " + cC.String() + " " + tc.wantTag + "\n")
		if gotH := bytes.Count(outBuf.Bytes(), wantHLine); gotH != 1 {
			t.Fatalf("[%s] expected exactly 1 %q line, got %d", tc.name, wantHLine, gotH)
		}
		if gotC := bytes.Count(outBuf.Bytes(), wantCLine); gotC != 1 {
			t.Fatalf("[%s] expected exactly 1 %q line, got %d", tc.name, wantCLine, gotC)
		}
		if !slices.Equal(v0Rec.CommonIDs, []object.ID{cH, cC}) {
			t.Fatalf("[%s] CommonIDs = %v, want [%s %s]", tc.name, v0Rec.CommonIDs, cH, cC)
		}
	}
}
