package config_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestScopeOriginAndValueSource(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-sources",
		"REQ-config-origin",
		"REQ-config-edit-origin",
		"REQ-config-protected",
	)

	scopes := []struct {
		scope     config.Scope
		wantName  string
		protected bool
	}{
		{config.ScopeUnknown, "unknown", false},
		{config.ScopeSystem, "system", true},
		{config.ScopeGlobal, "global", true},
		{config.ScopeLocal, "local", false},
		{config.ScopeWorktree, "worktree", false},
		{config.Scope(99), "unknown", false},
	}
	for _, tc := range scopes {
		if got := tc.scope.String(); got != tc.wantName {
			t.Fatalf("scope %d String() = %q, want %q", tc.scope, got, tc.wantName)
		}
		if got := tc.scope.IsProtectedScope(); got != tc.protected {
			t.Fatalf("scope %s IsProtectedScope() = %v, want %v", tc.wantName, got, tc.protected)
		}
	}

	kinds := []struct {
		kind    config.OriginKind
		name    string
		wantStr string
	}{
		{config.OriginKindUnknown, "", "unknown"},
		{config.OriginKindFile, ".git/config", "file"},
		{config.OriginKindBlob, "HEAD:.gitmodules", "blob"},
		{config.OriginKindValue, "mem", "value"},
		{config.OriginKindValue, "", "value"},
		{config.OriginKind(99), "", "unknown"},
	}
	for _, tc := range kinds {
		if got := tc.kind.String(); got != tc.wantStr {
			t.Fatalf("kind %d String() = %q, want %q", tc.kind, got, tc.wantStr)
		}
		orig := config.Origin{Scope: config.ScopeLocal, Kind: tc.kind, Name: tc.name}
		if orig.HasLine() {
			t.Fatalf("expected HasLine() = false on %+v", orig)
		}
		withLine := orig.WithLine(42)
		if !withLine.HasLine() || withLine.Line != 42 {
			t.Fatalf("expected HasLine() = true and Line = 42, got %+v", withLine)
		}
		if cleared := withLine.WithoutLine(); cleared.HasLine() {
			t.Fatalf("expected WithoutLine() to clear line: %+v", cleared)
		}
	}

	// NewValueSource validation, valueless normalization, and Clone isolation.
	k1 := config.MustParseKey("Core.Bare")
	k2 := config.MustParseKey("User.Name")
	src, err := config.NewValueSource(config.ScopeGlobal, "custom-global",
		config.Entry{Key: k1, Valueless: true, Value: "ignored"},
		config.Entry{Key: k2, Value: "Alice"},
	)
	if err != nil {
		t.Fatalf("NewValueSource failed: %v", err)
	}
	if len(src.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(src.Entries))
	}
	if src.Entries[0].Value != "" || !src.Entries[0].Valueless {
		t.Fatalf("expected valueless entry Value to be cleared: %+v", src.Entries[0])
	}
	for i, e := range src.Entries {
		if e.Origin.Scope != config.ScopeGlobal || e.Origin.Kind != config.OriginKindValue ||
			e.Origin.Name != "custom-global" || e.Origin.HasLine() {
			t.Fatalf("entry %d has unexpected Origin: %+v", i, e.Origin)
		}
	}

	cloned := src.Clone()
	cloned.Entries[1].Value = "Bob"
	if src.Entries[1].Value != "Alice" {
		t.Fatal("mutating Clone() mutated original Source")
	}

	// Invalid key or NUL byte in NewValueSource.
	if _, err := config.NewValueSource(config.ScopeLocal, "x", config.Entry{}); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey on zero Key, got %v", err)
	}
	if _, err := config.NewValueSource(config.ScopeLocal, "x", config.Entry{
		Key:   k2,
		Value: "bad\x00value",
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on NUL byte value, got %v", err)
	}
}

func TestOriginRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-sources", "REQ-config-origin")

	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringMatching(`[a-z0-9._/-]{0,16}`).Draw(rt, "name")
		val := rapid.StringMatching(`[a-zA-Z0-9 _-]{0,16}`).Draw(rt, "val")
		valueless := rapid.Bool().Draw(rt, "valueless")
		k := config.MustParseKey("core.test")

		src, err := config.NewValueSource(config.ScopeLocal, name, config.Entry{
			Key:       k,
			Value:     val,
			Valueless: valueless,
		})
		if err != nil {
			rt.Fatalf("NewValueSource failed: %v", err)
		}
		if src.Origin.HasLine() || src.Entries[0].Origin.HasLine() {
			rt.Fatal("value source must not carry a physical line number")
		}
	})
}
