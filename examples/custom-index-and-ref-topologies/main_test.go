package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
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
		"DIRC v4 round-trip",
		"optional=true plain_ignored=true ticket=CHG-4821",
		"Rejected refs/heads/main: true",
		"Rejected unverified prod promotion: true",
		"Rejected op-0001 delete / prod delete: true / true",
		"Resolved CURRENT_DEPLOYMENT -> refs/environments/prod",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("output missing %q:\n%s", want, rendered)
		}
	}

	// Verify reserved extension signature rejection and RetainUnknownOptional behavior.
	idx := index.New(object.SHA256)
	if err := idx.SetExtension([4]byte{'T', 'R', 'E', 'E'}, []byte("bad")); err == nil {
		t.Fatal("expected reserved TREE signature to be rejected by SetExtension")
	}
	payload := []byte(`{"schema_version":1,"environment":"staging","ticket_id":"CHG-99","owners":{"a":"b"}}`)
	if err := idx.SetExtension(sigDeployMeta, payload); err != nil {
		t.Fatalf("SetExtension(DPLY): %v", err)
	}
	encOpts := dirc.DefaultEncodeOptions()
	encOpts.Version = 3
	wire, err := dirc.Encode(idx, encOpts)
	if err != nil {
		t.Fatalf("dirc.Encode: %v", err)
	}

	decOpts := dirc.DefaultDecodeOptions()
	decOpts.Format = object.SHA256
	decOpts.RetainUnknownOptional = true
	retained, err := dirc.DecodeDetailed(wire, decOpts)
	if err != nil {
		t.Fatalf("dirc.DecodeDetailed(RetainUnknownOptional): %v", err)
	}
	if len(retained.Extensions) != 1 {
		t.Fatalf("expected 1 retained raw extension, got %d", len(retained.Extensions))
	}
	rawExt, ok := retained.Extensions[0].(dirc.RawExtension)
	if !ok || !bytes.Equal(rawExt.Payload, payload) {
		t.Fatalf("unexpected retained extension: %#v", retained.Extensions[0])
	}

	// Verify custom reference.Validator rejects blind ExpectAny() prod overwrites
	// and non-commit targets.
	objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		t.Fatalf("objmem.New: %v", err)
	}
	c1, rawBlob, err := buildReleaseCommit(ctx, objs, nil, "v1\n", 1730001000)
	if err != nil {
		t.Fatalf("buildReleaseCommit: %v", err)
	}
	baseRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		t.Fatalf("refmem.New: %v", err)
	}
	refs := reference.WrapValidator(baseRefs, newTopologyValidator(objs, reference.RawSource(baseRefs)))

	stagingRef := reference.MustNewName("refs/environments/staging")
	prodRef := reference.MustNewName("refs/environments/prod")

	// Pointing staging at a raw blob instead of a commit must fail.
	if err := reference.Apply(ctx, refs, reference.Update{
		Name: stagingRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(rawBlob.ID()),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("expected non-commit target to fail with ErrInvalidNewValue, got %v", err)
	}

	if err := reference.Apply(ctx, refs, reference.Update{
		Name: stagingRef,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(c1.ID()),
	}); err != nil {
		t.Fatalf("stage c1: %v", err)
	}

	// Blind ExpectAny() update to prod must be rejected even when staging matches.
	if err := reference.Apply(ctx, refs, reference.Update{
		Name: prodRef,
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(c1.ID()),
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("expected ExpectAny() on prod to fail with ErrInvalidNewValue, got %v", err)
	}

	// Setting CURRENT_DEPLOYMENT to an unadmitted environment name (refs/environments/dev) must fail.
	if err := reference.Apply(ctx, refs, reference.Update{
		Name:    reference.MustNewName("CURRENT_DEPLOYMENT"),
		Old:     reference.ExpectNoRef(),
		New:     reference.SetSymbolic(reference.MustNewName("refs/environments/dev")),
		NoDeref: true,
	}); !errors.Is(err, reference.ErrInvalidNewValue) {
		t.Fatalf("expected CURRENT_DEPLOYMENT -> refs/environments/dev to fail with ErrInvalidNewValue, got %v", err)
	}
}
