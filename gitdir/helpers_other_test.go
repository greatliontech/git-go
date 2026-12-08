//go:build !linux

package gitdir_test

import "testing"

func watchDeletedNamesInDir(t *testing.T, _ string, fn func()) ([]string, bool) {
	t.Helper()
	fn()
	return nil, false
}
