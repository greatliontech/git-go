//go:build !windows

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
)

func openWindowsNamedPipe(_ context.Context, _ string) (io.ReadWriteCloser, error) {
	return nil, fmt.Errorf("host: Windows named pipes are unsupported on this platform: %w", errors.ErrUnsupported)
}
