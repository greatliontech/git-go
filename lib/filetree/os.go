package filetree

import (
	"io"
	"os"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/lib/fsio"
)

var stagingCopyBufPool = sync.Pool{
	New: func() any {
		return new([32 * 1024]byte)
	},
}

func copyStagingStream(dst *os.File, src io.Reader) (int64, error) {
	switch src.(type) {
	case *os.File, *io.LimitedReader:
		return io.Copy(dst, src)
	}
	bufPtr := stagingCopyBufPool.Get().(*[32 * 1024]byte)
	n, err := io.CopyBuffer(struct{ io.Writer }{dst}, src, bufPtr[:])
	stagingCopyBufPool.Put(bufPtr)
	return n, err
}

// OSOptions configures an OS-backed confined [OSTree] opened by [OpenOS].
type OSOptions struct {
	Perm                   fsio.SharedPerm
	CreateRoot             bool
	ExcludeTopLevelEntry   string
	CaseInsensitiveExclude bool
}

// DefaultOSOptions returns zero-value [OSOptions].
func DefaultOSOptions() OSOptions { return OSOptions{} }

func prepareOSRoot(rootDir string, opts OSOptions) error {
	if err := validateExcludeTopLevelEntry(opts.ExcludeTopLevelEntry); err != nil {
		return err
	}
	if rootDir == "" || strings.ContainsRune(rootDir, '\x00') {
		return &StorageFailureError{Path: rootDir, Op: "open-root", Err: os.ErrInvalid}
	}
	if opts.CreateRoot {
		if err := fsio.EnsureDir(rootDir, opts.Perm); err != nil {
			return &StorageFailureError{Path: rootDir, Op: "ensure-root", Err: err}
		}
	}
	return nil
}
