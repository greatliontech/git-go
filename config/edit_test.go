package config_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestEditValueSourceAndMemStoreLifecycle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-value-edit",
		"REQ-config-edit-origin",
		"REQ-config-blob-readonly",
		"REQ-config-precedence",
	)
	ctx := context.Background()

	store, err := config.NewMemStore()
	if err != nil {
		t.Fatalf("NewMemStore: %v", err)
	}
	if _, found, lErr := store.LoadSource(ctx, config.ScopeLocal); lErr != nil || found {
		t.Fatalf("LoadSource(empty) = (found=%v, err=%v), want (false, nil)", found, lErr)
	}

	// Set, Add, ReplaceAll, CopySection, RenameSection, RemoveSection, and no-op detection.
	urlKey := config.MustNewKey("remote", "origin", "url")
	fetchKey := config.MustNewKey("remote", "origin", "fetch")
	changed, err := store.Edit(ctx, config.ScopeLocal,
		config.EditOp{Kind: config.EditSet, Key: urlKey, Value: "https://example.com/a.git"},
		config.EditOp{Kind: config.EditAdd, Key: fetchKey, Value: "+refs/heads/*:refs/remotes/origin/*"},
	)
	if err != nil || !changed {
		t.Fatalf("Edit initial = (%v, %v), want (true, nil)", changed, err)
	}

	noopChanged, err := store.Edit(ctx, config.ScopeLocal, config.EditOp{
		Kind:  config.EditSet,
		Key:   urlKey,
		Value: "https://example.com/a.git",
	})
	if err != nil || noopChanged {
		t.Fatalf("Edit noop = (%v, %v), want (false, nil)", noopChanged, err)
	}

	oldSec := config.MustNewSection("remote", "origin")
	copySec := config.MustNewSection("remote", "backup")
	newSec := config.MustNewSection("remote", "upstream")
	if _, err := store.Edit(ctx, config.ScopeLocal,
		config.EditOp{Kind: config.EditCopySection, OldSection: oldSec, NewSection: copySec},
		config.EditOp{Kind: config.EditRenameSection, OldSection: oldSec, NewSection: newSec},
		config.EditOp{Kind: config.EditRemoveSection, OldSection: copySec},
	); err != nil {
		t.Fatalf("section ops: %v", err)
	}

	src, found, err := store.LoadSource(ctx, config.ScopeLocal)
	if err != nil || !found || len(src.Entries) != 2 || src.Entries[0].Key.Subsection() != "upstream" {
		t.Fatalf("LoadSource after section ops = (%+v, %v, %v)", src, found, err)
	}

	// Failed multi-op batch rolls back atomically.
	missingKey := config.MustNewKey("remote", "upstream", "missing")
	if _, err := store.Edit(ctx, config.ScopeLocal,
		config.EditOp{Kind: config.EditSet, Key: config.MustNewKey("remote", "upstream", "url"), Value: "https://example.com/b.git"},
		config.EditOp{Kind: config.EditUnset, Key: missingKey},
	); !errors.Is(err, config.ErrConflict) {
		t.Fatalf("atomic rollback test = %v, want ErrConflict", err)
	}
	afterFail, _, _ := store.LoadSource(ctx, config.ScopeLocal)
	if afterFail.Entries[0].Value != "https://example.com/a.git" {
		t.Fatalf("failed batch mutated store: got %q", afterFail.Entries[0].Value)
	}

	// Blob sources are read-only; nil adapters are guarded cleanly.
	blobSrc := config.Source{Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindBlob, Name: "HEAD:.gitconfig"}}
	if _, err := config.EditValueSource(blobSrc, config.EditOp{Kind: config.EditSet, Key: urlKey, Value: "x"}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("EditValueSource(blob) = %v, want ErrInvalidConfig", err)
	}

	var nilLoader config.SourceLoaderFunc
	if _, ok, err := nilLoader.LoadSource(ctx, config.ScopeGlobal); err != nil || ok {
		t.Fatalf("nil SourceLoaderFunc = (%v, %v)", ok, err)
	}
	var nilEditor config.EditorFunc
	if _, err := nilEditor.Edit(ctx, config.ScopeLocal, config.EditOp{Kind: config.EditSet, Key: urlKey, Value: "x"}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil EditorFunc = %v, want ErrInvalidConfig", err)
	}

	// Zero-value `&config.MemStore{}` lazily allocates maps on Edit without panicking!
	var zeroMem config.MemStore
	changedZero, err := zeroMem.Edit(ctx, config.ScopeGlobal, config.EditOp{
		Kind:  config.EditSet,
		Key:   urlKey,
		Value: "https://example.com/zero.git",
	})
	if err != nil || !changedZero {
		t.Fatalf("zero-value MemStore.Edit = (%v, %v), want (true, nil)", changedZero, err)
	}
	zeroSrc, zeroFound, err := zeroMem.LoadSource(ctx, config.ScopeGlobal)
	if err != nil || !zeroFound || len(zeroSrc.Entries) != 1 || zeroSrc.Entries[0].Value != "https://example.com/zero.git" {
		t.Fatalf("zero-value MemStore.LoadSource = (%+v, %v, %v)", zeroSrc, zeroFound, err)
	}
}

func TestValidateEditOpRawNamesAndComment(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-value-edit",
		"REQ-config-precedence",
	)

	urlKey := config.MustNewKey("remote", "origin", "url")
	oldSec := config.MustNewSection("remote", "origin")
	newSec := config.MustNewSection("remote", "upstream")
	comment := "inline note"
	badComment := "line1\nline2"

	validOps := []config.EditOp{
		{Kind: config.EditSet, Key: urlKey, Value: "https://example.com", RawSection: "Remote", RawName: "URL"},
		{Kind: config.EditAdd, Key: urlKey, Value: "https://example.com", Comment: opt.Of(comment)},
		{Kind: config.EditRenameSection, OldSection: oldSec, NewSection: newSec, RawSection: "Remote"},
		{Kind: config.EditCopySection, OldSection: oldSec, NewSection: newSec, RawSection: "REMOTE"},
	}
	for i, op := range validOps {
		if err := config.ValidateEditOp(op); err != nil {
			t.Fatalf("validOps[%d] unexpectedly failed: %v", i, err)
		}
	}

	invalidKeyOps := []config.EditOp{
		{Kind: config.EditSet, Key: urlKey, Value: "v", RawSection: "other"},
		{Kind: config.EditSet, Key: urlKey, Value: "v", RawSection: "bad section!"},
		{Kind: config.EditSet, Key: urlKey, Value: "v", RawName: "other"},
		{Kind: config.EditSet, Key: urlKey, Value: "v", RawName: "1bad"},
		{Kind: config.EditRenameSection, OldSection: oldSec, NewSection: newSec, RawSection: "other"},
		{Kind: config.EditCopySection, OldSection: oldSec, NewSection: newSec, RawSection: "bad!"},
	}
	for i, op := range invalidKeyOps {
		if err := config.ValidateEditOp(op); !errors.Is(err, config.ErrInvalidKey) {
			t.Fatalf("invalidKeyOps[%d] = %v, want ErrInvalidKey", i, err)
		}
	}

	invalidEditOps := []config.EditOp{
		{Kind: config.EditSet, Key: urlKey, Valueless: true, Comment: opt.Of(comment)},
		{Kind: config.EditSet, Key: urlKey, Value: "v", Comment: opt.Of(badComment)},
	}
	for i, op := range invalidEditOps {
		if err := config.ValidateEditOp(op); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("invalidEditOps[%d] = %v, want ErrInvalidConfig", i, err)
		}
	}
}
