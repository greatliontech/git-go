package wtfs

import (
	"github.com/greatliontech/git-go/lib/fsio"
)

// Options configures a [Workspace] constructed via [Open] or [OpenTree].
//
// Zero-value scalar fields carry literal false/0 semantics; [DefaultOptions]
// returns standard Unix-like workspace capabilities.
type Options struct {
	Perm               fsio.SharedPerm
	SupportsSymlinks   bool
	SupportsExecutable bool
	CaseInsensitive    bool
	UnicodePrecomposed bool
	HasStatIdentity    bool
	// ExcludeTopLevelEntry optionally names a single top-level administrative
	// entry (such as `".git"` on a non-bare directory checkout) hidden from
	// root `ReadDir` listings and refused as outside the workspace root on
	// direct path operations, while leaving nested `<subdir>/<name>` entries
	// observable to nested-repository detectors.
	ExcludeTopLevelEntry string
}

// DefaultOptions returns standard Unix-like workspace capability defaults.
func DefaultOptions() Options {
	return Options{
		SupportsSymlinks:   true,
		SupportsExecutable: true,
		HasStatIdentity:    true,
	}
}
