package file_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLoadBlobSource(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-blob-source",
		"REQ-config-blob-readonly",
	)

	ctx := context.Background()

	// 1. LoadBlobSource reads a blob from a revision expression with OriginKindBlob (REQ-config-blob-source).
	rawBlob := []byte("[submodule \"lib\"]\n\tpath = lib\n\turl = https://example.com/lib.git\n")
	src, err := file.LoadBlobSource(ctx, config.ScopeLocal, "HEAD:.gitmodules", func(_ context.Context, rev string) (object.Kind, []byte, error) {
		if rev != "HEAD:.gitmodules" {
			return 0, nil, object.ErrNotFound
		}
		return object.KindBlob, rawBlob, nil
	})
	if err != nil {
		t.Fatalf("LoadBlobSource valid: %v", err)
	}
	if src.Origin.Scope != config.ScopeLocal || src.Origin.Kind != config.OriginKindBlob || src.Origin.Name != "HEAD:.gitmodules" || len(src.Entries) != 2 {
		t.Fatalf("LoadBlobSource src = %+v", src)
	}
	if src.Entries[0].Origin.Kind != config.OriginKindBlob || src.Entries[0].Origin.Name != "HEAD:.gitmodules" {
		t.Fatalf("entry origin = %+v", src.Entries[0].Origin)
	}

	// 2. A blob source's OriginKindBlob cannot be the target of an edit (REQ-config-blob-readonly).
	_, editErr := config.EditBytes(rawBlob, src.Origin, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("submodule.lib.path"),
		Value: "other",
	})
	if !errors.Is(editErr, config.ErrInvalidConfig) {
		t.Fatalf("config.EditBytes on blob origin err = %v, want ErrInvalidConfig", editErr)
	}
	if _, domErr := config.EditValueSource(src, config.EditOp{
		Kind:  config.EditSet,
		Key:   config.MustParseKey("submodule.lib.path"),
		Value: "other",
	}); !errors.Is(domErr, config.ErrInvalidConfig) {
		t.Fatalf("config.EditValueSource on blob origin err = %v, want ErrInvalidConfig", domErr)
	}

	// 3. Non-blob revision fails with *object.UnexpectedObjectTypeError.
	_, err = file.LoadBlobSource(ctx, config.ScopeLocal, "HEAD^{tree}", func(context.Context, string) (object.Kind, []byte, error) {
		return object.KindTree, []byte{}, nil
	})
	if !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("LoadBlobSource tree err = %v, want ErrUnexpectedObjectType", err)
	}

	// 4. Resolver error propagates directly.
	_, err = file.LoadBlobSource(ctx, config.ScopeLocal, "HEAD:missing", func(context.Context, string) (object.Kind, []byte, error) {
		return 0, nil, object.ErrNotFound
	})
	if !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("LoadBlobSource missing err = %v, want object.ErrNotFound", err)
	}

	// 5. Empty revision expression, nil resolver, canceled context, and nil context misuse.
	if _, err := file.LoadBlobSource(ctx, config.ScopeLocal, "   ", nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("LoadBlobSource empty rev err = %v, want ErrInvalidConfig", err)
	}
	if _, err := file.LoadBlobSource(ctx, config.ScopeLocal, "HEAD:.gitmodules", nil); !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("LoadBlobSource nil resolver err = %v, want ErrStorageFailure", err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := file.LoadBlobSource(cancelCtx, config.ScopeLocal, "HEAD:.gitmodules", func(context.Context, string) (object.Kind, []byte, error) {
		t.Fatal("resolver should not run when context is canceled")
		return 0, nil, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadBlobSource canceled err = %v, want context.Canceled", err)
	}

	var panicMsg string
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicMsg = fmt.Sprint(r)
			}
		}()
		var nilCtx context.Context
		_, _ = file.LoadBlobSource(nilCtx, config.ScopeLocal, "HEAD:.gitmodules", nil)
	}()
	if !strings.HasPrefix(panicMsg, "config/file:") {
		t.Fatalf("nil ctx panic = %q, want config/file: prefix", panicMsg)
	}
}

func TestLoadBlobSourceProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-blob-source", "REQ-config-blob-readonly")

	scopes := []config.Scope{
		config.ScopeSystem,
		config.ScopeGlobal,
		config.ScopeLocal,
		config.ScopeWorktree,
	}
	kinds := []object.Kind{
		object.KindBlob,
		object.KindTree,
		object.KindCommit,
		object.KindTag,
	}

	rapid.Check(t, func(rt *rapid.T) {
		sc := rapid.SampledFrom(scopes).Draw(rt, "scope")
		rev := rapid.StringMatching(`[A-Za-z0-9_./:-]{1,24}`).Draw(rt, "rev")
		kind := rapid.SampledFrom(kinds).Draw(rt, "kind")
		sec := rapid.StringMatching(`[a-z][a-z0-9]{0,7}`).Draw(rt, "sec")
		name := rapid.StringMatching(`[a-z][a-z0-9]{0,7}`).Draw(rt, "name")
		val := rapid.StringMatching(`[a-z0-9._/-]{1,16}`).Draw(rt, "val")

		raw := fmt.Sprintf("[%s]\n\t%s = %s\n", sec, name, val)
		src, err := file.LoadBlobSource(context.Background(), sc, rev, func(_ context.Context, gotRev string) (object.Kind, []byte, error) {
			if gotRev != rev {
				rt.Fatalf("gotRev = %q, want %q", gotRev, rev)
			}
			return kind, []byte(raw), nil
		})
		if kind != object.KindBlob {
			if !errors.Is(err, object.ErrUnexpectedObjectType) {
				rt.Fatalf("kind=%v err=%v, want ErrUnexpectedObjectType", kind, err)
			}
			return
		}
		if err != nil {
			rt.Fatalf("LoadBlobSource(KindBlob): %v", err)
		}
		if src.Origin.Scope != sc || src.Origin.Kind != config.OriginKindBlob || src.Origin.Name != rev {
			rt.Fatalf("unexpected src.Origin = %+v", src.Origin)
		}
		if len(src.Entries) != 1 || src.Entries[0].Value != val || src.Entries[0].Origin.Kind != config.OriginKindBlob {
			rt.Fatalf("unexpected src.Entries = %+v", src.Entries)
		}
		if _, editErr := config.EditBytes([]byte(raw), src.Origin, config.EditOp{
			Kind:  config.EditSet,
			Key:   config.MustNewKey(sec, "", name),
			Value: "updated",
		}); !errors.Is(editErr, config.ErrInvalidConfig) {
			rt.Fatalf("blob source allowed edit: %v", editErr)
		}
	})
}
