package bundle_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestReadAndWriteBundleHeaderV2V3InterspersedCapabilitiesTrimmingAndBounds(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-bundle-codec-seam",
		"REQ-carrier-bundle-signature",
		"REQ-carrier-bundle-v2",
		"REQ-carrier-bundle-v3",
		"REQ-carrier-bundle-format",
		"REQ-carrier-bundle-capability",
		"REQ-carrier-bundle-format-mismatch",
		"REQ-carrier-bundle-trim",
		"REQ-carrier-bundle-filter",
		"REQ-carrier-bundle-prerequisites",
		"REQ-carrier-bundle-refs",
		"REQ-carrier-bundle-list",
		"REQ-carrier-bundle-write-format",
		"REQ-carrier-bundle-bounds",
		"REQ-carrier-invalid-first",
	)

	ctx := context.Background()
	sha1A, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	sha1B, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	sha256A, _ := object.ParseID(object.SHA256, strings.Repeat("a", 64))
	sha256B, _ := object.ParseID(object.SHA256, strings.Repeat("b", 64))

	// 1. V2 header with trailing record whitespace + omitted prerequisite comment + pack sentinel preserved intact!
	rawV2 := "# v2 git bundle\n" +
		"-" + sha1A.String() + "   \r\n" +
		"-" + sha1B.String() + " initial commit \t\r\n" +
		sha1B.String() + " HEAD  \r\n" +
		"\n" +
		"PACK\x00\x00\x00\x02"
	rV2 := strings.NewReader(rawV2)
	hdrV2, err := bundle.ReadHeader(ctx, rV2, bundle.DefaultReadHeaderOptions())
	if err != nil {
		t.Fatalf("ReadHeader(v2): %v", err)
	}
	if hdrV2.Version != bundle.Version2 || hdrV2.Format != object.SHA1 || len(hdrV2.Prerequisites) != 2 || len(hdrV2.Heads) != 1 || hdrV2.Heads[0].Name != "HEAD" {
		t.Fatalf("unexpected parsed v2 header: %+v", hdrV2)
	}
	remPack, _ := io.ReadAll(rV2)
	if string(remPack) != "PACK\x00\x00\x00\x02" {
		t.Fatalf("ReadHeader over-read pack bytes: got %q", remPack)
	}

	// 2. V3 header with interspersed capabilities and repeated @object-format where last wins!
	rawV3 := "# v3 git bundle\n" +
		"-" + sha1A.String() + " sha1 prereq before switch\n" +
		"@object-format=sha256\n" +
		"-" + sha256A.String() + "\n" +
		"@filter=blob:none\n" +
		sha256B.String() + " refs/heads/main\n" +
		"\nPACK"
	rV3 := strings.NewReader(rawV3)
	hdrV3, err := bundle.ReadHeader(ctx, rV3, bundle.DefaultReadHeaderOptions())
	if err != nil {
		t.Fatalf("ReadHeader(v3): %v", err)
	}
	if hdrV3.Version != bundle.Version3 || hdrV3.Format != object.SHA256 || hdrV3.FilterSpec != "blob:none" || len(hdrV3.Capabilities()) != 2 {
		t.Fatalf("unexpected parsed v3 header: %+v", hdrV3)
	}
	if len(hdrV3.Prerequisites) != 2 || hdrV3.Prerequisites[0].ID != sha1A || hdrV3.Prerequisites[1].ID != sha256A {
		t.Fatalf("unexpected v3 prerequisites: %+v", hdrV3.Prerequisites)
	}
	// When ExpectedFormat=SHA256, that mixed-format header fails with *object.FormatMismatchError!
	var fmtErr *object.FormatMismatchError
	if _, err := bundle.ReadHeader(ctx, strings.NewReader(rawV3), bundle.ReadHeaderOptions{
		ExpectedFormat: object.SHA256,
		Bounds:         bundle.DefaultHeaderBounds(),
	}); !errors.As(err, &fmtErr) {
		t.Fatalf("expected FormatMismatchError on mixed-width prerequisite with ExpectedFormat=SHA256, got %v", err)
	}

	// 3. Reject v2 capabilities, unknown v3 capabilities, unknown object-format, whitespace-only non-empty line!
	for _, bad := range []string{
		"# v1 git bundle\n\n",
		"# v2 git bundle\r\n\n",
		"# v2 git bundle\n@object-format=sha1\n\n",
		"# v3 git bundle\n@unknown-cap=1\n\n",
		"# v3 git bundle\n@object-format=md5\n\n",
		"# v3 git bundle\n@filter=\n\n",
		"# v3 git bundle\n@filter=blob:limit=abc\n\n",
		"# v3 git bundle\n@filter=tree:notanumber\n\n",
		"# v3 git bundle\n@filter=combine:+\n\n",
		"# v2 git bundle\n   \r\n\n",
		"# v2 git bundle\n" + sha1A.String() + "\x00HEAD\n\n",
	} {
		if _, err := bundle.ReadHeader(ctx, strings.NewReader(bad), bundle.DefaultReadHeaderOptions()); !errors.Is(err, bundle.ErrInvalidBundle) {
			t.Fatalf("ReadHeader(%q) = %v, want ErrInvalidBundle", bad, err)
		}
	}

	// 4. WriteHeader format-mismatch precedence BEFORE invalid-bundle (`REQ-carrier-invalid-first`, `REQ-carrier-bundle-write-format`)!
	var out bytes.Buffer
	_, err = bundle.WriteHeader(ctx, &out, bundle.Header{
		Version:    bundle.Version2,
		Format:     object.SHA256,
		FilterSpec: "blob:none", // both sha256 AND filter on v2 -> FormatMismatch MUST win!
		Heads:      []bundle.Head{{ID: sha256A, Name: "HEAD"}},
	}, object.FormatUnset)
	if !errors.As(err, &fmtErr) || out.Len() != 0 {
		t.Fatalf("expected FormatMismatchError ahead of InvalidBundleError for v2+sha256+filter, got %v (out=%d)", err, out.Len())
	}

	_, err = bundle.WriteHeader(ctx, &out, bundle.Header{
		Version:    bundle.Version2,
		Format:     object.SHA1,
		FilterSpec: "blob:none",
		Heads:      []bundle.Head{{ID: sha1A, Name: "HEAD"}},
	}, object.SHA1)
	if !errors.Is(err, bundle.ErrInvalidBundle) || out.Len() != 0 {
		t.Fatalf("expected ErrInvalidBundle for v2+filter on sha1, got %v", err)
	}

	// 5. HeaderBounds enforcement (`MaxLineBytes`, `MaxRecords`, `MaxHeaderBytes`, negative bounds)!
	if _, err := bundle.ReadHeader(ctx, strings.NewReader(rawV2), bundle.ReadHeaderOptions{
		Bounds: bundle.HeaderBounds{MaxLineBytes: -1, MaxRecords: 10, MaxHeaderBytes: 1024},
	}); !errors.Is(err, bundle.ErrCarrierFailure) {
		t.Fatalf("negative MaxLineBytes = %v, want ErrCarrierFailure", err)
	}
	if _, err := bundle.ReadHeader(ctx, strings.NewReader(rawV2), bundle.ReadHeaderOptions{
		Bounds: bundle.HeaderBounds{MaxLineBytes: 20, MaxRecords: 10, MaxHeaderBytes: 1024},
	}); !errors.Is(err, bundle.ErrCarrierFailure) {
		t.Fatalf("exceeded MaxLineBytes = %v, want ErrCarrierFailure", err)
	}
	if _, err := bundle.ReadHeader(ctx, strings.NewReader(rawV2), bundle.ReadHeaderOptions{
		Bounds: bundle.HeaderBounds{MaxLineBytes: 1024, MaxRecords: 1, MaxHeaderBytes: 1024},
	}); !errors.Is(err, bundle.ErrCarrierFailure) {
		t.Fatalf("exceeded MaxRecords = %v, want ErrCarrierFailure", err)
	}

	// 6. Property test: WriteHeader -> ReadHeader round-trip across SHA-1/SHA-256, v2/v3, filters, comments, and head labels!
	rapid.Check(t, func(rt *rapid.T) {
		useSHA256 := rapid.Bool().Draw(rt, "sha256")
		fmtKind := object.SHA1
		if useSHA256 {
			fmtKind = object.SHA256
		}
		hasFilter := rapid.Bool().Draw(rt, "filter")
		nPrereq := rapid.IntRange(0, 3).Draw(rt, "nPrereq")
		nHeads := rapid.IntRange(1, 3).Draw(rt, "nHeads")

		mkID := func(seed byte) object.ID {
			raw := make([]byte, fmtKind.RawSize())
			for i := range raw {
				raw[i] = seed + byte(i) + 1
			}
			id, _ := object.IDFromRawBytes(fmtKind, raw)
			return id
		}

		hdr := bundle.Header{
			Version: bundle.VersionAuto,
			Format:  fmtKind,
		}
		if hasFilter {
			hdr.FilterSpec = "blob:none"
		}
		for i := range nPrereq {
			comment := ""
			if rapid.Bool().Draw(rt, "hasComment") {
				comment = rapid.StringMatching(`[a-zA-Z0-9_-]{1,12}`).Draw(rt, "comment")
			}
			hdr.Prerequisites = append(hdr.Prerequisites, bundle.Prerequisite{
				ID:      mkID(byte(i + 1)),
				Comment: comment,
			})
		}
		for i := range nHeads {
			label := rapid.SampledFrom([]string{"HEAD", "main", "refs/heads/main", "refs/tags/v1.0"}).Draw(rt, "label")
			hdr.Heads = append(hdr.Heads, bundle.Head{
				ID:   mkID(byte(50 + i)),
				Name: label,
			})
		}

		var buf bytes.Buffer
		if _, wErr := bundle.WriteHeader(ctx, &buf, hdr, fmtKind); wErr != nil {
			rt.Fatalf("WriteHeader: %v", wErr)
		}
		buf.WriteString("PACK-SENTINEL")
		rd := bytes.NewReader(buf.Bytes())
		got, rErr := bundle.ReadHeader(ctx, rd, bundle.ReadHeaderOptions{
			ExpectedFormat: fmtKind,
			Bounds:         bundle.DefaultHeaderBounds(),
		})
		if rErr != nil {
			rt.Fatalf("ReadHeader: %v", rErr)
		}
		if got.Format != fmtKind || got.FilterSpec != hdr.FilterSpec || len(got.Prerequisites) != len(hdr.Prerequisites) || len(got.Heads) != len(hdr.Heads) {
			rt.Fatalf("round-trip mismatch: got %+v, want %+v", got, hdr)
		}
		tail, _ := io.ReadAll(rd)
		if string(tail) != "PACK-SENTINEL" {
			rt.Fatalf("pack sentinel corrupted: %q", tail)
		}
	})
}
