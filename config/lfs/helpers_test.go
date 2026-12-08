package lfs_test

import (
	"testing"

	"github.com/greatliontech/git-go/config"
)

func parseTestView(t *testing.T, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal, Name: ".git/config"})
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	vw, err := config.NewView(src)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &vw
}
