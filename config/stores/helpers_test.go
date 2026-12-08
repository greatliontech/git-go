package stores_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
)

type fatalfTB interface {
	Helper()
	Fatalf(format string, args ...any)
}

func mustParseConfigView(tb fatalfTB, scope config.Scope, raw string) *config.View {
	tb.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  "test.cfg",
	})
	if err != nil {
		tb.Fatalf("Parse(%q): %v", raw, err)
	}
	v, err := config.NewView(src)
	if err != nil {
		tb.Fatalf("NewView: %v", err)
	}
	return &v
}

func writeConfigFile(t *testing.T, dir, relPath, content string) string {
	t.Helper()
	full := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
	return full
}

func realTempDir(t testing.TB) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return real
}

func makeConfigView(t testing.TB, entries ...config.Entry) *config.View {
	t.Helper()
	v := config.NewViewWithSkips(entries, nil)
	return &v
}
