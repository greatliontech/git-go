package config

import "context"

// HostFileReader reads an optional host-filesystem or virtual path-authorized
// file (such as user/system rule files, skip-lists, TLS certificates, or SSH
// keys), returning found == false with err == nil when the file does not exist.
type HostFileReader interface {
	ReadHostFile(ctx context.Context, path string) (data []byte, found bool, err error)
}

// HostFileReaderFunc adapts an ordinary function to [HostFileReader].
type HostFileReaderFunc func(ctx context.Context, path string) ([]byte, bool, error)

// ReadHostFile implements [HostFileReader].
func (f HostFileReaderFunc) ReadHostFile(ctx context.Context, path string) ([]byte, bool, error) {
	if ctx == nil {
		panic("config: nil context.Context in HostFileReaderFunc.ReadHostFile is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if f == nil {
		return nil, false, nil
	}
	return f(ctx, path)
}

// HostDirReader is an optional capability implemented alongside
// [HostFileReader] when a host or virtual reader can enumerate non-directory
// entry names inside a configured directory (such as a certificate directory),
// returning sorted base names and found == false with err == nil when path does
// not exist or is not a directory.
type HostDirReader interface {
	ReadHostDir(ctx context.Context, path string) (entries []string, found bool, err error)
}
