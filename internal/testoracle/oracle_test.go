//go:build gitgo_oracle

package testoracle_test

import (
	"context"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/internal/testoracle"
)

func TestOracleManagedGitBinaryAdmissionAndClosedEnv(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := testoracle.NewHarness(t)

	out := h.RunTrimmed(ctx, "", "version", "--build-options")
	pin := testoracle.DefaultGitPin()
	if !strings.Contains(out, "git version "+pin.Version) {
		t.Fatalf("unexpected oracle version output:\n%s", out)
	}
	if !strings.Contains(out, "built from commit: "+pin.Commit) {
		t.Fatalf("unexpected oracle commit output:\n%s", out)
	}
	if !strings.Contains(out, pin.Compressor) {
		t.Fatalf("unexpected oracle compressor output:\n%s", out)
	}
}
