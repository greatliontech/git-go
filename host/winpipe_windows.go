//go:build windows

package host

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func openWindowsNamedPipe(ctx context.Context, pipePath string) (io.ReadWriteCloser, error) {
	p16, err := windows.UTF16PtrFromString(pipePath)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: pipePath, Err: err}
	}

	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	backoff := time.Millisecond

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h, cErr := windows.CreateFile(
			p16,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IMPERSONATION,
			0,
		)
		if cErr == nil {
			f := os.NewFile(uintptr(h), pipePath)
			if f == nil {
				_ = windows.CloseHandle(h)
				return nil, &os.PathError{Op: "open", Path: pipePath, Err: errors.New("os.NewFile returned nil handle")}
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = f.Close()
				return nil, ctxErr
			}
			return f, nil
		}
		if !errors.Is(cErr, windows.ERROR_PIPE_BUSY) {
			return nil, &os.PathError{Op: "open", Path: pipePath, Err: cErr}
		}

		if timer == nil {
			timer = time.NewTimer(backoff)
		} else {
			timer.Reset(backoff)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < 25*time.Millisecond {
			backoff = min(backoff*2, 25*time.Millisecond)
		}
	}
}
