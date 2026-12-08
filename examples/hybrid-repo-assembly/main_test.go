package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func TestShowcase(t *testing.T) {
	ctx := context.Background()
	var out bytes.Buffer
	if err := run(ctx, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	got := out.String()
	if got == "" {
		t.Fatal("expected non-empty showcase output")
	}

	for _, want := range []string{
		"dot_git_present=false",
		"refs/heads/feature/sqlite-metrics",
		"refs/heads/main",
		"refs/remotes/origin/main",
		"refs/remotes/origin/release",
		`subject="add sqlite metrics collector"`,
		`subject="add health endpoint"`,
		`subject="record initial version"`,
		`subject="initial upstream service"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "packs=0 ") || strings.Contains(got, "loose_objects=0 ") {
		t.Fatalf("expected both packfiles and loose objects to receive routed writes:\n%s", got)
	}
}

func TestSQLRefStoreIdentityOrderingAndCAS(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "refs.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	storeA1, err := newSQLRefStore(ctx, db, "tenant/a", object.SHA256)
	if err != nil {
		t.Fatalf("newSQLRefStore A1: %v", err)
	}
	storeA2, err := newSQLRefStore(ctx, db, "tenant/a", object.SHA256)
	if err != nil {
		t.Fatalf("newSQLRefStore A2: %v", err)
	}
	storeB, err := newSQLRefStore(ctx, db, "tenant/b", object.SHA256)
	if err != nil {
		t.Fatalf("newSQLRefStore B: %v", err)
	}

	if storeA1.StoreIdentity() != storeA2.StoreIdentity() {
		t.Fatal("expected identical StoreID for same (db, repoID)")
	}
	if storeA1.StoreIdentity() == storeB.StoreIdentity() {
		t.Fatal("expected distinct StoreID for different repoID")
	}

	b1, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("one\n"))
	if err != nil {
		t.Fatal(err)
	}
	b2, err := object.NewBlob(ctx, object.SHA256, object.NewStringContent("two\n"))
	if err != nil {
		t.Fatal(err)
	}

	// Verify COLLATE BINARY byte-order scan across ASCII punctuation, uppercase, underscore, and lowercase.
	names := []string{
		"refs/tags/a",
		"refs/tags/A",
		"refs/tags/_",
		"refs/tags/0",
	}
	var updates []reference.Update
	for _, raw := range names {
		updates = append(updates, reference.Update{
			Name: reference.MustNewName(raw),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(b1.ID()),
		})
	}
	if _, err := storeA1.Update(ctx, reference.Batch{Updates: updates}); err != nil {
		t.Fatalf("initial batch update: %v", err)
	}

	var scanned []string
	if err := storeA2.Each(ctx, "refs/tags/", func(r reference.Ref) error {
		scanned = append(scanned, r.Name)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	wantOrder := []string{"refs/tags/0", "refs/tags/A", "refs/tags/_", "refs/tags/a"}
	if strings.Join(scanned, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("COLLATE BINARY scan order = %v, want %v", scanned, wantOrder)
	}

	// Verify CAS wrong-old-value rejection leaves all refs untouched.
	err = reference.Apply(ctx, storeA1, reference.Update{
		Name: reference.MustNewName("refs/tags/a"),
		Old:  reference.ExpectID(b2.ID()),
		New:  reference.SetDirect(b2.ID()),
	})
	if !errors.Is(err, reference.ErrWrongOldValue) {
		t.Fatalf("expected ErrWrongOldValue, got %v", err)
	}
}
