package host_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
)

func mustBuildConfigView(t *testing.T, scope config.Scope, entries ...config.Entry) *config.View {
	t.Helper()
	src, err := config.NewValueSource(scope, "test.cfg", entries...)
	if err != nil {
		t.Fatalf("NewValueSource: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}
	return &v
}

func assertPanicsWithPrefix(t *testing.T, wantPrefix string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic with prefix %q, got none", wantPrefix)
		}
		msg := fmt.Sprint(r)
		if !strings.HasPrefix(msg, wantPrefix) {
			t.Fatalf("panic = %q, want prefix %q", msg, wantPrefix)
		}
	}()
	fn()
}
