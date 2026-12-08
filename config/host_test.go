package config_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
)

func TestHostFileReaderFuncGuardsAndDelegation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilFn config.HostFileReaderFunc
	if data, found, err := nilFn.ReadHostFile(ctx, "/etc/gitconfig"); err != nil || found || data != nil {
		t.Fatalf("nil HostFileReaderFunc = (%v, %v, %v), want (nil, false, nil)", data, found, err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := nilFn.ReadHostFile(cancelCtx, "/etc/gitconfig"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled nil HostFileReaderFunc = %v, want context.Canceled", err)
	}

	fn := config.HostFileReaderFunc(func(_ context.Context, path string) ([]byte, bool, error) {
		if path == "present" {
			return []byte("ok"), true, nil
		}
		return nil, false, nil
	})
	if data, found, err := fn.ReadHostFile(ctx, "present"); err != nil || !found || !bytes.Equal(data, []byte("ok")) {
		t.Fatalf("ReadHostFile(present) = (%q, %v, %v)", data, found, err)
	}
}
