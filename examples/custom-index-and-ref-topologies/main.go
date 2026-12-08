// Command custom-index-and-ref-topologies demonstrates round-tripping a custom
// four-byte optional DIRC v4 index extension and enforcing non-branch
// deployment and append-only operation reference topologies via
// reference.WrapValidator.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
)

func run(ctx context.Context, out io.Writer) error {
	objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		return err
	}
	rel1, blob1, err := buildReleaseCommit(ctx, objs, nil, "image: app:v1.0.0\n", 1730000100)
	if err != nil {
		return err
	}
	rel2, blob2, err := buildReleaseCommit(ctx, objs, rel1, "image: app:v1.1.0\n", 1730000200)
	if err != nil {
		return err
	}

	// 1. Round-trip a custom 4-byte optional DIRC v4 index extension ('DPLY').
	dircRes, err := roundTripDeployIndex(blob1, blob2)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "1. DIRC v4 round-trip (%d bytes): entries=%d optional=%v plain_ignored=%v ticket=%s\n",
		dircRes.wireBytes, dircRes.entryCount, dircRes.isOptional, dircRes.plainIgnored, dircRes.ticketID)

	// 2. Enforce a non-branch reference topology via reference.WrapValidator.
	// Pass reference.RawSource(baseRefs) so the validator can inspect staging
	// without re-entering its own validation wrapper.
	baseRefs, err := refmem.New(object.SHA256, refmem.DefaultOptions())
	if err != nil {
		return err
	}
	refs := reference.WrapValidator(baseRefs, newTopologyValidator(objs, reference.RawSource(baseRefs)))

	stagingRef := reference.MustNewName("refs/environments/staging")
	prodRef := reference.MustNewName("refs/environments/prod")
	op1Ref := reference.MustNewName("refs/operations/op-0001")
	op2Ref := reference.MustNewName("refs/operations/op-0002")
	curDeploy := reference.MustNewName("CURRENT_DEPLOYMENT")
	forbiddenBranch := reference.MustNewName("refs/heads/main")

	// Reject standard branch names and unverified direct promotions to prod.
	branchErr := reference.Apply(ctx, refs, reference.Update{
		Name: forbiddenBranch, Old: reference.ExpectNoRef(), New: reference.SetDirect(rel1.ID()),
	})
	if !errors.Is(branchErr, reference.ErrInvalidName) {
		return fmt.Errorf("expected ErrInvalidName for refs/heads/main, got %v", branchErr)
	}
	unverifiedErr := reference.Apply(ctx, refs, reference.Update{
		Name: prodRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(rel1.ID()),
	})
	if !errors.Is(unverifiedErr, reference.ErrInvalidNewValue) {
		return fmt.Errorf("expected ErrInvalidNewValue for unverified prod promotion, got %v", unverifiedErr)
	}

	// Stage rel1 and record an append-only operation entry, then promote to prod
	// and point CURRENT_DEPLOYMENT -> prod. NoDeref writes the symref itself
	// rather than following it.
	if err := reference.Apply(ctx, refs,
		reference.Update{Name: stagingRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(rel1.ID())},
		reference.Update{Name: op1Ref, Old: reference.ExpectNoRef(), New: reference.SetDirect(rel1.ID())},
	); err != nil {
		return err
	}
	if err := reference.Apply(ctx, refs,
		reference.Update{Name: prodRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(rel1.ID())},
		reference.Update{Name: curDeploy, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(prodRef), NoDeref: true},
	); err != nil {
		return err
	}

	// Advance staging -> rel2 and promote prod rel1 -> rel2 with explicit CAS + op-0002.
	if err := reference.Apply(ctx, refs, reference.Update{
		Name: stagingRef, Old: reference.ExpectID(rel1.ID()), New: reference.SetDirect(rel2.ID()),
	}); err != nil {
		return err
	}
	if err := reference.Apply(ctx, refs,
		reference.Update{Name: prodRef, Old: reference.ExpectID(rel1.ID()), New: reference.SetDirect(rel2.ID())},
		reference.Update{Name: op2Ref, Old: reference.ExpectNoRef(), New: reference.SetDirect(rel2.ID())},
	); err != nil {
		return err
	}

	// Verify append-only operation immutability and prod deletion protection.
	opDeleteErr := reference.Apply(ctx, refs, reference.Update{
		Name: op1Ref, Old: reference.ExpectID(rel1.ID()), New: reference.Delete(),
	})
	prodDeleteErr := reference.Apply(ctx, refs, reference.Update{
		Name: prodRef, Old: reference.ExpectID(rel2.ID()), New: reference.Delete(),
	})
	if !errors.Is(opDeleteErr, reference.ErrInvalidNewValue) || !errors.Is(prodDeleteErr, reference.ErrInvalidNewValue) {
		return fmt.Errorf("expected deletion protection errors, got op=%v prod=%v", opDeleteErr, prodDeleteErr)
	}

	resolved, err := reference.Resolve(ctx, refs, curDeploy)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "2. Custom reference topology validated:\n")
	fmt.Fprintf(out, "   Rejected refs/heads/main: %v\n", errors.Is(branchErr, reference.ErrInvalidName))
	fmt.Fprintf(out, "   Rejected unverified prod promotion: %v\n", errors.Is(unverifiedErr, reference.ErrInvalidNewValue))
	fmt.Fprintf(out, "   Rejected op-0001 delete / prod delete: %v / %v\n",
		errors.Is(opDeleteErr, reference.ErrInvalidNewValue),
		errors.Is(prodDeleteErr, reference.ErrInvalidNewValue),
	)
	fmt.Fprintf(out, "   Resolved %s -> %s (%s)\n", curDeploy, resolved.Name, resolved.ID)
	return nil
}

func main() {
	if err := run(context.Background(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
