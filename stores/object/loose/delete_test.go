package objloose

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestLooseDeleteValidationAndIdempotence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "objects"), object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx); err != nil {
		t.Fatalf("Delete() empty = %v", err)
	}
	if err := s.Delete(ctx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("Delete(unset) = %v, want ErrInvalidLookupArgument", err)
	}
	b, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("del\n"))
	if err := s.Delete(ctx, b.ID()); err != nil {
		t.Fatalf("Delete(non-existent) = %v, want nil", err)
	}
	// DeleteLoose on non-existent shard is idempotent and returns target path.
	if p, err := s.DeleteLoose(ctx, b.ID()); err != nil || p == "" {
		t.Fatalf("DeleteLoose(non-existent) = (%q, %v), want non-empty path and nil err", p, err)
	}
	if err := s.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	if p, err := s.DeleteLoose(ctx, b.ID()); err != nil || p == "" {
		t.Fatalf("DeleteLoose(existing) = (%q, %v), want non-empty path and nil err", p, err)
	}
	if ok, err := s.Has(ctx, b.ID()); err != nil || ok {
		t.Fatalf("Has after DeleteLoose = (%v, %v), want (false, nil)", ok, err)
	}

	// DeleteLoose admission precedence (unset/null/wrong-format ahead of cancellation) and OnTouchShard firing only when existed!
	var touched []string
	sTracked, err := Open(ctx, t.TempDir(), object.SHA1, Options{
		OnTouchShard: func(shardHex string) {
			touched = append(touched, shardHex)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sTracked.DeleteLoose(cancCtx, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("DeleteLoose(canceled, unset) = %v, want ErrInvalidLookupArgument", err)
	}
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256\n"))
	if _, err := sTracked.DeleteLoose(cancCtx, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("DeleteLoose(canceled, SHA256) = %v, want ErrFormatMismatch", err)
	}
	if _, err := sTracked.DeleteLoose(cancCtx, b.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeleteLoose(canceled, valid) = %v, want context.Canceled", err)
	}

	// Non-existent DeleteLoose must NOT touch shard generation!
	if _, err := sTracked.DeleteLoose(ctx, b.ID()); err != nil {
		t.Fatalf("DeleteLoose(non-existent): %v", err)
	}
	if len(touched) != 0 {
		t.Fatalf("DeleteLoose(non-existent) touched shards %v, want none", touched)
	}

	if err := sTracked.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	touched = nil
	if _, err := sTracked.DeleteLoose(ctx, b.ID()); err != nil {
		t.Fatalf("DeleteLoose(existing): %v", err)
	}
	if len(touched) != 1 || touched[0] != b.ID().String()[:2] {
		t.Fatalf("DeleteLoose(existing) touched shards %v, want [%s]", touched, b.ID().String()[:2])
	}
}
