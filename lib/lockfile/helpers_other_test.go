//go:build !unix

package lockfile

import "testing"

func runUnixUmaskSharedPermAndFenceCleanup(t *testing.T) {
	t.Skip("unix-specific umask and directory search-bit test")
}
