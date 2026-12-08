package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

const windowsPipeRootPrefix = `\\.\pipe\`

// HasWindowsPipePrefix reports whether raw starts with the Windows named-pipe
// root prefix (`\\.\pipe\` or `//./pipe/`, case-insensitive).
func HasWindowsPipePrefix(raw string) bool {
	if len(raw) < len(windowsPipeRootPrefix) {
		return false
	}
	norm := strings.ReplaceAll(raw[:len(windowsPipeRootPrefix)], "/", `\`)
	return strings.EqualFold(norm, windowsPipeRootPrefix)
}

// ValidateWindowsPipePath validates and normalizes a Windows named pipe path
// (`\\.\pipe\<name>` or `//./pipe/<name>`, case-insensitive) into canonical
// `\\.\pipe\<name>` form, rejecting empty inputs, NUL bytes, trailing
// separators, and empty/`.`/`..` segments.
func ValidateWindowsPipePath(raw string) (string, error) {
	return validateWindowsPipePath(raw)
}

func validateWindowsPipePath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("host: empty Windows named pipe path")
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return "", errors.New("host: Windows named pipe path contains NUL byte")
	}
	norm := strings.ReplaceAll(raw, "/", `\`)
	if len(norm) <= len(windowsPipeRootPrefix) || !strings.EqualFold(norm[:len(windowsPipeRootPrefix)], windowsPipeRootPrefix) {
		return "", fmt.Errorf("host: invalid Windows named pipe path (must start with %s)", windowsPipeRootPrefix)
	}
	tail := norm[len(windowsPipeRootPrefix):]
	if strings.HasSuffix(tail, `\`) {
		return "", errors.New("host: Windows named pipe path must not end with a separator")
	}
	for _, seg := range strings.Split(tail, `\`) {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("host: invalid Windows named pipe segment %q", seg)
		}
	}
	return windowsPipeRootPrefix + tail, nil
}

// OpenWindowsNamedPipe opens a bidirectional Windows named pipe
// (`\\.\pipe\...`) configured with `FILE_FLAG_OVERLAPPED` and
// `SECURITY_IMPERSONATION` SQOS so the returned `*os.File` registers with the
// Go runtime I/O poller and supports `SetDeadline` and asynchronous `Close`
// cancellation.
//
// On non-Windows platforms, OpenWindowsNamedPipe fails with an error wrapping
// `errors.ErrUnsupported`.
func OpenWindowsNamedPipe(ctx context.Context, pipePath string) (io.ReadWriteCloser, error) {
	if ctx == nil {
		panic("host: nil context.Context in OpenWindowsNamedPipe is misuse")
	}
	normPath, err := validateWindowsPipePath(pipePath)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return openWindowsNamedPipe(ctx, normPath)
}
