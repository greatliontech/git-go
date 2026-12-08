// Package arch holds the repository's structural proofs: analyzer
// assertions over the package import graph, executed as ordinary tests
// and scored by stipulator as the proof evidence class.
package arch

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/doc"
	"go/doc/comment"
	"go/format"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"go/version"
	"io"
	"io/fs"
	"iter"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	rootgit "github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	cfglfs "github.com/greatliontech/git-go/config/lfs"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/repo"
	cfgsettings "github.com/greatliontech/git-go/config/settings"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/diff/patch"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lfs"
	lfsagent "github.com/greatliontech/git-go/lfs/agent"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/base85"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/ewah"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/iobound"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/lib/varint"
	"github.com/greatliontech/git-go/lib/whitespace"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/merge/statefiles"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/delta"
	"github.com/greatliontech/git-go/object/gc"
	objloosecodec "github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/notes"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/pack/island"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/signature/sshsig"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/policy/refpolicy"
	parchive "github.com/greatliontech/git-go/porcelain/archive"
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	pblame "github.com/greatliontech/git-go/porcelain/blame"
	pclone "github.com/greatliontech/git-go/porcelain/clone"
	pdescribe "github.com/greatliontech/git-go/porcelain/describe"
	pdiff "github.com/greatliontech/git-go/porcelain/diff"
	pgrep "github.com/greatliontech/git-go/porcelain/grep"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	plog "github.com/greatliontech/git-go/porcelain/log"
	pmaintenance "github.com/greatliontech/git-go/porcelain/maintenance"
	pnotes "github.com/greatliontech/git-go/porcelain/notes"
	ppatchmail "github.com/greatliontech/git-go/porcelain/patchmail"
	prefs "github.com/greatliontech/git-go/porcelain/refs"
	"github.com/greatliontech/git-go/porcelain/remote"
	premotesync "github.com/greatliontech/git-go/porcelain/remotesync"
	preplace "github.com/greatliontech/git-go/porcelain/replace"
	prerere "github.com/greatliontech/git-go/porcelain/rerere"
	pstash "github.com/greatliontech/git-go/porcelain/stash"
	psubmodule "github.com/greatliontech/git-go/porcelain/submodule"
	pworktree "github.com/greatliontech/git-go/porcelain/worktree"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/regex"
	regexstdlib "github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/revision/describe"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/git-go/rules/gitignore"
	"github.com/greatliontech/git-go/rules/mailmap"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/stores/credential/file"
	"github.com/greatliontech/git-go/stores/index/file"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/stores/lfs/mem"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/looseidx"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/midx"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/stores/object/shallow"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/syntax/pathspec"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/syntax/revparse"
	"github.com/greatliontech/git-go/transport"
	tarchive "github.com/greatliontech/git-go/transport/archive"
	tbundle "github.com/greatliontech/git-go/transport/bundle"
	tfastimport "github.com/greatliontech/git-go/transport/fastimport"
	tremotehelper "github.com/greatliontech/git-go/transport/remotehelper"
	tssh "github.com/greatliontech/git-go/transport/ssh"
	tstatic "github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
	filterproto "github.com/greatliontech/git-go/worktree/filterproto"
	"github.com/greatliontech/stipulator/stipulate"
	"github.com/greatliontech/stipulator/stipulate/structural"
	gossh "golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
	"pgregory.net/rapid"
)

const mod = "github.com/greatliontech/git-go"

func isTier1Package(pkgRel string) bool {
	for _, root := range []string{
		"pattern", "regex", "object", "reference", "lfs",
		"index", "revision", "diff", "merge", "worktree",
		"repository", "pktline", "credential", "transport",
	} {
		if pkgRel == root || strings.HasPrefix(pkgRel, root+"/") {
			return true
		}
	}
	return false
}

// TestPackageDependencyGraph proves REQ-architecture-dependency-direction across all
// production packages in git-go (direct "os" and "syscall" AST import bans are
// enforced alongside _test.go rules in TestOracleAndTestBoundaryHygiene, since Go
// stdlib packages transitively import "os" and "syscall"):
//  1. Every production package in the module has an explicit ImportRule row
//     (any added or removed package or unlisted internal/third-party import fails).
//  2. Tier 0 lib/* packages never import any non-lib/ git-go package, and
//     pattern and regex carry zero intra-module imports.
//  3. Tier 1 pure core domains, codecs, protocols, and repository assembly never
//     import os/exec, path/filepath, lib/{fsio,lockfile,filetree}, stores/*,
//     gitdir, config/*, or Tier 3 (policy/*, syntax/*, rules/*, host/*,
//     porcelain/*).
//  4. Tier 2 stores/* bricks never import sibling store bricks, gitdir,
//     config/*, Tier 3, or os/exec (and stores/{reference,index}/* never import
//     lib/check).
//  5. Pure config depends only on stdlib, lib/opt, pattern, regex, and
//     transport/urlpolicy, and Tier 3 policy/*, syntax/*, and rules/* never
//     import gitdir, host/*, porcelain/*, or config/* (except rules/submodule
//     importing pure config directly).
func TestPackageDependencyGraph(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-architecture-dependency-direction")

	allowlist := map[string]structural.ImportRule{
		mod + "/internal/testoracle": {
			ThirdParty: []string{"golang.org/x/sys/unix"},
		},
		mod + "/internal/testoracle/provision": {
			Internal: []string{mod + "/internal/testoracle"},
		},
		mod + "/lib/base85": {},
		mod + "/lib/check":  {},
		mod + "/lib/ewah": {
			Internal: []string{mod + "/lib/opt"},
		},
		mod + "/lib/fsio": {
			ThirdParty: []string{"golang.org/x/sys/unix", "golang.org/x/sys/windows"},
		},
		mod + "/lib/iobound":    {},
		mod + "/lib/opt":        {},
		mod + "/lib/quote":      {},
		mod + "/lib/varint":     {},
		mod + "/lib/whitespace": {},
		mod + "/lib/zlibstream": {},
		mod + "/lib/filetree": {
			Internal:   []string{mod + "/lib/fsio"},
			ThirdParty: []string{"golang.org/x/sys/unix", "golang.org/x/sys/windows"},
		},
		mod + "/lib/lockfile": {
			Internal:   []string{mod + "/lib/fsio"},
			ThirdParty: []string{"golang.org/x/sys/unix", "golang.org/x/sys/windows"},
		},
		mod + "/credential": {},
		mod + "/diff/lines": {},
		mod + "/object": {
			Internal:   []string{mod + "/lib/opt"},
			ThirdParty: []string{"github.com/pjbgf/sha1cd"},
		},
		mod + "/pattern": {},
		mod + "/pktline": {
			Internal: []string{mod + "/lib/opt"},
		},
		mod + "/regex": {
			Internal: []string{mod + "/lib/opt"},
		},
		mod + "/config": {
			Internal: []string{mod + "/lib/opt", mod + "/pattern", mod + "/regex", mod + "/transport/urlpolicy"},
		},
		mod + "/diff": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/pattern"},
		},
		mod + "/index": {
			Internal: []string{mod + "/lib/opt", mod + "/object"},
		},
		mod + "/object/multi": {
			Internal: []string{
				mod + "/lib/quote",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/promisor",
				mod + "/object/shallow",
			},
		},
		mod + "/object/delta": {
			Internal: []string{mod + "/object"},
		},
		mod + "/object/notes": {
			Internal: []string{mod + "/lib/whitespace", mod + "/object"},
		},
		mod + "/object/promisor": {
			Internal: []string{mod + "/object"},
		},
		mod + "/object/shallow": {
			Internal: []string{mod + "/object"},
		},
		mod + "/object/signature": {
			Internal: []string{mod + "/object"},
		},
		mod + "/object/signature/sshsig": {
			Internal: []string{mod + "/object", mod + "/object/signature"},
		},
		mod + "/pattern/wildmatch": {
			Internal: []string{mod + "/pattern"},
		},
		mod + "/reference": {
			Internal: []string{mod + "/lib/opt", mod + "/object"},
		},
		mod + "/regex/stdlib": {
			Internal: []string{mod + "/lib/opt", mod + "/regex"},
		},
		mod + "/diff/content": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/lines",
				mod + "/lib/quote",
				mod + "/object",
				mod + "/pattern",
				mod + "/regex",
			},
		},
		mod + "/index/dirc": {
			Internal: []string{
				mod + "/index",
				mod + "/lib/ewah",
				mod + "/lib/opt",
				mod + "/lib/varint",
				mod + "/object",
			},
		},
		mod + "/object/gc": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/object/promisor", mod + "/object/shallow"},
		},
		mod + "/object/repack": {
			Internal: []string{
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/midx",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
			},
		},
		mod + "/object/replace": {
			Internal: []string{mod + "/object", mod + "/reference"},
		},
		mod + "/object/loose": {
			Internal: []string{mod + "/lib/zlibstream", mod + "/object"},
		},
		mod + "/object/pack": {
			Internal: []string{
				mod + "/lib/opt",
				mod + "/lib/varint",
				mod + "/lib/zlibstream",
				mod + "/object",
				mod + "/object/delta",
				mod + "/object/promisor",
			},
		},
		mod + "/object/midx": {
			Internal: []string{mod + "/object", mod + "/object/pack"},
		},
		mod + "/object/pack/island": {
			Internal: []string{mod + "/object", mod + "/object/pack", mod + "/regex"},
		},
		mod + "/reference/reflog": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/reference"},
		},
		mod + "/reference/files": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/reference"},
		},
		mod + "/reference/namespace": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/reference", mod + "/reference/reflog"},
		},
		mod + "/reference/partition": {
			Internal: []string{
				mod + "/lib/opt",
				mod + "/object",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/reflog",
			},
		},
		mod + "/reference/reftable": {
			Internal: []string{
				mod + "/lib/opt",
				mod + "/lib/varint",
				mod + "/lib/zlibstream",
				mod + "/object",
				mod + "/reference",
				mod + "/reference/reflog",
			},
		},
		mod + "/stores/index/mem": {
			Internal: []string{mod + "/index", mod + "/object"},
		},
		mod + "/stores/object/mem": {
			Internal: []string{mod + "/object"},
		},
		mod + "/stores/reference/mem": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/reference", mod + "/reference/reflog"},
		},
		mod + "/diff/patch": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/lib/base85",
				mod + "/lib/quote",
				mod + "/lib/whitespace",
				mod + "/lib/zlibstream",
				mod + "/object",
				mod + "/object/delta",
				mod + "/pattern",
			},
		},
		mod + "/policy/fsck": {
			Internal: []string{
				mod + "/index",
				mod + "/lib/check",
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/policy/objpolicy",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/files",
				mod + "/reference/partition",
				mod + "/reference/reflog",
				mod + "/reference/reftable",
				mod + "/repository",
				mod + "/revision/bitmap",
				mod + "/revision/commitgraph",
				mod + "/rules/attr",
				mod + "/rules/submodule",
			},
		},
		mod + "/policy/objpolicy": {
			Internal: []string{
				mod + "/lib/check",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/policy/refpolicy",
			},
		},
		mod + "/policy/refpolicy": {
			Internal: []string{mod + "/object", mod + "/reference"},
		},
		mod + "/porcelain/archive": {
			Internal: []string{
				mod + "/diff",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/rules/attr",
				mod + "/transport",
				mod + "/transport/archive",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/bisect": {
			Internal: []string{
				mod + "/diff",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/lib/quote",
				mod + "/merge/statefiles",
				mod + "/object",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/bisect",
				mod + "/syntax/pathspec",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/blame": {
			Internal: []string{
				mod + "/index",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/reference",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/blame",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/clone": {
			Internal: []string{
				mod + "/config",
				mod + "/config/settings",
				mod + "/gitdir",
				mod + "/lib/fsio",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/porcelain/remote",
				mod + "/porcelain/submodule",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/rules/submodule",
				mod + "/stores/worktree/fs",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/describe": {
			Internal: []string{
				mod + "/index",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/reference",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/describe",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/grep": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/regex",
				mod + "/regex/stdlib",
				mod + "/rules/attr",
				mod + "/syntax/pathspec",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/lfs": {
			Internal: []string{
				mod + "/credential",
				mod + "/diff",
				mod + "/index",
				mod + "/lfs",
				mod + "/lfs/agent",
				mod + "/lfs/http",
				mod + "/lfs/ssh",
				mod + "/lib/filetree",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/transport",
				mod + "/transport/urlpolicy",
				mod + "/worktree/filterproto",
			},
		},
		mod + "/porcelain/maintenance": {
			Internal: []string{
				mod + "/gitdir",
				mod + "/index",
				mod + "/lib/filetree",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/midx",
				mod + "/object/pack",
				mod + "/object/pack/island",
				mod + "/object/promisor",
				mod + "/object/repack",
				mod + "/object/shallow",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/policy/fsck",
				mod + "/porcelain/remote",
				mod + "/porcelain/rerere",
				mod + "/reference",
				mod + "/reference/partition",
				mod + "/reference/reflog",
				mod + "/reference/reftable",
				mod + "/regex",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/bitmap",
				mod + "/revision/commitgraph",
				mod + "/stores/object/commitgraph",
				mod + "/stores/object/midx",
				mod + "/stores/object/pack",
				mod + "/stores/reference/files",
				mod + "/syntax/gitdate",
				mod + "/transport",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/notes": {
			Internal: []string{
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/merge/statefiles",
				mod + "/merge/text",
				mod + "/object",
				mod + "/object/notes",
				mod + "/object/promisor",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/patchmail": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/merge/statefiles",
				mod + "/object",
				mod + "/object/notes",
				mod + "/object/signature",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/syntax/gitdate",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/refs": {
			Internal: []string{
				mod + "/config/settings",
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/object",
				mod + "/object/signature",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/remote": {
			Internal: []string{
				mod + "/config/settings",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/object/translate",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/transport/bundle",
				mod + "/transport/static",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/remotesync": {
			Internal: []string{
				mod + "/config",
				mod + "/config/settings",
				mod + "/gitdir",
				mod + "/lib/fsio",
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/object/signature",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/porcelain/maintenance",
				mod + "/porcelain/remote",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/regex",
				mod + "/repository",
				mod + "/revision",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/replace": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/replace",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
			},
		},
		mod + "/porcelain/rerere": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/lines",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/lib/filetree",
				mod + "/merge/statefiles",
				mod + "/merge/text",
				mod + "/object",
				mod + "/rules/attr",
				mod + "/syntax/gitdate",
				mod + "/syntax/pathspec",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/diff": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/lib/whitespace",
				mod + "/merge/text",
				mod + "/object",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/regex",
				mod + "/repository",
				mod + "/revision",
				mod + "/rules/attr",
				mod + "/rules/driver",
				mod + "/rules/submodule",
				mod + "/syntax/pathspec",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/log": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/notes",
				mod + "/object/signature",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/namespace",
				mod + "/reference/reflog",
				mod + "/regex",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/blame",
				mod + "/rules/attr",
				mod + "/rules/driver",
				mod + "/syntax/pathspec",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/submodule": {
			Internal: []string{
				mod + "/diff",
				mod + "/gitdir",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/porcelain/remote",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/describe",
				mod + "/rules/attr",
				mod + "/rules/submodule",
				mod + "/syntax/pathspec",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/stash": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/object",
				mod + "/pattern",
				mod + "/porcelain/diff",
				mod + "/porcelain/worktree",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/rules/attr",
				mod + "/rules/driver",
				mod + "/syntax/pathspec",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/porcelain/worktree": {
			Internal: []string{
				mod + "/config/settings",
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/merge",
				mod + "/merge/text",
				mod + "/object",
				mod + "/pattern",
				mod + "/policy/refpolicy",
				mod + "/porcelain/diff",
				mod + "/porcelain/refs",
				mod + "/porcelain/submodule",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/repository",
				mod + "/revision",
				mod + "/rules/attr",
				mod + "/rules/driver",
				mod + "/rules/gitignore",
				mod + "/syntax/pathspec",
				mod + "/syntax/revparse",
				mod + "/worktree",
			},
		},
		mod + "/revision": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/patch",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/replace",
				mod + "/object/shallow",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/regex",
			},
		},
		mod + "/revision/bisect": {
			Internal: []string{
				mod + "/diff",
				mod + "/lib/quote",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/revision",
			},
		},
		mod + "/revision/bitmap": {
			Internal: []string{
				mod + "/lib/ewah",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/delta",
				mod + "/object/midx",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/replace",
				mod + "/object/shallow",
				mod + "/regex",
				mod + "/revision",
			},
		},
		mod + "/revision/blame": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/regex",
				mod + "/revision",
			},
		},
		mod + "/revision/commitgraph": {
			Internal: []string{
				mod + "/diff",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/replace",
				mod + "/object/shallow",
				mod + "/reference",
				mod + "/revision",
			},
		},
		mod + "/revision/describe": {
			Internal: []string{
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/replace",
				mod + "/pattern",
				mod + "/reference",
				mod + "/revision",
			},
		},
		mod + "/rules/attr": {
			Internal: []string{
				mod + "/index",
				mod + "/lib/quote",
				mod + "/object",
				mod + "/pattern/wildmatch",
				mod + "/worktree",
			},
		},
		mod + "/rules/driver": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/regex",
				mod + "/rules/attr",
			},
		},
		mod + "/rules/filter": {
			Internal: []string{
				mod + "/lib/opt",
				mod + "/object",
				mod + "/reference",
				mod + "/rules/attr",
				mod + "/worktree",
			},
		},
		mod + "/rules/gitignore": {
			Internal: []string{
				mod + "/index",
				mod + "/object",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/worktree",
			},
		},
		mod + "/rules/mailmap": {
			Internal: []string{mod + "/lib/opt", mod + "/object", mod + "/worktree"},
		},
		mod + "/rules/submodule": {
			Internal: []string{
				mod + "/config",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
			},
		},
		mod + "/syntax/pathspec": {
			Internal: []string{
				mod + "/diff",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/rules/attr",
			},
		},
		mod + "/syntax/refspec": {
			Internal: []string{mod + "/object", mod + "/policy/refpolicy", mod + "/reference"},
		},
		mod + "/syntax/revparse": {
			Internal: []string{
				mod + "/index",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/replace",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/regex",
				mod + "/revision",
			},
		},
		mod + "/stores/reference/files": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/files",
				mod + "/reference/partition",
				mod + "/reference/reflog",
			},
		},
		mod + "/stores/reference/reftable": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/object",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/partition",
				mod + "/reference/reflog",
				mod + "/reference/reftable",
			},
		},
		mod + "/stores/object/loose": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/lib/zlibstream",
				mod + "/object",
				mod + "/object/loose",
				mod + "/object/repack",
			},
		},
		mod + "/stores/object/pack": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/object",
				mod + "/object/midx",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/repack",
				mod + "/revision/bitmap",
			},
		},
		mod + "/stores/object/midx": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/object",
				mod + "/object/midx",
				mod + "/object/pack",
				mod + "/object/repack",
				mod + "/revision/bitmap",
			},
		},
		mod + "/object/translate": {
			Internal: []string{
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/object/signature",
			},
		},
		mod + "/stores/object/looseidx": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/object",
				mod + "/object/translate",
			},
		},
		mod + "/stores/object/shallow": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/shallow",
			},
		},
		mod + "/stores/object/commitgraph": {
			Internal: []string{
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/shallow",
				mod + "/revision",
				mod + "/revision/commitgraph",
			},
		},
		mod + "/stores/credential/file": {
			Internal: []string{mod + "/credential", mod + "/lib/filetree", mod + "/lib/lockfile"},
		},
		mod + "/stores/index/file": {
			Internal: []string{
				mod + "/index",
				mod + "/index/dirc",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/opt",
				mod + "/object",
			},
		},
		mod + "/worktree": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/lines",
				mod + "/diff/patch",
				mod + "/index",
				mod + "/index/dirc",
				mod + "/lib/opt",
				mod + "/lib/quote",
				mod + "/merge",
				mod + "/merge/statefiles",
				mod + "/merge/text",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/notes",
				mod + "/object/promisor",
				mod + "/object/signature",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/partition",
				mod + "/reference/reflog",
				mod + "/revision",
				mod + "/revision/bisect",
			},
		},
		mod + "/worktree/filterproto": {
			Internal: []string{mod + "/object", mod + "/pktline", mod + "/reference"},
		},
		mod + "/repository": {
			Internal: []string{
				mod + "/index",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/object/translate",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/partition",
				mod + "/reference/reflog",
				mod + "/revision",
				mod + "/worktree",
			},
		},
		mod + "/stores/worktree/fs": {
			Internal: []string{
				mod + "/index",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/worktree",
			},
		},
		mod + "/merge": {
			Internal: []string{
				mod + "/diff",
				mod + "/diff/lines",
				mod + "/diff/patch",
				mod + "/lib/opt",
				mod + "/merge/text",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/object/signature",
				mod + "/object/translate",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/revision",
			},
		},
		mod + "/merge/statefiles": {
			Internal: []string{mod + "/lib/quote", mod + "/object", mod + "/reference"},
		},
		mod + "/merge/text": {
			Internal: []string{mod + "/diff/lines", mod + "/lib/opt", mod + "/object"},
		},
		mod + "/transport": {
			Internal: []string{
				mod + "/credential",
				mod + "/lib/check",
				mod + "/lib/iobound",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/multi",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/object/signature",
				mod + "/object/translate",
				mod + "/pattern",
				mod + "/pktline",
				mod + "/reference",
				mod + "/reference/files",
				mod + "/reference/reflog",
				mod + "/revision",
				mod + "/transport/bundle",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/transport/archive": {
			Internal: []string{
				mod + "/credential",
				mod + "/diff",
				mod + "/index",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/promisor",
				mod + "/pktline",
				mod + "/reference",
				mod + "/revision",
				mod + "/transport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/transport/bundle": {
			Internal: []string{
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/pattern",
				mod + "/revision",
			},
		},
		mod + "/transport/fastimport": {
			Internal: []string{
				mod + "/diff",
				mod + "/lib/opt",
				mod + "/lib/quote",
				mod + "/object",
				mod + "/object/multi",
				mod + "/object/notes",
				mod + "/object/pack",
				mod + "/object/signature",
				mod + "/reference",
				mod + "/revision",
			},
		},
		mod + "/transport/remotehelper": {
			Internal: []string{
				mod + "/credential",
				mod + "/lib/iobound",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/loose",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/object/signature",
				mod + "/pktline",
				mod + "/reference",
				mod + "/reference/reflog",
				mod + "/revision",
				mod + "/transport",
				mod + "/transport/fastimport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/transport/ssh": {
			Internal:   []string{mod + "/credential", mod + "/transport", mod + "/transport/urlpolicy"},
			ThirdParty: []string{"golang.org/x/crypto/ssh", "golang.org/x/crypto/ssh/agent"},
		},
		mod + "/transport/urlpolicy": {},
		mod + "/lfs/agent":           {},
		mod + "/lfs/ssh": {
			Internal: []string{
				mod + "/credential",
				mod + "/lfs",
				mod + "/lib/iobound",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/pktline",
				mod + "/transport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/lfs/http": {
			Internal: []string{
				mod + "/credential",
				mod + "/lfs",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/transport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/lfs": {
			Internal: []string{
				mod + "/credential",
				mod + "/lib/iobound",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/pattern",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/stores/lfs/mem": {
			Internal: []string{mod + "/lfs"},
		},
		mod + "/stores/lfs/fs": {
			Internal: []string{
				mod + "/lfs",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/transport/static": {
			Internal: []string{
				mod + "/credential",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/loose",
				mod + "/object/multi",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/reference",
				mod + "/reference/files",
				mod + "/transport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/gitdir": {
			Internal: []string{
				mod + "/config",
				mod + "/index",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/lib/opt",
				mod + "/merge/statefiles",
				mod + "/object",
				mod + "/object/gc",
				mod + "/object/midx",
				mod + "/object/multi",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/repack",
				mod + "/object/replace",
				mod + "/object/shallow",
				mod + "/object/translate",
				mod + "/pattern",
				mod + "/reference",
				mod + "/reference/files",
				mod + "/reference/partition",
				mod + "/reference/reflog",
				mod + "/reference/reftable",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/bitmap",
				mod + "/revision/commitgraph",
				mod + "/stores/index/file",
				mod + "/stores/object/commitgraph",
				mod + "/stores/object/loose",
				mod + "/stores/object/looseidx",
				mod + "/stores/object/midx",
				mod + "/stores/object/pack",
				mod + "/stores/object/shallow",
				mod + "/stores/reference/files",
				mod + "/stores/reference/reftable",
				mod + "/stores/worktree/fs",
				mod + "/transport",
				mod + "/transport/static",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
			},
		},
		mod + "/syntax/gitdate": {
			Internal: []string{mod + "/object"},
		},
		mod + "/host": {
			Internal: []string{
				mod + "/config",
				mod + "/credential",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/lib/opt",
				mod + "/lib/quote",
				mod + "/object",
			},
			ThirdParty: []string{"golang.org/x/sys/unix", "golang.org/x/sys/windows"},
		},
		mod + "/config/file": {
			Internal: []string{
				mod + "/config",
				mod + "/host",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/pattern/wildmatch",
			},
		},
		mod + "/config/repo": {
			Internal: []string{
				mod + "/config",
				mod + "/config/settings",
				mod + "/diff",
				mod + "/diff/content",
				mod + "/diff/lines",
				mod + "/diff/patch",
				mod + "/host",
				mod + "/index",
				mod + "/index/dirc",
				mod + "/lib/check",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/opt",
				mod + "/lib/quote",
				mod + "/lib/whitespace",
				mod + "/merge",
				mod + "/merge/text",
				mod + "/object",
				mod + "/object/loose",
				mod + "/object/notes",
				mod + "/object/pack",
				mod + "/object/pack/island",
				mod + "/object/promisor",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/policy/fsck",
				mod + "/policy/objpolicy",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/namespace",
				mod + "/reference/reflog",
				mod + "/reference/reftable",
				mod + "/regex",
				mod + "/repository",
				mod + "/revision",
				mod + "/revision/bitmap",
				mod + "/revision/blame",
				mod + "/revision/commitgraph",
				mod + "/revision/describe",
				mod + "/rules/attr",
				mod + "/rules/driver",
				mod + "/rules/filter",
				mod + "/rules/gitignore",
				mod + "/rules/mailmap",
				mod + "/rules/submodule",
				mod + "/syntax/gitdate",
				mod + "/syntax/pathspec",
				mod + "/syntax/refspec",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
				mod + "/worktree/filterproto",
			},
		},
		mod + "/config/stores": {
			Internal: []string{
				mod + "/config",
				mod + "/config/file",
				mod + "/config/repo",
				mod + "/gitdir",
				mod + "/host",
				mod + "/index",
				mod + "/lib/lockfile",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/pattern/wildmatch",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/repository",
				mod + "/revision/bitmap",
				mod + "/revision/commitgraph",
				mod + "/rules/attr",
				mod + "/rules/submodule",
				mod + "/stores/index/file",
				mod + "/stores/object/loose",
				mod + "/stores/object/pack",
				mod + "/stores/reference/files",
				mod + "/stores/reference/reftable",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/config/lfs": {
			Internal: []string{
				mod + "/config",
				mod + "/credential",
				mod + "/host",
				mod + "/index",
				mod + "/lfs",
				mod + "/lfs/http",
				mod + "/lfs/ssh",
				mod + "/lib/filetree",
				mod + "/lib/opt",
				mod + "/lib/quote",
				mod + "/object",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/reference",
				mod + "/revision",
				mod + "/transport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/config/settings": {
			Internal: []string{
				mod + "/config",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/reference",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/transport/urlpolicy",
			},
		},
		mod + "/config/remote": {
			Internal: []string{
				mod + "/config",
				mod + "/config/file",
				mod + "/config/repo",
				mod + "/config/settings",
				mod + "/config/stores",
				mod + "/credential",
				mod + "/gitdir",
				mod + "/host",
				mod + "/lib/check",
				mod + "/lib/filetree",
				mod + "/lib/fsio",
				mod + "/lib/lockfile",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/pack",
				mod + "/object/promisor",
				mod + "/object/shallow",
				mod + "/pattern/wildmatch",
				mod + "/policy/fsck",
				mod + "/policy/objpolicy",
				mod + "/policy/refpolicy",
				mod + "/reference",
				mod + "/reference/namespace",
				mod + "/repository",
				mod + "/revision",
				mod + "/rules/submodule",
				mod + "/stores/credential/file",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/transport/archive",
				mod + "/transport/remotehelper",
				mod + "/transport/ssh",
				mod + "/transport/static",
				mod + "/transport/urlpolicy",
			},
			ThirdParty: []string{"golang.org/x/crypto/ssh"},
		},
		mod: {
			Internal: []string{
				mod + "/config",
				mod + "/config/remote",
				mod + "/config/settings",
				mod + "/config/stores",
				mod + "/gitdir",
				mod + "/lib/opt",
				mod + "/object",
				mod + "/object/translate",
				mod + "/pattern",
				mod + "/pattern/wildmatch",
				mod + "/porcelain/clone",
				mod + "/porcelain/remote",
				mod + "/porcelain/submodule",
				mod + "/reference",
				mod + "/repository",
				mod + "/stores/worktree/fs",
				mod + "/syntax/refspec",
				mod + "/transport",
				mod + "/transport/urlpolicy",
				mod + "/worktree",
			},
		},
	}
	structural.ImportAllowlist(t, mod+"/...", allowlist)

	// Consumer-Owned Seams (Law 8): pattern, regex, revision, revision/describe, diff/content, diff/patch, config/settings, lfs, and transport stay free of concrete providers and inverted upper-tier edges.
	structural.NoImport(t, mod+"/pattern", mod+"/pattern/wildmatch")
	structural.NoImport(t, mod+"/regex", mod+"/regex/stdlib")
	structural.NoImport(t, mod+"/revision", mod+"/pattern/wildmatch")
	structural.NoImport(t, mod+"/revision/describe", mod+"/pattern/wildmatch")
	structural.NoImport(t, mod+"/diff/content", mod+"/pattern/wildmatch")
	structural.NoImport(t, mod+"/diff/patch", mod+"/pattern/wildmatch", mod+"/merge/...")
	structural.NoImport(t, mod+"/lfs", mod+"/diff", mod+"/index", mod+"/reference", mod+"/reference/...", mod+"/transport", mod+"/worktree", mod+"/worktree/...")
	structural.NoImport(t, mod+"/transport", mod+"/worktree", mod+"/worktree/...", mod+"/repository", mod+"/transport/static")
	structural.NoImport(t, mod+"/transport/fastimport", mod+"/worktree", mod+"/worktree/...", mod+"/repository")
	structural.NoImport(t, mod+"/transport/remotehelper", mod+"/worktree", mod+"/worktree/...", mod+"/repository")
	structural.NoImport(t, mod+"/porcelain/remote", mod+"/config/remote", mod+"/config/repo", mod+"/config/stores", mod+"/config/file", mod+"/config/lfs", mod+"/gitdir", mod+"/stores/...", mod+"/host", mod+"/host/...", "os/exec")
	structural.NoImport(t, mod+"/porcelain/grep", mod+"/config", mod+"/config/...", mod+"/gitdir", mod+"/stores/...", mod+"/host", mod+"/host/...")
	structural.NoImport(t, mod+"/porcelain/refs", mod+"/config/remote", mod+"/config/repo", mod+"/config/stores", mod+"/config/file", mod+"/config/lfs", mod+"/gitdir", mod+"/stores/...", mod+"/host", mod+"/host/...", "os/exec")
	structural.NoImport(t, mod+"/porcelain/worktree", mod+"/config/remote", mod+"/config/repo", mod+"/config/stores", mod+"/config/file", mod+"/config/lfs", mod+"/host", mod+"/host/...", "os/exec")
	structural.NoImport(t, mod+"/porcelain/stash", mod+"/config/remote", mod+"/config/repo", mod+"/config/stores", mod+"/config/file", mod+"/config/lfs", mod+"/host", mod+"/host/...", "os/exec")
	structural.NoImport(t, mod+"/config/settings", mod+"/config/remote", mod+"/config/repo", mod+"/config/stores", mod+"/config/file", mod+"/config/lfs", mod+"/gitdir", mod+"/stores/...", mod+"/host", mod+"/host/...", mod+"/porcelain/...", mod+"/worktree", mod+"/rules/submodule", "os/exec")
	structural.NoImport(t, mod+"/porcelain/diff", mod+"/regex/stdlib")
	structural.NoImport(t, mod+"/porcelain/log", mod+"/regex/stdlib")

	// Config translators never import porcelain workflows.
	structural.NoImport(t, mod+"/config", mod+"/porcelain/...")
	structural.NoImport(t, mod+"/config/...", mod+"/porcelain/...")

	// Tier 1 pure core domains/codecs/protocols/repository (derived from allowlist):
	// zero OS/filesystem, stores, gitdir, config, or Tier 3 imports.
	var tier1Pkgs []string
	var gitdirPkgs []string
	var tier3PolicySyntaxRulesPkgs []string
	var extraConfigPkgs []string
	for pkg := range allowlist {
		pkgRel := strings.TrimPrefix(pkg, mod+"/")
		if isTier1Package(pkgRel) {
			tier1Pkgs = append(tier1Pkgs, pkg)
		}
		if pkgRel == "gitdir" || strings.HasPrefix(pkgRel, "gitdir/") {
			gitdirPkgs = append(gitdirPkgs, pkg)
		}
		if strings.HasPrefix(pkgRel, "policy/") || strings.HasPrefix(pkgRel, "syntax/") || strings.HasPrefix(pkgRel, "rules/") {
			tier3PolicySyntaxRulesPkgs = append(tier3PolicySyntaxRulesPkgs, pkg)
		}
		if strings.HasPrefix(pkgRel, "config/") {
			extraConfigPkgs = append(extraConfigPkgs, pkg)
		}
	}
	slices.Sort(tier1Pkgs)
	slices.Sort(gitdirPkgs)
	slices.Sort(tier3PolicySyntaxRulesPkgs)
	slices.Sort(extraConfigPkgs)
	for _, tier1Pkg := range tier1Pkgs {
		forbidden := []string{
			"os/exec",
			mod + "/lib/fsio",
			mod + "/lib/lockfile",
			mod + "/lib/filetree",
			mod + "/stores/...",
			mod + "/gitdir",
			mod + "/gitdir/...",
			mod + "/config",
			mod + "/config/...",
			mod + "/policy/...",
			mod + "/syntax/...",
			mod + "/rules/...",
			mod + "/host",
			mod + "/host/...",
			mod + "/porcelain/...",
		}
		// Go's stdlib net/http, crypto/tls, and archive/zip transitively import
		// path/filepath; direct AST path/filepath imports remain banned across
		// every Tier 1 package in TestOracleAndTestBoundaryHygiene.
		switch tier1Pkg {
		case mod + "/transport", mod + "/transport/ssh", mod + "/transport/static", mod + "/transport/archive", mod + "/transport/remotehelper", mod + "/lfs", mod + "/lfs/ssh", mod + "/lfs/http":
		default:
			forbidden = append(forbidden, "path/filepath")
		}
		structural.NoImport(t, tier1Pkg, forbidden...)
	}

	for _, refPkg := range []string{
		mod + "/reference",
		mod + "/reference/...",
		mod + "/stores/reference/...",
	} {
		structural.NoImport(t, refPkg, mod+"/lib/check", mod+"/policy/...")
	}
	for _, idxPkg := range []string{
		mod + "/index",
		mod + "/index/...",
		mod + "/stores/index/...",
	} {
		structural.NoImport(t, idxPkg, mod+"/lib/check", mod+"/policy/...")
	}
	structural.NoImport(t, mod+"/reference/files", mod+"/reference/reflog")

	// Tier 2 stores/*: zero Tier 3, config/*, gitdir, or os/exec imports (direct
	// syscall ban enforced in TestOracleAndTestBoundaryHygiene), and zero cross-brick
	// imports between any two stores/* packages.
	structural.NoImport(t, mod+"/stores/...",
		"os/exec",
		mod+"/gitdir",
		mod+"/gitdir/...",
		mod+"/config",
		mod+"/config/...",
		mod+"/policy/...",
		mod+"/syntax/...",
		mod+"/rules/...",
		mod+"/host",
		mod+"/host/...",
		mod+"/porcelain/...",
	)
	var allStorePkgs []string
	for pkg := range allowlist {
		if strings.HasPrefix(pkg, mod+"/stores/") {
			allStorePkgs = append(allStorePkgs, pkg)
		}
	}
	slices.Sort(allStorePkgs)
	for _, storePkg := range allStorePkgs {
		var forbiddenSiblings []string
		for _, otherPkg := range allStorePkgs {
			if otherPkg == storePkg {
				continue
			}
			forbiddenSiblings = append(forbiddenSiblings, otherPkg)
		}
		if len(forbiddenSiblings) > 0 {
			structural.NoImport(t, storePkg, forbiddenSiblings...)
		}
	}

	for _, core := range []string{
		mod + "/config",
		mod + "/config/file",
		mod + "/config/repo",
		mod + "/config/settings",
		mod + "/credential",
		mod + "/diff",
		mod + "/diff/...",
		mod + "/host",
		mod + "/host/...",
		mod + "/index",
		mod + "/index/...",
		mod + "/lfs",
		mod + "/lfs/...",
		mod + "/lib/...",
		mod + "/merge/...",
		mod + "/pattern",
		mod + "/pattern/...",
		mod + "/pktline",
		mod + "/policy/...",
		mod + "/porcelain/archive",
		mod + "/porcelain/bisect",
		mod + "/porcelain/blame",
		mod + "/porcelain/describe",
		mod + "/porcelain/diff",
		mod + "/porcelain/grep",
		mod + "/porcelain/lfs",
		mod + "/porcelain/log",
		mod + "/porcelain/notes",
		mod + "/porcelain/patchmail",
		mod + "/porcelain/remote",
		mod + "/porcelain/replace",
		mod + "/porcelain/rerere",
		mod + "/regex",
		mod + "/regex/...",
		mod + "/repository",
		mod + "/repository/...",
		mod + "/revision",
		mod + "/revision/...",
		mod + "/rules/attr",
		mod + "/rules/driver",
		mod + "/rules/filter",
		mod + "/rules/gitignore",
		mod + "/rules/mailmap",
		mod + "/rules/submodule",
		mod + "/syntax/...",
		mod + "/transport/...",
		mod + "/worktree",
		mod + "/worktree/...",
		mod + "/object",
		mod + "/object/...",
		mod + "/reference",
		mod + "/reference/...",
	} {
		structural.NoImport(t, core, mod+"/stores/...", mod+"/gitdir", mod+"/gitdir/...")
	}

	// Pure config stays strictly on stdlib + lib/opt + pattern + regex + transport/urlpolicy.
	for _, pureCfg := range []string{mod + "/config"} {
		structural.NoImport(t, pureCfg,
			"os/exec",
			"path/filepath",
			"regexp",
			"regexp/syntax",
			mod+"/credential",
			mod+"/lib/base85",
			mod+"/lib/check",
			mod+"/lib/ewah",
			mod+"/lib/filetree",
			mod+"/lib/fsio",
			mod+"/lib/iobound",
			mod+"/lib/lockfile",
			mod+"/lib/quote",
			mod+"/lib/varint",
			mod+"/lib/whitespace",
			mod+"/lib/zlibstream",
			mod+"/object",
			mod+"/object/...",
			mod+"/reference",
			mod+"/reference/...",
			mod+"/index",
			mod+"/index/...",
			mod+"/lfs",
			mod+"/lfs/...",
			mod+"/diff",
			mod+"/diff/...",
			mod+"/merge/...",
			mod+"/pktline",
			mod+"/repository",
			mod+"/repository/...",
			mod+"/revision",
			mod+"/revision/...",
			mod+"/transport",
			mod+"/transport/archive",
			mod+"/transport/bundle",
			mod+"/transport/fastimport",
			mod+"/transport/remotehelper",
			mod+"/transport/ssh",
			mod+"/transport/static",
			mod+"/worktree",
			mod+"/worktree/...",
			mod+"/stores/...",
			mod+"/gitdir",
			mod+"/gitdir/...",
			mod+"/policy/...",
			mod+"/syntax/...",
			mod+"/rules/...",
			mod+"/host", mod+"/host/...",
			mod+"/porcelain/...",
		)
	}

	// Tier 2 gitdir (when added): zero Tier 3 or non-INI config/* imports.
	gitdirForbidden := append([]string{
		"os/exec",
		mod + "/policy/...",
		mod + "/syntax/...",
		mod + "/rules/...",
		mod + "/host", mod + "/host/...",
		mod + "/porcelain/...",
	}, extraConfigPkgs...)
	for _, gdPkg := range gitdirPkgs {
		structural.NoImport(t, gdPkg, gitdirForbidden...)
	}

	// Tier 3 policy/*, syntax/*, and rules/* stay free of gitdir, host/*, porcelain/*,
	// and config/* (except rules/submodule importing pure config directly, and
	// policy/fsck reaching pure config transitively via rules/submodule).
	for _, tier3Pkg := range tier3PolicySyntaxRulesPkgs {
		forbidden := []string{
			mod + "/gitdir",
			mod + "/gitdir/...",
			mod + "/host", mod + "/host/...",
			mod + "/porcelain/...",
		}
		if tier3Pkg == mod+"/rules/submodule" || tier3Pkg == mod+"/policy/fsck" {
			forbidden = append(forbidden, extraConfigPkgs...)
		} else {
			forbidden = append(forbidden, mod+"/config", mod+"/config/...")
		}
		structural.NoImport(t, tier3Pkg, forbidden...)
	}

	pureNonFSLibPkgs := []string{
		mod + "/lib/base85",
		mod + "/lib/check",
		mod + "/lib/ewah",
		mod + "/lib/iobound",
		mod + "/lib/opt",
		mod + "/lib/quote",
		mod + "/lib/varint",
		mod + "/lib/whitespace",
		mod + "/lib/zlibstream",
	}
	nonLibForbidden := []string{
		mod + "/config",
		mod + "/config/...",
		mod + "/credential",
		mod + "/diff",
		mod + "/diff/...",
		mod + "/gitdir",
		mod + "/gitdir/...",
		mod + "/host", mod + "/host/...",
		mod + "/index",
		mod + "/index/...",
		mod + "/lfs",
		mod + "/lfs/...",
		mod + "/internal/testoracle/...",
		mod + "/object",
		mod + "/object/...",
		mod + "/pattern",
		mod + "/pattern/...",
		mod + "/pktline",
		mod + "/policy/...",
		mod + "/porcelain/...",
		mod + "/reference",
		mod + "/reference/...",
		mod + "/regex",
		mod + "/regex/...",
		mod + "/repository",
		mod + "/repository/...",
		mod + "/revision",
		mod + "/revision/...",
		mod + "/rules/...",
		mod + "/stores/...",
		mod + "/syntax/...",
		mod + "/transport/...",
		mod + "/worktree",
		mod + "/worktree/...",
		mod + "/merge/...",
		"os/exec",
	}
	structural.NoImport(t, mod+"/lib/...", nonLibForbidden...)
	infraForbidden := append(slices.Clone(nonLibForbidden), pureNonFSLibPkgs...)
	for _, infra := range []string{
		mod + "/lib/fsio",
		mod + "/lib/lockfile",
		mod + "/lib/filetree",
	} {
		structural.NoImport(t, infra, infraForbidden...)
	}
	structural.NoImport(t, mod+"/lib/fsio", mod+"/lib/lockfile", mod+"/lib/filetree")
	structural.NoImport(t, mod+"/lib/lockfile", mod+"/lib/filetree")
	structural.NoImport(t, mod+"/lib/filetree", mod+"/lib/lockfile")

	purePkgs := append([]string{
		mod + "/config",
		mod + "/config/settings",
		mod + "/credential",
		mod + "/diff",
		mod + "/diff/...",
		mod + "/index",
		mod + "/index/dirc",
		mod + "/lfs/agent",
		mod + "/pattern",
		mod + "/pattern/wildmatch",
		mod + "/pktline",
		mod + "/policy/fsck",
		mod + "/policy/objpolicy",
		mod + "/policy/refpolicy",
		mod + "/porcelain/bisect",
		mod + "/porcelain/blame",
		mod + "/porcelain/describe",
		mod + "/porcelain/diff",
		mod + "/porcelain/grep",
		mod + "/porcelain/log",
		mod + "/porcelain/notes",
		mod + "/porcelain/patchmail",
		mod + "/regex",
		mod + "/regex/...",
		mod + "/repository",
		mod + "/revision",
		mod + "/revision/...",
		mod + "/rules/attr",
		mod + "/rules/driver",
		mod + "/rules/filter",
		mod + "/rules/gitignore",
		mod + "/rules/mailmap",
		mod + "/rules/submodule",
		mod + "/syntax/gitdate",
		mod + "/syntax/pathspec",
		mod + "/syntax/refspec",
		mod + "/syntax/revparse",
		mod + "/merge",
		mod + "/merge/statefiles",
		mod + "/merge/text",
		mod + "/transport/bundle",
		mod + "/transport/fastimport",
		mod + "/transport/urlpolicy",
		mod + "/worktree",
		mod + "/worktree/...",
		mod + "/object",
		mod + "/object/...",
		mod + "/reference",
		mod + "/reference/files",
		mod + "/reference/namespace",
		mod + "/reference/partition",
		mod + "/reference/reflog",
		mod + "/reference/reftable",
		mod + "/stores/index/mem",
		mod + "/stores/object/mem",
		mod + "/stores/reference/mem",
	}, pureNonFSLibPkgs...)
	for _, purePkg := range purePkgs {
		forbidden := []string{
			mod + "/lib/fsio",
			mod + "/lib/lockfile",
			mod + "/lib/filetree",
			"os/exec",
		}
		// config/settings imports transport (whose stdlib crypto/x509 transitively
		// imports path/filepath); direct AST path/filepath imports remain banned
		// across all pure packages in TestOracleAndTestBoundaryHygiene.
		if purePkg != mod+"/config/settings" {
			forbidden = append(forbidden, "path/filepath")
		}
		structural.NoImport(t, purePkg, forbidden...)
	}

	// Core regex contract, config, pack codec, pack.island rule compiler, and
	// diff packages stay free of Go's regexp engine; callers supply submatch
	// regex providers explicitly.
	structural.NoImport(t, mod+"/regex", "regexp", "regexp/syntax")
	structural.NoImport(t, mod+"/config", "regexp")
	structural.NoImport(t, mod+"/config/...", "regexp")
	structural.NoImport(t, mod+"/object/pack/...", "regexp")
	structural.NoImport(t, mod+"/object/signature/...", "net", "os/exec", "regexp")
	structural.NoImport(t, mod+"/diff", "regexp")
	structural.NoImport(t, mod+"/diff/...", "regexp")
	structural.NoImport(t, mod+"/revision", "regexp")
	structural.NoImport(t, mod+"/revision/...", "regexp")
	structural.NoImport(t, mod+"/revision", mod+"/index", mod+"/index/...", mod+"/worktree", mod+"/worktree/...")
	structural.NoImport(t, mod+"/syntax/revparse", mod+"/syntax/gitdate", "regexp", "regexp/syntax")
	structural.NoImport(t, mod+"/pktline", "regexp", "net", "os/exec")
	structural.NoImport(t, mod+"/worktree/filterproto", "regexp", "net", "os/exec")
}

// TestWildmatchStructuralContracts proves the standalone pattern and wildmatch
// byte matcher surfaces and their structural satisfaction of pattern.Matcher,
// pattern.SubtreeMatcher, and pattern.GlobCompiler.
func TestWildmatchStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-architecture-substitution", "REQ-pathspec-compiled-reuse", "REQ-pathspec-pruning-sound")

	structural.Implements[pattern.Matcher](t, (pattern.Func)(nil))
	structural.Implements[pattern.Matcher](t, (*wildmatch.Pattern)(nil))
	structural.Implements[pattern.SubtreeMatcher](t, (*wildmatch.Pattern)(nil))
	structural.Implements[pattern.GlobCompiler](t, (pattern.GlobCompilerFunc)(nil))
	structural.Implements[pattern.GlobCompiler](t, wildmatch.Compiler())
	structural.ExportedData[pattern.GlobOptions](t,
		structural.FieldOf[bool]("Pathname"),
		structural.FieldOf[bool]("CaseFold"),
	)
	structural.FunctionSignature[func() pattern.GlobCompiler](t, wildmatch.Compiler)
	structural.FunctionSignature[func(string, wildmatch.Options) *wildmatch.Pattern](t, wildmatch.Compile)
	structural.FunctionSignature[func(string) bool](t, (*wildmatch.Pattern)(nil).Match)
	structural.FunctionSignature[func(string) bool](t, (*wildmatch.Pattern)(nil).CanMatchInSubtree)
	structural.FunctionSignature[func(string, string, wildmatch.Options) bool](t, wildmatch.Match)
	structural.ExportedData[wildmatch.Options](t,
		structural.FieldOf[bool]("Pathname"),
		structural.FieldOf[bool]("CaseFold"),
	)
	assertComparableType[pattern.PatternDecision]()
	structural.Implements[pattern.PathPatternMatcher](t, (pattern.PathPatternMatcherFunc)(nil))
	structural.Implements[pattern.PathPatternMatcher](t, (*wildmatch.PathPatternList)(nil))
	structural.Implements[pattern.PathPatternParser](t, (pattern.PathPatternParserFunc)(nil))
	structural.FunctionSignature[func(wildmatch.PathPatternOptions) pattern.PathPatternParser](t, wildmatch.PathPatternParser)
	structural.ExportedData[wildmatch.PathPatternOptions](t,
		structural.FieldOf[string]("BasePrefix"),
		structural.FieldOf[bool]("CaseFold"),
	)
	structural.FunctionSignature[func([]byte) bool](t, wildmatch.ExceedsMaxPatternSize)
	structural.FunctionSignature[func([]byte, wildmatch.PathPatternOptions) *wildmatch.PathPatternList](t, wildmatch.ParsePathPatterns)
	structural.FunctionSignature[func(string, bool) pattern.PatternDecision](t, (*wildmatch.PathPatternList)(nil).Match)
	structural.FunctionSignature[func(string, bool) bool](t, (*wildmatch.PathPatternList)(nil).StepDir)
	structural.FunctionSignature[func(string, bool) bool](t, (*wildmatch.PathPatternList)(nil).MatchSparsePath)
}

// TestConfigStructuralContracts proves the pure L1 config value sources,
// structured key constructors, lossless CST / value editors, open
// conditional-include / pattern capability seams, and lockfile-backed file
// contracts.
func TestConfigStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-config-sources",
		"REQ-config-repository-sources",
		"REQ-config-core",
		"REQ-config-key-value",
		"REQ-config-typed-options",
		"REQ-config-expiry-shared",
		"REQ-config-edit-lock",
		"REQ-config-readonly",
		"REQ-config-blob-readonly",
		"REQ-config-file-read",
		"REQ-config-include-boundary",
		"REQ-config-protected-includes",
		"REQ-config-edit-includes",
		"REQ-config-edit-guarantee",
		"REQ-config-edit-abandon",
	)

	structural.FunctionSignature[func(string, string, string) (config.Key, error)](t, config.NewKey)
	structural.FunctionSignature[func(string, string) (config.Key, error)](t, config.NewKeyWithEmptySubsection)
	structural.FunctionSignature[func(string, string) (config.SectionKey, error)](t, config.NewSection)
	structural.FunctionSignature[func(string) (config.SectionKey, error)](t, config.NewSectionWithEmptySubsection)
	structural.FunctionSignature[func(config.Key) bool](t, config.IsProtectedKey)
	structural.FunctionSignature[func(config.View, config.Key, config.ValueSelector) (config.Entry, bool, []config.SkipRecord, error)](t, config.LookupEffective)
	structural.FunctionSignature[func(config.View, config.Key, config.ValueSelector) ([]config.Entry, []config.SkipRecord, error)](t, config.LookupAllEffective)
	structural.FunctionSignature[func([]byte, config.Origin) (config.Source, error)](t, config.Parse)
	structural.FunctionSignature[func([]byte, config.Origin, config.EditOp) ([]byte, error)](t, config.EditBytes)
	structural.FunctionSignature[func(config.Source, config.EditOp) (config.Source, error)](t, config.EditValueSource)
	structural.FunctionSignature[func(context.Context, config.Source, config.EditOp) (config.Source, error)](t, config.EditValueSourceContext)
	structural.FunctionSignature[func(...config.Source) (config.View, error)](t, config.NewView)
	structural.FunctionSignature[func(context.Context, []config.Source, config.IncludeLoader, config.ConditionEvaluator, config.PathContext) (config.View, error)](t, config.ExpandView)
	structural.FunctionSignature[func(context.Context, []config.Source, config.IncludeLoader, config.StandardConditionContext) (config.View, error)](t, config.ExpandProtectedView)
	structural.FunctionSignature[func(config.StandardConditionContext) config.ConditionEvaluator](t, config.StandardConditions)
	structural.FunctionSignature[func(string) (urlpolicy.NormalizedURL, error)](t, config.NormalizeURL)
	structural.FunctionSignature[func(urlpolicy.NormalizedURL, urlpolicy.NormalizedURL) (urlpolicy.URLMatch, bool)](t, config.MatchURL)
	structural.FunctionSignature[func([]config.Entry, config.Key, string) (config.Entry, bool, error)](t, config.LookupURL)
	structural.FunctionSignature[func([]config.Entry, string, string) ([]config.Entry, error)](t, config.LookupURLSection)
	structural.FunctionSignature[func(string, time.Time) (gitdate.ExpiryCutoff, error)](t, gitdate.ParseExpiryDate)
	structural.FunctionSignature[func(string, time.Time) (int64, error)](t, gitdate.ParseApproxidate)
	structural.FunctionSignature[func(time.Time) gitdate.DateParser](t, gitdate.NewDateParser)
	structural.Implements[revparse.DateParser](t, gitdate.NewDateParser(time.Time{}))
	structural.FunctionSignature[func(string, time.Time) (object.RecordedTime, error)](t, gitdate.ParseDate)
	structural.FunctionSignature[func() int64](t, (gitdate.ExpiryCutoff{}).WorktreePruneUnix)
	structural.FunctionSignature[func() time.Time](t, (gitdate.ExpiryCutoff{}).WorktreePruneTime)
	structural.FunctionSignature[func(string) string](t, repo.SanitizeIdentityField)
	structural.Implements[regex.Compiler](t, (regex.CompilerFunc)(nil))
	structural.FunctionSignature[func(regexstdlib.Options) regex.Compiler](t, regexstdlib.NewCompiler)
	structural.FunctionSignature[func() regex.Compiler](t, regex.NewFixedCompiler)
	structural.FunctionSignature[func(bool, func(context.Context, string) (bool, error)) regex.Matcher](t, regex.NewBooleanMatcher)
	structural.Implements[config.ConditionEvaluator](t, (config.ConditionEvaluatorFunc)(nil))
	structural.Implements[config.IncludeLoader](t, (config.IncludeLoaderFunc)(nil))
	structural.ExportedData[config.SkipRecord](t,
		structural.FieldOf[config.Origin]("Origin"),
		structural.FieldOf[string]("RequestedPath"),
		structural.FieldOf[string]("ResolvedPath"),
		structural.FieldOf[config.SkipReason]("Reason"),
	)
	structural.ExportedData[config.IncludeLoadResult](t,
		structural.FieldOf[[]byte]("Raw"),
		structural.FieldOf[[]config.Entry]("Entries"),
		structural.FieldOf[string]("ResolvedPath"),
		structural.FieldOf[bool]("Permitted"),
		structural.FieldOf[bool]("Found"),
	)
	structural.FunctionSignature[func(config.EditOp) error](t, config.ValidateEditOp)
	structural.FunctionSignature[func(config.Source, config.EditOp) (config.Source, error)](t, config.EditValueSource)
	structural.FunctionSignature[func(context.Context, config.Source, config.EditOp) (config.Source, error)](t, config.EditValueSourceContext)
	structural.Implements[config.SourceLoader](t, (*config.MemStore)(nil))
	structural.Implements[config.Editor](t, (*config.MemStore)(nil))
	structural.Implements[config.SourceLoader](t, (*cfgfile.ScopedFileStore)(nil))
	structural.Implements[config.Editor](t, (*cfgfile.ScopedFileStore)(nil))
	structural.ExportedData[config.EditOp](t,
		structural.FieldOf[config.EditKind]("Kind"),
		structural.FieldOf[config.Key]("Key"),
		structural.FieldOf[string]("Value"),
		structural.FieldOf[bool]("Valueless"),
		structural.FieldOf[config.ValueSelector]("Selector"),
		structural.FieldOf[opt.Val[string]]("Comment"),
		structural.FieldOf[config.SectionKey]("OldSection"),
		structural.FieldOf[config.SectionKey]("NewSection"),
		structural.FieldOf[string]("RawSection"),
		structural.FieldOf[string]("RawName"),
	)
	structural.FunctionSignature[func(context.Context, string, config.Scope, bool) (config.Source, bool, error)](t, cfgfile.Load)
	structural.FunctionSignature[func(context.Context, filetree.Opener, string, string, config.Scope, bool) (config.Source, bool, error)](t, cfgfile.LoadTreeFile)
	structural.FunctionSignature[func(context.Context, string, cfgfile.EditOptions, ...config.EditOp) (bool, error)](t, cfgfile.EditFile)
	structural.FunctionSignature[func(context.Context, filetree.Tree, string, string, cfgfile.EditOptions, ...config.EditOp) (bool, error)](t, cfgfile.EditTreeFile)
	structural.FunctionSignature[func(cfgfile.TargetOptions) (string, error)](t, cfgfile.SelectLocalTarget)
	structural.FunctionSignature[func(cfgfile.TargetOptions) (string, error)](t, cfgfile.SelectWorktreeTarget)
	structural.FunctionSignature[func(string) func() (string, bool)](t, cfgfile.GitDirHEADBranch)
	structural.FunctionSignature[func(string, string) cfgfile.IncludeAuthorizer](t, cfgfile.AllowRepoDirs)
	structural.FunctionSignature[func(cfgfile.IncludeAuthorizer) config.HostFileReader](t, cfgfile.NewHostFileReader)
	structural.FunctionSignature[func(filetree.Reader) config.HostFileReader](t, cfgfile.NewTreeHostFileReader)
	structural.FunctionSignature[func(context.Context, config.Scope, string, cfgfile.BlobSourceResolver) (config.Source, error)](t, cfgfile.LoadBlobSource)
	structural.FunctionSignature[func(host.DiscoveryEnv, gitdir.TrustFunc) gitdir.DiscoverOptions](t, cfgstores.DiscoverOptionsFromEnv)
	assertComparableType[cfgfile.EditOptions]()
	structural.ExportedData[cfgfile.EditOptions](t,
		structural.FieldOf[config.Scope]("Scope"),
		structural.FieldOf[time.Duration]("WaitBound"),
		structural.FieldOf[bool]("LockfilePID"),
		structural.FieldOf[int]("PID"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[os.FileMode]("BaseMode"),
		structural.FieldOf[bool]("CreateParents"),
	)
}

// TestHostStructuralContracts proves the host-environment isolation,
// explicit profile construction, and pure typed Go translation seams in
// host/* and config/* (REQ-host-*, REQ-config-*).
func TestHostStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-host-nothing-ambient",
		"REQ-host-no-default",
		"REQ-host-core-resolved",
		"REQ-host-immutable",
		"REQ-host-no-import-state",
		"REQ-host-program-permission",
		"REQ-host-no-silent-skip",
		"REQ-host-own-function",
		"REQ-host-trust-exact",
		"REQ-host-like-git-variables",
		"REQ-host-truthful",
		"REQ-config-isolated-reads",
		"REQ-repository-ref-hook-native-units",
		"REQ-object-walk-depth",
		"REQ-replace-disable",
	)

	structural.FunctionSignature[func(host.EnvironmentOptions) host.Environment](t, host.NewEnvironment)
	structural.FunctionSignature[func(context.Context, host.Environment, string) ([]string, []string, error)](t, host.ParseCeilingDirectories)
	structural.FunctionSignature[func(context.Context, host.Environment) (host.DiscoveryEnv, error)](t, host.ResolveDiscoveryEnv)
	structural.ExportedData[host.DiscoveryEnv](t,
		structural.FieldOf[string]("GitDir"),
		structural.FieldOf[bool]("HasGitDir"),
		structural.FieldOf[string]("WorktreeDir"),
		structural.FieldOf[bool]("HasWorktreeDir"),
		structural.FieldOf[string]("CommonDir"),
		structural.FieldOf[bool]("HasCommonDir"),
		structural.FieldOf[string]("ObjectsDir"),
		structural.FieldOf[bool]("HasObjectsDir"),
		structural.FieldOf[[]string]("CeilingDirs"),
		structural.FieldOf[[]string]("LiteralCeilingDirs"),
		structural.FieldOf[bool]("AcrossFilesystem"),
		structural.FieldOf[bool]("NoImplicitWorktree"),
		structural.FieldOf[string]("RefBackend"),
		structural.FieldOf[bool]("HasRefBackend"),
	)
	structural.FunctionSignature[func(cfgfile.IsolatedOptions) cfgfile.Profile](t, cfgfile.IsolatedProfile)
	structural.FunctionSignature[func(cfgfile.LikeGitOptions) cfgfile.Profile](t, cfgfile.LikeGitProfile)
	structural.FunctionSignature[func(context.Context, host.Environment, string) ([]config.Source, error)](t, cfgfile.LoadAmbientSources)
	structural.FunctionSignature[func(context.Context, cfgfile.Profile, cfgfile.RepositorySourceOptions) (*config.View, error)](t, cfgfile.LoadRepositoryView)
	structural.FunctionSignature[func(context.Context, cfgfile.Profile) (*config.View, error)](t, cfgfile.LoadProtectedView)
	structural.FunctionSignature[func(host.TrustChecker) gitdir.TrustFunc](t, cfgstores.AdaptTrustChecker)
	structural.FunctionSignature[func(context.Context, host.Environment, *config.View) (gitdir.DiscoverOptions, error)](t, cfgstores.TranslateDiscoverOptions)
	structural.FunctionSignature[func(context.Context, *config.View, host.Environment, lockfile.PIDLockOptions) (gitdir.OpenOptions, error)](t, cfgstores.TranslateOpenOptions)
	structural.FunctionSignature[func(context.Context, *config.View, host.Environment, lockfile.PIDLockOptions, cfgstores.InitFormatOverrides) (gitdir.InitOptions, []cfgstores.InitConfigWarning, error)](t, cfgstores.TranslateInitOptions)
	structural.ExportedData[cfgstores.InitConfigWarning](t,
		structural.FieldOf[config.Key]("Key"),
		structural.FieldOf[config.Origin]("Origin"),
		structural.FieldOf[string]("Value"),
	)
	structural.ExportedData[cfgstores.InitFormatOverrides](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[gitdir.RefBackend]("RefBackend"),
		structural.FieldOf[opt.Val[string]]("RefStoragePayload"),
		structural.FieldOf[opt.Toggle]("SubmodulePathConfig"),
		structural.FieldOf[reference.Name]("InitialBranch"),
	)
	structural.FunctionSignature[func(context.Context, *config.View, host.Environment, string) (string, error)](t, cfgstores.ResolveHooksDir)
	structural.FunctionSignature[func() cfgstores.RefTransactionHookOptions](t, cfgstores.DefaultRefTransactionHookOptions)
	structural.FunctionSignature[func(host.ProgramAuthorizer, host.ProgramRunner, cfgstores.RefTransactionHookOptions) reference.TransactionHook](t, cfgstores.NewRefTransactionHook)
	structural.ExportedData[cfgstores.RefTransactionHookOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[string]("HooksDir"),
		structural.FieldOf[string]("WorkingDir"),
		structural.FieldOf[[]string]("Env"),
		structural.FieldOf[config.Origin]("Origin"),
		structural.FieldOf[bool]("NativeUnits"),
	)
	structural.Implements[reference.TransactionAuthorizer](t, cfgstores.NewRefTransactionHook(nil, nil, cfgstores.RefTransactionHookOptions{}))
	structural.FunctionSignature[func(repo.LikeGitIdentityOptions) repo.IdentityResolver](t, repo.LikeGitIdentityResolver)
	structural.FunctionSignature[func(opt.Val[object.Identity], host.Clock) repo.IdentityResolver](t, repo.StaticIdentityResolver)
	structural.FunctionSignature[func(*config.View, object.Clock, lockfile.PIDLockOptions) (cfgstores.ObjectStoreBundle, error)](t, cfgstores.TranslateObjectStoreOptions)
	structural.ExportedData[cfgstores.ObjectStoreBundle](t,
		structural.FieldOf[objloose.Options]("Loose"),
		structural.FieldOf[objpack.Options]("Pack"),
		structural.FieldOf[gitdir.ObjectOptions]("GitDir"),
		structural.FieldOf[repo.DurabilitySettings]("Durability"),
		structural.FieldOf[repo.ObjectCreationMode]("CreationMode"),
		structural.FieldOf[repo.PackMemoryLimits]("Memory"),
		structural.FieldOf[repo.PackIndexVersionChoice]("IndexChoice"),
		structural.FieldOf[repo.PackIslandConfig]("Islands"),
		structural.FieldOf[repo.CommitGraphConfig]("CommitGraph"),
		structural.FieldOf[repo.BitmapReadConfig]("BitmapRead"),
		structural.FieldOf[bool]("MultiPackIndex"),
	)
	structural.FunctionSignature[func(*config.View, host.Environment, bool) (bool, error)](t, cfgstores.ResolveUseReplacements)
	structural.FunctionSignature[func(gitdir.OpenOptions, *config.View, host.Environment, bool) (gitdir.OpenOptions, error)](t, cfgstores.ApplyReplacementConfig)
	structural.FunctionSignature[func(*config.View) (bool, *config.Origin, error)](t, repo.TranslateMultiPackIndex)
	structural.FunctionSignature[func(*config.View) (bool, *config.Origin, error)](t, repo.TranslateUseReplaceRefs)
	structural.FunctionSignature[func() repo.ObjectWalkConfig](t, repo.DefaultObjectWalkConfig)
	structural.FunctionSignature[func(*config.View) (repo.ObjectWalkConfig, error)](t, repo.TranslateObjectWalkConfig)
	assertExportedStructWithMethods[repo.ObjectWalkConfig](t,
		[]string{"ApplyTo"},
		structural.FieldOf[int]("MaxTreeDepth"),
		structural.FieldOf[bool]("UseSparse"),
	)
	structural.FunctionSignature[func(*config.View) (repo.PackIslandConfig, error)](t, repo.TranslatePackIslands)
	structural.ExportedData[repo.PackIslandConfig](t,
		structural.FieldOf[[]island.Rule]("Rules"),
		structural.FieldOf[string]("CoreIsland"),
		structural.FieldOf[bool]("HasCoreIsland"),
	)
	structural.FunctionSignature[func(*config.View, time.Time) (repo.GCExpirySettings, error)](t, repo.TranslateGCExpiry)
	structural.FunctionSignature[func(*config.View, time.Time) (repo.ReflogExpirySchedule, error)](t, repo.TranslateReflogExpiry)
	structural.FunctionSignature[func(string) (check.Severity, bool)](t, repo.ParseFsckSeverity)
	structural.FunctionSignature[func(*config.View, host.Clock, int) (reffiles.Options, refreftable.Options, error)](t, cfgstores.TranslateReferenceStoreOptions)
	structural.FunctionSignature[func() (int, string)](t, host.PIDLockIdentity)
	structural.FunctionSignature[func(int) bool](t, lockfile.DefaultPIDAlive)
	structural.FunctionSignature[func() lockfile.PIDLockOptions](t, host.PIDLockOptions)
	structural.FunctionSignature[func() lockfile.PIDLockOptions](t, (host.Environment{}).PIDLockOptions)
	structural.FunctionSignature[func() lockfile.PIDLockOptions](t, (cfgfile.Profile{}).PIDLockOptions)
	structural.FunctionSignature[func() object.Clock](t, (host.Environment{}).ObjectClock)
	structural.FunctionSignature[func() object.Clock](t, (cfgfile.Profile{}).ObjectClock)
	structural.FunctionSignature[func() host.ProgramRunner](t, host.RefuseProgramRunner)
	structural.FunctionSignature[func() host.ProgramStreamer](t, host.RefuseProgramStreamer)
	structural.FunctionSignature[func() host.ProgramStreamer](t, host.ExecProgramStreamer)
	structural.FunctionSignature[func(string, string) string](t, host.ExpandPercentPath)
	structural.FunctionSignature[func(string, string, ...string) (string, []string)](t, host.PrepareShellCommand)
	structural.FunctionSignature[func(context.Context, bool, func(context.Context) (host.RunningProgram, error), host.ProgramRequest, host.ProgramAuthorizer, host.ProgramStreamer) (host.RunningProgram, bool, error)](t, host.StartOrSkipProgram)
	structural.FunctionSignature[func() bool](t, (*host.ProgramRefusedError)(nil).IsProgramRefusal)
	structural.Implements[host.TrustChecker](t, (host.TrustCheckerFunc)(nil))
	structural.Implements[host.ProgramAuthorizer](t, (host.ProgramAuthorizerFunc)(nil))
	structural.Implements[host.ProgramRunner](t, (host.ProgramRunnerFunc)(nil))
	structural.Implements[host.ProgramStreamer](t, (host.ProgramStreamerFunc)(nil))
	structural.Implements[repo.IdentityResolver](t, (repo.IdentityResolverFunc)(nil))

	// No core domain, codec, decorator, policy, syntax, rules, or store-brick package imports host.
	for _, pkg := range []string{
		mod + "/config",
		mod + "/credential",
		mod + "/diff",
		mod + "/diff/...",
		mod + "/index",
		mod + "/index/...",
		mod + "/lfs",
		mod + "/lfs/...",
		mod + "/lib/...",
		mod + "/merge/...",
		mod + "/pattern",
		mod + "/pattern/...",
		mod + "/pktline",
		mod + "/policy/...",
		mod + "/porcelain/archive",
		mod + "/porcelain/bisect",
		mod + "/porcelain/blame",
		mod + "/porcelain/describe",
		mod + "/porcelain/diff",
		mod + "/porcelain/grep",
		mod + "/porcelain/log",
		mod + "/porcelain/notes",
		mod + "/porcelain/patchmail",
		mod + "/porcelain/remote",
		mod + "/porcelain/replace",
		mod + "/porcelain/rerere",
		mod + "/regex",
		mod + "/regex/...",
		mod + "/repository",
		mod + "/repository/...",
		mod + "/revision",
		mod + "/revision/...",
		mod + "/rules/attr",
		mod + "/rules/driver",
		mod + "/rules/filter",
		mod + "/rules/gitignore",
		mod + "/rules/mailmap",
		mod + "/rules/submodule",
		mod + "/syntax/...",
		mod + "/transport/...",
		mod + "/worktree",
		mod + "/worktree/...",
		mod + "/object",
		mod + "/object/...",
		mod + "/reference",
		mod + "/reference/...",
		mod + "/stores/...",
		mod + "/internal/testoracle/...",
	} {
		structural.NoImport(t, pkg, mod+"/host", mod+"/host/...")
	}

	// Only config/* and host/* import config; all other core domain, codec,
	// policy, syntax, rules, and store-brick packages accept pure typed Go options.
	for _, pkg := range []string{
		mod + "/credential",
		mod + "/diff",
		mod + "/diff/...",
		mod + "/index",
		mod + "/index/...",
		mod + "/lfs",
		mod + "/lfs/...",
		mod + "/lib/...",
		mod + "/merge/...",
		mod + "/pattern",
		mod + "/pattern/...",
		mod + "/pktline",
		mod + "/policy/objpolicy",
		mod + "/policy/refpolicy",
		mod + "/porcelain/archive",
		mod + "/porcelain/bisect",
		mod + "/porcelain/blame",
		mod + "/porcelain/describe",
		mod + "/porcelain/grep",
		mod + "/porcelain/log",
		mod + "/porcelain/notes",
		mod + "/porcelain/patchmail",
		mod + "/porcelain/replace",
		mod + "/porcelain/rerere",
		mod + "/regex",
		mod + "/regex/...",
		mod + "/repository",
		mod + "/repository/...",
		mod + "/revision",
		mod + "/revision/...",
		mod + "/rules/attr",
		mod + "/rules/driver",
		mod + "/rules/filter",
		mod + "/rules/gitignore",
		mod + "/rules/mailmap",
		mod + "/syntax/...",
		mod + "/transport/...",
		mod + "/worktree",
		mod + "/worktree/...",
		mod + "/object",
		mod + "/object/...",
		mod + "/reference",
		mod + "/reference/...",
		mod + "/stores/credential/...",
		mod + "/stores/index/...",
		mod + "/stores/object/...",
		mod + "/stores/reference/...",
		mod + "/stores/lfs/...",
		mod + "/stores/worktree/...",
		mod + "/internal/testoracle/...",
	} {
		structural.NoImport(t, pkg, mod+"/config", mod+"/config/...")
	}
	for _, submodOrFsck := range []string{mod + "/rules/submodule", mod + "/policy/fsck", mod + "/porcelain/diff", mod + "/porcelain/maintenance", mod + "/porcelain/remote"} {
		structural.NoImport(t, submodOrFsck,
			mod+"/config/file",
			mod+"/config/lfs",
			mod+"/config/remote",
			mod+"/config/repo",
		)
	}
}

// TestL0WireAndRuleStructuralContracts proves the standalone Tier 0 wire, check,
// whitespace, quoting, and pattern primitives alongside L0/L1 attribute,
// lockfile, and confined-filetree contracts.
func TestL0WireAndRuleStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-varint",
		"REQ-reftable-varint",
		"REQ-patch-quoting",
		"REQ-patch-base85",
		"REQ-patch-binary-compression",
		"REQ-patch-check-inputs",
		"REQ-tree-compare-search-needle",
	)

	structural.FunctionSignature[func(uint64) int](t, varint.Len)
	structural.FunctionSignature[func([]byte, uint64) []byte](t, varint.Append)
	structural.FunctionSignature[func(uint64) []byte](t, varint.Encode)
	structural.FunctionSignature[func([]byte) (uint64, int, error)](t, varint.Decode)
	structural.FunctionSignature[func([]byte, io.ByteReader) (uint64, []byte, error)](t, varint.AppendRead)
	structural.FunctionSignature[func(io.ByteReader) (uint64, int, error)](t, varint.Read)

	structural.FunctionSignature[func(string, bool) bool](t, quote.NeedsCStyle)
	structural.FunctionSignature[func(string, bool) string](t, quote.CStyleBody)
	structural.FunctionSignature[func(string, bool) string](t, quote.CStyle)
	structural.FunctionSignature[func(string, bool) string](t, quote.CStyleAlways)
	structural.FunctionSignature[func(string, string, bool) string](t, quote.TwoCStyle)
	structural.FunctionSignature[func(string) (string, string, error)](t, quote.UnquoteCStyle)
	structural.FunctionSignature[func(string) string](t, quote.SQQuote)
	structural.FunctionSignature[func(string) string](t, quote.SQQuotePretty)
	structural.FunctionSignature[func([]string) string](t, quote.SQQuoteArgvPretty)
	structural.FunctionSignature[func(string) (string, string, error)](t, quote.SQDequoteStep)
	structural.FunctionSignature[func(string) (string, error)](t, quote.SQDequote)
	structural.FunctionSignature[func(string) ([]string, error)](t, quote.SQDequoteSplit)
	structural.FunctionSignature[func(string) string](t, quote.BasicRegexQuote)

	structural.FunctionSignature[func([]byte) string](t, base85.EncodeChunk)
	structural.FunctionSignature[func(string, int) ([]byte, error)](t, base85.DecodeChunk)
	structural.FunctionSignature[func([]byte) (string, error)](t, base85.EncodeLine)
	structural.FunctionSignature[func(string) ([]byte, error)](t, base85.DecodeLine)
	structural.FunctionSignature[func([]byte) string](t, base85.FormatLines)
	structural.FunctionSignature[func([]string) ([]byte, error)](t, base85.ParseLines)

	structural.FunctionSignature[func(int) error](t, zlibstream.ValidateLevel)
	structural.FunctionSignature[func([2]byte) error](t, zlibstream.ValidateHeaderNoDict)
	structural.FunctionSignature[func(io.Reader, bool) (*zlibstream.Stream, error)](t, zlibstream.Open)
	structural.FunctionSignature[func(io.ByteReader, bool) (*zlibstream.Stream, error)](t, zlibstream.OpenByteReader)
	structural.FunctionSignature[func() error](t, (*zlibstream.Stream)(nil).VerifyNoTrailingBytes)
	structural.FunctionSignature[func(io.Reader, uint64, bool) ([]byte, []byte, error)](t, zlibstream.InflateExact)
	structural.FunctionSignature[func(io.ByteReader, uint64, bool) ([]byte, []byte, error)](t, zlibstream.InflateByteReaderExact)
	structural.FunctionSignature[func([]byte, uint64) ([]byte, error)](t, zlibstream.InflateBytesExact)
	structural.FunctionSignature[func(io.Writer) *zlibstream.Writer](t, zlibstream.NewWriter)
	structural.FunctionSignature[func(io.Writer, int) (*zlibstream.Writer, error)](t, zlibstream.NewWriterLevel)
	structural.FunctionSignature[func() error](t, (*zlibstream.Writer)(nil).Flush)
	structural.Implements[io.WriteCloser](t, (*zlibstream.Writer)(nil))
	structural.FunctionSignature[func([]byte, int) ([]byte, error)](t, zlibstream.Deflate)

	structural.FunctionSignature[func(map[check.ID]check.Severity) (*check.Catalog, error)](t, check.NewCatalog)
	structural.FunctionSignature[func(...*check.Catalog) (*check.Catalog, error)](t, check.MergeCatalogs)
	structural.FunctionSignature[func(*check.Catalog, check.Policy, func(check.ID) (check.Severity, bool)) (check.ResolvedPolicy, error)](t, check.Resolve)
	structural.FunctionSignature[func(*check.Catalog, check.Policy, func(check.ID) (check.Severity, bool)) error](t, check.Validate)
	structural.FunctionSignature[func() check.Policy](t, (check.Policy{}).Clone)
	structural.FunctionSignature[func(check.ID) (check.Severity, check.Severity)](t, (check.ResolvedPolicy{}).EffectiveSeverity)

	structural.Implements[attr.Reader](t, (attr.ReaderFunc)(nil))
	structural.FunctionSignature[func(string) bool](t, attr.IsValidName)
	structural.FunctionSignature[func() attr.Reader](t, attr.EmptyReader)
	structural.FunctionSignature[func(map[string]map[string]attr.State) attr.Reader](t, attr.MapReader)
	structural.FunctionSignature[func(context.Context, attr.Reader, string, ...string) ([]attr.State, error)](t, attr.Check)
	structural.FunctionSignature[func(context.Context, attr.Reader, string, string) (attr.State, error)](t, attr.QueryOptional)

	structural.FunctionSignature[func() whitespace.Rule](t, whitespace.DefaultRule)
	structural.FunctionSignature[func() whitespace.Flag](t, whitespace.AllSetFlags)
	structural.FunctionSignature[func(whitespace.Rule) error](t, whitespace.ValidateRule)
	structural.FunctionSignature[func(string) (whitespace.Rule, error)](t, whitespace.ParseRule)
	structural.FunctionSignature[func(string, whitespace.Rule) (whitespace.Flag, []whitespace.ViolationSpan)](t, whitespace.CheckLine)
	structural.FunctionSignature[func([]byte) bool](t, whitespace.IsBlankLine)
	structural.FunctionSignature[func([]byte) int](t, whitespace.CountTrailingBlankLines)
	structural.FunctionSignature[func([]byte, []byte) int](t, whitespace.FirstAddedBlankAtEOF)
	structural.FunctionSignature[func(string, whitespace.Rule) (string, bool)](t, whitespace.FixLine)

	structural.FunctionSignature[func(fsio.SharedPerm, os.FileMode, bool) os.FileMode](t, fsio.CalcSharedPerm)
	structural.FunctionSignature[func(string, fsio.SharedPerm) error](t, fsio.ChmodCreatedDir)
	structural.FunctionSignature[func(string, string, os.FileMode) (*os.File, error)](t, fsio.CreateTempFile)
	structural.FunctionSignature[func(string, fsio.SharedPerm) error](t, fsio.EnsureDir)
	structural.FunctionSignature[func(string, []byte, os.FileMode) error](t, fsio.WriteFileNoFollow)
	structural.FunctionSignature[func(string) (os.FileInfo, []byte, error)](t, fsio.ReadRegular)
	structural.FunctionSignature[func(string) (os.FileInfo, []byte, error)](t, fsio.ReadRegularNoFollow)
	structural.FunctionSignature[func(string) (os.FileInfo, []byte, fsio.FileStamp, error)](t, fsio.ReadNonDirStamped)
	structural.FunctionSignature[func(*os.File) error](t, fsio.SyncFile)
	structural.FunctionSignature[func(string) error](t, fsio.SyncDir)
	structural.FunctionSignature[func(int) error](t, fsio.SyncDirFD)
	structural.FunctionSignature[func(string) error](t, fsio.SyncRegular)
	structural.FunctionSignature[func(string) error](t, fsio.SyncRegularNoFollow)
	structural.FunctionSignature[func(string) (*os.File, error)](t, fsio.OpenSharedRead)
	structural.FunctionSignature[func(string) (*os.File, error)](t, fsio.OpenRegularNoFollow)
	structural.FunctionSignature[func(string) (*os.File, error)](t, fsio.OpenNonBlockRead)
	structural.FunctionSignature[func(string) (os.FileInfo, fsio.FileIdentity, error)](t, fsio.StatWithIdentity)
	structural.FunctionSignature[func(string) (os.FileInfo, fsio.FileIdentity, error)](t, fsio.LstatWithIdentity)
	structural.FunctionSignature[func(*os.File) (os.FileInfo, fsio.FileIdentity, error)](t, fsio.StatFileWithIdentity)
	structural.FunctionSignature[func(string) (os.FileInfo, fsio.FileStamp, error)](t, fsio.StatStamp)
	structural.FunctionSignature[func(*os.File) (os.FileInfo, fsio.FileStamp, error)](t, fsio.OpenFileStamp)
	structural.FunctionSignature[func(string, time.Time) error](t, fsio.SetPathModTime)
	structural.FunctionSignature[func(string, string) error](t, fsio.LinkNoFollow)
	structural.FunctionSignature[func(string, string) error](t, fsio.RenameReplace)
	structural.FunctionSignature[func(string, string) error](t, fsio.RenameExclusive)
	structural.FunctionSignature[func(string, string) error](t, fsio.RenameDirReplaceEmpty)
	structural.FunctionSignature[func(string, os.FileMode) error](t, fsio.ChmodDir)
	structural.FunctionSignature[func(string) (bool, error)](t, fsio.CheckSearchAccess)
	structural.FunctionSignature[func(string) (uint64, bool, error)](t, fsio.PathDeviceID)
	structural.FunctionSignature[func(*os.File, time.Time) error](t, fsio.SetOpenFileModTime)
	structural.FunctionSignature[func(error) bool](t, fsio.IsNotDir)
	structural.FunctionSignature[func(error) bool](t, fsio.IsMissingOrNotDir)
	structural.FunctionSignature[func(error) bool](t, fsio.IsSymlinkLoop)
	structural.FunctionSignature[func(error) bool](t, fsio.IsTooManyLinks)
	structural.FunctionSignature[func(error) bool](t, fsio.IsDirNotEmpty)
	structural.FunctionSignature[func(error) bool](t, fsio.IsBusy)
	structural.FunctionSignature[func(error) bool](t, fsio.IsBrokenPipe)
	structural.FunctionSignature[func(error) bool](t, fsio.IsHardLinkFallback)
	structural.FunctionSignature[func(error) bool](t, fsio.IsNameTooLong)
	structural.FunctionSignature[func(error) bool](t, fsio.IsCrossDevice)
	structural.FunctionSignature[func(string, string) error](t, fsio.NotDirError)
	structural.FunctionSignature[func(string, string) error](t, fsio.DirNotEmptyError)
	structural.FunctionSignature[func(string, string) error](t, fsio.SymlinkLoopError)
	structural.FunctionSignature[func(string, string) error](t, fsio.NameTooLongError)
	structural.FunctionSignature[func(string, string, string) error](t, fsio.CrossDeviceError)
	structural.FunctionSignature[func(string) error](t, fsio.RemoveEmptyDir)
	structural.FunctionSignature[func(string, os.FileMode) error](t, fsio.MakeFIFO)
	structural.FunctionSignature[func(*os.File) error](t, fsio.LockFileShared)
	structural.FunctionSignature[func(*os.File) error](t, fsio.LockFileExclusive)
	structural.FunctionSignature[func(*os.File) error](t, fsio.UnlockFile)
	structural.FunctionSignature[func() fsio.SymlinkResolver](t, fsio.OSSymlinkResolver)
	structural.FunctionSignature[func(string, string) bool](t, fsio.IsStrictDescendant)
	structural.FunctionSignature[func(string, string) bool](t, fsio.IsPathWithinRoot)
	structural.FunctionSignature[func(string, string) bool](t, fsio.IsStrictSlashDescendant)
	structural.FunctionSignature[func(context.Context, string, fsio.MissingPathPolicy, fsio.SymlinkResolver) (string, bool, error)](t, fsio.ResolveAncestorSymlinks)
	structural.FunctionSignature[func(string) string](t, fsio.CanonicalizeBestEffort)
	structural.FunctionSignature[func(string, []string, []string) (string, bool, error)](t, fsio.ResolveWithinRoots)

	structural.FunctionSignature[func(context.Context, string, lockfile.AcquireOptions) (*lockfile.FileLock, error)](t, lockfile.Acquire)
	structural.FunctionSignature[func(context.Context, string, lockfile.AcquireOptions) (*lockfile.FileLock, error)](t, lockfile.AcquirePath)
	structural.FunctionSignature[func(context.Context, string, string, int, lockfile.AcquireOptions) (*lockfile.FileLock, error)](t, lockfile.AcquirePIDScoped)
	structural.FunctionSignature[func(context.Context, time.Time, *time.Duration) (bool, error)](t, lockfile.WaitBackoff)
	structural.FunctionSignature[func(context.Context, string, lockfile.PIDLockOptions) (*lockfile.PIDLock, error)](t, lockfile.AcquirePIDLock)
	structural.FunctionSignature[func(context.Context, string, lockfile.PIDLockOptions) error](t, lockfile.WaitPIDLockAbsent)
	structural.FunctionSignature[func(bool, lockfile.PIDLockOptions) error](t, lockfile.ValidatePIDLockOptions)
	structural.FunctionSignature[func(int) bool](t, lockfile.DefaultPIDAlive)
	structural.FunctionSignature[func(context.Context, string, string, lockfile.TempOptions) (*lockfile.TempFile, error)](t, lockfile.CreateTemp)
	structural.FunctionSignature[func(context.Context, string, lockfile.TempOptions) (*lockfile.TempFile, error)](t, lockfile.CreateTempPath)
	structural.FunctionSignature[func(context.Context, string, []byte, lockfile.TempOptions) error](t, lockfile.WriteAtomic)
	structural.FunctionSignature[func(context.Context, string, time.Time, fsio.SharedPerm) error](t, lockfile.UpdateFileModTimePrivate)
	structural.FunctionSignature[func(*lockfile.TempFile, context.Context, string) (bool, error)](t, (*lockfile.TempFile).PublishIfAbsent)
	structural.FunctionSignature[func(*lockfile.TempFile, context.Context, string) (bool, error)](t, (*lockfile.TempFile).PublishIfAbsentOrKeep)
	structural.FunctionSignature[func(error) lockfile.Classification](t, lockfile.Classify)
	structural.FunctionSignature[func() error](t, (lockfile.Classification{}).CombinedCause)
	structural.ExportedData[lockfile.AcquireOptions](t,
		structural.FieldOf[time.Duration]("WaitBound"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[os.FileMode]("BaseMode"),
		structural.FieldOf[bool]("CreateParents"),
		structural.FieldOf[bool]("NoSyncDir"),
		structural.FieldOf[int]("CompanionPID"),
	)
	structural.ExportedData[lockfile.TempOptions](t,
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[os.FileMode]("BaseMode"),
		structural.FieldOf[bool]("ReadOnlyFinal"),
		structural.FieldOf[bool]("CreateParents"),
		structural.FieldOf[time.Time]("ModTime"),
		structural.FieldOf[string]("Suffix"),
		structural.FieldOf[bool]("NoSyncDir"),
	)

	structural.FunctionSignature[func(string, filetree.OSOptions) (*filetree.OSTree, error)](t, filetree.OpenOS)
	structural.FunctionSignature[func(filetree.MemOptions) *filetree.MemTree](t, filetree.NewMem)
	structural.ExportedData[filetree.OSOptions](t,
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[bool]("CreateRoot"),
		structural.FieldOf[string]("ExcludeTopLevelEntry"),
		structural.FieldOf[bool]("CaseInsensitiveExclude"),
	)
	structural.ExportedData[filetree.WriteOptions](t,
		structural.FieldOf[bool]("Executable"),
		structural.FieldOf[bool]("ReadOnly"),
		structural.FieldOf[bool]("OwnerOnly"),
		structural.FieldOf[bool]("CreateParents"),
		structural.FieldOf[time.Time]("ModTime"),
	)
	structural.Implements[filetree.Opener](t, (filetree.OpenerFunc)(nil))
	structural.Implements[filetree.Opener](t, (*filetree.OSTree)(nil))
	structural.Implements[filetree.Opener](t, (*filetree.MemTree)(nil))
	structural.Implements[filetree.Reader](t, (*filetree.OSTree)(nil))
	structural.Implements[filetree.Reader](t, (*filetree.MemTree)(nil))
	structural.Implements[filetree.Tree](t, (*filetree.OSTree)(nil))
	structural.Implements[filetree.Tree](t, (*filetree.MemTree)(nil))
	structural.Implements[filetree.HostRooter](t, (*filetree.OSTree)(nil))
	structural.Implements[filetree.ExternalFileLinker](t, (*filetree.OSTree)(nil))
}

// TestIndexAndEWAHStructuralContracts proves the L0 EWAH bitmap codec, the L1
// index staging/conflict/stat model, the index/dirc wire codec, policy/fsck
// index entry validation, and the index.Store realizations in
// stores/index/{mem,file} and gitdir (REQ-bitmap-ewah-*, REQ-index-*,
// REQ-index-change-*, REQ-index-file-*).
func TestIndexAndEWAHStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-bitmap-xor",
		"REQ-bitmap-ewah-envelope",
		"REQ-bitmap-ewah-rlw",
		"REQ-bitmap-ewah-bits",
		"REQ-bitmap-ewah-bounds",
		"REQ-bitmap-write-ewah-runs",
		"REQ-bitmap-write-ewah-literals",
		"REQ-index-order",
		"REQ-index-one-or-stages",
		"REQ-index-paths",
		"REQ-index-mode",
		"REQ-index-snapshot",
		"REQ-index-replace",
		"REQ-index-replace-optimistic",
		"REQ-index-replace-exclusive",
		"REQ-index-read-no-write",
		"REQ-index-concurrent",
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-stat-options",
		"REQ-index-file-stat-blind",
		"REQ-index-file-index-exclusion",
		"REQ-object-walk-index-roots",
	)

	assertComparableType[index.ObjectRoot]()
	structural.ExportedData[index.ObjectRoot](t,
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[object.Kind]("Kind"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[string]("Path"),
	)
	structural.FunctionSignature[func(...*index.Index) []index.ObjectRoot](t, index.CollectObjectRoots)

	assertComparableType[ewah.DecodeOptions]()
	structural.ExportedData[ewah.DecodeOptions](t,
		structural.FieldOf[opt.Val[uint64]]("MaxBits"),
		structural.FieldOf[uint64]("MaxDecodedWords"),
	)
	structural.FunctionSignature[func() ewah.DecodeOptions](t, ewah.DefaultDecodeOptions)
	structural.FunctionSignature[func() *ewah.Bitmap](t, ewah.New)
	structural.FunctionSignature[func(...uint64) (*ewah.Bitmap, error)](t, ewah.FromPositions)
	structural.FunctionSignature[func([]byte) (*ewah.Bitmap, int, error)](t, ewah.Decode)
	structural.FunctionSignature[func([]byte, ewah.DecodeOptions) (*ewah.Bitmap, int, error)](t, ewah.DecodeBounded)
	structural.FunctionSignature[func() []byte](t, (*ewah.Bitmap)(nil).Encode)
	structural.FunctionSignature[func() int](t, (*ewah.Bitmap)(nil).Popcount)
	structural.FunctionSignature[func(*ewah.Bitmap) bool](t, (*ewah.Bitmap)(nil).Equal)
	structural.FunctionSignature[func(*ewah.Bitmap, *ewah.Bitmap) *ewah.Bitmap](t, ewah.XOR)

	structural.Implements[index.EntryValidator](t, (index.EntryValidatorFunc)(nil))
	structural.Implements[index.EntryValidator](t, fsck.IndexEntryValidator{})
	structural.FunctionSignature[func() fsck.IndexPathOptions](t, fsck.DefaultIndexPathOptions)
	structural.FunctionSignature[func(fsck.IndexPathOptions) index.EntryValidator](t, fsck.NewIndexEntryValidator)
	structural.Implements[dirc.Extension](t, dirc.RawExtension{})
	structural.Implements[dirc.Extension](t, dirc.LinkExtension{})
	structural.Implements[dirc.Extension](t, dirc.SparseDirExtension{})
	structural.Implements[dirc.Extension](t, dirc.UntrackedCacheExtension{})
	structural.Implements[dirc.Extension](t, dirc.FSMonitorExtension{})
	structural.Implements[dirc.Extension](t, dirc.EndOfIndexEntryExtension{})
	structural.Implements[dirc.Extension](t, dirc.IndexEntryOffsetTableExtension{})
	structural.Implements[dirc.ExtensionDecoder](t, (dirc.ExtensionDecoderFunc)(nil))

	structural.Implements[index.Reader](t, index.NewReader(nil))
	structural.Implements[index.Store](t, (*idxmem.Store)(nil))
	structural.Implements[index.Store](t, (*idxfile.Store)(nil))
	structural.Implements[index.Store](t, (*gitdir.IndexStore)(nil))

	structural.FunctionSignature[func(object.Format) *index.Index](t, index.New)
	structural.FunctionSignature[func(object.Format, index.Options) (*index.Index, error)](t, index.NewWithOptions)
	structural.FunctionSignature[func(*index.Index) index.Reader](t, index.NewReader)
	structural.FunctionSignature[func(any) (index.Replacer, bool)](t, index.UnwrapAs[index.Replacer])
	structural.FunctionSignature[func([4]byte) dirc.ExtensionSignature](t, dirc.ExtensionSignatureFromBytes)
	structural.FunctionSignature[func(string) (dirc.ExtensionSignature, bool)](t, dirc.ParseExtensionSignature)
	structural.FunctionSignature[func([]byte, dirc.DecodeOptions) (*dirc.Decoded, error)](t, dirc.DecodeDetailed)
	structural.FunctionSignature[func([]byte, dirc.DecodeOptions) (*index.Index, *dirc.SplitDelta, error)](t, dirc.DecodeSplit)
	structural.FunctionSignature[func([]byte, dirc.DecodeOptions) (*index.Index, error)](t, dirc.Decode)
	structural.FunctionSignature[func(*index.Index, dirc.EncodeOptions) ([]byte, error)](t, dirc.Encode)
	structural.FunctionSignature[func(*dirc.SplitDelta, dirc.EncodeOptions) ([]byte, error)](t, dirc.EncodeSplit)
	structural.FunctionSignature[func(*index.Index, *index.Index, object.ID, dirc.EncodeOptions) ([]byte, error)](t, dirc.EncodeSplitDelta)
	structural.FunctionSignature[func(*index.Index, dirc.EncodeOptions) (object.ID, []byte, []byte, error)](t, dirc.Split)
	structural.FunctionSignature[func(*index.Index, *dirc.SplitDelta, index.EntryValidator) (*index.Index, error)](t, dirc.MergeSplit)
	structural.FunctionSignature[func(*index.Index, *index.Index, object.ID) (*dirc.SplitDelta, error)](t, dirc.DiffSplit)
	structural.FunctionSignature[func(context.Context, *index.Index, object.Reader) error](t, index.ExpandSparse)
	structural.FunctionSignature[func(index.Store, object.Reader) index.Store](t, index.WrapSparse)
	structural.FunctionSignature[func(index.Entry, index.ObservedStat, index.StatOptions) (index.StatComparison, error)](t, index.CompareStat)
	structural.FunctionSignature[func(index.Entry) index.Entry](t, index.SmudgeRacyEntry)
	structural.FunctionSignature[func(context.Context, *index.Index, index.StatOptions, index.RefreshProbe) (index.MutationResult, error)](t, index.Refresh)
	structural.FunctionSignature[func(filetree.EntryInfo) index.Stat](t, idxfile.EntryStatFromEntryInfo)
	structural.FunctionSignature[func(filetree.EntryInfo, object.ID) index.ObservedStat](t, idxfile.StatFromEntryInfo)
	structural.FunctionSignature[func() idxmem.Options](t, idxmem.DefaultOptions)
	structural.FunctionSignature[func(object.Format, idxmem.Options) (*idxmem.Store, error)](t, idxmem.New)
	structural.FunctionSignature[func() idxfile.Options](t, idxfile.DefaultOptions)
	structural.FunctionSignature[func(idxfile.Options) error](t, idxfile.Options.Validate)
	structural.FunctionSignature[func(context.Context, string, object.Format, idxfile.Options) (*idxfile.Store, error)](t, idxfile.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, idxfile.Options) (*idxfile.Store, error)](t, idxfile.OpenTree)
	structural.FunctionSignature[func(*idxfile.Store, context.Context, time.Time) ([]string, error)](t, (*idxfile.Store).PruneSharedIndexes)
	structural.FunctionSignature[func() gitdir.IndexOptions](t, gitdir.DefaultIndexOptions)
	structural.FunctionSignature[func(gitdir.IndexOptions) error](t, gitdir.IndexOptions.Validate)
	structural.FunctionSignature[func(context.Context, string, object.Format, gitdir.IndexOptions) (*gitdir.IndexStore, error)](t, gitdir.OpenIndex)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, gitdir.IndexOptions) (*gitdir.IndexStore, error)](t, gitdir.OpenIndexTree)
	structural.FunctionSignature[func() gitdir.OperationStateOptions](t, gitdir.DefaultOperationStateOptions)
	structural.FunctionSignature[func(filetree.Reader, reference.Reader, gitdir.OperationStateOptions) worktree.StateSource](t, gitdir.NewStateSource)
	structural.FunctionSignature[func(context.Context, filetree.Reader, reference.Reader, gitdir.OperationStateOptions) (worktree.OperationSummary, error)](t, gitdir.ReadOperationState)
	structural.FunctionSignature[func(*config.View, host.Environment, uint32) (idxfile.Options, error)](t, cfgstores.TranslateIndexOptions)
	assertExportedOptionsWithValidate[idxfile.Options](t,
		structural.FieldOf[string]("FileName"),
		structural.FieldOf[filetree.Tree]("SharedTree"),
		structural.FieldOf[uint32]("Version"),
		structural.FieldOf[bool]("SkipHash"),
		structural.FieldOf[bool]("WriteCacheTree"),
		structural.FieldOf[bool]("SplitIndex"),
		structural.FieldOf[int]("MaxSplitPercent"),
		structural.FieldOf[index.StatOptions]("StatOptions"),
		structural.FieldOf[time.Duration]("WaitBound"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[bool]("CreateParents"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[index.EntryValidator]("Validator"),
		structural.FieldOf[map[dirc.ExtensionSignature]dirc.ExtensionDecoder]("ExtensionDecoders"),
	)
	assertExportedOptionsWithValidate[gitdir.IndexOptions](t,
		structural.FieldOf[idxfile.Options]("File"),
		structural.FieldOf[string]("IndexDir"),
		structural.FieldOf[filetree.Tree]("IndexTree"),
		structural.FieldOf[object.Reader]("ObjectReader"),
		structural.FieldOf[string]("WorktreeID"),
		structural.FieldOf[func(context.Context, string) error]("RegistrationCheck"),
	)
	structural.ExportedData[gitdir.OperationStateOptions](t,
		structural.FieldOf[object.Format]("Format"),
	)

	structural.ExportedData[index.Entry](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[index.Stage]("Stage"),
		structural.FieldOf[index.Flags]("Flags"),
		structural.FieldOf[index.Stat]("Stat"),
	)
	structural.ExportedData[dirc.ReplacementEntry](t,
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[index.Stage]("Stage"),
		structural.FieldOf[index.Flags]("Flags"),
		structural.FieldOf[index.Stat]("Stat"),
	)
	structural.ExportedData[index.Flags](t,
		structural.FieldOf[bool]("AssumeValid"),
		structural.FieldOf[bool]("IntentToAdd"),
		structural.FieldOf[bool]("SkipWorktree"),
	)
	structural.ExportedData[index.Stat](t,
		structural.FieldOf[uint32]("CTimeSec"),
		structural.FieldOf[uint32]("CTimeNsec"),
		structural.FieldOf[uint32]("MTimeSec"),
		structural.FieldOf[uint32]("MTimeNsec"),
		structural.FieldOf[uint32]("Dev"),
		structural.FieldOf[uint32]("Ino"),
		structural.FieldOf[uint32]("UID"),
		structural.FieldOf[uint32]("GID"),
		structural.FieldOf[uint32]("Size"),
	)
	structural.ExportedData[index.StatOptions](t,
		structural.FieldOf[index.CheckStatMode]("CheckStat"),
		structural.FieldOf[bool]("TrustCTime"),
		structural.FieldOf[bool]("CheckExecutable"),
		structural.FieldOf[bool]("SupportSymlinks"),
		structural.FieldOf[bool]("UseNanoseconds"),
		structural.FieldOf[bool]("UseDeviceID"),
		structural.FieldOf[bool]("DistrustAll"),
		structural.FieldOf[uint32]("IndexMTimeSec"),
		structural.FieldOf[uint32]("IndexMTimeNsec"),
	)
	structural.ExportedData[index.Snapshot](t,
		structural.FieldOf[*index.Index]("Index"),
		structural.FieldOf[bool]("Present"),
		structural.FieldOf[uint32]("MTimeSec"),
		structural.FieldOf[uint32]("MTimeNsec"),
		structural.FieldOf[bool]("HasMTime"),
	)
}

func assertExportedStructWithMethods[T any](tb testing.TB, wantMethods []string, want ...structural.Field) {
	tb.Helper()
	typ := reflect.TypeFor[T]()
	if typ.Kind() != reflect.Struct || typ.Name() == "" {
		tb.Fatalf("assertExportedStructWithMethods: %v is not a named struct", typ)
	}
	if typ.NumField() != len(want) {
		tb.Fatalf("assertExportedStructWithMethods: %s has %d total fields, want %d", typ, typ.NumField(), len(want))
	}
	for i, exp := range want {
		f := typ.Field(i)
		if !f.IsExported() || f.Anonymous || f.Tag != "" {
			tb.Fatalf("assertExportedStructWithMethods: %s.%s must be exported, non-embedded, and untagged", typ, f.Name)
		}
		if f.Name != exp.Name || f.Type != exp.Type {
			tb.Fatalf("assertExportedStructWithMethods: %s field %d = (%s %v), want (%s %v)",
				typ, i, f.Name, f.Type, exp.Name, exp.Type)
		}
	}
	for _, mt := range []reflect.Type{typ, reflect.PointerTo(typ)} {
		var gotMethods []string
		for i := range mt.NumMethod() {
			gotMethods = append(gotMethods, mt.Method(i).Name)
		}
		if !slices.Equal(gotMethods, wantMethods) {
			tb.Fatalf("assertExportedStructWithMethods: %v methods = %v, want %v", mt, gotMethods, wantMethods)
		}
	}
}

func assertExportedOptionsWithValidate[T any](tb testing.TB, want ...structural.Field) {
	tb.Helper()
	typ := reflect.TypeFor[T]()
	if typ.Kind() != reflect.Struct || typ.Name() == "" {
		tb.Fatalf("assertExportedOptionsWithValidate: %v is not a named struct", typ)
	}
	var got []reflect.StructField
	for i := range typ.NumField() {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous || f.Tag != "" {
			tb.Fatalf("assertExportedOptionsWithValidate: %s.%s must be non-embedded and untagged", typ, f.Name)
		}
		got = append(got, f)
	}
	if len(got) != len(want) {
		tb.Fatalf("assertExportedOptionsWithValidate: %s has %d exported fields, want %d", typ, len(got), len(want))
	}
	for i, exp := range want {
		if got[i].Name != exp.Name || got[i].Type != exp.Type {
			tb.Fatalf("assertExportedOptionsWithValidate: %s field %d = (%s %v), want (%s %v)",
				typ, i, got[i].Name, got[i].Type, exp.Name, exp.Type)
		}
	}
	for _, mt := range []reflect.Type{typ, reflect.PointerTo(typ)} {
		if mt.NumMethod() != 1 || mt.Method(0).Name != "Validate" {
			tb.Fatalf("assertExportedOptionsWithValidate: %v has %d exported methods, want only Validate", mt, mt.NumMethod())
		}
	}
}

// TestLinesAndDriverStructuralContracts proves the open line-diff Algorithm,
// IdentityRule, LineMatcher, FuncnameFinder, regex.Compiler, ProfileResolver,
// TextConverter, and TextconvCache capability seams and immutable built-in
// language diff driver data (REQ-line-diff-*, REQ-patch-driver-*, REQ-patch-cache).
func TestLinesAndDriverStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-line-diff-profile-boundary",
		"REQ-line-diff-algorithms",
		"REQ-line-diff-options",
		"REQ-line-diff-matching-provider",
		"REQ-line-diff-matching-adapter",
		"REQ-line-diff-function-input",
		"REQ-line-diff-no-write",
		"REQ-patch-driver-values",
	)

	structural.Implements[lines.Algorithm](t, (lines.AlgorithmFunc)(nil))
	structural.Implements[lines.Algorithm](t, lines.Myers())
	structural.Implements[lines.Algorithm](t, lines.Minimal())
	structural.Implements[lines.Algorithm](t, lines.Patience())
	structural.Implements[lines.Algorithm](t, lines.Histogram())
	structural.Implements[lines.MergedGroupRediffer](t, lines.Histogram())
	structural.Implements[lines.IdentityRule](t, lines.ExactIdentity())
	structural.Implements[lines.LineMatcher](t, (lines.LineMatcherFunc)(nil))
	structural.Implements[lines.FuncnameFinder](t, (lines.FuncnameFinderFunc)(nil))
	structural.Implements[lines.FuncnameFinder](t, lines.DefaultFuncnameFinder())
	structural.FunctionSignature[func() lines.Options](t, lines.DefaultOptions)
	structural.FunctionSignature[func(context.Context, []byte, []byte, lines.Options) (lines.Result, error)](t, lines.CompareBytes)
	structural.FunctionSignature[func([]lines.Line, []lines.Line, []lines.RangePair) error](t, lines.ValidatePartition)
	structural.FunctionSignature[func(context.Context, []lines.Line, []lines.Line, []lines.RangePair, bool, lines.MergedGroupRediffer) ([]lines.RangePair, error)](t, lines.CompactChanges)
	structural.FunctionSignature[func(context.Context, []lines.Line, []lines.Line, []lines.RangePair, lines.Options) ([]lines.Hunk, int, int, error)](t, lines.GroupPartitionHunks)

	structural.Implements[content.ProfileResolver](t, (content.ProfileResolverFunc)(nil))
	structural.Implements[content.ProfileResolver](t, (*driver.Resolver)(nil))
	structural.Implements[diff.BinaryResolver](t, (diff.BinaryResolverFunc)(nil))
	structural.Implements[diff.BinaryResolver](t, (*driver.Resolver)(nil))
	structural.Implements[driver.TextConverter](t, (driver.TextConverterFunc)(nil))
	structural.Implements[driver.DiagnosticSink](t, (driver.DiagnosticSinkFunc)(nil))
	structural.FunctionSignature[func(driver.ResolverOptions) *driver.Resolver](t, driver.NewResolver)
	structural.FunctionSignature[func() []driver.PatternSpec](t, driver.Builtins)
	structural.FunctionSignature[func(string) (driver.PatternSpec, bool)](t, driver.Builtin)
	structural.FunctionSignature[func() driver.Driver](t, driver.Default)
	structural.FunctionSignature[func(attr.State, map[string]driver.Driver) driver.Driver](t, driver.ResolveAttr)
	structural.FunctionSignature[func(context.Context, regex.Compiler, string, string) (lines.LineMatcher, error)](t, content.CompileLineMatcher)
	structural.FunctionSignature[func(context.Context, regex.Compiler, string, content.LineMatcherOptions) (lines.LineMatcher, error)](t, content.CompileLineMatcherWithOptions)
	structural.FunctionSignature[func(context.Context, regex.Compiler, []string, string) ([]lines.LineMatcher, error)](t, content.CompileLineMatchers)
	structural.FunctionSignature[func(context.Context, regex.Compiler, content.FuncnamePattern, string) (lines.FuncnameFinder, error)](t, content.CompileFuncname)
	structural.ExportedData[lines.Options](t,
		structural.FieldOf[lines.Algorithm]("Algorithm"),
		structural.FieldOf[lines.WhitespaceFlags]("Whitespace"),
		structural.FieldOf[lines.IdentityRule]("Identity"),
		structural.FieldOf[bool]("IndentHeuristic"),
		structural.FieldOf[int]("ContextLines"),
		structural.FieldOf[int]("InterHunkContextLines"),
		structural.FieldOf[bool]("FunctionContext"),
		structural.FieldOf[lines.FuncnameFinder]("Funcname"),
		structural.FieldOf[[]lines.LineMatcher]("IgnoreLines"),
		structural.FieldOf[int64]("MaxComparisonSize"),
	)
	structural.ExportedData[driver.PatternSpec](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[content.FuncnamePattern]("Funcname"),
	)
	structural.FunctionSignature[func() driver.ResolverOptions](t, driver.DefaultResolverOptions)
	structural.ExportedData[driver.Driver](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[diff.BinaryMode]("Binary"),
		structural.FieldOf[lines.Algorithm]("Algorithm"),
		structural.FieldOf[content.FuncnamePattern]("Funcname"),
		structural.FieldOf[driver.TextConverter]("Textconv"),
		structural.FieldOf[string]("TextconvIdentity"),
		structural.FieldOf[string]("TextconvCommand"),
		structural.FieldOf[bool]("CacheTextconv"),
	)
}

// TestDiffStructuralContracts proves the tree comparison, blob/byte content
// comparison, open detection policy / scorer / pairer seams, and selection /
// ordering / pickaxe stages across diff/*
// (REQ-tree-compare-*, REQ-rename-detect-*, REQ-line-diff-inputs,
// REQ-line-diff-source).
func TestDiffStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-tree-compare-profile-scope",
		"REQ-tree-compare-typed-source",
		"REQ-tree-compare-source",
		"REQ-tree-compare-selection-provider",
		"REQ-tree-compare-selection-adapter",
		"REQ-tree-compare-stage",
		"REQ-tree-compare-custom-detection",
		"REQ-tree-compare-copy-inventory",
		"REQ-tree-compare-order-values",
		"REQ-tree-compare-search-inputs",
		"REQ-rename-detect-inputs",
		"REQ-rename-detect-seams",
		"REQ-rename-detect-lifecycle",
		"REQ-line-diff-inputs",
		"REQ-line-diff-source",
	)

	structural.FunctionSignature[func() content.Options](t, content.DefaultOptions)
	structural.FunctionSignature[func(context.Context, []byte, []byte, content.Options) (content.Difference, error)](t, content.Bytes)
	structural.FunctionSignature[func(context.Context, content.BlobSide, content.BlobSide, content.Options) (content.Difference, error)](t, content.Blobs)
	structural.FunctionSignature[func() diff.TreeWalkOptions](t, diff.DefaultTreeWalkOptions)
	structural.FunctionSignature[func(context.Context, object.Tree, object.Tree, diff.TreeWalkOptions) iter.Seq2[diff.TreeDifference, error]](t, diff.WalkTrees)
	structural.FunctionSignature[func(context.Context, object.Tree, object.Tree, diff.TreeWalkOptions) ([]diff.TreeDifference, error)](t, diff.Trees)
	structural.FunctionSignature[func(context.Context, object.Tree, diff.TreeWalkOptions) ([]diff.Side, error)](t, diff.CollectCopySources)
	structural.FunctionSignature[func(string, string) string](t, diff.StripRelativePrefix)
	structural.FunctionSignature[func(pattern.Matcher) diff.Selector](t, diff.MatcherSelector)
	structural.FunctionSignature[func([]pattern.Matcher, []pattern.Matcher) diff.Selector](t, diff.MatchersSelector)
	structural.FunctionSignature[func(context.Context, bool) context.Context](t, diff.WithSideDirection)
	structural.FunctionSignature[func(context.Context) (bool, bool)](t, diff.SideDirection)
	structural.FunctionSignature[func(diff.StructuralSelector) diff.Selector](t, diff.StructuralOnlySelector)
	structural.FunctionSignature[func() diff.DetectionBounds](t, diff.DefaultDetectionBounds)
	structural.FunctionSignature[func() diff.DetectionOptions](t, diff.DefaultDetectionOptions)
	structural.FunctionSignature[func() diff.BreakOptions](t, diff.DefaultBreakOptions)
	structural.FunctionSignature[func() diff.GitDetectionOptions](t, diff.DefaultGitDetectionOptions)
	structural.FunctionSignature[func() diff.GitScorerOptions](t, diff.DefaultGitScorerOptions)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, diff.BreakOptions) ([]diff.TreeDifference, error)](t, diff.BreakRewrites)
	structural.FunctionSignature[func([]diff.TreeDifference) []diff.TreeDifference](t, diff.MergeBroken)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, diff.DetectionOptions) (diff.DetectionReport, error)](t, diff.Detect)
	structural.FunctionSignature[func(context.Context, string, []byte, diff.BinaryResolver, diff.BinaryClassifier) (bool, error)](t, diff.ClassifyScoringBinaryWithClassifier)
	structural.FunctionSignature[func() content.ContentSearchOptions](t, content.DefaultContentSearchOptions)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, content.ContentSearchOptions) ([]diff.TreeDifference, error)](t, content.ContentSearch)
	structural.FunctionSignature[func([]pattern.Matcher) content.Ranker](t, content.PatternRanker)
	structural.FunctionSignature[func([]byte, pattern.GlobCompiler) (content.Ranker, error)](t, content.OrderfileRanker)
	structural.FunctionSignature[func([]diff.TreeDifference, content.Ranker) []diff.TreeDifference](t, content.OrderByRanker)
	structural.FunctionSignature[func([]diff.TreeDifference, []byte, pattern.GlobCompiler) ([]diff.TreeDifference, error)](t, content.OrderByOrderfile)
	structural.FunctionSignature[func([]diff.TreeDifference, content.RotateOptions) ([]diff.TreeDifference, error)](t, content.Rotate)
	structural.FunctionSignature[func(content.StatusFilter) error](t, content.ValidateStatusFilter)
	structural.FunctionSignature[func([]diff.TreeDifference, content.StatusFilter) []diff.TreeDifference](t, content.FilterByStatus)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, content.PipelineOptions) (content.PipelineResult, error)](t, content.RunPipeline)

	structural.Implements[diff.BinaryClassifier](t, (diff.BinaryClassifierFunc)(nil))
	structural.Implements[diff.BinaryClassifier](t, diff.GitBinaryClassifier(diff.DefaultBinarySizeThreshold))
	structural.Implements[diff.SideSizer](t, diff.EntryContentSource())
	structural.Implements[diff.SideReader](t, diff.EntryContentSource())
	structural.Implements[diff.ContentSource](t, diff.EntryContentSource())
	structural.Implements[diff.ContentSource](t, diff.ReaderContentSource(nil))
	structural.Implements[diff.Scorer](t, (diff.ScorerFunc)(nil))
	structural.Implements[diff.Scorer](t, diff.NewGitScorer(diff.GitScorerOptions{}))
	structural.Implements[diff.Pairer](t, (diff.PairerFunc)(nil))
	structural.Implements[diff.DetectionPolicy](t, (diff.DetectionPolicyFunc)(nil))
	structural.Implements[diff.DetectionPolicy](t, diff.GitDetectionPolicy(diff.GitDetectionOptions{}))
	structural.Implements[diff.ActivityReporter](t, diff.GitDetectionPolicy(diff.GitDetectionOptions{}))
	structural.Implements[diff.ScoreConverter](t, (diff.ScoreConverterFunc)(nil))
	structural.Implements[content.DiffPredicate](t, (content.DiffPredicateFunc)(nil))
	structural.Implements[content.OccurrenceMatcher](t, (content.OccurrenceMatcherFunc)(nil))
	structural.Implements[content.Ranker](t, (content.RankerFunc)(nil))

	structural.ExportedData[diff.Side](t,
		structural.FieldOf[bool]("Present"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[object.Entry]("Entry"),
		structural.FieldOf[diff.EntryProvenance]("Provenance"),
	)
	structural.ExportedData[diff.EntryProvenance](t,
		structural.FieldOf[bool]("Available"),
		structural.FieldOf[string]("EntryName"),
		structural.FieldOf[object.Mode]("StoredMode"),
		structural.FieldOf[bool]("FromReplacement"),
		structural.FieldOf[string]("ReplacementRootPath"),
	)
	structural.ExportedData[diff.TreeDifference](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[diff.Side]("Old"),
		structural.FieldOf[diff.Side]("New"),
		structural.FieldOf[diff.Status]("Status"),
		structural.FieldOf[diff.Score]("Score"),
		structural.FieldOf[bool]("BrokenPair"),
		structural.FieldOf[*diff.PairEvidence]("Evidence"),
	)
	structural.ExportedData[diff.Score](t,
		structural.FieldOf[int]("Value"),
		structural.FieldOf[diff.ScoreScheme]("Scheme"),
		structural.FieldOf[diff.ScoreScheme]("OriginalScheme"),
		structural.FieldOf[diff.ScoreProvenance]("Provenance"),
		structural.FieldOf[bool]("UnroundedKnown"),
	)
	structural.ExportedData[diff.DetectionBounds](t,
		structural.FieldOf[opt.Val[int64]]("MaxScoringInvocations"),
		structural.FieldOf[opt.Val[int64]]("MaxContentBytes"),
	)
	structural.ExportedData[diff.DetectionOptions](t,
		structural.FieldOf[diff.DetectionPolicy]("Policy"),
		structural.FieldOf[diff.ContentSource]("Content"),
		structural.FieldOf[[]diff.Side]("CopySources"),
		structural.FieldOf[diff.DetectionBounds]("Bounds"),
	)
	structural.ExportedData[diff.TreeWalkOptions](t,
		structural.FieldOf[diff.Shape]("Shape"),
		structural.FieldOf[diff.Selector]("Selector"),
		structural.FieldOf[string]("RelativePrefix"),
		structural.FieldOf[opt.Val[int]]("MaxDepth"),
	)
	structural.ExportedData[content.ContentSearchOptions](t,
		structural.FieldOf[content.PickaxeKind]("Kind"),
		structural.FieldOf[string]("Needle"),
		structural.FieldOf[bool]("PickaxeRegex"),
		structural.FieldOf[regex.Dialect]("Dialect"),
		structural.FieldOf[[]object.ID]("Objects"),
		structural.FieldOf[bool]("AllOrNone"),
		structural.FieldOf[bool]("IgnoreCase"),
		structural.FieldOf[content.DiffPredicate]("Predicate"),
		structural.FieldOf[content.OccurrenceMatcher]("OccurrenceMatcher"),
		structural.FieldOf[lines.LineMatcher]("ChangedLineMatcher"),
		structural.FieldOf[diff.ContentSource]("Source"),
		structural.FieldOf[diff.InboundConverter]("InboundConverter"),
		structural.FieldOf[bool]("WorktreeOldSide"),
		structural.FieldOf[bool]("WorktreeNewSide"),
		structural.FieldOf[content.Options]("Content"),
	)
	structural.ExportedData[content.StatusFilter](t,
		structural.FieldOf[map[diff.Status]bool]("Included"),
		structural.FieldOf[map[diff.Status]bool]("Excluded"),
		structural.FieldOf[bool]("AllOrNone"),
	)
	structural.ExportedData[content.PipelineOptions](t,
		structural.FieldOf[diff.BreakOptions]("Break"),
		structural.FieldOf[diff.DetectionOptions]("Detection"),
		structural.FieldOf[content.ContentSearchOptions]("Search"),
		structural.FieldOf[content.Ranker]("Ranker"),
		structural.FieldOf[content.RotateOptions]("Rotate"),
		structural.FieldOf[content.StatusFilter]("StatusFilter"),
	)
}

// TestPatchStructuralContracts proves the structured Patch model, open
// IDAbbreviator / InboundConverter / TempFileCleaner seams, unified wire
// renderer and parser, structured diffstat / dirstat / whitespace-check data
// surfaces, and config/repo config translation (REQ-patch-*,
// REQ-line-diff-config).
func TestPatchStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-patch-construct-data",
		"REQ-patch-inputs",
		"REQ-patch-abbrev",
		"REQ-patch-driver-values",
		"REQ-patch-read-inputs",
		"REQ-patch-check-inputs",
		"REQ-line-diff-config",
		"REQ-patch-abbrev-config",
		"REQ-patch-render-config",
		"REQ-patch-compression-config",
		"REQ-patch-driver-config",
		"REQ-merge-sequence-patch-input",
	)

	structural.Implements[object.IDAbbreviator](t, (object.IDAbbreviatorFunc)(nil))
	structural.Implements[object.IDAbbreviator](t, object.FullIDAbbreviator(object.SHA1))
	structural.Implements[object.IDAbbreviator](t, object.FixedIDAbbreviator(7, object.SHA1))
	structural.Implements[object.IDAbbreviator](t, object.UniqueIDAbbreviator(nil, 7, 0, object.SHA1))
	structural.Implements[diff.InboundConverter](t, (diff.InboundConverterFunc)(nil))
	structural.Implements[patch.TempFileCleaner](t, (patch.TempFileCleanerFunc)(nil))

	structural.FunctionSignature[func() patch.BuildOptions](t, patch.DefaultBuildOptions)
	structural.FunctionSignature[func() patch.RenderOptions](t, patch.DefaultRenderOptions)
	structural.FunctionSignature[func() patch.ParseOptions](t, patch.DefaultParseOptions)
	structural.FunctionSignature[func(object.ID, bool) []byte](t, patch.FormatSubmoduleShort)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, patch.BuildOptions) (patch.Patch, error)](t, patch.Build)
	structural.FunctionSignature[func(context.Context, patch.Patch, patch.RenderOptions) ([]byte, error)](t, patch.Format)
	structural.FunctionSignature[func(context.Context, []byte, patch.ParseOptions) (patch.Patch, error)](t, patch.Parse)
	structural.FunctionSignature[func(context.Context, object.Format, []diff.TreeDifference, diff.ContentSource) (object.ID, error)](t, patch.ComputePatchID)
	structural.FunctionSignature[func(context.Context, object.Format, []diff.TreeDifference) (object.ID, error)](t, patch.ComputePatchHeaderID)
	structural.FunctionSignature[func(context.Context, object.Commit, diff.Selector) (object.ID, bool, error)](t, patch.ComputeCommitPatchID)
	structural.FunctionSignature[func(context.Context, object.Commit, diff.Selector) (object.ID, bool, error)](t, patch.ComputeCommitPatchHeaderID)
	structural.FunctionSignature[func() content.StatOptions](t, content.DefaultStatOptions)
	structural.FunctionSignature[func() content.DirstatOptions](t, content.DefaultDirstatOptions)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, content.StatOptions) (content.StatSummary, error)](t, content.ComputeStat)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, content.DirstatOptions) ([]content.DirstatEntry, error)](t, content.ComputeDirstat)
	structural.FunctionSignature[func() pdiff.CheckOptions](t, pdiff.DefaultCheckOptions)
	structural.FunctionSignature[func(attr.Reader) pdiff.WhitespaceRuleFunc](t, pdiff.AttrRuleResolver)
	structural.FunctionSignature[func(whitespace.Rule, attr.State) (whitespace.Rule, error)](t, pdiff.ResolveAttrRule)
	structural.FunctionSignature[func(context.Context, []diff.TreeDifference, pdiff.CheckOptions) (pdiff.CheckResult, error)](t, pdiff.CheckWhitespace)

	structural.FunctionSignature[func(*config.View) (repo.LineDiffConfigBundle, error)](t, repo.TranslateLineDiffConfig)
	structural.FunctionSignature[func(*config.View, object.PrefixResolver, uint64, object.Format) (object.IDAbbreviator, int, *config.Origin, error)](t, repo.TranslateAbbrevConfig)
	structural.FunctionSignature[func(*config.View, repo.PatchRenderConfigInput) (patch.RenderOptions, bool, error)](t, repo.TranslatePatchRenderConfig)
	structural.FunctionSignature[func(*config.View) (int, *config.Origin, error)](t, repo.TranslateBinaryCompressionConfig)
	structural.FunctionSignature[func(*config.View) (map[string]driver.Driver, error)](t, repo.TranslateDiffDriversConfig)
	structural.FunctionSignature[func(content.DirstatOptions, ...string) (content.DirstatOptions, error)](t, repo.ParseDirstatParams)
	structural.FunctionSignature[func(*config.View) (content.DirstatOptions, *config.Origin, error)](t, repo.TranslateDirstatConfig)
	structural.FunctionSignature[func(*config.View, bool) (diff.GitDetectionOptions, error)](t, repo.TranslateDetectionConfig)
	structural.FunctionSignature[func(*config.View) (whitespace.Rule, *config.Origin, error)](t, repo.TranslateWhitespaceCheckConfig)

	structural.ExportedData[patch.Patch](t,
		structural.FieldOf[[]patch.FilePatch]("Files"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[bool]("OptionsKnown"),
		structural.FieldOf[patch.ResolvedPatchOptions]("ResolvedOptions"),
		structural.FieldOf[patch.StageProvenance]("Stage"),
		structural.FieldOf[patch.ReconstructionStatus]("Reconstruction"),
		structural.FieldOf[string]("LeadingText"),
		structural.FieldOf[string]("TrailingText"),
		structural.FieldOf[[]byte]("PreservedWireBytes"),
		structural.FieldOf[bool]("FromWire"),
		structural.FieldOf[bool]("Modified"),
	)
	structural.ExportedData[patch.Hunk](t,
		structural.FieldOf[int]("OldStart"),
		structural.FieldOf[int]("OldCount"),
		structural.FieldOf[int]("NewStart"),
		structural.FieldOf[int]("NewCount"),
		structural.FieldOf[int]("OldStartZeroBased"),
		structural.FieldOf[int]("NewStartZeroBased"),
		structural.FieldOf[string]("Heading"),
		structural.FieldOf[[]patch.HunkLine]("Lines"),
		structural.FieldOf[[]lines.EditRange]("Edits"),
		structural.FieldOf[string]("PreservedHeader"),
	)
	structural.ExportedData[patch.HunkLine](t,
		structural.FieldOf[patch.LineKind]("Kind"),
		structural.FieldOf[int]("OldIndex"),
		structural.FieldOf[int]("NewIndex"),
		structural.FieldOf[string]("Text"),
		structural.FieldOf[bool]("HasNewline"),
	)
	structural.ExportedData[pdiff.CheckOptions](t,
		structural.FieldOf[whitespace.Rule]("DefaultRule"),
		structural.FieldOf[int]("ConflictMarkerSize"),
		structural.FieldOf[pdiff.WhitespaceRuleFunc]("RuleResolver"),
		structural.FieldOf[string]("RelativePrefix"),
		structural.FieldOf[diff.ContentSource]("Source"),
		structural.FieldOf[content.Options]("Content"),
		structural.FieldOf[diff.InboundConverter]("InboundConverter"),
		structural.FieldOf[bool]("WorktreeOldSide"),
		structural.FieldOf[bool]("WorktreeNewSide"),
	)
}

// TestPathspecStructuralContracts proves the direct pathspec construction,
// selector / structural-selector capability interfaces, separate entry and
// descendant interest answers, and attribute-reader seam (REQ-pathspec-*).
func TestPathspecStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-pathspec-construct",
		"REQ-pathspec-selector",
		"REQ-pathspec-structural-selector",
		"REQ-pathspec-selector-answers",
		"REQ-pathspec-attribute-source",
		"REQ-pathspec-parse-no-read",
	)

	structural.FunctionSignature[func(pathspec.Spec) (pathspec.Pathspec, error)](t, pathspec.New)
	structural.FunctionSignature[func(context.Context, string, pathspec.Scope, ...string) (pathspec.Pathspec, error)](t, pathspec.Parse)
	structural.FunctionSignature[func(context.Context, string, pathspec.Scope, pattern.GlobCompiler, ...string) (pathspec.Pathspec, error)](t, pathspec.ParseWithCompiler)
	structural.FunctionSignature[func(context.Context, string, diff.SubjectKind, attr.Reader) (pathspec.MatchKind, error)](t, pathspec.Pathspec{}.Match)
	structural.FunctionSignature[func(context.Context, string, string, diff.SubjectKind, diff.Shape, attr.Reader) (diff.Selection, error)](t, pathspec.Pathspec{}.SelectTreeEntry)
	structural.FunctionSignature[func(context.Context, diff.Selector, diff.SelectInput) (diff.Selection, error)](t, diff.ApplySelector)
	structural.FunctionSignature[func(context.Context, diff.StructuralSelector, diff.StructuralSelectInput) (diff.Selection, error)](t, diff.ApplyStructuralSelector)
	structural.Implements[attr.Reader](t, (attr.ReaderFunc)(nil))
	structural.Implements[diff.Selector](t, (diff.SelectorFunc)(nil))
	structural.Implements[diff.Selector](t, (*pathspec.Selector)(nil))
	structural.Implements[diff.StructuralSelector](t, (diff.StructuralSelectorFunc)(nil))
	structural.Implements[diff.StructuralSelector](t, (*pathspec.Selector)(nil))
	structural.Implements[diff.DepthAnchorProvider](t, (*pathspec.Selector)(nil))
	structural.ExportedData[pathspec.Spec](t,
		structural.FieldOf[string]("Prefix"),
		structural.FieldOf[pathspec.Scope]("EmptyScope"),
		structural.FieldOf[[]pathspec.ItemSpec]("Items"),
		structural.FieldOf[pattern.GlobCompiler]("GlobCompiler"),
	)
	structural.ExportedData[pathspec.ItemSpec](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[string]("Original"),
		structural.FieldOf[bool]("FromTop"),
		structural.FieldOf[pathspec.PatternMode]("Mode"),
		structural.FieldOf[bool]("CaseFold"),
		structural.FieldOf[bool]("Exclude"),
		structural.FieldOf[[]pathspec.AttrPredicate]("Attrs"),
	)
	structural.ExportedData[diff.Selection](t,
		structural.FieldOf[bool]("Select"),
		structural.FieldOf[diff.DescendantInterest]("Descendants"),
		structural.FieldOf[bool]("StopSiblingScan"),
	)
	structural.ExportedData[diff.SelectInput](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[diff.SubjectKind]("Kind"),
		structural.FieldOf[diff.Shape]("Shape"),
	)
	structural.ExportedData[diff.StructuralSelectInput](t,
		structural.FieldOf[[]string]("Components"),
		structural.FieldOf[diff.SubjectKind]("Kind"),
		structural.FieldOf[diff.Shape]("Shape"),
	)
}

// TestObjectAndSignatureStructuralContracts proves the open signature.Format,
// Signer/Verifier capability seams, and narrow object.Store / UnwrapAs contracts.
func TestObjectAndSignatureStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-object-store-assembly",
		"REQ-signature-format",
		"REQ-signature-verifier",
		"REQ-signature-signer",
		"REQ-signature-signal",
		"REQ-signature-cryptography-seam",
		"REQ-sshsig-adapters",
	)

	structural.Implements[signature.Format](t, signature.OpenPGP)
	structural.Implements[signature.Format](t, signature.X509)
	structural.Implements[signature.Format](t, signature.SSH)
	structural.FunctionSignature[func(string, ...signature.ArmorBlock) (signature.Format, error)](t, signature.NewArmorFormat)
	structural.FunctionSignature[func() []signature.Format](t, signature.DefaultFormats)
	structural.FunctionSignature[func(...signature.Format) error](t, signature.ValidateFormats)
	structural.Implements[signature.Signer](t, (signature.SignerFunc)(nil))
	structural.Implements[signature.Verifier](t, (signature.VerifierFunc)(nil))
	structural.FunctionSignature[func(map[string]signature.Verifier) signature.Verifier](t, signature.MuxVerifier)
	structural.Implements[signature.Verifier](t, signature.MuxVerifier(nil))
	structural.FunctionSignature[func(context.Context, signature.Split, signature.Verifier) (signature.Verdict, error)](t, signature.VerifySplit)
	structural.FunctionSignature[func(context.Context, object.Object, signature.Verifier, ...signature.Format) (signature.Verdict, error)](t, signature.Verify)
	structural.FunctionSignature[func(context.Context, object.Commit, signature.Signer, ...signature.Format) (object.Commit, error)](t, signature.SignCommit)
	structural.FunctionSignature[func(context.Context, object.Tag, signature.Signer, ...signature.Format) (object.Tag, error)](t, signature.SignTag)

	structural.Implements[sshsig.TrustEvaluator](t, (sshsig.TrustEvaluatorFunc)(nil))
	structural.Implements[sshsig.TrustEvaluator](t, sshsig.TrustAny())
	sshAnyVerifier, sshVerifierErr := sshsig.NewVerifier(sshsig.TrustAny(), sshsig.DefaultVerifyOptions())
	if sshVerifierErr != nil {
		t.Fatalf("sshsig.NewVerifier: %v", sshVerifierErr)
	}
	structural.Implements[signature.Verifier](t, sshAnyVerifier)
	structural.FunctionSignature[func([]byte) []byte](t, sshsig.Armor)
	structural.FunctionSignature[func([]byte) ([]byte, error)](t, sshsig.Unarmor)
	structural.FunctionSignature[func(sshsig.Envelope) ([]byte, error)](t, sshsig.EncodeBinary)
	structural.FunctionSignature[func([]byte) (sshsig.Envelope, error)](t, sshsig.DecodeBinary)
	structural.FunctionSignature[func(string, []byte, sshsig.HashAlgorithm, []byte) ([]byte, error)](t, sshsig.Preimage)
	structural.FunctionSignature[func([]byte) (sshsig.PublicKey, error)](t, sshsig.ParsePublicKey)
	structural.FunctionSignature[func(crypto.PublicKey) (sshsig.PublicKey, error)](t, sshsig.PublicKeyFromCrypto)
	structural.FunctionSignature[func([]byte) (*sshsig.Certificate, error)](t, sshsig.ParseCertificate)
	structural.FunctionSignature[func(sshsig.PublicKey, string, ...string) sshsig.UserCertificateSpec](t, sshsig.DefaultUserCertificateSpec)
	structural.FunctionSignature[func(context.Context, sshsig.UserCertificateSpec, crypto.Signer) (*sshsig.Certificate, error)](t, sshsig.BuildUserCertificate)
	structural.FunctionSignature[func() sshsig.VerifyOptions](t, sshsig.DefaultVerifyOptions)
	structural.FunctionSignature[func(context.Context, []byte, []byte, sshsig.VerifyOptions) (sshsig.TrustCandidate, error)](t, sshsig.VerifyBinary)
	structural.FunctionSignature[func(context.Context, []byte, []byte, sshsig.VerifyOptions) (sshsig.TrustCandidate, error)](t, sshsig.VerifyArmored)
	structural.FunctionSignature[func() sshsig.TrustEvaluator](t, sshsig.TrustAny)
	structural.FunctionSignature[func(sshsig.TrustEvaluator, sshsig.VerifyOptions) (signature.Verifier, error)](t, sshsig.NewVerifier)
	structural.FunctionSignature[func() sshsig.SignOptions](t, sshsig.DefaultSignOptions)
	structural.FunctionSignature[func(context.Context, crypto.Signer, []byte, sshsig.SignOptions) ([]byte, error)](t, sshsig.SignBinary)
	structural.FunctionSignature[func(context.Context, crypto.Signer, []byte, sshsig.SignOptions) ([]byte, error)](t, sshsig.SignArmored)
	structural.FunctionSignature[func(crypto.Signer, sshsig.SignOptions) (signature.Signer, error)](t, sshsig.NewSigner)
	structural.ExportedData[sshsig.Envelope](t,
		structural.FieldOf[uint32]("Version"),
		structural.FieldOf[[]byte]("PublicKeyBlob"),
		structural.FieldOf[string]("Namespace"),
		structural.FieldOf[[]byte]("Reserved"),
		structural.FieldOf[sshsig.HashAlgorithm]("HashAlgorithm"),
		structural.FieldOf[[]byte]("SignatureBlob"),
	)
	structural.ExportedData[sshsig.CertificateOption](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[[]byte]("Data"),
	)
	structural.FunctionSignature[func() string](t, (sshsig.PublicKey{}).Fingerprint)
	structural.FunctionSignature[func(sshsig.PublicKey) bool](t, (sshsig.PublicKey{}).Equal)
	structural.FunctionSignature[func() string](t, (*sshsig.Certificate)(nil).Algorithm)
	structural.FunctionSignature[func() ([]byte, error)](t, (*sshsig.Certificate)(nil).SignedPrefixBytes)
	structural.FunctionSignature[func() ([]byte, error)](t, (*sshsig.Certificate)(nil).WireBytes)
	structural.FunctionSignature[func() error](t, (*sshsig.Certificate)(nil).VerifyCA)
	structural.ExportedData[sshsig.UserCertificateSpec](t,
		structural.FieldOf[[]byte]("Nonce"),
		structural.FieldOf[sshsig.PublicKey]("SubjectKey"),
		structural.FieldOf[uint64]("Serial"),
		structural.FieldOf[string]("KeyID"),
		structural.FieldOf[[]string]("Principals"),
		structural.FieldOf[uint64]("ValidAfter"),
		structural.FieldOf[uint64]("ValidBefore"),
		structural.FieldOf[[]sshsig.CertificateOption]("CriticalOptions"),
		structural.FieldOf[[]sshsig.CertificateOption]("Extensions"),
		structural.FieldOf[[]byte]("Reserved"),
		structural.FieldOf[sshsig.SignatureAlgorithm]("RSASignatureAlgorithm"),
	)
	structural.ExportedData[sshsig.VerifyOptions](t,
		structural.FieldOf[string]("Namespace"),
	)
	structural.ExportedData[sshsig.TrustCandidate](t,
		structural.FieldOf[[]byte]("Payload"),
		structural.FieldOf[sshsig.PublicKey]("PublicKey"),
		structural.FieldOf[*sshsig.Certificate]("Certificate"),
		structural.FieldOf[string]("Namespace"),
		structural.FieldOf[[]byte]("Reserved"),
		structural.FieldOf[sshsig.HashAlgorithm]("HashAlgorithm"),
		structural.FieldOf[sshsig.SignatureAlgorithm]("SignatureAlgorithm"),
	)
	structural.ExportedData[sshsig.TrustVerdict](t,
		structural.FieldOf[bool]("Trusted"),
		structural.FieldOf[string]("Principal"),
		structural.FieldOf[string]("KeyID"),
		structural.FieldOf[string]("TrustLevel"),
		structural.FieldOf[[]byte]("RawStatus"),
	)
	structural.ExportedData[sshsig.SignOptions](t,
		structural.FieldOf[string]("Namespace"),
		structural.FieldOf[sshsig.HashAlgorithm]("HashAlgorithm"),
		structural.FieldOf[sshsig.SignatureAlgorithm]("RSASignatureAlgorithm"),
		structural.FieldOf[*sshsig.Certificate]("Certificate"),
	)

	structural.FunctionSignature[func(string) (object.Format, error)](t, object.ParseFormat)
	structural.FunctionSignature[func() object.ID](t, object.SHA1.EmptyBlobID)
	structural.FunctionSignature[func(object.Format, string) error](t, object.ValidatePrefix)
	structural.FunctionSignature[func(object.Kind, []byte) ([]byte, error)](t, objloosecodec.EncodeBytes)
	structural.FunctionSignature[func(context.Context, io.Writer, object.Kind, uint64, io.Reader, int) error](t, objloosecodec.EncodeStream)
	structural.FunctionSignature[func(context.Context, object.Format, io.Reader, string, object.ID, *object.VerifyReport) error](t, objloosecodec.VerifyLooseStream)

	structural.Implements[object.Store](t, (*objmem.Store)(nil))
	structural.Implements[object.Deleter](t, (*objmem.Store)(nil))
	structural.FunctionSignature[func(object.Format, objmem.Options) (*objmem.Store, error)](t, objmem.New)
	structural.Implements[object.Store](t, (*objloose.Store)(nil))
	structural.Implements[object.Deleter](t, (*objloose.Store)(nil))
	structural.FunctionSignature[func(context.Context, string, object.Format, objloose.Options) (*objloose.Store, error)](t, objloose.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, objloose.Options) (*objloose.Store, error)](t, objloose.OpenTree)
	structural.FunctionSignature[func(context.Context, string, object.Format, object.Format, objlooseidx.Options, ...translate.Pair) (*objlooseidx.Table, error)](t, objlooseidx.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, object.Format, objlooseidx.Options, ...translate.Pair) (*objlooseidx.Table, error)](t, objlooseidx.OpenTree)

	structural.Implements[object.Store](t, (*multi.Store)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*multi.Store)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*multi.Store)(nil))
	structural.Implements[object.MemberReaderProvider](t, (*multi.Union)(nil))
	structural.Implements[object.MemberReaderProvider](t, (*multi.Store)(nil))
	structural.FunctionSignature[func(object.Store, ...multi.ReadTier) (*multi.Store, error)](t, multi.NewStore)
	structural.FunctionSignature[func(object.Store, multi.UnionOptions, ...multi.ReadTier) (*multi.Store, error)](t, multi.NewStoreWithOptions)
	structural.FunctionSignature[func(object.Format, multi.TierSource, multi.UnionOptions) (*multi.Union, error)](t, multi.NewDynamicUnion)
	structural.ExportedData[multi.StoreOptions](t,
		structural.FieldOf[int]("MinPrefixHexLen"),
		structural.FieldOf[multi.WriteRouter]("WriteRouter"),
		structural.FieldOf[multi.AgeRefresher]("Refresher"),
		structural.FieldOf[func(context.Context, []object.ID) error]("BeforePublish"),
		structural.FieldOf[object.Deleter]("Deleter"),
		structural.FieldOf[object.Reader]("PrimaryCapabilities"),
	)
	structural.Implements[object.Store](t, (*objpack.Store)(nil))
	structural.Implements[promisor.Source](t, (*objpack.Store)(nil))
	structural.Implements[promisor.Checker](t, (*objpack.Store)(nil))
	structural.Implements[promisor.EvidenceProvider](t, (*objpack.Store)(nil))
	structural.Implements[promisor.PromisedIDMapper](t, (*objpack.Store)(nil))
	structural.Implements[repack.PackSelector](t, (repack.PackSelectorFunc)(nil))
	structural.FunctionSignature[func(bool) repack.PackSelector](t, repack.AllIntoOneSelector)
	structural.FunctionSignature[func(int) repack.PackSelector](t, repack.GeometricSelector)
	structural.FunctionSignature[func() repack.PackSelector](t, repack.UncoveredSelector)
	structural.FunctionSignature[func(uint64) repack.PackSelector](t, repack.MIDXBatchSelector)
	structural.FunctionSignature[func([]byte) []string](t, multi.ParseAlternates)
	structural.FunctionSignature[func([]string) []byte](t, multi.FormatAlternates)
	structural.Implements[object.Formatter](t, (*objmidx.Store)(nil))
	structural.Implements[object.Checker](t, (*objmidx.Store)(nil))
	structural.Implements[object.Reader](t, (*objmidx.Store)(nil))
	structural.Implements[object.PrefixResolver](t, (*objmidx.Store)(nil))
	structural.Implements[object.Scanner](t, (*objmidx.Store)(nil))
	structural.Implements[object.Clock](t, (object.ClockFunc)(nil))
	structural.FunctionSignature[func(time.Time) object.Clock](t, object.FixedClock)
	structural.FunctionSignature[func() object.Clock](t, object.SystemClock)
	structural.FunctionSignature[func(any) (object.Formatter, bool)](t, object.UnwrapAs[object.Formatter])
	structural.FunctionSignature[func(any) (object.Reader, bool)](t, repack.UnwrapAs[object.Reader])
	structural.FunctionSignature[func(time.Time, time.Time, time.Duration) time.Time](t, object.RefreshAge)
	structural.FunctionSignature[func(time.Time, time.Time, bool, time.Duration) time.Time](t, gc.KeptAge)
	structural.Implements[gc.RootSource](t, (gc.RootSourceFunc)(nil))
	structural.Implements[gc.RootSource](t, (reference.RootSourceFunc)(nil))
	structural.FunctionSignature[func() gc.CollectOptions](t, gc.DefaultCollectOptions)
	structural.FunctionSignature[func(context.Context, gc.ClosureInput) (gc.ClosureResult, error)](t, gc.ComputeReachabilityClosure)
	structural.FunctionSignature[func(context.Context, gc.ReachabilityBFSConfig) (map[object.ID]bool, map[object.ID]bool, []gc.AbsentEdge, error)](t, gc.WalkReachabilityBFS)
	structural.FunctionSignature[func(context.Context, object.Reader, gc.CollectOptions) (gc.CollectResult, error)](t, gc.Collect)
	structural.FunctionSignature[func(object.Kind, uint64) ([]byte, error)](t, object.FormatObjectHeader)
	structural.FunctionSignature[func(object.Format, []byte) object.TreeCursor](t, object.NewTreeCursor)
	structural.FunctionSignature[func(context.Context, object.Format, object.Tree, ...object.TreeEdit) (object.Tree, error)](t, object.ModifyTree)
	structural.FunctionSignature[func(context.Context, object.Tree) *object.TreeFS](t, object.NewTreeFS)
	structural.Implements[fs.FS](t, (*object.TreeFS)(nil))
	structural.Implements[fs.ReadDirFS](t, (*object.TreeFS)(nil))
	structural.Implements[fs.ReadFileFS](t, (*object.TreeFS)(nil))
	structural.Implements[fs.StatFS](t, (*object.TreeFS)(nil))
	structural.FunctionSignature[func(context.Context, object.Object) (object.Object, error)](t, object.PeelTag)
	structural.FunctionSignature[func(object.Format, object.Kind, []byte) ([]object.Link, error)](t, object.ReadLinks)
	structural.FunctionSignature[func(context.Context, object.Object) ([]object.Link, error)](t, object.Links)
	structural.FunctionSignature[func(context.Context, object.Checker, func(object.Object) error, ...object.Object) error](t, object.WalkUnpersisted)
	structural.FunctionSignature[func(object.ID, []byte, string, bool) (object.Kind, error)](t, objloosecodec.ParseStoredTypeBytes)
	structural.FunctionSignature[func(object.ID, []byte) (uint64, error)](t, objloosecodec.ParseDeclaredSize)
	structural.FunctionSignature[func(context.Context, object.Reader, string, object.Kind) (object.ID, error)](t, object.ResolvePrefixKind)
	structural.FunctionSignature[func(multi.StagingBase, object.Store) (*multi.StagingOverlay, error)](t, multi.NewStagingOverlay)
	structural.FunctionSignature[func(object.Store) *promisor.Store](t, promisor.WrapStore)
	structural.Implements[object.Store](t, (*promisor.Store)(nil))
	structural.Implements[promisor.Persister](t, (*promisor.Store)(nil))
	structural.Implements[promisor.Checker](t, (*promisor.Store)(nil))
	structural.Implements[promisor.EvidenceProvider](t, (*promisor.Store)(nil))
	structural.Implements[promisor.PromisedIDMapper](t, (*promisor.Store)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*promisor.Store)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*promisor.Store)(nil))
	structural.Implements[promisor.SizeFetcher](t, (promisor.SizeFetcherFunc)(nil))
	structural.FunctionSignature[func(context.Context, object.Reader, ...object.ID) error](t, promisor.Prefetch)
	structural.FunctionSignature[func(context.Context, object.Reader, ...object.ID) (map[object.ID]uint64, error)](t, promisor.FetchSizes)
	structural.FunctionSignature[func() object.StoreID](t, object.NewStoreID)
	structural.FunctionSignature[func() bool](t, (object.StoreID{}).IsSet)
	structural.FunctionSignature[func(object.StoreID, string) *gc.MaintenanceLocker](t, gc.NewMaintenanceLocker)
	structural.FunctionSignature[func(gc.MaintenanceHold, object.StoreID) error](t, gc.ValidateMaintenanceHold)
	structural.FunctionSignature[func(gc.MaintenanceHold, object.StoreID) error](t, gc.ValidateGraphWriteHold)
	structural.FunctionSignature[func(context.Context, repack.PackHost, repack.RemovalRoundOptions) (repack.RemovalRoundResult, error)](t, repack.RunRemovalRound)
	structural.FunctionSignature[func(context.Context, repack.PackHost, ...object.ID) error](t, repack.DeleteObjects)
	structural.FunctionSignature[func(repack.HostConfig) repack.PackHost](t, repack.ComposeHost)
	structural.FunctionSignature[func(repack.PackHost) object.Deleter](t, repack.NewDeleter)
	structural.FunctionSignature[func() midx.CandidateWriteOptions](t, midx.DefaultCandidateWriteOptions)
	structural.FunctionSignature[func(object.Store) object.Store](t, promisor.WrapClassifier)
	structural.FunctionSignature[func(object.Reader) object.Reader](t, promisor.NewClassifierReader)
	structural.FunctionSignature[func(object.Reader, *replace.Map) (*replace.Reader, error)](t, replace.NewReader)
	structural.FunctionSignature[func(context.Context, object.Format, reference.Scanner) (*replace.Map, error)](t, replace.LoadFromRefs)
	structural.Implements[repack.LooseHost](t, (*objloose.Store)(nil))
	structural.Implements[repack.PackBrick](t, (*objpack.Store)(nil))
	structural.Implements[repack.PinDeferrer](t, (*objpack.Store)(nil))
	structural.Implements[repack.ModTimeBumper](t, (*objpack.Store)(nil))
	structural.Implements[repack.PackExporter](t, (*objpack.Store)(nil))
	structural.Implements[midx.PackSource](t, (*objpack.Store)(nil))
	structural.Implements[repack.MIDXHost](t, (*objmidx.Store)(nil))
	structural.Implements[object.PhysicalVerifier](t, (*multi.Union)(nil))
	structural.FunctionSignature[func() repack.RemovalRoundOptions](t, repack.DefaultRemovalRoundOptions)
	structural.FunctionSignature[func() repack.Options](t, repack.DefaultOptions)
	structural.FunctionSignature[func() repack.PruneLooseOptions](t, repack.DefaultPruneLooseOptions)
	structural.FunctionSignature[func() repack.GCOptions](t, repack.DefaultGCOptions)
	structural.FunctionSignature[func() repack.EvictPromisorOptions](t, repack.DefaultEvictPromisorOptions)
	structural.FunctionSignature[func(repack.LooseHost, context.Context) (map[object.ID]time.Time, error)](t, repack.LooseHost.ScanLoose)
	structural.FunctionSignature[func(repack.PinDeferrer, string) bool](t, repack.PinDeferrer.HasActivePins)
	structural.FunctionSignature[func(repack.ModTimeBumper, context.Context, string, time.Time) error](t, repack.ModTimeBumper.BumpPackModTime)
	structural.FunctionSignature[func(repack.PackExporter, context.Context, object.Reader, repack.PackExportSpec) ([]string, error)](t, repack.PackExporter.ExportPacks)
	structural.Implements[repack.AlternatesSource](t, (repack.AlternatesSourceFunc)(nil))
	structural.FunctionSignature[func(repack.AlternatesSource, context.Context) ([]object.Reader, error)](t, repack.AlternatesSource.AlternateReaders)
	structural.FunctionSignature[func(repack.PromisorHost) bool](t, repack.PromisorHost.PromisorConfigured)
	structural.FunctionSignature[func(repack.PromisorHost, context.Context) (map[object.ID]object.ID, error)](t, repack.PromisorHost.PromisedIDMap)
	structural.FunctionSignature[func(repack.DurabilitySyncer, context.Context) error](t, repack.DurabilitySyncer.SyncPriorDurable)
	structural.FunctionSignature[func(repack.InfoPacksSyncer, context.Context) error](t, repack.InfoPacksSyncer.SyncInfoPacksIfPresent)
	structural.FunctionSignature[func(repack.StaleArtifactReclaimer, context.Context, time.Time, bool) ([]string, []string)](t, repack.StaleArtifactReclaimer.ReclaimStaleArtifacts)
	structural.Implements[object.Store](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[object.Deleter](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[object.MemberReaderProvider](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[repack.PromisorEvictor](t, (*gitdir.ObjectStore)(nil))
	structural.FunctionSignature[func(context.Context, repack.Options) (repack.RemovalRoundResult, error)](t, (*gitdir.ObjectStore)(nil).Repack)
	structural.FunctionSignature[func(context.Context, repack.PruneLooseOptions) (repack.RemovalRoundResult, error)](t, (*gitdir.ObjectStore)(nil).PruneLoose)
	structural.FunctionSignature[func(context.Context, repack.RemovalRoundOptions) (repack.MIDXExpireResult, error)](t, (*gitdir.ObjectStore)(nil).ExpireMIDX)
	structural.FunctionSignature[func(context.Context, repack.GCOptions) (repack.RemovalRoundResult, error)](t, (*gitdir.ObjectStore)(nil).GC)
	structural.Implements[object.Store](t, (*translate.TranslatingStore)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*translate.TranslatingReader)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*translate.TranslatingStore)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*translate.TranslatingReader)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*translate.TranslatingStore)(nil))
	structural.Implements[shallow.Source](t, (shallow.SourceFunc)(nil))
	structural.FunctionSignature[func(...object.ID) shallow.Source](t, shallow.StaticSource)
	structural.FunctionSignature[func(context.Context, object.Format, shallow.Source, object.Reader) ([]object.ID, error)](t, shallow.ResolveBoundary)
	structural.Implements[shallow.Store](t, (*objshallow.Store)(nil))
	structural.Implements[shallow.Store](t, (*gitdir.ObjectStore)(nil))
	structural.FunctionSignature[func(context.Context, string, object.Format, object.Store, objshallow.Options) (*objshallow.Store, error)](t, objshallow.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, string, object.Format, object.Store, objshallow.Options) (*objshallow.Store, error)](t, objshallow.OpenTree)
	structural.ExportedData[objshallow.Options](t,
		structural.FieldOf[fsio.SharedPerm]("SharedPerm"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[time.Duration]("LockTimeout"),
		structural.FieldOf[func(context.Context, func(context.Context) error) error]("HoldExclusive"),
		structural.FieldOf[func(context.Context, func(context.Context) error) error]("HoldShared"),
		structural.FieldOf[func(context.Context, []object.ID, shallow.ChangeOptions) error]("PersistUnder"),
		structural.FieldOf[func(context.Context) (map[object.ID]object.ID, []object.ID, error)]("State"),
		structural.FieldOf[func(context.Context, []object.ID) error]("SyncLocal"),
	)
	structural.Implements[promisor.Checker](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[promisor.ConfiguredReporter](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[promisor.EvidenceProvider](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[promisor.PromisedIDMapper](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[promisor.Fetcher](t, (promisor.FetcherFunc)(nil))
	structural.FunctionSignature[func(context.Context, object.Reader) (bool, error)](t, promisor.HasActivePromisor)
	structural.Implements[translate.MappingTable](t, (*translate.MemoryTable)(nil))
	structural.Implements[translate.PairScanner](t, (*translate.MemoryTable)(nil))
	structural.Implements[translate.TableReplacer](t, (*translate.MemoryTable)(nil))
	structural.Implements[translate.MappingTable](t, (*objlooseidx.Table)(nil))
	structural.Implements[translate.PairScanner](t, (*objlooseidx.Table)(nil))
	structural.Implements[translate.TableReplacer](t, (*objlooseidx.Table)(nil))
	structural.FunctionSignature[func([]byte, object.Format, object.Format, string) ([]translate.Pair, error)](t, translate.ParseLooseObjectIdx)
	structural.FunctionSignature[func(object.Format, object.Format, []translate.Pair) ([]byte, error)](t, translate.FormatLooseObjectIdx)
	structural.FunctionSignature[func(object.Format, object.Format, translate.Pair) ([]byte, error)](t, translate.FormatLooseObjectIdxAppendLine)
	structural.Implements[pack.IndexedPackPublisher](t, (*objpack.Store)(nil))
	structural.Implements[pack.IndexedPackPublisher](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pack.PackStreamPublisher](t, (*objpack.Store)(nil))
	structural.Implements[pack.PackStreamPublisher](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pack.PackStreamPublisher](t, (pack.PackStreamPublisherFunc)(nil))
	structural.Implements[pack.ChunkSource](t, (*pack.IndexedPack)(nil))
	structural.Implements[pack.ChunkSource](t, (*objpack.Store)(nil))
	structural.Implements[pack.ChunkSource](t, (*gitdir.ObjectStore)(nil))
	structural.FunctionSignature[func(context.Context, object.Reader) (pack.ChunkSource, bool, error)](t, pack.ResolveChunkSource)
	structural.FunctionSignature[func() pack.ChunkOptions](t, pack.DefaultChunkOptions)
	structural.FunctionSignature[func(context.Context, object.Format, []object.ID, pack.ChunkOptions) ([]object.ID, map[object.ID]bool, error)](t, pack.ValidateChunkOptions)
	structural.FunctionSignature[func() pack.PublishOptions](t, pack.DefaultPublishOptions)
	structural.FunctionSignature[func() pack.IngestOptions](t, pack.DefaultIngestOptions)
	structural.FunctionSignature[func() pack.RecoveryOptions](t, pack.DefaultRecoveryOptions)
	structural.FunctionSignature[func(context.Context, io.Writer, object.Reader, []object.ID, pack.WriteOptions) (*pack.StreamWriteResult, error)](t, pack.WriteTo)
	structural.FunctionSignature[func(context.Context, func(int) (io.WriteCloser, error), object.Reader, []object.ID, pack.WriteOptions) ([]pack.StreamWriteResult, error)](t, pack.WriteSplitTo)
	structural.FunctionSignature[func(context.Context, object.Format, pack.ReaderAtVerifyInput, *object.VerifyReport) error](t, pack.VerifyPackReaderAt)
	structural.FunctionSignature[func() translate.PackIngestOptions](t, translate.DefaultPackIngestOptions)
	structural.FunctionSignature[func(context.Context, *translate.TranslatingStore, io.Reader, translate.PackIngestOptions) (translate.PackPublishResult, error)](t, translate.IngestPack)
	structural.FunctionSignature[func(object.Format, []byte) ([]object.ID, error)](t, midx.ParseChain)
	structural.FunctionSignature[func([]object.ID) []byte](t, midx.FormatChain)
	structural.FunctionSignature[func(object.Format, []byte) (*midx.Decoded, error)](t, midx.OpenView)
	structural.FunctionSignature[func(object.Format, midx.ReaderSource, int) (*midx.MultiPackReader, error)](t, midx.NewMultiPackReader)
	structural.FunctionSignature[func(object.Format, []*midx.Decoded, []midx.PackHandle, int) (*midx.MultiPackReader, error)](t, midx.NewStaticMultiPackReader)
	structural.Implements[pack.StoredEntrySource](t, (*midx.MultiPackReader)(nil))
	structural.Implements[pack.StoredEntrySource](t, (*objmidx.Store)(nil))
	structural.FunctionSignature[func(object.Format, []byte) (*pack.Index, error)](t, pack.OpenIndexView)
	structural.FunctionSignature[func() pack.WriteOptions](t, pack.DefaultWriteOptions)
	structural.FunctionSignature[func() pack.IndexedPackOptions](t, pack.DefaultIndexedPackOptions)
	structural.FunctionSignature[func(io.ReaderAt, int64, *pack.Index, pack.IndexedPackOptions) (*pack.IndexedPack, error)](t, pack.OpenIndexedPack)
	structural.ExportedData[pack.WriteOptions](t,
		structural.FieldOf[uint32]("Version"),
		structural.FieldOf[bool]("ReuseObjects"),
		structural.FieldOf[bool]("ReuseDeltas"),
		structural.FieldOf[bool]("AllowThin"),
		structural.FieldOf[bool]("AllowOFSDelta"),
		structural.FieldOf[bool]("PathWalk"),
		structural.FieldOf[int]("Depth"),
		structural.FieldOf[int]("Window"),
		structural.FieldOf[int]("Threads"),
		structural.FieldOf[int]("CompressionLevel"),
		structural.FieldOf[pack.NameHasher]("NameHasher"),
		structural.FieldOf[int64]("SearchSize"),
		structural.FieldOf[int64]("WindowMemory"),
		structural.FieldOf[int64]("MaxPackSize"),
		structural.FieldOf[[]object.ID]("ReceiverHasIDs"),
		structural.FieldOf[map[object.ID]string]("PathHints"),
		structural.FieldOf[map[object.ID][]string]("IslandMarks"),
		structural.FieldOf[map[string]object.ID]("IslandRefs"),
		structural.FieldOf[pack.IslandClassifier]("IslandClassifier"),
		structural.FieldOf[opt.Val[string]]("CoreIsland"),
	)
	structural.ExportedData[pack.IndexedPackOptions](t,
		structural.FieldOf[object.Reader]("ExternalBaseReader"),
		structural.FieldOf[io.Closer]("Closer"),
		structural.FieldOf[string]("PackName"),
		structural.FieldOf[uint64]("WholeObjectLimit"),
		structural.FieldOf[int]("DeltaChainDepthLimit"),
		structural.FieldOf[uint64]("DeltaResultLimit"),
		structural.FieldOf[int]("ReadChunkBytes"),
		structural.FieldOf[int64]("DeltaBaseCacheBytes"),
	)
	structural.FunctionSignature[func(pack.ReaderAtContext, context.Context, []byte, int64) (int, error)](t, pack.ReaderAtContext.ReadAtContext)
	structural.FunctionSignature[func(context.Context, func(object.ID) error) error](t, (*pack.IndexedPack)(nil).EachInPackOrder)
	structural.FunctionSignature[func(context.Context, func(object.ID) error) error](t, (*objpack.Store)(nil).EachInPackOrder)
	structural.FunctionSignature[func() objmidx.Options](t, objmidx.DefaultOptions)
	structural.FunctionSignature[func(context.Context, string, object.Format, midx.PackSource, objmidx.Options) (*objmidx.Store, error)](t, objmidx.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, midx.PackSource, objmidx.Options) (*objmidx.Store, error)](t, objmidx.OpenTree)
	structural.FunctionSignature[func(*objmidx.Store)](t, (*objmidx.Store).InvalidateCache)
	structural.FunctionSignature[func(*objmidx.Store, context.Context) error](t, (*objmidx.Store).Refresh)
	structural.FunctionSignature[func(*midx.MultiPackReader)](t, (*midx.MultiPackReader).InvalidateCache)
	structural.ExportedData[objmidx.Options](t,
		structural.FieldOf[fsio.SharedPerm]("SharedPerm"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[int]("MinPrefixHexLen"),
		structural.FieldOf[time.Duration]("LockTimeout"),
	)
	structural.FunctionSignature[func() objpack.Options](t, objpack.DefaultOptions)
	structural.FunctionSignature[func(context.Context, string, object.Format, objpack.Options) (*objpack.Store, error)](t, objpack.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, objpack.Options) (*objpack.Store, error)](t, objpack.OpenTree)
	structural.FunctionSignature[func(object.Format, objpack.Options) (*objpack.Store, error)](t, objpack.NewEmpty)
	structural.ExportedData[objpack.Options](t,
		structural.FieldOf[object.Clock]("Clock"),
		structural.FieldOf[int]("MinPrefixHexLen"),
		structural.FieldOf[bool]("ReadReverseIndex"),
		structural.FieldOf[bool]("WriteReverseIndex"),
		structural.FieldOf[bool]("IgnoreCorruptRev"),
		structural.FieldOf[bool]("RequirePackForIdx"),
		structural.FieldOf[bool]("LexicalOrder"),
		structural.FieldOf[int]("IndexVersion"),
		structural.FieldOf[object.Reader]("BaseReader"),
		structural.FieldOf[*objpack.PackPinRegistry]("Pins"),
		structural.FieldOf[fsio.SharedPerm]("SharedPerm"),
		structural.FieldOf[func(*os.File) error]("LockFileExclusive"),
		structural.FieldOf[func(*os.File) error]("UnlockFile"),
		structural.FieldOf[func()]("OnChange"),
		structural.FieldOf[func()]("OnPackRemoved"),
	)
	structural.FunctionSignature[func(*gitdir.ObjectStore)](t, (*gitdir.ObjectStore).InvalidateCache)
	structural.FunctionSignature[func(*gitdir.ReferenceStore)](t, (*gitdir.ReferenceStore).InvalidateCache)
	structural.FunctionSignature[func() objpack.PackfileOptions](t, objpack.DefaultPackfileOptions)
	structural.FunctionSignature[func() objpack.ExportOptions](t, objpack.DefaultExportOptions)
	structural.FunctionSignature[func() gitdir.ObjectOptions](t, gitdir.DefaultObjectOptions)
	structural.ExportedData[gitdir.ObjectOptions](t,
		structural.FieldOf[bool]("CreateDirs"),
		structural.FieldOf[string]("SharedDir"),
		structural.FieldOf[object.Clock]("Clock"),
		structural.FieldOf[int]("MinPrefixHexLen"),
		structural.FieldOf[bool]("Precious"),
		structural.FieldOf[bool]("PromisorConfigured"),
		structural.FieldOf[fsio.SharedPerm]("SharedPerm"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[lockfile.PIDLockOptions]("PIDLock"),
		structural.FieldOf[time.Duration]("ShallowLockTimeout"),
		structural.FieldOf[time.Duration]("MaintenanceLockTimeout"),
		structural.FieldOf[bool]("ReadReverseIndex"),
		structural.FieldOf[bool]("ReadCommitGraph"),
		structural.FieldOf[bool]("ReadBitmaps"),
		structural.FieldOf[bool]("DisableMultiPackIndex"),
		structural.FieldOf[gitdir.CommitGraphOptions]("CommitGraph"),
		structural.FieldOf[gitdir.BitmapOptions]("Bitmap"),
		structural.FieldOf[bool]("PersistSingleAsPack"),
	)
	structural.Implements[object.StoreUnwrapper](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*gitdir.ObjectStore)(nil))
	structural.FunctionSignature[func(context.Context, string, object.Format, gitdir.ObjectOptions) (*gitdir.ObjectStore, error)](t, gitdir.OpenObjects)
	structural.FunctionSignature[func() *check.Catalog](t, objpolicy.Catalog)
	structural.FunctionSignature[func() objpolicy.Options](t, objpolicy.DefaultOptions)
	structural.FunctionSignature[func() objpolicy.Options](t, objpolicy.GitDefaultOptions)
	structural.FunctionSignature[func() objpolicy.Options](t, objpolicy.StrictFsckOptions)
	structural.FunctionSignature[func(context.Context, object.Reader) (object.VerifyReport, error)](t, object.VerifyPhysical)
	structural.FunctionSignature[func(context.Context, object.ID, uint64, io.ReadCloser) io.ReadCloser](t, object.NewCheckedContentStream)
	structural.FunctionSignature[func(object.Format, object.Kind, object.ID, object.Content) object.Content](t, object.NewVerifyingContent)
	structural.FunctionSignature[func(object.Reader) object.Reader](t, object.NewVerifyingReader)
	structural.Implements[object.PhysicalVerifier](t, (*objloose.Store)(nil))
	structural.Implements[object.PhysicalVerifier](t, (*objpack.Store)(nil))
	structural.Implements[object.PhysicalVerifier](t, (*objmidx.Store)(nil))
	structural.Implements[object.PhysicalVerifier](t, (*gitdir.ObjectStore)(nil))
}

// TestMappingTableSeamStructure proves that MappingTable in object/translate
// exposes the exact 7-method bidirectional mapping contract and that
// TranslatingReader in object/translate depends solely on that interface seam
// with zero OS, looseidx, or stores/* coupling.
func TestMappingTableSeamStructure(t *testing.T) {
	t.Parallel()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	fset := token.NewFileSet()
	for _, relDir := range []string{"object/translate"} {
		dir := filepath.Join(repoRoot, filepath.FromSlash(relDir))
		entries, rErr := os.ReadDir(dir)
		if rErr != nil {
			t.Fatalf("ReadDir(%s): %v", relDir, rErr)
		}
		var prodCount int
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			prodCount++
			parsed, pErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
			if pErr != nil {
				t.Fatalf("ParseFile(%s/%s): %v", relDir, name, pErr)
			}
			for _, imp := range parsed.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				if strings.Contains(impPath, "/stores/") || impPath == "os" {
					t.Fatalf("production file %s/%s imports forbidden package %q across MappingTable seam", relDir, name, impPath)
				}
			}
		}
		if prodCount == 0 {
			t.Fatalf("expected production Go files in %s", relDir)
		}
	}

	seamType := reflect.TypeFor[translate.MappingTable]()
	if seamType.Kind() != reflect.Interface {
		t.Fatalf("MappingTable kind = %v, want interface", seamType.Kind())
	}
	requiredMethods := []string{
		"Location",
		"StorageFormat",
		"CompatFormat",
		"LookupStorage",
		"LookupCompat",
		"MatchCompatPrefix",
		"PutPairs",
	}
	if seamType.NumMethod() != len(requiredMethods) {
		t.Fatalf("MappingTable has %d methods, want %d", seamType.NumMethod(), len(requiredMethods))
	}
	methodSet := make(map[string]bool, seamType.NumMethod())
	for i := range seamType.NumMethod() {
		methodSet[seamType.Method(i).Name] = true
	}
	for _, want := range requiredMethods {
		if !methodSet[want] {
			t.Fatalf("MappingTable interface missing required method %q", want)
		}
	}

	readerType := reflect.TypeFor[translate.TranslatingReader]()
	if readerType.Kind() != reflect.Struct {
		t.Fatalf("TranslatingReader kind = %v, want struct", readerType.Kind())
	}
	fld, ok := readerType.FieldByName("table")
	if !ok || fld.Type != seamType {
		t.Fatalf("TranslatingReader must depend on MappingTable interface seam (found=%v)", ok)
	}
}

// TestPackIslandStructuralContracts proves the narrow delta-island and pack/delta
// capability contracts across object/delta, object/pack, and object/pack/island.
func TestPackIslandStructuralContracts(t *testing.T) {
	t.Parallel()
	structural.Implements[delta.CandidateFilter](t, (delta.CandidateFilterFunc)(nil))
	structural.FunctionSignature[func() delta.SearchOptions](t, delta.DefaultSearchOptions)
	structural.FunctionSignature[func([]byte) func(context.Context) ([]byte, error)](t, delta.StaticWindowContent)
	structural.Implements[pack.NameHasher](t, (pack.NameHasherFunc)(nil))
	structural.Implements[pack.BaseAdmitter](t, (pack.BaseAdmitterFunc)(nil))
	structural.FunctionSignature[func(pack.RandomAccessStorage) *pack.FileBackingStorage](t, pack.NewFileBackingStorage)
	structural.FunctionSignature[func() object.Validator](t, pack.LinkValidator)
	structural.Implements[pack.IslandClassifier](t, (*island.Classifier)(nil))
	structural.Implements[pack.IslandClassifier](t, (pack.IslandClassifierFunc)(nil))
	structural.FunctionSignature[func() island.Options](t, island.DefaultOptions)
	structural.FunctionSignature[func(context.Context, regex.Compiler, []island.Rule, island.Options) (*island.Classifier, error)](t, island.Compile)
}

// TestNamespaceStructuralContracts proves REQ-architecture-compose and REQ-architecture-substitution
// for opt-in multi-tenant reference/namespace composition over any reference.Store.
func TestNamespaceStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-architecture-compose", "REQ-architecture-substitution")

	structural.FunctionSignature[func(string) (namespace.Prefix, error)](t, namespace.NewPrefix)
	structural.FunctionSignature[func(string) namespace.Prefix](t, namespace.MustNewPrefix)
	structural.FunctionSignature[func(reference.Store, namespace.Prefix) reference.Store](t, namespace.Wrap)
}

// TestReferenceStructuralContracts proves the structural API and capability
// requirements of docs/specs/references/{store,files,reftable}.md.
func TestReferenceStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-reference-verify",
		"REQ-reference-native-operation",
		"REQ-reference-native-access",
		"REQ-reference-history-inputs",
		"REQ-reference-migrate-inputs",
		"REQ-reference-transaction-callback",
		"REQ-reference-transaction-provider",
		"REQ-reference-states",
		"REQ-reference-files-groups",
		"REQ-reference-files-list-property",
		"REQ-reference-files-case-property",
		"REQ-reference-files-history-property",
		"REQ-reference-files-transition-refused",
		"REQ-reference-files-history-size",
		"REQ-reference-files-membership",
		"REQ-reference-files-native-lock",
		"REQ-reference-files-packed-lock",
		"REQ-reftable-groups",
		"REQ-reftable-list-property",
		"REQ-reftable-case-property",
		"REQ-reftable-history-property",
		"REQ-reftable-transition-refused",
		"REQ-reftable-history-size",
		"REQ-reftable-native-lock",
		"REQ-reftable-compact-locks",
	)

	// REQ-reference-verify
	structural.FunctionSignature[func() *check.Catalog](t, fsck.RefCatalog)
	structural.FunctionSignature[func(context.Context, reference.Source, check.Policy, fsck.RefVerifyOptions) (fsck.RefVerifyReport, error)](t, fsck.VerifyRefs)
	structural.FunctionSignature[func(context.Context, reference.Source, check.ResolvedPolicy, fsck.RefVerifyOptions) (fsck.RefVerifyReport, error)](t, fsck.VerifyRefsResolved)
	structural.FunctionSignature[func() fsck.RefVerifyOptions](t, fsck.DefaultRefVerifyOptions)
	structural.ExportedData[fsck.RefVerifyOptions](t,
		structural.FieldOf[bool]("CheckNames"),
		structural.FieldOf[bool]("CheckTargets"),
		structural.FieldOf[func(string, bool) bool]("VerifyRefName"),
	)
	structural.FunctionSignature[func(object.Format, check.ResolvedPolicy, string, string, []byte, fsck.RefVerifyOptions) []fsck.RefFinding](t, fsck.VerifyLooseRefPayload)
	structural.FunctionSignature[func(object.Format, check.ResolvedPolicy, string, []byte, fsck.RefVerifyOptions) ([]fsck.RefFinding, bool)](t, fsck.VerifyPackedRefs)
	structural.FunctionSignature[func(context.Context, string, *reftable.TableReader, check.ResolvedPolicy, fsck.RefVerifyOptions) (fsck.RefVerifyReport, error)](t, fsck.VerifyReftable)
	structural.FunctionSignature[func(context.Context, object.Format, []reftable.StackTable, check.ResolvedPolicy, string, func(string) string, fsck.RefVerifyOptions) (fsck.RefVerifyReport, error)](t, fsck.VerifyReftableStack)
	structural.ExportedData[fsck.RefFinding](t,
		structural.FieldOf[check.ID]("Check"),
		structural.FieldOf[check.Severity]("DefaultSeverity"),
		structural.FieldOf[check.Severity]("EffectiveSeverity"),
		structural.FieldOf[string]("RefName"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[int]("Line"),
		structural.FieldOf[string]("Detail"),
		structural.FieldOf[[]byte]("Evidence"),
	)
	structural.FunctionSignature[func(context.Context, object.Format, reference.StoreProperties, map[string]reference.SnapshotEntry, reference.Batch, reference.Validator) (reference.PlannedBatch, error)](t, reference.PlanBatch)
	structural.FunctionSignature[func(object.Format, reference.Name, reflog.Entry) ([]byte, error)](t, reflog.FormatLogEntry)

	// REQ-reference-native-operation & REQ-reference-native-access
	structural.FunctionSignature[func(string) (reference.Name, error)](t, reference.NewName)
	structural.FunctionSignature[func(string) reference.Name](t, reference.MustNewName)
	structural.FunctionSignature[func(string) (reference.Name, error)](t, refpolicy.ParseName)
	structural.FunctionSignature[func(string) reference.Name](t, refpolicy.MustName)
	structural.FunctionSignature[func(reference.Store, reference.Validator) reference.Store](t, reference.WrapValidator)
	structural.FunctionSignature[func(reference.Updater, reference.Validator) reference.Updater](t, reference.WrapUpdater)
	structural.FunctionSignature[func(refpolicy.Options) reference.Validator](t, refpolicy.NewValidator)
	structural.FunctionSignature[func() refpolicy.Options](t, refpolicy.DefaultOptions)
	structural.ExportedData[refpolicy.Options](t,
		structural.FieldOf[refpolicy.Profile]("Profile"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[bool]("RequireHeldObjects"),
		structural.FieldOf[bool]("AllowMetadataPaths"),
	)
	structural.FunctionSignature[func(context.Context, reference.Reader, reference.Name) (reference.Resolution, error)](t, reference.Resolve)
	structural.FunctionSignature[func(context.Context, reference.Reader, reference.Name, reference.ResolveOptions) (reference.Resolution, error)](t, reference.ResolveWithOptions)
	structural.FunctionSignature[func() reference.ResolveOptions](t, reference.DefaultResolveOptions)
	structural.ExportedData[reference.ResolveOptions](t,
		structural.FieldOf[int]("MaxSymrefDepth"),
		structural.FieldOf[reference.Validator]("Validator"),
	)
	structural.Implements[reference.Store](t, (*refmem.PureStore)(nil))
	structural.Implements[reference.Store](t, (*refmem.Store)(nil))
	structural.Implements[reference.Reader](t, (*refmem.Store)(nil))
	structural.Implements[reference.Scanner](t, (*refmem.Store)(nil))
	structural.Implements[reference.Updater](t, (*refmem.Store)(nil))
	structural.Implements[reference.ValidatorBindable](t, (*refmem.PureStore)(nil))
	structural.Implements[reference.ValidatorBindable](t, (*refmem.Store)(nil))
	structural.Implements[reference.RawViewProvider](t, (*refmem.PureStore)(nil))
	structural.Implements[reference.RawViewProvider](t, (*refmem.Store)(nil))
	structural.Implements[reference.Store](t, (*partition.Store)(nil))
	structural.Implements[partition.Provider](t, (*partition.Store)(nil))
	structural.Implements[partition.PhysicalViewProvider](t, (*partition.Store)(nil))
	structural.Implements[reference.ValidatorReporter](t, (*partition.Store)(nil))
	structural.Implements[reference.StoreIdentityReporter](t, (*partition.Store)(nil))
	structural.Implements[reference.StoreRegionReporter](t, (*partition.Store)(nil))
	structural.Implements[reference.ValidatorBindable](t, (*partition.Store)(nil))
	structural.Implements[reference.ValidatorBindable](t, (*reffiles.Store)(nil))
	structural.Implements[reference.ValidatorBindable](t, (*refreftable.Store)(nil))
	structural.Implements[reference.ValidatorBindable](t, (*gitdir.ReferenceStore)(nil))
	structural.Implements[reference.RawViewProvider](t, (*partition.Store)(nil))
	structural.Implements[reference.RawViewProvider](t, (*reffiles.Store)(nil))
	structural.Implements[reference.RawViewProvider](t, (*refreftable.Store)(nil))
	structural.Implements[reference.RawViewProvider](t, (*gitdir.ReferenceStore)(nil))
	structural.Implements[reference.Formatter](t, (*reftable.StackReader)(nil))
	structural.Implements[reference.Reader](t, (*reftable.StackReader)(nil))
	structural.Implements[reference.Scanner](t, (*reftable.StackReader)(nil))
	structural.Implements[reflog.HistoryReader](t, (*reftable.StackReader)(nil))
	structural.Implements[reference.ObjectIndexReader](t, (*reftable.StackReader)(nil))

	// REQ-reference-history-inputs
	structural.Implements[reflog.Store](t, (*refmem.Store)(nil))
	structural.Implements[reference.CapabilityInterceptor](t, (*partition.Store)(nil))
	structural.Implements[reflog.Backend](t, (*refmem.MemBackend)(nil))
	structural.FunctionSignature[func(reference.Store, reflog.Backend) reference.Store](t, reflog.Attach)
	structural.FunctionSignature[func(reference.Store, reflog.Backend, reflog.AttachOptions) reference.Store](t, reflog.AttachWithOptions)
	structural.FunctionSignature[func() reflog.AttachOptions](t, reflog.DefaultAttachOptions)
	structural.ExportedData[reflog.AppendRequest](t,
		structural.FieldOf[reference.Name]("Name"),
		structural.FieldOf[object.ID]("OldID"),
		structural.FieldOf[object.ID]("NewID"),
		structural.FieldOf[object.Identity]("Committer"),
		structural.FieldOf[string]("Message"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
	)
	structural.ExportedData[reflog.DeleteRequest](t,
		structural.FieldOf[reference.Name]("Name"),
		structural.FieldOf[bool]("RemoveAll"),
		structural.FieldOf[[]int]("Ordinals"),
		structural.FieldOf[reflog.Predicate]("Predicate"),
		structural.FieldOf[reference.Expectation]("ExpectedRef"),
		structural.FieldOf[reflog.Expectation]("ExpectedHistory"),
		structural.FieldOf[bool]("Rewrite"),
		structural.FieldOf[bool]("UpdateTip"),
		structural.FieldOf[bool]("DeleteRefIfEmpty"),
		structural.FieldOf[bool]("DeleteRef"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
	)
	structural.FunctionSignature[func(context.Context, reference.Store, reference.Name, reference.Name, reference.TransferOptions) (reference.BatchResult, error)](t, reference.Rename)
	structural.FunctionSignature[func(context.Context, reference.Store, reference.Name, reference.Name, reference.TransferOptions) (reference.BatchResult, error)](t, reference.Copy)
	structural.FunctionSignature[func() reference.TransferOptions](t, reference.DefaultTransferOptions)
	structural.ExportedData[reference.TransferOptions](t,
		structural.FieldOf[reference.Expectation]("OldSource"),
		structural.FieldOf[reference.Expectation]("OldDestination"),
		structural.FieldOf[reference.Name]("RetargetSymref"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
		structural.FieldOf[reference.TransactionHook]("Callback"),
	)
	structural.ExportedData[reflog.TransferRequest](t,
		structural.FieldOf[reference.Name]("Source"),
		structural.FieldOf[reference.Name]("Destination"),
		structural.FieldOf[bool]("Copy"),
		structural.FieldOf[reference.Expectation]("OldSource"),
		structural.FieldOf[reference.Expectation]("OldDestination"),
		structural.FieldOf[reflog.Expectation]("ExpectedSourceHistory"),
		structural.FieldOf[object.Identity]("Committer"),
		structural.FieldOf[string]("Message"),
		structural.FieldOf[bool]("RecordLog"),
		structural.FieldOf[opt.Val[reference.Name]]("RetargetSymref"),
		structural.FieldOf[bool]("RecordSymrefLog"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
	)
	structural.ExportedData[reflog.Input](t,
		structural.FieldOf[object.Identity]("Committer"),
		structural.FieldOf[string]("Message"),
		structural.FieldOf[opt.Val[string]]("SymrefMessage"),
	)

	// REQ-reference-migrate-inputs
	structural.FunctionSignature[func(context.Context, reference.Store, reference.Store) error](t, reference.Migrate)
	structural.FunctionSignature[func(context.Context, reference.Store, reference.Store, reflog.MigrateOptions) error](t, reflog.Migrate)
	structural.FunctionSignature[func() reflog.MigrateOptions](t, reflog.DefaultMigrateOptions)
	structural.ExportedData[reflog.MigrateOptions](t,
		structural.FieldOf[bool]("DropHistory"),
	)

	// REQ-reference-transaction-callback & REQ-reference-transaction-provider
	structural.Implements[reference.TransactionHook](t, (reference.TransactionHookFunc)(nil))
	structural.ExportedData[reference.Batch](t,
		structural.FieldOf[[]reference.Update]("Updates"),
		structural.FieldOf[bool]("Partial"),
		structural.FieldOf[int]("MaxSymrefDepth"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
		structural.FieldOf[reference.TransactionHook]("Callback"),
		structural.FieldOf[bool]("SuppressCommitNote"),
		structural.FieldOf[bool]("SkipObjectCheck"),
	)
	structural.ExportedData[reflog.Batch](t,
		structural.FieldOf[[]reflog.BatchUpdate]("Updates"),
		structural.FieldOf[bool]("Partial"),
		structural.FieldOf[int]("MaxSymrefDepth"),
		structural.FieldOf[opt.Val[reference.Name]]("TrackedSymref"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
		structural.FieldOf[reference.TransactionHook]("Callback"),
		structural.FieldOf[bool]("SuppressCommitNote"),
		structural.FieldOf[bool]("SkipObjectCheck"),
	)
	structural.ExportedData[reference.TransactionEvent](t,
		structural.FieldOf[reference.TransactionPhase]("Phase"),
		structural.FieldOf[[]reference.TransactionUpdate]("Updates"),
		structural.FieldOf[[]string]("HeldLocks"),
		structural.FieldOf[[]reference.TransactionUnit]("LayoutUnits"),
	)

	// REQ-reference-states & layout-specific PropertyReporter / lock / membership surfaces
	structural.Implements[reference.PropertyReporter](t, (*refmem.PureStore)(nil))
	structural.Implements[reference.PropertyReporter](t, (*refmem.Store)(nil))
	structural.Implements[reflog.PropertyReporter](t, (*refmem.Store)(nil))
	structural.Implements[reference.PeeledScanner](t, (*refmem.Store)(nil))
	structural.Implements[reference.Store](t, (*reffiles.Store)(nil))
	structural.Implements[reflog.Store](t, (*reffiles.Store)(nil))
	structural.Implements[reference.PropertyReporter](t, (*reffiles.Store)(nil))
	structural.Implements[reflog.PropertyReporter](t, (*reffiles.Store)(nil))
	structural.Implements[reference.ExtraRootSource](t, (*reffiles.Store)(nil))
	structural.Implements[reference.PeeledScanner](t, (*reffiles.Store)(nil))
	structural.Implements[files.PhysicalInspector](t, (*reffiles.Store)(nil))
	structural.Implements[files.AutoPackPolicy](t, (files.AutoPackPolicyFunc)(nil))
	structural.FunctionSignature[func() files.AutoPackPolicy](t, files.DefaultAutoPackPolicy)
	structural.Implements[partition.PeerCoordinator](t, (*reffiles.Store)(nil))
	structural.Implements[reftable.CompactionPolicy](t, (reftable.CompactionPolicyFunc)(nil))
	structural.FunctionSignature[func() reftable.CompactionPolicy](t, reftable.DefaultCompactionPolicy)
	structural.FunctionSignature[func(context.Context, object.Format, []reftable.CompactionTableInfo, int, reftable.CompactionPolicy) (reftable.CompactionSelection, error)](t, reftable.SelectCompaction)
	structural.FunctionSignature[func(string) bool](t, reftable.IsValidTableName)
	structural.Implements[reference.Store](t, (*reftable.StackStore)(nil))
	structural.Implements[reference.PeeledScanner](t, (*reftable.StackStore)(nil))
	structural.Implements[reference.PeeledScanner](t, (*reftable.StackReader)(nil))
	structural.Implements[reference.Store](t, (*refreftable.Store)(nil))
	structural.Implements[reflog.Store](t, (*refreftable.Store)(nil))
	structural.Implements[reference.PropertyReporter](t, (*refreftable.Store)(nil))
	structural.Implements[reflog.PropertyReporter](t, (*refreftable.Store)(nil))
	structural.Implements[reference.ObjectIndexReader](t, (*refreftable.Store)(nil))
	structural.Implements[reference.PeeledScanner](t, (*refreftable.Store)(nil))
	structural.Implements[reftable.PhysicalStackInspector](t, (*refreftable.Store)(nil))
	structural.Implements[partition.PeerCoordinator](t, (*refreftable.Store)(nil))
	structural.Implements[reference.Store](t, (*gitdir.ReferenceStore)(nil))
	structural.Implements[partition.Provider](t, (*gitdir.ReferenceStore)(nil))
	structural.Implements[partition.PhysicalViewProvider](t, (*gitdir.ReferenceStore)(nil))
	structural.Implements[reference.CapabilityInterceptor](t, (*gitdir.ReferenceStore)(nil))
	structural.FunctionSignature[func(reference.Store, partition.Options) *partition.Store](t, partition.New)
	structural.FunctionSignature[func(context.Context, string, object.Format, reffiles.Options) (*reffiles.Store, error)](t, reffiles.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, reffiles.Options) (*reffiles.Store, error)](t, reffiles.OpenTree)
	structural.FunctionSignature[func(context.Context, reffiles.PartitionOptions) (*partition.Store, error)](t, reffiles.OpenPartition)
	structural.FunctionSignature[func(context.Context, *partition.Store, reffiles.PeerOptions) (*partition.Store, error)](t, reffiles.OpenPeer)
	structural.FunctionSignature[func() reffiles.Options](t, reffiles.DefaultOptions)
	structural.FunctionSignature[func(context.Context, string, object.Format, refreftable.Options) (*refreftable.Store, error)](t, refreftable.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, object.Format, refreftable.Options) (*refreftable.Store, error)](t, refreftable.OpenTree)
	structural.FunctionSignature[func(context.Context, refreftable.PartitionOptions) (*partition.Store, error)](t, refreftable.OpenPartition)
	structural.FunctionSignature[func(context.Context, *partition.Store, refreftable.PeerOptions) (*partition.Store, error)](t, refreftable.OpenPeer)
	structural.FunctionSignature[func() refreftable.Options](t, refreftable.DefaultOptions)
	structural.FunctionSignature[func(object.Format, refmem.Options) (*refmem.Store, error)](t, refmem.New)
	structural.FunctionSignature[func(object.Format, refmem.Options) (*refmem.PureStore, error)](t, refmem.NewPure)
	structural.FunctionSignature[func(object.Format, reflog.Properties) (*refmem.MemBackend, error)](t, refmem.NewMemBackend)
	structural.FunctionSignature[func(context.Context, string, object.Format, gitdir.ReferenceOptions) (*gitdir.ReferenceStore, error)](t, gitdir.OpenReferences)
	structural.FunctionSignature[func() gitdir.ReferenceOptions](t, gitdir.DefaultReferenceOptions)
	structural.FunctionSignature[func() string](t, (*gitdir.ReferenceStore)(nil).CommonDir)
	structural.FunctionSignature[func() string](t, (*gitdir.ReferenceStore)(nil).StorageRoot)
	structural.ExportedData[reference.StoreProperties](t,
		structural.FieldOf[reference.AtomicScope]("AtomicScope"),
		structural.FieldOf[bool]("ScanSnapshot"),
		structural.FieldOf[bool]("CaseConflictsPossible"),
		structural.FieldOf[[]reference.RefusedTransition]("RefusedTransitions"),
	)
	structural.ExportedData[reflog.Properties](t,
		structural.FieldOf[reflog.Retention]("Retention"),
		structural.FieldOf[int]("MaxEntryBytes"),
		structural.FieldOf[int]("MaxRecordBytes"),
		structural.FieldOf[reference.Name]("TrackedSymref"),
		structural.FieldOf[reference.Name]("RetargetSymref"),
	)
	structural.ExportedData[reffiles.Options](t,
		structural.FieldOf[reference.Validator]("Validator"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[time.Duration]("LooseLockTimeout"),
		structural.FieldOf[time.Duration]("PackedLockTimeout"),
		structural.FieldOf[time.Duration]("CoordinationLockTimeout"),
		structural.FieldOf[reffiles.CaseSensitivity]("CaseSensitivity"),
		structural.FieldOf[bool]("EnablePackedRefs"),
		structural.FieldOf[func(string, bool) bool]("IgnorePath"),
		structural.FieldOf[func(string, bool) bool]("MemberFilter"),
		structural.FieldOf[func(string, bool) bool]("VerifyRefName"),
		structural.FieldOf[func(string) bool]("RetainEmptyDir"),
		structural.FieldOf[func(string) bool]("SymlinkTargetMatcher"),
		structural.FieldOf[func(reference.Name) bool]("ExcludeNames"),
		structural.FieldOf[func(reference.Name) bool]("ExcludePackedNames"),
		structural.FieldOf[reference.Name]("TrackedSymref"),
		structural.FieldOf[reference.Name]("RetargetSymref"),
		structural.FieldOf[string]("AccessBoundary"),
		structural.FieldOf[string]("RepoDir"),
		structural.FieldOf[reference.StoreID]("CoordinationOwner"),
		structural.FieldOf[func() time.Time]("Now"),
		structural.FieldOf[time.Duration]("TransferGracePeriod"),
	)
	structural.ExportedData[reffiles.PartitionOptions](t,
		structural.FieldOf[string]("PrivateDir"),
		structural.FieldOf[string]("SharedDir"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[reffiles.Options]("Files"),
		structural.FieldOf[string]("PrivateAccessBoundary"),
		structural.FieldOf[func(reference.Name) bool]("PrivateNames"),
		structural.FieldOf[func(string) string]("QualifyPrivate"),
		structural.FieldOf[string]("SharedUnexamined"),
	)
	structural.ExportedData[reffiles.PeerOptions](t,
		structural.FieldOf[string]("PrivateDir"),
		structural.FieldOf[string]("AccessBoundary"),
		structural.FieldOf[func(string) string]("QualifyPrivate"),
		structural.FieldOf[string]("SharedUnexamined"),
	)
	structural.Implements[reffiles.Peeler](t, (reffiles.PeelerFunc)(nil))
	structural.ExportedData[reffiles.PackOptions](t,
		structural.FieldOf[[]pattern.Matcher]("Include"),
		structural.FieldOf[[]pattern.Matcher]("Exclude"),
		structural.FieldOf[bool]("Prune"),
		structural.FieldOf[reffiles.Peeler]("Peel"),
		structural.FieldOf[pattern.Matcher]("PeelTraitMatcher"),
		structural.FieldOf[opt.Val[time.Duration]]("LooseLockTimeout"),
		structural.FieldOf[opt.Val[time.Duration]]("PackedLockTimeout"),
	)
	structural.ExportedData[partition.Options](t,
		structural.FieldOf[reference.Store]("Private"),
		structural.FieldOf[pattern.Matcher]("PrivateNames"),
		structural.FieldOf[reference.Validator]("Validator"),
		structural.FieldOf[opt.Val[reference.StoreProperties]]("Properties"),
		structural.FieldOf[opt.Val[reflog.Properties]]("ReflogProperties"),
		structural.FieldOf[reference.StoreID]("StoreIdentity"),
		structural.FieldOf[[]reference.StoreRegion]("Regions"),
		structural.FieldOf[partition.BatchHook]("BatchHook"),
		structural.FieldOf[partition.BatchLogHook]("BatchLogHook"),
		structural.FieldOf[partition.TransferHook]("TransferHook"),
		structural.FieldOf[func(string) string]("QualifyPrivate"),
		structural.FieldOf[string]("PrivateStackLabel"),
		structural.FieldOf[string]("SharedUnexamined"),
	)
	structural.ExportedData[gitdir.ReferenceOptions](t,
		structural.FieldOf[string]("StorageRoot"),
		structural.FieldOf[string]("WorktreeDir"),
		structural.FieldOf[string]("WorktreeID"),
		structural.FieldOf[gitdir.RefBackend]("Backend"),
		structural.FieldOf[reffiles.Options]("Files"),
		structural.FieldOf[refreftable.Options]("Reftable"),
		structural.FieldOf[func(reference.Name) bool]("PrivateNames"),
	)
	structural.ExportedData[refreftable.Options](t,
		structural.FieldOf[reftable.WriterOptions]("Writer"),
		structural.FieldOf[int]("CompactionFactor"),
		structural.FieldOf[reftable.CompactionPolicy]("CompactionPolicy"),
		structural.FieldOf[time.Duration]("LockTimeout"),
		structural.FieldOf[time.Duration]("CoordinationLockTimeout"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[reference.Validator]("Validator"),
		structural.FieldOf[func(reference.Name) bool]("ExcludeNames"),
		structural.FieldOf[reference.Name]("TrackedSymref"),
		structural.FieldOf[reference.Name]("RetargetSymref"),
		structural.FieldOf[reference.StoreID]("CoordinationOwner"),
	)
	structural.ExportedData[refreftable.PartitionOptions](t,
		structural.FieldOf[string]("PrivateStackDir"),
		structural.FieldOf[string]("SharedStackDir"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[refreftable.Options]("Reftable"),
		structural.FieldOf[func(reference.Name) bool]("PrivateNames"),
		structural.FieldOf[func(string) string]("QualifyPrivate"),
		structural.FieldOf[string]("PrivateStackLabel"),
		structural.FieldOf[string]("SharedUnexamined"),
	)
	structural.ExportedData[refreftable.PeerOptions](t,
		structural.FieldOf[string]("PrivateStackDir"),
		structural.FieldOf[func(string) string]("QualifyPrivate"),
		structural.FieldOf[string]("PrivateStackLabel"),
		structural.FieldOf[string]("SharedUnexamined"),
	)
	structural.FunctionSignature[func() reftable.CompactOptions](t, reftable.DefaultCompactOptions)
	structural.ExportedData[reftable.CompactOptions](t,
		structural.FieldOf[bool]("Auto"),
		structural.FieldOf[int]("Factor"),
		structural.FieldOf[reftable.CompactionPolicy]("Policy"),
		structural.FieldOf[int]("Start"),
		structural.FieldOf[int]("End"),
		structural.FieldOf[opt.Val[reftable.WriterOptions]]("Writer"),
		structural.FieldOf[opt.Val[time.Duration]]("LockTimeout"),
		structural.FieldOf[bool]("ReleaseListLockDuringWrite"),
	)

	// REQ-reftable-history-size
	structural.FunctionSignature[func(object.Format, reference.Name, reflog.Entry) error](t, reftable.ValidateHistoryEntry)
	structural.FunctionSignature[func(object.Format, string, reflog.Entry, bool) int](t, reftable.HistoryRecordUncompressedSize)
}

// TestOracleStructuralContracts proves REQ-conformance-pin-one-place on the single
// authoritative Git oracle pin and harness surface in internal/testoracle.
func TestOracleStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-conformance-pin-one-place")

	structural.FunctionSignature[func() testoracle.GitPinSpec](t, testoracle.DefaultGitPin)
	structural.FunctionSignature[func() testoracle.LFSPinSpec](t, testoracle.DefaultLFSPin)
	structural.ExportedData[testoracle.LFSPinSpec](t,
		structural.FieldOf[string]("Version"),
		structural.FieldOf[string]("VersionPrefix"),
	)
	structural.FunctionSignature[func(func(string) (string, bool), string, testoracle.GitPinSpec) (string, bool, error)](t, testoracle.ResolveGitBinaryPath)
	structural.FunctionSignature[func(context.Context, string, testoracle.GitPinSpec, testoracle.LibcProbeFunc) (*testoracle.AdmittedGit, error)](t, testoracle.CheckGitBinary)
	structural.FunctionSignature[func(context.Context, func(string) (string, bool), string, testoracle.GitPinSpec, testoracle.LibcProbeFunc) (*testoracle.AdmittedGit, error)](t, testoracle.AdmitGitBinary)
	structural.FunctionSignature[func(testing.TB) *testoracle.AdmittedGit](t, testoracle.RequireGit)
	structural.FunctionSignature[func(testing.TB, string, ...string) string](t, testoracle.RequireTool)
	structural.FunctionSignature[func(testing.TB, ...testoracle.HarnessOption) *testoracle.Harness](t, testoracle.NewHarness)
	structural.FunctionSignature[func(context.Context, string, testoracle.ProvisionOptions) (string, error)](t, testoracle.ProvisionSource)
	structural.FunctionSignature[func(context.Context, string, testoracle.ProvisionOptions) (*testoracle.AdmittedGit, error)](t, testoracle.ProvisionGit)
	structural.ExportedData[testoracle.StepIdentity](t,
		structural.FieldOf[string]("AuthorName"),
		structural.FieldOf[string]("AuthorEmail"),
		structural.FieldOf[string]("AuthorDate"),
		structural.FieldOf[string]("CommitterName"),
		structural.FieldOf[string]("CommitterEmail"),
		structural.FieldOf[string]("CommitterDate"),
	)

	assertSinglePlaceOraclePinAndFirstPrinciplesHygiene(t)
}

func gitMajorMinorIdent(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return "Git" + parts[0] + parts[1]
	}
	return "Git" + strings.ReplaceAll(version, ".", "")
}

func extractEmbeddedVersion(spec string) string {
	re := regexp.MustCompile(`[0-9]+\.[0-9]+(?:\.[0-9]+)?`)
	return re.FindString(spec)
}

func assertSinglePlaceOraclePinAndFirstPrinciplesHygiene(t *testing.T) {
	t.Helper()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	pin := testoracle.DefaultGitPin()
	lfsPin := testoracle.DefaultLFSPin()
	if len(pin.Commit) < 40 {
		t.Fatalf("DefaultGitPin().Commit = %q, want >= 40 hex chars", pin.Commit)
	}
	verIdent := gitMajorMinorIdent(pin.Version)
	commitShort := pin.Commit[:8]

	requiredVersions := []struct {
		label string
		val   string
	}{
		{"GitPin.Version", pin.Version},
		{"GitPin.Compressor", extractEmbeddedVersion(pin.Compressor)},
		{"GitPin.Libc", extractEmbeddedVersion(pin.Libc)},
		{"LFSPin.Version", lfsPin.Version},
	}
	versionAlternates := make([]string, 0, len(requiredVersions))
	for _, rv := range requiredVersions {
		if rv.val == "" {
			t.Fatalf("empty version extracted from %s", rv.label)
		}
		versionAlternates = append(versionAlternates, regexp.QuoteMeta(rv.val))
	}
	bannedVersionRe := regexp.MustCompile(`(?:^|[^0-9.])(?:` + strings.Join(versionAlternates, "|") + `)(?:$|[^0-9.])`)

	bannedLiterals := []string{
		pin.Commit,
		commitShort,
		pin.Compressor,
		pin.Libc,
		lfsPin.VersionPrefix,
		verIdent,
		strings.ToLower(verIdent),
	}
	for i, b := range bannedLiterals {
		if b == "" {
			t.Fatalf("bannedLiterals[%d] is empty", i)
		}
	}

	upstreamRepoRe := regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])git[/.]git\b`)
	upstreamDocRe := regexp.MustCompile(`\bDocumentation/[A-Za-z0-9_./-]+`)
	sourceProbeRe := regexp.MustCompile(`(?i)\bsource probe:`)
	upstreamSourceFileRe := regexp.MustCompile(`\b[A-Za-z0-9_/-]+\.(?:c|h|sh|adoc)\b`)

	checkPinStrings := func(relSlash, text string) {
		for _, banned := range bannedLiterals {
			if strings.Contains(text, banned) {
				t.Errorf("%s carries a copy of oracle pin token %q outside internal/testoracle/harness.go (REQ-conformance-pin-one-place)", relSlash, banned)
			}
		}
		if m := bannedVersionRe.FindString(text); m != "" {
			t.Errorf("%s carries a copy of pinned oracle version %q outside internal/testoracle/harness.go (REQ-conformance-pin-one-place)", relSlash, strings.TrimSpace(m))
		}
	}

	checkProseLine := func(relSlash string, lineNo int, line string) {
		if m := upstreamRepoRe.FindString(line); m != "" {
			t.Errorf("%s:%d cites upstream repository name %q; state standalone domain contracts instead (REQ-conformance-pin-one-place)", relSlash, lineNo, strings.TrimSpace(m))
		}
		if m := upstreamDocRe.FindString(line); m != "" {
			t.Errorf("%s:%d cites upstream documentation path %q; inline standalone domain rules instead (REQ-conformance-pin-one-place)", relSlash, lineNo, m)
		}
		if m := sourceProbeRe.FindString(line); m != "" {
			t.Errorf("%s:%d contains %q callout; state standalone domain rules instead (REQ-conformance-pin-one-place)", relSlash, lineNo, m)
		}
		if m := upstreamSourceFileRe.FindString(line); m != "" {
			t.Errorf("%s:%d cites source/script filename %q; state standalone domain rules instead (REQ-conformance-pin-one-place)", relSlash, lineNo, m)
		}
	}

	checkDocFile := func(relSlash, fullPath string) {
		raw, rErr := os.ReadFile(fullPath)
		if rErr != nil {
			t.Fatalf("read %s: %v", relSlash, rErr)
		}
		text := string(raw)
		checkPinStrings(relSlash, text)
		for idx, line := range strings.Split(text, "\n") {
			checkProseLine(relSlash, idx+1, line)
		}
	}

	for _, requiredRootDoc := range []string{"AGENTS.md", "Taskfile.yml"} {
		checkDocFile(requiredRootDoc, filepath.Join(repoRoot, requiredRootDoc))
	}
	if readmePath := filepath.Join(repoRoot, "README.md"); func() bool {
		_, stErr := os.Stat(readmePath)
		if stErr != nil && !errors.Is(stErr, fs.ErrNotExist) {
			t.Fatalf("stat README.md: %v", stErr)
		}
		return stErr == nil
	}() {
		checkDocFile("README.md", readmePath)
	}

	docsRoot := filepath.Join(repoRoot, "docs")
	specFilesChecked := 0
	if wErr := filepath.WalkDir(docsRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)
		checkDocFile(relSlash, path)
		if strings.HasPrefix(relSlash, "docs/specs/") {
			specFilesChecked++
		}
		return nil
	}); wErr != nil {
		t.Fatalf("walk docs: %v", wErr)
	}
	if specFilesChecked == 0 {
		t.Fatalf("docs/specs checked 0 markdown files")
	}

	examplesRoot := filepath.Join(repoRoot, "examples")
	if _, stErr := os.Stat(examplesRoot); stErr == nil {
		if wErr := filepath.WalkDir(examplesRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".md") && d.Name() != "go.mod" {
				return nil
			}
			rel, relErr := filepath.Rel(repoRoot, path)
			if relErr != nil {
				return relErr
			}
			checkDocFile(filepath.ToSlash(rel), path)
			return nil
		}); wErr != nil {
			t.Fatalf("walk examples docs: %v", wErr)
		}
	} else if !errors.Is(stErr, fs.ErrNotExist) {
		t.Fatalf("stat examples: %v", stErr)
	}

	fset := token.NewFileSet()
	wErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) || name == "vendor" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)

		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		if relSlash != "internal/testoracle/harness.go" {
			checkPinStrings(relSlash, string(raw))
		}

		astFile, pErr := parser.ParseFile(fset, path, raw, parser.ParseComments)
		if pErr != nil {
			t.Errorf("parse %s: %v", relSlash, pErr)
			return nil
		}
		for _, cg := range astFile.Comments {
			trimmedGroup := strings.TrimSpace(cg.Text())
			if strings.HasPrefix(trimmedGroup, "Output:") || strings.HasPrefix(trimmedGroup, "Unordered output:") {
				continue
			}
			for _, c := range cg.List {
				lineNo := fset.Position(c.Pos()).Line
				for offset, line := range strings.Split(c.Text, "\n") {
					checkProseLine(relSlash, lineNo+offset, line)
				}
			}
		}
		return nil
	})
	if wErr != nil {
		t.Fatalf("walk repo .go files: %v", wErr)
	}
}

// TestOracleAndTestBoundaryHygiene enforces production, _test.go,
// _bench_test.go, and oracle_test.go four-tier dependency direction,
// single-pin hygiene, explicit oracle build tags, and Taskfile/stipulator
// oracle package registration across the module.
func TestOracleAndTestBoundaryHygiene(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-architecture-dependency-direction")

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	taskfileRaw, err := os.ReadFile(filepath.Join(repoRoot, "Taskfile.yml"))
	if err != nil {
		t.Fatalf("read Taskfile.yml: %v", err)
	}
	taskfileText := string(taskfileRaw)

	policyRaw, err := os.ReadFile(filepath.Join(repoRoot, ".stipulator", "policy.textproto"))
	if err != nil {
		t.Fatalf("read .stipulator/policy.textproto: %v", err)
	}
	policyText := string(policyRaw)

	oraclePackages := make(map[string]struct{})
	rapidPackages := make(map[string]struct{})
	allToolboxPackages := make(map[string]struct{})
	fset := token.NewFileSet()

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) || name == "vendor" || name == "testdata" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}

		relFile, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relFile)
		pkgRel := filepath.ToSlash(filepath.Dir(relFile))
		if !strings.HasPrefix(pkgRel, "internal/") {
			allToolboxPackages[pkgRel] = struct{}{}
		}
		isInfraPrimitive := pkgRel == "lib/fsio" ||
			pkgRel == "lib/lockfile" ||
			pkgRel == "lib/filetree"
		isPureNonFSLib := strings.HasPrefix(pkgRel, "lib/") && !isInfraPrimitive
		isStdlibImport := func(impPath string) bool {
			first, _, _ := strings.Cut(impPath, "/")
			return !strings.Contains(first, ".")
		}
		isXSysImport := func(impPath string) bool {
			return impPath == "golang.org/x/sys" || strings.HasPrefix(impPath, "golang.org/x/sys/")
		}

		isTier1 := isTier1Package(pkgRel)
		isGitdir := pkgRel == "gitdir" || strings.HasPrefix(pkgRel, "gitdir/")
		isMemStorePkg := strings.HasPrefix(pkgRel, "stores/") && (strings.HasSuffix(pkgRel, "/mem") || strings.Contains(pkgRel, "/mem/"))
		isTier3PolicySyntaxRules := strings.HasPrefix(pkgRel, "policy/") ||
			strings.HasPrefix(pkgRel, "syntax/") ||
			strings.HasPrefix(pkgRel, "rules/")
		isPureProdNoOS := (!strings.HasPrefix(pkgRel, "stores/") &&
			!isGitdir &&
			!strings.HasPrefix(pkgRel, "internal/") &&
			pkgRel != "host" && !strings.HasPrefix(pkgRel, "host/") &&
			!isInfraPrimitive &&
			pkgRel != "config/file" &&
			pkgRel != "config/lfs" &&
			pkgRel != "config/remote" &&
			pkgRel != "config/repo" &&
			pkgRel != "config/stores" &&
			pkgRel != "porcelain/lfs") ||
			isMemStorePkg
		if !strings.HasSuffix(d.Name(), "_test.go") {
			prodRawBytes, rErr := os.ReadFile(path)
			if rErr != nil {
				return rErr
			}
			if hasProdOSOrArchBuildConstraint(d.Name(), prodRawBytes) && !isAllowedProdSyscallOrXSysPkg(pkgRel) {
				t.Errorf("%s carries an OS/arch build constraint or filename suffix outside lib/{fsio,filetree,lockfile}, host, and internal/testoracle", relSlash)
			}
			prodAST, pErr := parser.ParseFile(fset, path, prodRawBytes, parser.ImportsOnly)
			if pErr != nil {
				t.Errorf("parse %s: %v", relSlash, pErr)
				return nil
			}
			importsOSOrExec := false
			for _, imp := range prodAST.Imports {
				impPath, uErr := strconv.Unquote(imp.Path.Value)
				if uErr != nil {
					continue
				}
				if (impPath == "os" || impPath == "os/exec") && imp.Name != nil && imp.Name.Name == "." {
					t.Errorf("%s dot-imports %q (dot-importing os or os/exec in production files is forbidden)", relSlash, impPath)
				}
				if impPath == "os" || impPath == "os/exec" {
					importsOSOrExec = true
				}
				if (impPath == "syscall" || isXSysImport(impPath)) && !isAllowedProdSyscallOrXSysPkg(pkgRel) {
					t.Errorf("%s directly imports %q (only lib/fsio, lib/filetree, lib/lockfile, host, and internal/testoracle production files may import syscall or golang.org/x/sys/*)", relSlash, impPath)
				}
				if impPath == "compress/zlib" && pkgRel != "lib/zlibstream" {
					t.Errorf("%s directly imports %q (only lib/zlibstream may import compress/zlib)", relSlash, impPath)
				}
				if impPath == "crypto/sha1" && pkgRel != "object" && pkgRel != "internal/testoracle" {
					t.Errorf("%s directly imports %q (only object and internal/testoracle may import %s; use object.NewRawHasher)", relSlash, impPath, impPath)
				}
				if impPath == "crypto/sha256" && pkgRel != "object" && pkgRel != "object/signature/sshsig" && pkgRel != "internal/testoracle" {
					t.Errorf("%s directly imports %q (only object, object/signature/sshsig, and internal/testoracle may import %s; use object.NewRawHasher)", relSlash, impPath, impPath)
				}
				if strings.HasPrefix(pkgRel, "stores/") && impPath == "syscall" {
					t.Errorf("%s directly imports %q (stores/* production files must use lib/fsio rather than syscall)", relSlash, impPath)
				}
				if (pkgRel == "pattern" || pkgRel == "regex" || pkgRel == "pktline" || pkgRel == "credential") && strings.HasPrefix(impPath, mod+"/") &&
					!((pkgRel == "regex" || pkgRel == "pktline") && impPath == mod+"/lib/opt") {
					t.Errorf("%s imports %q (%s production files must have zero intra-module imports)", relSlash, impPath, pkgRel)
				}
				if (isPureNonFSLib || pkgRel == "lib/fsio") && !isStdlibImport(impPath) && !isXSysImport(impPath) && !(pkgRel == "lib/ewah" && impPath == mod+"/lib/opt") {
					t.Errorf("%s imports %q (Tier 0 %s production files may only import stdlib and golang.org/x/sys)", relSlash, impPath, pkgRel)
				}
				if (pkgRel == "lib/lockfile" || pkgRel == "lib/filetree") && !isStdlibImport(impPath) && !isXSysImport(impPath) && impPath != mod+"/lib/fsio" {
					t.Errorf("%s imports %q (Tier 0 %s production files may only import stdlib, golang.org/x/sys, and lib/fsio)", relSlash, impPath, pkgRel)
				}
				if impPath == "os/exec" && pkgRel != "host" && pkgRel != "internal/testoracle" && !strings.HasPrefix(pkgRel, "internal/testoracle/") {
					t.Errorf("%s directly imports %q (only host and internal/testoracle production files may import os/exec)", relSlash, impPath)
				}
				if (pkgRel == "config/lfs" || pkgRel == "porcelain/lfs") && (impPath == "os" || impPath == "os/exec" || impPath == "syscall") {
					t.Errorf("%s directly imports %q (%s production files must stay free of os, os/exec, and syscall; use confined filetree.OSTree)", relSlash, impPath, pkgRel)
				}
				if isPureProdNoOS && (impPath == "os" || impPath == "os/exec" || impPath == "path/filepath" || impPath == "syscall") {
					t.Errorf("%s directly imports %q (pure domain/codec/mem-store production files must stay free of host OS/filesystem packages)", relSlash, impPath)
				}
				if isTier1 && (impPath == mod+"/lib/fsio" || impPath == mod+"/lib/lockfile" || impPath == mod+"/lib/filetree" ||
					impPath == mod+"/stores" || strings.HasPrefix(impPath, mod+"/stores/") ||
					impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/gitdir/") ||
					impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/") ||
					strings.HasPrefix(impPath, mod+"/policy/") ||
					strings.HasPrefix(impPath, mod+"/syntax/") ||
					strings.HasPrefix(impPath, mod+"/rules/") ||
					(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
					strings.HasPrefix(impPath, mod+"/porcelain/")) {
					t.Errorf("%s imports %q (Tier 1 production files must stay free of lib filesystem, stores, gitdir, config, and Tier 3 packages)", relSlash, impPath)
				}
				if strings.HasPrefix(pkgRel, "stores/") && (impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/gitdir/") ||
					impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/") ||
					strings.HasPrefix(impPath, mod+"/policy/") ||
					strings.HasPrefix(impPath, mod+"/syntax/") ||
					strings.HasPrefix(impPath, mod+"/rules/") ||
					(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
					strings.HasPrefix(impPath, mod+"/porcelain/")) {
					t.Errorf("%s imports %q (Tier 2 stores/* production files must stay free of gitdir, config, and Tier 3 packages)", relSlash, impPath)
				}
				if isGitdir && (impPath == "syscall" || impPath == "os/exec" ||
					strings.HasPrefix(impPath, mod+"/policy/") ||
					strings.HasPrefix(impPath, mod+"/syntax/") ||
					strings.HasPrefix(impPath, mod+"/rules/") ||
					(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
					strings.HasPrefix(impPath, mod+"/porcelain/") ||
					strings.HasPrefix(impPath, mod+"/config/")) {
					t.Errorf("%s imports %q (Tier 2 gitdir production files must stay free of syscall, os/exec, Tier 3, and config/* subpackages)", relSlash, impPath)
				}
				if isTier3PolicySyntaxRules && (impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/gitdir/") ||
					(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
					strings.HasPrefix(impPath, mod+"/porcelain/") ||
					((impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/")) &&
						!(pkgRel == "rules/submodule" && impPath == mod+"/config"))) {
					t.Errorf("%s imports %q (Tier 3 policy/syntax/rules production files must not import gitdir, host/*, porcelain/*, or config/*)", relSlash, impPath)
				}
				if pkgRel != "." && pkgRel != "internal/arch" && impPath == mod {
					t.Errorf("%s imports %q (subpackages must never import module-root package git)", relSlash, impPath)
				}
				if strings.HasPrefix(pkgRel, "porcelain/") && (impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/")) {
					allowedPureCfg := (impPath == mod+"/config/settings" && (pkgRel == "porcelain/clone" || pkgRel == "porcelain/remote" || pkgRel == "porcelain/remotesync" || pkgRel == "porcelain/refs" || pkgRel == "porcelain/worktree")) ||
						(impPath == mod+"/config" && (pkgRel == "porcelain/clone" || pkgRel == "porcelain/remotesync"))
					if !allowedPureCfg {
						t.Errorf("%s directly imports %q (porcelain/* production files must stay free of .gitconfig translators; only pure config/settings contracts are permitted)", relSlash, impPath)
					}
				}
			}
			if importsOSOrExec {
				fullProdAST, fpErr := parser.ParseFile(fset, path, nil, 0)
				if fpErr != nil {
					t.Errorf("parse full AST %s: %v", relSlash, fpErr)
					return nil
				}
				for _, v := range checkProdOSAndExecASTSelectors(pkgRel, relSlash, fset, fullProdAST) {
					t.Errorf("%s", v)
				}
			}
			return nil
		}

		rawBytes, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rawText := string(rawBytes)
		hasOracleTag, tagErr := requiresGitgoOracleBuildTag(rawText)
		if tagErr != nil {
			t.Errorf("parse //go:build constraint in %s: %v", relSlash, tagErr)
			return nil
		}

		fileAST, err := parser.ParseFile(fset, path, rawBytes, parser.ParseComments)
		if err != nil {
			t.Errorf("parse %s: %v", relSlash, err)
			return nil
		}

		isCoreNoStores := pkgRel != "." &&
			!strings.HasPrefix(pkgRel, "stores/") &&
			pkgRel != "gitdir" &&
			!strings.HasPrefix(pkgRel, "gitdir/") &&
			!strings.HasPrefix(pkgRel, "porcelain/") &&
			pkgRel != "policy/fsck" &&
			pkgRel != "config/lfs" &&
			pkgRel != "config/remote" &&
			pkgRel != "config/stores" &&
			pkgRel != "internal/arch"

		isL0Primitive := isPureNonFSLib ||
			pkgRel == "lib/fsio" ||
			pkgRel == "credential" ||
			pkgRel == "diff/lines" ||
			pkgRel == "pattern" ||
			pkgRel == "pktline" ||
			pkgRel == "regex" ||
			pkgRel == "transport/urlpolicy" ||
			pkgRel == "lfs/agent" ||
			pkgRel == "object"

		isPureDomain := isPureNonFSLib ||
			pkgRel == "credential" ||
			pkgRel == "config" ||
			pkgRel == "diff" ||
			strings.HasPrefix(pkgRel, "diff/") ||
			pkgRel == "index" ||
			pkgRel == "index/dirc" ||
			pkgRel == "merge" ||
			strings.HasPrefix(pkgRel, "merge/") ||
			pkgRel == "pattern" ||
			pkgRel == "pattern/wildmatch" ||
			pkgRel == "pktline" ||
			pkgRel == "policy/objpolicy" ||
			pkgRel == "policy/refpolicy" ||
			(strings.HasPrefix(pkgRel, "porcelain/") && pkgRel != "porcelain/lfs" && pkgRel != "porcelain/maintenance" && pkgRel != "porcelain/replace" && pkgRel != "porcelain/rerere") ||
			pkgRel == "regex" ||
			strings.HasPrefix(pkgRel, "regex/") ||
			pkgRel == "repository" ||
			strings.HasPrefix(pkgRel, "repository/") ||
			pkgRel == "revision" ||
			strings.HasPrefix(pkgRel, "revision/") ||
			strings.HasPrefix(pkgRel, "rules/") ||
			strings.HasPrefix(pkgRel, "syntax/") ||
			pkgRel == "transport" ||
			strings.HasPrefix(pkgRel, "transport/") ||
			pkgRel == "lfs" ||
			strings.HasPrefix(pkgRel, "lfs/") ||
			pkgRel == "worktree" ||
			strings.HasPrefix(pkgRel, "worktree/") ||
			pkgRel == "object" ||
			strings.HasPrefix(pkgRel, "object/") ||
			pkgRel == "reference" ||
			strings.HasPrefix(pkgRel, "reference/") ||
			isMemStorePkg

		isRefOrRefStorePkg := pkgRel == "reference" ||
			strings.HasPrefix(pkgRel, "reference/") ||
			strings.HasPrefix(pkgRel, "stores/reference/")
		isIdxOrIdxStorePkg := pkgRel == "index" ||
			strings.HasPrefix(pkgRel, "index/") ||
			strings.HasPrefix(pkgRel, "stores/index/")
		isDiffTier1Pkg := pkgRel == "diff" || strings.HasPrefix(pkgRel, "diff/")

		importsTestOracle := false
		execAliases := make(map[string]struct{})
		rapidAliases := make(map[string]struct{})
		for _, imp := range fileAST.Imports {
			impPath, uErr := strconv.Unquote(imp.Path.Value)
			if uErr != nil {
				continue
			}
			if impPath == "compress/zlib" && pkgRel != "lib/zlibstream" {
				t.Errorf("%s directly imports %q (only lib/zlibstream may import compress/zlib)", relSlash, impPath)
			}
			if impPath == "crypto/sha1" && pkgRel != "object" && pkgRel != "internal/testoracle" {
				t.Errorf("%s directly imports %q (only object and internal/testoracle _test.go files may import %s; use object.NewRawHasher)", relSlash, impPath, impPath)
			}
			if impPath == "crypto/sha256" && pkgRel != "object" && pkgRel != "object/signature/sshsig" && pkgRel != "internal/testoracle" {
				t.Errorf("%s directly imports %q (only object, object/signature/sshsig, and internal/testoracle _test.go files may import %s; use object.NewRawHasher)", relSlash, impPath, impPath)
			}
			if strings.HasPrefix(pkgRel, "stores/") && impPath == "syscall" {
				t.Errorf("%s directly imports %q (stores/* _test.go files must not import syscall)", relSlash, impPath)
			}
			if (isPureNonFSLib || pkgRel == "lib/fsio") &&
				!isStdlibImport(impPath) &&
				!isXSysImport(impPath) &&
				impPath != mod+"/"+pkgRel &&
				!(pkgRel == "lib/ewah" && impPath == mod+"/lib/opt") &&
				impPath != "pgregory.net/rapid" &&
				impPath != "github.com/greatliontech/stipulator/stipulate" {
				t.Errorf("%s imports %q (Tier 0 %s _test.go files may only import stdlib, golang.org/x/sys, rapid, and stipulate)", relSlash, impPath, pkgRel)
			}
			if (pkgRel == "lib/lockfile" || pkgRel == "lib/filetree") &&
				!isStdlibImport(impPath) &&
				!isXSysImport(impPath) &&
				impPath != mod+"/"+pkgRel &&
				impPath != mod+"/lib/fsio" &&
				impPath != "pgregory.net/rapid" &&
				impPath != "github.com/greatliontech/stipulator/stipulate" {
				t.Errorf("%s imports %q (Tier 0 %s _test.go files may only import stdlib, golang.org/x/sys, lib/fsio, rapid, and stipulate)", relSlash, impPath, pkgRel)
			}
			if (pkgRel == "internal/testoracle" || strings.HasPrefix(pkgRel, "internal/testoracle/")) &&
				strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/internal/testoracle" && impPath != mod+"/"+pkgRel {
				t.Errorf("%s imports %q (internal/testoracle _test.go files must stay isolated from domain and store packages)", relSlash, impPath)
			}
			if pkgRel != "." && pkgRel != "internal/arch" && impPath == mod {
				t.Errorf("%s imports %q (subpackage _test.go files must never import module-root package git)", relSlash, impPath)
			}
			if (pkgRel == "pattern" || pkgRel == "regex") && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/"+pkgRel &&
				!(pkgRel == "regex" && impPath == mod+"/lib/opt") {
				t.Errorf("%s imports %q (%s _test.go files must have zero intra-module imports)", relSlash, impPath, pkgRel)
			}
			if isL0Primitive && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/"+pkgRel &&
				!(hasOracleTag && impPath == mod+"/internal/testoracle") &&
				!((pkgRel == "object" || pkgRel == "lib/ewah" || pkgRel == "regex" || pkgRel == "pktline") && impPath == mod+"/lib/opt") {
				t.Errorf("%s imports %q (Tier 0 lib/* and zero-import contract/model _test.go files must have zero intra-module imports)", relSlash, impPath)
			}
			if isTier1 {
				if impPath == "syscall" {
					t.Errorf("%s imports %q (Tier 1 test files must not import syscall)", relSlash, impPath)
				}
				if !hasOracleTag && (impPath == "os" || impPath == "os/exec" || impPath == "path/filepath") &&
					!(relSlash == "object/hash_test.go" && (impPath == "os" || impPath == "os/exec")) {
					t.Errorf("%s imports %q (non-oracle Tier 1 _test.go and _bench_test.go files must stay free of host OS/filesystem packages)", relSlash, impPath)
				}
				if impPath == mod+"/lib/fsio" || impPath == mod+"/lib/lockfile" || impPath == mod+"/lib/filetree" ||
					impPath == mod+"/stores" || strings.HasPrefix(impPath, mod+"/stores/") ||
					impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/gitdir/") ||
					impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/") ||
					strings.HasPrefix(impPath, mod+"/policy/") ||
					strings.HasPrefix(impPath, mod+"/syntax/") ||
					strings.HasPrefix(impPath, mod+"/rules/") ||
					(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
					strings.HasPrefix(impPath, mod+"/porcelain/") {
					t.Errorf("%s imports %q (Tier 1 _test.go, _bench_test.go, and oracle_test.go files must not import lib filesystem, stores, gitdir, config, or Tier 3 packages)", relSlash, impPath)
				}
			}
			if strings.HasPrefix(pkgRel, "stores/") {
				if impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/gitdir/") ||
					impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/") ||
					strings.HasPrefix(impPath, mod+"/policy/") ||
					strings.HasPrefix(impPath, mod+"/syntax/") ||
					strings.HasPrefix(impPath, mod+"/rules/") ||
					(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
					strings.HasPrefix(impPath, mod+"/porcelain/") {
					t.Errorf("%s imports %q (Tier 2 stores/* _test.go, _bench_test.go, and oracle_test.go files must not import gitdir, config, or Tier 3 packages)", relSlash, impPath)
				}
				if strings.HasPrefix(impPath, mod+"/stores/") && impPath != mod+"/"+pkgRel {
					storeRel := strings.TrimPrefix(pkgRel, "stores/")
					storeDomain, _, _ := strings.Cut(storeRel, "/")
					impStoreRel := strings.TrimPrefix(impPath, mod+"/stores/")
					impDomain, impBrick, _ := strings.Cut(impStoreRel, "/")
					allowedSameDomainMem := impDomain == storeDomain && impBrick == "mem"
					if !allowedSameDomainMem {
						t.Errorf("%s imports %q (Tier 2 store brick tests must not import cross-domain or sibling disk store bricks)", relSlash, impPath)
					}
				}
			}
			if isGitdir && (impPath == "syscall" ||
				strings.HasPrefix(impPath, mod+"/policy/") ||
				strings.HasPrefix(impPath, mod+"/syntax/") ||
				strings.HasPrefix(impPath, mod+"/rules/") ||
				(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
				strings.HasPrefix(impPath, mod+"/porcelain/") ||
				strings.HasPrefix(impPath, mod+"/config/")) {
				t.Errorf("%s imports %q (Tier 2 gitdir test files must stay free of syscall, Tier 3, and config/* subpackages)", relSlash, impPath)
			}
			if isTier3PolicySyntaxRules && (impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/gitdir/") ||
				(impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) ||
				strings.HasPrefix(impPath, mod+"/porcelain/") ||
				((impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/")) &&
					!(pkgRel == "rules/submodule" && impPath == mod+"/config"))) {
				t.Errorf("%s imports %q (Tier 3 policy/syntax/rules test files must not import gitdir, host/*, porcelain/*, or config/*)", relSlash, impPath)
			}
			if pkgRel == "config" && !hasOracleTag &&
				(impPath == "os" || impPath == "os/exec" || impPath == "path/filepath" || impPath == "syscall" || impPath == "regexp" || impPath == "regexp/syntax") {
				t.Errorf("%s imports %q (pure %s non-oracle _test.go files must stay free of OS/filesystem and regexp packages)", relSlash, impPath, pkgRel)
			}
			if pkgRel == "pattern/wildmatch" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/pattern/wildmatch" && impPath != mod+"/pattern" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (pattern/wildmatch _test.go files may only import pattern/wildmatch and pattern within module)", relSlash, impPath)
			}
			if pkgRel == "regex/stdlib" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/regex/stdlib" && impPath != mod+"/regex" && impPath != mod+"/lib/opt" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (regex/stdlib _test.go files may only import regex/stdlib, regex, and lib/opt within module)", relSlash, impPath)
			}
			if pkgRel == "diff" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/diff" && impPath != mod+"/object" && impPath != mod+"/lib/opt" && impPath != mod+"/pattern" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (root diff _test.go files may only import diff, object, lib/opt, and pattern within module)", relSlash, impPath)
			}
			if isDiffTier1Pkg && (strings.HasPrefix(impPath, mod+"/policy/") ||
				strings.HasPrefix(impPath, mod+"/syntax/") ||
				strings.HasPrefix(impPath, mod+"/rules/") ||
				strings.HasPrefix(impPath, mod+"/porcelain/")) {
				t.Errorf("%s imports %q (Tier 1 diff _test.go and oracle_test.go files must not import Tier 3 policy/syntax/rules/porcelain packages)", relSlash, impPath)
			}
			if pkgRel == "config" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/config" && impPath != mod+"/lib/opt" && impPath != mod+"/pattern" && impPath != mod+"/regex" && impPath != mod+"/regex/stdlib" && impPath != mod+"/transport/urlpolicy" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (config _test.go files may only import config, lib/opt, pattern, regex, regex/stdlib, transport/urlpolicy, and oracle-tagged internal/testoracle within module)", relSlash, impPath)
			}
			if pkgRel == "index" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/index" && impPath != mod+"/lib/opt" && impPath != mod+"/object" {
				t.Errorf("%s imports %q (root index _test.go files may only import index, lib/opt, and object within module)", relSlash, impPath)
			}
			if (pkgRel == "stores/index/file" || pkgRel == "gitdir") && impPath == mod+"/lib/ewah" {
				t.Errorf("%s imports %q (stores/index/file and gitdir _test.go files must not import lib/ewah directly)", relSlash, impPath)
			}
			if (pkgRel == "object/delta" || pkgRel == "object/notes" || pkgRel == "object/signature") &&
				strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/"+pkgRel && impPath != mod+"/object" && impPath != mod+"/lib/opt" && !(pkgRel == "object/notes" && impPath == mod+"/lib/whitespace") && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (%s _test.go files may only import %s, object, and lib/opt within module)", relSlash, impPath, pkgRel, pkgRel)
			}
			if pkgRel == "object/signature/sshsig" &&
				strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/object/signature/sshsig" && impPath != mod+"/object" && impPath != mod+"/object/signature" && impPath != mod+"/lib/opt" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (object/signature/sshsig _test.go files may only import object/signature/sshsig, object, object/signature, and lib/opt within module)", relSlash, impPath)
			}
			if (pkgRel == "object/promisor" || pkgRel == "object/shallow") &&
				strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/"+pkgRel && impPath != mod+"/object" && impPath != mod+"/lib/opt" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (%s _test.go files may only import %s, object, and lib/opt within module)", relSlash, impPath, pkgRel, pkgRel)
			}
			if pkgRel == "object/multi" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/object/multi" && impPath != mod+"/lib/opt" && impPath != mod+"/lib/quote" && impPath != mod+"/object" && impPath != mod+"/object/gc" && impPath != mod+"/object/promisor" && impPath != mod+"/object/shallow" {
				t.Errorf("%s imports %q (object/multi _test.go files may only import object/multi, lib/opt, lib/quote, object, object/gc, object/promisor, and object/shallow within module)", relSlash, impPath)
			}
			if pkgRel == "object/midx" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/object/midx" && impPath != mod+"/lib/opt" && impPath != mod+"/object" && impPath != mod+"/object/pack" && !(hasOracleTag && impPath == mod+"/internal/testoracle") {
				t.Errorf("%s imports %q (object/midx _test.go files may only import object/midx, lib/opt, object, and object/pack within module)", relSlash, impPath)
			}
			if pkgRel == "object/gc" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/object/gc" && impPath != mod+"/lib/opt" && impPath != mod+"/object" && impPath != mod+"/object/promisor" && impPath != mod+"/object/shallow" {
				t.Errorf("%s imports %q (object/gc _test.go files may only import object/gc, lib/opt, object, object/promisor, and object/shallow within module)", relSlash, impPath)
			}
			if pkgRel == "object/repack" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/object/repack" && impPath != mod+"/lib/opt" && impPath != mod+"/object" && impPath != mod+"/object/gc" && impPath != mod+"/object/midx" && impPath != mod+"/object/multi" && impPath != mod+"/object/pack" && impPath != mod+"/object/promisor" && impPath != mod+"/object/shallow" {
				t.Errorf("%s imports %q (object/repack _test.go files may only import object/repack, lib/opt, object, object/gc, object/midx, object/multi, object/pack, object/promisor, and object/shallow within module)", relSlash, impPath)
			}
			if pkgRel == "object/replace" && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/object/replace" && impPath != mod+"/lib/opt" && impPath != mod+"/object" && impPath != mod+"/reference" {
				t.Errorf("%s imports %q (object/replace _test.go files may only import object/replace, lib/opt, object, and reference within module)", relSlash, impPath)
			}
			if pkgRel == "policy/objpolicy" && (impPath == mod+"/object/loose" || impPath == mod+"/object/pack" || impPath == mod+"/object/midx") {
				t.Errorf("%s imports %q (policy/objpolicy _test.go files must not import object/loose, object/pack, or object/midx)", relSlash, impPath)
			}
			if strings.HasPrefix(pkgRel, "stores/object/") && (impPath == mod+"/policy" || strings.HasPrefix(impPath, mod+"/policy/")) {
				t.Errorf("%s imports %q (stores/object/* _test.go files must not import policy/*)", relSlash, impPath)
			}
			if pkgRel == "stores/object/midx" && impPath == mod+"/stores/object/pack" {
				t.Errorf("%s imports %q (stores/object/midx _test.go files must not import stores/object/pack)", relSlash, impPath)
			}
			if pkgRel != "." && pkgRel != "host" && !strings.HasPrefix(pkgRel, "host/") && pkgRel != "config/lfs" && pkgRel != "config/file" && pkgRel != "config/remote" && pkgRel != "config/repo" && pkgRel != "config/stores" && pkgRel != "internal/arch" && (impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/")) {
				t.Errorf("%s imports %q (only root git, host, config/file, config/lfs, config/remote, config/repo, and config/stores _test.go files may import host)", relSlash, impPath)
			}
			if pkgRel != "." && pkgRel != "config" && !strings.HasPrefix(pkgRel, "config/") && pkgRel != "host" && !strings.HasPrefix(pkgRel, "host/") &&
				!strings.HasPrefix(pkgRel, "porcelain/") && pkgRel != "internal/arch" &&
				!((pkgRel == "gitdir" || pkgRel == "rules/submodule") && impPath == mod+"/config") &&
				(impPath == mod+"/config" || strings.HasPrefix(impPath, mod+"/config/")) {
				t.Errorf("%s imports %q (only root git, config/*, host/*, porcelain/*, and pure INI readers gitdir and rules/submodule _test.go files may import config)", relSlash, impPath)
			}
			if isCoreNoStores && (impPath == mod+"/stores" || strings.HasPrefix(impPath, mod+"/stores/")) {
				t.Errorf("%s imports %q (core/codec/decorator _test.go files must not import stores/*)", relSlash, impPath)
			}
			if isPureDomain && (impPath == mod+"/lib/fsio" || impPath == mod+"/lib/lockfile" || impPath == mod+"/lib/filetree") {
				t.Errorf("%s imports %q (pure domain/codec _test.go files must not import lib/fsio, lib/lockfile, or lib/filetree)", relSlash, impPath)
			}
			if isInfraPrimitive && strings.HasPrefix(impPath, mod+"/") && impPath != mod+"/"+pkgRel && impPath != mod+"/lib/fsio" {
				t.Errorf("%s imports %q (lib/fsio, lib/lockfile, and lib/filetree _test.go files must stay free of all other intra-module packages)", relSlash, impPath)
			}
			if isRefOrRefStorePkg && (impPath == mod+"/lib/check" || impPath == mod+"/policy" || strings.HasPrefix(impPath, mod+"/policy/")) {
				t.Errorf("%s imports %q (reference/* and stores/reference/* _test.go files must not import lib/check or policy/*)", relSlash, impPath)
			}
			if isIdxOrIdxStorePkg && (impPath == mod+"/lib/check" || impPath == mod+"/policy" || strings.HasPrefix(impPath, mod+"/policy/")) {
				t.Errorf("%s imports %q (index/* and stores/index/* _test.go files must not import lib/check or policy/*)", relSlash, impPath)
			}
			if isMemStorePkg && (impPath == "os" || impPath == "path/filepath") {
				t.Errorf("%s imports %q (in-memory store _test.go files must stay free of host filesystem packages)", relSlash, impPath)
			}
			if impPath == mod+"/internal/testoracle" || strings.HasPrefix(impPath, mod+"/internal/testoracle/") {
				importsTestOracle = true
			}
			if impPath == "pgregory.net/rapid" {
				alias := "rapid"
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				if alias == "." || alias == "_" {
					t.Errorf("%s uses disallowed import alias %q for pgregory.net/rapid", relSlash, alias)
				} else {
					rapidAliases[alias] = struct{}{}
				}
			}
			if impPath == "os/exec" {
				alias := "exec"
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				if alias == "." || alias == "_" {
					t.Errorf("%s uses disallowed import alias %q for os/exec", relSlash, alias)
				} else {
					execAliases[alias] = struct{}{}
				}
				if pkgRel != "internal/arch" &&
					pkgRel != "internal/testoracle" &&
					!strings.HasPrefix(pkgRel, "internal/testoracle/") &&
					!hasOracleTag &&
					relSlash != "object/hash_test.go" {
					t.Errorf("%s imports \"os/exec\" without //go:build gitgo_oracle", relSlash)
				}
			}
		}

		if !hasOracleTag && len(rapidAliases) > 0 {
			ast.Inspect(fileAST, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel == nil {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if _, isRapid := rapidAliases[ident.Name]; isRapid && (sel.Sel.Name == "Check" || sel.Sel.Name == "MakeCheck") {
					rapidPackages[pkgRel] = struct{}{}
				}
				return true
			})
		}

		if pkgRel != "internal/arch" {
			if (d.Name() == "oracle_test.go") != hasOracleTag {
				t.Errorf("%s: oracle_test.go and //go:build gitgo_oracle must correspond 1:1 (hasOracleTag=%v)", relSlash, hasOracleTag)
			}
			if importsTestOracle && !hasOracleTag {
				t.Errorf("%s imports internal/testoracle without //go:build gitgo_oracle", relSlash)
			}
			if len(execAliases) > 0 {
				ast.Inspect(fileAST, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel != nil {
						if ident, ok := sel.X.(*ast.Ident); ok {
							if _, isExec := execAliases[ident.Name]; isExec && sel.Sel.Name == "LookPath" {
								t.Errorf("%s references %s.LookPath (tests must never resolve tools on PATH)", relSlash, ident.Name)
							}
						}
					}
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel == nil {
						return true
					}
					ident, ok := sel.X.(*ast.Ident)
					if !ok {
						return true
					}
					if _, isExec := execAliases[ident.Name]; !isExec {
						return true
					}
					if !hasOracleTag && (sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext") {
						cmdArgIdx := 0
						if sel.Sel.Name == "CommandContext" {
							cmdArgIdx = 1
						}
						if len(call.Args) > cmdArgIdx {
							if lit, ok := call.Args[cmdArgIdx].(*ast.BasicLit); ok && strings.Contains(lit.Value, "git") {
								t.Errorf("%s invokes %s.%s(%s) without //go:build gitgo_oracle", relSlash, ident.Name, sel.Sel.Name, lit.Value)
							}
						}
					}
					return true
				})
			}
		}

		if hasOracleTag {
			if pkgRel == "." {
				oraclePackages["."] = struct{}{}
			} else {
				oraclePackages["./"+pkgRel] = struct{}{}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo _test.go files: %v", err)
	}

	taskOraclePkgs := parseTaskfileOraclePackages(taskfileText)
	policyOraclePkgs := parsePolicyOraclePackages(policyText)
	for pkg := range oraclePackages {
		if _, ok := taskOraclePkgs[pkg]; !ok {
			t.Errorf("oracle package %s is missing from Taskfile.yml test:oracle", pkg)
		}
		if _, ok := policyOraclePkgs[pkg]; !ok {
			t.Errorf("oracle package %s is missing from .stipulator/policy.textproto oracle invocation", pkg)
		}
	}
	for pkg := range taskOraclePkgs {
		if _, ok := oraclePackages[pkg]; !ok {
			t.Errorf("Taskfile.yml test:oracle lists %s, which has no //go:build gitgo_oracle _test.go files", pkg)
		}
	}
	for pkg := range policyOraclePkgs {
		if _, ok := oraclePackages[pkg]; !ok {
			t.Errorf(".stipulator/policy.textproto oracle invocation lists %s, which has no //go:build gitgo_oracle _test.go files", pkg)
		}
	}
	for pkg := range allToolboxPackages {
		if _, ok := rapidPackages[pkg]; !ok {
			t.Errorf("toolbox package %s has no rapid.Check property test in its _test.go files", pkg)
		}
	}
}

func parseTaskfileOraclePackages(taskfileText string) map[string]struct{} {
	pkgs := make(map[string]struct{})
	for _, line := range strings.Split(taskfileText, "\n") {
		if !strings.Contains(line, "go test") || !strings.Contains(line, "-tags=gitgo_oracle") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if field == "." || strings.HasPrefix(field, "./") {
				pkgs[field] = struct{}{}
			}
		}
	}
	return pkgs
}

func parsePolicyOraclePackages(policyText string) map[string]struct{} {
	pkgs := make(map[string]struct{})
	inOracle := false
	for _, line := range strings.Split(policyText, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "name:") {
			inOracle = trimmed == `name: "oracle"`
			continue
		}
		if !inOracle || !strings.HasPrefix(trimmed, "packages:") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "packages:"))
		if pkg, err := strconv.Unquote(rest); err == nil && (pkg == "." || strings.HasPrefix(pkg, "./")) {
			pkgs[pkg] = struct{}{}
		}
	}
	return pkgs
}

func requiresGitgoOracleBuildTag(src string) (bool, error) {
	var goBuildExpr constraint.Expr
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "//") {
			break
		}
		if constraint.IsGoBuild(trimmed) {
			if goBuildExpr != nil {
				return false, fmt.Errorf("multiple //go:build lines")
			}
			expr, err := constraint.Parse(trimmed)
			if err != nil {
				return false, err
			}
			goBuildExpr = expr
		}
	}
	if goBuildExpr == nil {
		return false, nil
	}
	if !exprRequiresTag(goBuildExpr, "gitgo_oracle") {
		return false, nil
	}
	activeOnOracleHost := goBuildExpr.Eval(func(tag string) bool {
		switch tag {
		case "gitgo_oracle", runtime.GOOS, runtime.GOARCH, "cgo":
			return true
		case "unix":
			return runtime.GOOS != "windows" && runtime.GOOS != "plan9" && runtime.GOOS != "js" && runtime.GOOS != "wasip1"
		default:
			return false
		}
	})
	return activeOnOracleHost, nil
}

func exprRequiresTag(expr constraint.Expr, want string) bool {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return e.Tag == want
	case *constraint.AndExpr:
		return exprRequiresTag(e.X, want) || exprRequiresTag(e.Y, want)
	case *constraint.OrExpr:
		return exprRequiresTag(e.X, want) && exprRequiresTag(e.Y, want)
	case *constraint.NotExpr:
		return false
	default:
		return false
	}
}

func TestOracleHygieneHelpers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		src     string
		want    bool
		wantErr bool
	}{
		{
			name: "exact gitgo_oracle tag",
			src:  "//go:build gitgo_oracle\n\npackage p\n",
			want: true,
		},
		{
			name: "conjunction with host os",
			src:  "//go:build gitgo_oracle && " + runtime.GOOS + "\n\npackage p\n",
			want: true,
		},
		{
			name: "negated tag is not gated",
			src:  "//go:build !gitgo_oracle\n\npackage p\n",
			want: false,
		},
		{
			name: "disjunction with host os is not gated",
			src:  "//go:build gitgo_oracle || " + runtime.GOOS + "\n\npackage p\n",
			want: false,
		},
		{
			name: "disjunction with negated host os is not gated",
			src:  "//go:build gitgo_oracle || !" + runtime.GOOS + "\n\npackage p\n",
			want: false,
		},
		{
			name: "unsatisfiable contradiction is not active",
			src:  "//go:build gitgo_oracle && !gitgo_oracle\n\npackage p\n",
			want: false,
		},
		{
			name: "block comment terminates build header",
			src:  "/* header */\n//go:build gitgo_oracle\n\npackage p\n",
			want: false,
		},
		{
			name: "comment after package is ignored",
			src:  "package p\n\n//go:build gitgo_oracle\n",
			want: false,
		},
		{
			name: "untagged file",
			src:  "package p\n",
			want: false,
		},
		{
			name:    "malformed go:build expression",
			src:     "//go:build (\n\npackage p\n",
			wantErr: true,
		},
		{
			name:    "duplicate go:build lines",
			src:     "//go:build gitgo_oracle\n//go:build unix\n\npackage p\n",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		got, err := requiresGitgoOracleBuildTag(tc.src)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: expected error, got (%v, nil)", tc.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	taskPkgs := parseTaskfileOraclePackages("  test:oracle:\n    cmds:\n      - go test -race -count=1 -tags=gitgo_oracle ./object/pack ./stores/reference/files\n")
	if _, ok := taskPkgs["./object/pack"]; !ok {
		t.Errorf("expected ./object/pack in parsed Taskfile oracle packages: %v", taskPkgs)
	}
	if _, ok := taskPkgs["./object"]; ok {
		t.Errorf("substring parent ./object falsely matched ./object/pack: %v", taskPkgs)
	}
	if _, ok := taskPkgs["./stores/reference"]; ok {
		t.Errorf("substring parent ./stores/reference falsely matched ./stores/reference/files: %v", taskPkgs)
	}

	policyPkgs := parsePolicyOraclePackages("invocations {\n  name: \"oracle\"\n  go {\n    packages: \"./object/pack\"\n  }\n}\ninvocations {\n  name: \"race\"\n  go {\n    packages: \"./object\"\n  }\n}\n")
	if _, ok := policyPkgs["./object/pack"]; !ok {
		t.Errorf("expected ./object/pack in parsed policy oracle packages: %v", policyPkgs)
	}
	if _, ok := policyPkgs["./object"]; ok {
		t.Errorf("non-oracle invocation ./object leaked into parsed policy oracle packages: %v", policyPkgs)
	}
}

// TestCrossPackageErrorSentinelDistinctness verifies REQ-filesystem-kinds and
// cross-package error sentinel distinctness across every production package and
// every exported Err* sentinel in git-go, plus AST completeness so no newly
// added exported Err* sentinel can escape verification.
func TestCrossPackageErrorSentinelDistinctness(t *testing.T) {
	t.Parallel()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	dir := t.TempDir()
	regFile := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, openOSErr := filetree.OpenOS(regFile, filetree.OSOptions{CreateRoot: true})
	if openOSErr == nil {
		t.Fatal("expected OpenOS on regular file with CreateRoot=true to fail")
	}
	otherFile := filepath.Join(dir, "other")
	if err := os.WriteFile(otherFile, []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	otherID, err := fsio.IdentityOfPathLstat(otherFile)
	if err != nil {
		t.Fatal(err)
	}
	fsioFenceErr := fsio.VerifyOwnedIdentity(regFile, otherID)
	if fsioFenceErr == nil {
		t.Fatal("expected fsio.VerifyOwnedIdentity on mismatched file identity to fail")
	}
	_, lfAcquireErr := lockfile.Acquire(context.Background(), "", lockfile.AcquireOptions{})
	if lfAcquireErr == nil {
		t.Fatal("expected lockfile.Acquire on empty path to fail")
	}

	objpolicyInvalidObjErr := &objpolicy.InvalidObjectError{Check: "badTree", Detail: "d"}
	deltaInvalidErr := &delta.InvalidError{Reason: "r"}
	packInvalidErr := &pack.InvalidError{Location: "pack", Reason: "r"}
	packUnresolvedErr := &pack.UnresolvedBaseError{Reason: "r"}
	promisorIncompleteFetchErr := &promisor.IncompleteFetchError{Reason: "r"}
	repackEvictOptsErr := &repack.InvalidEvictPromisorOptionsError{Field: "PromisorIdentities", Reason: "r"}
	contentInvalidPatErr := &content.InvalidPatternError{Role: "funcname", Pattern: "(", Reason: "r"}
	patchStorageErr := &patch.StorageFailureError{Operation: "clean", Reason: "r"}
	worktreeEmptyContErr := &worktree.EmptyContinuationError{Operation: "rebase", Reason: "r"}
	transportProtoErr := &transport.ProtocolError{Reason: "r"}
	transportRemoteErr := &transport.RemoteError{Message: "m"}
	transportServerUnvErr := &transport.ServerUnverifiedError{Reason: "r"}
	transportProgRefusedErr := &transport.ProgramRefusedError{Program: "ssh", Reason: "r"}
	tfastimportCheckedOutErr := &tfastimport.CheckedOutBranchError{Reason: "r"}
	tsshHostKeyErr := &tssh.HostKeyRejectedError{Host: "git.example.com", Reason: "r"}
	cfgremoteInvalidCfgErr := &cfgremote.InvalidConfigError{Key: "remote.origin.url", Reason: "r"}
	cfglfsInvalidCfgErr := &cfglfs.InvalidConfigError{Key: "lfs.sshtransfer", Reason: "r"}
	cfgmergeInvalidCfgErr := &repo.InvalidMergeConfigError{Reason: "r"}
	pgrepInvalidPatErr := &pgrep.InvalidPatternError{Pattern: "(", Detail: "d"}
	pgrepEngineFailedErr := &pgrep.EngineFailedError{Detail: "d"}
	pbisectInvalidOptsErr := &pbisect.InvalidOptionsError{Option: "Terms", Reason: "r"}
	pstashInvalidStashErr := &pstash.InvalidStashError{Operation: "Export", Check: "parents", Reason: "r"}
	pstashPrecondErr := &pstash.PreconditionFailedError{Operation: "Push", Check: "head", Reason: "r"}
	pstashSelectionEmptyErr := &pstash.SelectionEmptyError{Operation: "Push", Reason: "r"}

	type sentinel struct {
		name string
		err  error
	}

	families := []struct {
		name  string
		pkg   string
		errs  []error
		kinds []sentinel
	}{
		{
			name: "lib/check",
			pkg:  "lib/check",
			errs: []error{&check.InvalidOptionsError{Check: "x", Severity: "bad"}, check.ErrInvalidOptions},
			kinds: []sentinel{
				{"ErrInvalidOptions", check.ErrInvalidOptions},
			},
		},
		{
			name: "lib/fsio",
			pkg:  "lib/fsio",
			errs: []error{fsioFenceErr, fsio.ErrBrokenFence, fsio.ErrDestinationDisplaced},
			kinds: []sentinel{
				{"ErrBrokenFence", fsio.ErrBrokenFence},
				{"ErrDestinationDisplaced", fsio.ErrDestinationDisplaced},
			},
		},
		{
			name: "config",
			pkg:  "config",
			errs: []error{
				&config.InvalidKeyError{Input: "x", Reason: "r"},
				&config.InvalidPatternError{Pattern: "("},
				&config.SyntaxError{Origin: config.Origin{Name: "f"}, Detail: "d"},
				&config.ConversionError{Key: config.MustNewKey("a", "", "b"), Type: "bool", Value: "v"},
				&config.IncludeError{Origin: config.Origin{Name: "f"}, Target: "t", Detail: "r"},
				&config.InvalidEditError{Reason: "r"},
				&config.ConflictError{Origin: config.Origin{Name: "f"}, Reason: "r"},
				&config.StorageFailureError{Path: "p", Op: "read"},
				&repo.MissingSubmoduleKeyError{Key: config.MustNewKey("submodule", "s", "gitdir")},
				&gitdir.MissingLayoutConfigKeyError{Key: "submodule.s.gitdir"},
				config.ErrInvalidKey,
				config.ErrInvalidPattern,
				config.ErrInvalidConfig,
				config.ErrConflict,
				config.ErrStorageFailure,
			},
			kinds: []sentinel{
				{"ErrInvalidKey", config.ErrInvalidKey},
				{"ErrInvalidPattern", config.ErrInvalidPattern},
				{"ErrInvalidConfig", config.ErrInvalidConfig},
				{"ErrConflict", config.ErrConflict},
				{"ErrStorageFailure", config.ErrStorageFailure},
			},
		},
		{
			name: "config/file",
			pkg:  "config/file",
			errs: []error{
				&cfgfile.LockHeldError{Path: "p"},
				&cfgfile.OutcomeUnknownError{Path: "p", RenameCompleted: true},
				cfgfile.ErrLockHeld,
				cfgfile.ErrOutcomeUnknown,
			},
			kinds: []sentinel{
				{"ErrLockHeld", cfgfile.ErrLockHeld},
				{"ErrOutcomeUnknown", cfgfile.ErrOutcomeUnknown},
			},
		},
		{
			name: "lib/lockfile",
			pkg:  "lib/lockfile",
			errs: []error{
				&lockfile.LockHeldError{Path: "p"},
				&lockfile.StorageFailureError{Path: "p", Op: "write"},
				&lockfile.OutcomeUnknownError{Path: "p", RenameCompleted: true},
				lfAcquireErr,
				lockfile.ErrLockHeld,
				lockfile.ErrBrokenFence,
				lockfile.ErrStorageFailure,
				lockfile.ErrOutcomeUnknown,
			},
			kinds: []sentinel{
				{"ErrLockHeld", lockfile.ErrLockHeld},
				{"ErrBrokenFence", lockfile.ErrBrokenFence},
				{"ErrStorageFailure", lockfile.ErrStorageFailure},
				{"ErrOutcomeUnknown", lockfile.ErrOutcomeUnknown},
			},
		},
		{
			name: "lib/filetree",
			pkg:  "lib/filetree",
			errs: []error{
				&filetree.OutsideRootError{Path: "../x"},
				&filetree.NoEntryError{Path: "missing"},
				&filetree.EntryExistsError{Path: "present"},
				&filetree.LockHeldError{Path: "a.lock"},
				&filetree.StorageFailureError{Path: "p", Op: "write"},
				&filetree.OutcomeUnknownError{Path: "p", RenameCompleted: true},
				openOSErr,
				filetree.ErrOutsideRoot,
				filetree.ErrNoEntry,
				filetree.ErrEntryExists,
				filetree.ErrLockHeld,
				filetree.ErrStorageFailure,
				filetree.ErrOutcomeUnknown,
			},
			kinds: []sentinel{
				{"ErrOutsideRoot", filetree.ErrOutsideRoot},
				{"ErrNoEntry", filetree.ErrNoEntry},
				{"ErrEntryExists", filetree.ErrEntryExists},
				{"ErrLockHeld", filetree.ErrLockHeld},
				{"ErrStorageFailure", filetree.ErrStorageFailure},
				{"ErrOutcomeUnknown", filetree.ErrOutcomeUnknown},
			},
		},
		{
			name: "object",
			pkg:  "object",
			errs: []error{
				&object.CapabilityUnavailableError{Capability: "c"},
				&object.CallbackFailedError{Callback: "cb"},
				&object.OutcomeUnknownError{Subject: "p"},
				&object.InvalidKindError{Kind: 99},
				&object.InvalidIDError{Format: object.SHA1},
				&object.FormatMismatchError{Expected: object.SHA1, Actual: object.SHA256},
				&object.InvalidLookupArgumentError{},
				&object.InvalidPrefixError{Format: object.SHA1, Prefix: "z"},
				&object.MissingObjectError{},
				&object.AmbiguousPrefixError{Prefix: "abcd"},
				&object.LengthOutOfRangeError{Kind: object.KindBlob, Length: -1},
				&object.LengthMismatchError{Declared: 4, Actual: 2},
				&object.InvalidContentReadError{Count: -1, BufferSize: 4},
				&object.CollisionDetectedError{},
				&object.UnexpectedObjectTypeError{Expected: object.KindTree, Actual: object.KindBlob},
				&object.MalformedObjectError{Field: "tree", Detail: "d"},
				&object.MissingFieldError{Field: "author"},
				&object.DuplicateFieldError{Field: "tree"},
				&object.TimeOutOfRangeError{Seconds: -1},
				&object.CorruptError{Detail: "c"},
				&preplace.MalformedCommitHeaderError{Reason: "r"},
				&object.StorageFailureError{Location: "p"},
				&object.StaleError{Detail: "d"},
				&object.SizeOutOfRangeError{Digits: "999999999999999999999"},
				&object.InvalidObjectError{Check: "badTree", Detail: "d"},
				objpolicyInvalidObjErr,
				&object.IDCollisionError{ExpectedKind: object.KindBlob, ActualKind: object.KindTree},
				&object.LockHeldError{Lock: "l"},
				&object.OutsideRootError{Component: "..", Position: 0},
				object.ErrCapabilityUnavailable,
				object.ErrCallbackFailed,
				object.ErrOutcomeUnknown,
				object.ErrInvalidKind,
				object.ErrInvalidID,
				object.ErrFormatMismatch,
				object.ErrInvalidLookupArgument,
				object.ErrInvalidPrefix,
				object.ErrNotFound,
				object.ErrAmbiguousPrefix,
				object.ErrLengthOutOfRange,
				object.ErrLengthMismatch,
				object.ErrInvalidContentRead,
				object.ErrCollisionDetected,
				object.ErrUnexpectedObjectType,
				object.ErrMalformedObject,
				object.ErrMissingField,
				object.ErrDuplicateField,
				object.ErrTimeOutOfRange,
				object.ErrCorrupt,
				object.ErrStorageFailure,
				object.ErrStale,
				object.ErrSizeOutOfRange,
				object.ErrInvalidObject,
				object.ErrIDCollision,
				object.ErrLockHeld,
				object.ErrOutsideRoot,
			},
			kinds: []sentinel{
				{"ErrCapabilityUnavailable", object.ErrCapabilityUnavailable},
				{"ErrCallbackFailed", object.ErrCallbackFailed},
				{"ErrOutcomeUnknown", object.ErrOutcomeUnknown},
				{"ErrInvalidKind", object.ErrInvalidKind},
				{"ErrInvalidID", object.ErrInvalidID},
				{"ErrFormatMismatch", object.ErrFormatMismatch},
				{"ErrInvalidLookupArgument", object.ErrInvalidLookupArgument},
				{"ErrInvalidPrefix", object.ErrInvalidPrefix},
				{"ErrNotFound", object.ErrNotFound},
				{"ErrAmbiguousPrefix", object.ErrAmbiguousPrefix},
				{"ErrLengthOutOfRange", object.ErrLengthOutOfRange},
				{"ErrLengthMismatch", object.ErrLengthMismatch},
				{"ErrInvalidContentRead", object.ErrInvalidContentRead},
				{"ErrCollisionDetected", object.ErrCollisionDetected},
				{"ErrUnexpectedObjectType", object.ErrUnexpectedObjectType},
				{"ErrMalformedObject", object.ErrMalformedObject},
				{"ErrMissingField", object.ErrMissingField},
				{"ErrDuplicateField", object.ErrDuplicateField},
				{"ErrTimeOutOfRange", object.ErrTimeOutOfRange},
				{"ErrCorrupt", object.ErrCorrupt},
				{"ErrStorageFailure", object.ErrStorageFailure},
				{"ErrStale", object.ErrStale},
				{"ErrSizeOutOfRange", object.ErrSizeOutOfRange},
				{"ErrInvalidObject", object.ErrInvalidObject},
				{"ErrIDCollision", object.ErrIDCollision},
				{"ErrLockHeld", object.ErrLockHeld},
				{"ErrOutsideRoot", object.ErrOutsideRoot},
			},
		},
		{
			name: "object-abbrev",
			pkg:  "object",
			errs: []error{
				&object.InvalidAbbrevOptionsError{Option: "AbbrevLen", Value: "3", Reason: "r"},
				object.ErrInvalidAbbrevOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidAbbrevOptions", object.ErrInvalidAbbrevOptions},
			},
		},
		{
			name: "object/delta",
			pkg:  "object/delta",
			errs: []error{
				deltaInvalidErr,
				&delta.LimitExceededError{},
				&delta.InvalidSearchOptionsError{Field: "Window", Value: "-1", Reason: "r"},
				delta.ErrInvalid,
				delta.ErrLimitExceeded,
				delta.ErrInvalidSearchOptions,
			},
			kinds: []sentinel{
				{"ErrInvalid", delta.ErrInvalid},
				{"ErrLimitExceeded", delta.ErrLimitExceeded},
				{"ErrInvalidSearchOptions", delta.ErrInvalidSearchOptions},
			},
		},
		{
			name: "object/gc",
			pkg:  "object/gc",
			errs: []error{
				&gc.InvalidOptionsError{Option: "o", Reason: "r"},
				&gc.RemovalRefusedError{Subject: "s", Reason: "r"},
				gc.ErrInvalidOptions,
				gc.ErrRemovalRefused,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", gc.ErrInvalidOptions},
				{"ErrRemovalRefused", gc.ErrRemovalRefused},
			},
		},
		{
			name: "object/loose",
			pkg:  "object/loose",
			errs: []error{
				&objloosecodec.InvalidOptionsError{Field: "compression", Value: "99", Detail: "d"},
				objloosecodec.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", objloosecodec.ErrInvalidOptions},
			},
		},
		{
			name: "object/midx",
			pkg:  "object/midx",
			errs: []error{
				&midx.InvalidOptionsError{Field: "Packs", Value: "0", Reason: "r"},
				midx.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", midx.ErrInvalidOptions},
			},
		},
		{
			name: "object/notes",
			pkg:  "object/notes",
			errs: []error{
				&notes.NoteExistsError{},
				&notes.NoteNotFoundError{},
				&notes.UnknownMergeStrategyError{Strategy: "bad"},
				&notes.IncompleteResolutionError{MissingNonNotes: []string{"p"}},
				&notes.InvalidOptionsError{Field: "Format", Reason: "r"},
				notes.ErrNoteExists,
				notes.ErrNoteNotFound,
				notes.ErrUnknownMergeStrategy,
				notes.ErrIncompleteResolution,
				notes.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrNoteExists", notes.ErrNoteExists},
				{"ErrNoteNotFound", notes.ErrNoteNotFound},
				{"ErrUnknownMergeStrategy", notes.ErrUnknownMergeStrategy},
				{"ErrIncompleteResolution", notes.ErrIncompleteResolution},
				{"ErrInvalidOptions", notes.ErrInvalidOptions},
			},
		},
		{
			name: "object/pack",
			pkg:  "object/pack",
			errs: []error{
				packInvalidErr,
				&pack.LimitExceededError{Kind: pack.LimitInputBytes, Limit: 1, Observed: 2},
				packUnresolvedErr,
				&pack.BaseRefusedError{Reason: "r"},
				&pack.InvalidOptionsError{Field: "Level", Value: "99", Reason: "r"},
				&pack.WritingOverflowError{Count: 2, Limit: 1, Reason: "r"},
				&pack.StalePinError{Reason: "r"},
				pack.ErrInvalid,
				pack.ErrLimitExceeded,
				pack.ErrUnresolvedBase,
				pack.ErrBaseRefused,
				pack.ErrInvalidOptions,
				pack.ErrWritingOverflow,
				pack.ErrStalePin,
			},
			kinds: []sentinel{
				{"ErrInvalid", pack.ErrInvalid},
				{"ErrLimitExceeded", pack.ErrLimitExceeded},
				{"ErrUnresolvedBase", pack.ErrUnresolvedBase},
				{"ErrBaseRefused", pack.ErrBaseRefused},
				{"ErrInvalidOptions", pack.ErrInvalidOptions},
				{"ErrWritingOverflow", pack.ErrWritingOverflow},
				{"ErrStalePin", pack.ErrStalePin},
			},
		},
		{
			name: "object/promisor",
			pkg:  "object/promisor",
			errs: []error{
				&promisor.PromisedError{Reason: "r"},
				&promisor.InvalidRefError{RefName: "bad", Reason: "r"},
				&promisor.FetchError{},
				promisorIncompleteFetchErr,
				promisor.ErrPromised,
				promisor.ErrInvalidRef,
				promisor.ErrFetchFailed,
				promisor.ErrIncompleteFetch,
			},
			kinds: []sentinel{
				{"ErrPromised", promisor.ErrPromised},
				{"ErrInvalidRef", promisor.ErrInvalidRef},
				{"ErrFetchFailed", promisor.ErrFetchFailed},
				{"ErrIncompleteFetch", promisor.ErrIncompleteFetch},
			},
		},
		{
			name: "object/repack",
			pkg:  "object/repack",
			errs: []error{
				&repack.RoundAbandonedError{Reason: "r"},
				&repack.InvalidRewriteSelectionError{Choice: "c", Reason: "r"},
				repackEvictOptsErr,
				&repack.PackPinnedError{Pack: "pack-1"},
				repack.ErrNotPromisorStore,
				repack.ErrInvalidRewriteSelection,
				repack.ErrInvalidEvictPromisorOptions,
				repack.ErrRoundAbandoned,
				repack.ErrPackPinned,
			},
			kinds: []sentinel{
				{"ErrNotPromisorStore", repack.ErrNotPromisorStore},
				{"ErrInvalidRewriteSelection", repack.ErrInvalidRewriteSelection},
				{"ErrInvalidEvictPromisorOptions", repack.ErrInvalidEvictPromisorOptions},
				{"ErrRoundAbandoned", repack.ErrRoundAbandoned},
				{"ErrPackPinned", repack.ErrPackPinned},
			},
		},
		{
			name: "object/shallow",
			pkg:  "object/shallow",
			errs: []error{
				&shallow.ConflictError{Reason: "r"},
				&shallow.InvalidChangeError{Reason: "r"},
				&shallow.LockedError{Lock: "shallow.lock"},
				shallow.ErrConflict,
				shallow.ErrInvalidChange,
				shallow.ErrLocked,
			},
			kinds: []sentinel{
				{"ErrConflict", shallow.ErrConflict},
				{"ErrInvalidChange", shallow.ErrInvalidChange},
				{"ErrLocked", shallow.ErrLocked},
			},
		},
		{
			name: "object/signature",
			pkg:  "object/signature",
			errs: []error{
				&signature.UnsupportedFormatError{Format: "f"},
				&signature.AmbiguousError{Reason: "d"},
				&signature.InvalidFormatError{Format: "f", Detail: "d"},
				&signature.FunctionFailureError{Role: "signer"},
				signature.ErrUnsupportedFormat,
				signature.ErrAmbiguous,
				signature.ErrInvalidFormat,
				signature.ErrFunctionFailed,
			},
			kinds: []sentinel{
				{"ErrUnsupportedFormat", signature.ErrUnsupportedFormat},
				{"ErrAmbiguous", signature.ErrAmbiguous},
				{"ErrInvalidFormat", signature.ErrInvalidFormat},
				{"ErrFunctionFailed", signature.ErrFunctionFailed},
			},
		},
		{
			name: "object/signature/sshsig",
			pkg:  "object/signature/sshsig",
			errs: []error{
				&sshsig.MalformedArmorError{Offset: 1, Reason: "r"},
				&sshsig.MalformedEnvelopeError{Field: "f", Reason: "r"},
				&sshsig.UnsupportedKeyAlgorithmError{Algorithm: "ssh-rsa", Reason: "r"},
				&sshsig.InvalidCertificateError{Field: "type", Reason: "r"},
				&sshsig.NamespaceMismatchError{Expected: "git", Actual: "file"},
				&sshsig.InvalidSignatureError{Reason: "r"},
				&sshsig.InvalidOptionsError{Option: "Namespace", Reason: "r"},
				sshsig.ErrMalformedArmor,
				sshsig.ErrMalformedEnvelope,
				sshsig.ErrUnsupportedKeyAlgorithm,
				sshsig.ErrInvalidCertificate,
				sshsig.ErrNamespaceMismatch,
				sshsig.ErrInvalidSignature,
				sshsig.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrMalformedArmor", sshsig.ErrMalformedArmor},
				{"ErrMalformedEnvelope", sshsig.ErrMalformedEnvelope},
				{"ErrUnsupportedKeyAlgorithm", sshsig.ErrUnsupportedKeyAlgorithm},
				{"ErrInvalidCertificate", sshsig.ErrInvalidCertificate},
				{"ErrNamespaceMismatch", sshsig.ErrNamespaceMismatch},
				{"ErrInvalidSignature", sshsig.ErrInvalidSignature},
				{"ErrInvalidOptions", sshsig.ErrInvalidOptions},
			},
		},
		{
			name: "object/translate",
			pkg:  "object/translate",
			errs: []error{
				&translate.UnmappedIDError{TargetFormat: object.SHA1},
				&translate.TranslationConflictError{Reason: "r"},
				&translate.TranslationUnavailableError{Reason: "r"},
				&translate.UntranslatableObjectError{Kind: object.KindBlob, Reason: "r"},
				&translate.InconsistentPartsError{Part: "p", Reason: "r"},
				translate.ErrUnmappedID,
				translate.ErrTranslationConflict,
				translate.ErrTranslationUnavailable,
				translate.ErrUntranslatableObject,
				translate.ErrInconsistentParts,
			},
			kinds: []sentinel{
				{"ErrUnmappedID", translate.ErrUnmappedID},
				{"ErrTranslationConflict", translate.ErrTranslationConflict},
				{"ErrTranslationUnavailable", translate.ErrTranslationUnavailable},
				{"ErrUntranslatableObject", translate.ErrUntranslatableObject},
				{"ErrInconsistentParts", translate.ErrInconsistentParts},
			},
		},
		{
			name: "object/multi",
			pkg:  "object/multi",
			errs: []error{
				&multi.AlternateConflictError{Path: "p", Reason: "r"},
				multi.ErrAlternateConflict,
			},
			kinds: []sentinel{
				{"ErrAlternateConflict", multi.ErrAlternateConflict},
			},
		},
		{
			name: "object/replace",
			pkg:  "object/replace",
			errs: []error{
				&replace.InvalidReplacementError{Reason: "r"},
				&replace.TypeMismatchError{OriginalKind: object.KindCommit, TargetKind: object.KindBlob},
				&replace.ChainRefusedError{Reason: "r"},
				replace.ErrInvalidReplacement,
				replace.ErrTypeMismatch,
				replace.ErrChainRefused,
			},
			kinds: []sentinel{
				{"ErrInvalidReplacement", replace.ErrInvalidReplacement},
				{"ErrTypeMismatch", replace.ErrTypeMismatch},
				{"ErrChainRefused", replace.ErrChainRefused},
			},
		},
		{
			name: "reference",
			pkg:  "reference",
			errs: []error{
				&reference.InvalidNameError{Name: "bad", Reason: "r"},
				&reference.UnresolvableError{IsCycle: true},
				&reference.NotExistError{},
				&reference.AlreadyExistsError{},
				&reference.WrongOldValueError{},
				&reference.InvalidNewValueError{Reason: "r"},
				&reference.ExpectedSymbolicError{},
				&reference.DuplicateUpdateError{FirstIndex: 0, SecondIndex: 1},
				&reference.NameConflictError{Reason: "r"},
				&reference.CaseConflictError{},
				&reference.LockHeldError{Path: "p"},
				&reference.MigrationRefusedError{Reason: "r"},
				&reference.HookRefusedError{Reason: "r"},
				&reference.OutcomeUnknownError{Subject: "p"},
				&reference.BatchOutcomeUnknownError{Subject: "p"},
				&reference.CorruptError{Location: "p", Detail: "d"},
				&reference.StorageFailureError{Path: "p", Op: "write"},
				&reference.BatchStorageFailureError{Path: "p"},
				&reference.CapabilityUnavailableError{Capability: "c"},
				&reference.InvalidOptionsError{Option: "Validator", Reason: "r"},
				reference.ErrInvalidName,
				reference.ErrUnresolvable,
				reference.ErrNotExist,
				reference.ErrAlreadyExists,
				reference.ErrWrongOldValue,
				reference.ErrInvalidNewValue,
				reference.ErrExpectedSymbolic,
				reference.ErrDuplicateUpdate,
				reference.ErrNameConflict,
				reference.ErrCaseConflict,
				reference.ErrLockHeld,
				reference.ErrMigrationRefused,
				reference.ErrHookRefused,
				reference.ErrOutcomeUnknown,
				reference.ErrCorrupt,
				reference.ErrStorageFailure,
				reference.ErrCapabilityUnavailable,
				reference.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidName", reference.ErrInvalidName},
				{"ErrUnresolvable", reference.ErrUnresolvable},
				{"ErrNotExist", reference.ErrNotExist},
				{"ErrAlreadyExists", reference.ErrAlreadyExists},
				{"ErrWrongOldValue", reference.ErrWrongOldValue},
				{"ErrInvalidNewValue", reference.ErrInvalidNewValue},
				{"ErrExpectedSymbolic", reference.ErrExpectedSymbolic},
				{"ErrDuplicateUpdate", reference.ErrDuplicateUpdate},
				{"ErrNameConflict", reference.ErrNameConflict},
				{"ErrCaseConflict", reference.ErrCaseConflict},
				{"ErrLockHeld", reference.ErrLockHeld},
				{"ErrMigrationRefused", reference.ErrMigrationRefused},
				{"ErrHookRefused", reference.ErrHookRefused},
				{"ErrOutcomeUnknown", reference.ErrOutcomeUnknown},
				{"ErrCorrupt", reference.ErrCorrupt},
				{"ErrStorageFailure", reference.ErrStorageFailure},
				{"ErrCapabilityUnavailable", reference.ErrCapabilityUnavailable},
				{"ErrInvalidOptions", reference.ErrInvalidOptions},
			},
		},
		{
			name: "reference/reflog",
			pkg:  "reference/reflog",
			errs: []error{
				&reflog.InvalidHistoryEntryError{Reason: "r"},
				&reflog.HistorySelectionChangedError{},
				&reflog.InvalidHistoryOpError{Reason: "r"},
				reflog.ErrInvalidHistoryEntry,
				reflog.ErrHistorySelectionChanged,
				reflog.ErrInvalidHistoryOp,
			},
			kinds: []sentinel{
				{"ErrInvalidHistoryEntry", reflog.ErrInvalidHistoryEntry},
				{"ErrHistorySelectionChanged", reflog.ErrHistorySelectionChanged},
				{"ErrInvalidHistoryOp", reflog.ErrInvalidHistoryOp},
			},
		},
		{
			name: "reference/reftable",
			pkg:  "reference/reftable",
			errs: []error{
				&reftable.InvalidOptionsError{Option: "BlockSize", Value: "-1", Reason: "r"},
				&reftable.InvalidCompactionFactorError{Factor: -1},
				reftable.ErrInvalidOptions,
				reftable.ErrInvalidCompactionFactor,
				reftable.ErrOpenReaderBusy,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", reftable.ErrInvalidOptions},
				{"ErrInvalidCompactionFactor", reftable.ErrInvalidCompactionFactor},
				{"ErrOpenReaderBusy", reftable.ErrOpenReaderBusy},
			},
		},
		{
			name: "rules/attr",
			pkg:  "rules/attr",
			errs: []error{
				&attr.UnavailableError{Path: "p", Attr: "a"},
				&attr.InvalidNameError{Name: "a"},
				attr.ErrUnavailable,
				attr.ErrInvalidName,
			},
			kinds: []sentinel{
				{"ErrUnavailable", attr.ErrUnavailable},
				{"ErrInvalidName", attr.ErrInvalidName},
			},
		},
		{
			name: "rules/gitignore",
			pkg:  "rules/gitignore",
			errs: []error{
				&gitignore.LimitExceededError{Source: "s", Size: 2, Limit: 1},
				gitignore.ErrLimitExceeded,
			},
			kinds: []sentinel{
				{"ErrLimitExceeded", gitignore.ErrLimitExceeded},
			},
		},
		{
			name: "rules/filter",
			pkg:  "rules/filter",
			errs: []error{
				&filter.InvalidOptionsError{Path: "p", Option: "Output"},
				filter.ErrInvalidOptions,
				&filter.MissingError{Path: "p", Driver: "d"},
				filter.ErrFilterMissing,
				&filter.FailedError{Path: "p", Driver: "d"},
				filter.ErrFilterFailed,
				&filter.EncodingError{Path: "p", Codec: "UTF-16"},
				filter.ErrEncodingFailure,
				&filter.IrreversibleEOLError{Path: "p"},
				filter.ErrIrreversibleEOL,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", filter.ErrInvalidOptions},
				{"ErrFilterMissing", filter.ErrFilterMissing},
				{"ErrFilterFailed", filter.ErrFilterFailed},
				{"ErrEncodingFailure", filter.ErrEncodingFailure},
				{"ErrIrreversibleEOL", filter.ErrIrreversibleEOL},
			},
		},
		{
			name: "rules/mailmap",
			pkg:  "rules/mailmap",
			errs: []error{
				&mailmap.InvalidOptionsError{Option: "Semantics", Reason: "r"},
				mailmap.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", mailmap.ErrInvalidOptions},
			},
		},
		{
			name: "rules/submodule",
			pkg:  "rules/submodule",
			errs: []error{
				&submodule.UnsafeDeclarationError{Submodule: "s", Cause: submodule.UnsafeEmptyName},
				submodule.ErrUnsafeDeclaration,
				&submodule.OverlapError{Submodule: "s", Candidate: "c"},
				submodule.ErrOverlap,
				&submodule.UndeclaredError{Path: "p"},
				submodule.ErrUndeclared,
				&submodule.UsesGitDirectoryError{Submodule: "s", Path: "p"},
				submodule.ErrUsesGitDirectory,
				&submodule.LifecycleRefusedError{Submodule: "s", Check: "c"},
				submodule.ErrLifecycleRefused,
				&submodule.ProgramFailedError{Submodule: "s", Program: "p", ExitCode: 1},
				submodule.ErrProgramFailed,
			},
			kinds: []sentinel{
				{"ErrUnsafeDeclaration", submodule.ErrUnsafeDeclaration},
				{"ErrOverlap", submodule.ErrOverlap},
				{"ErrUndeclared", submodule.ErrUndeclared},
				{"ErrUsesGitDirectory", submodule.ErrUsesGitDirectory},
				{"ErrLifecycleRefused", submodule.ErrLifecycleRefused},
				{"ErrProgramFailed", submodule.ErrProgramFailed},
			},
		},
		{
			name: "regex",
			pkg:  "regex",
			errs: []error{
				&regex.InvalidPatternError{Pattern: "(", Detail: "d"},
				&regex.PatternTooCostlyError{Limit: "pattern_bytes", Bound: 1},
				&pgrep.PatternTooCostlyError{Limit: "match_steps", Bound: 1, Path: "a.txt", Line: 1},
				&regex.EngineFailedError{Detail: "d"},
				&regex.CapabilityUnavailableError{Capability: "dialect"},
				regex.ErrInvalidPattern,
				regex.ErrPatternTooCostly,
				regex.ErrEngineFailed,
				regex.ErrCapabilityUnavailable,
			},
			kinds: []sentinel{
				{"ErrInvalidPattern", regex.ErrInvalidPattern},
				{"ErrPatternTooCostly", regex.ErrPatternTooCostly},
				{"ErrEngineFailed", regex.ErrEngineFailed},
				{"ErrCapabilityUnavailable", regex.ErrCapabilityUnavailable},
			},
		},
		{
			name: "syntax/pathspec",
			pkg:  "syntax/pathspec",
			errs: []error{
				&pathspec.InvalidPathspecError{Item: "x", Detail: "d"},
				pathspec.ErrInvalidPathspec,
			},
			kinds: []sentinel{
				{"ErrInvalidPathspec", pathspec.ErrInvalidPathspec},
			},
		},
		{
			name: "diff",
			pkg:  "diff",
			errs: []error{
				&diff.InvalidComparisonOptionsError{Option: "MinimumScore", Value: "-1", Reason: "r"},
				&diff.CapabilityUnavailableError{Capability: "regex", Role: "funcname"},
				&diff.OutsideRootError{Path: "../x"},
				diff.ErrInvalidComparisonOptions,
				diff.ErrCapabilityUnavailable,
				diff.ErrOutsideRoot,
			},
			kinds: []sentinel{
				{"ErrInvalidComparisonOptions", diff.ErrInvalidComparisonOptions},
				{"ErrCapabilityUnavailable", diff.ErrCapabilityUnavailable},
				{"ErrOutsideRoot", diff.ErrOutsideRoot},
			},
		},
		{
			name: "diff/content",
			pkg:  "diff/content",
			errs: []error{
				contentInvalidPatErr,
				content.ErrInvalidPattern,
			},
			kinds: []sentinel{
				{"ErrInvalidPattern", content.ErrInvalidPattern},
			},
		},
		{
			name: "diff/lines",
			pkg:  "diff/lines",
			errs: []error{
				&lines.InvalidLineOptionsError{Option: "ContextLines", Value: "-1", Reason: "r"},
				&lines.InvalidAlgorithmAnswerError{Rule: lines.RuleBounds, Detail: "d"},
				&lines.LineAlgorithmFailedError{Algorithm: "custom"},
				&lines.ComparisonTooLargeError{Side: lines.SideOld, Size: 10, Limit: 5},
				&lines.LineMatchingError{Role: lines.RoleFuncname, LineIndex: 0},
				lines.ErrInvalidLineOptions,
				lines.ErrInvalidAlgorithmAnswer,
				lines.ErrLineAlgorithmFailed,
				lines.ErrComparisonTooLarge,
				lines.ErrLineMatchingFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidLineOptions", lines.ErrInvalidLineOptions},
				{"ErrInvalidAlgorithmAnswer", lines.ErrInvalidAlgorithmAnswer},
				{"ErrLineAlgorithmFailed", lines.ErrLineAlgorithmFailed},
				{"ErrComparisonTooLarge", lines.ErrComparisonTooLarge},
				{"ErrLineMatchingFailed", lines.ErrLineMatchingFailed},
			},
		},
		{
			name: "rules/driver",
			pkg:  "rules/driver",
			errs: []error{
				&driver.DiffDriverFailedError{Driver: "d", Program: "p", Role: "textconv"},
				&driver.ProgramRefusedError{Program: "p", Role: "textconv", Path: "a"},
				driver.ErrDiffDriverFailed,
				driver.ErrProgramRefused,
			},
			kinds: []sentinel{
				{"ErrDiffDriverFailed", driver.ErrDiffDriverFailed},
				{"ErrProgramRefused", driver.ErrProgramRefused},
			},
		},
		{
			name: "diff-detect",
			pkg:  "diff",
			errs: []error{
				&diff.DetectionLimitExceededError{LimitKind: diff.LimitScoringInvocations, Bound: 1, Observed: 2},
				diff.ErrDetectionLimitExceeded,
			},
			kinds: []sentinel{
				{"ErrDetectionLimitExceeded", diff.ErrDetectionLimitExceeded},
			},
		},
		{
			name: "diff/patch",
			pkg:  "diff/patch",
			errs: []error{
				&patch.InvalidPatchOptionsError{Option: "Abbrev", Value: "3", Reason: "r"},
				&patch.MalformedPatchError{Offset: 1, Reason: "r"},
				patchStorageErr,
				&patch.InvalidApplyOptionsError{Option: "StripComponents", Value: "-1", Reason: "r"},
				&patch.EmptyPatchRefusedError{Reason: "r"},
				&patch.UnsafePathError{Path: "../x", PatchOrdinal: 1, Reason: "r"},
				&patch.NotApplicableError{Path: "x", PatchOrdinal: 1, Condition: patch.ConditionHunkMismatch, Reason: "r"},
				&patch.StaleApplicationReportError{Reason: "r"},
				patch.ErrInvalidPatchOptions,
				patch.ErrMalformedPatch,
				patch.ErrStorageFailure,
				patch.ErrInvalidApplyOptions,
				patch.ErrEmptyPatchRefused,
				patch.ErrUnsafePath,
				patch.ErrPatchNotApplicable,
				patch.ErrStalePlan,
			},
			kinds: []sentinel{
				{"ErrInvalidPatchOptions", patch.ErrInvalidPatchOptions},
				{"ErrMalformedPatch", patch.ErrMalformedPatch},
				{"ErrStorageFailure", patch.ErrStorageFailure},
				{"ErrInvalidApplyOptions", patch.ErrInvalidApplyOptions},
				{"ErrEmptyPatchRefused", patch.ErrEmptyPatchRefused},
				{"ErrUnsafePath", patch.ErrUnsafePath},
				{"ErrPatchNotApplicable", patch.ErrPatchNotApplicable},
				{"ErrStalePlan", patch.ErrStalePlan},
			},
		},
		{
			name: "diff/content-stat",
			pkg:  "diff/content",
			errs: []error{
				&content.InvalidStatOptionsError{Option: "Mode", Value: "99", Reason: "r"},
				content.ErrInvalidStatOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidStatOptions", content.ErrInvalidStatOptions},
			},
		},
		{
			name: "porcelain/remote",
			pkg:  "porcelain/remote",
			errs: []error{
				&remote.ChangeRefusedError{Remote: "origin", Reason: "r"},
				&remote.ApplicationRefusedError{Phase: "fetch", Reason: "r"},
				remote.ErrChangeRefused,
				remote.ErrApplicationRefused,
			},
			kinds: []sentinel{
				{"ErrChangeRefused", remote.ErrChangeRefused},
				{"ErrApplicationRefused", remote.ErrApplicationRefused},
			},
		},
		{
			name: "worktree",
			pkg:  "worktree",
			errs: []error{
				&worktree.WouldLoseWorkError{Reason: "r"},
				&worktree.LockedError{ID: "wt", Reason: "r"},
				&worktree.NotRegisteredError{Name: "wt"},
				&worktree.ExistsError{Name: "wt", Path: "p"},
				&worktree.MainWorktreeRefusedError{Operation: "remove"},
				&worktree.CorruptStateError{Path: "MERGE_HEAD", Reason: "r"},
				&worktree.UnknownOperationError{Feature: "f"},
				&worktree.WorkspaceError{Kind: worktree.ErrNoEntry, Path: "p"},
				&worktree.WorkspaceError{Kind: worktree.ErrEntryExists, Path: "p"},
				&worktree.WorkspaceError{Kind: worktree.ErrOutsideRoot, Path: "../p"},
				&worktree.WorkspaceError{Kind: worktree.ErrStorageFailure, Path: "p"},
				&worktree.WorkspaceError{Kind: worktree.ErrOutcomeUnknown, Path: "p"},
				&worktree.ProviderRelocationError{Kind: worktree.ErrStorageFailure, ID: "wt"},
				&worktree.ProviderRelocationError{Kind: worktree.ErrOutcomeUnknown, ID: "wt"},
				&worktree.InvalidOptionsError{Option: "o", Reason: "r"},
				&worktree.CheckoutConflictError{Reason: "r"},
				&worktree.StalePlanError{Reason: "r"},
				&worktree.UnsafePathError{Path: "../p", Rule: "dotdot"},
				&worktree.NotRepresentableError{Reason: "r"},
				&worktree.IgnoredPathError{Paths: []string{"p"}},
				&worktree.NothingMatchedError{Items: []string{"p"}},
				&worktree.SkippedPathError{Paths: []string{"p"}},
				&worktree.OperationNotReadyError{Operation: "merge", Reason: "r"},
				&worktree.OperationBusyError{Requested: "merge", Obstructing: "cherry-pick"},
				&worktree.OperationPreconditionError{Operation: "merge", Reason: "r"},
				&worktree.MergeAbandonmentRefusedError{Operation: "merge", Reason: "r"},
				&worktree.RecoveryStateChangedError{Operation: "stash", Reason: "r"},
				&worktree.NativeProgressError{Operation: "rebase", Reason: "r"},
				worktreeEmptyContErr,
				&worktree.InvalidStashError{Check: "parents", Reason: "r"},
				&worktree.StashPreconditionError{Operation: "push", Reason: "r"},
				&worktree.StashSelectionEmptyError{Reason: "r"},
				worktree.ErrWouldLoseWork,
				worktree.ErrWorktreeLocked,
				worktree.ErrNotRegistered,
				worktree.ErrWorktreeExists,
				worktree.ErrMainWorktreeRefused,
				worktree.ErrNoEntry,
				worktree.ErrEntryExists,
				worktree.ErrOutsideRoot,
				worktree.ErrCorrupt,
				worktree.ErrUnknownOperation,
				worktree.ErrStorageFailure,
				worktree.ErrOutcomeUnknown,
				worktree.ErrInvalidOptions,
				worktree.ErrCheckoutConflict,
				worktree.ErrStalePlan,
				worktree.ErrUnsafePath,
				worktree.ErrNotRepresentable,
				worktree.ErrIgnoredPathRefused,
				worktree.ErrNothingMatched,
				worktree.ErrSkippedPathRefused,
				worktree.ErrOperationNotReady,
				worktree.ErrOperationBusy,
				worktree.ErrOperationPreconditionFailed,
				worktree.ErrMergeAbandonmentRefused,
				worktree.ErrRecoveryStateChanged,
				worktree.ErrNativeProgressBeyondRecovery,
				worktree.ErrEmptyContinuationRefused,
				worktree.ErrInvalidStash,
				worktree.ErrStashPreconditionFailed,
				worktree.ErrStashSelectionEmpty,
			},
			kinds: []sentinel{
				{"ErrWouldLoseWork", worktree.ErrWouldLoseWork},
				{"ErrWorktreeLocked", worktree.ErrWorktreeLocked},
				{"ErrNotRegistered", worktree.ErrNotRegistered},
				{"ErrWorktreeExists", worktree.ErrWorktreeExists},
				{"ErrMainWorktreeRefused", worktree.ErrMainWorktreeRefused},
				{"ErrNoEntry", worktree.ErrNoEntry},
				{"ErrEntryExists", worktree.ErrEntryExists},
				{"ErrOutsideRoot", worktree.ErrOutsideRoot},
				{"ErrCorrupt", worktree.ErrCorrupt},
				{"ErrUnknownOperation", worktree.ErrUnknownOperation},
				{"ErrStorageFailure", worktree.ErrStorageFailure},
				{"ErrOutcomeUnknown", worktree.ErrOutcomeUnknown},
				{"ErrInvalidOptions", worktree.ErrInvalidOptions},
				{"ErrCheckoutConflict", worktree.ErrCheckoutConflict},
				{"ErrStalePlan", worktree.ErrStalePlan},
				{"ErrUnsafePath", worktree.ErrUnsafePath},
				{"ErrNotRepresentable", worktree.ErrNotRepresentable},
				{"ErrIgnoredPathRefused", worktree.ErrIgnoredPathRefused},
				{"ErrNothingMatched", worktree.ErrNothingMatched},
				{"ErrSkippedPathRefused", worktree.ErrSkippedPathRefused},
				{"ErrOperationNotReady", worktree.ErrOperationNotReady},
				{"ErrOperationBusy", worktree.ErrOperationBusy},
				{"ErrOperationPreconditionFailed", worktree.ErrOperationPreconditionFailed},
				{"ErrMergeAbandonmentRefused", worktree.ErrMergeAbandonmentRefused},
				{"ErrRecoveryStateChanged", worktree.ErrRecoveryStateChanged},
				{"ErrNativeProgressBeyondRecovery", worktree.ErrNativeProgressBeyondRecovery},
				{"ErrEmptyContinuationRefused", worktree.ErrEmptyContinuationRefused},
				{"ErrInvalidStash", worktree.ErrInvalidStash},
				{"ErrStashPreconditionFailed", worktree.ErrStashPreconditionFailed},
				{"ErrStashSelectionEmpty", worktree.ErrStashSelectionEmpty},
			},
		},
		{
			name: "merge",
			pkg:  "merge",
			errs: []error{
				&merge.InvalidMergeOptionsError{Option: "SubtreePrefix", Reason: "r"},
				&merge.InvalidMergeTreeError{Path: "a", Check: "entryAdmission", Detail: "d"},
				&merge.InvalidSeamAnswerError{Role: "resolver", Seam: "PathResolver", Check: "containment", Detail: "d"},
				&merge.StrategyFailedError{Strategies: []string{"ort"}, Diagnostic: "d"},
				&merge.InvalidCommitOptionsError{Option: "Ref", Reason: "r"},
				&merge.NoIdentityError{Role: merge.IdentityAuthor, Reason: "r"},
				&merge.EmptyCommitRefusedError{},
				&merge.EmptyMessageRefusedError{MessageKind: merge.EmptyMessage, Reason: "r"},
				&merge.HookRefusedError{Role: merge.HookPreCommit},
				&merge.MessageFuncFailedError{Role: "cleanup"},
				&merge.ProgramRefusedError{Program: "gpg", Role: "pre-commit", Reason: "r"},
				&merge.StorageFailureError{Operation: "cleanup", RetainedPaths: []string{"tmp"}},
				&merge.CommitOperationError{Phase: merge.PhaseValidate, Input: "Ref", Cause: merge.ErrInvalidCommitOptions},
				&merge.InvalidSequenceError{Position: 0, Input: "pick", Reason: "r"},
				&merge.SequenceFuncFailedError{Position: 0, Command: []byte("false")},
				&merge.EmptyContinuationRefusedError{Position: 0},
				&merge.SequenceOperationError{Position: 0, Phase: merge.SeqPhaseStep, Cause: merge.ErrInvalidSequence},
				merge.ErrInvalidMergeOptions,
				merge.ErrInvalidMergeTree,
				merge.ErrInvalidSeamAnswer,
				merge.ErrMergeStrategyFailed,
				merge.ErrInvalidCommitOptions,
				merge.ErrNoIdentity,
				merge.ErrEmptyCommitRefused,
				merge.ErrEmptyMessageRefused,
				merge.ErrHookRefused,
				merge.ErrMessageFuncFailed,
				merge.ErrProgramRefused,
				merge.ErrStorageFailure,
				merge.ErrInvalidSequence,
				merge.ErrSequenceFuncFailed,
				merge.ErrEmptyContinuationRefused,
			},
			kinds: []sentinel{
				{"ErrInvalidMergeOptions", merge.ErrInvalidMergeOptions},
				{"ErrInvalidMergeTree", merge.ErrInvalidMergeTree},
				{"ErrInvalidSeamAnswer", merge.ErrInvalidSeamAnswer},
				{"ErrMergeStrategyFailed", merge.ErrMergeStrategyFailed},
				{"ErrInvalidCommitOptions", merge.ErrInvalidCommitOptions},
				{"ErrNoIdentity", merge.ErrNoIdentity},
				{"ErrEmptyCommitRefused", merge.ErrEmptyCommitRefused},
				{"ErrEmptyMessageRefused", merge.ErrEmptyMessageRefused},
				{"ErrHookRefused", merge.ErrHookRefused},
				{"ErrMessageFuncFailed", merge.ErrMessageFuncFailed},
				{"ErrProgramRefused", merge.ErrProgramRefused},
				{"ErrStorageFailure", merge.ErrStorageFailure},
				{"ErrInvalidSequence", merge.ErrInvalidSequence},
				{"ErrSequenceFuncFailed", merge.ErrSequenceFuncFailed},
				{"ErrEmptyContinuationRefused", merge.ErrEmptyContinuationRefused},
			},
		},
		{
			name: "merge/statefiles",
			pkg:  "merge/statefiles",
			errs: []error{
				&statefiles.CorruptStateError{Path: "MERGE_HEAD", Reason: "r"},
				&statefiles.UnknownOperationError{Feature: "f", Reason: "r"},
				&statefiles.InvalidOptionsError{Field: "Format", Reason: "r"},
				&statefiles.StorageFailureError{Path: "MERGE_HEAD", Op: "read"},
				&statefiles.OutsideRootError{Path: "../evil", Op: "lstat"},
				&statefiles.LockHeldError{Path: "rebase-merge/git-rebase-todo.lock"},
				statefiles.ErrNoEntry,
				statefiles.ErrOutsideRoot,
				statefiles.ErrCorrupt,
				statefiles.ErrUnknownOperation,
				statefiles.ErrInvalidOptions,
				statefiles.ErrStorageFailure,
				statefiles.ErrLockHeld,
			},
			kinds: []sentinel{
				{"ErrNoEntry", statefiles.ErrNoEntry},
				{"ErrOutsideRoot", statefiles.ErrOutsideRoot},
				{"ErrCorrupt", statefiles.ErrCorrupt},
				{"ErrUnknownOperation", statefiles.ErrUnknownOperation},
				{"ErrInvalidOptions", statefiles.ErrInvalidOptions},
				{"ErrStorageFailure", statefiles.ErrStorageFailure},
				{"ErrLockHeld", statefiles.ErrLockHeld},
			},
		},
		{
			name: "config/repo-merge",
			pkg:  "config/repo",
			errs: []error{
				cfgmergeInvalidCfgErr,
				repo.ErrInvalidMergeConfig,
			},
			kinds: []sentinel{
				{"ErrInvalidMergeConfig", repo.ErrInvalidMergeConfig},
			},
		},
		{
			name: "merge/text",
			pkg:  "merge/text",
			errs: []error{
				&mergetext.InvalidMergeOptionsError{Option: "MarkerSize", Reason: "r"},
				&mergetext.InvalidSeamAnswerError{Role: mergetext.SeamResolver, Rule: "empty_line", Detail: "d"},
				&mergetext.DriverResultTooLargeError{Driver: "text", Size: 10, Bound: 5},
				&mergetext.MergeSeamFailedError{Role: mergetext.SeamDriver, Seam: "ext"},
				&mergetext.StorageFailureError{Operation: "cleanup", Paths: []string{"tmp"}, Reason: "r"},
				mergetext.ErrInvalidMergeOptions,
				mergetext.ErrInvalidSeamAnswer,
				mergetext.ErrDriverResultTooLarge,
				mergetext.ErrMergeSeamFailed,
				mergetext.ErrStorageFailure,
			},
			kinds: []sentinel{
				{"ErrInvalidMergeOptions", mergetext.ErrInvalidMergeOptions},
				{"ErrInvalidSeamAnswer", mergetext.ErrInvalidSeamAnswer},
				{"ErrDriverResultTooLarge", mergetext.ErrDriverResultTooLarge},
				{"ErrMergeSeamFailed", mergetext.ErrMergeSeamFailed},
				{"ErrStorageFailure", mergetext.ErrStorageFailure},
			},
		},
		{
			name: "pktline",
			pkg:  "pktline",
			errs: []error{
				&pktline.ProtocolError{Service: "git-upload-pack", Reason: "r"},
				&pktline.RemoteError{Source: pktline.RemoteSourceErrPacket, Message: "m"},
				pktline.ErrProtocol,
				pktline.ErrRemote,
			},
			kinds: []sentinel{
				{"ErrProtocol", pktline.ErrProtocol},
				{"ErrRemote", pktline.ErrRemote},
			},
		},
		{
			name: "worktree/filterproto",
			pkg:  "worktree/filterproto",
			errs: []error{
				&filterproto.FilterError{Driver: "lfs", Path: "a.bin", Direction: filterproto.DirectionSmudge, Reason: filterproto.FailureStatusError, Status: "error"},
				&filterproto.DirectionAbsentError{Driver: "lfs", Path: "a.bin", Direction: filterproto.DirectionClean},
				&filterproto.InvalidOptionsError{Field: "Pathname", Reason: "empty"},
				filterproto.ErrFilterFailed,
				filterproto.ErrDirectionAbsent,
				filterproto.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrFilterFailed", filterproto.ErrFilterFailed},
				{"ErrDirectionAbsent", filterproto.ErrDirectionAbsent},
				{"ErrInvalidOptions", filterproto.ErrInvalidOptions},
			},
		},
		{
			name: "transport/urlpolicy",
			pkg:  "transport/urlpolicy",
			errs: []error{
				&urlpolicy.URLRefusedError{Target: "https://host/repo", Reason: "r"},
				&urlpolicy.URLNormalizeError{Value: "://bad", Detail: "r"},
				urlpolicy.ErrURLRefused,
				urlpolicy.ErrInvalidURL,
			},
			kinds: []sentinel{
				{"ErrURLRefused", urlpolicy.ErrURLRefused},
				{"ErrInvalidURL", urlpolicy.ErrInvalidURL},
			},
		},
		{
			name: "transport/ssh",
			pkg:  "transport/ssh",
			errs: []error{
				tsshHostKeyErr,
				&tssh.AuthError{Host: "git.example.com", Reason: "r"},
				&tssh.AgentError{Op: "list", Reason: "r"},
				tssh.ErrHostKeyRejected,
				tssh.ErrAuthenticationFailed,
				tssh.ErrAgentUnavailable,
			},
			kinds: []sentinel{
				{"ErrHostKeyRejected", tssh.ErrHostKeyRejected},
				{"ErrAuthenticationFailed", tssh.ErrAuthenticationFailed},
				{"ErrAgentUnavailable", tssh.ErrAgentUnavailable},
			},
		},
		{
			name: "transport/bundle",
			pkg:  "transport/bundle",
			errs: []error{
				&tbundle.InvalidBundleError{Field: "signature", Reason: "r"},
				&tbundle.PrerequisiteMissingError{Reason: "r"},
				&tbundle.CarrierFailureError{Phase: "header", Reason: "r"},
				tbundle.ErrInvalidBundle,
				tbundle.ErrPrerequisiteMissing,
				tbundle.ErrCarrierFailure,
			},
			kinds: []sentinel{
				{"ErrInvalidBundle", tbundle.ErrInvalidBundle},
				{"ErrPrerequisiteMissing", tbundle.ErrPrerequisiteMissing},
				{"ErrCarrierFailure", tbundle.ErrCarrierFailure},
			},
		},
		{
			name: "transport/static",
			pkg:  "transport/static",
			errs: []error{
				&tstatic.InvalidOptionsError{Field: "Bounds.MaxBytes", Value: "-1", Reason: "r"},
				&tstatic.NoEntryError{Path: "HEAD"},
				&tstatic.OutsideRootError{Path: "../etc/passwd", Reason: "r"},
				&tstatic.CapabilityMissingError{Feature: "shallow", Reason: "r"},
				&tstatic.ExpectationMismatchError{Reason: "r"},
				&tstatic.PushRejectedError{Reason: "r"},
				&tstatic.CarrierFailureError{Path: "HEAD", Reason: "r"},
				&tstatic.CorruptError{File: "info/refs", Reason: "r"},
				&tstatic.FetchIncompleteError{},
				tstatic.ErrInvalidOptions,
				tstatic.ErrNoEntry,
				tstatic.ErrOutsideRoot,
				tstatic.ErrCorrupt,
				tstatic.ErrCapabilityMissing,
				tstatic.ErrExpectationMismatch,
				tstatic.ErrPushRejected,
				tstatic.ErrFetchIncomplete,
				tstatic.ErrCarrierFailure,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", tstatic.ErrInvalidOptions},
				{"ErrNoEntry", tstatic.ErrNoEntry},
				{"ErrOutsideRoot", tstatic.ErrOutsideRoot},
				{"ErrCorrupt", tstatic.ErrCorrupt},
				{"ErrCapabilityMissing", tstatic.ErrCapabilityMissing},
				{"ErrExpectationMismatch", tstatic.ErrExpectationMismatch},
				{"ErrPushRejected", tstatic.ErrPushRejected},
				{"ErrFetchIncomplete", tstatic.ErrFetchIncomplete},
				{"ErrCarrierFailure", tstatic.ErrCarrierFailure},
			},
		},
		{
			name: "host-program",
			pkg:  "host",
			errs: []error{
				&host.ProgramRefusedError{Program: "hook", Role: host.RoleHook},
				host.ErrProgramRefused,
			},
			kinds: []sentinel{
				{"ErrProgramRefused", host.ErrProgramRefused},
			},
		},
		{
			name: "host-env",
			pkg:  "host",
			errs: []error{
				&host.UntrustedError{Path: "/repo", Reason: "dubious ownership"},
				host.ErrUntrusted,
			},
			kinds: []sentinel{
				{"ErrUntrusted", host.ErrUntrusted},
			},
		},
		{
			name: "config/repo-identity",
			pkg:  "config/repo",
			errs: []error{
				&repo.NoIdentityError{Operation: "commit", Role: repo.RoleAuthor},
				repo.ErrNoIdentity,
			},
			kinds: []sentinel{
				{"ErrNoIdentity", repo.ErrNoIdentity},
			},
		},
		{
			name: "repository",
			pkg:  "repository",
			errs: []error{
				&repository.CheckedOutBranchError{WorktreeID: "wt1"},
				&repository.UnheldTargetError{},
				&repository.InconsistentPartsError{Part: "objects"},
				&repository.MissingContextError{Operation: "op", Missing: "HEAD"},
				&repository.ExistsError{Location: "/repo"},
				&repository.NoRepositoryError{Location: "/repo"},
				&repository.PublicationDeniedError{Operation: "Update"},
				&repository.UnsupportedFormatError{Declaration: "extensions.compatObjectFormat", Value: "sha1"},
				repository.ErrCheckedOutBranch,
				repository.ErrUnheldTarget,
				repository.ErrInconsistentParts,
				repository.ErrMissingContext,
				repository.ErrRepositoryExists,
				repository.ErrNoRepository,
				repository.ErrPublicationDenied,
				repository.ErrUnsupportedFormat,
			},
			kinds: []sentinel{
				{"ErrCheckedOutBranch", repository.ErrCheckedOutBranch},
				{"ErrUnheldTarget", repository.ErrUnheldTarget},
				{"ErrInconsistentParts", repository.ErrInconsistentParts},
				{"ErrMissingContext", repository.ErrMissingContext},
				{"ErrRepositoryExists", repository.ErrRepositoryExists},
				{"ErrNoRepository", repository.ErrNoRepository},
				{"ErrPublicationDenied", repository.ErrPublicationDenied},
				{"ErrUnsupportedFormat", repository.ErrUnsupportedFormat},
			},
		},
		{
			name: "gitdir",
			pkg:  "gitdir",
			errs: []error{
				&gitdir.UnknownExtensionError{Path: "/repo/.git/config", Version: 1, Extensions: []string{"futureext"}},
				&gitdir.InvalidRepositoryInputError{Path: "/repo", Field: "Objects.SharedDir", Value: "/other", Reason: "r"},
				&gitdir.InvalidWorktreeInputError{ID: "wt", Path: "/repo", Field: "ID", Value: "../x", Reason: "r"},
				&gitdir.WorktreeLocationMismatchError{StoragePath: "/wt", ExpectedRegDir: "/repo/.git/worktrees/wt", ExpectedID: "wt", ObservedDotGit: "missing", Reason: "r"},
				&gitdir.WorktreeHasSubmodulesError{ID: "wt", RegDir: "/repo/.git/worktrees/wt", SubmodulePaths: []string{"sub"}},
				&gitdir.LocationOccupiedError{Path: "/repo", Reason: "non-empty"},
				&gitdir.CreationCleanupRefusedError{Path: "/repo", Check: "staging", Reason: "r"},
				&gitdir.CorruptError{Path: "/repo/.git", Offset: 0, Field: "gitdir", Reason: "r"},
				&gitdir.StorageFailureError{Path: "/repo", Op: "stat"},
				&gitdir.OutcomeUnknownError{Path: "/repo", Op: "fsync"},
				gitdir.ErrUnknownExtension,
				gitdir.ErrInvalidRepositoryInput,
				gitdir.ErrInvalidWorktreeInput,
				gitdir.ErrWorktreeLocationMismatch,
				gitdir.ErrWorktreeHasSubmodules,
				gitdir.ErrLocationOccupied,
				gitdir.ErrCreationCleanupRefused,
				gitdir.ErrCorrupt,
				gitdir.ErrStorageFailure,
				gitdir.ErrOutcomeUnknown,
			},
			kinds: []sentinel{
				{"ErrUnknownExtension", gitdir.ErrUnknownExtension},
				{"ErrInvalidRepositoryInput", gitdir.ErrInvalidRepositoryInput},
				{"ErrInvalidWorktreeInput", gitdir.ErrInvalidWorktreeInput},
				{"ErrWorktreeLocationMismatch", gitdir.ErrWorktreeLocationMismatch},
				{"ErrWorktreeHasSubmodules", gitdir.ErrWorktreeHasSubmodules},
				{"ErrLocationOccupied", gitdir.ErrLocationOccupied},
				{"ErrCreationCleanupRefused", gitdir.ErrCreationCleanupRefused},
				{"ErrCorrupt", gitdir.ErrCorrupt},
				{"ErrStorageFailure", gitdir.ErrStorageFailure},
				{"ErrOutcomeUnknown", gitdir.ErrOutcomeUnknown},
			},
		},
		{
			name: "syntax/gitdate",
			pkg:  "syntax/gitdate",
			errs: []error{
				&gitdate.InvalidDateError{Input: "bad", Reason: "invalid"},
				gitdate.ErrInvalidDate,
			},
			kinds: []sentinel{
				{"ErrInvalidDate", gitdate.ErrInvalidDate},
			},
		},
		{
			name: "lib/ewah",
			pkg:  "lib/ewah",
			errs: []error{
				&ewah.CorruptError{Offset: 0, Reason: "r"},
				ewah.ErrCorrupt,
			},
			kinds: []sentinel{
				{"ErrCorrupt", ewah.ErrCorrupt},
			},
		},
		{
			name: "lib/varint",
			pkg:  "lib/varint",
			errs: []error{
				&varint.DecodeError{Kind: varint.ErrTruncated},
				&varint.DecodeError{Kind: varint.ErrOverflow},
				varint.ErrTruncated,
				varint.ErrOverflow,
			},
			kinds: []sentinel{
				{"ErrTruncated", varint.ErrTruncated},
				{"ErrOverflow", varint.ErrOverflow},
			},
		},
		{
			name: "lib/quote",
			pkg:  "lib/quote",
			errs: []error{
				&quote.SyntaxError{Reason: "r"},
				quote.ErrInvalidQuoted,
			},
			kinds: []sentinel{
				{"ErrInvalidQuoted", quote.ErrInvalidQuoted},
			},
		},
		{
			name: "lib/base85",
			pkg:  "lib/base85",
			errs: []error{
				&base85.ChunkLengthError{Length: 0},
				&base85.CorruptError{Reason: "r"},
				base85.ErrInvalidChunkLength,
				base85.ErrInvalidBase85,
			},
			kinds: []sentinel{
				{"ErrInvalidChunkLength", base85.ErrInvalidChunkLength},
				{"ErrInvalidBase85", base85.ErrInvalidBase85},
			},
		},
		{
			name: "lib/zlibstream",
			pkg:  "lib/zlibstream",
			errs: []error{
				&zlibstream.InvalidLevelError{Level: 99},
				&zlibstream.HeaderError{Kind: zlibstream.ErrInvalidHeader, Reason: "r"},
				&zlibstream.HeaderError{Kind: zlibstream.ErrPresetDictionary, Reason: "r"},
				&zlibstream.StreamError{Kind: zlibstream.ErrCorruptStream, Reason: "r"},
				&zlibstream.StreamError{Kind: zlibstream.ErrTrailingBytes, Reason: "r"},
				&zlibstream.SizeMismatchError{Declared: 4, Actual: 2, Truncated: true},
				zlibstream.ErrInvalidLevel,
				zlibstream.ErrInvalidHeader,
				zlibstream.ErrPresetDictionary,
				zlibstream.ErrCorruptStream,
				zlibstream.ErrSizeMismatch,
				zlibstream.ErrTrailingBytes,
			},
			kinds: []sentinel{
				{"ErrInvalidLevel", zlibstream.ErrInvalidLevel},
				{"ErrInvalidHeader", zlibstream.ErrInvalidHeader},
				{"ErrPresetDictionary", zlibstream.ErrPresetDictionary},
				{"ErrCorruptStream", zlibstream.ErrCorruptStream},
				{"ErrSizeMismatch", zlibstream.ErrSizeMismatch},
				{"ErrTrailingBytes", zlibstream.ErrTrailingBytes},
			},
		},
		{
			name: "lib/iobound",
			pkg:  "lib/iobound",
			errs: []error{
				&iobound.IdleTimeoutError{Op: "read"},
				iobound.ErrIdleTimeout,
			},
			kinds: []sentinel{
				{"ErrIdleTimeout", iobound.ErrIdleTimeout},
			},
		},
		{
			name: "lib/whitespace",
			pkg:  "lib/whitespace",
			errs: []error{
				&whitespace.InvalidRuleError{Option: "whitespace", Reason: "r"},
				whitespace.ErrInvalidRule,
			},
			kinds: []sentinel{
				{"ErrInvalidRule", whitespace.ErrInvalidRule},
			},
		},
		{
			name: "index",
			pkg:  "index",
			errs: []error{
				&index.UnmergedError{Path: "p", Reason: "r"},
				&index.ReplacedError{Path: "p", Reason: "r"},
				&index.InvalidEntryError{Path: "p", Reason: "r"},
				&index.LockHeldError{Path: "p"},
				&index.CorruptError{File: "index", Offset: 0, Reason: "r"},
				&index.StorageFailureError{Path: "index", Op: "read"},
				&index.OutcomeUnknownError{Path: "index", Op: "fsync-dir", RenameCompleted: true},
				&index.UnknownExtensionError{Signature: [4]byte{'z', 'e', 'x', 't'}},
				&index.InvalidOptionError{Field: "Version", Reason: "r"},
				index.ErrUnmerged,
				index.ErrReplaced,
				index.ErrInvalidEntry,
				index.ErrLockHeld,
				index.ErrCorrupt,
				index.ErrStorageFailure,
				index.ErrOutcomeUnknown,
				index.ErrUnknownExtension,
				index.ErrInvalidOption,
			},
			kinds: []sentinel{
				{"ErrUnmerged", index.ErrUnmerged},
				{"ErrReplaced", index.ErrReplaced},
				{"ErrInvalidEntry", index.ErrInvalidEntry},
				{"ErrLockHeld", index.ErrLockHeld},
				{"ErrCorrupt", index.ErrCorrupt},
				{"ErrStorageFailure", index.ErrStorageFailure},
				{"ErrOutcomeUnknown", index.ErrOutcomeUnknown},
				{"ErrUnknownExtension", index.ErrUnknownExtension},
				{"ErrInvalidOption", index.ErrInvalidOption},
			},
		},
		{
			name: "revision",
			pkg:  "revision",
			errs: []error{
				&revision.InvalidWalkOptionsError{Option: "Skip", Reason: "r"},
				&revision.InvalidObjectFilterError{Spec: "auto", Reason: "r"},
				&revision.TreeTooDeepError{Depth: 2, Limit: 1},
				&revision.GraphCycleError{},
				&revision.InvalidExpressionError{Expression: "..", Reason: "r"},
				&revision.UnknownRevisionError{Operand: "x", Reason: "r"},
				&revision.AmbiguousIDError{Prefix: "abcd"},
				&revision.FormRefusedError{Form: ":/x", Categories: revision.FormMessageSearch},
				&revision.MissingDependencyError{Form: "@{0}", Dependency: "reflog.Reader"},
				revision.ErrInvalidWalkOptions,
				revision.ErrInvalidObjectFilter,
				revision.ErrTreeTooDeep,
				revision.ErrGraphCycle,
				revision.ErrInvalidExpression,
				revision.ErrUnknownRevision,
				revision.ErrAmbiguousID,
				revision.ErrFormRefused,
				revision.ErrMissingDependency,
			},
			kinds: []sentinel{
				{"ErrInvalidWalkOptions", revision.ErrInvalidWalkOptions},
				{"ErrInvalidObjectFilter", revision.ErrInvalidObjectFilter},
				{"ErrTreeTooDeep", revision.ErrTreeTooDeep},
				{"ErrGraphCycle", revision.ErrGraphCycle},
				{"ErrInvalidExpression", revision.ErrInvalidExpression},
				{"ErrUnknownRevision", revision.ErrUnknownRevision},
				{"ErrAmbiguousID", revision.ErrAmbiguousID},
				{"ErrFormRefused", revision.ErrFormRefused},
				{"ErrMissingDependency", revision.ErrMissingDependency},
			},
		},
		{
			name: "revision/bisect",
			pkg:  "revision/bisect",
			errs: []error{
				&bisect.InvalidOptionsError{Option: "Objects", Value: "v", Reason: "r"},
				&bisect.InvalidStateError{Field: "Bad", Reason: "r"},
				&bisect.TestFailedError{Reason: "r"},
				bisect.ErrInvalidOptions,
				bisect.ErrInvalidState,
				bisect.ErrTestFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", bisect.ErrInvalidOptions},
				{"ErrInvalidState", bisect.ErrInvalidState},
				{"ErrTestFailed", bisect.ErrTestFailed},
			},
		},
		{
			name: "revision/bitmap",
			pkg:  "revision/bitmap",
			errs: []error{
				&bitmap.InvalidOptionsError{Option: "Selection", Reason: "r"},
				&bitmap.WritingRefusedError{Reason: "r"},
				bitmap.ErrInvalidOptions,
				bitmap.ErrWritingRefused,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", bitmap.ErrInvalidOptions},
				{"ErrWritingRefused", bitmap.ErrWritingRefused},
			},
		},
		{
			name: "policy/fsck",
			pkg:  "policy/fsck",
			errs: []error{
				&fsck.InvalidOptionsError{Field: "Scope", Reason: "r"},
				fsck.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", fsck.ErrInvalidOptions},
			},
		},
		{
			name: "revision/blame",
			pkg:  "revision/blame",
			errs: []error{
				&blame.InvalidOptionsError{Option: "MoveScore", Value: "-1", Reason: "r"},
				&blame.PathUnavailableError{Path: "missing.txt", Observed: blame.ObservedAbsent},
				blame.ErrInvalidOptions,
				blame.ErrPathUnavailable,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", blame.ErrInvalidOptions},
				{"ErrPathUnavailable", blame.ErrPathUnavailable},
			},
		},
		{
			name: "revision/commitgraph",
			pkg:  "revision/commitgraph",
			errs: []error{
				&commitgraph.InvalidOptionsError{Option: "Split", Reason: "r"},
				&commitgraph.UnrepresentableGraphError{Limit: "commit_count", Reason: "r"},
				&commitgraph.GraphReplacedError{Path: "info/commit-graph", Reason: "r"},
				commitgraph.ErrInvalidOptions,
				commitgraph.ErrUnrepresentableGraph,
				commitgraph.ErrGraphReplaced,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", commitgraph.ErrInvalidOptions},
				{"ErrUnrepresentableGraph", commitgraph.ErrUnrepresentableGraph},
				{"ErrGraphReplaced", commitgraph.ErrGraphReplaced},
			},
		},
		{
			name: "revision/describe",
			pkg:  "revision/describe",
			errs: []error{
				&describe.InvalidOptionsError{Option: "Scope", Value: "v", Reason: "r"},
				&describe.CannotDescribeError{Reason: describe.ReasonNoNames},
				describe.ErrInvalidOptions,
				describe.ErrCannotDescribe,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", describe.ErrInvalidOptions},
				{"ErrCannotDescribe", describe.ErrCannotDescribe},
			},
		},
		{
			name: "credential",
			pkg:  "credential",
			errs: []error{
				&credential.RefusedError{Reason: "r"},
				&credential.NoCredentialError{Reason: "r"},
				&credential.CleartextRefusedError{Reason: "r"},
				&credential.ServerUnverifiedError{Reason: "r"},
				&credential.InvalidCredentialError{Reason: "r"},
				&credential.SourceFailedError{Reason: "r"},
				&credential.ProgramRefusedError{Helper: "h", Reason: "r"},
				credential.ErrCredentialRefused,
				credential.ErrNoCredential,
				credential.ErrCleartextRefused,
				credential.ErrServerUnverified,
				credential.ErrInvalidCredential,
				credential.ErrSourceFailed,
				credential.ErrProgramRefused,
			},
			kinds: []sentinel{
				{"ErrCredentialRefused", credential.ErrCredentialRefused},
				{"ErrNoCredential", credential.ErrNoCredential},
				{"ErrCleartextRefused", credential.ErrCleartextRefused},
				{"ErrServerUnverified", credential.ErrServerUnverified},
				{"ErrInvalidCredential", credential.ErrInvalidCredential},
				{"ErrSourceFailed", credential.ErrSourceFailed},
				{"ErrProgramRefused", credential.ErrProgramRefused},
			},
		},
		{
			name: "syntax/refspec",
			pkg:  "syntax/refspec",
			errs: []error{
				&refspec.InvalidRefspecError{Raw: "x", Mode: refspec.ModeFetch, Reason: "r"},
				&refspec.InvalidRemotePlanError{Mode: refspec.ModePush, Reason: "r"},
				refspec.ErrInvalidRefspec,
				refspec.ErrInvalidRemotePlan,
			},
			kinds: []sentinel{
				{"ErrInvalidRefspec", refspec.ErrInvalidRefspec},
				{"ErrInvalidRemotePlan", refspec.ErrInvalidRemotePlan},
			},
		},
		{
			name: "transport",
			pkg:  "transport",
			errs: []error{
				transportProtoErr,
				transportRemoteErr,
				&transport.CertificateMismatchError{Field: "commands", Reason: "r"},
				&transport.CarrierFailureError{Carrier: "http", Reason: "r"},
				transportServerUnvErr,
				transportProgRefusedErr,
				&transport.RequestDeniedError{Reason: "r"},
				&transport.OutsideViewError{Reason: "r"},
				&transport.MembershipUnavailableError{Reason: "r"},
				&transport.InvalidServingPolicyError{Field: "Format", Reason: "r"},
				&transport.ServingFunctionFailedError{Role: "PackProvider", Reason: "r"},
				&transport.PushRejectedError{Reason: "r"},
				&transport.NameRefusedError{Reason: "r"},
				&transport.VerdictRejectedError{Reason: "r"},
				&transport.PushHookRefusedError{Hook: "pre-receive", Reason: "r"},
				&transport.NonceBadError{Reason: "r"},
				&transport.StaticFallbackError{},
				&transport.CapabilityMissingError{Feature: "f", Reason: "r"},
				&transport.ExpectationMismatchError{Reason: "r"},
				&transport.InvalidClientRequestError{Op: "fetch", Reason: "r"},
				&transport.ShallowUpdateRefusedError{Reason: "r"},
				&transport.FetchIncompleteError{Reason: "r"},
				&transport.ShallowRemoteRefusedError{Reason: "r"},
				&transport.HelperFallbackError{Helper: "h", Destination: "d"},
				transport.ErrProtocol,
				transport.ErrRemote,
				transport.ErrCertificateMismatch,
				transport.ErrCarrierFailure,
				transport.ErrServerUnverified,
				transport.ErrProgramRefused,
				transport.ErrRequestDenied,
				transport.ErrOutsideView,
				transport.ErrMembershipUnavailable,
				transport.ErrInvalidServingPolicy,
				transport.ErrServingFunctionFailed,
				transport.ErrPushRejected,
				transport.ErrNameRefused,
				transport.ErrVerdictRejected,
				transport.ErrPushHookRefused,
				transport.ErrNonceBad,
				transport.ErrStaticFallbackSelected,
				transport.ErrCapabilityMissing,
				transport.ErrExpectationMismatch,
				transport.ErrInvalidClientRequest,
				transport.ErrShallowUpdateRefused,
				transport.ErrFetchIncomplete,
				transport.ErrShallowRemoteRefused,
				transport.ErrHelperFallbackSelected,
			},
			kinds: []sentinel{
				{"ErrProtocol", transport.ErrProtocol},
				{"ErrRemote", transport.ErrRemote},
				{"ErrCertificateMismatch", transport.ErrCertificateMismatch},
				{"ErrCarrierFailure", transport.ErrCarrierFailure},
				{"ErrServerUnverified", transport.ErrServerUnverified},
				{"ErrProgramRefused", transport.ErrProgramRefused},
				{"ErrRequestDenied", transport.ErrRequestDenied},
				{"ErrOutsideView", transport.ErrOutsideView},
				{"ErrMembershipUnavailable", transport.ErrMembershipUnavailable},
				{"ErrInvalidServingPolicy", transport.ErrInvalidServingPolicy},
				{"ErrServingFunctionFailed", transport.ErrServingFunctionFailed},
				{"ErrPushRejected", transport.ErrPushRejected},
				{"ErrNameRefused", transport.ErrNameRefused},
				{"ErrVerdictRejected", transport.ErrVerdictRejected},
				{"ErrPushHookRefused", transport.ErrPushHookRefused},
				{"ErrNonceBad", transport.ErrNonceBad},
				{"ErrStaticFallbackSelected", transport.ErrStaticFallbackSelected},
				{"ErrCapabilityMissing", transport.ErrCapabilityMissing},
				{"ErrExpectationMismatch", transport.ErrExpectationMismatch},
				{"ErrInvalidClientRequest", transport.ErrInvalidClientRequest},
				{"ErrShallowUpdateRefused", transport.ErrShallowUpdateRefused},
				{"ErrFetchIncomplete", transport.ErrFetchIncomplete},
				{"ErrShallowRemoteRefused", transport.ErrShallowRemoteRefused},
				{"ErrHelperFallbackSelected", transport.ErrHelperFallbackSelected},
			},
		},
		{
			name: "transport/archive",
			pkg:  "transport/archive",
			errs: []error{
				&tarchive.InvalidOptionsError{Option: "format", Reason: "r"},
				&tarchive.FilterFailedError{Filter: "gzip", Phase: "write"},
				&tarchive.InvalidRemoteArchiveRequestError{Option: "--exec", Reason: "r"},
				&tarchive.RemoteArchiveFailedError{ReplyKind: "NACK", RemoteReason: "r"},
				&tarchive.StorageFailureError{Op: "write"},
				&tarchive.UnsafePathError{Path: "../x", Rule: "dotdot"},
				&tarchive.NotRepresentableError{Property: "zip-path-length", Reason: "r"},
				&tarchive.PathConflictError{Reason: "r"},
				&tarchive.NothingMatchedError{Items: []string{"x"}},
				tarchive.ErrInvalidOptions,
				tarchive.ErrFilterFailed,
				tarchive.ErrInvalidRemoteArchiveRequest,
				tarchive.ErrRemoteArchiveFailed,
				tarchive.ErrStorageFailure,
				tarchive.ErrUnsafePath,
				tarchive.ErrNotRepresentable,
				tarchive.ErrPathConflict,
				tarchive.ErrNothingMatched,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", tarchive.ErrInvalidOptions},
				{"ErrFilterFailed", tarchive.ErrFilterFailed},
				{"ErrInvalidRemoteArchiveRequest", tarchive.ErrInvalidRemoteArchiveRequest},
				{"ErrRemoteArchiveFailed", tarchive.ErrRemoteArchiveFailed},
				{"ErrStorageFailure", tarchive.ErrStorageFailure},
				{"ErrUnsafePath", tarchive.ErrUnsafePath},
				{"ErrNotRepresentable", tarchive.ErrNotRepresentable},
				{"ErrPathConflict", tarchive.ErrPathConflict},
				{"ErrNothingMatched", tarchive.ErrNothingMatched},
			},
		},
		{
			name: "transport/fastimport",
			pkg:  "transport/fastimport",
			errs: []error{
				&tfastimport.InvalidImportStreamError{Command: "commit", Reason: "r"},
				&tfastimport.InvalidExportRequestError{Field: "SignedTags", Reason: "r"},
				tfastimportCheckedOutErr,
				tfastimport.ErrInvalidImportStream,
				tfastimport.ErrInvalidExportRequest,
				tfastimport.ErrCheckedOutBranch,
			},
			kinds: []sentinel{
				{"ErrInvalidImportStream", tfastimport.ErrInvalidImportStream},
				{"ErrInvalidExportRequest", tfastimport.ErrInvalidExportRequest},
				{"ErrCheckedOutBranch", tfastimport.ErrCheckedOutBranch},
			},
		},
		{
			name: "transport/remotehelper",
			pkg:  "transport/remotehelper",
			errs: []error{
				&tremotehelper.HelperFailureError{Helper: "h", Phase: "list", Reason: "r"},
				tremotehelper.ErrHelperFailure,
			},
			kinds: []sentinel{
				{"ErrHelperFailure", tremotehelper.ErrHelperFailure},
			},
		},
		{
			name: "config/remote",
			pkg:  "config/remote",
			errs: []error{
				cfgremoteInvalidCfgErr,
				cfgremote.ErrInvalidConfig,
			},
			kinds: []sentinel{
				{"ErrInvalidConfig", cfgremote.ErrInvalidConfig},
			},
		},
		{
			name: "config/lfs",
			pkg:  "config/lfs",
			errs: []error{
				cfglfsInvalidCfgErr,
				cfglfs.ErrInvalidConfig,
			},
			kinds: []sentinel{
				{"ErrInvalidConfig", cfglfs.ErrInvalidConfig},
			},
		},
		{
			name: "lfs",
			pkg:  "lfs",
			errs: []error{
				&lfs.InvalidPointerError{Field: "version", Reason: "r"},
				&lfs.InvalidOptionsError{Op: "put", Option: "Size", Reason: "r"},
				&lfs.PayloadMissingError{Op: "get", Path: "a.bin"},
				&lfs.PayloadUnavailableError{Op: "get", Reason: "r"},
				&lfs.PayloadCorruptError{Op: "get", Reason: "r"},
				&lfs.ExtensionUnavailableError{Path: "a.bin", Extension: "enc", Priority: 0},
				&lfs.ExtensionProgramFailedError{Path: "a.bin", Direction: "clean", Extension: "enc", Reason: "r"},
				&lfs.LimitExceededError{Op: "get", LimitName: "MaxPayloadBytes", Limit: 10},
				&lfs.LockHeldError{Op: "create", Path: "a.bin", Reason: "r"},
				&lfs.LockNotFoundError{Op: "unlock", LockID: lfs.NewLockID("1")},
				&lfs.EndpointUnavailableError{Op: "batch", Reason: "r"},
				&lfs.BatchRejectedError{Op: "batch", StatusCode: 403, Message: "m"},
				&lfs.AgentFailedError{Op: "upload", Agent: "s3", Message: "m"},
				&lfs.OutcomeUnknownError{Op: "put", Reason: "r"},
				&lfs.OutsideRootError{Op: "lock-path", Path: "../x", Reason: "r"},
				&lfs.ProgramRefusedError{Program: "p", Role: "r", Reason: "denied"},
				&lfs.RequestDeniedError{Path: "a.bin", Reason: "denied"},
				&lfs.ServingFunctionFailedError{Phase: "locks", Role: "auth", Reason: "failed"},
				lfs.ErrInvalidPointer,
				lfs.ErrInvalidOptions,
				lfs.ErrPayloadMissing,
				lfs.ErrPayloadUnavailable,
				lfs.ErrPayloadCorrupt,
				lfs.ErrExtensionUnavailable,
				lfs.ErrExtensionFailed,
				lfs.ErrLimitExceeded,
				lfs.ErrLockHeld,
				lfs.ErrLockNotFound,
				lfs.ErrEndpointUnavailable,
				lfs.ErrBatchRejected,
				lfs.ErrAgentFailed,
				lfs.ErrOutcomeUnknown,
				lfs.ErrOutsideRoot,
				lfs.ErrProgramRefused,
				lfs.ErrRequestDenied,
				lfs.ErrServingFunctionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidPointer", lfs.ErrInvalidPointer},
				{"ErrInvalidOptions", lfs.ErrInvalidOptions},
				{"ErrPayloadMissing", lfs.ErrPayloadMissing},
				{"ErrPayloadUnavailable", lfs.ErrPayloadUnavailable},
				{"ErrPayloadCorrupt", lfs.ErrPayloadCorrupt},
				{"ErrExtensionUnavailable", lfs.ErrExtensionUnavailable},
				{"ErrExtensionFailed", lfs.ErrExtensionFailed},
				{"ErrLimitExceeded", lfs.ErrLimitExceeded},
				{"ErrLockHeld", lfs.ErrLockHeld},
				{"ErrLockNotFound", lfs.ErrLockNotFound},
				{"ErrEndpointUnavailable", lfs.ErrEndpointUnavailable},
				{"ErrBatchRejected", lfs.ErrBatchRejected},
				{"ErrAgentFailed", lfs.ErrAgentFailed},
				{"ErrOutcomeUnknown", lfs.ErrOutcomeUnknown},
				{"ErrOutsideRoot", lfs.ErrOutsideRoot},
				{"ErrProgramRefused", lfs.ErrProgramRefused},
				{"ErrRequestDenied", lfs.ErrRequestDenied},
				{"ErrServingFunctionFailed", lfs.ErrServingFunctionFailed},
			},
		},
		{
			name: "lfs/agent",
			pkg:  "lfs/agent",
			errs: []error{
				&lfsagent.InvalidOptionsError{Op: "batch", Option: "Remote", Reason: "r"},
				&lfsagent.LimitExceededError{Op: "read", LimitName: "MaxLineBytes", Limit: 16},
				&lfsagent.FailedError{Op: "upload", Agent: "s3", Message: "m"},
				&lfsagent.OutcomeUnknownError{Agent: "s3", Reason: "r"},
				&lfsagent.ProgramRefusedError{Agent: "s3", Program: "p", Reason: "r"},
				lfsagent.ErrInvalidOptions,
				lfsagent.ErrLimitExceeded,
				lfsagent.ErrAgentFailed,
				lfsagent.ErrOutcomeUnknown,
				lfsagent.ErrProgramRefused,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", lfsagent.ErrInvalidOptions},
				{"ErrLimitExceeded", lfsagent.ErrLimitExceeded},
				{"ErrAgentFailed", lfsagent.ErrAgentFailed},
				{"ErrOutcomeUnknown", lfsagent.ErrOutcomeUnknown},
				{"ErrProgramRefused", lfsagent.ErrProgramRefused},
			},
		},
		{
			name: "internal/testoracle",
			pkg:  "internal/testoracle",
			errs: []error{
				&testoracle.RefusedError{Reason: "r"},
				testoracle.ErrRefused,
			},
			kinds: []sentinel{
				{"ErrRefused", testoracle.ErrRefused},
			},
		},
		{
			name: "porcelain/grep",
			pkg:  "porcelain/grep",
			errs: []error{
				&pgrep.InvalidOptionsError{Option: "Expr", Reason: "r"},
				pgrepInvalidPatErr,
				pgrepEngineFailedErr,
				&pgrep.SizeExceededError{Path: "p", Bound: 1, Observed: 2},
				pgrep.ErrInvalidOptions,
				pgrep.ErrInvalidPattern,
				pgrep.ErrEngineFailed,
				pgrep.ErrSizeExceeded,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pgrep.ErrInvalidOptions},
				{"ErrInvalidPattern", pgrep.ErrInvalidPattern},
				{"ErrEngineFailed", pgrep.ErrEngineFailed},
				{"ErrSizeExceeded", pgrep.ErrSizeExceeded},
			},
		},
		{
			name: "porcelain/bisect",
			pkg:  "porcelain/bisect",
			errs: []error{
				pbisectInvalidOptsErr,
				&pbisect.PreconditionError{Operation: "Next", Reason: "r"},
				pbisect.ErrInvalidOptions,
				pbisect.ErrPrecondition,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pbisect.ErrInvalidOptions},
				{"ErrPrecondition", pbisect.ErrPrecondition},
			},
		},
		{
			name: "porcelain/replace",
			pkg:  "porcelain/replace",
			errs: []error{
				&preplace.InvalidOptionsError{Operation: "Create", Option: "RefBase", Reason: "r"},
				&preplace.PreconditionError{Operation: "EditRaw", Reason: "r"},
				preplace.ErrInvalidOptions,
				preplace.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", preplace.ErrInvalidOptions},
				{"ErrPreconditionFailed", preplace.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/rerere",
			pkg:  "porcelain/rerere",
			errs: []error{
				&prerere.MalformedDataError{Operation: "Normalize", Reason: "r"},
				&prerere.ResolutionAbsentError{Operation: "Forget", Path: "a.txt"},
				&prerere.InvalidOptionsError{Operation: "Expire", Option: "Store", Reason: "r"},
				prerere.ErrMalformedData,
				prerere.ErrResolutionAbsent,
				prerere.ErrInvalidOptions,
			},
			kinds: []sentinel{
				{"ErrMalformedData", prerere.ErrMalformedData},
				{"ErrResolutionAbsent", prerere.ErrResolutionAbsent},
				{"ErrInvalidOptions", prerere.ErrInvalidOptions},
			},
		},
		{
			name: "porcelain/maintenance",
			pkg:  "porcelain/maintenance",
			errs: []error{
				&pmaintenance.InvalidOptionsError{Operation: "Run", Option: "Tasks", Reason: "r"},
				&pmaintenance.PreconditionFailedError{Operation: "Unregister", Check: "registered", Reason: "r"},
				&pmaintenance.HookRefusedError{Task: pmaintenance.TaskGC, Phase: pmaintenance.PhaseForeground, ExitCode: 1},
				pmaintenance.ErrInvalidOptions,
				pmaintenance.ErrPreconditionFailed,
				pmaintenance.ErrHookRefused,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pmaintenance.ErrInvalidOptions},
				{"ErrPreconditionFailed", pmaintenance.ErrPreconditionFailed},
				{"ErrHookRefused", pmaintenance.ErrHookRefused},
			},
		},
		{
			name: "porcelain/notes",
			pkg:  "porcelain/notes",
			errs: []error{
				&pnotes.InvalidOptionsError{Operation: "Add", Option: "Target", Reason: "r"},
				&pnotes.PreconditionError{Operation: "Add", Check: "force", Reason: "r"},
				&pnotes.PartialPublicationError{Ref: reference.MustNewName("refs/notes/commits")},
				pnotes.ErrInvalidOptions,
				pnotes.ErrPreconditionFailed,
				pnotes.ErrPartialPublication,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pnotes.ErrInvalidOptions},
				{"ErrPreconditionFailed", pnotes.ErrPreconditionFailed},
				{"ErrPartialPublication", pnotes.ErrPartialPublication},
			},
		},
		{
			name: "porcelain/patchmail",
			pkg:  "porcelain/patchmail",
			errs: []error{
				&ppatchmail.InvalidMailOptionsError{Operation: "FormatPatch", Option: "Objects", Reason: "r"},
				&ppatchmail.MalformedPatchMailError{Source: "mbox", Line: 1, Reason: "r"},
				&ppatchmail.EncodingFailureError{MessageOrdinal: 1, Charset: "x-bad", TargetEncoding: "UTF-8", Reason: "r"},
				ppatchmail.ErrInvalidMailOptions,
				ppatchmail.ErrMalformedPatchMail,
				ppatchmail.ErrEncodingFailure,
			},
			kinds: []sentinel{
				{"ErrInvalidMailOptions", ppatchmail.ErrInvalidMailOptions},
				{"ErrMalformedPatchMail", ppatchmail.ErrMalformedPatchMail},
				{"ErrEncodingFailure", ppatchmail.ErrEncodingFailure},
			},
		},
		{
			name: "porcelain/clone",
			pkg:  "porcelain/clone",
			errs: []error{
				&pclone.InvalidOptionsError{Operation: "Clone", Option: "Depth", Reason: "r"},
				&pclone.PreconditionFailedError{Operation: "Clone", Check: "reject-shallow", Reason: "r"},
				pclone.ErrInvalidOptions,
				pclone.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pclone.ErrInvalidOptions},
				{"ErrPreconditionFailed", pclone.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/remotesync",
			pkg:  "porcelain/remotesync",
			errs: []error{
				&premotesync.InvalidOptionsError{Operation: "Fetch", Option: "Jobs", Reason: "r"},
				&premotesync.PreconditionFailedError{Operation: "Pull", Check: "clean", Reason: "r"},
				premotesync.ErrInvalidOptions,
				premotesync.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", premotesync.ErrInvalidOptions},
				{"ErrPreconditionFailed", premotesync.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/log",
			pkg:  "porcelain/log",
			errs: []error{
				&plog.InvalidOptionsError{Operation: "Log", Option: "DiffMerges", Reason: "r"},
				&plog.PreconditionFailedError{Operation: "Log", Check: "unborn-head", Reason: "r"},
				plog.ErrInvalidOptions,
				plog.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", plog.ErrInvalidOptions},
				{"ErrPreconditionFailed", plog.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/diff",
			pkg:  "porcelain/diff",
			errs: []error{
				&pdiff.InvalidOptionsError{Operation: "Diff", Option: "Mode", Reason: "r"},
				&pdiff.PreconditionFailedError{Operation: "Diff", Check: "merge-base", Reason: "r"},
				pdiff.ErrInvalidOptions,
				pdiff.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pdiff.ErrInvalidOptions},
				{"ErrPreconditionFailed", pdiff.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/refs",
			pkg:  "porcelain/refs",
			errs: []error{
				&prefs.InvalidOptionsError{Operation: "CreateBranch", Option: "Name", Reason: "r"},
				&prefs.PreconditionFailedError{Operation: "DeleteBranch", Check: "merged", Reason: "r"},
				prefs.ErrInvalidOptions,
				prefs.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", prefs.ErrInvalidOptions},
				{"ErrPreconditionFailed", prefs.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/worktree",
			pkg:  "porcelain/worktree",
			errs: []error{
				&pworktree.InvalidOptionsError{Operation: "Switch", Option: "Mode", Reason: "r"},
				&pworktree.PreconditionFailedError{Operation: "Clean", Check: "force", Reason: "r"},
				pworktree.ErrInvalidOptions,
				pworktree.ErrPreconditionFailed,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pworktree.ErrInvalidOptions},
				{"ErrPreconditionFailed", pworktree.ErrPreconditionFailed},
			},
		},
		{
			name: "porcelain/stash",
			pkg:  "porcelain/stash",
			errs: []error{
				&pstash.InvalidOptionsError{Operation: "Push", Option: "UntrackedMode", Reason: "r"},
				pstashInvalidStashErr,
				pstashPrecondErr,
				pstashSelectionEmptyErr,
				pstash.ErrInvalidOptions,
				pstash.ErrInvalidStash,
				pstash.ErrPreconditionFailed,
				pstash.ErrSelectionEmpty,
			},
			kinds: []sentinel{
				{"ErrInvalidOptions", pstash.ErrInvalidOptions},
				{"ErrInvalidStash", pstash.ErrInvalidStash},
				{"ErrPreconditionFailed", pstash.ErrPreconditionFailed},
				{"ErrSelectionEmpty", pstash.ErrSelectionEmpty},
			},
		},
		{
			name: "context",
			errs: []error{context.Canceled, context.DeadlineExceeded},
			kinds: []sentinel{
				{"Canceled", context.Canceled},
				{"DeadlineExceeded", context.DeadlineExceeded},
			},
		},
	}

	intentionalAliases := map[string][2]error{
		"reference.ErrCycle": {reference.ErrCycle, reference.ErrUnresolvable},
	}

	extraOwnMatches := map[error][]error{
		promisorIncompleteFetchErr: {promisor.ErrIncompleteFetch, promisor.ErrPromised},
		repackEvictOptsErr:         {repack.ErrInvalidEvictPromisorOptions, repack.ErrInvalidRewriteSelection},
	}
	allowedCrossByErr := map[error][]error{
		deltaInvalidErr:          {object.ErrCorrupt},
		packInvalidErr:           {object.ErrCorrupt},
		packUnresolvedErr:        {object.ErrNotFound},
		contentInvalidPatErr:     {lines.ErrInvalidLineOptions},
		patchStorageErr:          {object.ErrStorageFailure},
		worktreeEmptyContErr:     {merge.ErrEmptyContinuationRefused},
		transportProtoErr:        {pktline.ErrProtocol},
		transportRemoteErr:       {pktline.ErrRemote},
		transportServerUnvErr:    {credential.ErrServerUnverified},
		transportProgRefusedErr:  {credential.ErrProgramRefused},
		tfastimportCheckedOutErr: {repository.ErrCheckedOutBranch},
		tsshHostKeyErr:           {credential.ErrServerUnverified, transport.ErrServerUnverified},
		cfgremoteInvalidCfgErr:   {config.ErrInvalidConfig},
		cfglfsInvalidCfgErr:      {config.ErrInvalidConfig},
		cfgmergeInvalidCfgErr:    {config.ErrInvalidConfig},
		pgrepInvalidPatErr:       {regex.ErrInvalidPattern},
		pgrepEngineFailedErr:     {regex.ErrEngineFailed},
		pbisectInvalidOptsErr:    {bisect.ErrInvalidOptions},
		pstashInvalidStashErr:    {worktree.ErrInvalidStash},
		pstashPrecondErr:         {worktree.ErrStashPreconditionFailed},
		pstashSelectionEmptyErr:  {worktree.ErrStashSelectionEmpty},
	}
	exercisedExtraOwn := make(map[error]bool, len(extraOwnMatches))
	exercisedCross := make(map[error]int, len(allowedCrossByErr))

	registeredSentinels := make(map[string]struct{}, 192)
	registeredIsTypes := make(map[string]struct{}, 192)
	for id, pair := range intentionalAliases {
		if pair[0] != pair[1] {
			t.Errorf("intentional alias %s = %v (%T), want exact equality with %v (%T)", id, pair[0], pair[0], pair[1], pair[1])
		}
		registeredSentinels[id] = struct{}{}
	}

	for _, fam := range families {
		if fam.pkg != "" {
			for _, k := range fam.kinds {
				id := fam.pkg + "." + k.name
				if _, dup := registeredSentinels[id]; dup {
					t.Errorf("duplicate sentinel registration %q", id)
				}
				registeredSentinels[id] = struct{}{}
			}
		}
		for a, kA := range fam.kinds {
			for b, kB := range fam.kinds {
				if a != b && errors.Is(kA.err, kB.err) {
					t.Errorf("%s intra-package sentinel %s falsely matched %s", fam.name, kA.name, kB.name)
				}
			}
		}
		for _, e := range fam.errs {
			if rt := reflect.TypeOf(e); rt != nil {
				if rt.Kind() == reflect.Pointer {
					typedNil := reflect.Zero(rt).Interface().(error)
					for _, k := range fam.kinds {
						if errors.Is(typedNil, k.err) {
							t.Errorf("%s typed-nil %s falsely matched %s", fam.name, rt, k.name)
						}
					}
					rt = rt.Elem()
				}
				if strings.HasPrefix(rt.PkgPath(), mod+"/") && rt.Name() != "" {
					registeredIsTypes[strings.TrimPrefix(rt.PkgPath(), mod+"/")+"."+rt.Name()] = struct{}{}
				}
			}

			var matchedOwn []string
			for _, k := range fam.kinds {
				if errors.Is(e, k.err) {
					matchedOwn = append(matchedOwn, k.name)
				}
			}
			var wantOwn []error
			if e != nil && reflect.ValueOf(e).Comparable() {
				wantOwn = extraOwnMatches[e]
			}
			if len(wantOwn) > 0 {
				exercisedExtraOwn[e] = true
				for _, target := range wantOwn {
					if !errors.Is(e, target) {
						t.Errorf("%s error %T (%v) did not match expected subtype sentinel %T (%v)", fam.name, e, e, target, target)
					}
				}
				if len(matchedOwn) != len(wantOwn) {
					t.Errorf("%s error %T (%v) matched %d own-family sentinels %v, want %d", fam.name, e, e, len(matchedOwn), matchedOwn, len(wantOwn))
				}
			} else if len(matchedOwn) != 1 {
				t.Errorf("%s error %T (%v) matched %d own-family sentinels %v, want exactly 1", fam.name, e, e, len(matchedOwn), matchedOwn)
			}
		}
	}

	for i, famA := range families {
		for j, famB := range families {
			if i == j {
				continue
			}
			for _, e := range famA.errs {
				var allowedTargets []error
				if e != nil && reflect.ValueOf(e).Comparable() {
					allowedTargets = allowedCrossByErr[e]
				}
				for _, k := range famB.kinds {
					if errors.Is(e, k.err) {
						if slices.Contains(allowedTargets, k.err) {
							exercisedCross[e]++
						} else {
							t.Errorf("%s error %T (%v) falsely matched %s sentinel %s (%T: %v)", famA.name, e, e, famB.name, k.name, k.err, k.err)
						}
					}
				}
			}
		}
	}
	for e := range extraOwnMatches {
		if !exercisedExtraOwn[e] {
			t.Errorf("stale extraOwnMatches entry for %T (%v)", e, e)
		}
	}
	for e, targets := range allowedCrossByErr {
		if exercisedCross[e] != len(targets) {
			t.Errorf("allowedCrossByErr entry for %T (%v) matched %d cross-family sentinels, want %d", e, e, exercisedCross[e], len(targets))
		}
	}

	fset := token.NewFileSet()
	astSentinels := make(map[string]struct{}, len(registeredSentinels))
	astIsTypes := make(map[string]struct{}, len(registeredIsTypes))
	structsWithEmbedded := make(map[string]string)
	errorMethodTypes := make(map[string]struct{})
	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) || name == "vendor" || name == "testdata" || name == "docs" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		relFile, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		pkgRel := filepath.ToSlash(filepath.Dir(relFile))
		fileAST, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			t.Errorf("parse %s: %v", relFile, pErr)
			return nil
		}
		for _, decl := range fileAST.Decls {
			switch gd := decl.(type) {
			case *ast.GenDecl:
				switch gd.Tok {
				case token.VAR, token.CONST:
					for _, spec := range gd.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for _, ident := range vs.Names {
							if ident.IsExported() && strings.HasPrefix(ident.Name, "Err") {
								astSentinels[pkgRel+"."+ident.Name] = struct{}{}
							}
						}
					}
				case token.TYPE:
					for _, spec := range gd.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok || ts.Name == nil {
							continue
						}
						if ts.Assign.IsValid() && ts.Name.IsExported() {
							id := pkgRel + "." + ts.Name.Name
							if id != "reference.Formatter" && id != "reference.StoreID" && id != "host.Clock" {
								t.Errorf("%s:%d: exported compatibility/re-export type alias %s is disallowed (use canonical type directly)",
									filepath.ToSlash(relFile), fset.Position(ts.Pos()).Line, id)
							}
						}
						st, ok := ts.Type.(*ast.StructType)
						if !ok || st.Fields == nil {
							continue
						}
						for _, field := range st.Fields.List {
							if len(field.Names) == 0 {
								structsWithEmbedded[pkgRel+"."+ts.Name.Name] = fmt.Sprintf("%s:%d",
									filepath.ToSlash(relFile), fset.Position(field.Pos()).Line)
								break
							}
						}
					}
				}
			case *ast.FuncDecl:
				if gd.Recv == nil || len(gd.Recv.List) != 1 || gd.Name == nil {
					continue
				}
				recvField := gd.Recv.List[0]
				recvIdent, isPtrRecv := unwrapReceiverType(recvField.Type)
				recvLabel := any(recvField.Type)
				if recvIdent != nil {
					recvLabel = recvIdent.Name
				}
				switch gd.Name.Name {
				case "Error":
					if isErrorStringSignature(gd.Type) && recvIdent != nil {
						errorMethodTypes[pkgRel+"."+recvIdent.Name] = struct{}{}
					}
				case "GoString":
					isLFSPkg := pkgRel == "lfs" || strings.HasPrefix(pkgRel, "lfs/") || strings.HasPrefix(pkgRel, "stores/lfs/") || pkgRel == "config/lfs" || pkgRel == "porcelain/lfs"
					if isLFSPkg && isErrorStringSignature(gd.Type) && isPtrRecv && !hasPointerNilStringReturnGuard(gd, recvField) {
						t.Errorf("%s:%d: pointer-receiver GoString() string method on *%v must begin with `if <recv> == nil { return ... }`",
							filepath.ToSlash(relFile), fset.Position(gd.Pos()).Line, recvLabel)
					}
				case "Is":
					if !isErrorIsSignature(gd.Type) {
						continue
					}
					if recvIdent != nil {
						errorMethodTypes[pkgRel+"."+recvIdent.Name] = struct{}{}
					}
					if isPtrRecv && !hasPointerNilReturnGuard(gd, recvField, "false") {
						t.Errorf("%s:%d: pointer-receiver Is(error) bool method on *%v must begin with `if <recv> == nil { return false }`",
							filepath.ToSlash(relFile), fset.Position(gd.Pos()).Line, recvLabel)
					}
					if recvIdent != nil && recvIdent.IsExported() {
						astIsTypes[pkgRel+"."+recvIdent.Name] = struct{}{}
					}
				case "As":
					if isErrorAsSignature(gd.Type) {
						if recvIdent != nil {
							errorMethodTypes[pkgRel+"."+recvIdent.Name] = struct{}{}
						}
						if isPtrRecv && !hasPointerNilReturnGuard(gd, recvField, "false") {
							t.Errorf("%s:%d: pointer-receiver As(any) bool method on *%v must begin with `if <recv> == nil { return false }`",
								filepath.ToSlash(relFile), fset.Position(gd.Pos()).Line, recvLabel)
						}
					}
				case "Unwrap":
					if isErrorUnwrapSignature(gd.Type) {
						if recvIdent != nil {
							errorMethodTypes[pkgRel+"."+recvIdent.Name] = struct{}{}
						}
						if isPtrRecv && !hasPointerNilReturnGuard(gd, recvField, "nil") {
							t.Errorf("%s:%d: pointer-receiver Unwrap method on *%v must begin with `if <recv> == nil { return nil }`",
								filepath.ToSlash(relFile), fset.Position(gd.Pos()).Line, recvLabel)
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk production files for Err* sentinels: %v", err)
	}
	for id := range errorMethodTypes {
		if loc, ok := structsWithEmbedded[id]; ok {
			t.Errorf("%s: error struct %s must not use anonymous embedded fields (autogenerated promoted wrappers bypass nil-receiver checks)", loc, id)
		}
	}
	for id := range astSentinels {
		if _, ok := registeredSentinels[id]; !ok {
			t.Errorf("exported sentinel %s is missing from TestCrossPackageErrorSentinelDistinctness", id)
		}
	}
	for id := range registeredSentinels {
		if _, ok := astSentinels[id]; !ok {
			t.Errorf("TestCrossPackageErrorSentinelDistinctness registers stale sentinel %s not found in production AST", id)
		}
	}
	for id := range astIsTypes {
		if _, ok := registeredIsTypes[id]; !ok {
			t.Errorf("exported error type %s declaring Is(error) bool is missing from TestCrossPackageErrorSentinelDistinctness", id)
		}
	}
}

func unwrapReceiverType(expr ast.Expr) (ident *ast.Ident, isPtr bool) {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	if star, ok := expr.(*ast.StarExpr); ok {
		isPtr = true
		expr = star.X
	}
	for {
		switch inner := expr.(type) {
		case *ast.ParenExpr:
			expr = inner.X
		case *ast.IndexExpr:
			expr = inner.X
		case *ast.IndexListExpr:
			expr = inner.X
		default:
			id, _ := expr.(*ast.Ident)
			return id, isPtr
		}
	}
}

func isErrorStringSignature(ft *ast.FuncType) bool {
	if ft == nil || (ft.Params != nil && len(ft.Params.List) != 0) {
		return false
	}
	if ft.Results == nil || len(ft.Results.List) != 1 || len(ft.Results.List[0].Names) > 1 {
		return false
	}
	rIdent, ok := ft.Results.List[0].Type.(*ast.Ident)
	return ok && rIdent.Name == "string"
}

func isErrorIsSignature(ft *ast.FuncType) bool {
	if ft == nil || ft.Params == nil || len(ft.Params.List) != 1 || len(ft.Params.List[0].Names) > 1 {
		return false
	}
	pIdent, ok := ft.Params.List[0].Type.(*ast.Ident)
	if !ok || pIdent.Name != "error" {
		return false
	}
	if ft.Results == nil || len(ft.Results.List) != 1 || len(ft.Results.List[0].Names) > 1 {
		return false
	}
	rIdent, ok := ft.Results.List[0].Type.(*ast.Ident)
	return ok && rIdent.Name == "bool"
}

func isErrorAsSignature(ft *ast.FuncType) bool {
	if ft == nil || ft.Params == nil || len(ft.Params.List) != 1 || len(ft.Params.List[0].Names) > 1 {
		return false
	}
	switch pt := ft.Params.List[0].Type.(type) {
	case *ast.Ident:
		if pt.Name != "any" {
			return false
		}
	case *ast.InterfaceType:
		if pt.Methods != nil && len(pt.Methods.List) != 0 {
			return false
		}
	default:
		return false
	}
	if ft.Results == nil || len(ft.Results.List) != 1 || len(ft.Results.List[0].Names) > 1 {
		return false
	}
	rIdent, ok := ft.Results.List[0].Type.(*ast.Ident)
	return ok && rIdent.Name == "bool"
}

func isErrorUnwrapSignature(ft *ast.FuncType) bool {
	if ft == nil || (ft.Params != nil && len(ft.Params.List) != 0) {
		return false
	}
	if ft.Results == nil || len(ft.Results.List) != 1 || len(ft.Results.List[0].Names) > 1 {
		return false
	}
	switch rt := ft.Results.List[0].Type.(type) {
	case *ast.Ident:
		return rt.Name == "error"
	case *ast.ArrayType:
		if rt.Len != nil {
			return false
		}
		elt, ok := rt.Elt.(*ast.Ident)
		return ok && elt.Name == "error"
	default:
		return false
	}
}

func hasPointerNilReturnGuard(fd *ast.FuncDecl, recvField *ast.Field, wantReturnIdent string) bool {
	if fd == nil || fd.Body == nil || len(fd.Body.List) == 0 || recvField == nil || len(recvField.Names) != 1 {
		return false
	}
	recvName := recvField.Names[0].Name
	if recvName == "" || recvName == "_" {
		return false
	}
	ifs, ok := fd.Body.List[0].(*ast.IfStmt)
	if !ok || ifs.Init != nil || ifs.Else != nil || len(ifs.Body.List) != 1 {
		return false
	}
	bin, ok := ifs.Cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return false
	}
	xIdent, okX := bin.X.(*ast.Ident)
	yIdent, okY := bin.Y.(*ast.Ident)
	if !okX || !okY {
		return false
	}
	if !((xIdent.Name == recvName && yIdent.Name == "nil") || (xIdent.Name == "nil" && yIdent.Name == recvName)) {
		return false
	}
	ret, ok := ifs.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	resIdent, ok := ret.Results[0].(*ast.Ident)
	return ok && resIdent.Name == wantReturnIdent
}

func hasPointerNilStringReturnGuard(fd *ast.FuncDecl, recvField *ast.Field) bool {
	if fd == nil || fd.Body == nil || len(fd.Body.List) == 0 || recvField == nil || len(recvField.Names) != 1 {
		return false
	}
	recvName := recvField.Names[0].Name
	if recvName == "" || recvName == "_" {
		return false
	}
	ifs, ok := fd.Body.List[0].(*ast.IfStmt)
	if !ok || ifs.Init != nil || ifs.Else != nil || len(ifs.Body.List) != 1 {
		return false
	}
	bin, ok := ifs.Cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return false
	}
	xIdent, okX := bin.X.(*ast.Ident)
	yIdent, okY := bin.Y.(*ast.Ident)
	if !okX || !okY {
		return false
	}
	if !((xIdent.Name == recvName && yIdent.Name == "nil") || (xIdent.Name == "nil" && yIdent.Name == recvName)) {
		return false
	}
	ret, ok := ifs.Body.List[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1
}

func TestPointerIsNilGuardHelper(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		src      string
		kind     string
		wantPtr  bool
		wantType string
		want     bool
	}{
		{
			name:     "canonical Is nil guard",
			src:      "package p\ntype E struct{}\nfunc (e *E) Is(target error) bool { if e == nil { return false }; return target != nil }\n",
			kind:     "Is",
			wantPtr:  true,
			wantType: "E",
			want:     true,
		},
		{
			name:     "reversed Is nil equality",
			src:      "package p\ntype E struct{}\nfunc (err *E) Is(target error) bool { if nil == err { return false }; return false }\n",
			kind:     "Is",
			wantPtr:  true,
			wantType: "E",
			want:     true,
		},
		{
			name:     "parenthesized generic receiver Is",
			src:      "package p\ntype E[T any] struct{}\nfunc (e (*E[T])) Is(target error) bool { if e == nil { return false }; return false }\n",
			kind:     "Is",
			wantPtr:  true,
			wantType: "E",
			want:     true,
		},
		{
			name:     "missing Is nil guard",
			src:      "package p\ntype E struct{}\nfunc (e *E) Is(target error) bool { return target != nil }\n",
			kind:     "Is",
			wantPtr:  true,
			wantType: "E",
			want:     false,
		},
		{
			name:     "unnamed Is receiver",
			src:      "package p\ntype E struct{}\nfunc (*E) Is(target error) bool { return target != nil }\n",
			kind:     "Is",
			wantPtr:  true,
			wantType: "E",
			want:     false,
		},
		{
			name:     "wrong boolean returned in Is",
			src:      "package p\ntype E struct{}\nfunc (e *E) Is(target error) bool { if e == nil { return true }; return false }\n",
			kind:     "Is",
			wantPtr:  true,
			wantType: "E",
			want:     false,
		},
		{
			name:     "canonical As any nil guard",
			src:      "package p\ntype E struct{}\nfunc (e *E) As(target any) bool { if e == nil { return false }; return target != nil }\n",
			kind:     "As",
			wantPtr:  true,
			wantType: "E",
			want:     true,
		},
		{
			name:     "missing As interface{} nil guard",
			src:      "package p\ntype E struct{}\nfunc (e *(E)) As(target interface{}) bool { return target != nil }\n",
			kind:     "As",
			wantPtr:  true,
			wantType: "E",
			want:     false,
		},
		{
			name:     "canonical Unwrap error nil guard",
			src:      "package p\ntype E struct{ err error }\nfunc (e *E) Unwrap() error { if e == nil { return nil }; return e.err }\n",
			kind:     "Unwrap",
			wantPtr:  true,
			wantType: "E",
			want:     true,
		},
		{
			name:     "canonical Unwrap slice nil guard",
			src:      "package p\ntype E struct{ errs []error }\nfunc (e *E) Unwrap() []error { if e == nil { return nil }; return e.errs }\n",
			kind:     "Unwrap",
			wantPtr:  true,
			wantType: "E",
			want:     true,
		},
		{
			name:     "missing Unwrap nil guard",
			src:      "package p\ntype E struct{ err error }\nfunc (e *E) Unwrap() error { return e.err }\n",
			kind:     "Unwrap",
			wantPtr:  true,
			wantType: "E",
			want:     false,
		},
	}

	fset := token.NewFileSet()
	for _, tc := range cases {
		af, err := parser.ParseFile(fset, tc.name+".go", tc.src, 0)
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.name, err)
		}
		var fd *ast.FuncDecl
		for _, d := range af.Decls {
			if f, ok := d.(*ast.FuncDecl); ok {
				fd = f
			}
		}
		if fd == nil {
			t.Fatalf("%s: expected FuncDecl", tc.name)
		}
		recvIdent, isPtr := unwrapReceiverType(fd.Recv.List[0].Type)
		if isPtr != tc.wantPtr || recvIdent == nil || recvIdent.Name != tc.wantType {
			t.Fatalf("%s: unwrapReceiverType = (%v, %v), want (%q, %v)", tc.name, recvIdent, isPtr, tc.wantType, tc.wantPtr)
		}
		wantIdent := "false"
		switch tc.kind {
		case "Is":
			if !isErrorIsSignature(fd.Type) {
				t.Fatalf("%s: expected Is(error) bool signature", tc.name)
			}
		case "As":
			if !isErrorAsSignature(fd.Type) {
				t.Fatalf("%s: expected As(any) bool signature", tc.name)
			}
		case "Unwrap":
			if !isErrorUnwrapSignature(fd.Type) {
				t.Fatalf("%s: expected Unwrap() error/[]error signature", tc.name)
			}
			wantIdent = "nil"
		}
		if got := hasPointerNilReturnGuard(fd, fd.Recv.List[0], wantIdent); got != tc.want {
			t.Errorf("%s: hasPointerNilReturnGuard = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestFileAndTestOrganizationConventions mechanically enforces the repository
// file & test organization conventions (AGENTS.md):
//  1. Zero generic types.go, types_test.go, or rapid_test.go files anywhere in the repo.
//  2. Every production <unit>.go file in every toolbox package has a 1:1 paired
//     <unit>_test.go file (or portable <stem>_test.go for <stem>_{unix,other,windows}.go
//     platform splits).
//  3. Every *_test.go file in every toolbox package is either a 1:1 paired
//     <unit>_test.go, <unit>_bench_test.go, oracle_test.go, example_test.go,
//     helpers*_test.go, or an explicit cross-unit <concern>_test.go
//     (statemachine_test.go, concurrency_test.go, substitution_test.go,
//     lifecycle_test.go).
//  4. helpers*_test.go files declare zero Test*, Benchmark*, Fuzz*, or Example*
//     functions; non-helper *_test.go files declare at least one executable
//     Test*/Benchmark*/Fuzz*/Example* function matching their role.
//  5. Exactly one production .go file per package carries a package doc comment,
//     and *_test.go files carry zero package doc comments.
func TestFileAndTestOrganizationConventions(t *testing.T) {
	t.Parallel()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	type pkgFiles struct {
		prod  []string
		tests []string
	}
	pkgs := make(map[string]*pkgFiles)
	fset := token.NewFileSet()

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) || name == "vendor" || name == "testdata" || name == "docs" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		relFile, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relFile)
		rawBytes, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		formattedBytes, fErr := format.Source(rawBytes)
		if fErr != nil {
			t.Errorf("gofmt %s: %v", relSlash, fErr)
		} else if !bytes.Equal(rawBytes, formattedBytes) {
			t.Errorf("%s is not gofmt-formatted", relSlash)
		}
		switch name {
		case "types.go", "types_test.go", "rapid_test.go":
			t.Errorf("forbidden generic file %s (violates File & Test Organization conventions)", relSlash)
		}

		pkgRel := filepath.ToSlash(filepath.Dir(relFile))
		if pkgRel == "internal/arch" {
			return nil
		}
		pf := pkgs[pkgRel]
		if pf == nil {
			pf = &pkgFiles{}
			pkgs[pkgRel] = pf
		}
		if strings.HasSuffix(name, "_test.go") {
			pf.tests = append(pf.tests, name)
		} else {
			pf.prod = append(pf.prod, name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	approvedCrossUnitConcerns := map[string]bool{
		"statemachine_test.go": true,
		"concurrency_test.go":  true,
		"substitution_test.go": true,
		"lifecycle_test.go":    true,
	}

	stripOSSuffix := func(stem string) (string, bool) {
		for _, sfx := range []string{"_unix", "_nonunix", "_other", "_windows", "_linux", "_darwin"} {
			if strings.HasSuffix(stem, sfx) {
				return strings.TrimSuffix(stem, sfx), true
			}
		}
		return stem, false
	}

	for pkgRel, pf := range pkgs {
		prodUnits := make(map[string]bool, len(pf.prod))
		osStems := make(map[string]bool)
		var pkgDocFiles []string

		for _, prodName := range pf.prod {
			unit := strings.TrimSuffix(prodName, ".go")
			prodUnits[unit] = true
			if baseStem, isOS := stripOSSuffix(unit); isOS {
				osStems[baseStem] = true
			}

			fullPath := filepath.Join(repoRoot, filepath.FromSlash(pkgRel), prodName)
			fileAST, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments|parser.PackageClauseOnly)
			if err != nil {
				t.Errorf("parse %s/%s: %v", pkgRel, prodName, err)
				continue
			}
			if fileAST.Doc != nil && strings.TrimSpace(fileAST.Doc.Text()) != "" {
				pkgDocFiles = append(pkgDocFiles, prodName)
			}
		}
		if len(pkgDocFiles) != 1 {
			t.Errorf("package %s has %d package doc comments (%v), want exactly 1", pkgRel, len(pkgDocFiles), pkgDocFiles)
		}

		testSet := make(map[string]bool, len(pf.tests))
		for _, testName := range pf.tests {
			testSet[testName] = true
		}

		// 1:1 production unit -> unit test check.
		for _, prodName := range pf.prod {
			unit := strings.TrimSuffix(prodName, ".go")
			if testSet[unit+"_test.go"] {
				continue
			}
			if baseStem, isOS := stripOSSuffix(unit); isOS {
				if testSet[baseStem+"_test.go"] {
					continue
				}
			}
			t.Errorf("production file %s/%s has no 1:1 paired %s_test.go", pkgRel, prodName, unit)
		}

		// Classify every *_test.go file and inspect its top-level function declarations.
		for _, testName := range pf.tests {
			relPath := pkgRel + "/" + testName
			fullPath := filepath.Join(repoRoot, filepath.FromSlash(pkgRel), testName)
			fileAST, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments)
			if err != nil {
				t.Errorf("parse %s: %v", relPath, err)
				continue
			}
			if fileAST.Doc != nil && strings.TrimSpace(fileAST.Doc.Text()) != "" {
				t.Errorf("%s carries a package doc comment (package doc comments belong in one production .go file)", relPath)
			}

			var numTest, numBench, numFuzz, numExample int
			for _, decl := range fileAST.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name == nil {
					continue
				}
				name := fn.Name.Name
				switch {
				case strings.HasPrefix(name, "Test"):
					numTest++
				case strings.HasPrefix(name, "Benchmark"):
					numBench++
				case strings.HasPrefix(name, "Fuzz"):
					numFuzz++
				case strings.HasPrefix(name, "Example"):
					numExample++
				}
			}

			if strings.HasSuffix(testName, "_bench_test.go") {
				unit := strings.TrimSuffix(testName, "_bench_test.go")
				if !prodUnits[unit] && !osStems[unit] {
					t.Errorf("benchmark file %s has no matching %s/%s.go production unit", relPath, pkgRel, unit)
				}
				if numBench == 0 || numTest+numFuzz+numExample > 0 {
					t.Errorf("%s must contain Benchmark* functions only, found Benchmark=%d Test=%d Fuzz=%d Example=%d",
						relPath, numBench, numTest, numFuzz, numExample)
				}
				continue
			}

			unit := strings.TrimSuffix(testName, "_test.go")
			baseStem, isOS := stripOSSuffix(unit)

			isHelper := testName == "helpers_test.go" || (isOS && baseStem == "helpers")
			if isHelper {
				if numTest+numBench+numFuzz+numExample > 0 {
					t.Errorf("%s must contain only shared helpers/fixtures, found Test=%d Benchmark=%d Fuzz=%d Example=%d",
						relPath, numTest, numBench, numFuzz, numExample)
				}
				continue
			}

			if testName == "example_test.go" {
				if numExample == 0 || numTest+numBench+numFuzz > 0 {
					t.Errorf("%s must contain Example* functions only, found Example=%d Test=%d Benchmark=%d Fuzz=%d",
						relPath, numExample, numTest, numBench, numFuzz)
				}
				continue
			}

			if testName == "oracle_test.go" || approvedCrossUnitConcerns[testName] {
				if numTest == 0 || numBench+numExample > 0 {
					t.Errorf("%s must contain Test* functions and zero Benchmark*/Example* functions, found Test=%d Benchmark=%d Example=%d",
						relPath, numTest, numBench, numExample)
				}
				continue
			}

			if !prodUnits[unit] && !(isOS && osStems[baseStem]) {
				t.Errorf("test file %s has no matching %s/%s.go production unit and is not an approved cross-unit concern test file",
					relPath, pkgRel, unit)
			}
			if numTest+numFuzz == 0 || numBench+numExample > 0 {
				t.Errorf("unit test file %s must contain Test*/Fuzz* functions and zero Benchmark*/Example* functions, found Test=%d Fuzz=%d Benchmark=%d Example=%d",
					relPath, numTest, numFuzz, numBench, numExample)
			}
		}
	}
}

// TestTier0CrossOSExportedSurfaceParity proves that lib/fsio, lib/lockfile, and
// lib/filetree expose the exact same exported symbol and signature surface
// across unix, windows, and other (js/wasm, wasip1) build targets.
func TestTier0CrossOSExportedSurfaceParity(t *testing.T) {
	t.Parallel()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	targets := []struct {
		name string
		tags map[string]bool
	}{
		{name: "unix", tags: map[string]bool{"unix": true, "linux": true, "amd64": true}},
		{name: "windows", tags: map[string]bool{"windows": true, "amd64": true}},
		{name: "other", tags: map[string]bool{"js": true, "wasm": true}},
	}

	unnamedFieldList := func(fl *ast.FieldList) *ast.FieldList {
		if fl == nil {
			return nil
		}
		var list []*ast.Field
		for _, f := range fl.List {
			n := max(1, len(f.Names))
			for range n {
				list = append(list, &ast.Field{Type: f.Type})
			}
		}
		return &ast.FieldList{List: list}
	}

	formatFuncSig := func(fset *token.FileSet, ft *ast.FuncType) string {
		anon := &ast.FuncType{
			TypeParams: ft.TypeParams,
			Params:     unnamedFieldList(ft.Params),
			Results:    unnamedFieldList(ft.Results),
		}
		var buf bytes.Buffer
		if err := format.Node(&buf, fset, anon); err != nil {
			t.Fatalf("format FuncType: %v", err)
		}
		return buf.String()
	}

	fileMatchesTarget := func(fileName, rawText string, tags map[string]bool) bool {
		stem := strings.TrimSuffix(fileName, ".go")
		for _, osTag := range []string{"unix", "windows", "linux", "darwin", "freebsd"} {
			if strings.HasSuffix(stem, "_"+osTag) && !tags[osTag] {
				return false
			}
		}
		for line := range strings.SplitSeq(rawText, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "package ") {
				break
			}
			if constraint.IsGoBuild(trimmed) {
				expr, cErr := constraint.Parse(trimmed)
				if cErr != nil {
					t.Fatalf("parse //go:build in %s: %v", fileName, cErr)
				}
				return expr.Eval(func(tag string) bool { return tags[tag] })
			}
		}
		return true
	}

	for _, pkgRel := range []string{"lib/fsio", "lib/lockfile", "lib/filetree"} {
		dir := filepath.Join(repoRoot, filepath.FromSlash(pkgRel))
		entries, rErr := os.ReadDir(dir)
		if rErr != nil {
			t.Fatalf("ReadDir(%s): %v", pkgRel, rErr)
		}
		fset := token.NewFileSet()
		byTarget := make(map[string]map[string]string, len(targets))
		for _, tgt := range targets {
			byTarget[tgt.name] = make(map[string]string)
		}

		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			fullPath := filepath.Join(dir, name)
			rawBytes, rErr := os.ReadFile(fullPath)
			if rErr != nil {
				t.Fatalf("ReadFile(%s/%s): %v", pkgRel, name, rErr)
			}
			rawText := string(rawBytes)
			fileAST, pErr := parser.ParseFile(fset, fullPath, rawBytes, 0)
			if pErr != nil {
				t.Fatalf("ParseFile(%s/%s): %v", pkgRel, name, pErr)
			}

			for _, tgt := range targets {
				if !fileMatchesTarget(name, rawText, tgt.tags) {
					continue
				}
				surface := byTarget[tgt.name]
				for _, decl := range fileAST.Decls {
					switch gd := decl.(type) {
					case *ast.FuncDecl:
						if gd.Name == nil || !gd.Name.IsExported() {
							continue
						}
						sig := formatFuncSig(fset, gd.Type)
						key := "func " + gd.Name.Name
						if gd.Recv != nil && len(gd.Recv.List) == 1 {
							recvIdent, isPtr := unwrapReceiverType(gd.Recv.List[0].Type)
							if recvIdent == nil || !recvIdent.IsExported() {
								continue
							}
							if isPtr {
								key = fmt.Sprintf("method (*%s).%s", recvIdent.Name, gd.Name.Name)
							} else {
								key = fmt.Sprintf("method %s.%s", recvIdent.Name, gd.Name.Name)
							}
						}
						if prev, dup := surface[key]; dup {
							t.Errorf("%s [%s]: duplicate exported %s (%s vs %s)", pkgRel, tgt.name, key, prev, sig)
						}
						surface[key] = sig
					case *ast.GenDecl:
						for _, spec := range gd.Specs {
							switch sp := spec.(type) {
							case *ast.TypeSpec:
								if sp.Name == nil || !sp.Name.IsExported() {
									continue
								}
								key := "type " + sp.Name.Name
								kind := "defined"
								if sp.Assign.IsValid() {
									kind = "alias"
								}
								if prev, dup := surface[key]; dup {
									t.Errorf("%s [%s]: duplicate exported %s (%s vs %s)", pkgRel, tgt.name, key, prev, kind)
								}
								surface[key] = kind
							case *ast.ValueSpec:
								tokKind := strings.ToLower(gd.Tok.String())
								for _, id := range sp.Names {
									if !id.IsExported() {
										continue
									}
									key := tokKind + " " + id.Name
									if _, dup := surface[key]; dup {
										t.Errorf("%s [%s]: duplicate exported %s", pkgRel, tgt.name, key)
									}
									surface[key] = tokKind
								}
							}
						}
					}
				}
			}
		}

		unixSurface := byTarget["unix"]
		if len(unixSurface) == 0 {
			t.Fatalf("%s: expected non-empty unix exported surface", pkgRel)
		}
		for _, otherTgt := range []string{"windows", "other"} {
			got := byTarget[otherTgt]
			for k, wantSig := range unixSurface {
				gotSig, ok := got[k]
				if !ok {
					t.Errorf("%s: %s is exported on unix (%s) but missing on %s", pkgRel, k, wantSig, otherTgt)
				} else if gotSig != wantSig {
					t.Errorf("%s: %s signature mismatch: unix=%s vs %s=%s", pkgRel, k, wantSig, otherTgt, gotSig)
				}
			}
			for k, gotSig := range got {
				if _, ok := unixSurface[k]; !ok {
					t.Errorf("%s: %s (%s) is exported on %s but missing on unix", pkgRel, k, gotSig, otherTgt)
				}
			}
		}
	}
}

// TestRefGitDirLayoutEquivalenceRapid proves that gitdir.IsMetadataPath matches
// policy/refpolicy.IsGitDirMetadataPath identically across arbitrary and
// structured inputs while keeping policy/* free of gitdir imports.
func TestRefGitDirLayoutEquivalenceRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		cand := rapid.OneOf(
			rapid.String(),
			rapid.SampledFrom([]string{
				"", "/", "HEAD", "FETCH_HEAD", "MERGE_HEAD", "ORIG_HEAD",
				"AUTO_MERGE", "BISECT_LOG", "BISECT_EXPECTED_REV", "FOO", "FOO_BAR-BAZ",
				"config", "config.worktree", "index", "packed-refs", "shallow",
				"objects", "objects/pack", "reftable", "worktrees/wt1/HEAD",
				"logs/HEAD", "info/refs", "hooks/pre-receive", "rr-cache/abc",
				"fsmonitor--daemon", "fsmonitor--daemon.ipc",
				"sharedindex.0123456789abcdef", "sharedindex.",
				"refs", "refs/heads/main", "refs/tags/v1", "refs/worktree/x",
				"refs/bisect/bad", "refs/rewritten/abc", "refs/worktree",
			}),
			rapid.StringMatching(`[A-Za-z0-9_./-]{0,32}`),
		).Draw(rt, "cand")

		if got, want := gitdir.IsMetadataPath(cand), refpolicy.IsGitDirMetadataPath(cand); got != want {
			rt.Fatalf("IsMetadataPath(%q) = %v, refpolicy.IsGitDirMetadataPath = %v", cand, got, want)
		}
	})
}

// TestWorktreeAndRepositoryStructuralContracts proves the capability-symmetric
// worktree.Open and repository.New / NewContext surfaces, narrow Workspace and
// WorktreeStorageReporter capabilities, and transaction-hook chaining contracts.
func TestWorktreeAndRepositoryStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-worktree-parts",
		"REQ-worktree-explicit",
		"REQ-worktree-file-tree",
		"REQ-worktree-roots",
		"REQ-repository-parts",
		"REQ-repository-assemble",
		"REQ-repository-one-format",
		"REQ-repository-roots",
		"REQ-repository-directory-explicit-options",
		"REQ-repository-directory-initialization-adapter",
		"REQ-repository-directory-admission-inputs",
		"REQ-repository-directory-object-part",
		"REQ-repository-directory-reference-part",
		"REQ-repository-directory-config-part",
		"REQ-repository-directory-registry",
		"REQ-repository-creation-destination",
		"REQ-repository-create-objects",
		"REQ-repository-create-initialization",
		"REQ-repository-no-memory-safety",
		"REQ-repository-directory-static-open",
		"REQ-repository-directory-migrate-inputs",
		"REQ-repository-directory-static-inputs",
		"REQ-worktree-directory-main-refs",
		"REQ-worktree-directory-linked-refs",
		"REQ-worktree-directory-prune-input",
		"REQ-worktree-directory-repair-explicit",
		"REQ-worktree-directory-roots",
		"REQ-repository-worktree-ops",
	)

	structural.Implements[worktree.Workspace](t, (*worktree.TreeWorkspace)(nil))
	structural.Implements[object.Formatter](t, (*worktree.TreeWorkspace)(nil))
	structural.Implements[worktree.Workspace](t, (*wtfs.Workspace)(nil))
	structural.Implements[worktree.StateSource](t, (worktree.StateSourceFunc)(nil))
	structural.Implements[worktree.StateSource](t, (*worktree.MemStateSource)(nil))
	structural.Implements[worktree.Ignore](t, (worktree.IgnoreFunc)(nil))
	structural.Implements[worktree.Filter](t, (worktree.FilterFunc)(nil))
	structural.Implements[repository.WorktreeStorageReporter](t, (*gitdir.ReferenceStore)(nil))
	structural.Implements[repository.WorktreeRegistry](t, (*gitdir.Registry)(nil))
	structural.Implements[repository.WorktreeManager](t, (*gitdir.Registry)(nil))
	structural.Implements[repository.WorktreeManager](t, (*repository.ProviderRegistry)(nil))
	structural.Implements[gitdir.TreeSupplier](t, (gitdir.TreeSupplierFunc)(nil))
	structural.Implements[gitdir.PackInventory](t, (gitdir.PackInventoryFunc)(nil))
	structural.Implements[gitdir.PackInventory](t, (*gitdir.ObjectStore)(nil))

	structural.FunctionSignature[func(string) (bool, error)](t, gitdir.CheckHeadSignature)
	structural.FunctionSignature[func(string, string, string) (bool, error)](t, gitdir.IsRecognizedGitDir)
	structural.FunctionSignature[func(string) (string, bool, error)](t, gitdir.ReadGitFile)
	structural.FunctionSignature[func(string) (string, bool, error)](t, gitdir.ResolveCommonDir)
	structural.FunctionSignature[func(string) (gitdir.RefBackend, bool)](t, gitdir.ParseRefBackend)
	structural.FunctionSignature[func(string) (gitdir.RefBackend, string, bool, error)](t, gitdir.ParseRefStorageURI)
	structural.FunctionSignature[func() gitdir.MigrateRefFormatOptions](t, gitdir.DefaultMigrateRefFormatOptions)
	structural.FunctionSignature[func(context.Context, *repository.Repository, gitdir.RefBackend, gitdir.MigrateRefFormatOptions) (gitdir.MigrateRefFormatResult, error)](t, gitdir.MigrateRefFormat)
	structural.FunctionSignature[func(context.Context, gitdir.Layout, gitdir.RefBackend, gitdir.MigrateRefFormatOptions) (gitdir.MigrateRefFormatResult, error)](t, gitdir.MigrateLayoutRefFormat)
	structural.FunctionSignature[func(gitdir.Layout, fsio.SharedPerm) (filetree.Tree, error)](t, gitdir.OpenLayoutCommonTree)
	structural.ExportedData[gitdir.MigrateRefFormatOptions](t,
		structural.FieldOf[bool]("DropHistory"),
		structural.FieldOf[bool]("DryRun"),
		structural.FieldOf[time.Duration]("LockTimeout"),
		structural.FieldOf[bool]("HasMappingTable"),
	)
	structural.ExportedData[gitdir.MigrateRefFormatResult](t,
		structural.FieldOf[string]("StagingDir"),
		structural.FieldOf[bool]("Migrated"),
		structural.FieldOf[[]string]("CompletedPhases"),
	)
	structural.FunctionSignature[func(context.Context) ([]string, error)](t, (*gitdir.ObjectStore)(nil).PackNames)
	structural.FunctionSignature[func(context.Context, filetree.Reader, tstatic.OpenOptions) (*tstatic.View, error)](t, gitdir.OpenStatic)
	structural.FunctionSignature[func() gitdir.ServerInfoOptions](t, gitdir.DefaultServerInfoOptions)
	structural.FunctionSignature[func(context.Context, tstatic.ReferenceSource, object.Reader, gitdir.PackInventory, filetree.Tree, filetree.Tree, gitdir.ServerInfoOptions) (gitdir.ServerInfoReport, error)](t, gitdir.UpdateServerInfo)
	structural.FunctionSignature[func(context.Context, *repository.Repository, gitdir.ServerInfoOptions) (gitdir.ServerInfoReport, error)](t, gitdir.UpdateRepositoryServerInfo)
	structural.ExportedData[gitdir.ServerInfoOptions](t,
		structural.FieldOf[bool]("Force"),
	)
	structural.ExportedData[gitdir.ServerInfoReport](t,
		structural.FieldOf[[]string]("Written"),
		structural.FieldOf[[]string]("Unchanged"),
		structural.FieldOf[[]string]("Removed"),
		structural.FieldOf[[]string]("Completed"),
		structural.FieldOf[string]("Failed"),
		structural.FieldOf[[]string]("Uncertain"),
		structural.FieldOf[[]string]("Unattempted"),
	)
	structural.FunctionSignature[func(string) (gitdir.RepositoryFormat, error)](t, gitdir.ReadRepositoryFormat)
	structural.FunctionSignature[func() gitdir.ResolveOptions](t, gitdir.DefaultResolveOptions)
	structural.FunctionSignature[func(context.Context, string, gitdir.ResolveOptions) (gitdir.Layout, error)](t, gitdir.Resolve)
	structural.ExportedData[gitdir.ResolveOptions](t,
		structural.FieldOf[opt.Val[string]]("WorktreeDir"),
		structural.FieldOf[opt.Val[string]]("CommonDir"),
		structural.FieldOf[opt.Val[string]]("ObjectsDir"),
		structural.FieldOf[string]("StartingDir"),
		structural.FieldOf[bool]("NoImplicitWorktree"),
	)
	structural.FunctionSignature[func() gitdir.DiscoverOptions](t, gitdir.DefaultDiscoverOptions)
	structural.FunctionSignature[func(context.Context, string, gitdir.DiscoverOptions) (gitdir.Layout, error)](t, gitdir.Discover)
	structural.ExportedData[gitdir.DiscoverOptions](t,
		structural.FieldOf[opt.Val[string]]("GitDir"),
		structural.FieldOf[opt.Val[string]]("WorktreeDir"),
		structural.FieldOf[opt.Val[string]]("CommonDir"),
		structural.FieldOf[opt.Val[string]]("ObjectsDir"),
		structural.FieldOf[[]string]("CeilingDirs"),
		structural.FieldOf[[]string]("LiteralCeilingDirs"),
		structural.FieldOf[bool]("AcrossFilesystem"),
		structural.FieldOf[bool]("NoImplicitWorktree"),
		structural.FieldOf[gitdir.TrustFunc]("Trust"),
	)
	structural.Implements[reference.BatchCoordinator](t, (*gitdir.ReferenceStore)(nil))
	structural.FunctionSignature[func() gitdir.RegistryOptions](t, gitdir.DefaultRegistryOptions)
	structural.FunctionSignature[func(gitdir.Layout, object.Store, reference.Store, gitdir.RegistryOptions) (*gitdir.Registry, error)](t, gitdir.NewRegistry)
	structural.FunctionSignature[func(*repository.Repository) error](t, (*gitdir.Registry)(nil).BindRepository)
	structural.FunctionSignature[func(context.Context) ([]gitdir.Registration, error)](t, (*gitdir.Registry)(nil).ListRegistrations)
	structural.FunctionSignature[func(context.Context, gitdir.ListOptions) ([]gitdir.Registration, error)](t, (*gitdir.Registry)(nil).ListRegistrationsWithOptions)
	structural.FunctionSignature[func(context.Context, gitdir.AddOptions) (*worktree.Worktree, gitdir.Registration, error)](t, (*gitdir.Registry)(nil).Add)
	structural.FunctionSignature[func(context.Context, worktree.Target, string, gitdir.LockOptions) error](t, (*gitdir.Registry)(nil).Lock)
	structural.FunctionSignature[func(context.Context, worktree.Target, gitdir.LockOptions) error](t, (*gitdir.Registry)(nil).Unlock)
	structural.FunctionSignature[func(context.Context, worktree.Target, string, gitdir.MoveOptions) (gitdir.Registration, error)](t, (*gitdir.Registry)(nil).Move)
	structural.FunctionSignature[func(context.Context, worktree.Target, gitdir.RemoveOptions) error](t, (*gitdir.Registry)(nil).Remove)
	structural.FunctionSignature[func(context.Context, time.Time, gitdir.PruneOptions) (gitdir.PruneReport, error)](t, (*gitdir.Registry)(nil).Prune)
	structural.FunctionSignature[func(context.Context, worktree.Target, string, gitdir.RepairOptions) (gitdir.Registration, error)](t, (*gitdir.Registry)(nil).Repair)
	structural.FunctionSignature[func(context.Context, string, gitdir.ConfigWriteOptions) error](t, gitdir.EnableWorktreeConfig)
	structural.FunctionSignature[func(context.Context, string, string, []config.Entry, gitdir.ConfigWriteOptions) error](t, gitdir.PublishWorktreeConfig)
	structural.FunctionSignature[func(context.Context, string, []byte, gitdir.ConfigWriteOptions) error](t, gitdir.PublishSparseCheckoutPatterns)
	structural.FunctionSignature[func(context.Context, string, string, cfgfile.EditOptions) error](t, cfgstores.InitConeSparseCheckout)
	structural.FunctionSignature[func(context.Context, time.Time) (gitdir.PruneInquiry, error)](t, (*gitdir.Registry)(nil).InquirePrune)
	structural.FunctionSignature[func() time.Time](t, gitdir.MaxPruneCutoff)
	structural.FunctionSignature[func(fsio.SharedPerm) gitdir.TreeSupplier](t, gitdir.OSTreeSupplier)
	structural.FunctionSignature[func() gitdir.OpenOptions](t, gitdir.DefaultOpenOptions)
	structural.FunctionSignature[func(context.Context, string, gitdir.OpenOptions) (*repository.Repository, error)](t, gitdir.Open)
	structural.FunctionSignature[func(context.Context, gitdir.OpenOptions) (*repository.Repository, error)](t, (gitdir.Layout{}).Open)
	structural.FunctionSignature[func(*repository.Repository) (gitdir.Layout, bool)](t, gitdir.LayoutOf)
	structural.FunctionSignature[func(*repository.Repository) (*gitdir.Registry, bool)](t, gitdir.RegistryOf)
	structural.FunctionSignature[func(*repository.Repository) error](t, gitdir.Close)
	structural.FunctionSignature[func() gitdir.InitOptions](t, gitdir.DefaultInitOptions)
	structural.FunctionSignature[func(context.Context, string, gitdir.InitOptions) (*repository.Repository, error)](t, gitdir.Init)
	structural.FunctionSignature[func(context.Context, string, gitdir.InitOptions, func(context.Context, gitdir.StagedRepository) (int, error)) (*repository.Repository, int, error)](t, gitdir.PopulateInit[int])
	structural.FunctionSignature[func(fsio.SharedPerm) (filetree.Tree, error)](t, (gitdir.StagedRepository{}).OpenGitTree)
	structural.FunctionSignature[func(fsio.SharedPerm) (filetree.Tree, error)](t, (gitdir.StagedRepository{}).OpenWorktreeTree)
	structural.FunctionSignature[func(context.Context, gitdir.ResidueSpec) (gitdir.ResidueCleanupReport, error)](t, gitdir.CleanupResidue)
	structural.FunctionSignature[func(error) (*gitdir.ResidueSpec, bool)](t, gitdir.ResidueOf)
	structural.FunctionSignature[func() bool](t, gitdir.HardLinkNever.Valid)
	structural.FunctionSignature[func() string](t, gitdir.HardLinkNever.String)

	assertExportedStructWithMethods[gitdir.Layout](t,
		[]string{"IsLinkedWorktree", "LocalConfigPath", "Open", "ReferenceStorageRoot", "WorktreeConfigPath"},
		structural.FieldOf[string]("GitDir"),
		structural.FieldOf[string]("CommonDir"),
		structural.FieldOf[string]("ObjectsDir"),
		structural.FieldOf[string]("WorktreeRoot"),
		structural.FieldOf[string]("WorktreeOverride"),
		structural.FieldOf[string]("GitFile"),
		structural.FieldOf[string]("StartingDir"),
		structural.FieldOf[string]("DiscoveredDir"),
		structural.FieldOf[bool]("Bare"),
		structural.FieldOf[bool]("InPlaceDiscovery"),
		structural.FieldOf[bool]("NoImplicitWorktree"),
		structural.FieldOf[string]("WorktreeID"),
		structural.FieldOf[gitdir.RepositoryFormat]("Format"),
		structural.FieldOf[gitdir.DiscoveryProvenance]("Provenance"),
	)
	structural.ExportedData[gitdir.RegistryOptions](t,
		structural.FieldOf[gitdir.IndexOptions]("Index"),
		structural.FieldOf[wtfs.Options]("Workspace"),
		structural.FieldOf[worktree.Ignore]("Ignore"),
		structural.FieldOf[worktree.Filter]("Filter"),
		structural.FieldOf[urlpolicy.Policy]("URLPolicy"),
		structural.FieldOf[gitdir.TreeSupplier]("TreeSupplier"),
		structural.FieldOf[gitdir.TrustFunc]("Trust"),
	)
	structural.ExportedData[gitdir.OpenOptions](t,
		structural.FieldOf[gitdir.ResolveOptions]("Resolve"),
		structural.FieldOf[gitdir.TrustFunc]("Trust"),
		structural.FieldOf[urlpolicy.Policy]("URLPolicy"),
		structural.FieldOf[gitdir.TreeSupplier]("TreeSupplier"),
		structural.FieldOf[gitdir.RefBackend]("RefBackend"),
		structural.FieldOf[opt.Val[string]]("RefStoragePayload"),
		structural.FieldOf[urlpolicy.Origin]("RefStorageOrigin"),
		structural.FieldOf[gitdir.ObjectOptions]("Objects"),
		structural.FieldOf[gitdir.ReferenceOptions]("References"),
		structural.FieldOf[gitdir.IndexOptions]("Index"),
		structural.FieldOf[wtfs.Options]("Workspace"),
		structural.FieldOf[repository.Options]("Repository"),
		structural.FieldOf[bool]("EnableReplacements"),
		structural.FieldOf[worktree.Ignore]("Ignore"),
		structural.FieldOf[worktree.Filter]("Filter"),
	)
	structural.ExportedData[gitdir.OwnedEntry](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[fsio.FileIdentity]("Identity"),
		structural.FieldOf[bool]("IsDir"),
		structural.FieldOf[int64]("Size"),
		structural.FieldOf[time.Time]("ModTime"),
	)
	structural.ExportedData[gitdir.ResidueSpec](t,
		structural.FieldOf[string]("StagingDir"),
		structural.FieldOf[fsio.FileIdentity]("StagingIdentity"),
		structural.FieldOf[[]string]("FinalGitDirs"),
		structural.FieldOf[[]gitdir.OwnedEntry]("OwnedEntries"),
	)
	structural.ExportedData[gitdir.ResidueCleanupReport](t,
		structural.FieldOf[[]string]("Removed"),
		structural.FieldOf[[]string]("Preserved"),
		structural.FieldOf[[]string]("Failed"),
	)
	structural.FunctionSignature[func() gitdir.AdoptionOptions](t, gitdir.DefaultAdoptionOptions)
	structural.ExportedData[gitdir.AdoptionOptions](t,
		structural.FieldOf[string]("SourceDir"),
		structural.FieldOf[gitdir.HardLinkMode]("HardLinkMode"),
	)
	structural.ExportedData[gitdir.FilesystemCapabilities](t,
		structural.FieldOf[bool]("ExecutableReliable"),
		structural.FieldOf[bool]("SymlinksSupported"),
		structural.FieldOf[bool]("CaseInsensitive"),
		structural.FieldOf[opt.Toggle]("PrecomposeUnicode"),
	)
	structural.ExportedData[gitdir.ExtraFile](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[[]byte]("Data"),
		structural.FieldOf[os.FileMode]("Mode"),
	)
	structural.ExportedData[gitdir.ChildDestination](t,
		structural.FieldOf[string]("GitDirRel"),
		structural.FieldOf[string]("WorktreeDir"),
	)
	structural.ExportedData[gitdir.StagedChildDestination](t,
		structural.FieldOf[string]("GitDirRel"),
		structural.FieldOf[string]("StagedGitDir"),
		structural.FieldOf[string]("FinalGitDir"),
		structural.FieldOf[string]("StagedWorktreeDir"),
		structural.FieldOf[string]("FinalWorktreeDir"),
	)
	assertExportedStructWithMethods[gitdir.StagedRepository](t,
		[]string{"OpenGitTree", "OpenWorktreeTree"},
		structural.FieldOf[*repository.Repository]("Repository"),
		structural.FieldOf[gitdir.Layout]("Layout"),
		structural.FieldOf[string]("StagedGitDir"),
		structural.FieldOf[string]("StagedWorktreeDir"),
		structural.FieldOf[string]("FinalGitDir"),
		structural.FieldOf[string]("FinalWorktreeDir"),
		structural.FieldOf[[]gitdir.StagedChildDestination]("ChildDestinations"),
	)
	structural.ExportedData[gitdir.InitOptions](t,
		structural.FieldOf[bool]("Bare"),
		structural.FieldOf[string]("SeparateGitDir"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[gitdir.RefBackend]("RefBackend"),
		structural.FieldOf[opt.Val[string]]("RefStoragePayload"),
		structural.FieldOf[urlpolicy.Origin]("RefStorageOrigin"),
		structural.FieldOf[bool]("SubmodulePathConfig"),
		structural.FieldOf[reference.Name]("InitialBranch"),
		structural.FieldOf[[]config.Entry]("InitialConfig"),
		structural.FieldOf[gitdir.FilesystemCapabilities]("Capabilities"),
		structural.FieldOf[[]reference.Update]("InitialRefs"),
		structural.FieldOf[[]gitdir.ExtraFile]("ExtraFiles"),
		structural.FieldOf[[]string]("Alternates"),
		structural.FieldOf[gitdir.AdoptionOptions]("Adoption"),
		structural.FieldOf[[]gitdir.ChildDestination]("ChildDestinations"),
		structural.FieldOf[gitdir.PopulateFunc]("Populate"),
		structural.FieldOf[gitdir.OpenOptions]("Open"),
	)

	structural.FunctionSignature[func() worktree.Options](t, worktree.DefaultOptions)
	structural.FunctionSignature[func() worktree.TreeSessionOptions](t, worktree.DefaultTreeSessionOptions)
	structural.FunctionSignature[func() pattern.Matcher](t, worktree.DefaultPrivateReferenceMatcher)
	structural.FunctionSignature[func(string) bool](t, worktree.IsRootReferenceSyntax)
	structural.FunctionSignature[func(string) bool](t, worktree.IsPrivateReference)
	structural.FunctionSignature[func(object.Store, reference.Store, worktree.Workspace, index.Store) (*worktree.Worktree, error)](t, worktree.Open)
	structural.FunctionSignature[func(object.Store, reference.Store, worktree.Workspace, index.Store, worktree.Options) (*worktree.Worktree, error)](t, worktree.OpenWithOptions)
	structural.FunctionSignature[func(context.Context, object.Store, reference.Store, reference.Store, index.Store, worktree.TreeSessionOptions) (*worktree.Worktree, *worktree.TreeWorkspace, error)](t, worktree.OpenTreeSession)
	structural.FunctionSignature[func() wtfs.Options](t, wtfs.DefaultOptions)
	structural.FunctionSignature[func(context.Context, string, wtfs.Options) (*wtfs.Workspace, error)](t, wtfs.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, wtfs.Options) (*wtfs.Workspace, error)](t, wtfs.OpenTree)
	structural.FunctionSignature[func() worktree.StateSource](t, (*worktree.Worktree)(nil).StateSource)
	structural.FunctionSignature[func(context.Context) (*index.Index, error)](t, (*worktree.Worktree)(nil).Index)
	structural.FunctionSignature[func(context.Context) (worktree.OperationSummary, error)](t, (*worktree.Worktree)(nil).OperationState)
	structural.FunctionSignature[func(context.Context) ([]object.ID, error)](t, (*worktree.Worktree)(nil).ReachabilityRoots)
	structural.FunctionSignature[func() gc.RootSource](t, (*worktree.Worktree)(nil).RootSource)
	structural.FunctionSignature[func(context.Context, *worktree.Worktree) error](t, worktree.CheckWouldLoseWork)
	structural.FunctionSignature[func(string) bool](t, worktree.ValidateRegistrationID)
	structural.FunctionSignature[func(string) string](t, worktree.SanitizeWorktreeID)
	structural.FunctionSignature[func() time.Time](t, worktree.PruneCutoffInfinity)
	structural.FunctionSignature[func(time.Time) time.Time](t, worktree.NormalizePruneCutoff)
	structural.FunctionSignature[func(worktree.StorageProvider) (worktree.RelocationBoundary, bool)](t, worktree.RelocationBoundaryOf)
	structural.FunctionSignature[func(object.Store, reference.Store, worktree.StorageProvider, repository.ProviderRegistryOptions) (*repository.ProviderRegistry, error)](t, repository.NewProviderRegistry)
	structural.Implements[repository.Binder](t, (*repository.ProviderRegistry)(nil))
	structural.Implements[repository.Binder](t, (*gitdir.Registry)(nil))
	structural.Implements[io.Closer](t, (*repository.ProviderRegistry)(nil))
	structural.Implements[io.Closer](t, (*repository.Repository)(nil))
	structural.FunctionSignature[func() error](t, (*repository.ProviderRegistry)(nil).Close)
	structural.FunctionSignature[func() error](t, (*repository.Repository)(nil).Close)
	structural.FunctionSignature[func() repository.ObjectOptions](t, repository.DefaultObjectOptions)
	structural.FunctionSignature[func() repository.PackIngestOptions](t, repository.DefaultPackIngestOptions)
	structural.FunctionSignature[func(context.Context, reference.Name, bool) error](t, (*repository.Repository)(nil).CheckBranchNotCheckedOut)
	structural.FunctionSignature[func(string) (repository.WorktreeManager, error)](t, (*repository.Repository)(nil).RequireWorktreeManager)
	structural.FunctionSignature[func(context.Context) ([]worktree.RegistrationInfo, error)](t, (*repository.Repository)(nil).ListWorktrees)
	structural.FunctionSignature[func(context.Context, worktree.AddWorktreeOptions) (*worktree.Worktree, worktree.RegistrationInfo, error)](t, (*repository.Repository)(nil).AddWorktree)
	structural.FunctionSignature[func(context.Context, worktree.Target, string) error](t, (*repository.Repository)(nil).LockWorktree)
	structural.FunctionSignature[func(context.Context, worktree.Target) error](t, (*repository.Repository)(nil).UnlockWorktree)
	structural.FunctionSignature[func(context.Context, worktree.Target, string) (worktree.RegistrationInfo, error)](t, (*repository.Repository)(nil).MoveWorktree)
	structural.FunctionSignature[func(context.Context, worktree.Target, worktree.RemoveWorktreeOptions) error](t, (*repository.Repository)(nil).RemoveWorktree)
	structural.FunctionSignature[func(context.Context, time.Time) (worktree.PruneResult, error)](t, (*repository.Repository)(nil).PruneWorktrees)

	structural.FunctionSignature[func(...reference.TransactionHook) reference.TransactionHook](t, reference.ChainTransactionHooks)
	structural.FunctionSignature[func(reference.TransactionHook, func(context.Context, reference.TransactionEvent) error) reference.TransactionHook](t, reference.WrapTransactionHook)
	structural.FunctionSignature[func(context.Context, reference.Batch) (*reference.TransactionSession, context.Context)](t, reference.EnsureTransactionSession)
	structural.FunctionSignature[func(context.Context) context.Context](t, reference.WithoutTransactionSession)
	structural.FunctionSignature[func() reference.StoreID](t, reference.NewStoreID)
	structural.FunctionSignature[func(string) reference.StoreID](t, reference.StoreIDFrom[string])
	structural.FunctionSignature[func(reference.Validator) reference.Validator](t, reference.NormalizeValidator)
	structural.FunctionSignature[func(reference.Scanner, string) reference.SlotIdentity](t, reference.ResolveSlotIdentity)
	structural.ExportedData[reference.StoreRegion](t,
		structural.FieldOf[reference.StoreID]("Store"),
		structural.FieldOf[string]("Prefix"),
	)
	structural.ExportedData[reference.SlotIdentity](t,
		structural.FieldOf[reference.StoreID]("Store"),
		structural.FieldOf[string]("FullName"),
	)
	structural.FunctionSignature[func(context.Context, object.Format, reference.Source, ...reference.Name) ([]object.ID, error)](t, reflog.CollectViewRoots)
	structural.FunctionSignature[func(object.Format, object.Format) error](t, repository.ValidateObjectFormatPair)
	structural.FunctionSignature[func() repository.Options](t, repository.DefaultOptions)
	structural.FunctionSignature[func(object.Store, reference.Store, repository.Options) (*repository.Repository, error)](t, repository.New)
	structural.FunctionSignature[func(context.Context, object.Store, reference.Store, repository.Options) (*repository.Repository, error)](t, repository.NewContext)
	structural.FunctionSignature[func() reference.Name](t, (*repository.Repository)(nil).ImplicitHead)
	structural.FunctionSignature[func(reference.Store) (reference.Store, error)](t, (*repository.Repository)(nil).WrapWorktreeReferences)
	structural.FunctionSignature[func(context.Context, io.Reader, repository.PackIngestOptions) (pack.IngestResult, error)](t, (*repository.Repository)(nil).IngestPack)
	structural.FunctionSignature[func(context.Context) ([]object.ID, error)](t, (*repository.Repository)(nil).ReachabilityRoots)
	structural.FunctionSignature[func() gc.RootSource](t, (*repository.Repository)(nil).RootSource)

	structural.ExportedData[wtfs.Options](t,
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[bool]("SupportsSymlinks"),
		structural.FieldOf[bool]("SupportsExecutable"),
		structural.FieldOf[bool]("CaseInsensitive"),
		structural.FieldOf[bool]("UnicodePrecomposed"),
		structural.FieldOf[bool]("HasStatIdentity"),
		structural.FieldOf[string]("ExcludeTopLevelEntry"),
	)
	structural.ExportedData[worktree.Options](t,
		structural.FieldOf[string]("ID"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[reference.Name]("HeadRef"),
		structural.FieldOf[bool]("Locked"),
		structural.FieldOf[string]("LockReason"),
		structural.FieldOf[bool]("Unreachable"),
		structural.FieldOf[worktree.StateSource]("State"),
		structural.FieldOf[*worktree.Coordination]("Coordination"),
		structural.FieldOf[worktree.Ignore]("Ignore"),
		structural.FieldOf[worktree.Filter]("Filter"),
		structural.FieldOf[index.EntryValidator]("PathValidator"),
	)
	structural.ExportedData[repository.ObjectOptions](t,
		structural.FieldOf[object.Validator]("Validator"),
		structural.FieldOf[func(object.Reader) object.Reader]("WrapReader"),
		structural.FieldOf[promisor.Fetcher]("PromisorFetcher"),
		structural.FieldOf[promisor.SizeFetcher]("PromisorSizeFetcher"),
	)
}

func assertComparableType[T comparable]() {}

// TestObjectNotesStructuralContracts proves the Tier 1 object/notes tree codec
// and keyed 3-way merge capability-symmetric signatures, single-source-of-truth
// structs, and pure comparable value types.
func TestObjectNotesStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-notes-message-input",
		"REQ-notes-keyed-merge",
	)

	assertComparableType[notes.Entry]()
	assertComparableType[notes.FanoutStats]()
	assertComparableType[notes.NonNote]()
	assertComparableType[notes.CopyPair]()
	assertComparableType[notes.CopyOutcome]()
	assertComparableType[notes.NoteSide]()
	assertComparableType[notes.NoteConflict]()
	assertComparableType[notes.NonNoteSide]()
	assertComparableType[notes.NonNoteConflict]()

	structural.Implements[object.Formatter](t, (*notes.Tree)(nil))
	structural.Implements[notes.FanoutPolicy](t, (notes.FanoutPolicyFunc)(nil))
	structural.FunctionSignature[func(notes.FanoutStats) int](t, notes.DefaultFanoutPolicy)
	structural.FunctionSignature[func(*notes.Tree, notes.FanoutPolicy)](t, (*notes.Tree).SetFanoutPolicy)
	structural.FunctionSignature[func(object.Format) (*notes.Tree, error)](t, notes.New)
	structural.FunctionSignature[func(context.Context, object.Format, object.Tree) (*notes.Tree, error)](t, notes.Open)
	structural.FunctionSignature[func(context.Context, string) (object.Entry, bool, error)](t, (*notes.Tree)(nil).NonNoteEntry)
	structural.FunctionSignature[func(context.Context) (notes.BuildResult, error)](t, (*notes.Tree)(nil).Build)
	structural.FunctionSignature[func(context.Context, object.Persister) (object.Tree, error)](t, (*notes.Tree)(nil).Persist)
	structural.FunctionSignature[func(context.Context, object.Checker, bool) ([]object.ID, error)](t, (*notes.Tree)(nil).Prune)
	structural.FunctionSignature[func(object.Blob) notes.MessageItem](t, notes.ReuseBlobMessage)
	structural.FunctionSignature[func() object.Blob](t, (notes.MessageItem{}).Blob)
	structural.FunctionSignature[func(string) string](t, notes.NormalizeSeparator)
	structural.FunctionSignature[func(context.Context, object.Format, []notes.MessageItem, notes.MessageOptions) ([]byte, error)](t, notes.PrepareMessage)
	structural.FunctionSignature[func(context.Context, object.Format, *notes.Tree, *notes.Tree, *notes.Tree, notes.MergeOptions) (*notes.MergeResult, error)](t, notes.Merge)
	structural.FunctionSignature[func(context.Context, object.Format, object.Tree, object.Tree, object.Tree, notes.MergeOptions) (*notes.MergeResult, error)](t, notes.MergeTrees)
	structural.FunctionSignature[func() object.Format](t, (*notes.MergeResult)(nil).Format)
	structural.FunctionSignature[func() notes.MergeStrategy](t, (*notes.MergeResult)(nil).Strategy)
	structural.FunctionSignature[func() *notes.Tree](t, (*notes.MergeResult)(nil).Tree)
	structural.FunctionSignature[func() []notes.NoteConflict](t, (*notes.MergeResult)(nil).NoteConflicts)
	structural.FunctionSignature[func() []notes.NonNoteConflict](t, (*notes.MergeResult)(nil).NonNoteConflicts)
	structural.FunctionSignature[func() bool](t, (*notes.MergeResult)(nil).HasConflicts)
	structural.FunctionSignature[func(object.ID) (object.Blob, object.Blob, object.Blob, bool)](t, (*notes.MergeResult)(nil).NoteConflictBlobs)
	structural.FunctionSignature[func(string) (object.Entry, object.Entry, object.Entry, bool)](t, (*notes.MergeResult)(nil).NonNoteConflictEntries)
	structural.FunctionSignature[func(context.Context, notes.MergeResolutions) (*notes.Tree, error)](t, (*notes.MergeResult)(nil).Resolve)
	structural.FunctionSignature[func() bool](t, (notes.NoteSide{}).Present)
	structural.FunctionSignature[func() bool](t, (notes.NonNoteSide{}).Present)

	structural.ExportedData[notes.Entry](t,
		structural.FieldOf[object.ID]("AnnotatedID"),
		structural.FieldOf[object.ID]("NoteID"),
	)
	structural.ExportedData[notes.FanoutStats](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[int]("LoadedNotes"),
		structural.FieldOf[int]("UnloadedSubtrees"),
		structural.FieldOf[int]("MaxSubtreeDepth"),
	)
	structural.ExportedData[notes.NonNote](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.ID]("ID"),
	)
	structural.ExportedData[notes.BuildResult](t,
		structural.FieldOf[object.Tree]("Root"),
		structural.FieldOf[[]object.Object]("NewObjects"),
		structural.FieldOf[bool]("Empty"),
	)
	assertExportedStructWithMethods[notes.NoteSide](t,
		[]string{"Present"},
		structural.FieldOf[object.ID]("ID"),
	)
	structural.ExportedData[notes.NoteConflict](t,
		structural.FieldOf[object.ID]("AnnotatedID"),
		structural.FieldOf[notes.NoteSide]("Base"),
		structural.FieldOf[notes.NoteSide]("Ours"),
		structural.FieldOf[notes.NoteSide]("Theirs"),
	)
	assertExportedStructWithMethods[notes.NonNoteSide](t,
		[]string{"Present"},
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.ID]("ID"),
	)
	structural.ExportedData[notes.NonNoteConflict](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[notes.NonNoteSide]("Base"),
		structural.FieldOf[notes.NonNoteSide]("Ours"),
		structural.FieldOf[notes.NonNoteSide]("Theirs"),
	)
	structural.ExportedData[notes.AddOptions](t,
		structural.FieldOf[bool]("Force"),
		structural.FieldOf[bool]("AllowEmpty"),
	)
	structural.ExportedData[notes.AppendOptions](t,
		structural.FieldOf[bool]("AllowEmpty"),
		structural.FieldOf[string]("Separator"),
	)
	structural.ExportedData[notes.MessageOptions](t,
		structural.FieldOf[string]("Separator"),
		structural.FieldOf[notes.StripspaceMode]("Stripspace"),
	)
	structural.ExportedData[notes.MergeOptions](t,
		structural.FieldOf[notes.MergeStrategy]("Strategy"),
	)
	structural.ExportedData[notes.MergeResolutions](t,
		structural.FieldOf[map[object.ID]object.Blob]("Notes"),
		structural.FieldOf[map[string]object.Entry]("NonNotes"),
	)
}

// TestRevisionStructuralContracts proves the Tier 1 revision ancestry, peeling,
// and commit-walk capability-symmetric signatures, narrow accelerator and
// reader-overlay seams, and plain-value option/result structs.
func TestRevisionStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-ancestry-inputs",
		"REQ-ancestry-unordered",
		"REQ-ancestry-topology-inputs",
		"REQ-revision-peel-helper",
		"REQ-revision-walk-projection-inputs",
		"REQ-revision-walk-selection-stage",
		"REQ-revision-walk-inputs",
		"REQ-revision-walk-message-predicate",
		"REQ-revision-walk-message-callback",
		"REQ-revision-walk-path-stage",
		"REQ-revision-walk-follow-inputs",
		"REQ-object-walk-projection-inputs",
		"REQ-object-walk-inputs",
		"REQ-object-walk-filter-value",
		"REQ-object-walk-filter-construct",
		"REQ-object-walk-sparse-direct",
		"REQ-object-walk-filter-adapters",
		"REQ-object-walk-filter-provider",
		"REQ-object-walk-missing-policy",
		"REQ-object-walk-accelerator",
	)

	structural.NoImport(t, mod+"/revision", mod+"/index", mod+"/index/...", mod+"/worktree", mod+"/worktree/...")

	assertComparableType[revision.PromisedCut]()
	assertComparableType[revision.AmbiguousCandidate]()
	assertComparableType[revision.FormCategory]()
	assertComparableType[revision.DisambiguationHint]()
	assertComparableType[revision.BranchTracking]()
	assertComparableType[revision.ObjectFilterKind]()
	assertComparableType[revision.FilterSituation]()
	assertComparableType[revision.SubtreeInterest]()
	assertComparableType[revision.BlobExpressionResult]()
	assertComparableType[revision.ExclusionMode]()
	assertComparableType[revision.MissingPolicy]()
	assertComparableType[revision.ObjectPathMode]()
	assertComparableType[revision.ObjectWalkEntry]()
	assertComparableType[revision.PromisedLeaf]()
	assertComparableType[revision.MissingObjectRecord]()
	assertComparableType[revision.OmittedHistoryRoot]()
	assertComparableType[revision.LastModifiedEntry]()

	structural.FunctionSignature[func(object.Object) object.Reader](t, object.BoundReader)
	structural.FunctionSignature[func(object.Reader, object.Reader) bool](t, object.SameReader)
	structural.FunctionSignature[func(object.Object, func(object.Reader) bool) bool](t, object.HasAuthoritativeReader)
	structural.Implements[revision.SelectionPredicate](t, (revision.SelectionPredicateFunc)(nil))
	structural.Implements[revision.MessagePredicate](t, (revision.MessagePredicateFunc)(nil))
	structural.Implements[revision.EncodingConverter](t, (revision.EncodingConverterFunc)(nil))
	structural.Implements[revision.IdentityMapper](t, (revision.IdentityMapperFunc)(nil))
	structural.Implements[revision.NoteLookup](t, (revision.NoteLookupFunc)(nil))
	structural.Implements[revision.TrackingSource](t, (revision.TrackingSourceFunc)(nil))
	structural.Implements[revision.TrackingSource](t, (revision.TrackingMap)(nil))
	structural.FunctionSignature[func(string) (revision.DisambiguationHint, bool)](t, revision.ParseDisambiguationHint)
	structural.ExportedData[revision.BranchTracking](t,
		structural.FieldOf[reference.Name]("Upstream"),
		structural.FieldOf[reference.Name]("Push"),
	)

	structural.FunctionSignature[func(context.Context, object.Object) (object.Commit, error)](t, revision.PeelToCommit)
	structural.FunctionSignature[func(context.Context, object.Object) (object.Tree, error)](t, revision.PeelToTree)
	structural.FunctionSignature[func(context.Context, object.Object) (object.Blob, error)](t, revision.PeelToBlob)
	structural.FunctionSignature[func(context.Context, object.Object) (object.Tag, error)](t, revision.PeelToTag)
	structural.FunctionSignature[func(context.Context, object.Object, object.Kind) (object.Object, error)](t, revision.PeelToKind)
	structural.FunctionSignature[func(context.Context, object.Object) (object.Object, error)](t, revision.PeelNonTag)
	structural.FunctionSignature[func(context.Context, object.Object) (object.Object, error)](t, revision.PeelObject)
	structural.FunctionSignature[func(context.Context, object.Commit, int) (object.Commit, error)](t, revision.StepParent)
	structural.FunctionSignature[func(context.Context, object.Commit, int) (object.Commit, error)](t, revision.StepAncestor)
	structural.FunctionSignature[func(context.Context, object.Tree, string) (revision.TreePathResult, error)](t, revision.LookupTreePath)
	structural.FunctionSignature[func(context.Context, object.Tree, []string) (revision.TreePathResult, error)](t, revision.LookupTreeComponents)

	structural.FunctionSignature[func(context.Context, object.Commit, object.Commit) (revision.AncestryResult, error)](t, revision.IsAncestor)
	structural.FunctionSignature[func(context.Context, object.Commit, object.Commit) (revision.AheadBehindResult, error)](t, revision.AheadBehind)
	structural.FunctionSignature[func(context.Context, object.Commit, object.Commit) (revision.MergeBasesResult, error)](t, revision.MergeBases)
	structural.FunctionSignature[func(context.Context, object.Commit, object.Commit) (revision.MergeBasesResult, error)](t, revision.UnorderedMergeBases)
	structural.FunctionSignature[func(context.Context, object.Commit, object.Commit) (revision.SingleMergeBaseResult, error)](t, revision.SingleMergeBase)
	structural.FunctionSignature[func() bool](t, (revision.SingleMergeBaseResult{}).Found)
	structural.FunctionSignature[func(context.Context, object.Commit, ...object.Commit) (revision.MergeBasesResult, error)](t, revision.MergeBasesMany)
	structural.FunctionSignature[func(context.Context, object.Commit, ...object.Commit) (revision.MergeBasesResult, error)](t, revision.UnorderedMergeBasesMany)
	structural.FunctionSignature[func(context.Context, ...object.Commit) (revision.MergeBasesResult, error)](t, revision.OctopusMergeBases)
	structural.FunctionSignature[func(context.Context, ...object.Commit) (revision.MergeBasesResult, error)](t, revision.UnorderedOctopusMergeBases)
	structural.FunctionSignature[func(context.Context, ...object.Commit) (revision.IndependentResult, error)](t, revision.Independent)

	structural.FunctionSignature[func() revision.WalkOptions](t, revision.DefaultWalkOptions)
	structural.FunctionSignature[func(revision.WalkOptions) error](t, revision.ValidateWalkOptions)
	structural.FunctionSignature[func(revision.WalkDefinition) error](t, revision.ValidateWalkDefinition)
	structural.FunctionSignature[func(context.Context, revision.WalkDefinition, func(revision.WalkEntry) error) (revision.WalkReport, error)](t, revision.Walk)
	structural.FunctionSignature[func(context.Context, revision.WalkDefinition) (iter.Seq2[revision.WalkEntry, error], func() revision.WalkReport)](t, revision.WalkSeq)
	structural.FunctionSignature[func(context.Context, revision.WalkDefinition) ([]revision.WalkEntry, revision.WalkReport, error)](t, revision.Collect)

	structural.ExportedData[revision.TreePathResult](t,
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.Object]("Object"),
	)
	assertExportedStructWithMethods[revision.SingleMergeBaseResult](t,
		[]string{"Found"},
		structural.FieldOf[object.Commit]("Base"),
		structural.FieldOf[bool]("Multiple"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
	structural.ExportedData[revision.ReflogWalk](t,
		structural.FieldOf[[]revision.ReflogStart]("Starts"),
		structural.FieldOf[reflog.Reader]("Reflogs"),
		structural.FieldOf[object.Reader]("Objects"),
	)

	structural.Implements[replace.Source](t, (*replace.Reader)(nil))
	structural.Implements[revision.SparseSelection](t, (revision.SparseSelectionFunc)(nil))
	structural.Implements[revision.FilterProvider](t, (revision.FilterProviderFunc)(nil))
	structural.Implements[revision.FilterSession](t, (revision.FilterSessionFunc)(nil))
	structural.Implements[revision.BlobExpressionResolver](t, (revision.BlobExpressionResolverFunc)(nil))
	structural.Implements[revision.ObjectReachabilityAccelerator](t, (revision.ObjectReachabilityAcceleratorFunc)(nil))

	structural.FunctionSignature[func() revision.ObjectFilter](t, revision.FilterBlobNone)
	structural.FunctionSignature[func(int64) (revision.ObjectFilter, error)](t, revision.FilterBlobLimit)
	structural.FunctionSignature[func(int) (revision.ObjectFilter, error)](t, revision.FilterTreeDepth)
	structural.FunctionSignature[func(object.Kind) (revision.ObjectFilter, error)](t, revision.FilterObjectType)
	structural.FunctionSignature[func(object.ID) (revision.ObjectFilter, error)](t, revision.FilterSparseBlob)
	structural.FunctionSignature[func(revision.SparseSelection) (revision.ObjectFilter, error)](t, revision.FilterSparseSelection)
	structural.FunctionSignature[func(pattern.PathPatternMatcher) revision.SparseSelection](t, revision.NewSparsePatternSelection)
	structural.FunctionSignature[func(...revision.ObjectFilter) (revision.ObjectFilter, error)](t, revision.FilterCombine)
	structural.FunctionSignature[func(revision.FilterProvider) (revision.ObjectFilter, error)](t, revision.FilterCustom)
	structural.FunctionSignature[func() revision.ParseFilterOptions](t, revision.DefaultParseFilterOptions)
	structural.FunctionSignature[func(context.Context, object.Format, string, revision.ParseFilterOptions) (revision.ObjectFilter, error)](t, revision.ParseFilterSpec)
	structural.FunctionSignature[func(revision.ObjectFilter) (string, error)](t, revision.FormatFilterSpec)

	structural.FunctionSignature[func() revision.ObjectWalkOptions](t, revision.DefaultObjectWalkOptions)
	structural.FunctionSignature[func(revision.ObjectWalkOptions) error](t, revision.ValidateObjectWalkOptions)
	structural.FunctionSignature[func(revision.ObjectWalkDefinition) error](t, revision.ValidateObjectWalkDefinition)
	structural.FunctionSignature[func(context.Context, object.Reader, revision.ObjectWalkDefinition, func(revision.ObjectWalkEntry) error) (revision.ObjectWalkReport, error)](t, revision.WalkObjects)
	structural.FunctionSignature[func(context.Context, object.Reader, revision.ObjectWalkDefinition) (iter.Seq2[revision.ObjectWalkEntry, error], func() revision.ObjectWalkReport)](t, revision.WalkObjectsSeq)
	structural.FunctionSignature[func(context.Context, object.Reader, revision.ObjectWalkDefinition) ([]revision.ObjectWalkEntry, revision.ObjectWalkReport, error)](t, revision.CollectObjects)
	structural.FunctionSignature[func(context.Context, object.Reader, ...revision.HistorySource) ([]revision.ExplicitRoot, []revision.OmittedHistoryRoot, error)](t, revision.CollectHistoryRoots)

	structural.FunctionSignature[func() revision.LastModifiedOptions](t, revision.DefaultLastModifiedOptions)
	structural.FunctionSignature[func(revision.LastModifiedOptions) error](t, revision.ValidateLastModifiedOptions)
	structural.FunctionSignature[func(context.Context, revision.LastModifiedRequest) ([]revision.LastModifiedEntry, revision.LastModifiedReport, error)](t, revision.LastModified)

	structural.ExportedData[revision.LastModifiedOptions](t,
		structural.FieldOf[bool]("Recursive"),
		structural.FieldOf[int]("MaxDepth"),
		structural.FieldOf[bool]("IncludeTrees"),
		structural.FieldOf[string]("RelativePrefix"),
		structural.FieldOf[diff.Selector]("Selector"),
		structural.FieldOf[opt.Val[int]]("MaxCount"),
	)
	structural.ExportedData[revision.ObjectWalkOptions](t,
		structural.FieldOf[revision.ObjectFilter]("Filter"),
		structural.FieldOf[bool]("FilterProvidedObjects"),
		structural.FieldOf[revision.ExclusionMode]("Exclusion"),
		structural.FieldOf[revision.MissingPolicy]("MissingPolicy"),
		structural.FieldOf[opt.Val[int]]("MaxTreeDepth"),
		structural.FieldOf[revision.ObjectPathMode]("PathMode"),
		structural.FieldOf[bool]("ReportOmitted"),
		structural.FieldOf[revision.ObjectReachabilityAccelerator]("Accelerator"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
	)
	structural.ExportedData[revision.ObjectAccelerationPlan](t,
		structural.FieldOf[bool]("PathsAvailable"),
		structural.FieldOf[bool]("UniqueIDs"),
		structural.FieldOf[func(context.Context, func(revision.ObjectWalkEntry) error) (revision.ObjectAccelerationReport, error)]("Run"),
	)
	structural.ExportedData[revision.FilterDecision](t,
		structural.FieldOf[bool]("Emit"),
		structural.FieldOf[bool]("MarkSeen"),
		structural.FieldOf[revision.SubtreeInterest]("Subtree"),
		structural.FieldOf[bool]("Omit"),
	)
	structural.ExportedData[revision.ObjectAccelerationRequest](t,
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[[]object.Commit]("SelectedCommits"),
		structural.FieldOf[revision.WalkDefinition]("Commits"),
		structural.FieldOf[[]revision.ExplicitRoot]("ExplicitRoots"),
		structural.FieldOf[revision.ObjectWalkOptions]("Options"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
		structural.FieldOf[[]revision.PromisedCut]("MissingCommitCuts"),
	)
	structural.ExportedData[revision.LastModifiedEntry](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[bool]("Boundary"),
	)
	structural.ExportedData[revision.WalkOptions](t,
		structural.FieldOf[revision.WalkOrder]("Order"),
		structural.FieldOf[bool]("FirstParent"),
		structural.FieldOf[opt.Val[int64]]("MinTime"),
		structural.FieldOf[bool]("PruneMinTime"),
		structural.FieldOf[opt.Val[int64]]("MaxTime"),
		structural.FieldOf[int]("Skip"),
		structural.FieldOf[opt.Val[int]]("MaxCount"),
		structural.FieldOf[opt.Val[int]]("OldestCount"),
		structural.FieldOf[bool]("Reverse"),
		structural.FieldOf[bool]("Boundary"),
		structural.FieldOf[bool]("MaximalOnly"),
		structural.FieldOf[revision.NoWalkMode]("NoWalk"),
		structural.FieldOf[int]("MinParents"),
		structural.FieldOf[opt.Val[int]]("MaxParents"),
		structural.FieldOf[bool]("TrackSides"),
		structural.FieldOf[revision.SideFilter]("SideFilter"),
		structural.FieldOf[revision.PatchEquivalence]("PatchEquivalence"),
		structural.FieldOf[*revision.MessageFilter]("MessageFilter"),
		structural.FieldOf[revision.SelectionPredicate]("Predicate"),
		structural.FieldOf[diff.Selector]("PathSelector"),
		structural.FieldOf[revision.SimplificationMode]("Simplification"),
		structural.FieldOf[bool]("Sparse"),
		structural.FieldOf[bool]("RetainTreeSame"),
		structural.FieldOf[[]object.ID]("DecorationIDs"),
		structural.FieldOf[bool]("RewriteParents"),
		structural.FieldOf[bool]("FullDiff"),
		structural.FieldOf[bool]("ShowPulls"),
		structural.FieldOf[bool]("RemoveEmpty"),
		structural.FieldOf[*revision.FollowOptions]("Follow"),
		structural.FieldOf[bool]("AncestryPath"),
		structural.FieldOf[[]object.Commit]("AncestryAnchors"),
	)
	structural.ExportedData[revision.WalkEntry](t,
		structural.FieldOf[object.Commit]("Commit"),
		structural.FieldOf[[]object.Commit]("Parents"),
		structural.FieldOf[[]object.Commit]("OriginalParents"),
		structural.FieldOf[bool]("Boundary"),
		structural.FieldOf[bool]("TreeSame"),
		structural.FieldOf[revision.SymmetricSide]("Side"),
		structural.FieldOf[bool]("PatchEquivalent"),
		structural.FieldOf[string]("FollowedPath"),
		structural.FieldOf[string]("FollowSourcePath"),
		structural.FieldOf[*revision.ReflogWalkInfo]("Reflog"),
	)

	assertComparableType[revision.ExpandParentsOptions]()
	structural.ExportedData[revision.ExpandParentsOptions](t,
		structural.FieldOf[bool]("Started"),
		structural.FieldOf[bool]("Excluded"),
		structural.FieldOf[bool]("FirstParentOnly"),
		structural.FieldOf[bool]("CheckCycles"),
	)
	structural.FunctionSignature[func() revision.ExpandParentsOptions](t, revision.DefaultExpandParentsOptions)
	structural.FunctionSignature[func(context.Context, object.Commit) ([]object.Commit, error)](t, revision.StoredParents)
	structural.FunctionSignature[func() *revision.GraphTracker](t, revision.NewGraphTracker)
	structural.FunctionSignature[func(context.Context, ...object.Commit) error](t, (*revision.GraphTracker)(nil).InspectCommits)
	structural.FunctionSignature[func(context.Context, object.Commit, revision.ExpandParentsOptions) ([]object.Commit, bool, error)](t, (*revision.GraphTracker)(nil).ExpandParents)
	structural.FunctionSignature[func(context.Context, object.Commit, bool, bool) (bool, error)](t, (*revision.GraphTracker)(nil).ProbePresent)
	structural.FunctionSignature[func(context.Context, object.Commit, bool, bool) (int64, bool, error)](t, (*revision.GraphTracker)(nil).CommitterTime)
	structural.FunctionSignature[func(context.Context, object.Commit, object.ID, string) (bool, error)](t, (*revision.GraphTracker)(nil).MayContainChangedPathFirstParent)
	structural.FunctionSignature[func(bool) *revision.AncestorSet](t, (*revision.GraphTracker)(nil).NewAncestorSet)
	structural.FunctionSignature[func(context.Context, ...object.Commit) error](t, (*revision.AncestorSet)(nil).Add)
	structural.FunctionSignature[func(context.Context, object.Commit) (bool, error)](t, (*revision.AncestorSet)(nil).Contains)
	structural.FunctionSignature[func() bool](t, (*revision.GraphTracker)(nil).Shallow)
	structural.FunctionSignature[func() []revision.PromisedCut](t, (*revision.GraphTracker)(nil).PromisedCuts)

	var _ shallow.ParentOverrideSource
	var _ shallow.ActiveSource
	var _ revision.GraphAccelerator
	var _ revision.PreWalkObjectAccelerator
	var _ revision.FollowPathProvider
}

// TestCommitGraphStructuralContracts proves the Tier 1 revision/commitgraph
// codec/engine and Tier 2 stores/object/commitgraph directory store brick
// capability-symmetric signatures, narrow accelerator/source seams, diagnostic
// record-inspection surfaces, and plain-value option/result structs.
func TestCommitGraphStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-commit-graph-inputs",
		"REQ-commit-graph-record-access",
		"REQ-commit-graph-record-input",
		"REQ-commit-graph-expire-inputs",
		"REQ-commit-graph-config",
		"REQ-replace-accelerator",
		"REQ-replace-graph-write",
	)

	assertComparableType[commitgraph.ChangedPathsMode]()
	assertComparableType[commitgraph.BloomHashVersion]()
	assertComparableType[commitgraph.BloomSettings]()
	assertComparableType[commitgraph.BloomAnswer]()
	assertComparableType[commitgraph.ChunkSpan]()
	assertComparableType[commitgraph.UndecodableRegion]()
	assertComparableType[commitgraph.TrustMode]()
	assertComparableType[commitgraph.DamagePolicy]()
	assertComparableType[commitgraph.SelectionMode]()
	assertComparableType[commitgraph.SplitMode]()
	assertComparableType[commitgraph.SplitLayerInfo]()
	assertComparableType[commitgraph.FindingKind]()
	assertComparableType[commitgraph.Finding]()
	assertComparableType[commitgraph.VerifyOptions]()
	assertComparableType[objcommitgraph.ExpireOptions]()
	assertComparableType[gitdir.CommitGraphOptions]()
	assertComparableType[repo.CommitGraphConfig]()
	assertComparableType[repo.CommitGraphOverrides]()

	structural.Implements[commitgraph.Graph](t, (*commitgraph.File)(nil))
	structural.Implements[commitgraph.Graph](t, (*commitgraph.Chain)(nil))
	structural.Implements[commitgraph.Source](t, (*commitgraph.File)(nil))
	structural.Implements[commitgraph.Source](t, (*commitgraph.Chain)(nil))
	structural.Implements[commitgraph.Source](t, (commitgraph.SourceFunc)(nil))
	structural.Implements[commitgraph.Source](t, (*objcommitgraph.Store)(nil))
	structural.Implements[commitgraph.LayerLoader](t, (commitgraph.LayerLoaderFunc)(nil))

	structural.Implements[object.Formatter](t, (*commitgraph.Reader)(nil))
	structural.Implements[object.Reader](t, (*commitgraph.Reader)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*commitgraph.Reader)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*commitgraph.Reader)(nil))
	structural.Implements[revision.GraphAccelerator](t, (*commitgraph.Reader)(nil))

	structural.Implements[object.Formatter](t, (*objcommitgraph.Store)(nil))
	structural.Implements[object.Reader](t, (*objcommitgraph.Store)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*objcommitgraph.Store)(nil))
	structural.Implements[object.CapabilityInterceptor](t, (*objcommitgraph.Store)(nil))
	structural.Implements[revision.GraphAccelerator](t, (*objcommitgraph.Store)(nil))
	structural.Implements[objcommitgraph.CommitGraphWriter](t, (*objcommitgraph.Store)(nil))
	structural.Implements[objcommitgraph.CommitGraphWriter](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[io.Closer](t, (*objcommitgraph.Store)(nil))

	structural.FunctionSignature[func(object.Format, []byte) (*commitgraph.File, error)](t, commitgraph.OpenFile)
	structural.FunctionSignature[func(object.Format, []byte, string) (*commitgraph.File, error)](t, commitgraph.OpenFileAt)
	structural.FunctionSignature[func([]byte) commitgraph.InspectionReport](t, commitgraph.InspectBytes)
	structural.FunctionSignature[func(object.Format, []byte, string) ([]object.ID, error)](t, commitgraph.ParseChainFile)
	structural.FunctionSignature[func(object.Format, []object.ID) ([]byte, error)](t, commitgraph.FormatChainFile)
	structural.FunctionSignature[func(object.Format, []commitgraph.LayerInput) (*commitgraph.Chain, error)](t, commitgraph.OpenChain)
	structural.FunctionSignature[func(object.Reader) object.Reader](t, commitgraph.UnwrapAuthoritativeReader)
	structural.FunctionSignature[func(object.Reader, commitgraph.Source, commitgraph.ReaderOptions) (*commitgraph.Reader, error)](t, commitgraph.WrapReader)
	structural.FunctionSignature[func(context.Context, reference.Scanner, object.Reader) ([]object.ID, error)](t, commitgraph.CollectReachableTips)
	structural.FunctionSignature[func(context.Context, object.Reader, commitgraph.Source, commitgraph.WriteOptions) (commitgraph.BuildResult, error)](t, commitgraph.Build)
	structural.FunctionSignature[func(context.Context, object.Reader, []commitgraph.LayerInput, commitgraph.WriteOptions) (commitgraph.SplitBuildResult, error)](t, commitgraph.BuildSplit)
	structural.FunctionSignature[func(object.Format, []byte, string) ([]commitgraph.Finding, *commitgraph.File, error)](t, commitgraph.VerifyBytes)
	structural.FunctionSignature[func(context.Context, object.Format, []byte, string, object.Reader, commitgraph.VerifyOptions) (commitgraph.VerifyReport, error)](t, commitgraph.VerifyBytesAgainstObjects)
	structural.FunctionSignature[func(context.Context, object.Format, []byte, string, commitgraph.LayerLoader, commitgraph.VerifyOptions) (commitgraph.VerifyReport, *commitgraph.Chain, error)](t, commitgraph.VerifyChainBytes)
	structural.FunctionSignature[func(context.Context, object.Format, []byte, string, commitgraph.LayerLoader, object.Reader, commitgraph.VerifyOptions) (commitgraph.VerifyReport, error)](t, commitgraph.VerifyChainBytesAgainstObjects)
	structural.FunctionSignature[func(context.Context, commitgraph.Source, object.Reader, commitgraph.VerifyOptions) (commitgraph.VerifyReport, error)](t, commitgraph.VerifyAgainstObjects)

	structural.FunctionSignature[func(context.Context, filetree.Reader, string, object.Format) (*commitgraph.File, error)](t, objcommitgraph.OpenFile)
	structural.FunctionSignature[func(context.Context, string, []string, object.Format, object.Reader, shallow.Source, objcommitgraph.Options) (*objcommitgraph.Store, error)](t, objcommitgraph.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, []filetree.Reader, object.Format, object.Reader, shallow.Source, objcommitgraph.Options) (*objcommitgraph.Store, error)](t, objcommitgraph.OpenTree)
	structural.FunctionSignature[func(context.Context, object.Format, objcommitgraph.WriteOptions) error](t, objcommitgraph.PreflightWrite)
	structural.FunctionSignature[func(*objcommitgraph.Store, context.Context, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error)](t, (*objcommitgraph.Store).Write)
	structural.FunctionSignature[func(*objcommitgraph.Store, context.Context, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error)](t, (*objcommitgraph.Store).WriteCommitGraph)
	structural.FunctionSignature[func(*objcommitgraph.Store, context.Context, objcommitgraph.ExpireOptions) (objcommitgraph.ExpireSummary, error)](t, (*objcommitgraph.Store).Expire)
	structural.FunctionSignature[func(*objcommitgraph.Store, context.Context, commitgraph.VerifyOptions) (commitgraph.VerifyReport, error)](t, (*objcommitgraph.Store).Verify)
	structural.FunctionSignature[func(*objcommitgraph.Store)](t, (*objcommitgraph.Store).InvalidateCache)
	structural.FunctionSignature[func(*objcommitgraph.Store, context.Context) error](t, (*objcommitgraph.Store).Refresh)

	assertExportedStructWithMethods[commitgraph.ChunkSpan](t,
		[]string{"Name"},
		structural.FieldOf[uint32]("ID"),
		structural.FieldOf[uint64]("Offset"),
		structural.FieldOf[uint64]("Length"),
	)
	structural.ExportedData[commitgraph.CommitRecord](t,
		structural.FieldOf[uint32]("LocalPosition"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[object.ID]("TreeID"),
		structural.FieldOf[[]uint32]("ParentPositions"),
		structural.FieldOf[uint64]("RawCommitterTime"),
		structural.FieldOf[uint32]("TopologicalLevel"),
		structural.FieldOf[uint64]("CorrectedDate"),
		structural.FieldOf[bool]("HasCorrectedDate"),
	)
	structural.ExportedData[commitgraph.InspectedCommitRecord](t,
		structural.FieldOf[uint32]("LocalPosition"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[object.ID]("TreeID"),
		structural.FieldOf[[]uint32]("ParentPositions"),
		structural.FieldOf[bool]("ParentsValid"),
		structural.FieldOf[uint64]("RawCommitterTime"),
		structural.FieldOf[uint32]("TopologicalLevel"),
		structural.FieldOf[uint64]("GenerationOffset"),
		structural.FieldOf[uint64]("CorrectedDate"),
		structural.FieldOf[bool]("HasGenerationOffset"),
		structural.FieldOf[bool]("GenerationValid"),
		structural.FieldOf[[]byte]("BloomFilter"),
		structural.FieldOf[bool]("HasBloomFilter"),
	)
	structural.ExportedData[commitgraph.InspectionReport](t,
		structural.FieldOf[uint8]("Version"),
		structural.FieldOf[uint8]("HashVersionByte"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[uint8]("DeclaredChunks"),
		structural.FieldOf[uint8]("DeclaredBaseGraphs"),
		structural.FieldOf[object.ID]("ClaimedChecksum"),
		structural.FieldOf[object.ID]("ComputedChecksum"),
		structural.FieldOf[bool]("ChecksumValid"),
		structural.FieldOf[[]commitgraph.ChunkSpan]("Chunks"),
		structural.FieldOf[[]object.ID]("BaseChecksums"),
		structural.FieldOf[commitgraph.BloomSettings]("BloomSettings"),
		structural.FieldOf[bool]("HasBloomSettings"),
		structural.FieldOf[[]commitgraph.InspectedCommitRecord]("Records"),
		structural.FieldOf[[]commitgraph.UndecodableRegion]("UndecodableRegions"),
		structural.FieldOf[[]commitgraph.Finding]("Diagnostics"),
	)
	assertExportedStructWithMethods[commitgraph.VerifyReport](t,
		[]string{"Clean"},
		structural.FieldOf[bool]("Absent"),
		structural.FieldOf[[]string]("ExaminedLayers"),
		structural.FieldOf[[]string]("UnexaminedLayers"),
		structural.FieldOf[[]commitgraph.Finding]("Findings"),
	)
	structural.ExportedData[commitgraph.ReaderOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[shallow.Source]("Shallow"),
		structural.FieldOf[commitgraph.TrustMode]("Trust"),
		structural.FieldOf[commitgraph.DamagePolicy]("Damage"),
		structural.FieldOf[bool]("DisableGenerations"),
		structural.FieldOf[bool]("DisableCorrectedDate"),
		structural.FieldOf[bool]("DisableBloom"),
		structural.FieldOf[commitgraph.BloomHashVersion]("BloomVersion"),
	)
	structural.ExportedData[commitgraph.WriteOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[commitgraph.SelectionMode]("Selection"),
		structural.FieldOf[[]object.ID]("Commits"),
		structural.FieldOf[bool]("Append"),
		structural.FieldOf[bool]("OrderByInput"),
		structural.FieldOf[shallow.Source]("Shallow"),
		structural.FieldOf[commitgraph.SplitMode]("Split"),
		structural.FieldOf[int]("SizeMultiple"),
		structural.FieldOf[int]("MaxCommits"),
		structural.FieldOf[commitgraph.ChangedPathsMode]("ChangedPaths"),
		structural.FieldOf[commitgraph.BloomHashVersion]("BloomHashVersion"),
		structural.FieldOf[uint32]("BloomNumHashes"),
		structural.FieldOf[uint32]("BloomBitsPerEntry"),
		structural.FieldOf[int]("MaxNewFilters"),
		structural.FieldOf[bool]("DisableGenerationData"),
		structural.FieldOf[string]("Location"),
	)

	assertExportedOptionsWithValidate[objcommitgraph.Options](t,
		structural.FieldOf[commitgraph.TrustMode]("Trust"),
		structural.FieldOf[commitgraph.DamagePolicy]("Damage"),
		structural.FieldOf[commitgraph.BloomHashVersion]("BloomVersion"),
		structural.FieldOf[bool]("DisableBloom"),
		structural.FieldOf[bool]("DisableGenerations"),
		structural.FieldOf[bool]("DisableCorrectedDate"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[bool]("CreateParents"),
		structural.FieldOf[int]("CompanionPID"),
		structural.FieldOf[object.Clock]("Clock"),
		structural.FieldOf[bool]("DeferInitialDiscovery"),
	)
	assertExportedOptionsWithValidate[objcommitgraph.WriteOptions](t,
		structural.FieldOf[commitgraph.SelectionMode]("Selection"),
		structural.FieldOf[[]object.ID]("Commits"),
		structural.FieldOf[[]string]("PackIndexes"),
		structural.FieldOf[bool]("Append"),
		structural.FieldOf[bool]("OrderByInput"),
		structural.FieldOf[commitgraph.SplitMode]("Split"),
		structural.FieldOf[int]("SizeMultiple"),
		structural.FieldOf[int]("MaxCommits"),
		structural.FieldOf[commitgraph.ChangedPathsMode]("ChangedPaths"),
		structural.FieldOf[commitgraph.BloomHashVersion]("BloomHashVersion"),
		structural.FieldOf[uint32]("BloomNumHashes"),
		structural.FieldOf[uint32]("BloomBitsPerEntry"),
		structural.FieldOf[int]("MaxNewFilters"),
		structural.FieldOf[bool]("DisableGenerationData"),
		structural.FieldOf[bool]("IgnoreExisting"),
	)
	structural.ExportedData[objcommitgraph.UpdateSummary](t,
		structural.FieldOf[[]string]("Written"),
		structural.FieldOf[[]string]("Touched"),
		structural.FieldOf[[]string]("LeftForExpiry"),
		structural.FieldOf[[]string]("Removed"),
	)
	structural.ExportedData[objcommitgraph.WriteResult](t,
		structural.FieldOf[bool]("NoOp"),
		structural.FieldOf[bool]("ShallowNoOp"),
		structural.FieldOf[bool]("EmptyNoOp"),
		structural.FieldOf[*commitgraph.File]("File"),
		structural.FieldOf[*commitgraph.Chain]("Chain"),
		structural.FieldOf[[]object.ID]("CoveredCommits"),
		structural.FieldOf[objcommitgraph.UpdateSummary]("Summary"),
	)
	structural.ExportedData[objcommitgraph.ExpireOptions](t,
		structural.FieldOf[time.Time]("ExpireBefore"),
	)
	structural.ExportedData[objcommitgraph.ExpireSummary](t,
		structural.FieldOf[[]string]("Removed"),
		structural.FieldOf[string]("Uncertain"),
		structural.FieldOf[[]string]("Unapplied"),
	)

	structural.FunctionSignature[func() gitdir.CommitGraphOptions](t, gitdir.DefaultCommitGraphOptions)
	assertExportedOptionsWithValidate[gitdir.CommitGraphOptions](t,
		structural.FieldOf[commitgraph.TrustMode]("Trust"),
		structural.FieldOf[commitgraph.DamagePolicy]("Damage"),
		structural.FieldOf[commitgraph.BloomHashVersion]("BloomVersion"),
		structural.FieldOf[bool]("DisableBloom"),
		structural.FieldOf[bool]("DisableGenerations"),
		structural.FieldOf[bool]("DisableCorrectedDate"),
	)
	structural.FunctionSignature[func(*gitdir.ObjectStore) *objcommitgraph.Store](t, (*gitdir.ObjectStore).CommitGraphStore)
	structural.FunctionSignature[func(*gitdir.ObjectStore, context.Context, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error)](t, (*gitdir.ObjectStore).WriteCommitGraph)
	structural.FunctionSignature[func(*gitdir.ObjectStore, context.Context, commitgraph.VerifyOptions) (commitgraph.VerifyReport, error)](t, (*gitdir.ObjectStore).VerifyCommitGraph)
	structural.FunctionSignature[func(*gitdir.ObjectStore, context.Context, objcommitgraph.ExpireOptions) (objcommitgraph.ExpireSummary, error)](t, (*gitdir.ObjectStore).ExpireCommitGraph)
	structural.FunctionSignature[func(context.Context, *repository.Repository, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error)](t, gitdir.WriteRepositoryCommitGraph)

	structural.FunctionSignature[func() repo.CommitGraphConfig](t, repo.DefaultCommitGraphConfig)
	structural.FunctionSignature[func(*config.View) (repo.CommitGraphConfig, error)](t, repo.TranslateCommitGraphConfig)
	structural.FunctionSignature[func(*config.View, repo.CommitGraphOverrides) (repo.CommitGraphConfig, error)](t, repo.TranslateCommitGraphConfigWithOverrides)
	assertExportedStructWithMethods[repo.CommitGraphConfig](t,
		[]string{"ApplyToReaderOptions", "ApplyToWriteOptions", "DisableCorrectedDate", "DisableGenerationData"},
		structural.FieldOf[bool]("Enabled"),
		structural.FieldOf[bool]("GCWrite"),
		structural.FieldOf[bool]("FetchWrite"),
		structural.FieldOf[int]("GenerationVersion"),
		structural.FieldOf[commitgraph.ChangedPathsMode]("ChangedPaths"),
		structural.FieldOf[commitgraph.BloomHashVersion]("ReadBloomVersion"),
		structural.FieldOf[bool]("DisableReadBloom"),
		structural.FieldOf[commitgraph.BloomHashVersion]("WriteBloomVersion"),
		structural.FieldOf[int]("MaxNewFilters"),
	)
	structural.ExportedData[repo.CommitGraphOverrides](t,
		structural.FieldOf[opt.Toggle]("Enabled"),
		structural.FieldOf[opt.Toggle]("GCWrite"),
		structural.FieldOf[opt.Toggle]("FetchWrite"),
		structural.FieldOf[opt.Val[int]]("GenerationVersion"),
		structural.FieldOf[opt.Val[commitgraph.ChangedPathsMode]]("ChangedPaths"),
		structural.FieldOf[opt.Val[commitgraph.BloomHashVersion]]("ReadBloomVersion"),
		structural.FieldOf[opt.Toggle]("DisableReadBloom"),
		structural.FieldOf[opt.Val[commitgraph.BloomHashVersion]]("WriteBloomVersion"),
		structural.FieldOf[opt.Val[int]]("MaxNewFilters"),
	)
}

// TestBitmapStructuralContracts proves the Tier 1 object/midx BTMP/RIDX and
// revision/bitmap codecs/engines and Tier 2 stores/object/pack and
// stores/object/midx bitmap sidecar surfaces: capability-symmetric signatures,
// narrow accelerator/source seams, diagnostic inspection records, and
// plain-value option/result structs.
func TestBitmapStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-bitmap-inputs",
		"REQ-bitmap-native-records",
		"REQ-bitmap-record-inspection",
		"REQ-bitmap-pseudo-inputs",
		"REQ-bitmap-pseudo-config",
		"REQ-bitmap-preferred-tips",
		"REQ-bitmap-boundary-traversal",
		"REQ-bitmap-sections-config",
		"REQ-bitmap-walk-eligibility",
	)

	assertComparableType[midx.BitmappedPackSpan]()
	assertComparableType[bitmap.TrustMode]()
	assertComparableType[bitmap.DamagePolicy]()
	assertComparableType[bitmap.TargetKind]()
	assertComparableType[bitmap.SelectionMode]()
	assertComparableType[bitmap.FindingKind]()
	assertComparableType[bitmap.UndecodableRegion]()
	assertComparableType[bitmap.LookupRow]()
	assertComparableType[bitmap.LayerPositionInfo]()
	assertComparableType[bitmap.CommitCandidate]()
	assertComparableType[bitmap.PseudoMergeGroup]()
	assertComparableType[bitmap.ReferenceTip]()
	assertComparableType[bitmap.ReaderOptions]()
	assertComparableType[objpack.BitmapOpenOptions]()
	assertComparableType[objpack.BitmapVerifyOptions]()
	assertComparableType[objmidx.BitmapOpenOptions]()
	assertComparableType[objmidx.BitmapVerifyOptions]()
	assertComparableType[gitdir.BitmapOptions]()
	assertComparableType[repo.BitmapReadConfig]()
	assertComparableType[repo.BitmapConfigNotice]()

	structural.Implements[bitmap.CommitSelector](t, (bitmap.CommitSelectorFunc)(nil))
	structural.Implements[bitmap.Source](t, (*bitmap.File)(nil))
	structural.Implements[bitmap.Source](t, (*bitmap.Family)(nil))
	structural.Implements[bitmap.Source](t, (bitmap.SourceFunc)(nil))
	structural.Implements[bitmap.Source](t, (*objpack.Packfile)(nil))
	structural.Implements[bitmap.Source](t, (*objmidx.Store)(nil))

	structural.Implements[object.Formatter](t, (*bitmap.File)(nil))
	structural.Implements[object.Formatter](t, (*bitmap.Family)(nil))
	structural.Implements[object.Formatter](t, (*bitmap.Accelerator)(nil))
	structural.Implements[object.Formatter](t, (*bitmap.Reader)(nil))
	structural.Implements[object.Formatter](t, (*objpack.Packfile)(nil))
	structural.Implements[object.Reader](t, (*bitmap.Reader)(nil))
	structural.Implements[object.StoreUnwrapper](t, (*bitmap.Reader)(nil))
	structural.Implements[revision.ObjectReachabilityAccelerator](t, (*bitmap.Accelerator)(nil))
	structural.Implements[revision.ObjectReachabilityAccelerator](t, (*bitmap.Reader)(nil))
	structural.Implements[revision.PreWalkObjectAccelerator](t, (*bitmap.Accelerator)(nil))
	structural.Implements[revision.PreWalkObjectAccelerator](t, (*bitmap.Reader)(nil))
	structural.Implements[bitmap.ReachabilityProvider](t, (*bitmap.Accelerator)(nil))
	structural.Implements[bitmap.ReachabilityProvider](t, (*bitmap.Reader)(nil))
	assertComparableType[bitmap.UncoveredObject]()
	structural.ExportedData[bitmap.UncoveredObject](t,
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[object.Kind]("Kind"),
	)
	structural.ExportedData[bitmap.ReachabilityRequest](t,
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[[]object.Commit]("Starts"),
		structural.FieldOf[[]object.Commit]("Excludes"),
		structural.FieldOf[[]revision.ExplicitRoot]("ExplicitRoots"),
		structural.FieldOf[revision.ObjectFilter]("Filter"),
		structural.FieldOf[bool]("FilterProvidedObjects"),
	)
	structural.ExportedData[bitmap.ReachabilityResult](t,
		structural.FieldOf[*bitmap.Family]("Family"),
		structural.FieldOf[*bitmap.WordSet]("Bits"),
		structural.FieldOf[[]bitmap.UncoveredObject]("Uncovered"),
	)
	structural.FunctionSignature[func(bitmap.ReachabilityRequest) error](t, bitmap.ValidateReachabilityRequest)
	structural.FunctionSignature[func(*bitmap.Accelerator, context.Context, bitmap.ReachabilityRequest) (bitmap.ReachabilityResult, bool, error)](t, (*bitmap.Accelerator).ComputeReachability)
	structural.FunctionSignature[func(*bitmap.Reader, context.Context, bitmap.ReachabilityRequest) (bitmap.ReachabilityResult, bool, error)](t, (*bitmap.Reader).ComputeReachability)
	structural.FunctionSignature[func(*bitmap.Family, object.Reader, func() bool)](t, (*bitmap.Family).BindInventoryReader)
	structural.FunctionSignature[func(*bitmap.Family, object.Reader) bool](t, (*bitmap.Family).IsInventoryBound)
	structural.FunctionSignature[func(*bitmap.PositionSpace) []string](t, (*bitmap.PositionSpace).ReferencedPackNames)
	structural.FunctionSignature[func(*bitmap.PositionSpace, []midx.PackHandle) bool](t, (*bitmap.PositionSpace).HasAllMIDXPacks)

	structural.FunctionSignature[func(*midx.Decoded) []midx.BitmappedPackSpan](t, (*midx.Decoded).BitmappedPacks)
	structural.FunctionSignature[func(*midx.Decoded, uint32) ([]uint32, error)](t, (*midx.Decoded).EmbeddedReverseOrder)
	structural.FunctionSignature[func(*midx.Decoded, uint32, []uint32) error](t, midx.ValidateReverseOrder)
	structural.FunctionSignature[func(*midx.Decoded, uint32, []uint32) error](t, midx.ValidateBitmappedPacks)
	structural.FunctionSignature[func(int, []midx.Entry, []uint32, uint32) ([]midx.BitmappedPackSpan, error)](t, midx.ComputeBitmappedPacks)
	structural.FunctionSignature[func([]midx.BitmappedPackSpan) []byte](t, midx.EncodeBitmappedPacks)
	structural.FunctionSignature[func([]uint32, uint32) ([]byte, error)](t, midx.EncodeEmbeddedReverseOrder)
	structural.FunctionSignature[func(object.Format, []byte, ...midx.ExtraChunk) ([]byte, object.ID, error)](t, midx.AppendChunks)

	structural.FunctionSignature[func(*bitmap.PositionSpace, []byte) (*bitmap.File, error)](t, bitmap.OpenFile)
	structural.FunctionSignature[func(*bitmap.PositionSpace, []byte, string) (*bitmap.File, error)](t, bitmap.OpenFileAt)
	structural.FunctionSignature[func(*bitmap.PositionSpace, int, []byte, string) (*bitmap.File, error)](t, bitmap.OpenLayerFileAt)
	structural.FunctionSignature[func(*bitmap.PositionSpace, [][]byte, []string) (*bitmap.Family, error)](t, bitmap.OpenChain)
	structural.FunctionSignature[func(object.Format, []byte, *bitmap.PositionSpace) bitmap.InspectionReport](t, bitmap.InspectBytes)
	structural.FunctionSignature[func(object.Format, []byte, *bitmap.PositionSpace, int) bitmap.InspectionReport](t, bitmap.InspectLayerBytes)
	structural.FunctionSignature[func(*pack.Index) (*bitmap.PositionSpace, error)](t, bitmap.NewPackPositionSpace)
	structural.FunctionSignature[func(*pack.Index, []byte) (*bitmap.PositionSpace, error)](t, bitmap.NewPackPositionSpaceWithReverse)
	structural.FunctionSignature[func(*midx.Decoded, []byte) (*bitmap.PositionSpace, error)](t, bitmap.NewMIDXPositionSpace)
	structural.FunctionSignature[func([]bitmap.MIDXLayerInput) (*bitmap.PositionSpace, error)](t, bitmap.NewMIDXChainPositionSpace)
	structural.FunctionSignature[func([]bitmap.CommitCandidate) []bitmap.CommitCandidate](t, bitmap.SelectCommits)
	structural.FunctionSignature[func(context.Context, string, string, string, string, string, regex.Compiler) (regex.Matcher, error)](t, bitmap.CompilePseudoMergePattern)
	structural.FunctionSignature[func(context.Context, []bitmap.PseudoMergeGroup, []bitmap.ResolvedRefCandidate, regex.Compiler) ([]bitmap.SelectedPseudoMerge, error)](t, bitmap.SelectPseudoMerges)
	structural.FunctionSignature[func(context.Context, object.Reader, *bitmap.PositionSpace, []object.ID) ([]bitmap.CommitCandidate, error)](t, bitmap.CollectTargetCandidates)
	structural.FunctionSignature[func(context.Context, string, object.Reader, object.Format, bitmap.WriteOptions) error](t, bitmap.PreflightWriteOptions)
	structural.FunctionSignature[func(context.Context, object.Reader, *bitmap.PositionSpace, bitmap.WriteOptions) (bitmap.BuildResult, error)](t, bitmap.Build)
	structural.FunctionSignature[func(bitmap.Source, bitmap.ReaderOptions) (*bitmap.Accelerator, error)](t, bitmap.NewAccelerator)
	structural.FunctionSignature[func(object.Reader, bitmap.Source, bitmap.ReaderOptions) (*bitmap.Reader, error)](t, bitmap.WrapReader)
	structural.FunctionSignature[func(*bitmap.PositionSpace, []byte, string) (bitmap.VerifyReport, error)](t, bitmap.VerifyBytes)
	structural.FunctionSignature[func(*bitmap.PositionSpace, int, []byte, string) (bitmap.VerifyReport, error)](t, bitmap.VerifyLayerBytes)
	structural.FunctionSignature[func(context.Context, *bitmap.PositionSpace, []byte, string, object.Reader) (bitmap.VerifyReport, error)](t, bitmap.VerifyBytesAgainstObjects)
	structural.FunctionSignature[func(*bitmap.PositionSpace, [][]byte, []string) (bitmap.VerifyReport, error)](t, bitmap.VerifyChainBytes)
	structural.FunctionSignature[func(context.Context, *bitmap.PositionSpace, [][]byte, []string, object.Reader) (bitmap.VerifyReport, error)](t, bitmap.VerifyChainBytesAgainstObjects)
	structural.FunctionSignature[func(context.Context, bitmap.Source, object.Reader) (bitmap.VerifyReport, error)](t, bitmap.VerifySets)

	structural.FunctionSignature[func(context.Context, filetree.Reader, string, object.Format, objpack.BitmapOpenOptions) (objpack.BitmapOpenResult, error)](t, objpack.OpenPackBitmapTree)
	structural.FunctionSignature[func(context.Context, object.Reader, filetree.Tree, string, object.Format, objpack.BitmapWriteOptions) (objpack.BitmapWriteResult, error)](t, objpack.WritePackBitmapTree)
	structural.FunctionSignature[func(context.Context, filetree.Reader, string, object.Format, object.Reader, objpack.BitmapVerifyOptions) (bitmap.VerifyReport, error)](t, objpack.VerifyPackBitmapTree)
	structural.FunctionSignature[func(*objpack.Packfile, context.Context, objpack.BitmapOpenOptions) (objpack.BitmapOpenResult, error)](t, (*objpack.Packfile).OpenBitmap)
	structural.FunctionSignature[func(*objpack.Packfile, context.Context, object.Reader, objpack.BitmapVerifyOptions) (bitmap.VerifyReport, error)](t, (*objpack.Packfile).VerifyBitmap)
	structural.FunctionSignature[func(*objpack.Store, context.Context, string, objpack.BitmapOpenOptions) (objpack.BitmapOpenResult, error)](t, (*objpack.Store).OpenPackBitmap)
	structural.FunctionSignature[func(*objpack.Store, context.Context, object.Reader, string, objpack.BitmapWriteOptions) (objpack.BitmapWriteResult, error)](t, (*objpack.Store).WritePackBitmap)
	structural.FunctionSignature[func(*objpack.Store, context.Context, string, object.Reader, objpack.BitmapVerifyOptions) (bitmap.VerifyReport, error)](t, (*objpack.Store).VerifyPackBitmap)

	structural.FunctionSignature[func(context.Context, filetree.Reader, string, object.Format, objmidx.BitmapOpenOptions) (objmidx.BitmapOpenResult, error)](t, objmidx.OpenMIDXBitmapTree)
	structural.FunctionSignature[func(context.Context, object.Reader, filetree.Tree, string, object.Format, objmidx.BitmapWriteOptions) (objmidx.BitmapWriteResult, error)](t, objmidx.WriteMIDXBitmapTree)
	structural.FunctionSignature[func(context.Context, filetree.Reader, string, object.Format, object.Reader, objmidx.BitmapVerifyOptions) (bitmap.VerifyReport, error)](t, objmidx.VerifyMIDXBitmapTree)
	structural.FunctionSignature[func(*objmidx.Store, context.Context, objmidx.BitmapOpenOptions) (objmidx.BitmapOpenResult, error)](t, (*objmidx.Store).OpenActiveBitmap)
	structural.FunctionSignature[func(*objmidx.Store, context.Context, object.Reader, objmidx.BitmapWriteOptions) (objmidx.BitmapWriteResult, error)](t, (*objmidx.Store).WriteActiveBitmap)
	structural.FunctionSignature[func(*objmidx.Store, context.Context, object.Reader, objmidx.BitmapVerifyOptions) (bitmap.VerifyReport, error)](t, (*objmidx.Store).VerifyActiveBitmap)

	structural.ExportedData[midx.BitmappedPackSpan](t,
		structural.FieldOf[uint32]("BitmapPos"),
		structural.FieldOf[uint32]("BitmapCount"),
	)
	structural.ExportedData[midx.ExtraChunk](t,
		structural.FieldOf[string]("ID"),
		structural.FieldOf[[]byte]("Data"),
	)
	structural.ExportedData[bitmap.OrdinaryEntry](t,
		structural.FieldOf[uint32]("EntryIndex"),
		structural.FieldOf[uint64]("Offset"),
		structural.FieldOf[uint32]("CommitIdxPos"),
		structural.FieldOf[uint32]("CommitBitPos"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[uint8]("XOROffset"),
		structural.FieldOf[uint8]("RawFlags"),
		structural.FieldOf[bool]("Reusable"),
		structural.FieldOf[*ewah.Bitmap]("Payload"),
	)
	structural.ExportedData[bitmap.LookupRow](t,
		structural.FieldOf[uint32]("CommitIdxPos"),
		structural.FieldOf[uint64]("Offset"),
		structural.FieldOf[uint32]("XORRow"),
	)
	structural.ExportedData[bitmap.PseudoMergePair](t,
		structural.FieldOf[uint32]("Index"),
		structural.FieldOf[uint64]("Offset"),
		structural.FieldOf[uint64]("CommitsOffset"),
		structural.FieldOf[uint64]("ObjectsOffset"),
		structural.FieldOf[*ewah.Bitmap]("Commits"),
		structural.FieldOf[*ewah.Bitmap]("Objects"),
	)
	structural.ExportedData[bitmap.PseudoMergeLookupRow](t,
		structural.FieldOf[uint32]("CommitBitPos"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[uint64]("RawOffsetWord"),
		structural.FieldOf[bool]("Extended"),
		structural.FieldOf[uint64]("ExtendedOffset"),
		structural.FieldOf[[]uint32]("PairIndices"),
	)
	structural.ExportedData[bitmap.InspectionReport](t,
		structural.FieldOf[string]("Signature"),
		structural.FieldOf[uint16]("Version"),
		structural.FieldOf[uint16]("Flags"),
		structural.FieldOf[uint32]("DeclaredEntryCount"),
		structural.FieldOf[object.ID]("TargetChecksum"),
		structural.FieldOf[object.ID]("ExpectedTargetChecksum"),
		structural.FieldOf[bool]("AssociationValid"),
		structural.FieldOf[object.ID]("ClaimedChecksum"),
		structural.FieldOf[object.ID]("ComputedChecksum"),
		structural.FieldOf[bool]("ChecksumValid"),
		structural.FieldOf[*ewah.Bitmap]("CommitsBitmap"),
		structural.FieldOf[*ewah.Bitmap]("TreesBitmap"),
		structural.FieldOf[*ewah.Bitmap]("BlobsBitmap"),
		structural.FieldOf[*ewah.Bitmap]("TagsBitmap"),
		structural.FieldOf[[]bitmap.OrdinaryEntry]("Entries"),
		structural.FieldOf[[]*ewah.Bitmap]("DecodedEntrySets"),
		structural.FieldOf[[]bitmap.LookupRow]("LookupRows"),
		structural.FieldOf[[]bitmap.PseudoMergePair]("PseudoMerges"),
		structural.FieldOf[[]bitmap.PseudoMergeLookupRow]("PseudoMergeLookupRows"),
		structural.FieldOf[[]uint32]("HashCache"),
		structural.FieldOf[bool]("ClosureUnvalidated"),
		structural.FieldOf[[]bitmap.UndecodableRegion]("UndecodableRegions"),
		structural.FieldOf[[]bitmap.Finding]("Diagnostics"),
	)
	assertExportedStructWithMethods[bitmap.VerifyReport](t,
		[]string{"Clean"},
		structural.FieldOf[bool]("Absent"),
		structural.FieldOf[[]string]("ExaminedFiles"),
		structural.FieldOf[[]bitmap.Finding]("Findings"),
	)
	structural.ExportedData[bitmap.ReaderOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[bitmap.TrustMode]("Trust"),
		structural.FieldOf[bitmap.DamagePolicy]("Damage"),
		structural.FieldOf[bool]("BoundaryTraversal"),
		structural.FieldOf[bool]("DisablePseudoMerge"),
	)
	structural.ExportedData[bitmap.PseudoMergeGroup](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[string]("Pattern"),
		structural.FieldOf[float64]("Decay"),
		structural.FieldOf[float64]("SampleRate"),
		structural.FieldOf[int64]("UnstableCutoff"),
		structural.FieldOf[int64]("StableCutoff"),
		structural.FieldOf[int]("MaxMerges"),
		structural.FieldOf[int]("StableSize"),
	)
	structural.ExportedData[bitmap.WriteOptions](t,
		structural.FieldOf[bitmap.SelectionMode]("Selection"),
		structural.FieldOf[bitmap.CommitSelector]("Selector"),
		structural.FieldOf[[]bitmap.CommitCandidate]("Candidates"),
		structural.FieldOf[[]object.ID]("SelectedCommits"),
		structural.FieldOf[[]object.ID]("PreferredCommits"),
		structural.FieldOf[[]object.ID]("ReusableCommits"),
		structural.FieldOf[int]("XORSearchWindow"),
		structural.FieldOf[bool]("WriteHashCache"),
		structural.FieldOf[bool]("WriteLookupTable"),
		structural.FieldOf[map[object.ID]uint32]("PathHashes"),
		structural.FieldOf[[]bitmap.PseudoMergeGroup]("PseudoMergeGroups"),
		structural.FieldOf[[]bitmap.ReferenceTip]("References"),
		structural.FieldOf[regex.Compiler]("RegexCompiler"),
		structural.FieldOf[*bitmap.Family]("BaseFamily"),
		structural.FieldOf[string]("Location"),
	)

	structural.ExportedData[objpack.BitmapOpenOptions](t,
		structural.FieldOf[bitmap.DamagePolicy]("Damage"),
		structural.FieldOf[bool]("ReadReverseIndex"),
		structural.FieldOf[bool]("IgnoreCorruptRev"),
	)
	structural.ExportedData[objpack.BitmapOpenResult](t,
		structural.FieldOf[bool]("Absent"),
		structural.FieldOf[bool]("Ignored"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[*bitmap.PositionSpace]("Space"),
		structural.FieldOf[*bitmap.File]("File"),
		structural.FieldOf[*bitmap.Family]("Family"),
	)
	assertExportedOptionsWithValidate[objpack.BitmapWriteOptions](t,
		structural.FieldOf[bitmap.WriteOptions]("Build"),
		structural.FieldOf[bool]("ScanTargetCommits"),
		structural.FieldOf[bool]("ReadReverseIndex"),
		structural.FieldOf[bool]("IgnoreCorruptRev"),
	)
	structural.ExportedData[objpack.BitmapUpdateSummary](t,
		structural.FieldOf[[]string]("Written"),
		structural.FieldOf[[]string]("Rewritten"),
		structural.FieldOf[[]string]("Superseded"),
		structural.FieldOf[[]string]("Removed"),
	)
	structural.ExportedData[objpack.BitmapWriteResult](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.ID]("Checksum"),
		structural.FieldOf[object.ID]("TargetChecksum"),
		structural.FieldOf[*bitmap.File]("File"),
		structural.FieldOf[*bitmap.Family]("Family"),
		structural.FieldOf[[]object.ID]("SelectedCommits"),
		structural.FieldOf[uint32]("PseudoMergeCount"),
		structural.FieldOf[objpack.BitmapUpdateSummary]("Summary"),
	)
	structural.ExportedData[objpack.BitmapVerifyOptions](t,
		structural.FieldOf[bool]("VerifyAgainstObjects"),
		structural.FieldOf[bool]("ReadReverseIndex"),
		structural.FieldOf[bool]("IgnoreCorruptRev"),
	)

	structural.ExportedData[objmidx.BitmapOpenOptions](t,
		structural.FieldOf[bitmap.DamagePolicy]("Damage"),
	)
	structural.ExportedData[objmidx.BitmapOpenResult](t,
		structural.FieldOf[bool]("Absent"),
		structural.FieldOf[bool]("Ignored"),
		structural.FieldOf[bool]("Incremental"),
		structural.FieldOf[[]string]("Paths"),
		structural.FieldOf[*bitmap.PositionSpace]("Space"),
		structural.FieldOf[*bitmap.Family]("Family"),
	)
	assertExportedOptionsWithValidate[objmidx.BitmapWriteOptions](t,
		structural.FieldOf[bitmap.WriteOptions]("Build"),
		structural.FieldOf[bool]("ScanTargetCommits"),
	)
	structural.ExportedData[objmidx.BitmapUpdateSummary](t,
		structural.FieldOf[[]string]("Written"),
		structural.FieldOf[[]string]("Rewritten"),
		structural.FieldOf[[]string]("Superseded"),
		structural.FieldOf[[]string]("Removed"),
	)
	structural.ExportedData[objmidx.BitmapWriteResult](t,
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.ID]("Checksum"),
		structural.FieldOf[object.ID]("TargetChecksum"),
		structural.FieldOf[bool]("Incremental"),
		structural.FieldOf[*bitmap.File]("File"),
		structural.FieldOf[*bitmap.Family]("Family"),
		structural.FieldOf[[]object.ID]("SelectedCommits"),
		structural.FieldOf[uint32]("PseudoMergeCount"),
		structural.FieldOf[objmidx.BitmapUpdateSummary]("Summary"),
	)
	structural.ExportedData[objmidx.BitmapVerifyOptions](t,
		structural.FieldOf[bool]("VerifyAgainstObjects"),
	)

	structural.FunctionSignature[func() gitdir.BitmapOptions](t, gitdir.DefaultBitmapOptions)
	assertExportedOptionsWithValidate[gitdir.BitmapOptions](t,
		structural.FieldOf[bitmap.TrustMode]("Trust"),
		structural.FieldOf[bitmap.DamagePolicy]("Damage"),
		structural.FieldOf[bool]("BoundaryTraversal"),
		structural.FieldOf[bool]("DisablePseudoMerge"),
	)

	structural.FunctionSignature[func() repo.BitmapReadConfig](t, repo.DefaultBitmapReadConfig)
	structural.FunctionSignature[func(*config.View) (repo.BitmapReadConfig, error)](t, repo.TranslateBitmapReadConfig)
	assertExportedStructWithMethods[repo.BitmapReadConfig](t,
		[]string{"ApplyToReaderOptions"},
		structural.FieldOf[bool]("UseBitmaps"),
		structural.FieldOf[bool]("BoundaryTraversal"),
	)
	structural.ExportedData[repo.BitmapConfigNotice](t,
		structural.FieldOf[config.Key]("Key"),
		structural.FieldOf[config.Origin]("Origin"),
		structural.FieldOf[string]("Group"),
		structural.FieldOf[string]("Field"),
		structural.FieldOf[string]("Value"),
		structural.FieldOf[string]("Detail"),
	)
	structural.FunctionSignature[func() repo.BitmapConfig](t, repo.DefaultBitmapConfig)
	structural.FunctionSignature[func(*config.View, time.Time, regex.Compiler) (repo.BitmapConfig, []repo.BitmapConfigNotice, error)](t, repo.TranslateBitmapConfig)
	assertExportedStructWithMethods[repo.BitmapConfig](t,
		[]string{"ApplyToReaderOptions", "ApplyToWriteOptions"},
		structural.FieldOf[bool]("UseBitmaps"),
		structural.FieldOf[bool]("BoundaryTraversal"),
		structural.FieldOf[bool]("WriteHashCache"),
		structural.FieldOf[bool]("WriteLookupTable"),
		structural.FieldOf[bool]("WriteBitmaps"),
		structural.FieldOf[bool]("HasWriteBitmaps"),
		structural.FieldOf[*config.Origin]("WriteBitmapsOrigin"),
		structural.FieldOf[[]string]("PreferBitmapTips"),
		structural.FieldOf[[]bitmap.PseudoMergeGroup]("PseudoMergeGroups"),
	)
	structural.FunctionSignature[func(context.Context, object.Reader, []bitmap.ReferenceTip, []string) ([]object.ID, error)](t, repo.ResolvePreferredBitmapCommits)
	structural.FunctionSignature[func(context.Context, object.Reader, []bitmap.CommitCandidate, []bitmap.ReferenceTip, []string) ([]bitmap.CommitCandidate, error)](t, repo.MarkPreferredBitmapCandidates)
}

// TestDescribeStructuralContracts proves the Tier 1 revision/describe commit and
// blob description engine and config/repo describe option translator:
// capability-symmetric signatures, narrow StatusProbe and ReferenceView seams,
// zero index/worktree coupling, and plain-value option/result structs.
func TestDescribeStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-describe-inputs",
		"REQ-describe-config",
	)

	structural.NoImport(t, mod+"/revision/describe", mod+"/index", mod+"/index/...", mod+"/worktree", mod+"/worktree/...")

	assertComparableType[describe.CannotDescribeReason]()
	assertComparableType[describe.NameScope]()
	assertComparableType[describe.CandidatePriority]()
	assertComparableType[describe.CandidateMatch]()
	var _ string = (describe.InvalidOptionsError{}).Value

	structural.Implements[describe.StatusProbe](t, (describe.StatusProbeFunc)(nil))
	structural.Implements[reference.Scanner](t, describe.SliceScanner(nil))
	structural.Implements[describe.ReferenceView](t, describe.SliceScanner(nil))
	structural.Implements[describe.ReferenceView](t, (*refmem.Store)(nil))
	structural.Implements[describe.ReferenceView](t, (*reffiles.Store)(nil))
	structural.Implements[describe.ReferenceView](t, (*refreftable.Store)(nil))
	structural.Implements[describe.ReferenceView](t, (*gitdir.ReferenceStore)(nil))

	structural.FunctionSignature[func([]reference.Ref) describe.ReferenceView](t, describe.SliceScanner)
	structural.FunctionSignature[func(pattern.GlobCompiler, ...string) ([]pattern.Matcher, error)](t, describe.CompilePatterns)
	structural.FunctionSignature[func() describe.Options](t, describe.DefaultOptions)
	structural.FunctionSignature[func(describe.Options) error](t, describe.ValidateOptions)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Scanner, object.Commit, describe.Options) (describe.Result, error)](t, describe.Describe)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Scanner, object.Commit, object.Blob, describe.Options) (describe.BlobResult, error)](t, describe.Blob)
	structural.FunctionSignature[func(context.Context, object.Reader, describe.ReferenceView, object.Blob, describe.Options) (describe.BlobResult, error)](t, describe.BlobFromHEAD)
	structural.FunctionSignature[func(int) int](t, repo.ClampDescribeCandidates)
	structural.FunctionSignature[func(*config.View, object.PrefixResolver, uint64, object.Format) (describe.Options, *config.Origin, error)](t, repo.TranslateDescribeOptions)
	structural.FunctionSignature[func(describe.Options, object.PrefixResolver, uint64, object.Format, int) (describe.Options, error)](t, repo.ApplyExplicitDescribeAbbrev)

	structural.ExportedData[describe.Options](t,
		structural.FieldOf[describe.NameScope]("Scope"),
		structural.FieldOf[[]pattern.Matcher]("Include"),
		structural.FieldOf[[]pattern.Matcher]("Exclude"),
		structural.FieldOf[bool]("AllowCustomRefNamespaces"),
		structural.FieldOf[int]("MaxCandidates"),
		structural.FieldOf[bool]("FirstParent"),
		structural.FieldOf[bool]("Long"),
		structural.FieldOf[bool]("Fallback"),
		structural.FieldOf[bool]("SuppressSuffix"),
		structural.FieldOf[object.IDAbbreviator]("Abbreviator"),
		structural.FieldOf[describe.StatusProbe]("StatusProbe"),
		structural.FieldOf[string]("DirtySuffix"),
		structural.FieldOf[bool]("CheckBroken"),
		structural.FieldOf[string]("BrokenSuffix"),
	)
	structural.ExportedData[describe.CandidateMatch](t,
		structural.FieldOf[reference.Name]("RefName"),
		structural.FieldOf[string]("DisplayName"),
		structural.FieldOf[string]("EmbeddedTagName"),
		structural.FieldOf[object.ID]("TagID"),
		structural.FieldOf[object.ID]("ImmediateTargetID"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[describe.CandidatePriority]("Priority"),
		structural.FieldOf[bool]("TagNameMismatch"),
		structural.FieldOf[int]("Depth"),
		structural.FieldOf[int]("DiscoveryOrder"),
	)
	structural.ExportedData[describe.Result](t,
		structural.FieldOf[string]("Identifier"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[string]("AbbreviatedID"),
		structural.FieldOf[*describe.CandidateMatch]("Match"),
		structural.FieldOf[int]("Distance"),
		structural.FieldOf[bool]("FallbackUsed"),
		structural.FieldOf[[]describe.CandidateMatch]("Candidates"),
		structural.FieldOf[int]("VisitedCommits"),
		structural.FieldOf[object.ID]("StoppedAt"),
		structural.FieldOf[bool]("Dirty"),
		structural.FieldOf[bool]("Broken"),
		structural.FieldOf[error]("StatusErr"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
	structural.ExportedData[describe.BlobResult](t,
		structural.FieldOf[string]("Identifier"),
		structural.FieldOf[object.ID]("BlobID"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[describe.Result]("IntroducingCommit"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
}

// TestBisectStructuralContracts proves the Tier 1 revision/bisect pure
// candidate selection, weight/PRNG arithmetic, replayable log formatting, and
// virtual predicate-driven loop: capability-symmetric signatures, narrow
// TestPredicate seam, zero index/worktree/merge coupling, and plain-value
// state/option/result structs.
func TestBisectStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-bisect-inputs",
	)

	structural.NoImport(t, mod+"/revision/bisect", mod+"/index", mod+"/index/...", mod+"/worktree", mod+"/worktree/...", mod+"/merge/...")

	assertComparableType[bisect.Counts]()
	assertComparableType[bisect.Terms]()
	assertComparableType[bisect.ChoiceKind]()
	assertComparableType[bisect.ParentStatus]()
	assertComparableType[bisect.ParentVerdict]()
	assertComparableType[bisect.Verdict]()
	assertComparableType[bisect.Classification]()
	assertComparableType[bisect.LogKind]()
	assertComparableType[bisect.TestOutcome]()
	var _ string = (bisect.InvalidOptionsError{}).Value

	structural.Implements[bisect.TestPredicate](t, (bisect.TestPredicateFunc)(nil))

	structural.FunctionSignature[func(int) int](t, bisect.SkipAwayIndex)
	structural.FunctionSignature[func(int) int](t, bisect.EstimateSteps)
	structural.FunctionSignature[func(int, int, int) bisect.Counts](t, bisect.ComputeCounts)
	structural.FunctionSignature[func([]revision.WalkEntry, bool, bool) ([]bisect.Candidate, int)](t, bisect.ComputeCandidates)
	structural.FunctionSignature[func() bisect.Terms](t, bisect.DefaultTerms)
	structural.FunctionSignature[func() bisect.Terms](t, (bisect.Terms{}).Effective)
	structural.FunctionSignature[func() bisect.State](t, (bisect.State{}).Clone)
	structural.FunctionSignature[func() bisect.Options](t, bisect.DefaultOptions)
	structural.FunctionSignature[func(context.Context, object.Reader, bisect.State, bisect.Options) (bisect.Choice, error)](t, bisect.Choose)
	structural.FunctionSignature[func(context.Context, object.Reader, bisect.State, bisect.Options) ([]bisect.Candidate, bisect.Choice, error)](t, bisect.FindCandidates)
	structural.FunctionSignature[func(string) string](t, bisect.CommitSubject)
	structural.FunctionSignature[func(context.Context, object.Commit) (string, error)](t, bisect.ReadCommitSubject)
	structural.FunctionSignature[func([]bisect.LogRecord) []byte](t, bisect.FormatLog)
	structural.FunctionSignature[func(context.Context, object.Reader, bisect.State, bisect.Choice, bisect.Options) ([]bisect.LogRecord, error)](t, bisect.ChoiceLogRecords)
	structural.FunctionSignature[func(context.Context, object.Reader, bisect.State, []bisect.Classification, bisect.Options) (bisect.TransitionResult, error)](t, bisect.Classify)
	structural.FunctionSignature[func(context.Context, object.Reader, bisect.State, bisect.TestPredicate, bisect.Options) (bisect.RunResult, error)](t, bisect.Run)

	structural.ExportedData[bisect.Counts](t,
		structural.FieldOf[int]("Total"),
		structural.FieldOf[int]("ChosenWeight"),
		structural.FieldOf[int]("BestWeight"),
		structural.FieldOf[int]("GoodHalfCount"),
		structural.FieldOf[int]("BadHalfCount"),
		structural.FieldOf[int]("RemainingHalfCount"),
		structural.FieldOf[int]("EstimatedSteps"),
	)
	structural.ExportedData[bisect.Candidate](t,
		structural.FieldOf[object.Commit]("Commit"),
		structural.FieldOf[int]("Weight"),
		structural.FieldOf[int]("Distance"),
	)
	assertExportedStructWithMethods[bisect.Terms](t,
		[]string{"Effective"},
		structural.FieldOf[string]("Bad"),
		structural.FieldOf[string]("Good"),
	)
	assertExportedStructWithMethods[bisect.State](t,
		[]string{"Clone"},
		structural.FieldOf[object.ID]("Bad"),
		structural.FieldOf[[]object.ID]("Good"),
		structural.FieldOf[[]object.ID]("Skipped"),
		structural.FieldOf[object.ID]("ExpectedTest"),
		structural.FieldOf[bool]("AncestorsValidated"),
		structural.FieldOf[bool]("FirstParent"),
		structural.FieldOf[bisect.Terms]("Terms"),
	)
	structural.ExportedData[bisect.Options](t,
		structural.FieldOf[diff.Selector]("PathSelector"),
		structural.FieldOf[bool]("AllowEmptyGood"),
		structural.FieldOf[bool]("AllowPromisorFetch"),
		structural.FieldOf[bool]("RecordLog"),
	)
	structural.ExportedData[bisect.ParentVerdict](t,
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[bisect.ParentStatus]("Status"),
	)
	structural.ExportedData[bisect.SkippedBaseNotice](t,
		structural.FieldOf[object.ID]("Base"),
		structural.FieldOf[object.ID]("Bad"),
		structural.FieldOf[[]object.ID]("Good"),
	)
	structural.ExportedData[bisect.Choice](t,
		structural.FieldOf[bisect.ChoiceKind]("Kind"),
		structural.FieldOf[object.Commit]("Candidate"),
		structural.FieldOf[bisect.Counts]("Counts"),
		structural.FieldOf[[]object.ID]("Tried"),
		structural.FieldOf[[]bisect.ParentVerdict]("ParentVerdicts"),
		structural.FieldOf[[]bisect.SkippedBaseNotice]("SkippedBases"),
		structural.FieldOf[bool]("AncestorsValidated"),
		structural.FieldOf[bool]("MissingBad"),
		structural.FieldOf[bool]("MissingGood"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
	structural.ExportedData[bisect.Classification](t,
		structural.FieldOf[bisect.Verdict]("Verdict"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[string]("Operand"),
	)
	structural.ExportedData[bisect.LogRecord](t,
		structural.FieldOf[bisect.LogKind]("Kind"),
		structural.FieldOf[[]string]("Args"),
		structural.FieldOf[string]("Term"),
		structural.FieldOf[string]("GoodTerm"),
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[string]("Operand"),
		structural.FieldOf[string]("Subject"),
		structural.FieldOf[bool]("MissingBad"),
		structural.FieldOf[bool]("MissingGood"),
		structural.FieldOf[int]("GoodCount"),
	)
	structural.ExportedData[bisect.TransitionResult](t,
		structural.FieldOf[bisect.State]("State"),
		structural.FieldOf[bisect.Choice]("Choice"),
		structural.FieldOf[[]bisect.LogRecord]("Log"),
	)
	structural.ExportedData[bisect.TestOutcome](t,
		structural.FieldOf[bisect.Verdict]("Verdict"),
		structural.FieldOf[string]("Diagnostic"),
	)
	structural.ExportedData[bisect.StepRecord](t,
		structural.FieldOf[object.ID]("Candidate"),
		structural.FieldOf[bisect.TestOutcome]("Outcome"),
		structural.FieldOf[bisect.Choice]("Choice"),
	)
	structural.ExportedData[bisect.RunResult](t,
		structural.FieldOf[bool]("Stopped"),
		structural.FieldOf[bisect.Choice]("FinalChoice"),
		structural.FieldOf[bisect.State]("State"),
		structural.FieldOf[[]bisect.StepRecord]("Steps"),
		structural.FieldOf[[]bisect.LogRecord]("Log"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
}

// TestBlameStructuralContracts proves the Tier 1 revision/blame pure line-origin
// attribution engine and config/repo blame configuration and ignore-revs
// translator: capability-symmetric signatures, narrow line-algorithm / regex /
// funcname / textconv / ignore-file / revision-resolver seams, zero
// index/worktree/merge/regexp coupling, and plain-value option/result structs.
func TestBlameStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-blame-inputs",
		"REQ-blame-options",
		"REQ-blame-line-seam",
		"REQ-blame-config",
	)

	structural.NoImport(t, mod+"/revision/blame",
		mod+"/index",
		mod+"/index/...",
		mod+"/worktree",
		mod+"/worktree/...",
		mod+"/merge/...",
		"regexp",
	)

	assertComparableType[blame.ErrorKind]()
	assertComparableType[blame.ObservedPathKind]()
	assertComparableType[blame.BoundaryKind]()
	assertComparableType[blame.AnchorKind]()
	assertComparableType[blame.EndKind]()
	assertComparableType[blame.CopyScope]()
	assertComparableType[blame.LineRange]()
	assertComparableType[blame.RangeSpec]()
	assertComparableType[blame.PreviousOrigin]()
	assertComparableType[blame.Range]()
	var _ string = (blame.InvalidOptionsError{}).Value

	structural.Implements[blame.IgnoredLineMatcher](t, (blame.IgnoredLineMatcherFunc)(nil))
	structural.Implements[repo.IgnoreFileReader](t, (repo.IgnoreFileReaderFunc)(nil))
	structural.Implements[repo.RevisionResolver](t, (repo.RevisionResolverFunc)(nil))

	structural.FunctionSignature[func() blame.Options](t, blame.DefaultOptions)
	structural.FunctionSignature[func() blame.IgnoredLineMatcher](t, blame.DefaultIgnoredLineMatcher)
	structural.FunctionSignature[func() blame.RangeResolveOptions](t, blame.DefaultRangeResolveOptions)
	structural.FunctionSignature[func(blame.Options) error](t, blame.ValidateOptions)
	structural.FunctionSignature[func(blame.RangeSpec) error](t, blame.ValidateRangeSpec)
	structural.FunctionSignature[func(string) (blame.RangeSpec, error)](t, blame.ParseRangeSpec)
	structural.FunctionSignature[func(context.Context, []byte, []blame.RangeSpec, blame.RangeResolveOptions) ([]blame.LineRange, error)](t, blame.ResolveRanges)
	structural.FunctionSignature[func([]byte, object.Format) (map[object.ID][]object.ID, error)](t, blame.ParseParentOverrides)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Format, []byte) ([]object.ID, error)](t, blame.ParseIgnoreRevs)
	structural.FunctionSignature[func([]byte, []int, int, int) int](t, blame.EntryScore)
	structural.FunctionSignature[func(blame.PreviousOrigin) bool](t, blame.PreviousOrigin.IsSet)
	structural.FunctionSignature[func(blame.Range) bool](t, blame.Range.IsBoundary)
	structural.FunctionSignature[func(context.Context, object.Reader, blame.Request) (*blame.Stream, error)](t, blame.Open)
	structural.FunctionSignature[func(context.Context, object.Reader, blame.Request) (blame.Result, error)](t, blame.Blame)
	structural.FunctionSignature[func(*blame.Stream, context.Context) (blame.Range, bool, error)](t, (*blame.Stream).Next)
	structural.FunctionSignature[func(*blame.Stream) blame.Report](t, (*blame.Stream).Report)
	structural.FunctionSignature[func(*blame.Stream) error](t, (*blame.Stream).Close)

	structural.FunctionSignature[func() repo.BlameConfig](t, repo.DefaultBlameConfig)
	structural.FunctionSignature[func(context.Context, *config.View, config.PathContext) (repo.BlameConfig, error)](t, repo.TranslateBlameConfig)
	structural.FunctionSignature[func(context.Context, *config.View, config.PathContext, repo.BlameOverrides) (repo.BlameConfig, error)](t, repo.TranslateBlameConfigWithOverrides)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Format, repo.IgnoreFileReader, repo.RevisionResolver, []string, []string, []string) ([]object.ID, error)](t, repo.ResolveBlameIgnoreRevs)

	assertExportedStructWithMethods[blame.LineRange](t,
		[]string{"Count"},
		structural.FieldOf[int]("Start"),
		structural.FieldOf[int]("End"),
	)
	structural.ExportedData[blame.RangeSpec](t,
		structural.FieldOf[blame.AnchorKind]("StartKind"),
		structural.FieldOf[int]("StartLine"),
		structural.FieldOf[string]("StartPattern"),
		structural.FieldOf[bool]("ResetAnchor"),
		structural.FieldOf[blame.EndKind]("EndKind"),
		structural.FieldOf[int]("EndLine"),
		structural.FieldOf[string]("EndPattern"),
		structural.FieldOf[int]("EndOffset"),
	)
	structural.ExportedData[blame.RangeResolveOptions](t,
		structural.FieldOf[regex.Compiler]("Compiler"),
		structural.FieldOf[regex.Dialect]("Dialect"),
		structural.FieldOf[regex.Locale]("Locale"),
		structural.FieldOf[lines.FuncnameFinder]("Funcname"),
	)
	assertExportedStructWithMethods[blame.PreviousOrigin](t,
		[]string{"IsSet"},
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[string]("Path"),
	)
	assertExportedStructWithMethods[blame.Range](t,
		[]string{"IsBoundary"},
		structural.FieldOf[object.ID]("CommitID"),
		structural.FieldOf[bool]("Uncommitted"),
		structural.FieldOf[string]("OrigPath"),
		structural.FieldOf[int]("OrigStart"),
		structural.FieldOf[int]("FinalStart"),
		structural.FieldOf[int]("LineCount"),
		structural.FieldOf[bool]("GroupBoundary"),
		structural.FieldOf[bool]("Root"),
		structural.FieldOf[blame.BoundaryKind]("Boundary"),
		structural.FieldOf[bool]("Ignored"),
		structural.FieldOf[bool]("Unblamable"),
		structural.FieldOf[blame.PreviousOrigin]("Previous"),
	)
	structural.ExportedData[blame.UncommittedContent](t,
		structural.FieldOf[[]byte]("Bytes"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[object.Tree]("BaseTree"),
		structural.FieldOf[[]object.Commit]("ExtraParents"),
		structural.FieldOf[bool]("AllowNewPath"),
	)
	structural.ExportedData[blame.IgnoredLineRequest](t,
		structural.FieldOf[[][]byte]("ParentLines"),
		structural.FieldOf[[][]byte]("TargetLines"),
		structural.FieldOf[int]("ParentStart"),
		structural.FieldOf[int]("ParentCount"),
		structural.FieldOf[int]("TargetStart"),
		structural.FieldOf[int]("TargetCount"),
	)
	structural.ExportedData[blame.Options](t,
		structural.FieldOf[[]blame.RangeSpec]("Ranges"),
		structural.FieldOf[lines.Algorithm]("Algorithm"),
		structural.FieldOf[bool]("IndentHeuristic"),
		structural.FieldOf[bool]("IgnoreWhitespace"),
		structural.FieldOf[bool]("FollowRenames"),
		structural.FieldOf[bool]("DetectMoves"),
		structural.FieldOf[int]("MoveScore"),
		structural.FieldOf[blame.CopyScope]("CopyScope"),
		structural.FieldOf[int]("CopyScore"),
		structural.FieldOf[bool]("FirstParent"),
		structural.FieldOf[opt.Val[int64]]("Since"),
		structural.FieldOf[[]object.ID]("IgnoreRevs"),
		structural.FieldOf[blame.IgnoredLineMatcher]("IgnoredLineMatcher"),
		structural.FieldOf[regex.Compiler]("RegexCompiler"),
		structural.FieldOf[regex.Locale]("RegexLocale"),
		structural.FieldOf[lines.FuncnameFinder]("Funcname"),
		structural.FieldOf[content.TextconvFunc]("Textconv"),
		structural.FieldOf[bool]("AllowProgramExec"),
		structural.FieldOf[diff.BinaryResolver]("Binary"),
		structural.FieldOf[bool]("AllowPromisorFetch"),
	)
	structural.ExportedData[blame.Request](t,
		structural.FieldOf[object.Commit]("Start"),
		structural.FieldOf[object.Commit]("ReverseEnd"),
		structural.FieldOf[[]object.Commit]("Excludes"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[*blame.UncommittedContent]("Uncommitted"),
		structural.FieldOf[blame.Options]("Options"),
	)
	structural.ExportedData[blame.Report](t,
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
		structural.FieldOf[[]byte]("Content"),
		structural.FieldOf[bool]("IncompleteFinalLine"),
		structural.FieldOf[int]("TotalLines"),
	)
	structural.ExportedData[blame.Result](t,
		structural.FieldOf[[]blame.Range]("Ranges"),
		structural.FieldOf[blame.Report]("Report"),
	)

	assertExportedStructWithMethods[repo.BlameConfig](t,
		[]string{"ApplyToOptions"},
		structural.FieldOf[lines.Algorithm]("Algorithm"),
		structural.FieldOf[bool]("IndentHeuristic"),
		structural.FieldOf[[]string]("IgnoreRevsFiles"),
	)
	structural.ExportedData[repo.BlameOverrides](t,
		structural.FieldOf[lines.Algorithm]("Algorithm"),
		structural.FieldOf[opt.Toggle]("IndentHeuristic"),
	)

	// Verify Tier 3 *driver.Resolver composes into blame.Options.{Textconv,Binary}
	// and honors AllowProgramExec when RequiresProgramPermission is enabled.
	ctx := context.Background()
	memObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	rawBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("raw-line\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, rawBlob); err != nil {
		t.Fatal(err)
	}
	docEntry, err := object.NewEntry("doc.pdf", object.ModeRegular, rawBlob)
	if err != nil {
		t.Fatal(err)
	}
	rootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{docEntry})
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, rootTree); err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1000}}
	rootCommit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: rootTree, Author: ident, Committer: ident, Message: object.NewStringContent("c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, rootCommit); err != nil {
		t.Fatal(err)
	}
	persistedObj, err := memObjs.Object(ctx, rootCommit.ID())
	if err != nil {
		t.Fatal(err)
	}
	persistedCommit := persistedObj.(object.Commit)

	drvRes := driver.NewResolver(driver.ResolverOptions{
		AttrReader: attr.ReaderFunc(func(_ context.Context, path string, names []string) ([]attr.State, error) {
			out := make([]attr.State, len(names))
			for i, name := range names {
				if path == "doc.pdf" && name == "diff" {
					out[i] = attr.ValueState("pdf")
				} else {
					out[i] = attr.UnspecifiedState()
				}
			}
			return out, nil
		}),
		Drivers: map[string]driver.Driver{
			"pdf": {Name: "pdf", TextconvCommand: "pdf2txt"},
		},
		RequiresProgramPermission: true,
		AllowProgramExecution:     false,
		TextConverter: driver.TextConverterFunc(func(_ context.Context, in driver.TextconvInput) ([]byte, []byte, error) {
			return append([]byte("CONV:"), in.Content...), nil, nil
		}),
	})
	prof, err := drvRes.ResolveProfile(ctx, "doc.pdf")
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}

	deniedOpts := blame.DefaultOptions()
	deniedOpts.Textconv = prof.Textconv
	deniedOpts.Binary = drvRes
	if _, err := blame.Blame(ctx, memObjs, blame.Request{
		Start:   persistedCommit,
		Path:    "doc.pdf",
		Options: deniedOpts,
	}); !errors.Is(err, driver.ErrProgramRefused) {
		t.Fatalf("expected driver.ErrProgramRefused when AllowProgramExec=false, got %v", err)
	}
	if _, err := blame.Open(ctx, memObjs, blame.Request{
		Start:       persistedCommit,
		Path:        "doc.pdf",
		Uncommitted: &blame.UncommittedContent{Bytes: []byte("dirty\n")},
		Options:     deniedOpts,
	}); !errors.Is(err, driver.ErrProgramRefused) {
		t.Fatalf("expected driver.ErrProgramRefused on uncommitted origin when AllowProgramExec=false, got %v", err)
	}

	allowedOpts := deniedOpts
	allowedOpts.AllowProgramExec = true
	resAllowed, err := blame.Blame(ctx, memObjs, blame.Request{
		Start:   persistedCommit,
		Path:    "doc.pdf",
		Options: allowedOpts,
	})
	if err != nil {
		t.Fatalf("Blame(AllowProgramExec=true) failed: %v", err)
	}
	if string(resAllowed.Report.Content) != "CONV:raw-line\n" {
		t.Fatalf("Report.Content = %q, want %q", resAllowed.Report.Content, "CONV:raw-line\n")
	}
}

// TestRevparseStructuralContracts proves the Tier 3 syntax/revparse opt-in
// revision expression parser, typed programmatic constructors, form-category
// and dependency inspection, narrow DateParser / HistorySource /
// OperationNameSource / TrackingSource / regex.Compiler seams, zero
// syntax/gitdate or stdlib regexp coupling, and end-to-end composition with
// config/repo, syntax/gitdate, regex/stdlib, and
// revision.ParseFilterSpec.
func TestRevparseStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-object-walk-sparse-expression",
		"REQ-revision-adapter-scope",
		"REQ-revision-construct",
		"REQ-revision-literal-operands",
		"REQ-revision-ambiguous-spelling",
		"REQ-revision-form-categories",
		"REQ-revision-value",
		"REQ-revision-hints",
		"REQ-revision-shallow",
		"REQ-revision-date-context",
		"REQ-revision-tracking",
		"REQ-revision-tracking-input",
		"REQ-revision-tracking-compose",
		"REQ-revision-search-pattern",
		"REQ-revision-search-provider",
		"REQ-revision-truthful",
		"REQ-revision-read-only",
	)

	structural.NoImport(t, mod+"/syntax/revparse",
		mod+"/syntax/gitdate",
		mod+"/worktree",
		mod+"/worktree/...",
		mod+"/merge/...",
		"regexp",
		"regexp/syntax",
	)

	assertComparableType[revision.DisambiguationHint]()
	assertComparableType[revision.BranchTracking]()
	assertComparableType[cfgsettings.PushDefaultMode]()
	assertComparableType[repo.TranslateTrackingOptions]()
	assertComparableType[revparse.Dependency]()
	assertComparableType[revparse.CategoryDependency]()
	assertComparableType[revparse.OperationName]()
	assertComparableType[revparse.FetchHeadRecord]()
	assertComparableType[revparse.TrackingKind]()
	assertComparableType[revparse.PeelKind]()
	assertComparableType[revparse.RangeKind]()
	assertComparableType[revparse.HistoryTruncation]()
	assertComparableType[revparse.Alternative]()
	assertComparableType[revparse.SelectorBase]()

	structural.Implements[revision.TrackingSource](t, (revision.TrackingSourceFunc)(nil))
	structural.Implements[revision.TrackingSource](t, (revision.TrackingMap)(nil))
	structural.Implements[revision.TrackingSource](t, (*repo.TrackingConfig)(nil))
	structural.Implements[revparse.DateParser](t, (revparse.DateParserFunc)(nil))
	structural.Implements[revparse.OperationNameSource](t, (revparse.OperationNameSourceFunc)(nil))
	structural.Implements[revparse.OperationNameSource](t, revparse.OperationNames{})
	structural.Implements[revparse.HistorySource](t, (*refmem.Store)(nil))
	structural.Implements[revparse.HistorySource](t, (*reffiles.Store)(nil))
	structural.Implements[revparse.HistorySource](t, (*refreftable.Store)(nil))
	structural.Implements[revision.BlobExpressionResolver](t, revparse.NewBlobExpressionResolver(nil, nil, revparse.ResolveOptions{}))

	structural.FunctionSignature[func(string) (revision.DisambiguationHint, bool)](t, revision.ParseDisambiguationHint)
	structural.FunctionSignature[func() bool](t, revision.DisambiguationHint(0).Valid)
	structural.FunctionSignature[func() string](t, revision.DisambiguationHint(0).String)
	structural.FunctionSignature[func(*config.View) (revision.DisambiguationHint, *config.Origin, error)](t, repo.TranslateDisambiguateConfig)

	structural.FunctionSignature[func() bool](t, cfgsettings.PushDefaultMode(0).Valid)
	structural.FunctionSignature[func() string](t, cfgsettings.PushDefaultMode(0).String)
	structural.FunctionSignature[func() repo.TranslateTrackingOptions](t, repo.DefaultTranslateTrackingOptions)
	structural.FunctionSignature[func(*config.View) (*repo.TrackingConfig, error)](t, repo.TranslateBranchTracking)
	structural.FunctionSignature[func(context.Context, *config.View, repo.TranslateTrackingOptions) (*repo.TrackingConfig, error)](t, repo.TranslateTracking)
	structural.FunctionSignature[func(*repo.TrackingConfig) cfgsettings.PushDefaultMode](t, (*repo.TrackingConfig).PushDefault)
	structural.FunctionSignature[func(*repo.TrackingConfig) []string](t, (*repo.TrackingConfig).ConfiguredBranches)
	structural.FunctionSignature[func(*repo.TrackingConfig, string) (revision.BranchTracking, bool)](t, (*repo.TrackingConfig).LookupBranchTracking)
	structural.FunctionSignature[func(*repo.TrackingConfig, ...string) revision.TrackingMap](t, (*repo.TrackingConfig).ExportMap)

	structural.FunctionSignature[func() revparse.ParseOptions](t, revparse.DefaultParseOptions)
	structural.FunctionSignature[func() revparse.ResolveOptions](t, revparse.DefaultResolveOptions)
	structural.FunctionSignature[func(reference.Reader) revparse.HistorySource](t, revparse.HistoryFromReferences)
	structural.FunctionSignature[func(object.Reader, reference.Reader, revparse.ResolveOptions) revision.BlobExpressionResolver](t, revparse.NewBlobExpressionResolver)

	structural.FunctionSignature[func() revparse.SelectorBase](t, revparse.BaseHEAD)
	structural.FunctionSignature[func() revparse.SelectorBase](t, revparse.BaseAt)
	structural.FunctionSignature[func(reference.Name) (revparse.SelectorBase, error)](t, revparse.BaseReference)
	structural.FunctionSignature[func(string) (revparse.SelectorBase, error)](t, revparse.BaseSpelling)
	structural.FunctionSignature[func(int) (revparse.SelectorBase, error)](t, revparse.BasePriorCheckout)
	structural.FunctionSignature[func() bool](t, (revparse.SelectorBase{}).IsZero)

	structural.FunctionSignature[func(object.ID) (revparse.Expression, error)](t, revparse.NewLiteralID)
	structural.FunctionSignature[func(object.Format, string) (revparse.Expression, error)](t, revparse.NewShortID)
	structural.FunctionSignature[func(reference.Name) (revparse.Expression, error)](t, revparse.NewReference)
	structural.FunctionSignature[func() revparse.Expression](t, revparse.NewAt)
	structural.FunctionSignature[func(revparse.OperationName) (revparse.Expression, error)](t, revparse.NewOperationName)
	structural.FunctionSignature[func(object.Format, string) (revparse.Expression, error)](t, revparse.NewAmbiguousSpelling)
	structural.FunctionSignature[func(int) (revparse.Expression, error)](t, revparse.NewPriorCheckout)
	structural.FunctionSignature[func(revparse.SelectorBase, revparse.TrackingKind) (revparse.Expression, error)](t, revparse.NewTracking)
	structural.FunctionSignature[func(revparse.SelectorBase, revparse.TrackingKind, int) (revparse.Expression, error)](t, revparse.NewHistoryOrdinal)
	structural.FunctionSignature[func(revparse.SelectorBase, revparse.TrackingKind, int64) (revparse.Expression, error)](t, revparse.NewHistoryInstant)
	structural.FunctionSignature[func(string, bool) (revparse.Expression, error)](t, revparse.NewGlobalSearchPattern)
	structural.FunctionSignature[func(revision.MessagePredicate, bool) (revparse.Expression, error)](t, revparse.NewGlobalSearchPredicate)
	structural.FunctionSignature[func(int, string) (revparse.Expression, error)](t, revparse.NewIndexPath)
	structural.FunctionSignature[func(revparse.Expression, int) (revparse.Expression, error)](t, revparse.WithParent)
	structural.FunctionSignature[func(revparse.Expression, int) (revparse.Expression, error)](t, revparse.WithAncestor)
	structural.FunctionSignature[func(revparse.Expression, revparse.PeelKind) (revparse.Expression, error)](t, revparse.WithPeel)
	structural.FunctionSignature[func(revparse.Expression, string, bool) (revparse.Expression, error)](t, revparse.WithMessageSearchPattern)
	structural.FunctionSignature[func(revparse.Expression, revision.MessagePredicate, bool) (revparse.Expression, error)](t, revparse.WithMessageSearchPredicate)
	structural.FunctionSignature[func(revparse.Expression, string) (revparse.Expression, error)](t, revparse.WithTreePath)
	structural.FunctionSignature[func(revparse.Expression, []string) (revparse.Expression, error)](t, revparse.WithTreeComponents)
	structural.FunctionSignature[func(revparse.Expression, revparse.Expression) (revparse.Expression, error)](t, revparse.NewTwoDotRange)
	structural.FunctionSignature[func(revparse.Expression, revparse.Expression) (revparse.Expression, error)](t, revparse.NewSymmetricRange)
	structural.FunctionSignature[func(revparse.Expression) (revparse.Expression, error)](t, revparse.NewNegative)
	structural.FunctionSignature[func(revparse.Expression) (revparse.Expression, error)](t, revparse.NewAllParentsSet)
	structural.FunctionSignature[func(revparse.Expression) (revparse.Expression, error)](t, revparse.NewCommitOnlySet)
	structural.FunctionSignature[func(revparse.Expression, int) (revparse.Expression, error)](t, revparse.NewExcludeParentSet)

	structural.FunctionSignature[func() bool](t, (revparse.Expression{}).IsZero)
	structural.FunctionSignature[func() bool](t, (revparse.Expression{}).IsRange)
	structural.FunctionSignature[func() (string, bool)](t, (revparse.Expression{}).Spelling)
	structural.FunctionSignature[func() []revparse.FormInspection](t, (revparse.Expression{}).Forms)
	structural.FunctionSignature[func() revision.FormCategory](t, (revparse.Expression{}).Categories)
	structural.FunctionSignature[func(revision.FormCategory) error](t, (revparse.Expression{}).CheckAllowed)
	structural.FunctionSignature[func(revision.FormCategory) (revparse.Dependency, error)](t, (revparse.Expression{}).RequiredDependencies)

	structural.FunctionSignature[func(object.Format, string) (revparse.Expression, error)](t, revparse.Parse)
	structural.FunctionSignature[func(object.Format, []byte) (revparse.Expression, error)](t, revparse.ParseBytes)
	structural.FunctionSignature[func(object.Format, string, revparse.ParseOptions) (revparse.Expression, error)](t, revparse.ParseWithOptions)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Reader, revparse.Expression, revparse.ResolveOptions) (revparse.Result, error)](t, revparse.Eval)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Reader, object.Format, string, revparse.ResolveOptions) (revparse.Result, error)](t, revparse.Resolve)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Reader, revparse.Expression, revparse.ResolveOptions) (revparse.ObjectResult, error)](t, revparse.ResolveObject)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Reader, revparse.Expression, revparse.ResolveOptions) (object.Commit, revparse.ObjectResult, error)](t, revparse.ResolveCommit)
	structural.FunctionSignature[func(context.Context, object.Reader, reference.Reader, revparse.Expression, revparse.ResolveOptions) (revparse.RangeResult, error)](t, revparse.ResolveRange)

	structural.ExportedData[revision.BranchTracking](t,
		structural.FieldOf[reference.Name]("Upstream"),
		structural.FieldOf[reference.Name]("Push"),
	)
	structural.ExportedData[repo.TranslateTrackingOptions](t,
		structural.FieldOf[reference.Reader]("References"),
		structural.FieldOf[object.Format]("Format"),
	)
	structural.ExportedData[revparse.CategoryDependency](t,
		structural.FieldOf[revision.FormCategory]("Category"),
		structural.FieldOf[revparse.Dependency]("Dependencies"),
	)
	structural.ExportedData[revparse.FormInspection](t,
		structural.FieldOf[string]("Operand"),
		structural.FieldOf[string]("Form"),
		structural.FieldOf[revision.FormCategory]("Categories"),
		structural.FieldOf[[]revparse.CategoryDependency]("CategoryDependencies"),
	)
	structural.ExportedData[revparse.FetchHeadRecord](t,
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[bool]("NotForMerge"),
	)
	assertExportedStructWithMethods[revparse.OperationNames](t,
		[]string{"LookupOperationName"},
		structural.FieldOf[[]revparse.FetchHeadRecord]("FetchHead"),
		structural.FieldOf[[]object.ID]("MergeHeads"),
	)
	structural.ExportedData[revparse.ParseOptions](t,
		structural.FieldOf[revision.FormCategory]("AllowedForms"),
		structural.FieldOf[revparse.DateParser]("DateParser"),
	)
	structural.ExportedData[revparse.ResolveOptions](t,
		structural.FieldOf[revision.FormCategory]("AllowedForms"),
		structural.FieldOf[revision.DisambiguationHint]("Disambiguate"),
		structural.FieldOf[revparse.HistorySource]("History"),
		structural.FieldOf[index.Reader]("Index"),
		structural.FieldOf[revision.TrackingSource]("Tracking"),
		structural.FieldOf[revparse.DateParser]("DateParser"),
		structural.FieldOf[revparse.OperationNameSource]("OperationNames"),
		structural.FieldOf[regex.Compiler]("RegexCompiler"),
		structural.FieldOf[regex.Locale]("RegexLocale"),
		structural.FieldOf[string]("CommandPrefix"),
		structural.FieldOf[bool]("AllowPromisorFetch"),
	)
	structural.ExportedData[revparse.Alternative](t,
		structural.FieldOf[reference.Name]("Reference"),
		structural.FieldOf[reference.Name]("ResolvedReference"),
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[object.Kind]("Kind"),
		structural.FieldOf[bool]("IsObjectPrefix"),
	)
	structural.ExportedData[revparse.HistoryTruncation](t,
		structural.FieldOf[bool]("Truncated"),
		structural.FieldOf[int64]("EarliestTimestamp"),
		structural.FieldOf[int]("EarliestTZMinutes"),
	)
	structural.ExportedData[revparse.ObjectResult](t,
		structural.FieldOf[object.ID]("ID"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[object.Mode]("Mode"),
		structural.FieldOf[reference.Name]("MatchedReference"),
		structural.FieldOf[reference.Name]("ResolvedReference"),
		structural.FieldOf[[]revparse.Alternative]("Alternatives"),
		structural.FieldOf[revparse.HistoryTruncation]("HistoryTruncation"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
	structural.ExportedData[revparse.RangeResult](t,
		structural.FieldOf[revparse.RangeKind]("Kind"),
		structural.FieldOf[revision.WalkDefinition]("Walk"),
		structural.FieldOf[object.Commit]("Left"),
		structural.FieldOf[object.Commit]("Right"),
		structural.FieldOf[[]object.Commit]("MergeBases"),
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[[]revision.PromisedCut]("PromisedCuts"),
	)
	structural.ExportedData[revparse.Result](t,
		structural.FieldOf[bool]("IsRange"),
		structural.FieldOf[revparse.ObjectResult]("Object"),
		structural.FieldOf[revparse.RangeResult]("Range"),
	)
	var _ object.ID = (revparse.SearchPredicateError{}).CommitID
	var _ error = (revparse.SearchPredicateError{}).Err
	structural.Implements[error](t, (*revparse.SearchPredicateError)(nil))
	if (*revparse.SearchPredicateError)(nil).Unwrap() != nil {
		t.Fatal("nil *revparse.SearchPredicateError.Unwrap() must return nil")
	}
	structural.FunctionSignature[func(reference.Reader, reference.Name) reference.Reader](t, revparse.AliasHead)
	structural.FunctionSignature[func(revparse.HistorySource, reference.Name) revparse.HistorySource](t, revparse.AliasHeadHistory)
	structural.FunctionSignature[func(reflog.Reader, reference.Name) reflog.Reader](t, revparse.AliasHeadReflogs)

	// Verify end-to-end composition of config/repo.TranslateDisambiguateConfig,
	// config/repo.TranslateTracking, syntax/gitdate.ParseDate,
	// regex/stdlib.NewCompiler, stores/object/mem, stores/reference/mem,
	// syntax/revparse.Resolve, and syntax/revparse.NewBlobExpressionResolver with
	// revision.ParseFilterSpec.
	ctx := context.Background()
	memObjs, err := objmem.New(object.SHA1, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	memRefs, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}

	sparseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("/*\n!/docs/\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, sparseBlob); err != nil {
		t.Fatal(err)
	}
	sparseEntry, err := object.NewEntry("sparse_filter", object.ModeRegular, sparseBlob)
	if err != nil {
		t.Fatal(err)
	}
	rootTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{sparseEntry})
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, rootTree); err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 1_700_000_000}}
	commitObj, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree: rootTree, Author: ident, Committer: ident, Message: object.NewStringContent("sparse config\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := memObjs.Persist(ctx, commitObj); err != nil {
		t.Fatal(err)
	}

	headName := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	originMainRef := reference.MustNewName("refs/remotes/origin/main")
	if err := reference.Apply(ctx, memRefs,
		reference.Update{Name: mainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(commitObj.ID())},
		reference.Update{Name: originMainRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(commitObj.ID())},
		reference.Update{Name: headName, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(mainRef)},
	); err != nil {
		t.Fatal(err)
	}

	cfgSrc, err := config.Parse([]byte(`
[core]
	disambiguate = blob
[remote "origin"]
	url = https://example.invalid/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[branch "main"]
	remote = origin
	merge = refs/heads/main
[push]
	default = simple
`), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "config"})
	if err != nil {
		t.Fatal(err)
	}
	cfgView, err := config.NewView(cfgSrc)
	if err != nil {
		t.Fatal(err)
	}
	disambigHint, _, err := repo.TranslateDisambiguateConfig(&cfgView)
	if err != nil {
		t.Fatal(err)
	}
	trackingCfg, err := repo.TranslateTracking(ctx, &cfgView, repo.TranslateTrackingOptions{
		References: memRefs,
		Format:     object.SHA1,
	})
	if err != nil {
		t.Fatal(err)
	}

	nowAnchor := time.Unix(1_700_000_500, 0).UTC()
	resOpts := revparse.DefaultResolveOptions()
	resOpts.Disambiguate = disambigHint
	resOpts.Tracking = trackingCfg
	resOpts.History = revparse.HistoryFromReferences(memRefs)
	resOpts.RegexCompiler = regexstdlib.NewCompiler(regexstdlib.Options{})
	resOpts.DateParser = revparse.DateParserFunc(func(spec string) (int64, error) {
		rt, dErr := gitdate.ParseDate(spec, nowAnchor)
		if dErr != nil {
			return 0, dErr
		}
		return rt.Seconds, nil
	})

	resolvedPush, err := revparse.Resolve(ctx, memObjs, memRefs, object.SHA1, "@{push}", resOpts)
	if err != nil || resolvedPush.Object.ID != commitObj.ID() || resolvedPush.Object.MatchedReference != originMainRef {
		t.Fatalf("Resolve(@{push}) = (%+v, %v), want (%s, %s)", resolvedPush.Object, err, commitObj.ID(), originMainRef)
	}

	filterOpts := revision.DefaultParseFilterOptions()
	filterOpts.BlobResolver = revparse.NewBlobExpressionResolver(memObjs, memRefs, resOpts)
	sparseFilter, err := revision.ParseFilterSpec(ctx, object.SHA1, "sparse:oid=main@{u}:sparse_filter", filterOpts)
	if err != nil || sparseFilter.Kind() != revision.FilterKindSparseBlob {
		t.Fatalf("ParseFilterSpec(sparse:oid=main@{u}:sparse_filter) = (%+v, %v)", sparseFilter, err)
	}
	if gotBlobID, ok := sparseFilter.SparseBlobID(); !ok || gotBlobID != sparseBlob.ID() {
		t.Fatalf("SparseBlobID() = (%s, %v), want (%s, true)", gotBlobID, ok, sparseBlob.ID())
	}
}

// TestASTAndTypeHygieneInvariants enforces repository-wide AST and go/types
// invariants across all production and test packages:
//  1. Zero mutable package-level `var Err*` sentinels and zero exported `const`
//     or `var` declarations using an explicit unexported named type in
//     production code (across all OS build tags).
//  2. Every exported method on an exported `type *Func func(...) ...` adapter
//     guards `recv == nil` via a direct AST comparison before invoking `recv(...)`.
//  3. Zero raw `any` / empty `interface{}` (including slices, maps, pointers,
//     and variadics) on `*Error` exported struct fields or owner/hold/locker
//     fields, methods, functions, and parameters.
//  4. Zero unjoined `go ...` statements in `*_test.go` scopes: every spawned
//     goroutine signals completion (`.Done(`, channel send, or `close(`) and
//     every spawning scope waits (`.Wait(` or channel receive `<-`).
//  5. Zero `reflect.Type.Comparable()` calls, and every non-nil `==` / `!=`
//     comparison between two interface-typed values in production code (outside
//     `reflect.Type`, `*types.Const` or stdlib `var` error sentinels, and
//     concrete-pointer-to-interface conversions) guards both operands with
//     `reflect.Value.Comparable()` (or guards slice insertion before ranging).
func TestASTAndTypeHygieneInvariants(t *testing.T) {
	t.Parallel()

	var _ reference.StoreBoundCoordinationHold = (gc.MaintenanceHold)(nil)
	structural.Implements[reference.StoreBoundCoordinationHold](t, struct{ gc.MaintenanceHold }{})
	structural.FunctionSignature[func(string) object.StoreID](t, object.StoreIDFrom[string])

	var (
		_ = object.StoreID{} == object.StoreID{}
		_ = reference.StoreID{} == reference.StoreID{}
		_ = delta.InvalidSearchOptionsError{} == delta.InvalidSearchOptionsError{}
		_ = midx.InvalidOptionsError{} == midx.InvalidOptionsError{}
		_ = pack.InvalidOptionsError{} == pack.InvalidOptionsError{}
		_ = reftable.InvalidOptionsError{} == reftable.InvalidOptionsError{}
		_ = tstatic.InvalidOptionsError{} == tstatic.InvalidOptionsError{}
		_ = filterproto.InvalidOptionsError{} == filterproto.InvalidOptionsError{}
		_ = filterproto.DirectionAbsentError{} == filterproto.DirectionAbsentError{}
	)

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	type prodFileRec struct {
		name string
		raw  []byte
		ast  *ast.File
	}
	type parsedPkg struct {
		rel             string
		prodFileRecs    []prodFileRec
		allProdFiles    []*ast.File
		activeProdFiles []*ast.File
		testFiles       []*ast.File
	}
	pkgsByRel := make(map[string]*parsedPkg)
	fset := token.NewFileSet()
	hostTags := hostTargetTags()

	err = filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) || name == "vendor" || name == "testdata" || name == "docs" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") {
			return nil
		}
		relFile, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		pkgRel := filepath.ToSlash(filepath.Dir(relFile))
		if strings.HasPrefix(pkgRel, "internal/") {
			return nil
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		f, pErr := parser.ParseFile(fset, path, raw, parser.ParseComments)
		if pErr != nil {
			t.Errorf("parse %s: %v", filepath.ToSlash(relFile), pErr)
			return nil
		}
		pp := pkgsByRel[pkgRel]
		if pp == nil {
			pp = &parsedPkg{rel: pkgRel}
			pkgsByRel[pkgRel] = pp
		}
		if strings.HasSuffix(name, "_test.go") {
			pp.testFiles = append(pp.testFiles, f)
		} else {
			pp.prodFileRecs = append(pp.prodFileRecs, prodFileRec{name: name, raw: raw, ast: f})
			pp.allProdFiles = append(pp.allProdFiles, f)
			if prodFileMatchesTargetTags(name, raw, hostTags) {
				pp.activeProdFiles = append(pp.activeProdFiles, f)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}

	unwrapParens := func(expr ast.Expr) ast.Expr {
		for {
			pe, ok := expr.(*ast.ParenExpr)
			if !ok {
				return expr
			}
			expr = pe.X
		}
	}

	var containsEmptyInterfaceAST func(expr ast.Expr) bool
	containsEmptyInterfaceAST = func(expr ast.Expr) bool {
		switch x := expr.(type) {
		case *ast.Ident:
			return x.Name == "any"
		case *ast.InterfaceType:
			return x.Methods == nil || len(x.Methods.List) == 0
		case *ast.Ellipsis:
			return containsEmptyInterfaceAST(x.Elt)
		case *ast.ArrayType:
			return containsEmptyInterfaceAST(x.Elt)
		case *ast.ParenExpr:
			return containsEmptyInterfaceAST(x.X)
		case *ast.StarExpr:
			return containsEmptyInterfaceAST(x.X)
		case *ast.MapType:
			return containsEmptyInterfaceAST(x.Key) || containsEmptyInterfaceAST(x.Value)
		default:
			return false
		}
	}

	var unexportedTypeIdentAST func(expr ast.Expr) (string, bool)
	unexportedTypeIdentAST = func(expr ast.Expr) (string, bool) {
		switch x := expr.(type) {
		case *ast.Ident:
			if x.Name == "" {
				return "", false
			}
			firstRune := []rune(x.Name)[0]
			if unicode.IsLower(firstRune) && types.Universe.Lookup(x.Name) == nil {
				return x.Name, true
			}
			return "", false
		case *ast.ParenExpr:
			return unexportedTypeIdentAST(x.X)
		case *ast.StarExpr:
			return unexportedTypeIdentAST(x.X)
		case *ast.ArrayType:
			return unexportedTypeIdentAST(x.Elt)
		case *ast.Ellipsis:
			return unexportedTypeIdentAST(x.Elt)
		default:
			return "", false
		}
	}

	matchesOwnerOrHoldName := func(s string) bool {
		return strings.Contains(s, "Owner") ||
			strings.Contains(s, "owner") ||
			strings.Contains(s, "CoordinationHold") ||
			strings.Contains(s, "MaintenanceHold") ||
			strings.Contains(s, "MaintenanceLocker")
	}

	unwrapRecvIdent := func(expr ast.Expr) *ast.Ident {
		for {
			switch x := expr.(type) {
			case *ast.Ident:
				return x
			case *ast.ParenExpr:
				expr = x.X
			case *ast.StarExpr:
				expr = x.X
			case *ast.IndexExpr:
				expr = x.X
			case *ast.IndexListExpr:
				expr = x.X
			default:
				return nil
			}
		}
	}

	hasDirectRecvNilGuard := func(body *ast.BlockStmt, recvName string) bool {
		if body == nil || recvName == "" || recvName == "_" {
			return false
		}
		found := false
		ast.Inspect(body, func(n ast.Node) bool {
			if found || n == nil {
				return false
			}
			if _, isFL := n.(*ast.FuncLit); isFL {
				return false
			}
			be, ok := n.(*ast.BinaryExpr)
			if !ok || (be.Op != token.EQL && be.Op != token.NEQ) {
				return true
			}
			ix, okX := unwrapParens(be.X).(*ast.Ident)
			iy, okY := unwrapParens(be.Y).(*ast.Ident)
			if okX && okY && ((ix.Name == recvName && iy.Name == "nil") || (ix.Name == "nil" && iy.Name == recvName)) {
				found = true
				return false
			}
			return true
		})
		return found
	}

	relLoc := func(pos token.Pos) string {
		p := fset.Position(pos)
		rel, rErr := filepath.Rel(repoRoot, p.Filename)
		if rErr != nil {
			return p.String()
		}
		return fmt.Sprintf("%s:%d", filepath.ToSlash(rel), p.Line)
	}

	var rels []string
	for k := range pkgsByRel {
		rels = append(rels, k)
	}
	slices.Sort(rels)

	for _, rel := range rels {
		pp := pkgsByRel[rel]
		funcAdapterTypes := make(map[string]bool)

		// Pass 1 over all production AST files (regardless of OS build tags):
		// collect exported func-adapter types, forbid mutable `var Err*` and
		// exported const/var with explicit unexported types, and forbid raw `any`
		// on `*Error` exported fields and owner/hold/locker APIs.
		for _, f := range pp.allProdFiles {
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					if d.Tok == token.VAR || d.Tok == token.CONST {
						for _, spec := range d.Specs {
							vs, ok := spec.(*ast.ValueSpec)
							if !ok {
								continue
							}
							hasExportedName := false
							for _, id := range vs.Names {
								if id.IsExported() {
									hasExportedName = true
								}
								if d.Tok == token.VAR && strings.HasPrefix(id.Name, "Err") {
									t.Errorf("%s: mutable `var %s` in %s (export immutable `const` error sentinels per AGENTS.md Check #5)", relLoc(id.Pos()), id.Name, rel)
								}
							}
							if hasExportedName && vs.Type != nil {
								if badType, bad := unexportedTypeIdentAST(vs.Type); bad {
									t.Errorf("%s: exported %s in %s uses explicit unexported type `%s` (export the type so go doc stays self-contained)", relLoc(vs.Type.Pos()), d.Tok.String(), rel, badType)
								}
							}
						}
					}
					if d.Tok == token.TYPE {
						for _, spec := range d.Specs {
							ts, ok := spec.(*ast.TypeSpec)
							if !ok || !ts.Name.IsExported() {
								continue
							}
							if _, isFunc := unwrapParens(ts.Type).(*ast.FuncType); isFunc {
								funcAdapterTypes[ts.Name.Name] = true
							}
							if st, isStruct := unwrapParens(ts.Type).(*ast.StructType); isStruct && st.Fields != nil {
								isErrStruct := strings.HasSuffix(ts.Name.Name, "Error")
								for _, field := range st.Fields.List {
									for _, fname := range field.Names {
										if !fname.IsExported() {
											continue
										}
										if isErrStruct && containsEmptyInterfaceAST(field.Type) {
											t.Errorf("%s: %s.%s.%s on *Error struct uses raw `any` / `interface{}` (use typed fields so error values stay comparable)", relLoc(fname.Pos()), rel, ts.Name.Name, fname.Name)
										}
										if matchesOwnerOrHoldName(fname.Name) && containsEmptyInterfaceAST(field.Type) {
											t.Errorf("%s: %s.%s.%s uses raw `any` for owner/hold identity (use StoreID or typed hold)", relLoc(fname.Pos()), rel, ts.Name.Name, fname.Name)
										}
									}
								}
							}
							if iface, isIface := unwrapParens(ts.Type).(*ast.InterfaceType); isIface && iface.Methods != nil {
								for _, m := range iface.Methods.List {
									ft, isFT := m.Type.(*ast.FuncType)
									if !isFT || len(m.Names) == 0 || !m.Names[0].IsExported() {
										continue
									}
									mName := m.Names[0].Name
									nameMatches := matchesOwnerOrHoldName(mName) || mName == "ValidateForStore"
									if ft.Params != nil {
										for _, p := range ft.Params.List {
											paramMatches := nameMatches
											for _, pn := range p.Names {
												if matchesOwnerOrHoldName(pn.Name) {
													paramMatches = true
												}
											}
											if paramMatches && containsEmptyInterfaceAST(p.Type) {
												t.Errorf("%s: %s.%s.%s parameter uses raw `any` for owner/hold identity", relLoc(p.Pos()), rel, ts.Name.Name, mName)
											}
										}
									}
									if nameMatches && ft.Results != nil {
										for _, r := range ft.Results.List {
											if containsEmptyInterfaceAST(r.Type) {
												t.Errorf("%s: %s.%s.%s result uses raw `any` for owner/hold identity", relLoc(r.Pos()), rel, ts.Name.Name, mName)
											}
										}
									}
								}
							}
						}
					}
				case *ast.FuncDecl:
					if !d.Name.IsExported() {
						continue
					}
					if d.Name.Name == "StoreIDFrom" && d.Type.TypeParams != nil {
						continue
					}
					fnMatches := matchesOwnerOrHoldName(d.Name.Name) || d.Name.Name == "ValidateForStore"
					if d.Type.Params != nil {
						for _, p := range d.Type.Params.List {
							paramMatches := fnMatches
							for _, pn := range p.Names {
								if matchesOwnerOrHoldName(pn.Name) {
									paramMatches = true
								}
							}
							if paramMatches && containsEmptyInterfaceAST(p.Type) {
								t.Errorf("%s: %s.%s parameter uses raw `any` for owner/hold identity", relLoc(p.Pos()), rel, d.Name.Name)
							}
						}
					}
					if fnMatches && d.Type.Results != nil {
						for _, r := range d.Type.Results.List {
							if containsEmptyInterfaceAST(r.Type) {
								t.Errorf("%s: %s.%s result uses raw `any` for owner/hold identity", relLoc(r.Pos()), rel, d.Name.Name)
							}
						}
					}
				}
			}
		}

		// Pass 2 over all production AST files: verify every exported method on a
		// *Func adapter guards `recv == nil` via a direct AST binary comparison.
		for _, f := range pp.allProdFiles {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Recv == nil || len(fd.Recv.List) == 0 || fd.Body == nil || !fd.Name.IsExported() {
					continue
				}
				recvField := fd.Recv.List[0]
				recvIdent := unwrapRecvIdent(recvField.Type)
				if recvIdent == nil || !funcAdapterTypes[recvIdent.Name] {
					continue
				}
				recvName := ""
				if len(recvField.Names) > 0 {
					recvName = recvField.Names[0].Name
				}
				if !hasDirectRecvNilGuard(fd.Body, recvName) {
					t.Errorf("%s: %s.%s.%s on func adapter lacks direct `%s == nil` AST guard", relLoc(fd.Pos()), rel, recvIdent.Name, fd.Name.Name, recvName)
				}
			}
		}

		// Pass 3 over test AST: check every function and closure scope individually.
		checkTestScope := func(scopeName string, body *ast.BlockStmt) {
			if body == nil {
				return
			}
			var directGoStmts []*ast.GoStmt
			enclosingJoins := false

			deferredFuncLits := make(map[*ast.FuncLit]bool)
			ast.Inspect(body, func(n ast.Node) bool {
				if n == nil {
					return false
				}
				if n == body {
					return true
				}
				if ds, isDefer := n.(*ast.DeferStmt); isDefer {
					if fl, isFL := unwrapParens(ds.Call.Fun).(*ast.FuncLit); isFL {
						deferredFuncLits[fl] = true
					}
					return true
				}
				if fl, isFL := n.(*ast.FuncLit); isFL {
					return deferredFuncLits[fl]
				}
				if gs, isGo := n.(*ast.GoStmt); isGo {
					directGoStmts = append(directGoStmts, gs)
					return false
				}
				if ce, isCall := n.(*ast.CallExpr); isCall {
					if sel, isSel := unwrapParens(ce.Fun).(*ast.SelectorExpr); isSel && sel.Sel.Name == "Wait" {
						enclosingJoins = true
					}
				}
				if ue, isUnary := n.(*ast.UnaryExpr); isUnary && ue.Op == token.ARROW {
					enclosingJoins = true
				}
				return true
			})

			if len(directGoStmts) == 0 {
				return
			}
			for _, gs := range directGoStmts {
				fl, isFL := unwrapParens(gs.Call.Fun).(*ast.FuncLit)
				if !isFL || fl.Body == nil {
					t.Errorf("%s: `go` statement in %s (%s) must launch a `func(...) { ... }` literal signaling completion", relLoc(gs.Pos()), scopeName, rel)
					continue
				}
				signalsCompletion := false
				ast.Inspect(fl.Body, func(n ast.Node) bool {
					if signalsCompletion || n == nil {
						return false
					}
					switch x := n.(type) {
					case *ast.SendStmt:
						signalsCompletion = true
						return false
					case *ast.CallExpr:
						switch fun := unwrapParens(x.Fun).(type) {
						case *ast.SelectorExpr:
							if fun.Sel.Name == "Done" {
								signalsCompletion = true
								return false
							}
						case *ast.Ident:
							if fun.Name == "close" {
								signalsCompletion = true
								return false
							}
						}
					}
					return true
				})
				if !signalsCompletion {
					t.Errorf("%s: `go func` in %s (%s) lacks `.Done(`, channel send `<-`, or `close(` completion signal", relLoc(gs.Pos()), scopeName, rel)
				}
				if !enclosingJoins {
					t.Errorf("%s: enclosing scope %s (%s) spawns `go` statement without `.Wait(` or channel receive `<-` join", relLoc(gs.Pos()), scopeName, rel)
				}
			}
		}

		for _, tf := range pp.testFiles {
			for _, decl := range tf.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				checkTestScope(fd.Name.Name, fd.Body)
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if fl, isFL := n.(*ast.FuncLit); isFL && fl.Body != nil {
						checkTestScope(fd.Name.Name+"$closure", fl.Body)
					}
					return true
				})
			}
		}
	}

	// Pass 4: go/types check across active production packages proving:
	//  - zero `reflect.Type.Comparable()` calls, and
	//  - all non-nil interface-to-interface `==` / `!=` comparisons are guarded
	//    on both operands by `reflect.Value.Comparable()` (or guarded slice append).
	stdImp := importer.Default()
	ioStdPkg, err := stdImp.Import("io")
	if err != nil {
		t.Fatalf("import io: %v", err)
	}
	closerIface := ioStdPkg.Scope().Lookup("Closer").Type().Underlying().(*types.Interface)
	typedPkgs := make(map[string]*types.Package)
	defsByPkg := make(map[string]map[*ast.Ident]types.Object)
	typecheckedProdFiles := make(map[*ast.File]bool)
	hashPkg, err := stdImp.Import("hash")
	if err != nil {
		t.Fatalf("import hash: %v", err)
	}
	sha1cdPkg := types.NewPackage("github.com/pjbgf/sha1cd", "sha1cd")
	sha1cdPkg.Scope().Insert(types.NewFunc(
		token.NoPos,
		sha1cdPkg,
		"New",
		types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, sha1cdPkg, "", hashPkg.Scope().Lookup("Hash").Type())), false),
	))
	sha1cdPkg.MarkComplete()

	var typecheckPkg func(rel string) *types.Package
	typecheckPkg = func(rel string) *types.Package {
		fullPath := mod
		if rel != "." {
			fullPath = mod + "/" + rel
		}
		if existing, ok := typedPkgs[fullPath]; ok {
			return existing
		}
		pp, ok := pkgsByRel[rel]
		if !ok || len(pp.activeProdFiles) == 0 {
			return nil
		}
		info := &types.Info{
			Types: make(map[ast.Expr]types.TypeAndValue),
			Defs:  make(map[*ast.Ident]types.Object),
			Uses:  make(map[*ast.Ident]types.Object),
		}
		conf := types.Config{
			Error: func(error) {},
			Importer: importerFunc(func(impPath string) (*types.Package, error) {
				if impPath == "github.com/pjbgf/sha1cd" {
					return sha1cdPkg, nil
				}
				if impPath == mod {
					if p := typecheckPkg("."); p != nil {
						return p, nil
					}
				}
				if strings.HasPrefix(impPath, mod+"/") {
					subRel := strings.TrimPrefix(impPath, mod+"/")
					if p := typecheckPkg(subRel); p != nil {
						return p, nil
					}
				}
				if !strings.Contains(strings.Split(impPath, "/")[0], ".") {
					return stdImp.Import(impPath)
				}
				stub := types.NewPackage(impPath, filepath.Base(impPath))
				stub.MarkComplete()
				return stub, nil
			}),
		}
		tp, _ := conf.Check(fullPath, fset, pp.activeProdFiles, info)
		for _, af := range pp.activeProdFiles {
			typecheckedProdFiles[af] = true
		}
		typedPkgs[fullPath] = tp
		defsByPkg[fullPath] = info.Defs
		for _, v := range checkProdTypesOSUses(rel, fset, repoRoot, info) {
			t.Errorf("%s", v)
		}

		exprStr := func(e ast.Expr) string {
			var b bytes.Buffer
			_ = printer.Fprint(&b, fset, e)
			return b.String()
		}

		isExemptErrorSentinel := func(e ast.Expr) bool {
			e = unwrapParens(e)
			var id *ast.Ident
			switch x := e.(type) {
			case *ast.Ident:
				id = x
			case *ast.SelectorExpr:
				id = x.Sel
			default:
				return false
			}
			obj := info.Uses[id]
			if obj == nil {
				return false
			}
			if _, isConst := obj.(*types.Const); isConst {
				return true
			}
			if v, isVar := obj.(*types.Var); isVar && !v.IsField() && v.Pkg() != nil {
				switch v.Pkg().Path() {
				case "io", "io/fs", "os", "context", "database/sql":
					return true
				}
			}
			return false
		}

		isSafeConcretePtrConv := func(e ast.Expr) bool {
			ce, isCall := unwrapParens(e).(*ast.CallExpr)
			if !isCall || len(ce.Args) != 1 {
				return false
			}
			if argTV, okArg := info.Types[ce.Args[0]]; okArg && argTV.Type != nil {
				_, isPtr := types.Unalias(argTV.Type).(*types.Pointer)
				return isPtr
			}
			return false
		}

		checkProdScope := func(scopeName string, body *ast.BlockStmt) {
			if body == nil {
				return
			}
			distinctComparableReceivers := make(map[string]bool)
			appendedSlices := make(map[string]bool)
			rangeElemToSlice := make(map[string]string)

			ast.Inspect(body, func(n ast.Node) bool {
				if n == nil {
					return false
				}
				if n == body {
					return true
				}
				if _, isFL := n.(*ast.FuncLit); isFL {
					return false
				}
				if sel, isSel := n.(*ast.SelectorExpr); isSel && sel.Sel.Name == "Comparable" {
					if recvTV, okRecv := info.Types[sel.X]; okRecv && recvTV.Type != nil {
						switch types.TypeString(recvTV.Type, nil) {
						case "reflect.Type":
							t.Errorf("%s: forbidden `reflect.Type.Comparable()` in %s.%s (use `reflect.ValueOf(v).Comparable()` on both operands per AGENTS.md Check #5)",
								relLoc(sel.Pos()), rel, scopeName)
						case "reflect.Value":
							distinctComparableReceivers[exprStr(unwrapParens(sel.X))] = true
						}
					}
				}
				if ce, isCall := n.(*ast.CallExpr); isCall {
					if id, isIdent := unwrapParens(ce.Fun).(*ast.Ident); isIdent && id.Name == "append" && len(ce.Args) >= 2 {
						if sliceID, okSlice := unwrapParens(ce.Args[0]).(*ast.Ident); okSlice {
							appendedSlices[sliceID.Name] = true
						}
					}
				}
				if rs, isRange := n.(*ast.RangeStmt); isRange {
					if valID, okVal := rs.Value.(*ast.Ident); okVal && valID.Name != "_" {
						if sliceID, okSlice := unwrapParens(rs.X).(*ast.Ident); okSlice {
							rangeElemToSlice[valID.Name] = sliceID.Name
						}
					}
				}
				return true
			})

			ast.Inspect(body, func(n ast.Node) bool {
				if n == nil {
					return false
				}
				if n == body {
					return true
				}
				if _, isFL := n.(*ast.FuncLit); isFL {
					return false
				}
				be, ok := n.(*ast.BinaryExpr)
				if !ok || (be.Op != token.EQL && be.Op != token.NEQ) {
					return true
				}
				tvX, okX := info.Types[be.X]
				tvY, okY := info.Types[be.Y]
				if !okX || !okY || tvX.IsNil() || tvY.IsNil() || tvX.Type == types.Typ[types.Invalid] || tvY.Type == types.Typ[types.Invalid] {
					return true
				}
				if !types.IsInterface(tvX.Type) || !types.IsInterface(tvY.Type) {
					return true
				}
				sx, sy := exprStr(be.X), exprStr(be.Y)
				if sx == "nil" || sy == "nil" {
					return true
				}
				tStrX := types.TypeString(tvX.Type, nil)
				tStrY := types.TypeString(tvY.Type, nil)
				if tStrX == "reflect.Type" || tStrY == "reflect.Type" {
					return true
				}
				if tStrX == "error" && tStrY == "error" && (isExemptErrorSentinel(be.X) || isExemptErrorSentinel(be.Y)) {
					return true
				}
				if isSafeConcretePtrConv(be.X) || isSafeConcretePtrConv(be.Y) {
					return true
				}

				guarded := len(distinctComparableReceivers) >= 2
				if !guarded && len(distinctComparableReceivers) >= 1 {
					for _, side := range []ast.Expr{be.X, be.Y} {
						if id, isIdent := unwrapParens(side).(*ast.Ident); isIdent {
							if sliceName, okRange := rangeElemToSlice[id.Name]; okRange && appendedSlices[sliceName] {
								guarded = true
							}
						}
					}
				}
				if !guarded {
					t.Errorf("%s: unguarded interface comparison `%s %s %s` (%s vs %s) in %s.%s — guard both operands with `reflect.ValueOf(...).Comparable()`",
						relLoc(be.Pos()), sx, be.Op, sy, tStrX, tStrY, rel, scopeName)
				}
				return true
			})
		}

		for _, f := range pp.activeProdFiles {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				checkProdScope(fd.Name.Name, fd.Body)
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if fl, isFL := n.(*ast.FuncLit); isFL && fl.Body != nil {
						checkProdScope(fd.Name.Name+"$closure", fl.Body)
					}
					return true
				})
			}
		}
		return tp
	}

	for _, rel := range rels {
		tp := typecheckPkg(rel)
		fullPath := mod
		if rel != "." {
			fullPath = mod + "/" + rel
		}
		for _, v := range checkStructHandleOwnership(rel, tp, defsByPkg[fullPath], closerIface) {
			t.Errorf("%s", v)
		}
		for _, v := range checkExportedAPINoReflect(rel, tp) {
			t.Errorf("%s", v)
		}
	}

	// Also typecheck all non-host OS build targets across the 4 OS-tagged public
	// packages so (*os.File).Sync and struct handle-ownership rules cover every
	// production .go file regardless of OS/arch build tags.
	crossOSTargets := []struct {
		name string
		tags map[string]bool
	}{
		{name: "darwin", tags: map[string]bool{"unix": true, "darwin": true, "arm64": true}},
		{name: "freebsd", tags: map[string]bool{"unix": true, "freebsd": true, "amd64": true}},
		{name: "windows", tags: map[string]bool{"windows": true, "amd64": true}},
		{name: "other", tags: map[string]bool{"js": true, "wasm": true}},
	}
	for _, tgt := range crossOSTargets {
		targetTyped := make(map[string]*types.Package)
		for _, rel := range []string{"lib/fsio", "lib/lockfile", "lib/filetree", "host"} {
			pp := pkgsByRel[rel]
			if pp == nil {
				continue
			}
			var files []*ast.File
			for _, rec := range pp.prodFileRecs {
				if prodFileMatchesTargetTags(rec.name, rec.raw, tgt.tags) {
					files = append(files, rec.ast)
				}
			}
			if len(files) == 0 {
				continue
			}
			info := &types.Info{
				Types: make(map[ast.Expr]types.TypeAndValue),
				Defs:  make(map[*ast.Ident]types.Object),
				Uses:  make(map[*ast.Ident]types.Object),
			}
			fullPath := mod + "/" + rel
			conf := types.Config{
				Error: func(error) {},
				Importer: importerFunc(func(impPath string) (*types.Package, error) {
					if tp, ok := targetTyped[impPath]; ok {
						return tp, nil
					}
					if tp, ok := typedPkgs[impPath]; ok {
						return tp, nil
					}
					if !strings.Contains(strings.Split(impPath, "/")[0], ".") {
						return stdImp.Import(impPath)
					}
					stub := types.NewPackage(impPath, filepath.Base(impPath))
					stub.MarkComplete()
					return stub, nil
				}),
			}
			tp, _ := conf.Check(fullPath, fset, files, info)
			for _, af := range files {
				typecheckedProdFiles[af] = true
			}
			targetTyped[fullPath] = tp
			for _, v := range checkProdTypesOSUses(rel, fset, repoRoot, info) {
				t.Errorf("[%s] %s", tgt.name, v)
			}
			for _, v := range checkStructHandleOwnership(rel, tp, info.Defs, closerIface) {
				t.Errorf("[%s] %s", tgt.name, v)
			}
			for _, v := range checkExportedAPINoReflect(rel, tp) {
				t.Errorf("[%s] %s", tgt.name, v)
			}
		}
	}

	for _, rel := range rels {
		for _, rec := range pkgsByRel[rel].prodFileRecs {
			if !typecheckedProdFiles[rec.ast] {
				t.Errorf("%s/%s was not typechecked by any host or cross-OS go/types pass", rel, rec.name)
			}
		}
	}
}

func checkExportedAPINoReflect(rel string, tp *types.Package) []string {
	if tp == nil {
		return nil
	}
	var violations []string
	var inspectType func(t types.Type, origin string, seen map[types.Type]bool)
	inspectType = func(t types.Type, origin string, seen map[types.Type]bool) {
		if t == nil {
			return
		}
		if a, isAlias := t.(*types.Alias); isAlias {
			if seen[a] {
				return
			}
			seen[a] = true
			if obj := a.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "reflect" {
				violations = append(violations, fmt.Sprintf("%s: exported API %s exposes %s (reflect must not appear in exported public APIs)", rel, origin, a.String()))
				return
			}
			if targs := a.TypeArgs(); targs != nil {
				for i := range targs.Len() {
					inspectType(targs.At(i), origin, seen)
				}
			}
			if tparams := a.TypeParams(); tparams != nil {
				for i := range tparams.Len() {
					inspectType(tparams.At(i).Constraint(), origin, seen)
				}
			}
			inspectType(a.Rhs(), origin, seen)
			return
		}
		if seen[t] {
			return
		}
		seen[t] = true
		switch u := t.(type) {
		case *types.Named:
			if obj := u.Obj(); obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "reflect" {
				violations = append(violations, fmt.Sprintf("%s: exported API %s exposes %s (reflect must not appear in exported public APIs)", rel, origin, u.String()))
				return
			}
			if targs := u.TypeArgs(); targs != nil {
				for i := range targs.Len() {
					inspectType(targs.At(i), origin, seen)
				}
			}
			if tparams := u.TypeParams(); tparams != nil {
				for i := range tparams.Len() {
					inspectType(tparams.At(i).Constraint(), origin, seen)
				}
			}
			if u.Obj() != nil && u.Obj().Pkg() == tp {
				inspectType(u.Underlying(), origin, seen)
				for i := range u.NumMethods() {
					m := u.Method(i)
					if m.Exported() {
						inspectType(m.Type(), origin+"."+m.Name(), seen)
					}
				}
			}
		case *types.Pointer:
			inspectType(u.Elem(), origin, seen)
		case *types.Slice:
			inspectType(u.Elem(), origin, seen)
		case *types.Array:
			inspectType(u.Elem(), origin, seen)
		case *types.Chan:
			inspectType(u.Elem(), origin, seen)
		case *types.Map:
			inspectType(u.Key(), origin, seen)
			inspectType(u.Elem(), origin, seen)
		case *types.Signature:
			if tparams := u.TypeParams(); tparams != nil {
				for i := range tparams.Len() {
					inspectType(tparams.At(i).Constraint(), origin, seen)
				}
			}
			if params := u.Params(); params != nil {
				for i := range params.Len() {
					inspectType(params.At(i).Type(), origin, seen)
				}
			}
			if res := u.Results(); res != nil {
				for i := range res.Len() {
					inspectType(res.At(i).Type(), origin, seen)
				}
			}
		case *types.Struct:
			for i := range u.NumFields() {
				f := u.Field(i)
				if f.Exported() {
					inspectType(f.Type(), origin+"."+f.Name(), seen)
				} else if f.Embedded() {
					inspectType(f.Type(), origin+"(embedded "+f.Name()+")", seen)
				}
			}
		case *types.Interface:
			for i := range u.NumMethods() {
				m := u.Method(i)
				inspectType(m.Type(), origin+"."+m.Name(), seen)
			}
			for i := range u.NumEmbeddeds() {
				inspectType(u.EmbeddedType(i), origin, seen)
			}
		case *types.Union:
			for i := range u.Len() {
				inspectType(u.Term(i).Type(), origin, seen)
			}
		case *types.TypeParam:
			inspectType(u.Constraint(), origin, seen)
		}
	}

	scope := tp.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if obj == nil || !obj.Exported() {
			continue
		}
		seen := make(map[types.Type]bool)
		switch o := obj.(type) {
		case *types.Func:
			inspectType(o.Type(), "func "+o.Name(), seen)
		case *types.Const:
			inspectType(o.Type(), "const "+o.Name(), seen)
		case *types.Var:
			inspectType(o.Type(), "var "+o.Name(), seen)
		case *types.TypeName:
			inspectType(o.Type(), "type "+o.Name(), seen)
			if !o.IsAlias() {
				mset := types.NewMethodSet(types.NewPointer(o.Type()))
				for i := range mset.Len() {
					sel := mset.At(i)
					if fn, ok := sel.Obj().(*types.Func); ok && fn.Exported() {
						inspectType(sel.Type(), "type "+o.Name()+"."+fn.Name(), seen)
					}
				}
			}
		}
	}
	return violations
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) {
	return f(path)
}

var bannedProdOSFilesystemFuncs = map[string]bool{
	"Open":       true,
	"OpenFile":   true,
	"OpenInRoot": true,
	"Create":     true,
	"CreateTemp": true,
	"ReadFile":   true,
	"WriteFile":  true,
	"Rename":     true,
	"SameFile":   true,
	"Chtimes":    true,
	"Chmod":      true,
	"Chown":      true,
	"Lchown":     true,
	"Link":       true,
	"Truncate":   true,
	"CopyFS":     true,
}

var bannedProdOSProcessFuncs = map[string]bool{
	"Getenv":       true,
	"LookupEnv":    true,
	"Environ":      true,
	"ExpandEnv":    true,
	"Setenv":       true,
	"Unsetenv":     true,
	"Clearenv":     true,
	"StartProcess": true,
	"FindProcess":  true,
}

var bannedProdExecFuncs = map[string]bool{
	"Command":        true,
	"CommandContext": true,
	"LookPath":       true,
}

var allowedExportedCloserCarrierStructs = map[string]bool{
	"transport.FDStreamEndpoint":   true,
	"transport.PackProviderResult": true,
	"transport.ServerExchange":     true,
	"transport.StaticFileMetadata": true,
}

var allowedUnexportedCloserHelperStructs = map[string]bool{
	"lib/zlibstream.pooledZlibReader":        true,
	"object.framedBodyReader":                true,
	"object/pack.indexedPackConfig":          true,
	"stores/object/commitgraph.sourceReader": true,
	"transport.httpExchangeResult":           true,
}

var goOSFileSuffixes = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"openbsd": true, "plan9": true, "solaris": true,
	"unix": true, "wasip1": true, "windows": true, "zos": true,
}

var goArchFileSuffixes = map[string]bool{
	"386": true, "amd64": true, "arm": true, "arm64": true,
	"loong64": true, "mips": true, "mips64": true, "mips64le": true,
	"mipsle": true, "ppc64": true, "ppc64le": true, "riscv64": true,
	"s390x": true, "wasm": true,
}

func hostTargetTags() map[string]bool {
	tags := map[string]bool{
		runtime.GOOS:   true,
		runtime.GOARCH: true,
	}
	switch runtime.GOOS {
	case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
		tags["unix"] = true
	}
	return tags
}

func parseGoFileBuildSuffixTags(fileName string) (osTag, archTag string) {
	stem := strings.TrimSuffix(fileName, ".go")
	idx := strings.IndexByte(stem, '_')
	if idx <= 0 {
		return "", ""
	}
	parts := strings.Split(stem[idx+1:], "_")
	n := len(parts)
	if n >= 2 && goOSFileSuffixes[parts[n-2]] && goArchFileSuffixes[parts[n-1]] {
		return parts[n-2], parts[n-1]
	}
	if goOSFileSuffixes[parts[n-1]] {
		return parts[n-1], ""
	}
	if goArchFileSuffixes[parts[n-1]] {
		return "", parts[n-1]
	}
	return "", ""
}

func hasProdOSOrArchBuildConstraint(fileName string, raw []byte) bool {
	if osTag, archTag := parseGoFileBuildSuffixTags(fileName); osTag != "" || archTag != "" {
		return true
	}
	stem := strings.TrimSuffix(fileName, ".go")
	if idx := strings.LastIndexByte(stem, '_'); idx > 0 && stem[idx+1:] == "other" {
		return true
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if constraint.IsGoBuild(trimmed) || constraint.IsPlusBuild(trimmed) {
			return true
		}
	}
	return false
}

func prodFileMatchesTargetTags(fileName string, raw []byte, tags map[string]bool) bool {
	osTag, archTag := parseGoFileBuildSuffixTags(fileName)
	if osTag != "" && !tags[osTag] {
		return false
	}
	if archTag != "" && !tags[archTag] {
		return false
	}
	var plusBuildExprs []constraint.Expr
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if constraint.IsGoBuild(trimmed) {
			expr, err := constraint.Parse(trimmed)
			if err != nil {
				return true
			}
			return expr.Eval(func(tag string) bool { return tags[tag] })
		}
		if constraint.IsPlusBuild(trimmed) {
			if expr, err := constraint.Parse(trimmed); err == nil {
				plusBuildExprs = append(plusBuildExprs, expr)
			}
		}
	}
	for _, expr := range plusBuildExprs {
		if !expr.Eval(func(tag string) bool { return tags[tag] }) {
			return false
		}
	}
	return true
}

func isAllowedProdSyscallOrXSysPkg(pkgRel string) bool {
	return pkgRel == "lib/fsio" ||
		pkgRel == "lib/filetree" ||
		pkgRel == "lib/lockfile" ||
		pkgRel == "host" ||
		pkgRel == "internal/testoracle" ||
		strings.HasPrefix(pkgRel, "internal/testoracle/")
}

func isAllowedProdFSPrimitivePkg(pkgRel string) bool {
	return pkgRel == "lib/fsio" ||
		pkgRel == "lib/filetree" ||
		pkgRel == "internal/testoracle" ||
		strings.HasPrefix(pkgRel, "internal/testoracle/")
}

func isAllowedProdProcessEnvPkg(pkgRel string) bool {
	return pkgRel == "host" ||
		pkgRel == "internal/testoracle" ||
		strings.HasPrefix(pkgRel, "internal/testoracle/")
}

func checkProdOSAndExecASTSelectors(pkgRel, relSlash string, fset *token.FileSet, fileAST *ast.File) []string {
	osAliases := make(map[string]bool)
	execAliases := make(map[string]bool)
	for _, imp := range fileAST.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		alias := filepath.Base(impPath)
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				continue
			}
			alias = imp.Name.Name
		}
		switch impPath {
		case "os":
			osAliases[alias] = true
		case "os/exec":
			execAliases[alias] = true
		}
	}
	if len(osAliases) == 0 && len(execAliases) == 0 {
		return nil
	}
	var violations []string
	ast.Inspect(fileAST, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		line := fset.Position(sel.Pos()).Line
		if osAliases[ident.Name] {
			name := sel.Sel.Name
			if bannedProdOSFilesystemFuncs[name] && !isAllowedProdFSPrimitivePkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s:%d (%s) references os.%s (production filesystem open/mutation/identity calls must go through lib/fsio or lib/filetree)", relSlash, line, pkgRel, name))
			}
			if bannedProdOSProcessFuncs[name] && !isAllowedProdProcessEnvPkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s:%d (%s) references os.%s (production ambient environment and process calls are permitted only in host)", relSlash, line, pkgRel, name))
			}
		}
		if execAliases[ident.Name] {
			name := sel.Sel.Name
			if bannedProdExecFuncs[name] && !isAllowedProdProcessEnvPkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s:%d (%s) references exec.%s (production subprocess execution calls are permitted only in host)", relSlash, line, pkgRel, name))
			}
		}
		return true
	})
	return violations
}

func checkProdTypesOSUses(pkgRel string, fset *token.FileSet, repoRoot string, info *types.Info) []string {
	if info == nil {
		return nil
	}
	loc := func(pos token.Pos) string {
		p := fset.Position(pos)
		if repoRoot != "" {
			if rel, err := filepath.Rel(repoRoot, p.Filename); err == nil {
				return fmt.Sprintf("%s:%d", filepath.ToSlash(rel), p.Line)
			}
		}
		return fmt.Sprintf("%s:%d", p.Filename, p.Line)
	}
	var violations []string
	for ident, obj := range info.Uses {
		fn, ok := obj.(*types.Func)
		if !ok || fn.Pkg() == nil {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok {
			continue
		}
		if sig.Recv() != nil {
			if fn.Name() == "Sync" && types.TypeString(sig.Recv().Type(), nil) == "*os.File" && !isAllowedProdFSPrimitivePkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s (%s) invokes (*os.File).Sync directly (route descriptor durability syncs through fsio.SyncFile)", loc(ident.Pos()), pkgRel))
			}
			continue
		}
		switch fn.Pkg().Path() {
		case "os":
			if bannedProdOSFilesystemFuncs[fn.Name()] && !isAllowedProdFSPrimitivePkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s (%s) references os.%s (route filesystem open/mutation/identity calls through lib/fsio or lib/filetree)", loc(ident.Pos()), pkgRel, fn.Name()))
			}
			if bannedProdOSProcessFuncs[fn.Name()] && !isAllowedProdProcessEnvPkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s (%s) references os.%s (ambient environment and process calls are permitted only in host)", loc(ident.Pos()), pkgRel, fn.Name()))
			}
		case "os/exec":
			if bannedProdExecFuncs[fn.Name()] && !isAllowedProdProcessEnvPkg(pkgRel) {
				violations = append(violations, fmt.Sprintf("%s (%s) references os/exec.%s (subprocess execution calls are permitted only in host)", loc(ident.Pos()), pkgRel, fn.Name()))
			}
		}
	}
	slices.Sort(violations)
	return violations
}

func namedHasZeroArgErrorMethod(named *types.Named, methodNames ...string) bool {
	mset := types.NewMethodSet(types.NewPointer(named))
	for i := range mset.Len() {
		sel := mset.At(i)
		if !slices.Contains(methodNames, sel.Obj().Name()) {
			continue
		}
		sig, ok := sel.Type().(*types.Signature)
		if ok && sig.Params().Len() == 0 && sig.Results().Len() == 1 && types.TypeString(sig.Results().At(0).Type(), nil) == "error" {
			return true
		}
	}
	return false
}

func namedHasAnyLifecycleMethod(named *types.Named, methodNames ...string) bool {
	mset := types.NewMethodSet(types.NewPointer(named))
	for i := range mset.Len() {
		if slices.Contains(methodNames, mset.At(i).Obj().Name()) {
			return true
		}
	}
	return false
}

func isOwnedCloserInterface(t types.Type, closerIface *types.Interface) bool {
	if closerIface == nil || !types.IsInterface(t) || !types.Implements(t, closerIface) {
		return false
	}
	named, isNamed := t.(*types.Named)
	if !isNamed {
		return true
	}
	if named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	pkgPath := named.Obj().Pkg().Path()
	switch pkgPath {
	case "io", "io/fs", "net", "os":
		return true
	}
	switch pkgPath + "." + named.Obj().Name() {
	case mod + "/lib/filetree.File",
		mod + "/host.RunningProgram",
		mod + "/transport.RunningProcess":
		return true
	}
	return false
}

func checkStructHandleOwnership(
	pkgRel string,
	tp *types.Package,
	defs map[*ast.Ident]types.Object,
	closerIface *types.Interface,
) []string {
	if tp == nil {
		return nil
	}
	isModuleNamed := func(named *types.Named) bool {
		if named == nil || named.Obj() == nil || named.Obj().Pkg() == nil {
			return false
		}
		p := named.Obj().Pkg().Path()
		return p == mod || strings.HasPrefix(p, mod+"/") || p == tp.Path()
	}

	var findOSHandleField func(t types.Type, seen map[types.Type]bool) (string, bool)
	findOSHandleField = func(t types.Type, seen map[types.Type]bool) (string, bool) {
		t = types.Unalias(t)
		if seen[t] {
			return "", false
		}
		seen[t] = true
		switch ts := types.TypeString(t, nil); ts {
		case "*os.File", "*os.Root":
			return ts, true
		}
		switch u := t.(type) {
		case *types.Pointer:
			if named, ok := types.Unalias(u.Elem()).(*types.Named); ok && namedHasZeroArgErrorMethod(named, "Close", "Rollback", "Discard") {
				return "", false
			}
			return findOSHandleField(u.Elem(), seen)
		case *types.Slice:
			return findOSHandleField(u.Elem(), seen)
		case *types.Array:
			return findOSHandleField(u.Elem(), seen)
		case *types.Map:
			if k, ok := findOSHandleField(u.Key(), seen); ok {
				return k, true
			}
			return findOSHandleField(u.Elem(), seen)
		case *types.Struct:
			for i := range u.NumFields() {
				if k, ok := findOSHandleField(u.Field(i).Type(), seen); ok {
					return u.Field(i).Name() + ":" + k, true
				}
			}
		case *types.Named:
			if !isModuleNamed(u) || namedHasZeroArgErrorMethod(u, "Close", "Rollback", "Discard") {
				return "", false
			}
			if st, ok := u.Underlying().(*types.Struct); ok {
				for i := range st.NumFields() {
					if k, ok := findOSHandleField(st.Field(i).Type(), seen); ok {
						return u.Obj().Name() + "." + st.Field(i).Name() + ":" + k, true
					}
				}
			}
		}
		return "", false
	}

	unexportedLifecycleMethods := []string{
		"Close", "Rollback", "Cleanup", "Release", "Discard", "CloseWrite", "Abort",
		"close", "closeRaw", "closeWatchers",
	}

	var findCloserField func(t types.Type, forExported bool, seen map[types.Type]bool) (string, bool)
	findCloserField = func(t types.Type, forExported bool, seen map[types.Type]bool) (string, bool) {
		t = types.Unalias(t)
		if seen[t] {
			return "", false
		}
		seen[t] = true
		if isOwnedCloserInterface(t, closerIface) {
			return types.TypeString(t, nil), true
		}
		hasSelfCleanup := func(named *types.Named) bool {
			if forExported {
				return namedHasZeroArgErrorMethod(named, "Close")
			}
			return namedHasAnyLifecycleMethod(named, unexportedLifecycleMethods...)
		}
		switch u := t.(type) {
		case *types.Pointer:
			if named, ok := types.Unalias(u.Elem()).(*types.Named); ok && hasSelfCleanup(named) {
				return "", false
			}
			return findCloserField(u.Elem(), forExported, seen)
		case *types.Slice:
			return findCloserField(u.Elem(), forExported, seen)
		case *types.Array:
			return findCloserField(u.Elem(), forExported, seen)
		case *types.Map:
			if k, ok := findCloserField(u.Key(), forExported, seen); ok {
				return k, true
			}
			return findCloserField(u.Elem(), forExported, seen)
		case *types.Struct:
			for i := range u.NumFields() {
				if k, ok := findCloserField(u.Field(i).Type(), forExported, seen); ok {
					return u.Field(i).Name() + ":" + k, true
				}
			}
		case *types.Named:
			if !isModuleNamed(u) || hasSelfCleanup(u) {
				return "", false
			}
			if st, ok := u.Underlying().(*types.Struct); ok {
				for i := range st.NumFields() {
					if k, ok := findCloserField(st.Field(i).Type(), forExported, seen); ok {
						return u.Obj().Name() + "." + st.Field(i).Name() + ":" + k, true
					}
				}
			}
		}
		return "", false
	}

	seenTN := make(map[*types.TypeName]bool)
	var typeNames []*types.TypeName
	scope := tp.Scope()
	for _, name := range scope.Names() {
		if tn, ok := scope.Lookup(name).(*types.TypeName); ok && !tn.IsAlias() && !seenTN[tn] {
			seenTN[tn] = true
			typeNames = append(typeNames, tn)
		}
	}
	for _, obj := range defs {
		if tn, ok := obj.(*types.TypeName); ok && !tn.IsAlias() && !seenTN[tn] {
			seenTN[tn] = true
			typeNames = append(typeNames, tn)
		}
	}

	var violations []string
	for _, tn := range typeNames {
		name := tn.Name()
		named, ok := tn.Type().(*types.Named)
		if !ok {
			continue
		}
		st, ok := named.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		var osHandleFields []string
		var closerFields []string
		for i := range st.NumFields() {
			f := st.Field(i)
			if k, ok := findOSHandleField(f.Type(), make(map[types.Type]bool)); ok {
				osHandleFields = append(osHandleFields, f.Name()+"->"+k)
			}
			if k, ok := findCloserField(f.Type(), tn.Exported(), make(map[types.Type]bool)); ok {
				closerFields = append(closerFields, f.Name()+"->"+k)
			}
		}
		qualName := pkgRel + "." + name
		if len(osHandleFields) > 0 {
			if tn.Exported() {
				if !namedHasZeroArgErrorMethod(named, "Close") {
					violations = append(violations, fmt.Sprintf("%s holds OS handle field(s) %v without exposing Close() error", qualName, osHandleFields))
				}
			} else if !namedHasZeroArgErrorMethod(named, "Close", "Rollback", "Discard") {
				violations = append(violations, fmt.Sprintf("%s holds OS handle field(s) %v without deterministic Close/Rollback/Discard() error lifecycle", qualName, osHandleFields))
			}
		}
		if len(closerFields) > 0 {
			if tn.Exported() {
				if !namedHasZeroArgErrorMethod(named, "Close") && !strings.HasSuffix(name, "Options") && !allowedExportedCloserCarrierStructs[qualName] {
					violations = append(violations, fmt.Sprintf("%s holds io.Closer field(s) %v without exposing Close() error", qualName, closerFields))
				}
			} else if !namedHasAnyLifecycleMethod(named, unexportedLifecycleMethods...) && !allowedUnexportedCloserHelperStructs[qualName] {
				violations = append(violations, fmt.Sprintf("%s holds io.Closer field(s) %v without deterministic Close/Rollback/Cleanup lifecycle", qualName, closerFields))
			}
		}
	}
	slices.Sort(violations)
	return violations
}

func TestOSPrimitiveAndHandleOwnershipHelpers(t *testing.T) {
	t.Parallel()

	ioStdPkg, err := importer.Default().Import("io")
	if err != nil {
		t.Fatalf("import io: %v", err)
	}
	closerIface := ioStdPkg.Scope().Lookup("Closer").Type().Underlying().(*types.Interface)

	parseAndTypecheckSnippet := func(t *testing.T, pkgRel, src string) (*token.FileSet, *ast.File, *types.Info, *types.Package) {
		t.Helper()
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, pkgRel+"/sample.go", src, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", pkgRel, err)
		}
		info := &types.Info{
			Types: make(map[ast.Expr]types.TypeAndValue),
			Defs:  make(map[*ast.Ident]types.Object),
			Uses:  make(map[*ast.Ident]types.Object),
		}
		conf := types.Config{Importer: importer.Default()}
		full := mod + "/" + pkgRel
		tp, err := conf.Check(full, fset, []*ast.File{af}, info)
		if err != nil {
			t.Fatalf("types.Check(%s): %v", pkgRel, err)
		}
		return fset, af, info, tp
	}

	if !isAllowedProdSyscallOrXSysPkg("lib/fsio") || !isAllowedProdSyscallOrXSysPkg("host") || isAllowedProdSyscallOrXSysPkg("gitdir") || isAllowedProdSyscallOrXSysPkg("config/remote") {
		t.Fatal("unexpected isAllowedProdSyscallOrXSysPkg classification")
	}
	if !hasProdOSOrArchBuildConstraint("store_windows.go", []byte("package sample\n")) ||
		!hasProdOSOrArchBuildConstraint("store_windows_amd64.go", []byte("package sample\n")) ||
		!hasProdOSOrArchBuildConstraint("store_386.go", []byte("package sample\n")) ||
		!hasProdOSOrArchBuildConstraint("store.go", []byte("//go:build unix\n\npackage sample\n")) ||
		!hasProdOSOrArchBuildConstraint("store.go", []byte("// +build linux\n\npackage sample\n")) ||
		hasProdOSOrArchBuildConstraint("store.go", []byte("package sample\n")) {
		t.Fatal("unexpected hasProdOSOrArchBuildConstraint result")
	}
	if !prodFileMatchesTargetTags("store_windows_amd64.go", []byte("package sample\n"), map[string]bool{"windows": true, "amd64": true}) ||
		prodFileMatchesTargetTags("store_windows_amd64.go", []byte("package sample\n"), map[string]bool{"windows": true, "386": true}) ||
		prodFileMatchesTargetTags("store.go", []byte("// +build darwin\n\npackage sample\n"), map[string]bool{"linux": true, "unix": true}) {
		t.Fatal("unexpected prodFileMatchesTargetTags result")
	}

	// 1. Forbidden filesystem, env/process, and (*os.File).Sync calls outside allowed packages.
	badSrc := `package sample
import (
	"os"
	"os/exec"
)
func run(f *os.File) {
	_, _ = os.Open("a")
	_, _ = os.ReadFile("b")
	_ = os.WriteFile("c", nil, 0o600)
	_, _ = os.CreateTemp("", "p")
	_ = os.SameFile(nil, nil)
	_ = os.Truncate("d", 0)
	_ = os.Getenv("HOME")
	_ = os.ExpandEnv("$HOME")
	_ = exec.Command("sh")
	_ = f.Sync()
}
`
	fset, af, info, _ := parseAndTypecheckSnippet(t, "stores/object/pack", badSrc)
	astViolations := checkProdOSAndExecASTSelectors("stores/object/pack", "stores/object/pack/sample.go", fset, af)
	if len(astViolations) != 9 {
		t.Fatalf("AST violations = %d (%v), want 9", len(astViolations), astViolations)
	}
	typeViolations := checkProdTypesOSUses("stores/object/pack", fset, "", info)
	if len(typeViolations) != 10 {
		t.Fatalf("types violations = %d (%v), want 10 (including (*os.File).Sync)", len(typeViolations), typeViolations)
	}

	// 2. Allowed FS calls in lib/fsio still forbid os.Getenv/ExpandEnv; allowed env/exec calls in host still forbid FS calls.
	if got := checkProdTypesOSUses("lib/fsio", fset, "", info); len(got) != 3 {
		t.Fatalf("lib/fsio violations on mixed snippet = %d (%v), want 3 (Getenv + ExpandEnv + exec.Command)", len(got), got)
	}
	if got := checkProdTypesOSUses("host", fset, "", info); len(got) != 7 {
		t.Fatalf("host violations on mixed snippet = %d (%v), want 7 (6 FS funcs + (*os.File).Sync)", len(got), got)
	}

	// 3. Handle and io.Closer struct ownership checks (including inline structs, function-local structs, io.ReadSeekCloser, and unexported io.Closer structs).
	handleSrc := `package sample
import (
	"io"
	"os"
)
type BadExportedFile struct { f *os.File }
type badUnexportedFile struct { f *os.File }
type BadExportedCloser struct { rsc io.ReadSeekCloser }
type badUnexportedCloser struct { rc io.ReadCloser }
type BadInlineStruct struct { inner struct { f *os.File } }
type GoodExportedOwner struct { f *os.File; rc io.ReadCloser }
func (*GoodExportedOwner) Close() error { return nil }
type goodRollbackLock struct { f *os.File }
func (*goodRollbackLock) Rollback() error { return nil }
type AllowedOptions struct { Closer io.Closer }
func localScope() {
	type badLocalFile struct { f *os.File }
	_ = badLocalFile{}
}
`
	_, _, handleInfo, handlePkg := parseAndTypecheckSnippet(t, "stores/object/pack", handleSrc)
	hViolations := checkStructHandleOwnership("stores/object/pack", handlePkg, handleInfo.Defs, closerIface)
	if len(hViolations) != 6 {
		t.Fatalf("handle ownership violations = %d (%v), want 6", len(hViolations), hViolations)
	}

	// 4. Exported-API zero-reflect guard self-check across direct, alias, generic-alias, embedded-struct,
	// embedded-interface, and inferred const/var smuggling vectors (with zero false positives on clean/unexported uses).
	reflectBadSrc := `package sample
import "reflect"

type hiddenAlias = reflect.Type
type hiddenGenericAlias[T any] = int
type hiddenStruct struct {
	Promoted reflect.Type
}
func (hiddenStruct) PromotedMethod(reflect.Value) {}
type hiddenIface interface {
	HiddenMethod(reflect.Type)
}

func DirectParam(reflect.Type) {}
func ViaAlias(hiddenAlias) {}
type GenericAliasConstraint[T reflect.Type] = int
type GenericAliasArg = hiddenGenericAlias[reflect.Type]
type EmbedStruct struct { hiddenStruct }
type EmbedIface interface { hiddenIface }
const InferredConst = reflect.Struct
var InferredVar = reflect.Value{}

type CleanExported struct {
	privateField reflect.Type
	Value        int
}
func (CleanExported) CleanMethod(int) int { return 0 }
func unexportedHelper(reflect.Type) {}
`
	_, _, _, reflectPkg := parseAndTypecheckSnippet(t, "object", reflectBadSrc)
	rViolations := checkExportedAPINoReflect("object", reflectPkg)
	wantTokens := []string{
		"func DirectParam",
		"func ViaAlias",
		"type GenericAliasConstraint",
		"type GenericAliasArg",
		"type EmbedStruct(embedded hiddenStruct).Promoted",
		"type EmbedStruct(embedded hiddenStruct).PromotedMethod",
		"type EmbedIface.HiddenMethod",
		"const InferredConst",
		"var InferredVar",
	}
	for _, tok := range wantTokens {
		found := false
		for _, v := range rViolations {
			if strings.Contains(v, tok) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("checkExportedAPINoReflect missed smuggling vector %q; got %v", tok, rViolations)
		}
	}
	for _, v := range rViolations {
		if strings.Contains(v, "CleanExported") || strings.Contains(v, "unexportedHelper") {
			t.Errorf("checkExportedAPINoReflect reported false positive: %s", v)
		}
	}
}

// TestPktlineAndFilterProtoStructuralContracts proves the standalone Tier 1
// pktline wire codec/sideband/duplex-pipe surface and the Tier 1
// worktree/filterproto long-running filter process protocol surface
// (REQ-protocol-codec-seam, REQ-protocol-memory-conversation,
// REQ-protocol-limit-values, REQ-content-filter-delay-concurrent).
func TestPktlineAndFilterProtoStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-codec-seam",
		"REQ-protocol-memory-conversation",
		"REQ-protocol-limit-values",
		"REQ-content-filter-delay-concurrent",
	)

	structural.NoImport(t, mod+"/pktline",
		mod+"/object",
		mod+"/object/...",
		mod+"/reference",
		mod+"/reference/...",
		mod+"/transport/...",
		mod+"/worktree",
		mod+"/worktree/...",
		mod+"/stores/...",
		mod+"/gitdir",
		"regexp",
		"net",
		"os/exec",
	)
	structural.NoImport(t, mod+"/worktree/filterproto",
		mod+"/worktree",
		mod+"/index",
		mod+"/index/...",
		mod+"/reference/files",
		mod+"/reference/reftable",
		mod+"/reference/reflog",
		mod+"/reference/namespace",
		mod+"/reference/partition",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/policy/...",
		mod+"/rules/...",
		mod+"/host", mod+"/host/...",
		"regexp",
		"net",
		"os/exec",
	)

	assertComparableType[pktline.ErrorKind]()
	assertComparableType[pktline.Direction]()
	assertComparableType[pktline.LimitKind]()
	assertComparableType[pktline.RemoteErrorSource]()
	assertComparableType[pktline.Kind]()
	assertComparableType[pktline.Band]()
	assertComparableType[pktline.SidebandMode]()
	assertComparableType[pktline.Limits]()
	assertComparableType[pktline.ReaderOptions]()
	assertComparableType[pktline.WriterOptions]()

	structural.Implements[pktline.ProgressSink](t, (pktline.ProgressSinkFunc)(nil))
	structural.Implements[pktline.ReadDeadlineSetter](t, (*pktline.MemoryPipe)(nil))
	structural.Implements[pktline.WriteDeadlineSetter](t, (*pktline.MemoryPipe)(nil))
	structural.Implements[io.ReadWriteCloser](t, (*pktline.MemoryPipe)(nil))

	structural.FunctionSignature[func([4]byte) (pktline.Kind, int, error)](t, pktline.ParseHeader)
	structural.FunctionSignature[func(int) ([4]byte, error)](t, pktline.FormatHeader)
	structural.FunctionSignature[func([]byte, []byte) ([]byte, error)](t, pktline.AppendDataPacket)
	structural.FunctionSignature[func([]byte, string) ([]byte, error)](t, pktline.AppendTextPacket)
	structural.FunctionSignature[func([]byte, pktline.Kind) ([]byte, error)](t, pktline.AppendControlPacket)
	structural.FunctionSignature[func() pktline.Limits](t, pktline.DefaultLimits)
	structural.FunctionSignature[func(pktline.Limits, pktline.Direction, string, string) error](t, pktline.ValidateLimits)
	structural.FunctionSignature[func() (*pktline.MemoryPipe, *pktline.MemoryPipe)](t, pktline.NewMemoryPipe)
	structural.FunctionSignature[func() pktline.ReaderOptions](t, pktline.DefaultReaderOptions)
	structural.FunctionSignature[func(io.Reader) *pktline.Reader](t, pktline.NewReader)
	structural.FunctionSignature[func(io.Reader, pktline.ReaderOptions) (*pktline.Reader, error)](t, pktline.NewReaderWithOptions)
	structural.FunctionSignature[func() pktline.WriterOptions](t, pktline.DefaultWriterOptions)
	structural.FunctionSignature[func(io.Writer) *pktline.Writer](t, pktline.NewWriter)
	structural.FunctionSignature[func(io.Writer, pktline.WriterOptions) (*pktline.Writer, error)](t, pktline.NewWriterWithOptions)
	structural.FunctionSignature[func(*pktline.Writer, pktline.SidebandMode) (*pktline.SidebandMux, error)](t, pktline.NewSidebandMux)
	structural.FunctionSignature[func(context.Context, pktline.Band, string) (int, error)](t, (*pktline.SidebandMux)(nil).WriteText)
	structural.FunctionSignature[func(context.Context) error](t, (*pktline.SidebandMux)(nil).Delim)
	structural.FunctionSignature[func(*pktline.Reader, pktline.SidebandMode, pktline.ProgressSink) (*pktline.SidebandDemux, error)](t, pktline.NewSidebandDemux)
	structural.FunctionSignature[func(context.Context) (pktline.Packet, error)](t, (*pktline.SidebandDemux)(nil).ReadPacket)
	structural.FunctionSignature[func(context.Context) (pktline.Kind, string, error)](t, (*pktline.SidebandDemux)(nil).ReadText)

	structural.ExportedData[pktline.Limits](t,
		structural.FieldOf[opt.Val[int64]]("MaxPhasePackets"),
		structural.FieldOf[opt.Val[int64]]("MaxTotalBytes"),
		structural.FieldOf[opt.Val[time.Duration]]("IdleTimeout"),
	)
	structural.ExportedData[pktline.ReaderOptions](t,
		structural.FieldOf[string]("Service"),
		structural.FieldOf[opt.Val[int]]("Version"),
		structural.FieldOf[string]("Phase"),
		structural.FieldOf[opt.Val[int]]("MaxPacketLength"),
		structural.FieldOf[pktline.Limits]("Limits"),
	)
	structural.ExportedData[pktline.WriterOptions](t,
		structural.FieldOf[string]("Service"),
		structural.FieldOf[opt.Val[int]]("Version"),
		structural.FieldOf[string]("Phase"),
		structural.FieldOf[opt.Val[int]]("MaxPacketLength"),
		structural.FieldOf[pktline.Limits]("Limits"),
	)

	assertComparableType[filterproto.ErrorKind]()
	assertComparableType[filterproto.FailureReason]()
	assertComparableType[filterproto.Capability]()
	assertComparableType[filterproto.Direction]()
	assertComparableType[filterproto.ResponseStatus]()
	assertComparableType[filterproto.CheckoutMetadata]()
	assertComparableType[filterproto.Request]()
	assertComparableType[filterproto.ClientOptions]()
	assertComparableType[filterproto.ServerOptions]()
	assertComparableType[filterproto.KeyValue]()
	assertComparableType[filterproto.DirectionAbsentError]()
	assertComparableType[filterproto.InvalidOptionsError]()

	structural.Implements[filterproto.Dialer](t, (filterproto.DialerFunc)(nil))
	structural.Implements[filterproto.Handler](t, (filterproto.HandlerFunc)(nil))
	structural.Implements[filterproto.Conn](t, filterproto.NewStreamConn(nil, nil, nil))

	structural.FunctionSignature[func(string) (filterproto.Capability, bool)](t, filterproto.ParseCapability)
	structural.FunctionSignature[func(string) (filterproto.Direction, bool)](t, filterproto.ParseDirection)
	structural.FunctionSignature[func(context.Context, *pktline.Reader, *pktline.Writer, string, filterproto.Capability) (filterproto.Capability, error)](t, filterproto.HandshakeClient)
	structural.FunctionSignature[func(context.Context, *pktline.Reader, *pktline.Writer, filterproto.Capability) (filterproto.Capability, error)](t, filterproto.HandshakeServer)
	structural.FunctionSignature[func(context.Context, *pktline.Reader, string, string, filterproto.Direction, string) (string, error)](t, filterproto.ReadStatusList)
	structural.FunctionSignature[func(io.Reader, io.Writer, func() error) filterproto.Conn](t, filterproto.NewStreamConn)
	structural.FunctionSignature[func() filterproto.ClientOptions](t, filterproto.DefaultClientOptions)
	structural.FunctionSignature[func(filterproto.Dialer, filterproto.ClientOptions) (*filterproto.Client, error)](t, filterproto.NewClient)
	structural.FunctionSignature[func(filterproto.Conn, filterproto.ClientOptions) (*filterproto.Client, error)](t, filterproto.NewClientConn)
	structural.FunctionSignature[func(context.Context) (filterproto.Capability, error)](t, (*filterproto.Client)(nil).Capabilities)
	structural.FunctionSignature[func(context.Context, filterproto.Request, io.Reader) (io.ReadCloser, bool, error)](t, (*filterproto.Client)(nil).Start)
	structural.FunctionSignature[func(context.Context, filterproto.Request, io.Reader) (io.ReadCloser, error)](t, (*filterproto.Client)(nil).Convert)
	structural.FunctionSignature[func() []string](t, (*filterproto.Client)(nil).PendingPaths)
	structural.FunctionSignature[func(context.Context) error](t, (*filterproto.Client)(nil).DrainDelayed)
	structural.FunctionSignature[func() error](t, (*filterproto.Client)(nil).Close)
	structural.FunctionSignature[func() filterproto.ServerOptions](t, filterproto.DefaultServerOptions)
	structural.FunctionSignature[func(context.Context, io.Reader, io.Writer, filterproto.Handler, filterproto.ServerOptions) error](t, filterproto.Serve)

	structural.ExportedData[filterproto.CheckoutMetadata](t,
		structural.FieldOf[reference.Name]("Ref"),
		structural.FieldOf[object.ID]("Treeish"),
		structural.FieldOf[object.ID]("Blob"),
	)
	structural.ExportedData[filterproto.Request](t,
		structural.FieldOf[filterproto.Direction]("Direction"),
		structural.FieldOf[string]("Pathname"),
		structural.FieldOf[filterproto.CheckoutMetadata]("Metadata"),
		structural.FieldOf[bool]("CanDelay"),
	)
	structural.ExportedData[filterproto.ClientOptions](t,
		structural.FieldOf[string]("Driver"),
		structural.FieldOf[filterproto.Capability]("Capabilities"),
	)
	structural.ExportedData[filterproto.ServerOptions](t,
		structural.FieldOf[filterproto.Capability]("Capabilities"),
		structural.FieldOf[object.Format]("Format"),
	)
	structural.ExportedData[filterproto.Response](t,
		structural.FieldOf[filterproto.ResponseStatus]("Status"),
		structural.FieldOf[io.Reader]("Content"),
		structural.FieldOf[filterproto.ResponseStatus]("FinalStatus"),
	)
}

// TestWorktreeRulesStructuralContracts proves the explicit, OS-free rule-set
// contracts for Tier 3 rules/attr and rules/gitignore along with pattern/wildmatch
// rule-origin and attribute-pattern helpers (REQ-worktree-rules-explicit,
// REQ-worktree-rules-sources, REQ-worktree-rules-name-kind,
// REQ-worktree-rules-name-data).
func TestWorktreeRulesStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-rules-explicit",
		"REQ-worktree-rules-sources",
		"REQ-worktree-rules-name-kind",
		"REQ-worktree-rules-name-data",
	)

	structural.NoImport(t, mod+"/rules/attr",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
		mod+"/rules/gitignore",
	)
	structural.NoImport(t, mod+"/rules/gitignore",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
		mod+"/rules/attr",
	)

	assertComparableType[wildmatch.PathRuleMatch]()
	structural.FunctionSignature[func() wildmatch.PathPatternOptions](t, wildmatch.DefaultPathPatternOptions)
	structural.FunctionSignature[func([]byte) bool](t, wildmatch.ExceedsMaxPatternSize)
	structural.FunctionSignature[func([]string, wildmatch.PathPatternOptions) *wildmatch.PathPatternList](t, wildmatch.ParseInlinePatterns)
	structural.FunctionSignature[func(string, string, bool) (wildmatch.AttributePattern, bool)](t, wildmatch.CompileAttributePattern)
	structural.FunctionSignature[func(string, bool) wildmatch.PathRuleMatch](t, (*wildmatch.PathPatternList)(nil).MatchDetail)
	structural.ExportedData[wildmatch.PathRuleMatch](t,
		structural.FieldOf[pattern.PatternDecision]("Decision"),
		structural.FieldOf[int]("Line"),
		structural.FieldOf[string]("Pattern"),
	)

	assertComparableType[attr.ErrorKind]()
	assertComparableType[attr.InvalidNameError]()
	assertComparableType[attr.SourceKind]()
	assertComparableType[attr.SimpleOrigin]()
	assertComparableType[attr.MacroStep]()
	assertComparableType[attr.DiagnosticKind]()
	assertComparableType[attr.Diagnostic]()
	assertComparableType[attr.Assignment]()
	assertComparableType[attr.SubjectKind]()
	assertComparableType[attr.ModeDirection]()

	structural.Implements[attr.Reader](t, (*attr.RuleSet)(nil))
	structural.Implements[attr.TreeSource](t, (attr.TreeSourceFunc)(nil))
	structural.Implements[attr.SubmoduleHEADProbe](t, (attr.SubmoduleHEADProbeFunc)(nil))

	structural.FunctionSignature[func([]byte, attr.ParseOptions) attr.ParseResult](t, attr.ParseSource)
	structural.FunctionSignature[func(worktree.Workspace) attr.TreeSource](t, attr.WorkspaceTreeSource)
	structural.FunctionSignature[func(index.Reader, object.Reader) attr.TreeSource](t, attr.IndexTreeSource)
	structural.FunctionSignature[func(*index.Index, object.Reader) attr.TreeSource](t, attr.IndexSnapshotSource)
	structural.FunctionSignature[func(object.Tree, object.Reader) attr.TreeSource](t, attr.ObjectTreeSource)
	structural.FunctionSignature[func(map[string]attr.ByteTreeEntry) attr.TreeSource](t, attr.BytesTreeSource)
	structural.FunctionSignature[func(...attr.TreeSource) attr.TreeSource](t, attr.FallbackTreeSource)
	structural.FunctionSignature[func(attr.SourceKind, string, []byte) attr.Source](t, attr.NewBytesSource)
	structural.FunctionSignature[func(attr.SourceKind, string, func(context.Context) (attr.SourceData, error)) attr.Source](t, attr.NewSource)
	structural.FunctionSignature[func() attr.Options](t, attr.DefaultOptions)
	structural.FunctionSignature[func(context.Context, attr.Options) (*attr.RuleSet, error)](t, attr.NewRuleSet)
	structural.FunctionSignature[func(context.Context, string, attr.SubjectKind, []string) (attr.QueryResult, error)](t, (*attr.RuleSet)(nil).Query)
	structural.FunctionSignature[func(context.Context, string, attr.SubjectKind) (attr.QueryResult, error)](t, (*attr.RuleSet)(nil).QueryAll)

	structural.ExportedData[attr.Options](t,
		structural.FieldOf[attr.TreeSource]("Tree"),
		structural.FieldOf[[]attr.Source]("LocalSources"),
		structural.FieldOf[[]attr.Source]("UserSources"),
		structural.FieldOf[[]attr.Source]("SystemSources"),
		structural.FieldOf[bool]("CaseFold"),
		structural.FieldOf[bool]("CacheSources"),
		structural.FieldOf[attr.ModeDirection]("ModeDirection"),
		structural.FieldOf[worktree.Workspace]("Workspace"),
		structural.FieldOf[index.Reader]("Index"),
		structural.FieldOf[attr.SubmoduleHEADProbe]("SubmoduleProbe"),
	)

	assertComparableType[gitignore.ErrorKind]()
	assertComparableType[gitignore.LimitExceededError]()
	assertComparableType[gitignore.SourceKind]()
	assertComparableType[gitignore.Origin]()
	assertComparableType[gitignore.DiagnosticKind]()
	assertComparableType[gitignore.Diagnostic]()

	structural.Implements[worktree.Ignore](t, (*gitignore.Matcher)(nil))
	structural.Implements[gitignore.TreeSource](t, (gitignore.TreeSourceFunc)(nil))

	structural.FunctionSignature[func([]byte, int64) (int64, bool)](t, gitignore.EffectiveSourceSize)
	structural.FunctionSignature[func(worktree.Workspace) gitignore.TreeSource](t, gitignore.WorkspaceTreeSource)
	structural.FunctionSignature[func(index.Reader, object.Reader) gitignore.TreeSource](t, gitignore.IndexSkipWorktreeSource)
	structural.FunctionSignature[func(*index.Index, object.Reader) gitignore.TreeSource](t, gitignore.IndexSnapshotSkipWorktreeSource)
	structural.FunctionSignature[func(index.Reader, object.Reader) gitignore.TreeSource](t, gitignore.IndexTreeSource)
	structural.FunctionSignature[func(*index.Index, object.Reader) gitignore.TreeSource](t, gitignore.IndexSnapshotSource)
	structural.FunctionSignature[func(object.Tree, object.Reader) gitignore.TreeSource](t, gitignore.ObjectTreeSource)
	structural.FunctionSignature[func(map[string]gitignore.ByteTreeEntry) gitignore.TreeSource](t, gitignore.BytesTreeSource)
	structural.FunctionSignature[func(...gitignore.TreeSource) gitignore.TreeSource](t, gitignore.FallbackTreeSource)
	structural.FunctionSignature[func(gitignore.SourceKind, string, []byte) gitignore.Source](t, gitignore.NewBytesSource)
	structural.FunctionSignature[func(gitignore.SourceKind, string, func(context.Context) (gitignore.SourceData, error)) gitignore.Source](t, gitignore.NewSource)
	structural.FunctionSignature[func(gitignore.Source) gitignore.ExternalEntry](t, gitignore.ExplicitExternal)
	structural.FunctionSignature[func() gitignore.ExternalEntry](t, gitignore.StandardExcludes)
	structural.FunctionSignature[func() bool](t, (gitignore.ExternalEntry{}).IsStandard)
	structural.FunctionSignature[func() gitignore.Source](t, (gitignore.ExternalEntry{}).Source)
	structural.FunctionSignature[func([]gitignore.ExternalEntry, gitignore.Source, gitignore.Source) []gitignore.Source](t, gitignore.ExpandExternalEntries)
	structural.FunctionSignature[func() gitignore.Options](t, gitignore.DefaultOptions)
	structural.FunctionSignature[func(context.Context, gitignore.Options) (*gitignore.Matcher, error)](t, gitignore.NewMatcher)
	structural.FunctionSignature[func(context.Context, string, bool) (gitignore.Result, error)](t, (*gitignore.Matcher)(nil).Check)

	structural.ExportedData[gitignore.Options](t,
		structural.FieldOf[gitignore.TreeSource]("Tree"),
		structural.FieldOf[[]gitignore.InlineSource]("InlineSources"),
		structural.FieldOf[[]gitignore.Source]("ExternalSources"),
		structural.FieldOf[bool]("CaseFold"),
		structural.FieldOf[bool]("CacheSources"),
	)
}

// TestSubmoduleAndMailmapRulesStructuralContracts proves the OS-free, narrow-seam
// contracts for Tier 3 rules/submodule and rules/mailmap (REQ-submodule-kinds,
// REQ-mailmap-inputs).
func TestSubmoduleAndMailmapRulesStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-kinds",
		"REQ-mailmap-inputs",
	)

	structural.NoImport(t, mod+"/rules/submodule",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
		mod+"/rules/mailmap",
	)
	structural.NoImport(t, mod+"/rules/mailmap",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
		mod+"/rules/submodule",
	)

	assertComparableType[submodule.ErrorKind]()
	assertComparableType[submodule.UnsafeCause]()
	assertComparableType[submodule.UpdateKind]()
	assertComparableType[submodule.UpdateStrategy]()
	assertComparableType[submodule.IgnoreMode]()
	assertComparableType[submodule.FetchRecurseMode]()
	assertComparableType[submodule.WarningKind]()
	assertComparableType[submodule.DeclarationWarning]()
	assertComparableType[submodule.ParseOptions]()
	assertComparableType[submodule.ViewPaths]()
	assertComparableType[submodule.DeclarationEdit]()

	structural.Implements[submodule.CandidateCheck](t, (submodule.CandidateCheckFunc)(nil))
	structural.Implements[submodule.GitDirNamer](t, (submodule.GitDirNamerFunc)(nil))

	structural.FunctionSignature[func(string) (submodule.UnsafeCause, bool)](t, submodule.CheckName)
	structural.FunctionSignature[func(string) (submodule.UnsafeCause, bool)](t, submodule.CheckPath)
	structural.FunctionSignature[func(string) (submodule.UnsafeCause, bool)](t, submodule.CheckURL)
	structural.FunctionSignature[func(submodule.Declaration) *submodule.UnsafeDeclarationError](t, submodule.ValidateDeclaration)
	structural.FunctionSignature[func(context.Context, worktree.Workspace, string, string) error](t, submodule.ValidateWorkspacePath)
	structural.FunctionSignature[func() submodule.ParseOptions](t, submodule.DefaultParseOptions)
	structural.FunctionSignature[func([]byte, submodule.ParseOptions) (*submodule.DeclarationSet, error)](t, submodule.ParseDeclarations)
	structural.FunctionSignature[func(context.Context, object.Tree, object.Reader) (*submodule.DeclarationSet, error)](t, submodule.ReadDeclarationsFromTree)
	structural.FunctionSignature[func(context.Context, index.Reader, object.Reader) (*submodule.DeclarationSet, error)](t, submodule.ReadDeclarationsFromIndex)
	structural.FunctionSignature[func(context.Context, worktree.Workspace) (*submodule.DeclarationSet, error)](t, submodule.ReadDeclarationsFromWorkspace)
	structural.FunctionSignature[func(string) bool](t, submodule.IsRelativeURL)
	structural.FunctionSignature[func(string, string, string) (string, error)](t, submodule.ResolveRelativeURL)
	structural.FunctionSignature[func(string) (string, error)](t, submodule.UpPath)
	structural.FunctionSignature[func(string) (string, error)](t, submodule.DefaultPathFromURL)
	structural.FunctionSignature[func(string, string, string) error](t, submodule.ValidateConfiguredGitDir)
	structural.FunctionSignature[func(string, submodule.ViewPaths) (string, error)](t, submodule.ResolveGitDirMapping)
	structural.FunctionSignature[func() submodule.GitDirNamer](t, submodule.DefaultGitDirNamer)
	structural.FunctionSignature[func(string, object.Format) ([]string, error)](t, submodule.DefaultGitDirCandidates)
	structural.FunctionSignature[func(string, object.Format, submodule.CandidateState, submodule.CandidateCheck) (string, string, error)](t, submodule.SelectDefaultGitDir)
	structural.FunctionSignature[func(string, object.Format, submodule.CandidateState, submodule.GitDirNamer, submodule.CandidateCheck) (string, string, error)](t, submodule.SelectGitDir)
	structural.FunctionSignature[func(string, string, []string, bool) error](t, submodule.CheckModuleAreaOverlap)
	structural.FunctionSignature[func(string, string, map[string]string, bool) error](t, submodule.CheckMappingCollision)
	structural.FunctionSignature[func(string, string, string) ([]byte, string, error)](t, submodule.FormatAbsorbedLinks)
	structural.FunctionSignature[func(context.Context, []byte, submodule.DeclarationEdit) ([]byte, error)](t, submodule.SetDeclaration)
	structural.FunctionSignature[func(context.Context, []byte, string, string) ([]byte, error)](t, submodule.SetDeclarationURL)
	structural.FunctionSignature[func(context.Context, []byte, string, string, bool) ([]byte, error)](t, submodule.SetDeclarationBranch)
	structural.FunctionSignature[func(context.Context, []byte, string, string) ([]byte, error)](t, submodule.SetDeclarationPath)
	structural.FunctionSignature[func(context.Context, []byte, string) ([]byte, bool, error)](t, submodule.RemoveDeclaration)

	structural.ExportedData[submodule.CandidateState](t,
		structural.FieldOf[submodule.ViewPaths]("View"),
		structural.FieldOf[[]string]("SiblingModuleEntries"),
		structural.FieldOf[map[string]string]("ExistingMappings"),
		structural.FieldOf[[]string]("ExistingModuleRepos"),
		structural.FieldOf[bool]("CaseFold"),
	)
	structural.ExportedData[submodule.DeclarationEdit](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[string]("Path"),
		structural.FieldOf[string]("URL"),
		structural.FieldOf[string]("Branch"),
	)

	assertComparableType[mailmap.ErrorKind]()
	assertComparableType[mailmap.SourceKind]()
	assertComparableType[mailmap.SourceOrigin]()
	assertComparableType[mailmap.Entry]()
	assertComparableType[mailmap.Identity]()

	structural.Implements[mailmap.IdentityMapper](t, (*mailmap.Mailmap)(nil))
	structural.Implements[mailmap.IdentityMapper](t, (mailmap.IdentityMapperFunc)(nil))
	structural.Implements[mailmap.BlobResolver](t, (mailmap.BlobResolverFunc)(nil))
	structural.Implements[mailmap.FileOpener](t, (mailmap.FileOpenerFunc)(nil))

	structural.FunctionSignature[func([]byte, mailmap.SourceOrigin) []mailmap.Entry](t, mailmap.ParseBytes)
	structural.FunctionSignature[func([]mailmap.Entry) *mailmap.Mailmap](t, mailmap.NewFromEntries)
	structural.FunctionSignature[func(string, string) mailmap.Identity](t, (*mailmap.Mailmap)(nil).MapIdentity)
	structural.FunctionSignature[func(object.Identity) object.Identity](t, (*mailmap.Mailmap)(nil).MapObjectIdentity)
	structural.FunctionSignature[func([]byte, mailmap.SourceOrigin) mailmap.Source](t, mailmap.BytesSource)
	structural.FunctionSignature[func(worktree.Workspace, mailmap.SourceOrigin) mailmap.Source](t, mailmap.WorktreeSource)
	structural.FunctionSignature[func(object.Tree, object.Reader, mailmap.SourceOrigin) mailmap.Source](t, mailmap.TreeSource)
	structural.FunctionSignature[func(object.Object, object.Reader, mailmap.SourceOrigin) mailmap.Source](t, mailmap.ObjectSource)
	structural.FunctionSignature[func(string, mailmap.BlobResolver, object.Reader, mailmap.SourceOrigin) mailmap.Source](t, mailmap.BlobSpecSource)
	structural.FunctionSignature[func(mailmap.FileOpener, mailmap.SourceOrigin) mailmap.Source](t, mailmap.ExternalFileSource)
	structural.FunctionSignature[func(context.Context, ...mailmap.Source) (*mailmap.Mailmap, error)](t, mailmap.Assemble)
	structural.FunctionSignature[func() mailmap.CompatibilityOptions](t, mailmap.DefaultCompatibilityOptions)
	structural.FunctionSignature[func(context.Context, mailmap.CompatibilityOptions) (*mailmap.Mailmap, error)](t, mailmap.AssembleCompatibility)

	structural.ExportedData[mailmap.CompatibilityOptions](t,
		structural.FieldOf[bool]("Bare"),
		structural.FieldOf[worktree.Workspace]("Worktree"),
		structural.FieldOf[mailmap.SourceOrigin]("WorktreeOrigin"),
		structural.FieldOf[object.Tree]("Tree"),
		structural.FieldOf[mailmap.SourceOrigin]("TreeOrigin"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[opt.Val[string]]("BlobSpec"),
		structural.FieldOf[mailmap.SourceOrigin]("BlobOrigin"),
		structural.FieldOf[mailmap.BlobResolver]("BlobResolver"),
		structural.FieldOf[mailmap.FileOpener]("File"),
		structural.FieldOf[mailmap.SourceOrigin]("FileOrigin"),
	)
}

// TestContentFilterAndConfigWorktreeStructuralContracts proves the OS-free,
// config-free pure conversion seams in Tier 3 rules/filter and the explicit
// configuration/host translation seams in Tier 3 config/repo
// (REQ-content-filter-pipeline, REQ-content-filter-resolved,
// REQ-content-filter-kinds, REQ-content-filter-command-config,
// REQ-worktree-rules-user-files, REQ-submodule-choice, REQ-mailmap-config).
func TestContentFilterAndConfigWorktreeStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-pipeline",
		"REQ-content-filter-resolved",
		"REQ-content-filter-kinds",
		"REQ-content-filter-command-config",
		"REQ-worktree-rules-user-files",
		"REQ-submodule-choice",
		"REQ-mailmap-config",
	)

	structural.NoImport(t, mod+"/rules/filter",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)
	structural.NoImport(t, mod+"/config/repo",
		mod+"/porcelain/...",
	)

	assertComparableType[filter.ErrorKind]()
	assertComparableType[filter.AutoCRLFMode]()
	assertComparableType[filter.EOLStyle]()
	assertComparableType[filter.SafetyMode]()
	assertComparableType[filter.EOLOptions]()
	assertComparableType[filter.TextMode]()
	assertComparableType[filter.EOLAction]()
	assertComparableType[filter.TextStats]()
	assertComparableType[filter.LossKind]()
	assertComparableType[filter.SafetyFinding]()
	assertComparableType[filter.ByteOrder]()
	assertComparableType[filter.EncodingDirection]()
	assertComparableType[filter.DriverFallbackKind]()
	assertComparableType[filter.StepContext]()
	assertComparableType[filter.ReplayEvidence]()
	assertComparableType[filter.ResolvedAttributes]()

	structural.Implements[worktree.Filter](t, (*filter.Converter)(nil))
	structural.Implements[filter.EncodingConverter](t, (*filter.UnicodeConverter)(nil))
	structural.Implements[filter.RoundTripChecker](t, (filter.RoundTripCheckerFunc)(nil))
	structural.Implements[filter.DriverStream](t, (filter.DriverStreamFunc)(nil))
	structural.Implements[filter.DriverRegistry](t, (filter.DriverRegistryFunc)(nil))

	structural.FunctionSignature[func() filter.EOLOptions](t, filter.DefaultEOLOptions)
	structural.FunctionSignature[func([]byte) filter.TextStats](t, filter.ScanTextStats)
	structural.FunctionSignature[func(string, string) bool](t, filter.SameUTFEncoding)
	structural.FunctionSignature[func(string) bool](t, filter.IsUTF8Encoding)
	structural.FunctionSignature[func(filter.ByteOrder) (*filter.UnicodeConverter, error)](t, filter.NewUnicodeConverter)
	structural.FunctionSignature[func() *filter.UnicodeConverter](t, filter.DefaultUnicodeConverter)
	structural.FunctionSignature[func([]byte) []byte](t, filter.CollapseIdent)
	structural.FunctionSignature[func([]byte, object.ID) ([]byte, error)](t, filter.ExpandIdent)
	structural.FunctionSignature[func(map[string]filter.Driver) filter.DriverRegistry](t, filter.MapDriverRegistry)
	structural.FunctionSignature[func(...filter.Step) *filter.Pipeline](t, filter.NewPipeline)
	structural.FunctionSignature[func(object.Format) filter.Options](t, filter.DefaultOptions)
	structural.FunctionSignature[func(filter.Options) *filter.Converter](t, filter.NewConverter)

	structural.ExportedData[filter.EOLOptions](t,
		structural.FieldOf[filter.AutoCRLFMode]("AutoCRLF"),
		structural.FieldOf[filter.EOLStyle]("Output"),
		structural.FieldOf[filter.EOLStyle]("Native"),
		structural.FieldOf[filter.SafetyMode]("Safety"),
	)
	structural.ExportedData[filter.Driver](t,
		structural.FieldOf[bool]("Required"),
		structural.FieldOf[filter.DriverStream]("Clean"),
		structural.FieldOf[filter.DriverStream]("Smudge"),
	)
	structural.ExportedData[filter.Options](t,
		structural.FieldOf[attr.Reader]("Attrs"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[filter.EOLOptions]("EOL"),
		structural.FieldOf[filter.EncodingConverter]("Encoding"),
		structural.FieldOf[filter.RoundTripChecker]("RoundTrip"),
		structural.FieldOf[filter.DriverRegistry]("Drivers"),
		structural.FieldOf[bool]("AllowMissingDriver"),
		structural.FieldOf[bool]("AllowFailedDriver"),
	)

	assertComparableType[repo.SafeCRLFSetting]()
	assertComparableType[repo.SafetyContext]()
	assertComparableType[repo.EOLConfig]()
	assertComparableType[repo.RuleProfile]()
	assertComparableType[repo.AttrSelectionMode]()
	assertComparableType[repo.FilterDriverConfig]()
	assertComparableType[submodule.Choice]()
	assertComparableType[repo.MailmapConfig]()

	structural.Implements[filter.DriverRegistry](t, (*repo.FilterDriverSet)(nil))
	structural.Implements[repo.TreeResolver](t, (repo.TreeResolverFunc)(nil))
	structural.Implements[config.HostFileReader](t, (config.HostFileReaderFunc)(nil))

	structural.FunctionSignature[func() repo.EOLConfig](t, repo.DefaultEOLConfig)
	structural.FunctionSignature[func(*config.View) (repo.EOLConfig, error)](t, repo.TranslateEOLConfig)
	structural.FunctionSignature[func(string, string) bool](t, repo.MatchRoundTripEncoding)
	structural.FunctionSignature[func(*config.View) (map[string]repo.FilterDriverConfig, error)](t, repo.TranslateFilterDrivers)
	structural.FunctionSignature[func() repo.FilterDriverBuildOptions](t, repo.DefaultFilterDriverBuildOptions)
	structural.FunctionSignature[func(map[string]repo.FilterDriverConfig, repo.FilterDriverBuildOptions) *repo.FilterDriverSet](t, repo.BuildFilterDrivers)
	structural.FunctionSignature[func(*config.View, string) (string, config.Origin, error)](t, repo.LookupSubmoduleGitDir)
	structural.FunctionSignature[func(*config.View, string) (bool, bool, error)](t, repo.MatchesAddActivePatterns)
	structural.FunctionSignature[func(context.Context, *config.View, config.PathContext, host.Environment, repo.RuleProfile) (string, bool, error)](t, repo.ResolveUserExcludesPath)
	structural.FunctionSignature[func(context.Context, *config.View, config.PathContext, host.Environment, repo.RuleProfile) (string, bool, error)](t, repo.ResolveUserAttributesPath)
	structural.FunctionSignature[func(context.Context, *config.View, config.PathContext) (repo.MailmapConfig, error)](t, repo.TranslateMailmapConfig)

	structural.ExportedData[submodule.Choice](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[bool]("Active"),
		structural.FieldOf[bool]("HasActive"),
		structural.FieldOf[string]("URL"),
		structural.FieldOf[urlpolicy.Origin]("URLOrigin"),
		structural.FieldOf[bool]("HasURL"),
		structural.FieldOf[bool]("HasConfiguredURL"),
		structural.FieldOf[submodule.UpdateStrategy]("Update"),
		structural.FieldOf[bool]("HasConfiguredUpdate"),
		structural.FieldOf[submodule.IgnoreMode]("Ignore"),
		structural.FieldOf[string]("Branch"),
		structural.FieldOf[bool]("HasBranch"),
		structural.FieldOf[bool]("HasConfiguredBranch"),
		structural.FieldOf[bool]("RecommendShallow"),
		structural.FieldOf[bool]("HasRecommendShallow"),
		structural.FieldOf[submodule.FetchRecurseMode]("FetchRecurse"),
	)
}

// TestMergeTextStructuralContracts proves the OS-free, store-free, config-free
// three-way content merge seams in Tier 1 merge/text
// (REQ-merge-content-profile-scope, REQ-merge-content-analysis-separation,
// REQ-merge-content-inputs, REQ-merge-content-context,
// REQ-merge-content-values, REQ-merge-content-depth, REQ-merge-content-status,
// REQ-merge-content-algorithm-validation, REQ-merge-content-resolver,
// REQ-merge-content-resolver-scope, REQ-merge-content-presenter,
// REQ-merge-content-drivers, REQ-merge-content-driver-contract,
// REQ-merge-content-bound, REQ-merge-content-no-write).
func TestMergeTextStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-profile-scope",
		"REQ-merge-content-analysis-separation",
		"REQ-merge-content-inputs",
		"REQ-merge-content-context",
		"REQ-merge-content-values",
		"REQ-merge-content-depth",
		"REQ-merge-content-status",
		"REQ-merge-content-algorithm-validation",
		"REQ-merge-content-resolver",
		"REQ-merge-content-resolver-scope",
		"REQ-merge-content-presenter",
		"REQ-merge-content-drivers",
		"REQ-merge-content-driver-contract",
		"REQ-merge-content-bound",
		"REQ-merge-content-no-write",
	)

	structural.NoImport(t, mod+"/merge/text",
		"os/exec",
		"path/filepath",
		"regexp",
		mod+"/lib/base85",
		mod+"/lib/check",
		mod+"/lib/ewah",
		mod+"/lib/filetree",
		mod+"/lib/fsio",
		mod+"/lib/iobound",
		mod+"/lib/lockfile",
		mod+"/lib/quote",
		mod+"/lib/varint",
		mod+"/lib/whitespace",
		mod+"/lib/zlibstream",
		mod+"/object/delta",
		mod+"/object/gc",
		mod+"/object/loose",
		mod+"/object/multi",
		mod+"/object/pack",
		mod+"/object/promisor",
		mod+"/object/repack",
		mod+"/object/signature",
		mod+"/object/translate",
		mod+"/reference",
		mod+"/reference/...",
		mod+"/index",
		mod+"/index/...",
		mod+"/worktree",
		mod+"/worktree/...",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/policy/...",
		mod+"/syntax/...",
		mod+"/rules/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)

	assertComparableType[mergetext.ErrorKind]()
	assertComparableType[mergetext.SeamRole]()
	assertComparableType[mergetext.Profile]()
	assertComparableType[mergetext.Classification]()
	assertComparableType[mergetext.ConflictStyle]()
	assertComparableType[mergetext.Favor]()
	assertComparableType[mergetext.MergeAttrMode]()
	assertComparableType[mergetext.MergeAttr]()
	assertComparableType[mergetext.PathAttributes]()
	assertComparableType[mergetext.MarkerSizeNotice]()
	assertComparableType[mergetext.RegionKind]()
	assertComparableType[mergetext.Region]()
	assertComparableType[mergetext.Conflict]()
	assertComparableType[mergetext.DriverChoice]()
	assertComparableType[mergetext.SettlementKind]()
	assertComparableType[mergetext.Settlement]()
	assertComparableType[mergetext.InvalidMergeOptionsError]()
	assertComparableType[mergetext.InvalidSeamAnswerError]()
	assertComparableType[mergetext.DriverResultTooLargeError]()
	assertComparableType[mergetext.MergeSeamFailedError]()

	structural.Implements[mergetext.AttributeResolver](t, (mergetext.AttributeResolverFunc)(nil))
	structural.Implements[mergetext.RegionPolicy](t, (mergetext.RegionPolicyFunc)(nil))
	structural.Implements[mergetext.Resolver](t, (mergetext.ResolverFunc)(nil))
	structural.Implements[mergetext.Presenter](t, (mergetext.PresenterFunc)(nil))
	structural.Implements[mergetext.Driver](t, (mergetext.DriverFunc)(nil))
	structural.Implements[mergetext.DriverSelector](t, (mergetext.DriverSelectorFunc)(nil))

	structural.FunctionSignature[func() mergetext.Options](t, mergetext.DefaultOptions)
	structural.FunctionSignature[func() mergetext.RenderOptions](t, mergetext.DefaultRenderOptions)
	structural.FunctionSignature[func(mergetext.Options, mergetext.Request) error](t, mergetext.ValidateOptions)
	structural.FunctionSignature[func(string, string) (int, *mergetext.MarkerSizeNotice)](t, mergetext.ParseMarkerSizeAttribute)
	structural.FunctionSignature[func(mergetext.PathAttributes) mergetext.AttributeResolver](t, mergetext.StaticAttributes)
	structural.FunctionSignature[func() mergetext.RegionPolicy](t, mergetext.DefaultRegionPolicy)
	structural.FunctionSignature[func(mergetext.Favor) mergetext.Resolver](t, mergetext.FavorResolver)
	structural.FunctionSignature[func() mergetext.Resolver](t, mergetext.OursResolver)
	structural.FunctionSignature[func() mergetext.Resolver](t, mergetext.TheirsResolver)
	structural.FunctionSignature[func() mergetext.Resolver](t, mergetext.UnionResolver)
	structural.FunctionSignature[func() mergetext.Presenter](t, mergetext.DefaultPresenter)
	structural.FunctionSignature[func() mergetext.Driver](t, mergetext.BinaryDriver)
	structural.FunctionSignature[func(mergetext.Options) mergetext.Driver](t, mergetext.LineDriver)
	structural.FunctionSignature[func(mergetext.Options) mergetext.Driver](t, mergetext.UnionDriver)
	structural.FunctionSignature[func(mergetext.Options, string, mergetext.Driver) (mergetext.Options, error)](t, mergetext.WithDefaultDriver)
	structural.FunctionSignature[func(mergetext.Options, func(context.Context, string) (string, bool, error), ...mergetext.NamedDriver) (mergetext.Options, error)](t, mergetext.WithPathDrivers)
	structural.FunctionSignature[func(...mergetext.NamedDriver) (*mergetext.DriverSet, error)](t, mergetext.DefaultDriverSet)
	structural.FunctionSignature[func(map[string]mergetext.Driver, ...mergetext.NamedDriver) (*mergetext.DriverSet, error)](t, mergetext.NewDriverSet)
	structural.FunctionSignature[func(string) mergetext.DriverChoice](t, mergetext.SelectDriverName)
	structural.FunctionSignature[func(string) mergetext.DriverChoice](t, mergetext.SelectBuiltinDriver)
	structural.FunctionSignature[func(string) mergetext.DriverSelector](t, mergetext.DefaultSelector)
	structural.FunctionSignature[func(context.Context, mergetext.Options, mergetext.Request) (*mergetext.Analysis, error)](t, mergetext.Analyze)
	structural.FunctionSignature[func(context.Context, *mergetext.Analysis, mergetext.RenderOptions) (mergetext.Result, error)](t, mergetext.Render)
	structural.FunctionSignature[func(context.Context, mergetext.Options, mergetext.Request) (mergetext.Result, error)](t, mergetext.Merge)

	structural.ExportedData[mergetext.Options](t,
		structural.FieldOf[lines.Algorithm]("Algorithm"),
		structural.FieldOf[lines.IdentityRule]("Identity"),
		structural.FieldOf[bool]("IndentHeuristic"),
		structural.FieldOf[mergetext.Profile]("Profile"),
		structural.FieldOf[mergetext.Classification]("Classification"),
		structural.FieldOf[opt.Val[int64]]("MaxInputSize"),
		structural.FieldOf[mergetext.ConflictStyle]("Style"),
		structural.FieldOf[int]("MarkerSize"),
		structural.FieldOf[mergetext.Favor]("Favor"),
		structural.FieldOf[mergetext.RegionPolicy]("RegionPolicy"),
		structural.FieldOf[mergetext.Resolver]("Resolver"),
		structural.FieldOf[mergetext.Presenter]("Presenter"),
		structural.FieldOf[*mergetext.DriverSet]("Drivers"),
		structural.FieldOf[mergetext.DriverSelector]("Selector"),
		structural.FieldOf[mergetext.AttributeResolver]("Attributes"),
		structural.FieldOf[opt.Val[int64]]("MaxResultSize"),
	)
}

// TestPatchApplyStructuralContracts proves the Tier 1 destination-free patch
// application boundaries, narrow TargetSource / ThreeWayMerger / ThreeWayPresenter
// / HunkSelector / WhitespaceRuleResolver / PathSafetyPolicy seams, plain-value
// ApplyOptions, tree installation, and Tier 3 config/repo apply.* translation
// (REQ-patch-apply-tier-boundary, REQ-patch-apply-byte-buffer,
// REQ-patch-apply-inputs, REQ-patch-apply-options,
// REQ-patch-apply-threeway-seam, REQ-patch-apply-install-tree,
// REQ-patch-apply-config).
func TestPatchApplyStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-tier-boundary",
		"REQ-patch-apply-byte-buffer",
		"REQ-patch-apply-inputs",
		"REQ-patch-apply-options",
		"REQ-patch-apply-unsafe-option",
		"REQ-patch-apply-threeway-seam",
		"REQ-patch-apply-install-tree",
		"REQ-patch-apply-config",
	)

	structural.NoImport(t, mod+"/diff/patch",
		"os/exec",
		"path/filepath",
		mod+"/lib/filetree",
		mod+"/lib/lockfile",
		mod+"/lib/fsio",
		mod+"/pattern/wildmatch",
		mod+"/merge/...",
		mod+"/index",
		mod+"/index/...",
		mod+"/worktree",
		mod+"/worktree/...",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/policy/...",
		mod+"/syntax/...",
		mod+"/rules/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)

	assertComparableType[patch.TargetProfile]()
	assertComparableType[patch.TargetView]()
	assertComparableType[patch.WhitespaceMatch]()
	assertComparableType[patch.WhitespaceAction]()
	assertComparableType[patch.ThreeWayPolicy]()
	assertComparableType[patch.ThreeWayFavor]()
	assertComparableType[patch.ThreeWayConflict]()
	assertComparableType[patch.ThreeWaySettlement]()
	assertComparableType[patch.ApplyFailureCondition]()
	assertComparableType[patch.PathSelectRule]()
	assertComparableType[patch.PathFailure]()
	assertComparableType[patch.HunkOutcome]()
	assertComparableType[patch.EmptyPatchRefusedError]()
	assertComparableType[patch.StaleApplicationReportError]()

	structural.Implements[patch.TargetSource](t, (patch.TargetSourceFunc)(nil))
	structural.Implements[patch.TargetSource](t, patch.MemoryTargetSource(nil))
	structural.Implements[patch.TargetSource](t, patch.TreeTargetSource(nil, nil))
	structural.Implements[patch.TargetSource](t, patch.ContentTargetSource(nil, nil))
	structural.Implements[patch.WhitespaceRuleResolver](t, (patch.WhitespaceRuleResolverFunc)(nil))
	structural.Implements[patch.WhitespaceRuleResolver](t, patch.StaticWhitespaceRule(whitespace.DefaultRule()))
	structural.Implements[patch.PathSafetyPolicy](t, (patch.PathSafetyPolicyFunc)(nil))
	structural.Implements[patch.HunkSelector](t, (patch.HunkSelectorFunc)(nil))
	structural.Implements[patch.ThreeWayMerger](t, (patch.ThreeWayMergerFunc)(nil))
	structural.Implements[patch.ThreeWayPresenter](t, (patch.ThreeWayPresenterFunc)(nil))

	structural.FunctionSignature[func() patch.ApplyOptions](t, patch.DefaultApplyOptions)
	structural.FunctionSignature[func(patch.ApplyOptions) error](t, patch.ValidateApplyOptions)
	structural.FunctionSignature[func([]byte) []byte](t, patch.RecountWire)
	structural.FunctionSignature[func(context.Context, patch.FileState, patch.FilePatch, patch.ApplyOptions) (patch.PathOutcome, error)](t, patch.ApplyBytes)
	structural.FunctionSignature[func(context.Context, patch.FileState, []byte, patch.ApplyOptions) (patch.PathOutcome, error)](t, patch.ApplyWireBytes)
	structural.FunctionSignature[func(context.Context, patch.TargetSource, object.Reader, patch.Patch, patch.ApplyOptions) (patch.ApplicationReport, error)](t, patch.Apply)
	structural.FunctionSignature[func(context.Context, patch.TargetSource, object.Reader, []byte, patch.ApplyOptions) (patch.ApplicationReport, error)](t, patch.ApplyWire)
	structural.FunctionSignature[func(context.Context, object.Format, object.Tree, object.Reader, object.Persister, patch.ApplicationReport) (patch.TreeInstallResult, error)](t, patch.InstallTree)

	structural.FunctionSignature[func(string) (patch.WhitespaceAction, bool)](t, repo.ParseApplyWhitespaceAction)
	structural.FunctionSignature[func(string) (patch.WhitespaceMatch, bool)](t, repo.ParseApplyIgnoreWhitespace)
	structural.FunctionSignature[func() repo.PatchApplyConfigInput](t, repo.DefaultPatchApplyConfigInput)
	structural.FunctionSignature[func(*config.View, repo.PatchApplyConfigInput) (patch.ApplyOptions, error)](t, repo.TranslatePatchApplyConfig)

	structural.ExportedData[patch.ApplyOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[patch.TargetProfile]("TargetProfile"),
		structural.FieldOf[bool]("Reverse"),
		structural.FieldOf[int]("StripComponents"),
		structural.FieldOf[string]("Directory"),
		structural.FieldOf[string]("PathPrefix"),
		structural.FieldOf[[]patch.PathSelectRule]("Selection"),
		structural.FieldOf[pattern.GlobCompiler]("GlobCompiler"),
		structural.FieldOf[bool]("ReduceContext"),
		structural.FieldOf[int]("MinContext"),
		structural.FieldOf[bool]("AllowZeroContext"),
		structural.FieldOf[bool]("AllowOverlap"),
		structural.FieldOf[bool]("NoAdd"),
		structural.FieldOf[patch.WhitespaceMatch]("WhitespaceMatch"),
		structural.FieldOf[patch.WhitespaceAction]("WhitespaceAction"),
		structural.FieldOf[whitespace.Rule]("WhitespaceRule"),
		structural.FieldOf[patch.WhitespaceRuleResolver]("WhitespaceResolver"),
		structural.FieldOf[bool]("InaccurateEOF"),
		structural.FieldOf[bool]("Recount"),
		structural.FieldOf[bool]("Reject"),
		structural.FieldOf[bool]("AllowEmpty"),
		structural.FieldOf[bool]("CheckOnly"),
		structural.FieldOf[bool]("IntentToAdd"),
		structural.FieldOf[bool]("TrustExecutableBit"),
		structural.FieldOf[map[string][]byte]("ExpectedPostimages"),
		structural.FieldOf[diff.InboundConverter]("InboundConverter"),
		structural.FieldOf[patch.PathSafetyPolicy]("PathSafety"),
		structural.FieldOf[patch.HunkSelector]("HunkSelector"),
		structural.FieldOf[patch.ThreeWayOptions]("ThreeWay"),
	)

	structural.ExportedData[patch.ThreeWayStages](t,
		structural.FieldOf[bool]("Used"),
		structural.FieldOf[bool]("DirectToThree"),
		structural.FieldOf[bool]("Clean"),
		structural.FieldOf[bool]("BinaryConflict"),
		structural.FieldOf[object.Blob]("BaseBlob"),
		structural.FieldOf[object.Blob]("OursBlob"),
		structural.FieldOf[object.Blob]("TheirsBlob"),
		structural.FieldOf[object.Blob]("ResultBlob"),
		structural.FieldOf[[]patch.ThreeWayConflict]("Conflicts"),
		structural.FieldOf[[]patch.ThreeWaySettlement]("Settlements"),
	)

	structural.ExportedData[repo.PatchApplyConfigInput](t,
		structural.FieldOf[patch.ApplyOptions]("Base"),
		structural.FieldOf[opt.Val[patch.WhitespaceAction]]("WhitespaceAction"),
		structural.FieldOf[opt.Val[patch.WhitespaceMatch]]("WhitespaceMatch"),
		structural.FieldOf[opt.Val[whitespace.Rule]]("WhitespaceRule"),
	)
}

// TestMergeCoreStructuralContracts proves the Tier 1 index-free, worktree-free,
// OS-free, config-free three-way tree and commit merge engine, strategies, and
// commit/tag preparation and publication surfaces in merge
// (REQ-merge-tree-analysis-entry, REQ-merge-tree-effect-scope, REQ-merge-tree-inputs,
// REQ-merge-tree-no-publication, REQ-merge-tree-strategies,
// REQ-merge-commit-inputs, REQ-merge-commit-resolved, REQ-merge-commit-prepare-stage,
// REQ-merge-commit-tag-prepare, REQ-merge-commit-tag-history).
func TestMergeCoreStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-analysis-entry",
		"REQ-merge-tree-effect-scope",
		"REQ-merge-tree-inputs",
		"REQ-merge-tree-no-publication",
		"REQ-merge-tree-strategies",
		"REQ-merge-commit-inputs",
		"REQ-merge-commit-resolved",
		"REQ-merge-commit-prepare-stage",
		"REQ-merge-commit-tag-prepare",
		"REQ-merge-commit-tag-history",
	)

	structural.NoImport(t, mod+"/merge",
		"os/exec",
		"path/filepath",
		"regexp",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/index",
		mod+"/index/...",
		mod+"/worktree",
		mod+"/worktree/...",
		mod+"/repository",
		mod+"/repository/...",
		mod+"/stores/...",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/policy/...",
		mod+"/syntax/...",
		mod+"/rules/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)

	assertComparableType[merge.ErrorKind]()
	assertComparableType[merge.ConflictKind]()
	assertComparableType[merge.NoticeType]()
	assertComparableType[merge.DirectoryRenamePolicy]()
	assertComparableType[merge.StrategyStatus]()
	assertComparableType[merge.CleanupMode]()
	assertComparableType[merge.CommitContextKind]()
	assertComparableType[reflog.HistoryMode]()

	structural.Implements[merge.DirectoryInferencePolicy](t, (merge.DirectoryInferencePolicyFunc)(nil))
	structural.Implements[merge.PathResolver](t, (merge.PathResolverFunc)(nil))
	structural.Implements[merge.Renormalizer](t, (merge.RenormalizerFunc)(nil))
	structural.Implements[merge.SubmoduleResolver](t, (merge.SubmoduleResolverFunc)(nil))
	structural.Implements[merge.Strategy](t, merge.NamedStrategy("custom", nil))
	structural.Implements[merge.Strategy](t, merge.OrtStrategy(merge.StrategyNameOrt))
	structural.Implements[merge.Strategy](t, merge.SubtreeStrategy())
	structural.Implements[merge.Strategy](t, merge.OursStrategy())
	structural.Implements[merge.Strategy](t, merge.OctopusStrategy())
	structural.Implements[merge.Strategy](t, merge.ResolveStrategy())
	structural.Implements[merge.MessageCleanup](t, (merge.MessageCleanupFunc)(nil))
	structural.Implements[merge.IdentityResolver](t, (merge.IdentityResolverFunc)(nil))
	structural.Implements[merge.ProgramPermissionChecker](t, (merge.ProgramPermissionCheckerFunc)(nil))
	structural.Implements[merge.PreCommitHook](t, (merge.PreCommitHookFunc)(nil))
	structural.Implements[merge.PrepareCommitMsgHook](t, (merge.PrepareCommitMsgHookFunc)(nil))
	structural.Implements[merge.CommitMsgHook](t, (merge.CommitMsgHookFunc)(nil))
	structural.Implements[merge.PostCommitHook](t, (merge.PostCommitHookFunc)(nil))
	structural.Implements[merge.PostRewriteHook](t, (merge.PostRewriteHookFunc)(nil))
	structural.Implements[merge.CommitEventSink](t, (merge.CommitEventSinkFunc)(nil))
	structural.Implements[reflog.HistoryPolicy](t, (reflog.HistoryPolicyFunc)(nil))

	structural.FunctionSignature[func() merge.TreeOptions](t, merge.DefaultTreeOptions)
	structural.FunctionSignature[func() merge.CommitMergeOptions](t, merge.DefaultCommitMergeOptions)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Tree, object.Tree, object.Tree, merge.TreeOptions) (merge.TreeResult, error)](t, merge.Trees)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Commit, object.Commit, merge.CommitMergeOptions) (merge.CommitMergeResult, error)](t, merge.Commits)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Commit, []object.Commit, merge.CommitMergeOptions) (merge.OctopusResult, error)](t, merge.Octopus)
	structural.FunctionSignature[func(context.Context, object.Reader, []merge.Strategy, merge.StrategyRequest) (merge.StrategyResult, []merge.StrategyAttempt, error)](t, merge.RunStrategies)
	structural.FunctionSignature[func(context.Context, object.Reader, merge.PrepareCommitRequest) (merge.PreparedCommit, error)](t, merge.PrepareCommit)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Persister, merge.PrepareCommitRequest) (merge.StagedCommitResult, error)](t, merge.PrepareAndPersistCommit)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Persister, reference.Updater, merge.CreateCommitRequest) (merge.CommitResult, error)](t, merge.CreateCommit)
	structural.FunctionSignature[func(context.Context, object.Reader, merge.PrepareTagRequest) (merge.PreparedTag, error)](t, merge.PrepareTag)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Persister, reference.Updater, merge.CreateTagRequest) (merge.TagResult, error)](t, merge.CreateTag)
	structural.FunctionSignature[func(*config.View, bool, bool) (reflog.HistoryMode, *config.Origin, error)](t, repo.TranslateTagHistoryMode)

	structural.ExportedData[merge.CommitMergeOptions](t,
		structural.FieldOf[merge.TreeOptions]("Tree"),
		structural.FieldOf[merge.TreeStrategyOverrides]("StrategyOverrides"),
		structural.FieldOf[int]("BaseAbbrevLen"),
		structural.FieldOf[map[object.ID]int]("BaseAbbrevByID"),
		structural.FieldOf[[]object.Commit]("Bases"),
	)

	structural.ExportedData[merge.StrategyRequest](t,
		structural.FieldOf[object.Commit]("Ours"),
		structural.FieldOf[[]object.Commit]("Heads"),
		structural.FieldOf[[]string]("HeadLabels"),
		structural.FieldOf[merge.CommitMergeOptions]("Options"),
		structural.FieldOf[merge.ResolveLabels]("ResolveLabels"),
		structural.FieldOf[merge.StrategyScratchContext]("ScratchContext"),
	)

	structural.ExportedData[merge.CreateCommitRequest](t,
		structural.FieldOf[merge.PrepareCommitRequest]("Prepare"),
		structural.FieldOf[reference.Name]("Ref"),
		structural.FieldOf[*reference.Expectation]("Expectation"),
		structural.FieldOf[bool]("NoDeref"),
		structural.FieldOf[reflog.HistoryMode]("HistoryMode"),
		structural.FieldOf[*merge.Actor]("HistoryActor"),
		structural.FieldOf[string]("ReflogActionOverride"),
		structural.FieldOf[string]("ExplicitHistoryMessage"),
	)

	structural.ExportedData[merge.CreateTagRequest](t,
		structural.FieldOf[object.ID]("Target"),
		structural.FieldOf[string]("Name"),
		structural.FieldOf[*merge.TagAnnotation]("Annotation"),
		structural.FieldOf[*reference.Expectation]("Expectation"),
		structural.FieldOf[reflog.HistoryMode]("HistoryMode"),
		structural.FieldOf[*merge.Actor]("HistoryActor"),
		structural.FieldOf[merge.IdentityResolver]("IdentityResolver"),
		structural.FieldOf[object.Clock]("Clock"),
		structural.FieldOf[int]("TargetAbbrevLen"),
		structural.FieldOf[string]("ReflogActionOverride"),
		structural.FieldOf[string]("ExplicitHistoryMessage"),
	)
}

// TestMergeSequenceAndConfigStructuralContracts proves the stateless single-step
// CherryPick/Revert/RebaseStep, multi-step Sequencer/PlanSequence/TodoSheet,
// WritableStateTree, and Tier 3 config/repo structural contracts.
func TestMergeSequenceAndConfigStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-tree-stateless-steps",
		"REQ-merge-tree-custom-inputs",
		"REQ-merge-tree-custom-context",
		"REQ-merge-commit-resolved-conflicts",
		"REQ-merge-sequence-am-kind",
		"REQ-merge-sequence-programmatic-model",
		"REQ-merge-sequence-instructions",
		"REQ-merge-sequence-plan-inputs",
		"REQ-merge-sequence-single-step",
		"REQ-merge-sequence-step-layering",
		"REQ-merge-sequence-execution-modes",
		"REQ-merge-sequence-effect-binding",
		"REQ-merge-sequence-run-inputs",
		"REQ-merge-sequence-strategy-retained",
		"REQ-merge-sequence-prepare-only",
		"REQ-merge-sequence-resume-dependencies",
		"REQ-merge-sequence-guarantee",
		"REQ-merge-sequence-no-early-visibility",
		"REQ-merge-state-am-input",
		"REQ-merge-state-guarantees",
	)

	assertComparableType[merge.SequenceKind]()
	assertComparableType[merge.InstructionKind]()
	assertComparableType[merge.ExecutionMode]()
	assertComparableType[merge.SequenceStopReason]()
	assertComparableType[merge.MissingCommitsPolicy]()
	assertComparableType[repo.ErrorKind]()
	assertComparableType[repo.MergeContentAlgorithmContext]()

	structural.Implements[merge.CommitResolver](t, (merge.CommitResolverFunc)(nil))
	structural.Implements[merge.PreRebaseHook](t, (merge.PreRebaseHookFunc)(nil))
	structural.Implements[merge.ExecRunner](t, (merge.ExecRunnerFunc)(nil))
	structural.Implements[merge.AMStepRunner](t, (merge.AMStepRunnerFunc)(nil))
	structural.Implements[statefiles.WritableStateTree](t, (*gitdir.StateDir)(nil))
	structural.Implements[statefiles.WritableStateTreeOpener](t, gitdir.NewWritableStateSource(filetree.NewMem(filetree.MemOptions{}), nil, gitdir.DefaultOperationStateOptions(), gitdir.DefaultWritableStateTreeOptions()).(statefiles.WritableStateTreeOpener))
	structural.Implements[mergetext.Driver](t, repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{}))
	structural.Implements[merge.Strategy](t, repo.NewExternalStrategy(repo.ExternalStrategyOptions{Name: "custom"}))
	structural.Implements[merge.ExternalProgramHook](t, repo.NewPreCommitHook("pre-commit", repo.MergeHookAdapterOptions{}).(merge.ExternalProgramHook))

	structural.FunctionSignature[func(context.Context, object.Reader, merge.CherryPickRequest) (merge.StepResult, error)](t, merge.CherryPick)
	structural.FunctionSignature[func(context.Context, object.Reader, merge.RevertRequest) (merge.StepResult, error)](t, merge.Revert)
	structural.FunctionSignature[func(context.Context, object.Reader, merge.RebaseStepRequest) (merge.StepResult, error)](t, merge.RebaseStep)
	structural.FunctionSignature[func(context.Context, object.Reader, merge.PlanSequenceRequest) (merge.SequencePlanResult, error)](t, merge.PlanSequence)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Persister, reference.Updater, merge.RunSequenceRequest) (merge.SequenceResult, error)](t, merge.RunSequence)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Persister, reference.Updater, *merge.SequenceResume, merge.ContinueSequenceRequest) (merge.SequenceResult, error)](t, merge.ContinueSequence)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Persister, reference.Updater, *merge.SequenceResume, merge.SkipSequenceRequest) (merge.SequenceResult, error)](t, merge.SkipSequence)
	structural.FunctionSignature[func([]byte, string) int](t, merge.IgnoredLogMessageBytes)
	structural.FunctionSignature[func([]byte, []string, string, merge.CleanupMode) []byte](t, merge.AppendConflictsHint)
	structural.FunctionSignature[func(context.Context, repo.MergeTreeConfigBundle, []object.ID) (map[object.ID]int, error)](t, repo.ResolveBaseAbbrevs)
	structural.FunctionSignature[func(context.Context, repo.MergeTreeConfigBundle, repo.BuildMergeContentOptionsRequest, ...object.ID) (merge.CommitMergeOptions, error)](t, repo.BuildCommitMergeOptionsForCommits)
	structural.FunctionSignature[func(context.Context, object.PrefixResolver, []statefiles.SequencerTodoEntry, int) ([]byte, error)](t, statefiles.FormatSequencerTodo)
	structural.FunctionSignature[func(reference.Name, reference.Name, []object.ID) ([]byte, error)](t, statefiles.FormatNotesMergeMessage)
}

// TestWorktreeOperationsStructuralContracts proves the capability-symmetric,
// plain-value-options, narrow callback-seam, and OS-free structural contracts
// across Tier 1 worktree operations (Status, Checkout/Export, Add/Stage,
// ApplyPatch, Commit/SquashMerge, Merge/Rebase/CherryPick/Revert/AM/Bisect/NotesMerge,
// CaptureStash/ApplyStash, and ReachabilityRoots).
func TestWorktreeOperationsStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-worktree-export",
		"REQ-status-options-plain",
		"REQ-status-direct-entries",
		"REQ-status-submodule-seam",
		"REQ-status-fsmonitor-seam",
		"REQ-status-no-refresh",
		"REQ-checkout-options-plain",
		"REQ-checkout-submodule-seam",
		"REQ-checkout-head-separate",
		"REQ-merge-worktree-computation-boundary",
		"REQ-merge-worktree-record",
		"REQ-merge-worktree-recovery-data",
		"REQ-merge-worktree-path-state",
		"REQ-merge-worktree-path-content",
		"REQ-merge-worktree-store",
		"REQ-merge-worktree-post-install-phase",
		"REQ-merge-worktree-inputs",
		"REQ-merge-worktree-plan-owner",
		"REQ-merge-worktree-notes-record",
		"REQ-merge-worktree-stash-record",
		"REQ-merge-worktree-stash-inputs",
		"REQ-merge-worktree-roots",
		"REQ-merge-commit-preparation-modes",
		"REQ-merge-commit-held-callbacks",
		"REQ-merge-commit-squash-inputs",
		"REQ-merge-commit-rerere-input",
		"REQ-patch-apply-rerere-input",
		"REQ-patch-mail-tier-boundary",
		"REQ-stash-inputs",
	)

	assertComparableType[worktree.UntrackedMode]()
	assertComparableType[worktree.IgnoredMode]()
	assertComparableType[worktree.StatusItemKind]()
	assertComparableType[worktree.ConflictCode]()
	assertComparableType[worktree.UnrecordedKind]()
	assertComparableType[worktree.CheckoutMode]()
	assertComparableType[worktree.CheckoutActionKind]()
	assertComparableType[worktree.CheckoutConflictCause]()
	assertComparableType[worktree.ResetMode]()
	assertComparableType[worktree.CommitPrepMode]()
	assertComparableType[worktree.FastForwardMode]()
	assertComparableType[worktree.RecoverDirection]()
	assertComparableType[worktree.BisectVerdict]()
	assertComparableType[worktree.StashUntrackedMode]()
	assertComparableType[worktree.TransitionPhase]()
	assertComparableType[worktree.MutationGuarantee]()

	structural.Implements[worktree.SubmoduleStatusHandler](t, (worktree.SubmoduleStatusHandlerFunc)(nil))
	structural.Implements[worktree.DirtyPathHint](t, (worktree.DirtyPathHintFunc)(nil))
	structural.Implements[worktree.NestedRepoDetector](t, (worktree.NestedRepoDetectorFunc)(nil))
	structural.Implements[worktree.NestedRepoResolver](t, (worktree.NestedRepoResolverFunc)(nil))
	structural.Implements[worktree.SparseMatcher](t, (worktree.SparseMatcherFunc)(nil))
	structural.Implements[worktree.ReadOnlyRule](t, (worktree.ReadOnlyRuleFunc)(nil))
	structural.Implements[worktree.SubmoduleCheckoutHandler](t, worktree.SubmoduleCheckoutFuncs{})
	structural.Implements[worktree.CandidateStager](t, (worktree.CandidateStagerFunc)(nil))
	structural.Implements[worktree.ConflictRecorder](t, worktree.ConflictRecorderFuncs{})
	structural.Implements[worktree.PostMergeHook](t, (worktree.PostMergeHookFunc)(nil))
	structural.FunctionSignature[func() gc.RootSource](t, (*worktree.Worktree)(nil).RootSource)

	structural.FunctionSignature[func() worktree.StatusOptions](t, worktree.DefaultStatusOptions)
	structural.FunctionSignature[func() worktree.CheckoutOptions](t, worktree.DefaultCheckoutOptions)
	structural.FunctionSignature[func() worktree.ApplyPlanOptions](t, worktree.DefaultApplyPlanOptions)
	structural.FunctionSignature[func() worktree.SwitchOptions](t, worktree.DefaultSwitchOptions)
	structural.FunctionSignature[func() worktree.ResetOptions](t, worktree.DefaultResetOptions)
	structural.FunctionSignature[func() worktree.ExportOptions](t, worktree.DefaultExportOptions)
	structural.FunctionSignature[func() worktree.WriteOptions](t, worktree.DefaultWriteOptions)
	structural.FunctionSignature[func() worktree.AddOptions](t, worktree.DefaultAddOptions)
	structural.FunctionSignature[func() worktree.DirectSetOptions](t, worktree.DefaultDirectSetOptions)
	structural.FunctionSignature[func() worktree.PartialStageOptions](t, worktree.DefaultPartialStageOptions)
	structural.FunctionSignature[func() worktree.BarePatchInstallOptions](t, worktree.DefaultBarePatchInstallOptions)
	structural.FunctionSignature[func() worktree.PatchFileInstallOptions](t, worktree.DefaultPatchFileInstallOptions)
	structural.FunctionSignature[func() worktree.ApplyPatchOptions](t, worktree.DefaultApplyPatchOptions)
	structural.FunctionSignature[func() worktree.CommitOptions](t, worktree.DefaultCommitOptions)
	structural.FunctionSignature[func() worktree.SquashMergeOptions](t, worktree.DefaultSquashMergeOptions)
	structural.FunctionSignature[func() worktree.MergeOptions](t, worktree.DefaultMergeOptions)
	structural.FunctionSignature[func() worktree.RebaseOptions](t, worktree.DefaultRebaseOptions)
	structural.FunctionSignature[func() worktree.NotesMergeCommitOptions](t, worktree.DefaultNotesMergeCommitOptions)
	structural.FunctionSignature[func() worktree.NotesMergeAbortOptions](t, worktree.DefaultNotesMergeAbortOptions)
	structural.FunctionSignature[func() worktree.ContinueOptions](t, worktree.DefaultContinueOptions)
	structural.FunctionSignature[func() worktree.SkipOptions](t, worktree.DefaultSkipOptions)
	structural.FunctionSignature[func() worktree.AbortOptions](t, worktree.DefaultAbortOptions)
	structural.FunctionSignature[func() worktree.QuitOptions](t, worktree.DefaultQuitOptions)
	structural.FunctionSignature[func() worktree.RecoverOptions](t, worktree.DefaultRecoverOptions)
	structural.FunctionSignature[func() worktree.CaptureStashOptions](t, worktree.DefaultCaptureStashOptions)
	structural.FunctionSignature[func() worktree.ApplyStashOptions](t, worktree.DefaultApplyStashOptions)
	structural.FunctionSignature[func(context.Context, statefiles.StateTree, reference.Reader, object.Format) (worktree.OperationSummary, error)](t, worktree.ReadNativeSummary)
	structural.FunctionSignature[func(context.Context, object.Reader, object.Tree, worktree.Workspace, worktree.ExportOptions) (worktree.ExportResult, error)](t, worktree.ExportTree)
	structural.FunctionSignature[func(context.Context, []worktree.StagedEntryView, []worktree.StagedEntryView, object.Reader, diff.Selector, diff.GitDetectionOptions) ([]worktree.StagedChange, error)](t, worktree.CompareStagedEntries)
	structural.FunctionSignature[func(context.Context, worktree.Workspace, patch.ApplicationReport, worktree.BarePatchInstallOptions) (worktree.PatchFileInstallResult, error)](t, worktree.InstallPatchBareFiles)
	structural.FunctionSignature[func(context.Context, worktree.StatusOptions) (worktree.StatusReport, error)](t, (*worktree.Worktree)(nil).Status)
	structural.FunctionSignature[func(context.Context, worktree.StatusOptions) iter.Seq2[worktree.StatusItem, error]](t, (*worktree.Worktree)(nil).WalkStatus)
	structural.FunctionSignature[func(context.Context, worktree.CheckoutOptions) (*worktree.CheckoutPlan, error)](t, (*worktree.Worktree)(nil).PlanCheckout)
	structural.FunctionSignature[func(context.Context, worktree.CheckoutOptions) (worktree.CheckoutResult, error)](t, (*worktree.Worktree)(nil).Checkout)
	structural.FunctionSignature[func(context.Context, worktree.AddOptions) (worktree.AddResult, error)](t, (*worktree.Worktree)(nil).Add)
	structural.FunctionSignature[func(context.Context, worktree.ApplyPatchOptions) (worktree.ApplyPatchResult, error)](t, (*worktree.Worktree)(nil).ApplyPatch)
	structural.FunctionSignature[func(context.Context, worktree.PrepareCommitOptions) (worktree.PreparedCommit, error)](t, (*worktree.Worktree)(nil).PrepareCommit)
	structural.FunctionSignature[func(context.Context, worktree.CommitOptions) (worktree.CommitResult, error)](t, (*worktree.Worktree)(nil).Commit)
	structural.FunctionSignature[func(context.Context, worktree.SquashMergeOptions) (worktree.SquashMergeResult, error)](t, (*worktree.Worktree)(nil).SquashMerge)
	structural.FunctionSignature[func(context.Context, worktree.MergeOptions) (worktree.MergeResult, error)](t, (*worktree.Worktree)(nil).Merge)
	structural.FunctionSignature[func(context.Context, worktree.RebaseOptions) (worktree.RebaseResult, error)](t, (*worktree.Worktree)(nil).Rebase)
	structural.FunctionSignature[func(context.Context, worktree.CaptureStashOptions) (worktree.CaptureStashResult, error)](t, (*worktree.Worktree)(nil).CaptureStash)
	structural.FunctionSignature[func(context.Context, worktree.ApplyStashOptions) (worktree.ApplyStashResult, error)](t, (*worktree.Worktree)(nil).ApplyStash)
	structural.FunctionSignature[func(context.Context) ([]object.ID, error)](t, (*worktree.Worktree)(nil).ReachabilityRoots)

	structural.ExportedData[worktree.ExportOptions](t,
		structural.FieldOf[bool]("Overwrite"),
		structural.FieldOf[diff.Selector]("Selector"),
		structural.FieldOf[worktree.Filter]("Filter"),
		structural.FieldOf[worktree.ReadOnlyRule]("ReadOnly"),
		structural.FieldOf[index.EntryValidator]("PathValidator"),
	)

	structural.ExportedData[worktree.NotesMergeOptions](t,
		structural.FieldOf[reference.Name]("DestinationRef"),
		structural.FieldOf[reference.Name]("RemoteRef"),
		structural.FieldOf[object.ID]("RemoteCommit"),
		structural.FieldOf[string]("RemoteLabel"),
		structural.FieldOf[notes.MergeStrategy]("Strategy"),
		structural.FieldOf[mergetext.Options]("Content"),
		structural.FieldOf[merge.PrepareCommitRequest]("Prepare"),
		structural.FieldOf[time.Duration]("LockWaitBound"),
	)
}

// TestCredentialAndRefspecStructuralContracts proves the Tier 1 credential,
// Tier 2 stores/credential/file, and Tier 3 syntax/refspec capability seams,
// plain-value option structs, and pure mapping contracts.
func TestCredentialAndRefspecStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-credential-inputs",
		"REQ-credential-origin",
		"REQ-credential-send-scope",
		"REQ-credential-store-files",
		"REQ-credential-store-lock",
		"REQ-credential-cache-source",
		"REQ-remote-policy-boundary",
		"REQ-remote-construct",
		"REQ-remote-operand-kinds",
		"REQ-remote-values",
	)

	structural.Implements[credential.Source](t, (credential.GetterFunc)(nil))
	structural.Implements[credential.Source](t, (*credential.Cache)(nil))
	structural.Implements[credential.Source](t, (*credential.FixedTokenSource)(nil))
	structural.Implements[credential.Source](t, (*credential.HelperSource)(nil))
	structural.Implements[credential.Source](t, (*credential.NetrcSource)(nil))
	structural.Implements[credential.Source](t, (*credfile.Store)(nil))
	structural.Implements[credential.HelperRunner](t, (credential.HelperRunnerFunc)(nil))
	structural.Implements[credential.ProgramPermissionChecker](t, (credential.ProgramPermissionCheckerFunc)(nil))
	structural.Implements[credential.SSHHostKeyVerifier](t, (credential.SSHHostKeyVerifierFunc)(nil))
	structural.Implements[credential.TLSPeerVerifier](t, (credential.TLSPeerVerifierFunc)(nil))
	structural.Implements[credential.NoticeSink](t, (credential.NoticeSinkFunc)(nil))

	structural.FunctionSignature[func(string, string, string) (credential.Destination, error)](t, credential.NewDestination)
	structural.FunctionSignature[func(context.Context, credential.Request, bool, ...credential.Source) (*credential.Answer, bool, error)](t, credential.Select)
	structural.FunctionSignature[func(credential.Destination, string, credential.FixedTokenOptions) (*credential.FixedTokenSource, error)](t, credential.NewFixedTokenSource)
	structural.FunctionSignature[func([]string, credential.ProgramPermissionChecker, credential.HelperRunner, credential.HelperSourceOptions) (*credential.HelperSource, error)](t, credential.NewHelperSource)
	structural.FunctionSignature[func(context.Context, credential.TLSPeerVerifier, credential.Destination, [][]byte, credential.TLSVerifyOptions) error](t, credential.VerifyTLSPeer)
	structural.FunctionSignature[func() credential.CacheOptions](t, credential.DefaultCacheOptions)
	structural.FunctionSignature[func(credential.CacheOptions) (*credential.Cache, error)](t, credential.NewCache)
	structural.FunctionSignature[func() credfile.Options](t, credfile.DefaultOptions)
	structural.FunctionSignature[func(context.Context, string, credfile.Options) (*credfile.Store, error)](t, credfile.Open)
	structural.FunctionSignature[func(context.Context, []string, credfile.Options) (*credfile.Store, error)](t, credfile.OpenAll)
	structural.FunctionSignature[func(context.Context, filetree.Tree, string, credfile.Options) (*credfile.Store, error)](t, credfile.OpenTree)
	structural.FunctionSignature[func(context.Context, []credfile.TreeTarget, credfile.Options) (*credfile.Store, error)](t, credfile.OpenTrees)

	structural.FunctionSignature[func(string, refspec.Mode, object.Format) (refspec.Spec, error)](t, refspec.Parse)
	structural.FunctionSignature[func(refspec.DirectSpec, object.Format) (refspec.Spec, error)](t, refspec.Construct)
	structural.FunctionSignature[func(context.Context, string, reference.Validator) (reference.Name, error)](t, refspec.QualifyFetchDestination)
	structural.FunctionSignature[func(context.Context, refspec.FetchMapRequest) ([]refspec.FetchCandidate, error)](t, refspec.MapFetch)
	structural.FunctionSignature[func(context.Context, refspec.PushMapRequest) ([]refspec.PushCandidate, error)](t, refspec.MapPush)

	structural.ExportedData[credential.FixedTokenOptions](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[string]("Username"),
		structural.FieldOf[string]("AuthScheme"),
		structural.FieldOf[bool]("Ephemeral"),
	)
	structural.ExportedData[credential.TLSVerifyOptions](t,
		structural.FieldOf[bool]("InsecureSkipVerify"),
	)
	structural.ExportedData[credential.NetrcOptions](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[bool]("AllowDefault"),
	)
	structural.ExportedData[credential.CacheOptions](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[time.Duration]("TTL"),
		structural.FieldOf[credential.NoticeSink]("Notices"),
	)
	structural.ExportedData[credential.HelperLimits](t,
		structural.FieldOf[int64]("MaxBytes"),
		structural.FieldOf[int64]("MaxRecords"),
		structural.FieldOf[int]("MaxCalls"),
		structural.FieldOf[time.Duration]("IdleBound"),
	)
	structural.ExportedData[credential.HelperSourceOptions](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[bool]("EnableCapabilities"),
		structural.FieldOf[credential.HelperLimits]("Limits"),
	)
	structural.ExportedData[credfile.Options](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[time.Duration]("LockTimeout"),
		structural.FieldOf[bool]("UnboundedWait"),
		structural.FieldOf[bool]("CreateParents"),
	)
	structural.ExportedData[refspec.DirectSpec](t,
		structural.FieldOf[refspec.Mode]("Mode"),
		structural.FieldOf[bool]("Force"),
		structural.FieldOf[bool]("Negative"),
		structural.FieldOf[refspec.SourceKind]("SourceKind"),
		structural.FieldOf[string]("Source"),
		structural.FieldOf[object.ID]("SourceID"),
		structural.FieldOf[refspec.WildcardPattern]("SourcePattern"),
		structural.FieldOf[refspec.DestinationKind]("DestinationKind"),
		structural.FieldOf[string]("Destination"),
		structural.FieldOf[refspec.WildcardPattern]("DestPattern"),
	)
	structural.ExportedData[refspec.FetchMapRequest](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[[]refspec.Spec]("Specs"),
		structural.FieldOf[bool]("ExplicitOperands"),
		structural.FieldOf[[]refspec.ListedRef]("RemoteRefs"),
		structural.FieldOf[[]refspec.ListedRef]("LocalRefs"),
		structural.FieldOf[reference.Validator]("Validator"),
	)
	structural.ExportedData[refspec.PushMapRequest](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[[]refspec.Spec]("Specs"),
		structural.FieldOf[[]refspec.ListedRef]("LocalRefs"),
		structural.FieldOf[[]refspec.ListedRef]("RemoteRefs"),
		structural.FieldOf[map[string]object.ID]("ResolvedExpressions"),
		structural.FieldOf[reference.Validator]("Validator"),
	)
}

// TestTransportCoreStructuralContracts proves Tier 1 transport protocol codecs,
// in-memory duplex conversations, carrier seams, plain-value bounds/limits/settings,
// and server carrier adapters.
func TestTransportCoreStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-codecs",
		"REQ-architecture-substitution",
		"REQ-protocol-codec-seam",
		"REQ-protocol-memory-conversation",
		"REQ-protocol-versions",
		"REQ-protocol-pack-seam",
		"REQ-protocol-limit-values",
		"REQ-protocol-limit-inputs",
		"REQ-carrier-seam",
		"REQ-carrier-kinds",
		"REQ-carrier-set",
		"REQ-carrier-dependencies",
		"REQ-carrier-bound-inputs",
		"REQ-carrier-http-client",
		"REQ-carrier-http-settings",
		"REQ-carrier-ssh-forms",
		"REQ-carrier-service-program",
		"REQ-carrier-in-process",
		"REQ-carrier-fd-streams",
		"REQ-carrier-host",
		"REQ-carrier-git-adapter",
		"REQ-carrier-http-static-inputs",
	)

	structural.Implements[transport.EventSink](t, (transport.EventSinkFunc)(nil))
	structural.Implements[transport.StatelessRoundHandler](t, (transport.StatelessRoundHandlerFunc)(nil))
	structural.Implements[transport.Carrier](t, (transport.CarrierFunc)(nil))
	structural.Implements[transport.Carrier](t, (*transport.HTTPCarrier)(nil))
	structural.Implements[transport.Carrier](t, (*transport.GitTCPCarrier)(nil))
	structural.Implements[transport.Carrier](t, (*transport.SSHProgramCarrier)(nil))
	structural.Implements[transport.Carrier](t, (*transport.ExtCarrier)(nil))
	structural.Implements[transport.Carrier](t, (*transport.FDCarrier)(nil))
	structural.Implements[transport.SchemePolicy](t, (transport.SchemePolicyFunc)(nil))
	structural.Implements[transport.ServiceHandler](t, (transport.ServiceHandlerFunc)(nil))
	structural.Implements[transport.ProgramAuthorizer](t, (transport.ProgramAuthorizerFunc)(nil))
	structural.Implements[transport.ProcessStreamer](t, (transport.ProcessStreamerFunc)(nil))
	structural.Implements[transport.HTTPStaticFallbackHandler](t, (transport.HTTPStaticFallbackHandlerFunc)(nil))
	structural.Implements[transport.StaticFileSource](t, (transport.StaticFileSourceFunc)(nil))
	structural.Implements[transport.HTTPCompletionHandler](t, (transport.HTTPCompletionHandlerFunc)(nil))
	structural.Implements[transport.HTTPRequestResolver](t, (transport.HTTPRequestResolverFunc)(nil))
	structural.Implements[transport.NetDialer](t, (transport.NetDialerFunc)(nil))
	structural.Implements[transport.NetDialer](t, (*net.Dialer)(nil))
	structural.Implements[transport.DaemonRepositoryOpener](t, (transport.DaemonRepositoryOpenerFunc)(nil))
	structural.Implements[transport.DaemonUserHomeResolver](t, (transport.DaemonUserHomeResolverFunc)(nil))
	structural.Implements[transport.DaemonHostnameResolver](t, (transport.DaemonHostnameResolverFunc)(nil))
	structural.Implements[transport.DaemonHostAuthorizer](t, (transport.DaemonHostAuthorizerFunc)(nil))
	structural.Implements[transport.FDResolver](t, (transport.FDResolverFunc)(nil))
	structural.Implements[io.ReadCloser](t, (*transport.PackStream)(nil))
	var _ func(host.RunningProgram) transport.RunningProcess = func(rp host.RunningProgram) transport.RunningProcess { return rp }
	var _ func(transport.RunningProcess) host.RunningProgram = func(rp transport.RunningProcess) host.RunningProgram { return rp }

	structural.FunctionSignature[func() transport.WireLimits](t, transport.DefaultWireLimits)
	structural.FunctionSignature[func() transport.CarrierBounds](t, transport.DefaultCarrierBounds)
	structural.FunctionSignature[func() transport.HTTPClientSettings](t, transport.DefaultHTTPClientSettings)
	structural.FunctionSignature[func() transport.HTTPCarrierOptions](t, transport.DefaultHTTPCarrierOptions)
	structural.FunctionSignature[func() transport.HTTPServerOptions](t, transport.DefaultHTTPServerOptions)
	structural.FunctionSignature[func() transport.DynamicHTTPHandlerOptions](t, transport.DefaultDynamicHTTPHandlerOptions)
	structural.FunctionSignature[func() transport.DaemonOptions](t, transport.DefaultDaemonOptions)
	structural.FunctionSignature[func() transport.SSHProgramOptions](t, transport.DefaultSSHProgramOptions)
	structural.FunctionSignature[func(transport.Service) (transport.Conversation, transport.ServerStream)](t, transport.NewInMemoryStream)
	structural.FunctionSignature[func(context.Context, transport.Service, transport.StatelessRoundHandler) (transport.Conversation, error)](t, transport.NewInMemoryStateless)
	structural.FunctionSignature[func(transport.CarrierMetadata, io.Reader, transport.StatelessRoundFunc, func() error) (transport.Conversation, error)](t, transport.NewStatelessConversation)
	structural.FunctionSignature[func(transport.CarrierMetadata, io.Reader, io.Writer, func() error, func() error) (transport.Conversation, error)](t, transport.NewStreamConversationWithHalfClose)
	structural.FunctionSignature[func(...transport.CarrierEntry) transport.CarrierSet](t, transport.NewCarrierSet)
	structural.FunctionSignature[func(transport.CarrierSet, transport.SchemePolicy) transport.SchemePolicy](t, transport.AllowRegisteredCarriers)
	structural.FunctionSignature[func(*http.Client, transport.HTTPCarrierOptions) *transport.HTTPCarrier](t, transport.NewHTTPCarrier)
	structural.FunctionSignature[func(transport.HTTPClientSettings) (*http.Client, error)](t, transport.BuildHTTPClient)
	structural.FunctionSignature[func(transport.FDStreamEndpoint) *transport.FDCarrier](t, transport.NewFDCarrier)
	structural.FunctionSignature[func(context.Context, io.Reader, io.Writer, transport.DaemonOptions, transport.EventSink) (transport.DaemonServeRecord, error)](t, transport.ServeGitTCP)
	structural.FunctionSignature[func(string, string) (transport.ParsedHTTPRoute, bool)](t, transport.ParseHTTPRoute)
	structural.FunctionSignature[func(transport.DynamicHTTPHandlerOptions) http.Handler](t, transport.NewDynamicHTTPHandler)
	structural.FunctionSignature[func(context.Context, http.ResponseWriter, *http.Request, transport.HTTPServerOptions, transport.EventSink) (transport.HTTPServeRecord, error)](t, transport.ServeHTTPRequest)
	structural.FunctionSignature[func(context.Context, io.Reader, io.Writer, transport.SSHServerOptions, transport.ServiceHandler, transport.EventSink) error](t, transport.ServeSSH)

	structural.ExportedData[transport.WireLimits](t,
		structural.FieldOf[int]("MaxPacketLength"),
		structural.FieldOf[int64]("MaxPhasePackets"),
		structural.FieldOf[int64]("MaxTotalBytes"),
		structural.FieldOf[int]("MaxCapabilities"),
		structural.FieldOf[int]("MaxCapabilityBytes"),
		structural.FieldOf[int]("MaxNegotiationRounds"),
		structural.FieldOf[time.Duration]("IdleTimeout"),
	)
	structural.ExportedData[transport.CarrierBounds](t,
		structural.FieldOf[int]("MaxAddressBytes"),
		structural.FieldOf[int]("MaxHeaderBytes"),
		structural.FieldOf[int64]("MaxRequestBytes"),
		structural.FieldOf[int64]("MaxResponseBytes"),
		structural.FieldOf[int64]("MaxDecompressedBytes"),
		structural.FieldOf[int]("MaxRedirects"),
		structural.FieldOf[time.Duration]("IdleTimeout"),
	)
	structural.ExportedData[transport.HTTPCarrierOptions](t,
		structural.FieldOf[transport.HTTPStaticMode]("StaticMode"),
		structural.FieldOf[transport.RedirectMode]("FollowRedirects"),
		structural.FieldOf[bool]("CompressRequests"),
		structural.FieldOf[*transport.DiscoveryCacheEntry]("DiscoveryCache"),
		structural.FieldOf[transport.HTTPStaticFallbackHandler]("StaticFallback"),
	)
	structural.ExportedData[transport.HTTPClientSettings](t,
		structural.FieldOf[string]("ProxyAddress"),
		structural.FieldOf[transport.HTTPProxyAuthMethod]("ProxyAuthMethod"),
		structural.FieldOf[*x509.CertPool]("ProxyRootCAs"),
		structural.FieldOf[[]tls.Certificate]("ProxyClientCertificates"),
		structural.FieldOf[string]("NoProxy"),
		structural.FieldOf[transport.TLSMinVersion]("TLSMinVersion"),
		structural.FieldOf[[]uint16]("CipherSuites"),
		structural.FieldOf[bool]("InsecureSkipVerify"),
		structural.FieldOf[*x509.CertPool]("RootCAs"),
		structural.FieldOf[[]tls.Certificate]("ClientCertificates"),
		structural.FieldOf[string]("PinnedPublicKey"),
		structural.FieldOf[transport.HTTPProtocolVersion]("HTTPVersion"),
		structural.FieldOf[[]string]("ExtraHeaders"),
		structural.FieldOf[http.CookieJar]("CookieJar"),
		structural.FieldOf[string]("UserAgent"),
		structural.FieldOf[int64]("PostBuffer"),
		structural.FieldOf[int64]("LowSpeedLimit"),
		structural.FieldOf[time.Duration]("LowSpeedTime"),
		structural.FieldOf[time.Duration]("KeepAliveIdle"),
		structural.FieldOf[time.Duration]("KeepAliveInterval"),
		structural.FieldOf[int]("KeepAliveCount"),
		structural.FieldOf[bool]("EnableKeepAlive"),
		structural.FieldOf[int]("MaxIdleConnsPerHost"),
		structural.FieldOf[int]("MaxConcurrentRequests"),
		structural.FieldOf[int]("MaxRetries"),
		structural.FieldOf[time.Duration]("RetryAfter"),
		structural.FieldOf[time.Duration]("MaxRetryTime"),
		structural.FieldOf[transport.HTTPProactiveAuth]("ProactiveAuth"),
		structural.FieldOf[bool]("EmptyAuth"),
		structural.FieldOf[transport.HTTPGSSAPIDelegation]("GSSAPIDelegation"),
		structural.FieldOf[bool]("UseHTTPPath"),
		structural.FieldOf[[]transport.HostResolutionPin]("HostResolutions"),
		structural.FieldOf[transport.AddressFamily]("AddressFamily"),
		structural.FieldOf[bool]("AllowCleartextCreds"),
		structural.FieldOf[object.Clock]("Clock"),
	)
	structural.ExportedData[transport.HTTPStaticRepository](t,
		structural.FieldOf[bool]("GetAnyFile"),
		structural.FieldOf[transport.ReferenceSource]("References"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[[]string]("LocalPacks"),
		structural.FieldOf[transport.StaticFileSource]("Files"),
		structural.FieldOf[object.Clock]("Clock"),
	)
	structural.ExportedData[transport.HTTPServerOptions](t,
		structural.FieldOf[string]("BasePath"),
		structural.FieldOf[string]("RepositoryPath"),
		structural.FieldOf[bool]("Exported"),
		structural.FieldOf[string]("AuthenticatedUser"),
		structural.FieldOf[string]("PeerAddress"),
		structural.FieldOf[transport.HTTPServiceEnablement]("Services"),
		structural.FieldOf[transport.ServiceHandler]("SmartHandler"),
		structural.FieldOf[*transport.HTTPStaticRepository]("Static"),
		structural.FieldOf[transport.CarrierBounds]("Bounds"),
		structural.FieldOf[transport.HTTPCompletionHandler]("OnComplete"),
	)
	structural.ExportedData[transport.ParsedHTTPRoute](t,
		structural.FieldOf[string]("BasePath"),
		structural.FieldOf[string]("GitPath"),
		structural.FieldOf[transport.Service]("Service"),
		structural.FieldOf[string]("QueryService"),
		structural.FieldOf[bool]("IsDiscovery"),
		structural.FieldOf[bool]("IsStatic"),
	)
	structural.ExportedData[transport.HTTPRequestResolution](t,
		structural.FieldOf[transport.HTTPServerOptions]("Options"),
		structural.FieldOf[int]("StatusCode"),
		structural.FieldOf[http.Header]("Headers"),
		structural.FieldOf[func() error]("Close"),
	)
	structural.ExportedData[transport.DynamicHTTPHandlerOptions](t,
		structural.FieldOf[transport.HTTPRequestResolver]("Resolver"),
		structural.FieldOf[transport.EventSink]("Events"),
		structural.FieldOf[transport.HTTPCompletionHandler]("OnComplete"),
	)
	structural.ExportedData[transport.GitTCPOptions](t,
		structural.FieldOf[transport.NetDialer]("Dialer"),
		structural.FieldOf[string]("VirtualHost"),
		structural.FieldOf[string]("ProxyProgram"),
		structural.FieldOf[[]string]("ProxyArgs"),
		structural.FieldOf[[]string]("ProxyEnv"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
	)
	structural.ExportedData[transport.DaemonOptions](t,
		structural.FieldOf[transport.DaemonServicePolicy]("Services"),
		structural.FieldOf[bool]("ExportAll"),
		structural.FieldOf[bool]("StrictPaths"),
		structural.FieldOf[string]("BasePath"),
		structural.FieldOf[bool]("BasePathUnavailable"),
		structural.FieldOf[bool]("BasePathRelaxed"),
		structural.FieldOf[string]("InterpolatedPath"),
		structural.FieldOf[bool]("AllowUserPath"),
		structural.FieldOf[string]("UserPathSubdir"),
		structural.FieldOf[[]string]("AllowedDirectories"),
		structural.FieldOf[bool]("InformativeErrors"),
		structural.FieldOf[time.Duration]("InitTimeout"),
		structural.FieldOf[time.Duration]("Timeout"),
		structural.FieldOf[string]("PeerAddress"),
		structural.FieldOf[string]("PeerIP"),
		structural.FieldOf[*transport.DaemonConnectionLimiter]("Limiter"),
		structural.FieldOf[transport.CarrierBounds]("Bounds"),
		structural.FieldOf[transport.DaemonUserHomeResolver]("UserHomeResolver"),
		structural.FieldOf[transport.DaemonHostnameResolver]("HostnameResolver"),
		structural.FieldOf[transport.DaemonHostAuthorizer]("HostAuthorizer"),
		structural.FieldOf[string]("AccessHook"),
		structural.FieldOf[string]("ShellPath"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
		structural.FieldOf[transport.DaemonRepositoryOpener]("Opener"),
		structural.FieldOf[transport.ServiceHandler]("DefaultHandler"),
	)
	structural.ExportedData[transport.SSHProgramOptions](t,
		structural.FieldOf[string]("Program"),
		structural.FieldOf[[]string]("BaseArgs"),
		structural.FieldOf[bool]("UseShell"),
		structural.FieldOf[transport.SSHVariant]("Variant"),
		structural.FieldOf[[]string]("BaseEnv"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
	)
	structural.ExportedData[transport.SSHServerOptions](t,
		structural.FieldOf[string]("CommandLine"),
		structural.FieldOf[string]("GitProtocolEnv"),
		structural.FieldOf[string]("AuthenticatedUser"),
		structural.FieldOf[string]("PeerAddress"),
		structural.FieldOf[transport.CarrierBounds]("Bounds"),
	)
	structural.ExportedData[transport.ExtCarrierOptions](t,
		structural.FieldOf[[]string]("BaseEnv"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
	)
}

// TestTransportServingStructuralContracts proves Tier 1 transport upload-pack and
// receive-pack serving seams, narrow ReferenceSource/RefPredicate/pack.IndexedPackPublisher/
// QuarantineOpener/QuarantineStore/PushVerdict/PushTakeover/NoncePolicy interfaces,
// plain-value options/bounds/limits, and zero store-brick / Tier 3 leakage.
func TestTransportServingStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-upload-pack-call",
		"REQ-upload-pack-inputs",
		"REQ-upload-pack-view-value",
		"REQ-upload-pack-peeled-scanner",
		"REQ-upload-pack-policy-level",
		"REQ-upload-pack-native-authority-inputs",
		"REQ-upload-pack-verification-input",
		"REQ-upload-pack-limits",
		"REQ-receive-pack-one-call",
		"REQ-receive-pack-inputs",
		"REQ-receive-pack-bounds",
		"REQ-receive-pack-pack-publisher",
		"REQ-receive-pack-nonce-input",
		"REQ-receive-pack-cert-replay",
	)

	assertComparableType[transport.IDPolicy]()
	assertComparableType[transport.ProofPolicy]()
	assertComparableType[transport.ProofDisposition]()
	assertComparableType[transport.NonceStatus]()
	assertComparableType[transport.TakeoverOutcomeKind]()
	assertComparableType[transport.NameCheckStage]()
	assertComparableType[transport.CheckedOutBranchPolicy]()
	assertComparableType[transport.CommandExecutionState]()

	structural.Implements[transport.ReferenceSource](t, (*transport.ServedView)(nil))
	structural.Implements[reference.Reader](t, (*transport.ServedView)(nil))
	structural.Implements[reference.Scanner](t, (*transport.ServedView)(nil))
	structural.Implements[reference.PeeledScanner](t, (*transport.ServedView)(nil))
	structural.Implements[transport.ReferenceSource](t, (*reffiles.Store)(nil))
	structural.Implements[transport.ReferenceSource](t, (*refreftable.Store)(nil))
	structural.Implements[transport.ReferenceSource](t, (*refmem.Store)(nil))

	structural.Implements[transport.RefPredicate](t, (transport.RefPredicateFunc)(nil))
	structural.Implements[transport.MembershipProvider](t, (transport.MembershipProviderFunc)(nil))
	structural.Implements[transport.RequestApprover](t, (transport.RequestApproverFunc)(nil))
	structural.Implements[transport.PackProvider](t, (transport.PackProviderFunc)(nil))
	structural.Implements[transport.PackProvider](t, transport.DefaultPackProvider())
	structural.Implements[transport.PackProvider](t, transport.NewPackObjectsHookProvider(transport.DefaultPackObjectsHookOptions()))

	structural.Implements[pack.IndexedPackPublisher](t, (*objpack.Store)(nil))
	structural.Implements[pack.IndexedPackPublisher](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pack.IndexedPackPublisher](t, (pack.IndexedPackPublisherFunc)(nil))
	structural.Implements[transport.QuarantineStore](t, (*objmem.Store)(nil))
	structural.Implements[transport.QuarantineStore](t, (*objloose.Store)(nil))
	structural.Implements[transport.QuarantineOpener](t, (transport.QuarantineOpenerFunc)(nil))
	structural.Implements[transport.QuarantineDirectoryMaterializer](t, (transport.QuarantineDirectoryMaterializerFunc)(nil))
	structural.Implements[transport.CreationBaselineResolver](t, (transport.CreationBaselineFunc)(nil))
	structural.Implements[transport.NonceCodec](t, (transport.NonceCodecFunc)(nil))
	structural.Implements[transport.NonceCodec](t, transport.DefaultNonceCodec())
	structural.Implements[transport.NonceCodec](t, transport.GitCompatNonceCodec())
	structural.Implements[transport.NoncePolicy](t, (transport.NoncePolicyFunc)(nil))
	structural.Implements[transport.NoncePolicy](t, transport.StrictNoncePolicy())
	structural.Implements[transport.NamePolicy](t, (transport.NamePolicyFunc)(nil))
	structural.Implements[transport.PushVerdict](t, (transport.PushVerdictFunc)(nil))
	structural.Implements[transport.PushVerdict](t, transport.DenyDeletesVerdict())
	structural.Implements[transport.PushVerdict](t, transport.DenyNonFastForwardsVerdict(nil))
	structural.Implements[transport.PreCommitPolicyHook](t, (transport.PreCommitPolicyHookFunc)(nil))
	structural.Implements[transport.PushTakeover](t, (transport.PushTakeoverFunc)(nil))
	structural.Implements[transport.PushTakeover](t, transport.NewProcReceiveTakeover(transport.DefaultProcReceiveOptions()))
	structural.Implements[transport.FallThroughUpdateHook](t, (transport.FallThroughUpdateHookFunc)(nil))
	structural.Implements[transport.PushNotifier](t, (transport.PushNotifierFunc)(nil))
	structural.Implements[transport.RawObjectInspector](t, (transport.RawObjectInspectorFunc)(nil))
	structural.Implements[transport.MetadataBlobInspector](t, (transport.MetadataBlobInspectorFunc)(nil))
	structural.Implements[io.Closer](t, (transport.HookAuxiliaryCloseFunc)(nil))

	structural.FunctionSignature[func() transport.MembershipBounds](t, transport.DefaultMembershipBounds)
	structural.FunctionSignature[func() transport.UploadPackFeatures](t, transport.DefaultUploadPackFeatures)
	structural.FunctionSignature[func() transport.UploadPackLimits](t, transport.DefaultUploadPackLimits)
	structural.FunctionSignature[func() transport.PackObjectsHookOptions](t, transport.DefaultPackObjectsHookOptions)
	structural.FunctionSignature[func() transport.UploadPackOptions](t, transport.DefaultUploadPackOptions)
	structural.FunctionSignature[func() transport.PushCertNonceOptions](t, transport.DefaultPushCertNonceOptions)
	structural.FunctionSignature[func() transport.ProcReceiveOptions](t, transport.DefaultProcReceiveOptions)
	structural.FunctionSignature[func() transport.ArrivedObjectCheckOptions](t, transport.DefaultArrivedObjectCheckOptions)
	structural.FunctionSignature[func() transport.ReceiveHooksOptions](t, transport.DefaultReceiveHooksOptions)
	structural.FunctionSignature[func() transport.ReceivePackFeatures](t, transport.DefaultReceivePackFeatures)
	structural.FunctionSignature[func() transport.ReceivePackLimits](t, transport.DefaultReceivePackLimits)
	structural.FunctionSignature[func() transport.ReceivePackOptions](t, transport.DefaultReceivePackOptions)
	structural.FunctionSignature[func(context.Context, transport.ServerExchange, transport.UploadPackOptions) (transport.UploadPackRecord, error)](t, transport.ServeUploadPack)
	structural.FunctionSignature[func(context.Context, transport.ServerExchange, transport.ReceivePackOptions) (transport.ReceivePackRecord, error)](t, transport.ServeReceivePack)

	structural.ExportedData[transport.MembershipBounds](t,
		structural.FieldOf[int64]("MaxVisitedObjects"),
	)
	structural.ExportedData[transport.NativeUploadAuthority](t,
		structural.FieldOf[transport.ReferenceSource]("AllReferences"),
		structural.FieldOf[transport.RefPredicate]("IsHidden"),
		structural.FieldOf[bool]("AllowTipSHA1InWant"),
		structural.FieldOf[bool]("AllowReachableSHA1InWant"),
		structural.FieldOf[bool]("AllowAnySHA1InWant"),
	)
	structural.ExportedData[transport.UploadPackFeatures](t,
		structural.FieldOf[bool]("Shallow"),
		structural.FieldOf[bool]("Filter"),
		structural.FieldOf[[]string]("AllowedFilterForms"),
		structural.FieldOf[opt.Val[int]]("MaxFilterTreeDepth"),
		structural.FieldOf[bool]("RefInWant"),
		structural.FieldOf[bool]("ObjectInfo"),
		structural.FieldOf[bool]("ObjectInfoSize"),
		structural.FieldOf[bool]("ObjectInfoType"),
		structural.FieldOf[bool]("LsRefsUnborn"),
		structural.FieldOf[bool]("BundleURI"),
		structural.FieldOf[transport.BundleListMode]("BundleMode"),
		structural.FieldOf[string]("BundleHeuristic"),
		structural.FieldOf[bool]("PackfileURIs"),
		structural.FieldOf[bool]("WaitForDone"),
		structural.FieldOf[bool]("SidebandAll"),
		structural.FieldOf[bool]("ServerOptions"),
		structural.FieldOf[bool]("AdvertiseSHA1ObjectFormat"),
		structural.FieldOf[string]("Agent"),
		structural.FieldOf[string]("SessionID"),
		structural.FieldOf[[]transport.PromisorRemoteInfo]("PromisorRemotes"),
	)
	structural.ExportedData[transport.UploadPackLimits](t,
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[int]("MaxWantRecords"),
		structural.FieldOf[int]("MaxHaveRecords"),
		structural.FieldOf[int]("MaxShallowIDs"),
		structural.FieldOf[int]("MaxArgumentCount"),
		structural.FieldOf[int64]("MaxArgumentBytes"),
		structural.FieldOf[int]("PriorRounds"),
	)
	structural.ExportedData[transport.PackObjectsHookOptions](t,
		structural.FieldOf[string]("Program"),
		structural.FieldOf[[]string]("Args"),
		structural.FieldOf[[]string]("Env"),
		structural.FieldOf[string]("WorkingDir"),
		structural.FieldOf[time.Duration]("IdleTimeout"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
	)
	structural.ExportedData[transport.UploadPackOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[transport.ReferenceSource]("References"),
		structural.FieldOf[shallow.Source]("Shallow"),
		structural.FieldOf[promisor.Source]("Promisor"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.ObjectReachabilityAccelerator]("ReachabilityAccelerator"),
		structural.FieldOf[transport.MembershipProvider]("MembershipProvider"),
		structural.FieldOf[revision.BlobExpressionResolver]("BlobResolver"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[transport.IDPolicy]("IDPolicy"),
		structural.FieldOf[*transport.NativeUploadAuthority]("NativeAuthority"),
		structural.FieldOf[transport.ProofPolicy]("ProofPolicy"),
		structural.FieldOf[transport.MembershipBounds]("MembershipBounds"),
		structural.FieldOf[transport.UploadPackFeatures]("Features"),
		structural.FieldOf[transport.UploadPackLimits]("Limits"),
		structural.FieldOf[transport.RequestApprover]("Approver"),
		structural.FieldOf[transport.PackProvider]("PackProvider"),
		structural.FieldOf[pack.WriteOptions]("WriteOptions"),
		structural.FieldOf[[]transport.OfferedBundle]("OfferedBundles"),
		structural.FieldOf[[]transport.OfferedPackfileURI]("OfferedPackfileURIs"),
		structural.FieldOf[bool]("VerifyOfferedContent"),
		structural.FieldOf[bool]("ForwardProgressBand2"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.PushCertNonceOptions](t,
		structural.FieldOf[[]byte]("Secret"),
		structural.FieldOf[string]("Identity"),
		structural.FieldOf[object.Clock]("Clock"),
		structural.FieldOf[int64]("SlopSeconds"),
		structural.FieldOf[string]("IssuedNonce"),
		structural.FieldOf[transport.NonceCodec]("Codec"),
	)
	structural.ExportedData[transport.ProcReceiveOptions](t,
		structural.FieldOf[string]("Program"),
		structural.FieldOf[[]string]("Args"),
		structural.FieldOf[[]string]("BaseEnv"),
		structural.FieldOf[string]("WorkingDir"),
		structural.FieldOf[int]("MaxStderrBytes"),
		structural.FieldOf[bool]("ForwardToBand2"),
		structural.FieldOf[transport.WireLimits]("WireLimits"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
		structural.FieldOf[transport.QuarantineDirectoryMaterializer]("HookMaterializer"),
	)
	structural.ExportedData[transport.ArrivedObjectCheckOptions](t,
		structural.FieldOf[*check.Catalog]("Catalog"),
		structural.FieldOf[check.Policy]("Policy"),
		structural.FieldOf[map[object.ID]bool]("SkipIDs"),
		structural.FieldOf[map[object.ID]bool]("PromisedIDs"),
		structural.FieldOf[opt.Val[int64]]("LargeBlobThreshold"),
		structural.FieldOf[transport.RawObjectInspector]("RawInspector"),
		structural.FieldOf[transport.MetadataBlobInspector]("MetadataInspector"),
	)
	structural.ExportedData[transport.ReceiveHooksOptions](t,
		structural.FieldOf[string]("PreReceiveProgram"),
		structural.FieldOf[string]("UpdateProgram"),
		structural.FieldOf[string]("PostReceiveProgram"),
		structural.FieldOf[string]("PostUpdateProgram"),
		structural.FieldOf[[]string]("BaseEnv"),
		structural.FieldOf[string]("WorkingDir"),
		structural.FieldOf[int]("MaxOutputBytes"),
		structural.FieldOf[time.Duration]("IdleTimeout"),
		structural.FieldOf[bool]("ForwardToBand2"),
		structural.FieldOf[transport.ProgramAuthorizer]("Authorizer"),
		structural.FieldOf[transport.ProcessStreamer]("Streamer"),
		structural.FieldOf[transport.QuarantineDirectoryMaterializer]("HookMaterializer"),
	)
	structural.ExportedData[transport.ReceivePackFeatures](t,
		structural.FieldOf[bool]("DeleteRefs"),
		structural.FieldOf[bool]("ReportStatusV2"),
		structural.FieldOf[bool]("Atomic"),
		structural.FieldOf[bool]("PushOptions"),
		structural.FieldOf[bool]("Quiet"),
		structural.FieldOf[bool]("AllowShallowUpdate"),
		structural.FieldOf[bool]("AdvertiseSHA1ObjectFormat"),
		structural.FieldOf[string]("Agent"),
		structural.FieldOf[string]("SessionID"),
	)
	structural.ExportedData[transport.ReceivePackLimits](t,
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[int]("MaxCommands"),
		structural.FieldOf[int]("MaxPushOptions"),
		structural.FieldOf[int]("MaxPushOptionBytes"),
		structural.FieldOf[int]("MaxCertificateBytes"),
		structural.FieldOf[int]("MaxShallowIDs"),
		structural.FieldOf[uint64]("MaxPackBytes"),
		structural.FieldOf[uint64]("MaxWholeObjectBytes"),
		structural.FieldOf[uint64]("MaxDeltaResultBytes"),
		structural.FieldOf[uint64]("MaxDeltaChainDepth"),
		structural.FieldOf[uint64]("MaxWorkspaceBytes"),
	)
	structural.ExportedData[transport.ReceivePackOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[transport.QuarantineOpener]("QuarantineOpener"),
		structural.FieldOf[transport.ReferenceSource]("References"),
		structural.FieldOf[transport.ReferenceSource]("AllReferences"),
		structural.FieldOf[reference.Updater]("Updater"),
		structural.FieldOf[shallow.Store]("Shallow"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.ObjectReachabilityAccelerator]("ReachabilityAccelerator"),
		structural.FieldOf[transport.MembershipProvider]("MembershipProvider"),
		structural.FieldOf[transport.IDPolicy]("IDPolicy"),
		structural.FieldOf[transport.ProofPolicy]("ProofPolicy"),
		structural.FieldOf[transport.MembershipBounds]("MembershipBounds"),
		structural.FieldOf[transport.ReceivePackFeatures]("Features"),
		structural.FieldOf[transport.ReceivePackLimits]("Limits"),
		structural.FieldOf[int]("UnpackLimit"),
		structural.FieldOf[bool]("RequireAtomic"),
		structural.FieldOf[transport.NamePolicy]("NamePolicy"),
		structural.FieldOf[reference.TargetKindRule]("TargetKindRule"),
		structural.FieldOf[transport.CreationBaselineResolver]("CreationBaseline"),
		structural.FieldOf[[]signature.Format]("SignatureFormats"),
		structural.FieldOf[signature.Verifier]("SignatureVerifier"),
		structural.FieldOf[transport.PushCertNonceOptions]("Nonce"),
		structural.FieldOf[transport.NoncePolicy]("NoncePolicy"),
		structural.FieldOf[transport.PushVerdict]("Verdict"),
		structural.FieldOf[transport.PreCommitPolicyHook]("PreCommitHook"),
		structural.FieldOf[[]transport.TakeoverSelector]("TakeoverSelectors"),
		structural.FieldOf[transport.PushTakeover]("Takeover"),
		structural.FieldOf[transport.FallThroughUpdateHook]("FallThroughHook"),
		structural.FieldOf[transport.PushNotifier]("Notifier"),
		structural.FieldOf[opt.Val[object.Identity]]("Committer"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
}

func TestTransportClientAndRemotesStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-substitution",
		"REQ-architecture-plain-options",
		"REQ-architecture-direct",
		"REQ-architecture-parser-optional",
		"REQ-transport-client-inputs",
		"REQ-transport-client-no-repository",
		"REQ-transport-client-list-refs",
		"REQ-transport-client-memory-dialer",
		"REQ-transport-client-promisor-inputs",
		"REQ-transport-client-prefetch",
		"REQ-remote-policy-boundary",
		"REQ-remote-construct",
		"REQ-remote-values",
		"REQ-remote-push-compile-commands",
		"REQ-remote-backfill-inputs",
	)

	structural.FunctionSignature[func(context.Context, string, transport.DialOptions) (transport.Peer, error)](t, transport.Dial)
	structural.FunctionSignature[func(context.Context, transport.InMemoryDialerOptions) (transport.Peer, error)](t, transport.InMemoryDialer)
	structural.FunctionSignature[func(transport.InMemoryDialerOptions) transport.Carrier](t, transport.NewInMemoryCarrier)
	structural.FunctionSignature[func(transport.LocalPeerOptions) (transport.Peer, error)](t, transport.Local)
	structural.FunctionSignature[func(context.Context, string, transport.DialOptions, transport.ListRefsOptions) (transport.ListResult, error)](t, transport.ListRefs)
	structural.FunctionSignature[func(context.Context, string, transport.DialOptions, transport.ObjectInfoOptions) (transport.ObjectInfoResult, error)](t, transport.ObjectInfo)
	structural.FunctionSignature[func(transport.Peer, ...string) promisor.SizeFetcher](t, transport.NewPeerSizeFetcher)
	structural.FunctionSignature[func(context.Context, string, transport.DialOptions, transport.FetchOptions) (transport.FetchResult, error)](t, transport.Fetch)
	structural.FunctionSignature[func(context.Context, transport.OpenQuarantineOptions) (*transport.FetchQuarantine, error)](t, transport.OpenFetchQuarantine)
	structural.FunctionSignature[func(context.Context, *transport.FetchQuarantine, transport.PromoteQuarantineOptions, *transport.FetchResult) error](t, transport.PromoteFetchQuarantine)
	structural.FunctionSignature[func(context.Context, string, transport.DialOptions, transport.PushOptions) (transport.PushResult, error)](t, transport.Push)
	structural.FunctionSignature[func([]transport.PromisorRemoteInfo, []transport.ConfiguredPromisorRemote, transport.PromisorAcceptOptions) transport.PromisorAcceptResult](t, transport.EvaluatePromisorAcceptance)
	structural.FunctionSignature[func(context.Context, remote.FetchOptions) (remote.FetchPlan, error)](t, remote.PlanFetch)
	structural.FunctionSignature[func(context.Context, *remote.FetchPlan, remote.FetchOptions) (remote.FetchResult, error)](t, remote.ApplyFetchPlan)
	structural.FunctionSignature[func(context.Context, remote.FetchOptions) (remote.FetchResult, error)](t, remote.ExecuteFetch)
	structural.FunctionSignature[func(context.Context, remote.PushOptions) (remote.PushPlan, error)](t, remote.PlanPush)
	structural.FunctionSignature[func(context.Context, remote.PushOptions) (remote.PushResult, error)](t, remote.ExecutePush)
	structural.FunctionSignature[func(context.Context, remote.PushOptions) ([]remote.PushResult, error)](t, remote.ExecutePushAll)
	structural.FunctionSignature[func([]refspec.Spec, object.Format) ([]refspec.Spec, error)](t, remote.RewritePrefetchSpecs)
	structural.FunctionSignature[func(context.Context, remote.PrefetchOptions) (remote.PrefetchResult, error)](t, remote.Prefetch)
	structural.FunctionSignature[func(remote.PromisorFetcherOptions) promisor.Fetcher](t, remote.NewPromisorFetcher)
	structural.FunctionSignature[func(context.Context, remote.BackfillOptions) (remote.BackfillResult, error)](t, remote.Backfill)
	structural.FunctionSignature[func(context.Context, string, []transport.FetchHeadRecord, gitdir.WriteFetchHeadOptions) error](t, gitdir.WriteFetchHead)
	structural.FunctionSignature[func(context.Context, filetree.Tree, []transport.FetchHeadRecord, gitdir.WriteFetchHeadTreeOptions) error](t, gitdir.WriteFetchHeadTree)

	structural.Implements[transport.NegotiatorFactory](t, (transport.NegotiatorFactoryFunc)(nil))
	structural.Implements[transport.NegotiatorFactory](t, transport.NegotiationConsecutive)
	structural.Implements[transport.PromisorNameGenerator](t, (transport.PromisorNameGeneratorFunc)(nil))
	structural.Implements[transport.PromisorNameGenerator](t, transport.DefaultPromisorNameGenerator())

	structural.FunctionSignature[func() transport.DialOptions](t, transport.DefaultDialOptions)
	structural.FunctionSignature[func() transport.InMemoryDialerOptions](t, transport.DefaultInMemoryDialerOptions)
	structural.FunctionSignature[func() transport.LocalPeerOptions](t, transport.DefaultLocalPeerOptions)
	structural.FunctionSignature[func() transport.ListRefsOptions](t, transport.DefaultListRefsOptions)
	structural.FunctionSignature[func() transport.ObjectInfoOptions](t, transport.DefaultObjectInfoOptions)
	structural.FunctionSignature[func() transport.PromisorAcceptOptions](t, transport.DefaultPromisorAcceptOptions)
	structural.FunctionSignature[func() transport.OpenQuarantineOptions](t, transport.DefaultOpenQuarantineOptions)
	structural.FunctionSignature[func() transport.PromoteQuarantineOptions](t, transport.DefaultPromoteQuarantineOptions)
	structural.FunctionSignature[func() transport.FetchOptions](t, transport.DefaultFetchOptions)
	structural.FunctionSignature[func() transport.PushCertSignOptions](t, transport.DefaultPushCertSignOptions)
	structural.FunctionSignature[func() transport.PushOptions](t, transport.DefaultPushOptions)
	structural.FunctionSignature[func() remote.Remote](t, remote.Default)
	structural.FunctionSignature[func() remote.FetchTransferOptions](t, remote.DefaultFetchTransferOptions)
	structural.FunctionSignature[func() remote.PushTransferOptions](t, remote.DefaultPushTransferOptions)
	structural.FunctionSignature[func() remote.FetchOptions](t, remote.DefaultFetchOptions)
	structural.FunctionSignature[func() remote.PushOptions](t, remote.DefaultPushOptions)
	structural.FunctionSignature[func() remote.PrefetchOptions](t, remote.DefaultPrefetchOptions)
	structural.FunctionSignature[func() remote.PromisorFetcherOptions](t, remote.DefaultPromisorFetcherOptions)
	structural.FunctionSignature[func() remote.BackfillOptions](t, remote.DefaultBackfillOptions)
	structural.FunctionSignature[func() gitdir.WriteFetchHeadOptions](t, gitdir.DefaultWriteFetchHeadOptions)
	structural.FunctionSignature[func() gitdir.WriteFetchHeadTreeOptions](t, gitdir.DefaultWriteFetchHeadTreeOptions)

	structural.ExportedData[transport.DialOptions](t,
		structural.FieldOf[transport.CarrierSet]("Carriers"),
		structural.FieldOf[urlpolicy.Origin]("Origin"),
		structural.FieldOf[bool]("UserInitiated"),
		structural.FieldOf[transport.ProtocolVersion]("OfferedVersion"),
		structural.FieldOf[[]string]("ExtraParameters"),
		structural.FieldOf[string]("UploadPackProgram"),
		structural.FieldOf[string]("ReceivePackProgram"),
		structural.FieldOf[transport.CarrierBounds]("Bounds"),
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[transport.AddressFamily]("AddressFamily"),
		structural.FieldOf[urlpolicy.Policy]("URLPolicy"),
		structural.FieldOf[transport.SchemePolicy]("SchemePolicy"),
		structural.FieldOf[[]credential.Source]("Credentials"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[transport.PathSyntax]("PathSyntax"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.InMemoryDialerOptions](t,
		structural.FieldOf[transport.ConversationKind]("Mode"),
		structural.FieldOf[transport.ProtocolVersion]("OfferedVersion"),
		structural.FieldOf[[]string]("ExtraParameters"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[transport.UploadPackOptions]("UploadPack"),
		structural.FieldOf[transport.ReceivePackOptions]("ReceivePack"),
		structural.FieldOf[transport.ServiceHandler]("UploadArchive"),
		structural.FieldOf[transport.CarrierBounds]("Bounds"),
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.LocalPeerOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[transport.ReferenceSource]("References"),
		structural.FieldOf[transport.ReferenceSource]("AllReferences"),
		structural.FieldOf[reference.Updater]("Updater"),
		structural.FieldOf[shallow.Store]("Shallow"),
		structural.FieldOf[promisor.Source]("Promisor"),
		structural.FieldOf[reference.CheckedOutWorktreeSource]("Worktrees"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.ObjectReachabilityAccelerator]("ReachabilityAccelerator"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.ListRefsOptions](t,
		structural.FieldOf[transport.Service]("Service"),
		structural.FieldOf[opt.Val[transport.ProtocolVersion]]("OfferedVersion"),
		structural.FieldOf[[]string]("RefPrefixes"),
		structural.FieldOf[bool]("Symrefs"),
		structural.FieldOf[bool]("Peel"),
		structural.FieldOf[bool]("Unborn"),
		structural.FieldOf[[]string]("ServerOptions"),
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.ObjectInfoOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[[]object.ID]("IDs"),
		structural.FieldOf[bool]("WantSize"),
		structural.FieldOf[bool]("WantType"),
		structural.FieldOf[[]string]("ServerOptions"),
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.PromisorAcceptOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[transport.PromisorAcceptPolicy]("Policy"),
		structural.FieldOf[[]transport.PromisorAllowURLRule]("AllowURLs"),
		structural.FieldOf[[]transport.PromisorField]("CheckFields"),
		structural.FieldOf[[]transport.PromisorField]("StoreFields"),
		structural.FieldOf[pattern.GlobCompiler]("GlobCompiler"),
		structural.FieldOf[transport.PromisorNameGenerator]("NameGenerator"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.ProposedPromisorEdit](t,
		structural.FieldOf[string]("RemoteName"),
		structural.FieldOf[transport.PromisorConfigField]("Field"),
		structural.FieldOf[string]("Value"),
	)
	structural.ExportedData[transport.OpenQuarantineOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[shallow.Source]("Shallow"),
		structural.FieldOf[transport.QuarantineOpener]("Opener"),
	)
	structural.ExportedData[transport.PromoteQuarantineOptions](t,
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[shallow.Store]("Shallow"),
		structural.FieldOf[promisor.Persister]("Promisor"),
		structural.FieldOf[bool]("KeepPack"),
		structural.FieldOf[int]("UnpackLimit"),
		structural.FieldOf[bool]("AllowWholePack"),
	)
	structural.ExportedData[transport.FetchOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[*transport.FetchQuarantine]("Quarantine"),
		structural.FieldOf[transport.QuarantineOpener]("QuarantineOpener"),
		structural.FieldOf[shallow.Store]("Shallow"),
		structural.FieldOf[promisor.Persister]("Promisor"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.BlobExpressionResolver]("BlobResolver"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[*transport.ListResult]("Listing"),
		structural.FieldOf[[]object.ID]("WantIDs"),
		structural.FieldOf[[]reference.Name]("WantRefs"),
		structural.FieldOf[[]transport.NamedTip]("LocalTips"),
		structural.FieldOf[[]object.ID]("UnconditionalTips"),
		structural.FieldOf[transport.DepthSpec]("Depth"),
		structural.FieldOf[bool]("Unshallow"),
		structural.FieldOf[bool]("UpdateShallow"),
		structural.FieldOf[bool]("CloneMode"),
		structural.FieldOf[bool]("RejectShallowRemote"),
		structural.FieldOf[bool]("Refetch"),
		structural.FieldOf[string]("FilterSpec"),
		structural.FieldOf[string]("PromisorRemoteName"),
		structural.FieldOf[bool]("FromPromisor"),
		structural.FieldOf[*transport.PromisorAcceptOptions]("PromisorAcceptance"),
		structural.FieldOf[[]transport.ConfiguredPromisorRemote]("ConfiguredPromisors"),
		structural.FieldOf[transport.FetchTagFollowMode]("TagFollowing"),
		structural.FieldOf[transport.NegotiatorFactory]("Negotiator"),
		structural.FieldOf[int]("MaxUnproductiveHaves"),
		structural.FieldOf[[]string]("ServerOptions"),
		structural.FieldOf[bool]("NoProgress"),
		structural.FieldOf[bool]("ThinPack"),
		structural.FieldOf[bool]("OFSDelta"),
		structural.FieldOf[bool]("KeepPack"),
		structural.FieldOf[int]("UnpackLimit"),
		structural.FieldOf[bool]("DryRun"),
		structural.FieldOf[bool]("NoDependents"),
		structural.FieldOf[bool]("UnpromotedDelivery"),
		structural.FieldOf[bool]("EnableObjectCheck"),
		structural.FieldOf[transport.ArrivedObjectCheckOptions]("ObjectCheck"),
		structural.FieldOf[bool]("EnableBundleURI"),
		structural.FieldOf[string]("BundleURI"),
		structural.FieldOf[transport.BundleURIOpener]("BundleOpener"),
		structural.FieldOf[opt.Val[uint64]]("SavedBundleCreationToken"),
		structural.FieldOf[urlpolicy.Policy]("BundleURLPolicy"),
		structural.FieldOf[transport.SchemePolicy]("BundleSchemePolicy"),
		structural.FieldOf[int]("BundleMaxNestingDepth"),
		structural.FieldOf[int]("BundleMaxBundles"),
		structural.FieldOf[int64]("BundleMaxAggregateBytes"),
		structural.FieldOf[tbundle.HeaderBounds]("BundleHeaderBounds"),
		structural.FieldOf[transport.CarrierBounds]("BundleCarrierBounds"),
		structural.FieldOf[uint64]("MaxPackBytes"),
		structural.FieldOf[uint64]("MaxWholeObjectBytes"),
		structural.FieldOf[uint64]("MaxDeltaResultBytes"),
		structural.FieldOf[uint64]("MaxDeltaChainDepth"),
		structural.FieldOf[uint64]("MaxWorkspaceBytes"),
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[transport.PushCertSignOptions](t,
		structural.FieldOf[transport.PushCertSignMode]("Mode"),
		structural.FieldOf[signature.Signer]("Signer"),
		structural.FieldOf[[]signature.Format]("SignatureFormats"),
		structural.FieldOf[string]("Pusher"),
		structural.FieldOf[opt.Val[string]]("Pushee"),
		structural.FieldOf[time.Time]("SigningTime"),
	)
	structural.ExportedData[transport.PushOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[shallow.Source]("Shallow"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.ObjectReachabilityAccelerator]("ReachabilityAccelerator"),
		structural.FieldOf[[]transport.ClientPushCommand]("Commands"),
		structural.FieldOf[bool]("Atomic"),
		structural.FieldOf[bool]("DryRun"),
		structural.FieldOf[[]string]("PushOptions"),
		structural.FieldOf[bool]("Quiet"),
		structural.FieldOf[bool]("ThinPack"),
		structural.FieldOf[bool]("OFSDelta"),
		structural.FieldOf[bool]("DisableBitmaps"),
		structural.FieldOf[pack.WriteOptions]("WriteOptions"),
		structural.FieldOf[bool]("Negotiate"),
		structural.FieldOf[transport.NegotiatorFactory]("Negotiator"),
		structural.FieldOf[int]("MaxUnproductiveHaves"),
		structural.FieldOf[[]transport.NamedTip]("NegotiationTips"),
		structural.FieldOf[[]object.ID]("UnconditionalTips"),
		structural.FieldOf[transport.PushCertSignOptions]("Cert"),
		structural.FieldOf[transport.StaticWebDAVPushOptions]("WebDAV"),
		structural.FieldOf[transport.HelperPushOptions]("Helper"),
		structural.FieldOf[transport.WireLimits]("Wire"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[remote.Remote](t,
		structural.FieldOf[string]("Name"),
		structural.FieldOf[[]string]("FetchURLs"),
		structural.FieldOf[[]string]("PushURLs"),
		structural.FieldOf[[]refspec.Spec]("FetchSpecs"),
		structural.FieldOf[[]refspec.Spec]("PushSpecs"),
		structural.FieldOf[cfgsettings.TagFollowMode]("TagMode"),
		structural.FieldOf[bool]("Prune"),
		structural.FieldOf[bool]("PruneTags"),
		structural.FieldOf[bool]("Promisor"),
		structural.FieldOf[string]("PartialCloneFilter"),
		structural.FieldOf[revision.ObjectFilter]("Filter"),
		structural.FieldOf[bool]("Mirror"),
		structural.FieldOf[[]string]("ServerOptions"),
		structural.FieldOf[[]string]("NegotiationRestrict"),
		structural.FieldOf[[]string]("NegotiationInclude"),
		structural.FieldOf[bool]("SkipFetchAll"),
		structural.FieldOf[cfgsettings.FollowRemoteHeadMode]("FollowRemoteHEAD"),
		structural.FieldOf[string]("WarnIfNotBranch"),
		structural.FieldOf[urlpolicy.Origin]("Origin"),
	)
	structural.ExportedData[remote.ProposedUpstreamTracking](t,
		structural.FieldOf[reference.Name]("Branch"),
		structural.FieldOf[string]("Remote"),
		structural.FieldOf[reference.Name]("Merge"),
	)
	structural.ExportedData[remote.FetchOptions](t,
		structural.FieldOf[remote.MappingPolicy]("MappingPolicy"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[remote.Remote]("Remote"),
		structural.FieldOf[string]("RemoteURL"),
		structural.FieldOf[transport.Peer]("Peer"),
		structural.FieldOf[transport.DialOptions]("Dial"),
		structural.FieldOf[remote.FetchTransferOptions]("Transfer"),
		structural.FieldOf[opt.Val[remote.BundleBootstrapConfig]]("BundleBootstrap"),
		structural.FieldOf[[]refspec.Spec]("ExplicitSpecs"),
		structural.FieldOf[[]refspec.Spec]("OpportunisticMap"),
		structural.FieldOf[bool]("ClearOpportunisticMap"),
		structural.FieldOf[[]remote.DirectFetchIntent]("DirectIntents"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[transport.ReferenceSource]("LocalReferences"),
		structural.FieldOf[reference.Updater]("Updater"),
		structural.FieldOf[reference.Validator]("Validator"),
		structural.FieldOf[shallow.Store]("Shallow"),
		structural.FieldOf[promisor.Persister]("Promisor"),
		structural.FieldOf[repository.WorktreeRegistry]("Registry"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.BlobExpressionResolver]("BlobResolver"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[pattern.GlobCompiler]("GlobCompiler"),
		structural.FieldOf[revision.TrackingSource]("Tracking"),
		structural.FieldOf[reference.Name]("HeadRef"),
		structural.FieldOf[opt.Val[reference.Name]]("CurrentBranch"),
		structural.FieldOf[remote.TagOverrideMode]("TagMode"),
		structural.FieldOf[bool]("Force"),
		structural.FieldOf[bool]("Prune"),
		structural.FieldOf[bool]("PruneTags"),
		structural.FieldOf[bool]("Atomic"),
		structural.FieldOf[bool]("DryRun"),
		structural.FieldOf[bool]("UpdateHeadOK"),
		structural.FieldOf[bool]("BareMirror"),
		structural.FieldOf[string]("ReflogActionPrefix"),
		structural.FieldOf[string]("SymbolicHeadMsg"),
		structural.FieldOf[string]("PruneHistoryMsg"),
		structural.FieldOf[object.Identity]("Committer"),
		structural.FieldOf[bool]("ShowForcedUpdates"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[remote.PushOptions](t,
		structural.FieldOf[remote.MappingPolicy]("MappingPolicy"),
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[remote.Remote]("Remote"),
		structural.FieldOf[string]("FetchRemoteName"),
		structural.FieldOf[string]("RemoteURL"),
		structural.FieldOf[transport.Peer]("Peer"),
		structural.FieldOf[transport.DialOptions]("Dial"),
		structural.FieldOf[remote.PushTransferOptions]("Transfer"),
		structural.FieldOf[[]refspec.Spec]("ExplicitSpecs"),
		structural.FieldOf[[]remote.DirectPushIntent]("DirectIntents"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[transport.ReferenceSource]("LocalReferences"),
		structural.FieldOf[reference.Updater]("Updater"),
		structural.FieldOf[reflog.Reader]("Reflogs"),
		structural.FieldOf[reference.Validator]("Validator"),
		structural.FieldOf[shallow.Source]("Shallow"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.ObjectReachabilityAccelerator]("ReachabilityAccelerator"),
		structural.FieldOf[remote.ExpressionResolver]("ExpressionResolver"),
		structural.FieldOf[pattern.GlobCompiler]("GlobCompiler"),
		structural.FieldOf[revision.TrackingSource]("Tracking"),
		structural.FieldOf[reference.Name]("HeadRef"),
		structural.FieldOf[opt.Val[reference.Name]]("CurrentBranch"),
		structural.FieldOf[cfgsettings.PushDefaultMode]("PushDefault"),
		structural.FieldOf[bool]("AutoSetupRemote"),
		structural.FieldOf[bool]("AllBranches"),
		structural.FieldOf[bool]("AllTags"),
		structural.FieldOf[[]reference.Name]("DeleteRefs"),
		structural.FieldOf[bool]("FollowTags"),
		structural.FieldOf[bool]("Prune"),
		structural.FieldOf[bool]("Mirror"),
		structural.FieldOf[bool]("Force"),
		structural.FieldOf[[]remote.LeaseSpec]("Leases"),
		structural.FieldOf[bool]("ForceIfIncludes"),
		structural.FieldOf[bool]("Atomic"),
		structural.FieldOf[bool]("DryRun"),
		structural.FieldOf[string]("TrackingHistoryMsg"),
		structural.FieldOf[object.Identity]("Committer"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[remote.PrefetchOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[[]remote.Remote]("Remotes"),
		structural.FieldOf[map[string]transport.Peer]("Peers"),
		structural.FieldOf[transport.DialOptions]("Dial"),
		structural.FieldOf[remote.FetchTransferOptions]("Transfer"),
		structural.FieldOf[opt.Val[remote.BundleBootstrapConfig]]("BundleBootstrap"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[transport.ReferenceSource]("LocalReferences"),
		structural.FieldOf[reference.Updater]("Updater"),
		structural.FieldOf[reference.Validator]("Validator"),
		structural.FieldOf[shallow.Store]("Shallow"),
		structural.FieldOf[promisor.Persister]("Promisor"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.BlobExpressionResolver]("BlobResolver"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[pattern.GlobCompiler]("GlobCompiler"),
		structural.FieldOf[object.Identity]("Committer"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[remote.PromisorFetcherOptions](t,
		structural.FieldOf[object.Format]("Format"),
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[object.Persister]("Persister"),
		structural.FieldOf[pack.IndexedPackPublisher]("Publisher"),
		structural.FieldOf[promisor.Persister]("Promisor"),
		structural.FieldOf[revision.GraphAccelerator]("GraphAccelerator"),
		structural.FieldOf[revision.BlobExpressionResolver]("BlobResolver"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[[]remote.Remote]("AcceptedRemotes"),
		structural.FieldOf[[]remote.Remote]("ConfiguredRemotes"),
		structural.FieldOf[map[string]transport.Peer]("Peers"),
		structural.FieldOf[transport.DialOptions]("Dial"),
		structural.FieldOf[remote.FetchTransferOptions]("Transfer"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[remote.BackfillOptions](t,
		structural.FieldOf[object.Reader]("Objects"),
		structural.FieldOf[reference.Reader]("References"),
		structural.FieldOf[reference.Name]("HeadRef"),
		structural.FieldOf[promisor.Fetcher]("PromisorFetcher"),
		structural.FieldOf[revision.WalkDefinition]("Walk"),
		structural.FieldOf[revision.ObjectFilter]("Filter"),
		structural.FieldOf[pattern.PathPatternParser]("SparsePatternParser"),
		structural.FieldOf[revision.SparseSelection]("SparseSelection"),
		structural.FieldOf[bool]("RestrictSparse"),
		structural.FieldOf[int]("MinBatchSize"),
		structural.FieldOf[bool]("IncludeEdges"),
		structural.FieldOf[bool]("UseHead"),
		structural.FieldOf[transport.EventSink]("Events"),
	)
	structural.ExportedData[gitdir.WriteFetchHeadOptions](t,
		structural.FieldOf[gitdir.FetchHeadWriteMode]("Mode"),
		structural.FieldOf[fsio.SharedPerm]("Perm"),
		structural.FieldOf[time.Duration]("LockTimeout"),
		structural.FieldOf[bool]("NoSyncDir"),
	)
	structural.ExportedData[gitdir.WriteFetchHeadTreeOptions](t,
		structural.FieldOf[gitdir.FetchHeadWriteMode]("Mode"),
		structural.FieldOf[time.Duration]("LockTimeout"),
	)
}

func TestTransportSSHBundleAndStaticStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-codecs",
		"REQ-architecture-substitution",
		"REQ-architecture-plain-options",
		"REQ-carrier-dependencies",
		"REQ-carrier-ssh-forms",
		"REQ-carrier-service-program",
		"REQ-carrier-bundle-codec-seam",
		"REQ-carrier-bundle-operations",
		"REQ-static-transport-inputs",
		"REQ-static-transport-tree-capabilities",
		"REQ-static-transport-dav-capabilities",
		"REQ-static-transport-push-inputs",
		"REQ-transport-client-bundle-bootstrap",
	)

	// Prove `transport` stays completely free of `golang.org/x/crypto/ssh` (`REQ-carrier-dependencies`)!
	structural.NoImport(t, mod+"/transport",
		"golang.org/x/crypto/ssh",
		"golang.org/x/crypto/ssh/...",
		mod+"/transport/ssh",
	)
	structural.NoImport(t, mod+"/transport/bundle",
		mod+"/transport",
		mod+"/gitdir",
		mod+"/lib/filetree",
		mod+"/config",
		mod+"/config/...",
	)
	structural.NoImport(t, mod+"/transport/static",
		mod+"/gitdir",
		mod+"/lib/filetree",
		mod+"/config",
		mod+"/config/...",
	)

	// `transport/ssh` seams and constructors (`REQ-carrier-ssh-forms`, `REQ-carrier-service-program`)
	structural.Implements[tssh.Dialer](t, (tssh.DialerFunc)(nil))
	structural.Implements[tssh.HostKeyVerifier](t, (tssh.HostKeyVerifierFunc)(nil))
	structural.Implements[tssh.AuthProvider](t, (tssh.AuthProviderFunc)(nil))
	structural.Implements[tssh.BannerHandler](t, (tssh.BannerHandlerFunc)(nil))
	structural.Implements[tssh.AgentDialer](t, (tssh.AgentDialerFunc)(nil))
	structural.Implements[tssh.SessionHandler](t, (tssh.SessionHandlerFunc)(nil))
	structural.FunctionSignature[func(tssh.CarrierOptions) transport.Carrier](t, tssh.NewCarrier)
	structural.FunctionSignature[func(context.Context, net.Conn, tssh.ServerConnOptions) error](t, tssh.ServeConn)
	structural.FunctionSignature[func(transport.ServiceHandler) tssh.SessionHandler](t, tssh.GitExecHandler)
	structural.FunctionSignature[func(...gossh.PublicKey) tssh.HostKeyVerifier](t, tssh.PinnedHostKeysVerifier)
	structural.FunctionSignature[func(gossh.HostKeyCallback) tssh.HostKeyVerifier](t, tssh.HostKeyCallbackVerifier)
	structural.FunctionSignature[func(credential.SSHHostKeyVerifier) tssh.HostKeyVerifier](t, tssh.CredentialHostKeyVerifier)
	structural.FunctionSignature[func(gossh.Signer) credential.SSHSigner](t, tssh.NewCredentialSigner)
	structural.FunctionSignature[func(string) tssh.AuthProvider](t, tssh.CredentialAuthProvider)
	structural.FunctionSignature[func(string) tssh.AgentDialer](t, tssh.UnixAgentDialer)
	structural.FunctionSignature[func(context.Context, tssh.AgentAuthOptions) ([]gossh.Signer, error)](t, tssh.AgentSigners)
	structural.FunctionSignature[func(sshagent.Agent) tssh.AuthProvider](t, tssh.NewInMemoryAgentAuthProvider)
	structural.FunctionSignature[func(tssh.AgentAuthOptions) tssh.AuthProvider](t, tssh.NewAgentAuthProvider)
	structural.FunctionSignature[func() tssh.CarrierOptions](t, tssh.DefaultCarrierOptions)
	structural.FunctionSignature[func() tssh.ServerConnOptions](t, tssh.DefaultServerConnOptions)
	structural.FunctionSignature[func() tssh.AgentAuthOptions](t, tssh.DefaultAgentAuthOptions)

	// `transport/bundle` pure codec & operations (`REQ-carrier-bundle-codec-seam`, `REQ-carrier-bundle-operations`)
	structural.FunctionSignature[func(context.Context, io.Reader, tbundle.ReadHeaderOptions) (tbundle.Header, error)](t, tbundle.ReadHeader)
	structural.FunctionSignature[func(context.Context, io.Writer, tbundle.Header, object.Format) (int64, error)](t, tbundle.WriteHeader)
	structural.FunctionSignature[func(context.Context, object.Reader, tbundle.Header) ([]object.ID, error)](t, tbundle.VerifyPrerequisites)
	structural.FunctionSignature[func(context.Context, io.Reader, tbundle.UnbundleOptions) (tbundle.UnbundleResult, error)](t, tbundle.Unbundle)
	structural.FunctionSignature[func(context.Context, io.Writer, tbundle.WriteOptions) (tbundle.WriteResult, error)](t, tbundle.WriteBundle)
	structural.FunctionSignature[func([]tbundle.KeyValue, tbundle.StrictInterpretOptions) (tbundle.List, error)](t, tbundle.InterpretListPairs)
	structural.FunctionSignature[func(string, []byte) (tbundle.List, error)](t, tbundle.ParseListConfig)
	structural.FunctionSignature[func() error](t, tbundle.RefusePush)
	structural.FunctionSignature[func() tbundle.HeaderBounds](t, tbundle.DefaultHeaderBounds)
	structural.FunctionSignature[func() tbundle.ReadHeaderOptions](t, tbundle.DefaultReadHeaderOptions)
	structural.FunctionSignature[func() tbundle.UnbundleOptions](t, tbundle.DefaultUnbundleOptions)
	structural.FunctionSignature[func() tbundle.WriteOptions](t, tbundle.DefaultWriteOptions)
	structural.FunctionSignature[func() tbundle.StrictInterpretOptions](t, tbundle.DefaultStrictInterpretOptions)

	// `transport/static` remote path trees, capabilities, walker, & WebDAV push (`REQ-static-transport-*`)
	structural.Implements[tstatic.PathReader](t, (tstatic.PathReaderFunc)(nil))
	structural.Implements[tstatic.RangeReader](t, (tstatic.RangeReaderFunc)(nil))
	structural.Implements[tstatic.HTTPDoer](t, (tstatic.HTTPDoerFunc)(nil))
	structural.Implements[tstatic.FTPDialer](t, (tstatic.FTPDialerFunc)(nil))
	structural.Implements[tstatic.AlternateOpener](t, (tstatic.AlternateOpenerFunc)(nil))
	structural.Implements[tstatic.EventSink](t, (tstatic.EventSinkFunc)(nil))
	structural.Implements[tstatic.PathReader](t, (*tstatic.HTTPPathTree)(nil))
	structural.Implements[tstatic.RangeReader](t, (*tstatic.HTTPPathTree)(nil))
	structural.Implements[tstatic.PathReader](t, (*tstatic.FTPPathTree)(nil))
	structural.Implements[tstatic.RangeReader](t, (*tstatic.FTPPathTree)(nil))
	structural.Implements[tstatic.PathReader](t, (*tstatic.WebDAVTree)(nil))
	structural.Implements[tstatic.WebDAVTarget](t, (*tstatic.WebDAVTree)(nil))
	structural.Implements[tstatic.FetchSource](t, (*tstatic.View)(nil))
	structural.Implements[tstatic.Quarantine](t, (*multi.StagingOverlay)(nil))
	structural.FunctionSignature[func(context.Context, tstatic.PathReader, tstatic.OpenOptions) (*tstatic.View, error)](t, tstatic.Open)
	structural.FunctionSignature[func(tstatic.HTTPPathTreeOptions) (*tstatic.HTTPPathTree, error)](t, tstatic.NewHTTPPathTree)
	structural.FunctionSignature[func(tstatic.FTPPathTreeOptions) (*tstatic.FTPPathTree, error)](t, tstatic.NewFTPPathTree)
	structural.FunctionSignature[func(tstatic.WebDAVTreeOptions) (*tstatic.WebDAVTree, error)](t, tstatic.NewWebDAVTree)
	structural.FunctionSignature[func(context.Context, tstatic.FetchOptions) (tstatic.FetchResult, error)](t, tstatic.Fetch)
	structural.FunctionSignature[func(context.Context, tstatic.PushOptions) (tstatic.PushResult, error)](t, tstatic.PushWebDAV)
	structural.FunctionSignature[func() tstatic.PathCapabilities](t, tstatic.DefaultPathCapabilities)
	structural.FunctionSignature[func() tstatic.PathCapabilities](t, tstatic.DefaultWebDAVCapabilities)
	structural.FunctionSignature[func() tstatic.Bounds](t, tstatic.DefaultBounds)
	structural.FunctionSignature[func() tstatic.OpenOptions](t, tstatic.DefaultOpenOptions)
	structural.FunctionSignature[func() tstatic.HTTPPathTreeOptions](t, tstatic.DefaultHTTPPathTreeOptions)
	structural.FunctionSignature[func() tstatic.FTPPathTreeOptions](t, tstatic.DefaultFTPPathTreeOptions)
	structural.FunctionSignature[func() tstatic.WebDAVTreeOptions](t, tstatic.DefaultWebDAVTreeOptions)
	structural.FunctionSignature[func() tstatic.FetchOptions](t, tstatic.DefaultFetchOptions)
	structural.FunctionSignature[func() tstatic.PushOptions](t, tstatic.DefaultPushOptions)
	structural.ExportedData[tstatic.PathCapabilities](t,
		structural.FieldOf[bool]("ReadByPath"),
		structural.FieldOf[bool]("ListDirectory"),
		structural.FieldOf[bool]("CaseFold"),
		structural.FieldOf[bool]("UnicodeFold"),
		structural.FieldOf[[]string]("ReservedNames"),
	)

	// `transport` & `porcelain/remote` bundle bootstrap and static dispatch (`REQ-transport-client-bundle-bootstrap`)
	structural.Implements[transport.BundleURIOpener](t, (transport.BundleURIOpenerFunc)(nil))
	structural.Implements[transport.BundleStreamOpener](t, (transport.BundleStreamOpenerFunc)(nil))
	structural.Implements[transport.StaticFetchStageOpener](t, (transport.StaticFetchStageOpenerFunc)(nil))
	structural.Implements[remote.BundleConfigEditor](t, (remote.BundleConfigEditorFunc)(nil))
	structural.FunctionSignature[func(context.Context, transport.BundleBootstrapOptions) (transport.BundleBootstrapResult, error)](t, transport.BootstrapBundles)
	structural.FunctionSignature[func(context.Context, transport.BundlePeerOptions) (transport.Peer, error)](t, transport.OpenBundlePeer)
	structural.FunctionSignature[func() transport.HTTPStaticFallbackHandler](t, tstatic.NewHTTPFallbackHandler)
	structural.FunctionSignature[func(tstatic.FTPCarrierOptions) transport.Carrier](t, tstatic.NewFTPCarrier)
	structural.FunctionSignature[func(context.Context, remote.BundleBootstrapExecutionOptions) (remote.BundleBootstrapCompositionResult, error)](t, remote.ExecuteBundleBootstrap)
	structural.FunctionSignature[func(context.Context, remote.FetchMultipleOptions) (remote.FetchMultipleResult, error)](t, remote.ExecuteFetchMultiple)
	structural.FunctionSignature[func() transport.BundleBootstrapOptions](t, transport.DefaultBundleBootstrapOptions)
	structural.FunctionSignature[func() transport.BundlePeerOptions](t, transport.DefaultBundlePeerOptions)
	structural.FunctionSignature[func() tstatic.FTPCarrierOptions](t, tstatic.DefaultFTPCarrierOptions)
	structural.FunctionSignature[func() transport.StaticWebDAVPushOptions](t, transport.DefaultStaticWebDAVPushOptions)
	structural.FunctionSignature[func() transport.HelperPushOptions](t, transport.DefaultHelperPushOptions)
	structural.FunctionSignature[func() remote.BundleBootstrapConfig](t, remote.DefaultBundleBootstrapConfig)
	structural.FunctionSignature[func() remote.BundleBootstrapExecutionOptions](t, remote.DefaultBundleBootstrapExecutionOptions)
	structural.FunctionSignature[func() remote.FetchMultipleOptions](t, remote.DefaultFetchMultipleOptions)
}

func TestTransportFastImportArchiveRemoteHelperAndConfigStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-architecture-codecs",
		"REQ-architecture-substitution",
		"REQ-architecture-plain-options",
		"REQ-architecture-direct",
		"REQ-fast-import-inputs",
		"REQ-fast-import-codec-seam",
		"REQ-fast-import-export-inputs",
		"REQ-archive-inputs",
		"REQ-archive-export",
		"REQ-archive-capabilities",
		"REQ-archive-format-expander",
		"REQ-archive-sequence-encoder",
		"REQ-archive-native-inputs",
		"REQ-remote-archive-client-inputs",
		"REQ-remote-archive-server-inputs",
		"REQ-carrier-helper-inputs",
		"REQ-carrier-helper-command-seam",
		"REQ-transport-helper-inputs",
		"REQ-transport-helper-quarantine-view",
		"REQ-receive-pack-directory-quarantine",
		"REQ-remote-config",
		"REQ-carrier-like-git-set",
		"REQ-upload-pack-like-git",
		"REQ-receive-pack-like-git",
	)

	structural.NoImport(t, mod+"/transport/fastimport",
		mod+"/transport",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
	)
	structural.NoImport(t, mod+"/transport/archive",
		"archive/tar",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
	)
	structural.NoImport(t, mod+"/config/remote",
		mod+"/porcelain",
		mod+"/porcelain/...",
	)

	// `transport/fastimport` capability adapters, constructors, and entry points
	structural.Implements[tfastimport.Anonymizer](t, (*tfastimport.DefaultAnonymizer)(nil))
	structural.Implements[tfastimport.DateParser](t, (tfastimport.DateParserFunc)(nil))
	structural.Implements[tfastimport.EventSink](t, (tfastimport.EventSinkFunc)(nil))
	structural.Implements[tfastimport.ExportRefMapper](t, (tfastimport.ExportRefMapperFunc)(nil))
	structural.Implements[tfastimport.KeyedSignerResolver](t, (tfastimport.KeyedSignerResolverFunc)(nil))
	structural.Implements[tfastimport.MarksReader](t, (tfastimport.MarksReaderFunc)(nil))
	structural.Implements[tfastimport.MarksWriter](t, (tfastimport.MarksWriterFunc)(nil))
	structural.Implements[tfastimport.RevisionResolver](t, (tfastimport.RevisionResolverFunc)(nil))
	structural.FunctionSignature[func(...tfastimport.AnonymizeSeed) (*tfastimport.DefaultAnonymizer, error)](t, tfastimport.NewAnonymizer)
	structural.FunctionSignature[func(string) (tfastimport.AnonymizeSeed, error)](t, tfastimport.ParseAnonymizeSeed)
	structural.FunctionSignature[func(context.Context, tfastimport.ImportOptions) (tfastimport.ImportResult, error)](t, tfastimport.Import)
	structural.FunctionSignature[func(context.Context, tfastimport.ExportOptions) (tfastimport.ExportResult, error)](t, tfastimport.Export)
	structural.FunctionSignature[func(object.Format, []byte) (map[uint64]object.ID, error)](t, tfastimport.ParseMarks)
	structural.FunctionSignature[func(map[uint64]object.ID) []byte](t, tfastimport.FormatMarks)
	structural.FunctionSignature[func() tfastimport.StreamBounds](t, tfastimport.DefaultStreamBounds)
	structural.FunctionSignature[func() tfastimport.ImportOptions](t, tfastimport.DefaultImportOptions)
	structural.FunctionSignature[func() tfastimport.ExportOptions](t, tfastimport.DefaultExportOptions)

	// `transport/archive` encoders, adapters, generation, and wire service/client
	assertComparableType[tarchive.ErrorKind]()
	assertComparableType[tarchive.PathConflict]()
	assertComparableType[tarchive.CompletedEntryRecord]()
	structural.Implements[tarchive.SequenceEncoder](t, (*tarchive.TarEncoder)(nil))
	structural.Implements[tarchive.SequenceEncoder](t, (*tarchive.ZipEncoder)(nil))
	structural.Implements[tarchive.ExpressionResolver](t, (tarchive.ExpressionResolverFunc)(nil))
	structural.Implements[tarchive.RequestApprover](t, (tarchive.RequestApproverFunc)(nil))
	structural.Implements[tarchive.ContentConverter](t, (tarchive.ContentConverterFunc)(nil))
	structural.Implements[tarchive.EntryAttributeResolver](t, (tarchive.EntryAttributeResolverFunc)(nil))
	structural.Implements[tarchive.FormatExpander](t, (tarchive.FormatExpanderFunc)(nil))
	structural.Implements[tarchive.MTimeParser](t, (tarchive.MTimeParserFunc)(nil))
	structural.Implements[tarchive.TarStreamFilter](t, (tarchive.TarStreamFilterFunc)(nil))
	structural.FunctionSignature[func(string, object.Mode, index.EntryValidator) error](t, tarchive.CheckArchivePath)
	structural.FunctionSignature[func(tarchive.ServeArchiveOptions, transport.ServiceHandler) transport.ServiceHandler](t, tarchive.NewServiceHandler)
	structural.FunctionSignature[func(io.Writer, tarchive.TarEncoderOptions) (*tarchive.TarEncoder, error)](t, tarchive.NewTarEncoder)
	structural.FunctionSignature[func(io.Writer, tarchive.ZipEncoderOptions) (*tarchive.ZipEncoder, error)](t, tarchive.NewZipEncoder)
	structural.FunctionSignature[func(context.Context, tarchive.GenerateOptions) (tarchive.GenerateResult, error)](t, tarchive.Generate)
	structural.FunctionSignature[func(context.Context, tarchive.SequenceEncoder, tarchive.GenerateSequenceOptions) (tarchive.GenerateResult, error)](t, tarchive.GenerateSequence)
	structural.FunctionSignature[func(context.Context, transport.ServerExchange, tarchive.ServeArchiveOptions) (tarchive.ServiceRecord, error)](t, tarchive.ServeUploadArchive)
	structural.FunctionSignature[func(context.Context, string, tarchive.ClientOptions, tarchive.RemoteArchiveRequest) (tarchive.ClientResult, error)](t, tarchive.Fetch)
	structural.FunctionSignature[func(context.Context, string, tarchive.ClientOptions) (tarchive.ClientResult, error)](t, tarchive.ListFormats)
	structural.FunctionSignature[func() tarchive.TarEncoderOptions](t, tarchive.DefaultTarEncoderOptions)
	structural.FunctionSignature[func() tarchive.ZipEncoderOptions](t, tarchive.DefaultZipEncoderOptions)
	structural.FunctionSignature[func() tarchive.GenerateOptions](t, tarchive.DefaultGenerateOptions)
	structural.FunctionSignature[func() tarchive.GenerateSequenceOptions](t, tarchive.DefaultGenerateSequenceOptions)
	structural.FunctionSignature[func() tarchive.WireBounds](t, tarchive.DefaultWireBounds)
	structural.FunctionSignature[func() tarchive.ServeArchiveOptions](t, tarchive.DefaultServeArchiveOptions)
	structural.FunctionSignature[func() tarchive.ClientOptions](t, tarchive.DefaultClientOptions)

	// `transport` helper dispatch & `transport/remotehelper` carrier/protocol/transfer
	structural.Implements[error](t, (*transport.HelperFallbackError)(nil))
	structural.Implements[tremotehelper.DirectoryQuarantineProvider](t, (tremotehelper.DirectoryQuarantineProviderFunc)(nil))
	structural.Implements[tremotehelper.DownloadAuthority](t, (tremotehelper.DownloadAuthorityFunc)(nil))
	structural.FunctionSignature[func(tremotehelper.CarrierOptions) transport.Carrier](t, tremotehelper.NewCarrier)
	structural.FunctionSignature[func(context.Context, tremotehelper.ListOptions) (tremotehelper.HelperListResult, error)](t, tremotehelper.List)
	structural.FunctionSignature[func(context.Context, tremotehelper.TransferFetchOptions) (tremotehelper.TransferFetchResult, error)](t, tremotehelper.Fetch)
	structural.FunctionSignature[func(context.Context, tremotehelper.TransferPushOptions) (tremotehelper.TransferPushResult, error)](t, tremotehelper.Push)
	structural.FunctionSignature[func(context.Context, tremotehelper.GetOptions) (tremotehelper.GetResult, error)](t, tremotehelper.Get)
	structural.FunctionSignature[func() tremotehelper.ControlBounds](t, tremotehelper.DefaultControlBounds)
	structural.FunctionSignature[func() tremotehelper.HelperSessionOptions](t, tremotehelper.DefaultHelperSessionOptions)
	structural.FunctionSignature[func() tremotehelper.CarrierOptions](t, tremotehelper.DefaultCarrierOptions)
	structural.FunctionSignature[func() tremotehelper.VerificationBounds](t, tremotehelper.DefaultVerificationBounds)
	structural.FunctionSignature[func() tremotehelper.VerifyReceiptOptions](t, tremotehelper.DefaultVerifyReceiptOptions)
	structural.FunctionSignature[func() tremotehelper.ListOptions](t, tremotehelper.DefaultListOptions)
	structural.FunctionSignature[func() tremotehelper.TransferFetchOptions](t, tremotehelper.DefaultTransferFetchOptions)
	structural.FunctionSignature[func() tremotehelper.TransferPushOptions](t, tremotehelper.DefaultTransferPushOptions)
	structural.FunctionSignature[func() tremotehelper.GetOptions](t, tremotehelper.DefaultGetOptions)

	// `config/remote` translation entry points & `Default*` constructors
	structural.FunctionSignature[func(context.Context, *config.View, cfgremote.ResolveOptions) ([]cfgremote.Config, error)](t, cfgremote.TranslateRemotes)
	structural.FunctionSignature[func(context.Context, *config.View, string, cfgremote.ResolveOptions) (cfgremote.Config, error)](t, cfgremote.ResolveOperand)
	structural.FunctionSignature[func(*config.View, host.Environment, cfgremote.SchemePolicyOptions) (transport.SchemePolicy, bool, error)](t, cfgremote.TranslateSchemePolicy)
	structural.FunctionSignature[func([]byte, *url.URL) *cfgremote.NetscapeCookieJar](t, cfgremote.ParseCookieFile)
	structural.FunctionSignature[func(context.Context, cfgremote.LikeGitCarrierSetOptions) (transport.CarrierSet, cfgremote.TranslatedHTTPSettings, error)](t, cfgremote.BuildLikeGitCarrierSet)
	structural.FunctionSignature[func(context.Context, string, cfgremote.LocalRemoteOptions) (*cfgremote.LocalRemoteHandle, error)](t, cfgremote.OpenLocalRemote)
	structural.FunctionSignature[func(*config.View, cfgremote.HelperProcessOptions) (credential.Source, error)](t, cfgremote.NewConfiguredHelperSource)
	structural.FunctionSignature[func(context.Context, string) (io.ReadWriteCloser, error)](t, host.OpenWindowsNamedPipe)
	structural.FunctionSignature[func(string) tssh.AgentDialer](t, cfgremote.WindowsPipeAgentDialer)
	structural.FunctionSignature[func(host.Environment) tssh.AgentDialer](t, cfgremote.NewHostSSHAgentDialer)
	structural.FunctionSignature[func(host.Environment, config.HostFileReader) tssh.AuthProvider](t, cfgremote.NewDefaultSSHAuthProvider)
	structural.FunctionSignature[func(cfgremote.SSHKeyFileOptions) tssh.AuthProvider](t, cfgremote.NewSSHKeyFilesAuthProvider)
	structural.FunctionSignature[func(cfgremote.DirectoryHookMaterializerOptions) transport.QuarantineDirectoryMaterializer](t, cfgremote.NewDirectoryHookMaterializer)
	structural.FunctionSignature[func(cfgremote.DirectoryHelperQuarantineOptions) tremotehelper.DirectoryQuarantineProvider](t, cfgremote.NewDirectoryHelperQuarantine)
	structural.FunctionSignature[func(context.Context, cfgremote.ResolveReceiveHooksOptions) (cfgremote.ResolvedReceiveHooks, error)](t, cfgremote.ResolveReceiveHooks)
	structural.FunctionSignature[func(context.Context, cfgremote.TranslateUploadPackInputs) (transport.UploadPackOptions, error)](t, cfgremote.TranslateUploadPackOptions)
	structural.FunctionSignature[func(context.Context, cfgremote.TranslateReceivePackInputs) (transport.ReceivePackOptions, error)](t, cfgremote.TranslateReceivePackOptions)
	structural.FunctionSignature[func(context.Context, cfgremote.TranslateUploadArchiveInputs) (tarchive.ServeArchiveOptions, error)](t, cfgremote.TranslateUploadArchiveOptions)
	structural.FunctionSignature[func() cfgremote.ResolveOptions](t, cfgremote.DefaultResolveOptions)
	structural.FunctionSignature[func() cfgremote.SelectRemoteOptions](t, cfgremote.DefaultSelectRemoteOptions)
	structural.FunctionSignature[func() cfgremote.SchemePolicyOptions](t, cfgremote.DefaultSchemePolicyOptions)
	structural.FunctionSignature[func() cfgremote.TranslateHTTPSettingsOptions](t, cfgremote.DefaultTranslateHTTPSettingsOptions)
	structural.FunctionSignature[func() cfgremote.LocalRemoteOptions](t, cfgremote.DefaultLocalRemoteOptions)
	structural.FunctionSignature[func() cfgremote.LikeGitCarrierSetOptions](t, cfgremote.DefaultLikeGitCarrierSetOptions)
	structural.FunctionSignature[func() cfgremote.HelperProcessOptions](t, cfgremote.DefaultHelperProcessOptions)
	structural.FunctionSignature[func() cfgremote.SSHKeyFileOptions](t, cfgremote.DefaultSSHKeyFileOptions)
	structural.FunctionSignature[func() cfgremote.DirectoryHookMaterializerOptions](t, cfgremote.DefaultDirectoryHookMaterializerOptions)
	structural.FunctionSignature[func() cfgremote.DirectoryHelperQuarantineOptions](t, cfgremote.DefaultDirectoryHelperQuarantineOptions)
	structural.FunctionSignature[func() cfgremote.ResolveReceiveHooksOptions](t, cfgremote.DefaultResolveReceiveHooksOptions)
	structural.FunctionSignature[func() cfgremote.TranslateUploadPackInputs](t, cfgremote.DefaultTranslateUploadPackInputs)
	structural.FunctionSignature[func() cfgremote.TranslateReceivePackInputs](t, cfgremote.DefaultTranslateReceivePackInputs)
	structural.FunctionSignature[func() cfgremote.TranslateUploadArchiveInputs](t, cfgremote.DefaultTranslateUploadArchiveInputs)
}

func TestLFSCoreStoresAndAgentStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-lfs-boundary",
		"REQ-lfs-dependencies",
		"REQ-lfs-resolved",
		"REQ-lfs-store-seam",
		"REQ-lfs-store-forms",
		"REQ-lfs-pointer-validator",
		"REQ-lfs-single-repository",
		"REQ-lfs-driver",
		"REQ-lfs-extensions",
		"REQ-lfs-lock-seam",
		"REQ-lfs-transfer-agent-package",
	)

	structural.NoImport(t, mod+"/lfs",
		"os/exec",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/stores/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)
	structural.NoImport(t, mod+"/lfs/agent",
		"crypto/sha256",
		"net/http",
		"os/exec",
		mod+"/lfs",
		mod+"/object",
		mod+"/reference",
		mod+"/repository",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/stores/...",
	)
	structural.NoImport(t, mod+"/stores/lfs/mem",
		"os/exec",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/stores/lfs/fs",
	)
	// Note: `stores/lfs/mem -> lfs -> transport -> crypto/x509` transitively reaches
	// stdlib `path/filepath`, while direct AST imports in `stores/lfs/mem` remain
	// confined by `allowlist` and `TestOracleAndTestBoundaryHygiene`.
	structural.NoImport(t, mod+"/stores/lfs/fs",
		"os/exec",
		mod+"/gitdir",
		mod+"/config",
		mod+"/config/...",
		mod+"/stores/lfs/mem",
	)

	// Core non-LFS packages and store bricks never import lfs (`REQ-lfs-boundary`).
	for _, corePkg := range []string{
		mod + "/lib/...",
		mod + "/pattern",
		mod + "/pattern/...",
		mod + "/regex",
		mod + "/regex/...",
		mod + "/pktline",
		mod + "/credential",
		mod + "/config",
		mod + "/object",
		mod + "/object/...",
		mod + "/reference",
		mod + "/reference/...",
		mod + "/index",
		mod + "/index/...",
		mod + "/revision",
		mod + "/revision/...",
		mod + "/diff",
		mod + "/diff/...",
		mod + "/merge",
		mod + "/merge/...",
		mod + "/worktree",
		mod + "/worktree/...",
		mod + "/repository",
		mod + "/gitdir",
		mod + "/transport",
		mod + "/transport/...",
		mod + "/stores/object/...",
		mod + "/stores/reference/...",
		mod + "/stores/index/...",
		mod + "/stores/worktree/...",
		mod + "/stores/credential/...",
	} {
		structural.NoImport(t, corePkg, mod+"/lfs", mod+"/lfs/...", mod+"/stores/lfs/...")
	}

	assertComparableType[lfs.ErrorKind]()
	assertComparableType[lfs.OID]()
	assertComparableType[lfs.PayloadPair]()
	assertComparableType[lfs.RepositoryID]()
	assertComparableType[lfs.PrincipalID]()
	assertComparableType[lfs.LockID]()
	assertComparableType[lfs.RetentionLeaseID]()
	assertComparableType[lfs.Lock]()
	assertComparableType[lfs.ExtensionRecord]()
	assertComparableType[lfs.FilterDirection]()
	assertComparableType[lfs.FilterRequest]()
	assertComparableType[plfs.WorkspaceEntryKind]()
	assertComparableType[plfs.WorkspaceEntry]()
	assertComparableType[lfsagent.ErrorKind]()

	// `object.WrapValidator` & `lfs` core capabilities, validators, filters, and stores
	structural.Implements[object.Validator](t, (object.ValidatorFunc)(nil))
	structural.FunctionSignature[func(object.Store, object.Validator) object.Store](t, object.WrapValidator)
	structural.FunctionSignature[func(object.Persister, object.Validator) object.Persister](t, object.WrapPersisterValidator)
	structural.FunctionSignature[func(any) object.Validator](t, object.ValidatorOf)

	structural.Implements[lfs.PayloadPresence](t, (lfs.PayloadPresenceFunc)(nil))
	structural.Implements[lfs.LockAuthorizer](t, (lfs.LockAuthorizerFunc)(nil))
	structural.Implements[lfs.LockableAttributeLookup](t, (lfs.LockableAttributeLookupFunc)(nil))
	structural.Implements[lfs.DemandFetcher](t, (lfs.DemandFetcherFunc)(nil))
	structural.Implements[lfs.FilterDriver](t, (lfs.FilterDriverFunc)(nil))
	structural.Implements[lfs.ProgramAuthorizer](t, (lfs.ProgramAuthorizerFunc)(nil))
	structural.Implements[lfs.ProcessStreamer](t, (lfs.ProcessStreamerFunc)(nil))
	structural.Implements[transport.PushVerdict](t, (*plfs.ResolvablePointerVerdict)(nil))
	structural.Implements[transport.PushVerdict](t, (*plfs.LockPushVerdict)(nil))
	structural.Implements[lfs.PayloadStore](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.FilterPayloadStore](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.PointerVerdictStore](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.PrunePayloadStore](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.IncompleteDownloadStore](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.LockStore](t, (*lfsmem.LockStore)(nil))
	structural.Implements[lfs.PayloadStore](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.FilterPayloadStore](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.PointerVerdictStore](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.PrunePayloadStore](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.IncompleteDownloadStore](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.PayloadFileBorrower](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.LockStore](t, (*lfsfs.LockStore)(nil))

	structural.FunctionSignature[func([]byte) (lfs.Pointer, bool)](t, lfs.RecognizePointer)
	structural.FunctionSignature[func([]byte) (lfs.Pointer, error)](t, lfs.ParsePointer)
	structural.FunctionSignature[func(lfs.OID, int64, []lfs.ExtensionRecord) ([]byte, error)](t, lfs.EncodePointer)
	structural.FunctionSignature[func(context.Context, string, io.Reader, lfs.PayloadPair, lfs.IOBounds, io.Writer) (lfs.PayloadPair, error)](t, lfs.ConsumeAndVerifyInput)
	structural.FunctionSignature[func(lfs.ResolvablePointerValidatorOptions) (object.Validator, error)](t, lfs.NewResolvablePointerValidator)
	structural.FunctionSignature[func(plfs.ResolvablePointerVerdictOptions) (*plfs.ResolvablePointerVerdict, error)](t, plfs.NewResolvablePointerVerdict)
	structural.FunctionSignature[func(plfs.LockPushVerdictOptions) (*plfs.LockPushVerdict, error)](t, plfs.NewLockPushVerdict)
	structural.FunctionSignature[func(context.Context, string, io.Reader, lfs.FilterOptions) (lfs.CleanResult, error)](t, lfs.Clean)
	structural.FunctionSignature[func(context.Context, string, io.Reader, io.Writer, lfs.FilterOptions) (lfs.SmudgeResult, error)](t, lfs.Smudge)
	structural.FunctionSignature[func(lfs.FilterOptions) (lfs.FilterDriver, error)](t, lfs.NewFilterDriver)
	structural.FunctionSignature[func(lfs.PrincipalID, lfs.LockSnapshot, lfs.LockableAttributeLookup) func(context.Context, string) (bool, error)](t, lfs.NewLockableReadOnlyRule)
	structural.FunctionSignature[func(lfs.FilterOptions) (filterproto.Handler, error)](t, plfs.NewFilterProcessHandler)
	structural.FunctionSignature[func(lfs.FilterOptions, plfs.DelayedSmudgeScheduler) (filterproto.DelayHandler, error)](t, plfs.NewDelayedFilterProcessHandler)
	structural.FunctionSignature[func(context.Context, plfs.ReachabilityScanOptions) (map[lfs.PayloadPair]struct{}, plfs.PruneResult, error)](t, plfs.ScanReachablePointers)
	structural.FunctionSignature[func(context.Context, plfs.PruneOptions) (plfs.PruneResult, error)](t, plfs.Prune)
	structural.FunctionSignature[func() lfs.IOBounds](t, lfs.DefaultIOBounds)
	structural.FunctionSignature[func() lfs.PutPayloadOptions](t, lfs.DefaultPutPayloadOptions)
	structural.FunctionSignature[func() lfs.DeletePayloadOptions](t, lfs.DefaultDeletePayloadOptions)
	structural.FunctionSignature[func() lfs.ResolvablePointerValidatorOptions](t, lfs.DefaultResolvablePointerValidatorOptions)
	structural.FunctionSignature[func() plfs.ResolvablePointerVerdictOptions](t, plfs.DefaultResolvablePointerVerdictOptions)
	structural.FunctionSignature[func() plfs.LockPushVerdictOptions](t, plfs.DefaultLockPushVerdictOptions)
	structural.FunctionSignature[func() lfs.FilterOptions](t, lfs.DefaultFilterOptions)
	structural.FunctionSignature[func() plfs.ReachabilityScanOptions](t, plfs.DefaultReachabilityScanOptions)
	structural.FunctionSignature[func() plfs.PruneOptions](t, plfs.DefaultPruneOptions)

	structural.FunctionSignature[func(lfsmem.Options) *lfsmem.Store](t, lfsmem.New)
	structural.FunctionSignature[func() *lfsmem.LockStore](t, lfsmem.NewLockStore)
	structural.FunctionSignature[func() lfsmem.Options](t, lfsmem.DefaultOptions)
	structural.FunctionSignature[func(context.Context, filetree.Tree, lfsfs.Options) (*lfsfs.Store, error)](t, lfsfs.OpenTree)
	structural.FunctionSignature[func(context.Context, string, lfsfs.Options) (*lfsfs.Store, error)](t, lfsfs.Open)
	structural.FunctionSignature[func(context.Context, filetree.Tree, lfsfs.LockOptions) (*lfsfs.LockStore, error)](t, lfsfs.OpenLockTree)
	structural.FunctionSignature[func(context.Context, string, lfsfs.LockOptions) (*lfsfs.LockStore, error)](t, lfsfs.OpenLockStore)
	structural.FunctionSignature[func(context.Context, filetree.Tree, lfsfs.TusOptions) (*lfsfs.TusStore, error)](t, lfsfs.OpenTusTree)
	structural.FunctionSignature[func(context.Context, string, lfsfs.TusOptions) (*lfsfs.TusStore, error)](t, lfsfs.OpenTusStore)
	structural.FunctionSignature[func() lfsfs.Options](t, lfsfs.DefaultOptions)
	structural.FunctionSignature[func() lfsfs.LockOptions](t, lfsfs.DefaultLockOptions)
	structural.FunctionSignature[func() lfsfs.TusOptions](t, lfsfs.DefaultTusOptions)

	// `lfs/agent` standalone stdlib-only capabilities & entry points
	structural.Implements[lfsagent.ProcessAuthorizer](t, (lfsagent.ProcessAuthorizerFunc)(nil))
	structural.Implements[lfsagent.ProcessStarter](t, (lfsagent.ProcessStarterFunc)(nil))
	structural.FunctionSignature[func(context.Context, io.Reader, io.Writer, lfsagent.ServerHandler, lfsagent.ServeOptions) error](t, lfsagent.Serve)
	structural.FunctionSignature[func(context.Context, lfsagent.BatchOptions) (lfsagent.BatchResult, error)](t, lfsagent.RunBatch)
	structural.FunctionSignature[func() lfsagent.Bounds](t, lfsagent.DefaultBounds)
	structural.FunctionSignature[func() lfsagent.ServeOptions](t, lfsagent.DefaultServeOptions)
	structural.FunctionSignature[func() lfsagent.BatchOptions](t, lfsagent.DefaultBatchOptions)
}

func TestLFSTransferAndConfigStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-inputs",
		"REQ-lfs-transfer-http-client",
		"REQ-lfs-transfer-ssh-forms",
		"REQ-lfs-transfer-ssh-auth-server",
		"REQ-lfs-transfer-http-auth-seam",
		"REQ-lfs-transfer-limits",
		"REQ-lfs-transfer-adapters",
		"REQ-lfs-transfer-ssh-server",
		"REQ-lfs-transfer-server-inputs",
		"REQ-lfs-transfer-minter",
		"REQ-architecture-dependency-direction",
		"REQ-architecture-substitution",
		"REQ-contracts-go-options",
	)

	const mod = "github.com/greatliontech/git-go"

	// Tier 1 `lfs/ssh` & `lfs/http` stay free of `os/exec`, `golang.org/x/crypto/ssh`, `stores/*`, `gitdir`, `config/*`, `host`, and `porcelain/*` (direct `worktree`-free AST imports enforced by `allowlist`).
	for _, pkg := range []string{mod + "/lfs/ssh", mod + "/lfs/http"} {
		structural.NoImport(t, pkg,
			"os/exec",
			"golang.org/x/crypto/ssh",
			"golang.org/x/crypto/ssh/agent",
			mod+"/gitdir",
			mod+"/stores/...",
			mod+"/config",
			mod+"/config/...",
			mod+"/host", mod+"/host/...",
			mod+"/porcelain/...",
		)
	}
	// Tier 3 `config/lfs` stays free of `"regexp"`, `gitdir`, `stores/*`, and `porcelain/*`; `porcelain/lfs` stays free of `os`, `os/exec`, `syscall`, `config/*`, and `host/*`; and `lfs/http` never imports sibling `lfs/ssh`.
	structural.NoImport(t, mod+"/lfs/http", mod+"/lfs/ssh")
	structural.NoImport(t, mod+"/config/lfs",
		"regexp",
		"regexp/syntax",
		mod+"/gitdir",
		mod+"/stores/...",
		mod+"/porcelain/...",
	)
	structural.NoImport(t, mod+"/porcelain/lfs",
		"os/exec",
		mod+"/config/file",
		mod+"/config/lfs",
		mod+"/config/remote",
		mod+"/config/repo",
		mod+"/host", mod+"/host/...",
	)

	assertComparableType[lfs.TransferOperation]()
	assertComparableType[lfsssh.TransferBounds]()
	assertComparableType[lfsssh.Action]()
	assertComparableType[lfshttp.AccessMode]()
	assertComparableType[lfshttp.Bounds]()
	assertComparableType[cfglfs.ErrorKind]()
	assertComparableType[lfs.SSHTransferMode]()
	assertComparableType[lfs.LocksVerifyMode]()
	assertComparableType[lfs.AgentDirection]()
	assertComparableType[lfs.Endpoint]()
	assertComparableType[lfs.PointerCandidate]()

	// Narrow capability seams & `*Func` adapters
	structural.Implements[transport.SSHCommandOpener](t, (transport.SSHCommandOpenerFunc)(nil))
	structural.Implements[transport.SSHCommandOpener](t, (*transport.SSHProgramCarrier)(nil))
	structural.FunctionSignature[func(tssh.CarrierOptions) transport.SSHCommandOpener](t, tssh.NewCommandOpener)

	structural.Implements[lfs.ServerAuthorizer](t, (lfs.ServerAuthorizerFunc)(nil))
	structural.Implements[lfs.HybridTokenProvider](t, (lfs.HybridTokenAcquireFunc)(nil))
	structural.Implements[lfs.HybridTokenProvider](t, (*lfsssh.TokenProvider)(nil))
	structural.Implements[lfs.ServerPayloadStore](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.ServerPayloadStore](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.RangePayloadReader](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.RangePayloadReader](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.RangePayloadReader](t, (lfs.RangePayloadReaderFunc)(nil))
	structural.Implements[lfs.TusUploadStore](t, (*lfsfs.TusStore)(nil))
	structural.FunctionSignature[func(context.Context, string, time.Duration, io.Reader) io.ReadCloser](t, lfs.NewIdleBoundedReader)
	structural.FunctionSignature[func(context.Context, string, lfs.PayloadPair, int64, int64, lfs.IOBounds, io.ReadCloser) (io.ReadCloser, error)](t, lfs.NewBoundedRangeReader)
	structural.Implements[lfs.RepositoryAvailabilityLookup](t, (*lfsmem.Store)(nil))
	structural.Implements[lfs.RepositoryAvailabilityLookup](t, (*lfsfs.Store)(nil))
	structural.Implements[lfs.PayloadFileLinker](t, (*lfsfs.Store)(nil))

	structural.Implements[lfsssh.AuthenticateMinter](t, (lfsssh.AuthenticateMinterFunc)(nil))
	structural.Implements[lfsssh.TransferActionMinter](t, (lfsssh.TransferActionMinterFunc)(nil))
	structural.Implements[lfsssh.TransferActionValidator](t, (lfsssh.TransferActionValidatorFunc)(nil))

	structural.Implements[lfshttp.ActionMinter](t, (lfshttp.ActionMinterFunc)(nil))
	structural.Implements[lfshttp.ActionValidator](t, (lfshttp.ActionValidatorFunc)(nil))
	structural.Implements[lfshttp.RequestAuthenticator](t, (lfshttp.RequestAuthenticatorFunc)(nil))
	structural.Implements[lfshttp.SPNEGOTokenProvider](t, (lfshttp.SPNEGOTokenProviderFunc)(nil))
	structural.Implements[lfshttp.SPNEGOHostResolver](t, (lfshttp.SPNEGOHostResolverFunc)(nil))
	structural.Implements[http.Handler](t, (*lfshttp.Server)(nil))
	structural.Implements[http.Handler](t, (*lfshttp.LockServer)(nil))

	// Key symmetric signatures & `Default*` constructors
	structural.FunctionSignature[func(context.Context, lfsssh.AuthenticateOptions) (lfs.HybridToken, error)](t, lfsssh.Authenticate)
	structural.FunctionSignature[func(context.Context, io.Writer, lfsssh.AuthenticateServerOptions) error](t, lfsssh.ServeAuthenticate)
	structural.FunctionSignature[func(context.Context, lfsssh.SessionOptions) (*lfsssh.Session, error)](t, lfsssh.OpenSession)
	structural.FunctionSignature[func(lfsssh.SessionOptions) (*lfsssh.Client, error)](t, lfsssh.NewClient)
	structural.FunctionSignature[func(context.Context, io.Reader, io.Writer, lfsssh.TransferServerOptions) (lfsssh.TransferServerResult, error)](t, lfsssh.ServeTransfer)
	structural.FunctionSignature[func() lfsssh.TransferBounds](t, lfsssh.DefaultTransferBounds)
	structural.FunctionSignature[func() lfsssh.AuthenticateOptions](t, lfsssh.DefaultAuthenticateOptions)
	structural.FunctionSignature[func() lfsssh.AuthenticateServerOptions](t, lfsssh.DefaultAuthenticateServerOptions)
	structural.FunctionSignature[func() lfsssh.SessionOptions](t, lfsssh.DefaultSessionOptions)
	structural.FunctionSignature[func() lfsssh.TransferServerOptions](t, lfsssh.DefaultTransferServerOptions)

	structural.FunctionSignature[func() lfshttp.AuthFunc](t, lfshttp.BasicAuthFunc)
	structural.FunctionSignature[func(lfshttp.SPNEGOTokenProvider, lfshttp.SPNEGOHostResolver) lfshttp.AuthFunc](t, lfshttp.NegotiateAuthFunc)
	structural.FunctionSignature[func(lfshttp.ExchangeOptions) (*lfshttp.ExchangeEngine, error)](t, lfshttp.NewExchangeEngine)
	structural.FunctionSignature[func(lfshttp.ClientOptions) (*lfshttp.Client, error)](t, lfshttp.NewClient)
	structural.FunctionSignature[func(lfshttp.ServerOptions) (*lfshttp.Server, error)](t, lfshttp.NewServer)
	structural.FunctionSignature[func() lfs.TusUploadStore](t, lfshttp.NewMemoryTusUploadStore)
	structural.FunctionSignature[func(lfshttp.MemoryTusOptions) (lfs.TusUploadStore, error)](t, lfshttp.NewMemoryTusUploadStoreWithOptions)
	structural.FunctionSignature[func() lfshttp.MemoryTusOptions](t, lfshttp.DefaultMemoryTusOptions)
	structural.FunctionSignature[func() lfshttp.Bounds](t, lfshttp.DefaultBounds)
	structural.FunctionSignature[func() lfshttp.ExchangeOptions](t, lfshttp.DefaultExchangeOptions)
	structural.FunctionSignature[func() lfshttp.ClientOptions](t, lfshttp.DefaultClientOptions)
	structural.FunctionSignature[func() lfshttp.ServerOptions](t, lfshttp.DefaultServerOptions)

	structural.FunctionSignature[func(lfshttp.LockClientOptions) (*lfshttp.LockClient, error)](t, lfshttp.NewLockClient)
	structural.FunctionSignature[func(*lfshttp.ExchangeEngine) (*lfshttp.LockClient, error)](t, lfshttp.NewLockClientWithEngine)
	structural.FunctionSignature[func(lfshttp.LockServerOptions) (*lfshttp.LockServer, error)](t, lfshttp.NewLockServer)
	structural.FunctionSignature[func() lfshttp.LockClientOptions](t, lfshttp.DefaultLockClientOptions)
	structural.FunctionSignature[func() lfshttp.LockServerOptions](t, lfshttp.DefaultLockServerOptions)
	structural.FunctionSignature[func() lfshttp.LockListFilter](t, lfshttp.DefaultLockListFilter)
	structural.FunctionSignature[func() lfshttp.LockVerifyOptions](t, lfshttp.DefaultLockVerifyOptions)

	structural.FunctionSignature[func(context.Context, host.Environment) (host.KerberosSettings, error)](t, host.ResolveKerberosSettings)
	structural.FunctionSignature[func(context.Context, credential.Destination, string, host.AddressLookup) (string, error)](t, host.ResolveNegotiateSPNHost)

	structural.Implements[lfs.StandaloneFactory](t, (lfs.StandaloneFactoryFunc)(nil))
	structural.Implements[gitdir.StorageRootResolver](t, (gitdir.StorageRootResolverFunc)(nil))
	structural.Implements[gitdir.StorageRootResolver](t, cfglfs.StorageRootResolver{})
	structural.Implements[lfsfs.StandaloneDirResolver](t, (lfsfs.StandaloneDirResolverFunc)(nil))
	structural.Implements[lfsfs.StandaloneDirResolver](t, (*gitdir.StandaloneSubdirResolver)(nil))

	structural.FunctionSignature[func(context.Context, cfglfs.SourceOptions) (cfglfs.Loaded, error)](t, cfglfs.Load)
	structural.FunctionSignature[func(*config.View, cfglfs.Loaded) cfglfs.MergedConfig](t, cfglfs.Merge)
	structural.FunctionSignature[func(cfglfs.MergedConfig) ([]lfs.ExtensionSpec, cfglfs.TranslatedFilterRegistration, error)](t, cfglfs.TranslateExtensions)
	structural.FunctionSignature[func(cfglfs.ExtensionProgramOptions) (lfs.ProgramAuthorizer, lfs.ProcessStreamer)](t, cfglfs.AdaptExtensionProgramOptions)
	structural.FunctionSignature[func(context.Context, cfglfs.MergedConfig, cfglfs.RemoteSelectOptions) (string, error)](t, cfglfs.SelectRemote)
	structural.FunctionSignature[func(context.Context, cfglfs.MergedConfig, cfglfs.DiscoverEndpointOptions) (lfs.Endpoint, error)](t, cfglfs.DiscoverEndpoint)
	structural.FunctionSignature[func(context.Context, cfglfs.MergedConfig, cfglfs.TranslateSettingsOptions) (cfglfs.TranslatedTransferSettings, error)](t, cfglfs.TranslateTransferSettings)
	structural.FunctionSignature[func(*http.Client, time.Duration) *http.Client](t, cfglfs.BuildHTTPClientCloneWithTLSTimeout)
	structural.FunctionSignature[func() cfglfs.StorageRootResolver](t, cfglfs.NewStorageRootResolver)

	structural.FunctionSignature[func(context.Context, gitdir.Layout, string, gitdir.StorageRootResolver) (string, error)](t, gitdir.ResolveStorageDir)
	structural.FunctionSignature[func(string) gitdir.StandaloneSubdirOptions](t, gitdir.DefaultStandaloneSubdirOptions)
	structural.FunctionSignature[func(gitdir.StandaloneSubdirOptions) *gitdir.StandaloneSubdirResolver](t, gitdir.NewStandaloneSubdirResolver)
	structural.FunctionSignature[func(lfsfs.StandaloneDirResolver, lfsfs.Options) lfs.StandaloneFactory](t, lfsfs.NewStandaloneFactory)

	structural.FunctionSignature[func(context.Context, lfs.PayloadReader, lfs.PayloadWriter, []lfs.PayloadPair, plfs.CopyOptions) ([]lfshttp.ItemOutcome, error)](t, plfs.CopyPayloads)
	structural.FunctionSignature[func() plfs.CopyOptions](t, plfs.DefaultCopyOptions)
	structural.FunctionSignature[func(context.Context, lfs.PayloadReader, []lfs.PayloadPair, plfs.StandaloneFileOptions) ([]lfshttp.ItemOutcome, error)](t, plfs.UploadStandaloneFile)
	structural.FunctionSignature[func(context.Context, lfs.PayloadWriter, []lfs.PayloadPair, plfs.StandaloneFileOptions) ([]lfshttp.ItemOutcome, error)](t, plfs.DownloadStandaloneFile)
	structural.FunctionSignature[func(context.Context, lfs.TransferOperation, lfs.PayloadReadWriter, []lfs.PayloadPair, plfs.StandaloneFileOptions) ([]lfshttp.ItemOutcome, error)](t, plfs.TransferStandaloneFile)
	structural.FunctionSignature[func() plfs.StandaloneFileOptions](t, plfs.DefaultStandaloneFileOptions)
	structural.FunctionSignature[func(plfs.StandaloneFileAgentHandlerOptions) (lfsagent.ServerHandler, error)](t, plfs.NewStandaloneFileAgentHandler)
	structural.FunctionSignature[func() plfs.StandaloneFileAgentHandlerOptions](t, plfs.DefaultStandaloneFileAgentHandlerOptions)
	structural.FunctionSignature[func(context.Context, io.Reader, io.Writer, plfs.StandaloneFileAgentHandlerOptions, lfsagent.ServeOptions) error](t, plfs.ServeStandaloneFileAgent)
	structural.FunctionSignature[func(context.Context, lfs.PayloadReader, []lfs.PointerCandidate, plfs.UploadBeforePushOptions) (plfs.UploadBeforePushResult, error)](t, plfs.UploadBeforePush)
	structural.FunctionSignature[func() plfs.UploadBeforePushOptions](t, plfs.DefaultUploadBeforePushOptions)
	structural.FunctionSignature[func(context.Context, lfs.PayloadWriter, []lfs.PointerCandidate, plfs.FetchPayloadsOptions) (plfs.FetchPayloadsResult, error)](t, plfs.FetchPayloads)
	structural.FunctionSignature[func() plfs.FetchPayloadsOptions](t, plfs.DefaultFetchPayloadsOptions)
}

func TestRegexAndPorcelainGrepStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-regex-provider",
		"REQ-regex-provider-capabilities",
		"REQ-regex-provider-boolean",
		"REQ-regex-provider-context",
		"REQ-regex-provider-slicing",
		"REQ-regex-inputs",
		"REQ-grep-inputs",
		"REQ-grep-engines",
		"REQ-grep-construct",
		"REQ-grep-predicate-boolean",
		"REQ-grep-predicate-ranges",
		"REQ-grep-compatible-subjects",
		"REQ-grep-compatible-context",
		"REQ-grep-compatible-mechanism",
		"REQ-architecture-divergence-route",
		"REQ-architecture-dependency-direction",
		"REQ-architecture-substitution",
		"REQ-contracts-go-options",
	)

	const mod = "github.com/greatliontech/git-go"

	structural.NoImport(t, mod+"/regex",
		"regexp",
		mod+"/regex/stdlib",
		mod+"/config",
		mod+"/config/...",
		mod+"/gitdir",
		mod+"/stores/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)
	structural.NoImport(t, mod+"/porcelain/grep",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/config",
		mod+"/config/...",
		mod+"/gitdir",
		mod+"/stores/...",
		mod+"/host", mod+"/host/...",
	)
	structural.NoImport(t, mod+"/config/repo",
		"regexp",
		"regexp/syntax",
		mod+"/porcelain/...",
	)

	assertComparableType[regex.Dialect]()
	assertComparableType[regex.Locale]()
	assertComparableType[regex.ErrorKind]()
	assertComparableType[regex.Capabilities]()
	assertComparableType[regex.Span]()
	assertComparableType[regex.Limits]()

	assertComparableType[pgrep.ErrorKind]()
	assertComparableType[pgrep.SourceKind]()
	assertComparableType[pgrep.SourceIdentity]()
	assertComparableType[pgrep.BinaryHandling]()
	assertComparableType[pgrep.SubmoduleStatus]()
	assertComparableType[pgrep.LineKind]()
	assertComparableType[pgrep.ByteRange]()
	assertComparableType[pgrep.ClauseKind]()
	assertComparableType[repo.GrepConfig]()

	// Narrow capability seams & *Func adapters
	structural.Implements[regex.Compiler](t, (regex.CompilerFunc)(nil))
	structural.Implements[pgrep.SubmoduleResolver](t, (pgrep.SubmoduleResolverFunc)(nil))
	structural.Implements[pgrep.EventSink](t, (pgrep.EventSinkFunc)(nil))
	structural.Implements[pgrep.Expr](t, pgrep.Atom{})
	structural.Implements[pgrep.Expr](t, pgrep.Not{})
	structural.Implements[pgrep.Expr](t, pgrep.And{})
	structural.Implements[pgrep.Expr](t, pgrep.Or{})

	// Key symmetric signatures & Default* constructors
	structural.FunctionSignature[func() regex.Limits](t, regex.DefaultLimits)
	structural.FunctionSignature[func() regex.CompileOptions](t, regex.DefaultCompileOptions)
	structural.FunctionSignature[func() regex.Compiler](t, regex.NewFixedCompiler)
	structural.FunctionSignature[func(string, regex.CompileOptions) (regex.Matcher, error)](t, regex.CompileFixed)
	structural.FunctionSignature[func(bool, func(context.Context, string) (bool, error)) regex.Matcher](t, regex.NewBooleanMatcher)
	structural.FunctionSignature[func(regex.Matcher) regex.Matcher](t, regex.Serialize)
	structural.FunctionSignature[func(regexstdlib.Options) regex.Compiler](t, regexstdlib.NewCompiler)
	structural.FunctionSignature[func(*regexp.Regexp) regex.Matcher](t, regexstdlib.WrapRegexp)

	structural.FunctionSignature[func() pgrep.Options](t, pgrep.DefaultOptions)
	structural.FunctionSignature[func() pgrep.SourceOptions](t, pgrep.DefaultSourceOptions)
	structural.FunctionSignature[func() pgrep.CompatibleOptions](t, pgrep.DefaultCompatibleOptions)
	structural.FunctionSignature[func(context.Context, pgrep.SourceOptions) ([]pgrep.Subject, []pgrep.SkippedSubmodule, error)](t, pgrep.EnumerateSubjects)
	structural.FunctionSignature[func(context.Context, pgrep.Options) (*pgrep.Stream, error)](t, pgrep.OpenStream)
	structural.FunctionSignature[func(context.Context, pgrep.Options) (pgrep.Result, error)](t, pgrep.Search)
	structural.FunctionSignature[func(context.Context, pgrep.Options) (pgrep.QuietResult, error)](t, pgrep.Quiet)
	structural.FunctionSignature[func(context.Context, pgrep.CompatibleOptions) (pgrep.CompatibleResult, error)](t, pgrep.SearchCompatible)

	structural.FunctionSignature[func() repo.GrepConfig](t, repo.DefaultGrepConfig)
	structural.FunctionSignature[func() repo.GrepConfigInput](t, repo.DefaultGrepConfigInput)
	structural.FunctionSignature[func(*config.View, repo.GrepConfigInput) (repo.GrepConfig, error)](t, repo.TranslateGrepConfig)
	structural.FunctionSignature[func(repo.GrepConfig, error) bool](t, repo.ShouldFallbackToNoIndex)
}

func TestIntegrityAndFsckStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-integrity-storage-capabilities",
		"REQ-integrity-inputs",
		"REQ-integrity-options",
		"REQ-architecture-dependency-direction",
		"REQ-architecture-substitution",
		"REQ-contracts-go-options",
	)

	const mod = "github.com/greatliontech/git-go"

	structural.NoImport(t, mod+"/policy/fsck",
		"os/exec",
		"path/filepath",
		mod+"/lib/fsio",
		mod+"/lib/lockfile",
		mod+"/lib/filetree",
		mod+"/config/file",
		mod+"/config/repo",
		mod+"/gitdir",
		mod+"/stores/...",
		mod+"/host", mod+"/host/...",
		mod+"/porcelain/...",
	)
	structural.NoImport(t, mod+"/config/repo",
		"regexp",
		"regexp/syntax",
		mod+"/porcelain/...",
	)

	assertComparableType[fsck.ErrorKind]()
	assertComparableType[fsck.DiagnosticCategory]()
	assertComparableType[fsck.SourceScope]()
	assertComparableType[fsck.SubjectKind]()
	assertComparableType[fsck.PhaseKind]()
	assertComparableType[fsck.PhaseStatus]()
	assertComparableType[fsck.MetadataKind]()
	assertComparableType[repo.FsckOptionsOverrides]()

	structural.Implements[object.PhysicalOptionsVerifier](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[object.MIDXVerifier](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[object.SourcePartitionProvider](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[object.SourcePartitionProvider](t, (*multi.Store)(nil))
	structural.Implements[object.SourcePartitionProvider](t, (*multi.Union)(nil))
	structural.Implements[commitgraph.StoreVerifier](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[bitmap.StoreVerifier](t, (*gitdir.ObjectStore)(nil))

	structural.FunctionSignature[func() *check.Catalog](t, fsck.Catalog)
	structural.FunctionSignature[func() *check.Catalog](t, fsck.MetadataCatalog)
	structural.FunctionSignature[func() fsck.Options](t, fsck.DefaultOptions)
	structural.FunctionSignature[func() fsck.Options](t, fsck.DefaultCheckObjectsOptions)
	structural.FunctionSignature[func() fsck.Options](t, fsck.ConnectivityOnlyOptions)
	structural.FunctionSignature[func(fsck.Options) error](t, fsck.ValidateOptions)
	structural.FunctionSignature[func(context.Context, fsck.Parts, fsck.Options) (fsck.Report, error)](t, fsck.Check)
	structural.FunctionSignature[func(context.Context, object.Reader, []object.ID, fsck.Options) (fsck.Report, error)](t, fsck.CheckObjects)
	structural.FunctionSignature[func(context.Context, *repository.Repository, fsck.Options) (fsck.Report, error)](t, fsck.CheckRepository)
	structural.FunctionSignature[func() repo.FsckConfig](t, repo.DefaultFsckConfig)
	structural.FunctionSignature[func(context.Context, *config.View, repo.FsckConfigInput) (repo.FsckConfig, error)](t, repo.TranslateFsckConfig)
}

func TestRerereReplaceBisectBlameDescribeArchiveStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-inputs",
		"REQ-rerere-explicit",
		"REQ-rerere-seam",
		"REQ-merge-sequence-rerere-input",
		"REQ-replace-inputs",
		"REQ-replace-options",
		"REQ-bisect-inputs",
		"REQ-blame-inputs",
		"REQ-describe-inputs",
		"REQ-archive-inputs",
		"REQ-architecture-dependency-direction",
		"REQ-architecture-substitution",
	)

	const mod = "github.com/greatliontech/git-go"

	for _, pkg := range []string{
		mod + "/porcelain/archive",
		mod + "/porcelain/bisect",
		mod + "/porcelain/blame",
		mod + "/porcelain/describe",
		mod + "/porcelain/replace",
		mod + "/porcelain/rerere",
	} {
		structural.NoImport(t, pkg,
			"os/exec",
			mod+"/gitdir",
			mod+"/stores/...",
			mod+"/host", mod+"/host/...",
		)
	}

	assertComparableType[prerere.ErrorKind]()
	assertComparableType[prerere.ConflictIdentity]()
	assertComparableType[prerere.CacheStepKind]()
	assertComparableType[prerere.Cutoffs]()
	assertComparableType[preplace.ErrorKind]()
	assertComparableType[pbisect.ErrorKind]()
	assertComparableType[pbisect.ResetWhenFoundMode]()
	assertComparableType[repo.RerereConfig]()
	assertComparableType[repo.RerereCutoffs]()

	structural.Implements[prerere.Store](t, (*prerere.MemStore)(nil))
	structural.Implements[prerere.Store](t, (*prerere.TreeStore)(nil))
	structural.Implements[worktree.ConflictRecorder](t, (*prerere.Recorder)(nil))
	structural.Implements[describe.StatusProbe](t, (*pdescribe.WorktreeStatusProbe)(nil))
	structural.Implements[describe.StatusProbe](t, (*pdescribe.IndexStatusProbe)(nil))

	structural.FunctionSignature[func(object.Format) prerere.NormalizeOptions](t, prerere.DefaultNormalizeOptions)
	structural.FunctionSignature[func() prerere.ResolveOptions](t, prerere.DefaultResolveOptions)
	structural.FunctionSignature[func() prerere.RecorderOptions](t, prerere.DefaultRecorderOptions)
	structural.FunctionSignature[func() prerere.DiffOptions](t, prerere.DefaultDiffOptions)
	structural.FunctionSignature[func() prerere.ClearOptions](t, prerere.DefaultClearOptions)
	structural.FunctionSignature[func() prerere.ForgetOptions](t, prerere.DefaultForgetOptions)
	structural.FunctionSignature[func(time.Time) prerere.Cutoffs](t, prerere.DefaultCutoffs)
	structural.FunctionSignature[func(time.Time) prerere.CountStaleOptions](t, prerere.DefaultCountStaleOptions)
	structural.FunctionSignature[func(time.Time) prerere.ExpireOptions](t, prerere.DefaultExpireOptions)
	structural.FunctionSignature[func(object.Format) prerere.TreeStoreOptions](t, prerere.DefaultTreeStoreOptions)
	structural.FunctionSignature[func([]prerere.TrackedConflict, index.EntryValidator) ([]byte, error)](t, prerere.EncodeTracking)
	structural.FunctionSignature[func() worktree.RerereWorktreeOptions](t, worktree.DefaultRerereWorktreeOptions)
	structural.FunctionSignature[func() worktree.BisectStartOptions](t, worktree.DefaultBisectStartOptions)
	structural.FunctionSignature[func() worktree.BisectMarkOptions](t, worktree.DefaultBisectMarkOptions)
	structural.FunctionSignature[func() worktree.BisectNextOptions](t, worktree.DefaultBisectNextOptions)
	structural.FunctionSignature[func() worktree.BisectResetOptions](t, worktree.DefaultBisectResetOptions)
	structural.FunctionSignature[func(time.Time) repo.RerereCutoffs](t, repo.DefaultRerereCutoffs)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (preplace.Target, error)](t, preplace.ForStores)
	structural.FunctionSignature[func(*repository.Repository) (preplace.Target, error)](t, preplace.ForRepository)
	structural.FunctionSignature[func() preplace.CreateOptions](t, preplace.DefaultCreateOptions)
	structural.FunctionSignature[func() preplace.DeleteOptions](t, preplace.DefaultDeleteOptions)
	structural.FunctionSignature[func() preplace.ListOptions](t, preplace.DefaultListOptions)
	structural.FunctionSignature[func() preplace.GraftOptions](t, preplace.DefaultGraftOptions)
	structural.FunctionSignature[func() preplace.EditRawOptions](t, preplace.DefaultEditRawOptions)
	structural.FunctionSignature[func() preplace.ConvertGraftFileOptions](t, preplace.DefaultConvertGraftFileOptions)
	structural.FunctionSignature[func(*worktree.Worktree) (pbisect.Target, error)](t, pbisect.ForWorktree)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pbisect.Target, error)](t, pbisect.ForStores)
	structural.FunctionSignature[func(*repository.Repository) (pbisect.Target, error)](t, pbisect.ForRepository)
	structural.FunctionSignature[func(pbisect.Target, statefiles.StateTree) pbisect.Target](t, (pbisect.Target).WithState)
	structural.FunctionSignature[func(pbisect.Target, reference.Name) pbisect.Target](t, (pbisect.Target).WithHeadRef)
	structural.FunctionSignature[func(context.Context, pbisect.Target, pbisect.ClassifyOptions) (pbisect.TransitionOutcome, error)](t, pbisect.Bad)
	structural.FunctionSignature[func(context.Context, pbisect.Target, pbisect.ClassifyOptions) (pbisect.TransitionOutcome, error)](t, pbisect.Good)
	structural.FunctionSignature[func(context.Context, pbisect.Target, pbisect.ClassifyOptions) (pbisect.TransitionOutcome, error)](t, pbisect.Skip)
	structural.FunctionSignature[func() pbisect.StartOptions](t, pbisect.DefaultStartOptions)
	structural.FunctionSignature[func() pbisect.ClassifyOptions](t, pbisect.DefaultClassifyOptions)
	structural.FunctionSignature[func() pbisect.NextOptions](t, pbisect.DefaultNextOptions)
	structural.FunctionSignature[func() pbisect.ResetOptions](t, pbisect.DefaultResetOptions)
	structural.FunctionSignature[func() pbisect.ReplayOptions](t, pbisect.DefaultReplayOptions)
	structural.FunctionSignature[func() pbisect.RunOptions](t, pbisect.DefaultRunOptions)
	structural.FunctionSignature[func(*repository.Repository) (pblame.Target, error)](t, pblame.ForRepository)
	structural.FunctionSignature[func(*worktree.Worktree) (pblame.Target, error)](t, pblame.ForWorktree)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pblame.Target, error)](t, pblame.ForStores)
	structural.FunctionSignature[func() blame.Options](t, pblame.DefaultWorktreeOptions)
	structural.FunctionSignature[func(*repository.Repository) (pdescribe.Target, error)](t, pdescribe.ForRepository)
	structural.FunctionSignature[func(*worktree.Worktree) (pdescribe.Target, error)](t, pdescribe.ForWorktree)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pdescribe.Target, error)](t, pdescribe.ForStores)
	structural.FunctionSignature[func(pdescribe.Target, index.Reader) pdescribe.Target](t, (pdescribe.Target).WithIndex)
	structural.FunctionSignature[func(pdescribe.Target, worktree.Workspace) pdescribe.Target](t, (pdescribe.Target).WithWorkspace)
	structural.FunctionSignature[func(context.Context, pdescribe.Target, pdescribe.WorktreeOptions) (describe.Result, error)](t, pdescribe.Status)
	structural.FunctionSignature[func(context.Context, *worktree.Worktree, pdescribe.WorktreeOptions) (describe.Result, error)](t, pdescribe.Worktree)
	structural.FunctionSignature[func() pdescribe.StatusProbeOptions](t, pdescribe.DefaultStatusProbeOptions)
	structural.FunctionSignature[func() pdescribe.WorktreeOptions](t, pdescribe.DefaultWorktreeOptions)
	structural.FunctionSignature[func() parchive.RuleOptions](t, parchive.DefaultRuleOptions)
	structural.FunctionSignature[func() parchive.Options](t, parchive.DefaultOptions)
	structural.FunctionSignature[func(tarchive.GenerateOptions) error](t, tarchive.ValidateGenerateOptions)
}

func TestNotesAndPatchmailStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-notes-inputs",
		"REQ-notes-composition",
		"REQ-notes-write-scope",
		"REQ-patch-mail-tier-boundary",
		"REQ-patch-mail-inputs",
		"REQ-format-patch-inputs",
		"REQ-format-patch-read-inputs",
		"REQ-patch-mail-hook-data",
		"REQ-architecture-dependency-direction",
		"REQ-architecture-substitution",
		"REQ-contracts-go-options",
	)

	const mod = "github.com/greatliontech/git-go"

	// Prove REQ-patch-mail-tier-boundary and OS/gitdir/store/config isolation.
	structural.NoImport(t, mod+"/diff/patch",
		mod+"/merge",
		mod+"/merge/...",
		mod+"/porcelain/...",
		mod+"/config",
		mod+"/config/...",
	)
	for _, pkg := range []string{
		mod + "/porcelain/notes",
		mod + "/porcelain/patchmail",
	} {
		structural.NoImport(t, pkg,
			"os/exec",
			"path/filepath",
			mod+"/lib/fsio",
			mod+"/lib/lockfile",
			mod+"/lib/filetree",
			mod+"/config",
			mod+"/config/...",
			mod+"/gitdir",
			mod+"/stores/...",
			mod+"/host", mod+"/host/...",
		)
	}

	assertComparableType[pnotes.ErrorKind]()
	assertComparableType[pnotes.Outcome]()
	assertComparableType[pnotes.StepKind]()
	assertComparableType[pnotes.MessagePartKind]()
	assertComparableType[pnotes.RemoveOutcome]()
	assertComparableType[pnotes.MergeStrategy]()
	assertComparableType[ppatchmail.ErrorKind]()
	assertComparableType[ppatchmail.EventKind]()
	assertComparableType[ppatchmail.NumberedMode]()
	assertComparableType[ppatchmail.ThreadMode]()
	assertComparableType[ppatchmail.MIMEMode]()
	assertComparableType[ppatchmail.MailFormat]()
	assertComparableType[ppatchmail.SourceKind]()
	assertComparableType[ppatchmail.QuotedCRAction]()
	assertComparableType[ppatchmail.SubjectCleanupMode]()
	assertComparableType[ppatchmail.ShowFormat]()
	assertComparableType[ppatchmail.RerereAutoUpdateMode]()
	assertComparableType[worktree.AMEmptyPolicy]()
	assertComparableType[repo.NotesCombineMode]()
	assertComparableType[repo.FormatNumberedMode]()
	assertComparableType[repo.FormatThreadMode]()
	assertComparableType[repo.FormatAutoBaseMode]()
	assertComparableType[repo.QuotedCRAction]()

	structural.Implements[pnotes.EventSink](t, (pnotes.EventSinkFunc)(nil))
	structural.Implements[ppatchmail.EncodingConverter](t, (ppatchmail.EncodingConverterFunc)(nil))
	structural.Implements[ppatchmail.SeriesSourceReader](t, (ppatchmail.SeriesSourceReaderFunc)(nil))
	structural.Implements[ppatchmail.EventSink](t, (ppatchmail.EventSinkFunc)(nil))
	structural.Implements[error](t, (*ppatchmail.AMOperationError)(nil))
	structural.Implements[worktree.AMMailDecoder](t, (worktree.AMMailDecoderFunc)(nil))
	structural.Implements[repo.SignatureLoader](t, (repo.SignatureLoaderFunc)(nil))
	structural.Implements[merge.ApplypatchMsgHook](t, (merge.ApplypatchMsgHookFunc)(nil))
	structural.Implements[merge.PreApplypatchHook](t, (merge.PreApplypatchHookFunc)(nil))
	structural.Implements[merge.PostApplypatchHook](t, (merge.PostApplypatchHookFunc)(nil))
	structural.Implements[merge.ExternalProgramHook](t, repo.NewApplypatchMsgHook("applypatch-msg", ".git/rebase-apply/final-commit", repo.MergeHookAdapterOptions{}).(merge.ExternalProgramHook))
	structural.Implements[merge.ExternalProgramHook](t, repo.NewPreApplypatchHook("pre-applypatch", repo.MergeHookAdapterOptions{}).(merge.ExternalProgramHook))
	structural.Implements[merge.ExternalProgramHook](t, repo.NewPostApplypatchHook("post-applypatch", repo.MergeHookAdapterOptions{}).(merge.ExternalProgramHook))

	structural.FunctionSignature[func(*worktree.Worktree) (pnotes.Target, error)](t, pnotes.ForWorktree)
	structural.FunctionSignature[func(*repository.Repository) (pnotes.Target, error)](t, pnotes.ForRepository)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pnotes.Target, error)](t, pnotes.ForStores)
	structural.FunctionSignature[func(pnotes.Target, statefiles.WritableStateTree) (pnotes.Target, error)](t, (pnotes.Target).WithStateTree)
	structural.FunctionSignature[func(pnotes.Target, reference.Name) pnotes.Target](t, (pnotes.Target).WithHeadRef)
	structural.FunctionSignature[func(string) (pnotes.MergeStrategy, bool)](t, pnotes.ParseMergeStrategy)
	structural.FunctionSignature[func(pnotes.RefSelection) (reference.Name, error)](t, pnotes.ResolveRefName)
	structural.FunctionSignature[func() merge.TreeOptions](t, merge.DefaultAMTreeOptions)
	structural.FunctionSignature[func() worktree.AMStartOptions](t, worktree.DefaultAMStartOptions)
	structural.FunctionSignature[func() ppatchmail.FormatPatchOptions](t, ppatchmail.DefaultFormatPatchOptions)
	structural.FunctionSignature[func() ppatchmail.SplitOptions](t, ppatchmail.DefaultSplitOptions)
	structural.FunctionSignature[func() ppatchmail.MailInfoOptions](t, ppatchmail.DefaultMailInfoOptions)
	structural.FunctionSignature[func() ppatchmail.AMOptions](t, ppatchmail.DefaultAMOptions)
	structural.FunctionSignature[func() ppatchmail.AMContinueOptions](t, ppatchmail.DefaultAMContinueOptions)
	structural.FunctionSignature[func() ppatchmail.AMSkipOptions](t, ppatchmail.DefaultAMSkipOptions)
	structural.FunctionSignature[func() ppatchmail.AMAbortOptions](t, ppatchmail.DefaultAMAbortOptions)
	structural.FunctionSignature[func() ppatchmail.AMQuitOptions](t, ppatchmail.DefaultAMQuitOptions)
	structural.FunctionSignature[func() ppatchmail.ShowPendingOptions](t, ppatchmail.DefaultShowPendingOptions)
	structural.FunctionSignature[func(string) (ppatchmail.QuotedCRAction, bool)](t, ppatchmail.ParseQuotedCRAction)
	structural.FunctionSignature[func() pnotes.CommitIdentityOptions](t, pnotes.DefaultCommitIdentityOptions)
	structural.FunctionSignature[func() pnotes.GetRefOptions](t, pnotes.DefaultGetRefOptions)
	structural.FunctionSignature[func() pnotes.MergeFinalizeOptions](t, pnotes.DefaultMergeFinalizeOptions)
	structural.FunctionSignature[func() pnotes.MergeAbortOptions](t, pnotes.DefaultMergeAbortOptions)
	structural.FunctionSignature[func() pnotes.MergeResolveOptions](t, pnotes.DefaultMergeResolveOptions)
	structural.FunctionSignature[func(*worktree.Worktree) (ppatchmail.Target, error)](t, ppatchmail.ForWorktree)
	structural.FunctionSignature[func(*repository.Repository) (ppatchmail.Target, error)](t, ppatchmail.ForRepository)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (ppatchmail.Target, error)](t, ppatchmail.ForStores)
	structural.FunctionSignature[func(object.Reader) (ppatchmail.Target, error)](t, ppatchmail.ForComputational)
	structural.FunctionSignature[func(ppatchmail.Target, *ppatchmail.AMResume) (ppatchmail.Target, error)](t, (ppatchmail.Target).WithResume)
	structural.FunctionSignature[func() repo.FormatPatchConfig](t, repo.DefaultFormatPatchConfig)
	structural.FunctionSignature[func() repo.MailInfoConfig](t, repo.DefaultMailInfoConfig)
	structural.FunctionSignature[func() repo.AMConfig](t, repo.DefaultAMConfig)

	if uint8(repo.FormatNumberedUnnumbered) != uint8(ppatchmail.NumberedUnnumbered) ||
		uint8(repo.FormatNumberedAuto) != uint8(ppatchmail.NumberedAuto) ||
		uint8(repo.FormatNumberedAlways) != uint8(ppatchmail.NumberedAlways) {
		t.Fatal("FormatNumberedMode / NumberedMode ordinal mismatch between config/repo and porcelain/patchmail")
	}
	if uint8(repo.FormatThreadNone) != uint8(ppatchmail.ThreadNone) ||
		uint8(repo.FormatThreadShallow) != uint8(ppatchmail.ThreadShallow) ||
		uint8(repo.FormatThreadDeep) != uint8(ppatchmail.ThreadDeep) {
		t.Fatal("FormatThreadMode / ThreadMode ordinal mismatch between config/repo and porcelain/patchmail")
	}
	if uint8(repo.QuotedCRNowarn) != uint8(ppatchmail.QuotedCRNowarn) ||
		uint8(repo.QuotedCRWarn) != uint8(ppatchmail.QuotedCRWarn) ||
		uint8(repo.QuotedCRStrip) != uint8(ppatchmail.QuotedCRStrip) {
		t.Fatal("QuotedCRAction ordinal mismatch between config/repo and porcelain/patchmail")
	}
	for _, probe := range []string{"nowarn", "warn", "strip", "WARN", " strip ", "", "bogus"} {
		cAct, cOK := repo.ParseQuotedCRAction(probe)
		pAct, pOK := ppatchmail.ParseQuotedCRAction(probe)
		if cOK != pOK || uint8(cAct) != uint8(pAct) {
			t.Fatalf("ParseQuotedCRAction(%q) mismatch: config/repo=(%v,%v), porcelain/patchmail=(%v,%v)", probe, cAct, cOK, pAct, pOK)
		}
	}
}

func TestMaintenanceAndRepairStructuralSurface(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-maintenance-inputs",
		"REQ-integrity-repair-inputs",
	)

	const mod = "github.com/greatliontech/git-go"
	structural.NoImport(t, mod+"/porcelain/maintenance",
		"os/exec",
		mod+"/config/file",
		mod+"/config/lfs",
		mod+"/config/remote",
		mod+"/config/repo",
		mod+"/config/stores",
		mod+"/host", mod+"/host/...",
	)

	assertComparableType[pmaintenance.ErrorKind]()
	assertComparableType[pmaintenance.EventKind]()
	assertComparableType[pmaintenance.TaskName]()
	assertComparableType[pmaintenance.Phase]()
	assertComparableType[pmaintenance.Strategy]()
	assertComparableType[pmaintenance.ScheduleFrequency]()
	assertComparableType[pmaintenance.CountPrecision]()
	assertComparableType[pmaintenance.ComparisonOp]()
	assertComparableType[pmaintenance.RewriteMode]()
	assertComparableType[pmaintenance.WriteMIDXMode]()
	assertComparableType[pmaintenance.KeepPackMode]()
	assertComparableType[pmaintenance.PackRefsSelect]()
	assertComparableType[pmaintenance.MIDXAction]()
	assertComparableType[pmaintenance.PostCommandMode]()
	assertComparableType[repo.GCPackRefsChoice]()
	assertComparableType[repo.PackReuseMode]()
	assertComparableType[repo.RepackMIDXChoice]()

	structural.Implements[pmaintenance.EventSink](t, (pmaintenance.EventSinkFunc)(nil))
	structural.Implements[pmaintenance.RecentObjectsSource](t, (pmaintenance.RecentObjectsSourceFunc)(nil))
	structural.Implements[pmaintenance.PreAutoGCHook](t, (pmaintenance.PreAutoGCHookFunc)(nil))
	structural.Implements[pmaintenance.RefPeeler](t, (pmaintenance.RefPeelerFunc)(nil))
	structural.Implements[pmaintenance.NativePreAutoGCRunner](t, (*cfgstores.PreAutoGCHook)(nil))
	structural.Implements[pmaintenance.RecentObjectsSource](t, (*cfgstores.RecentObjectsHook)(nil))
	structural.Implements[pmaintenance.ConfigEditor](t, (*cfgstores.MaintenanceConfigEditor)(nil))
	structural.Implements[pmaintenance.Locker](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pmaintenance.RemovalRoundRunner](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pmaintenance.LoosePruner](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pmaintenance.MIDXHost](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pmaintenance.PackGarbageCleaner](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pmaintenance.AlternateImporter](t, (*gitdir.ObjectStore)(nil))
	structural.Implements[pmaintenance.LooseCounter](t, (*gitdir.ObjectStore)(nil))

	// Verify `target.go` is the sole production file in `porcelain/maintenance`
	// importing `gitdir` or `stores/*`.
	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	maintDir := filepath.Join(repoRoot, "porcelain", "maintenance")
	maintEntries, err := os.ReadDir(maintDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", maintDir, err)
	}
	maintFset := token.NewFileSet()
	for _, de := range maintEntries {
		name := de.Name()
		if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, pErr := parser.ParseFile(maintFset, filepath.Join(maintDir, name), nil, parser.ImportsOnly)
		if pErr != nil {
			t.Fatalf("ParseFile(porcelain/maintenance/%s): %v", name, pErr)
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if name != "target.go" && (impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/stores/")) {
				t.Errorf("porcelain/maintenance/%s imports %q; Tier-2 gitdir/stores adapters belong strictly in target.go", name, impPath)
			}
		}
	}

	structural.FunctionSignature[func(repack.RemovalRoundOptions) pack.WriteOptions](t, (repack.RemovalRoundOptions).PackWriteOptions)
	structural.FunctionSignature[func(*repository.Repository) (pmaintenance.Target, error)](t, pmaintenance.ForRepository)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pmaintenance.Target, error)](t, pmaintenance.ForStores)
	structural.FunctionSignature[func() pmaintenance.CommitGraphWriteOptions](t, pmaintenance.DefaultCommitGraphWriteOptions)
	structural.FunctionSignature[func() pmaintenance.CommitGraphExpireOptions](t, pmaintenance.DefaultCommitGraphExpireOptions)
	structural.FunctionSignature[func() pmaintenance.MIDXBitmapWriteOptions](t, pmaintenance.DefaultMIDXBitmapWriteOptions)
	structural.FunctionSignature[func() pmaintenance.PackBitmapWriteOptions](t, pmaintenance.DefaultPackBitmapWriteOptions)
	structural.FunctionSignature[func() pmaintenance.FilesMeasurePackOptions](t, pmaintenance.DefaultFilesMeasurePackOptions)
	structural.FunctionSignature[func() pmaintenance.FilesPackOptions](t, pmaintenance.DefaultFilesPackOptions)
	structural.FunctionSignature[func() pmaintenance.TaskSelectionOptions](t, pmaintenance.DefaultTaskSelectionOptions)
	structural.FunctionSignature[func() pmaintenance.RegisterOptions](t, pmaintenance.DefaultRegisterOptions)
	structural.FunctionSignature[func() pmaintenance.UnregisterOptions](t, pmaintenance.DefaultUnregisterOptions)
	structural.FunctionSignature[func(time.Time) pmaintenance.PostCommandOptions](t, pmaintenance.DefaultPostCommandOptions)
	structural.FunctionSignature[func(time.Time) pmaintenance.Thresholds](t, pmaintenance.DefaultThresholds)
	structural.FunctionSignature[func(time.Time) pmaintenance.PlanOptions](t, pmaintenance.DefaultPlanOptions)
	structural.FunctionSignature[func(time.Time) pmaintenance.RunOptions](t, pmaintenance.DefaultRunOptions)
	structural.FunctionSignature[func() pmaintenance.LostFoundOptions](t, pmaintenance.DefaultLostFoundOptions)
	structural.FunctionSignature[func() pmaintenance.RepairOptions](t, pmaintenance.DefaultRepairOptions)
	structural.FunctionSignature[func(time.Time) repo.MaintenanceConfig](t, repo.DefaultMaintenanceConfig)
	structural.FunctionSignature[func(repo.MaintenanceConfig, repo.RepackSwitchOverrides) repo.RepackSwitchChoices](t, repo.ResolveRepackSwitches)
	structural.FunctionSignature[func() cfgstores.PreAutoGCHookOptions](t, cfgstores.DefaultPreAutoGCHookOptions)
	structural.FunctionSignature[func() cfgstores.RecentObjectsHookOptions](t, cfgstores.DefaultRecentObjectsHookOptions)

	if pmaintenance.DefaultGCAuto != repo.DefaultConfigGCAuto ||
		pmaintenance.DefaultGCAutoPackLimit != repo.DefaultConfigGCAutoPackLimit ||
		pmaintenance.DefaultLooseObjectsAuto != repo.DefaultConfigLooseObjectsAuto ||
		pmaintenance.DefaultIncrementalRepackAuto != repo.DefaultConfigIncrementalRepackAuto ||
		pmaintenance.DefaultGeometricRepackAuto != repo.DefaultConfigGeometricRepackAuto ||
		pmaintenance.DefaultGeometricSplitFactor != repo.DefaultConfigGeometricSplitFactor ||
		pmaintenance.DefaultCommitGraphAuto != repo.DefaultConfigCommitGraphAuto ||
		pmaintenance.DefaultReflogExpireAuto != repo.DefaultConfigReflogExpireAuto ||
		pmaintenance.DefaultWorktreePruneAuto != repo.DefaultConfigWorktreePruneAuto ||
		pmaintenance.DefaultRerereGCAuto != repo.DefaultConfigRerereGCAuto ||
		pmaintenance.DefaultLooseBatchSize != repo.DefaultConfigLooseBatchSize ||
		pmaintenance.DefaultAggressiveWindow != repo.DefaultConfigAggressiveWindow ||
		pmaintenance.DefaultAggressiveDepth != repo.DefaultConfigAggressiveDepth {
		t.Fatal("default maintenance threshold/limit constant mismatch between porcelain/maintenance and config/repo")
	}
}

func TestPorcelainSubmoduleStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-command-inputs",
		"REQ-submodule-add-inputs",
		"REQ-submodule-summary-inputs",
		"REQ-submodule-lifecycle-inputs",
		"REQ-submodule-recursion",
	)

	structural.NoImport(
		t,
		mod+"/porcelain/submodule",
		mod+"/config/repo",
		mod+"/config/stores",
		mod+"/config/file",
		mod+"/host", mod+"/host/...",
		"os/exec",
	)

	// Verify direct imports in `porcelain/submodule` production files: zero `"os"`,
	// `"path/filepath"`, `"syscall"`, `"os/exec"`, `config`, `config/*`, or `host/*`
	// imports anywhere, and `resolver.go` is the sole file importing `gitdir`.
	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	subDir := filepath.Join(repoRoot, "porcelain", "submodule")
	dirEntries, err := os.ReadDir(subDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", subDir, err)
	}
	fset := token.NewFileSet()
	for _, de := range dirEntries {
		name := de.Name()
		if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, pErr := parser.ParseFile(fset, filepath.Join(subDir, name), nil, 0)
		if pErr != nil {
			t.Fatalf("ParseFile(%s): %v", name, pErr)
		}
		var gitdirAlias string
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			switch {
			case impPath == "os", impPath == "path/filepath", impPath == "syscall", impPath == "os/exec",
				impPath == mod+"/config", strings.HasPrefix(impPath, mod+"/config/"),
				impPath == mod+"/host", strings.HasPrefix(impPath, mod+"/host/"):
				t.Errorf("porcelain/submodule/%s directly imports forbidden package %q", name, impPath)
			case name != "resolver.go" && impPath == mod+"/gitdir":
				gitdirAlias = "gitdir"
				if imp.Name != nil {
					gitdirAlias = imp.Name.Name
				}
				if gitdirAlias == "." || gitdirAlias == "_" {
					t.Errorf("porcelain/submodule/%s uses disallowed import alias %q for %q", name, gitdirAlias, impPath)
				}
			}
		}
		if gitdirAlias != "" {
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkgID, ok := sel.X.(*ast.Ident)
				if !ok || pkgID.Name != gitdirAlias {
					return true
				}
				switch sel.Sel.Name {
				case "RefBackend", "RefBackendUnset", "RefBackendFiles", "RefBackendReftable":
				default:
					t.Errorf("porcelain/submodule/%s references gitdir.%s; only gitdir.RefBackend* enum symbols are allowed outside resolver.go", name, sel.Sel.Name)
				}
				return true
			})
		}
	}

	assertComparableType[psubmodule.CommitRelation]()
	assertComparableType[psubmodule.DeclarationSource]()
	assertComparableType[psubmodule.EventKind]()
	assertComparableType[psubmodule.StepStatus]()
	assertComparableType[psubmodule.SummaryStatus]()
	assertComparableType[psubmodule.SummaryDirection]()

	structural.Implements[psubmodule.ConfigReader](t, (*cfgstores.SubmoduleConfigStore)(nil))
	structural.Implements[psubmodule.ConfigStore](t, (*cfgstores.SubmoduleConfigStore)(nil))
	structural.Implements[psubmodule.ChildRemoteConfigStore](t, (*cfgstores.SubmoduleConfigStore)(nil))
	structural.Implements[psubmodule.ChildConfigOpener](t, (psubmodule.ChildConfigOpenerFunc)(nil))
	structural.Implements[psubmodule.CommandRunner](t, (*repo.SubmoduleCommandRunner)(nil))
	structural.Implements[psubmodule.CommandRunner](t, (psubmodule.CommandRunnerFunc)(nil))
	structural.Implements[psubmodule.Resolver](t, (*psubmodule.DirectoryResolver)(nil))
	structural.Implements[psubmodule.DefaultGitDirSelector](t, (*psubmodule.DirectoryResolver)(nil))
	structural.Implements[psubmodule.LegacyModuleScanner](t, (*psubmodule.DirectoryResolver)(nil))
	structural.Implements[psubmodule.Resolver](t, (psubmodule.ResolverFunc)(nil))
	structural.Implements[psubmodule.Cloner](t, (psubmodule.ClonerFunc)(nil))
	structural.Implements[psubmodule.EventSink](t, (psubmodule.EventSinkFunc)(nil))

	structural.FunctionSignature[func(*repository.Repository) (psubmodule.Target, error)](t, psubmodule.ForRepository)
	structural.FunctionSignature[func(*worktree.Worktree) (psubmodule.Target, error)](t, psubmodule.ForWorktree)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (psubmodule.Target, error)](t, psubmodule.ForStores)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Tree) (psubmodule.Target, error)](t, psubmodule.ForTree)
	structural.FunctionSignature[func(object.Reader, reference.Reader, index.Reader) (psubmodule.Target, error)](t, psubmodule.ForIndex)
	structural.FunctionSignature[func() psubmodule.ListOptions](t, psubmodule.DefaultListOptions)
	structural.FunctionSignature[func() psubmodule.StatusOptions](t, psubmodule.DefaultStatusOptions)
	structural.FunctionSignature[func() psubmodule.SummaryOptions](t, psubmodule.DefaultSummaryOptions)
	structural.FunctionSignature[func() psubmodule.InitOptions](t, psubmodule.DefaultInitOptions)
	structural.FunctionSignature[func() psubmodule.AddOptions](t, psubmodule.DefaultAddOptions)
	structural.FunctionSignature[func() psubmodule.DeinitOptions](t, psubmodule.DefaultDeinitOptions)
	structural.FunctionSignature[func() psubmodule.SetURLOptions](t, psubmodule.DefaultSetURLOptions)
	structural.FunctionSignature[func() psubmodule.SetBranchOptions](t, psubmodule.DefaultSetBranchOptions)
	structural.FunctionSignature[func() psubmodule.UpdateOptions](t, psubmodule.DefaultUpdateOptions)
	structural.FunctionSignature[func() psubmodule.SyncOptions](t, psubmodule.DefaultSyncOptions)
	structural.FunctionSignature[func() psubmodule.AbsorbOptions](t, psubmodule.DefaultAbsorbOptions)
	structural.FunctionSignature[func() psubmodule.RemoveOptions](t, psubmodule.DefaultRemoveOptions)
	structural.FunctionSignature[func() psubmodule.MoveOptions](t, psubmodule.DefaultMoveOptions)
	structural.FunctionSignature[func() psubmodule.MigrateOptions](t, psubmodule.DefaultMigrateOptions)
	structural.FunctionSignature[func() cfgstores.SubmoduleConfigStoreOptions](t, cfgstores.DefaultSubmoduleConfigStoreOptions)
	structural.FunctionSignature[func() repo.SubmoduleCommandRunnerOptions](t, repo.DefaultSubmoduleCommandRunnerOptions)
}

func TestPorcelainRemotesyncCloneAndRootStructuralProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-architecture-responsibilities",
		"REQ-architecture-dependency-direction",
		"REQ-architecture-root-facade",
		"REQ-architecture-no-implicit-bundle",
		"REQ-repository-populate-inputs",
		"REQ-porcelain-config",
		"REQ-porcelain-clone-populate",
		"REQ-porcelain-clone-compose",
		"REQ-porcelain-clone-compatible-mechanism",
		"REQ-porcelain-copy-endpoints",
	)

	// 1. Verify `porcelain/remotesync` and `porcelain/clone` stay free of
	// non-INI `config/*` translators, `host/*`, `"os"`, `"path/filepath"`,
	// `"syscall"`, and `"os/exec"`, and confine `gitdir` imports strictly to
	// `resolver.go`.
	structural.NoImport(
		t,
		mod+"/porcelain/remotesync",
		mod+"/config/remote",
		mod+"/config/repo",
		mod+"/config/stores",
		mod+"/config/file",
		mod+"/regex/stdlib",
		mod+"/host", mod+"/host/...",
		"os/exec",
	)
	structural.NoImport(
		t,
		mod+"/porcelain/clone",
		mod+"/config/remote",
		mod+"/config/repo",
		mod+"/config/stores",
		mod+"/config/file",
		mod+"/host", mod+"/host/...",
		"os/exec",
	)

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	fset := token.NewFileSet()
	for _, relPkg := range []string{"porcelain/remotesync", "porcelain/clone"} {
		pkgDir := filepath.Join(repoRoot, filepath.FromSlash(relPkg))
		entries, rErr := os.ReadDir(pkgDir)
		if rErr != nil {
			t.Fatalf("ReadDir(%s): %v", pkgDir, rErr)
		}
		for _, de := range entries {
			name := de.Name()
			if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, pErr := parser.ParseFile(fset, filepath.Join(pkgDir, name), nil, parser.ImportsOnly)
			if pErr != nil {
				t.Fatalf("ParseFile(%s/%s): %v", relPkg, name, pErr)
			}
			for _, imp := range f.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				switch {
				case impPath == "os", impPath == "path/filepath", impPath == "syscall", impPath == "os/exec",
					strings.HasPrefix(impPath, mod+"/config/") && impPath != mod+"/config/settings",
					impPath == mod+"/host", strings.HasPrefix(impPath, mod+"/host/"):
					t.Errorf("%s/%s directly imports forbidden package %q", relPkg, name, impPath)
				case name != "resolver.go" && impPath == mod+"/lib/fsio":
					t.Errorf("%s/%s imports %q; fsio adapter code belongs strictly in resolver.go", relPkg, name, impPath)
				case relPkg == "porcelain/remotesync" && name != "resolver.go" && impPath == mod+"/gitdir":
					t.Errorf("%s/%s imports %q; gitdir adapter code belongs strictly in resolver.go", relPkg, name, impPath)
				case relPkg == "porcelain/clone" && (name == "populate.go" || name == "errors.go") &&
					(impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/stores/")):
					t.Errorf("%s/%s imports %q; store-agnostic Populate must stay free of gitdir and stores/*", relPkg, name, impPath)
				}
			}
		}
	}

	// 2. Verify Tier-4 module root (`package git`) exposes ONLY the closed 6
	// repository-acquisition and replication verbs (`Open`, `Discover`, `Init`,
	// `Clone`, `CloneInto`, `Copy`) + `Default*Options` + dedicated structs, with
	// ZERO `type X = ...` aliases and ZERO direct `host/*`, `"os"`,
	// `"path/filepath"`, `"syscall"`, or `"os/exec"` imports
	// (`REQ-architecture-root-facade`, `REQ-architecture-no-implicit-bundle`).
	allowedRootFuncs := map[string]bool{
		"Open":                    true,
		"DefaultOpenOptions":      true,
		"Discover":                true,
		"DefaultDiscoverOptions":  true,
		"Init":                    true,
		"DefaultInitOptions":      true,
		"Clone":                   true,
		"DefaultCloneOptions":     true,
		"CloneInto":               true,
		"DefaultCloneIntoOptions": true,
		"Copy":                    true,
		"DefaultCopyOptions":      true,
	}
	allowedRootTypes := map[string]bool{
		"OpenOptions":      true,
		"DiscoverOptions":  true,
		"InitOptions":      true,
		"CloneOptions":     true,
		"CloneResult":      true,
		"CloneIntoOptions": true,
		"CloneIntoResult":  true,
		"CopyOptions":      true,
		"CopyResult":       true,
	}
	seenRootFuncs := make(map[string]bool)
	rootEntries, err := os.ReadDir(repoRoot)
	if err != nil {
		t.Fatalf("ReadDir(repoRoot): %v", err)
	}
	for _, de := range rootEntries {
		name := de.Name()
		if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, pErr := parser.ParseFile(fset, filepath.Join(repoRoot, name), nil, 0)
		if pErr != nil {
			t.Fatalf("ParseFile(root/%s): %v", name, pErr)
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == "os" || impPath == "path/filepath" || impPath == "syscall" || impPath == "os/exec" ||
				impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/") {
				t.Errorf("root %s directly imports forbidden package %q", name, impPath)
			}
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.IsExported() {
					seenRootFuncs[d.Name.Name] = true
					if !allowedRootFuncs[d.Name.Name] {
						t.Errorf("root %s exports unexpected function %s (violates REQ-architecture-root-facade)", name, d.Name.Name)
					}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							if s.Assign.IsValid() {
								t.Errorf("root %s exports type alias %s (REQ-architecture-root-facade forbids type-alias re-exports)", name, s.Name.Name)
							}
							if !allowedRootTypes[s.Name.Name] {
								t.Errorf("root %s exports unexpected type %s (violates REQ-architecture-root-facade)", name, s.Name.Name)
							}
						}
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if id.IsExported() {
								t.Errorf("root %s exports unexpected const/var %s (violates REQ-architecture-root-facade)", name, id.Name)
							}
						}
					}
				}
			}
		}
	}
	for wantFn := range allowedRootFuncs {
		if !seenRootFuncs[wantFn] {
			t.Errorf("root package git is missing required exported function %s", wantFn)
		}
	}

	// 3. Implicit interface satisfaction & key signatures.
	structural.Implements[premotesync.ConfigStore](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[pclone.ConfigStore](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[pclone.DirectoryConfigOpener](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[premotesync.FetchHeadSink](t, (premotesync.FetchHeadSinkFunc)(nil))
	structural.Implements[premotesync.PrePushHook](t, (premotesync.PrePushHookFunc)(nil))
	structural.Implements[premotesync.SubmoduleFetcher](t, (premotesync.SubmoduleFetcherFunc)(nil))
	structural.Implements[premotesync.SubmodulePullUpdater](t, (premotesync.SubmodulePullUpdaterFunc)(nil))
	structural.Implements[premotesync.SubmodulePusher](t, (premotesync.SubmodulePusherFunc)(nil))
	structural.Implements[premotesync.EventSink](t, (premotesync.EventSinkFunc)(nil))
	structural.Implements[pclone.EventSink](t, (pclone.EventSinkFunc)(nil))
	structural.Implements[error](t, (*pclone.CompatibleCheckoutError)(nil))

	assertComparableType[remote.TagOverrideMode]()
	assertComparableType[premotesync.ErrorKind]()
	assertComparableType[premotesync.EventKind]()
	assertComparableType[premotesync.PolicyMode]()
	assertComparableType[premotesync.PushDefaultPolicy]()
	assertComparableType[premotesync.SubmodulePushPolicy]()
	assertComparableType[premotesync.PullRebasePolicy]()
	assertComparableType[premotesync.PullFastForwardPolicy]()
	assertComparableType[cfgsettings.PullRebaseMode]()
	assertComparableType[premotesync.PullIntegrationKind]()
	assertComparableType[premotesync.SubmoduleFetchMode]()
	assertComparableType[cfgsettings.SubmodulePushMode]()
	assertComparableType[pclone.ErrorKind]()
	assertComparableType[pclone.Profile]()
	assertComparableType[pclone.LocalCloneMode]()
	assertComparableType[pclone.BranchScope]()
	assertComparableType[pclone.ShallowSourcePolicy]()
	assertComparableType[pclone.SubmoduleFilterPolicy]()
	assertComparableType[pclone.StepStatus]()
	assertComparableType[pclone.EventKind]()

	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (premotesync.Target, error)](t, premotesync.ForStores)
	structural.FunctionSignature[func(premotesync.ConfigReader, object.Format) (premotesync.Target, error)](t, premotesync.ForConfig)
	structural.FunctionSignature[func(context.Context, pclone.Source, pclone.PopulateTarget, pclone.PopulateOptions) (pclone.PopulateResult, error)](t, pclone.Populate)
	structural.FunctionSignature[func(context.Context, pclone.Options) (pclone.Result, error)](t, pclone.Clone)
	structural.FunctionSignature[func(context.Context, string, rootgit.OpenOptions) (*repository.Repository, error)](t, rootgit.Open)
	structural.FunctionSignature[func(context.Context, string, rootgit.DiscoverOptions) (gitdir.Layout, error)](t, rootgit.Discover)
	structural.FunctionSignature[func(context.Context, string, rootgit.InitOptions) (*repository.Repository, error)](t, rootgit.Init)
	structural.FunctionSignature[func(context.Context, string, string, rootgit.CloneOptions) (rootgit.CloneResult, error)](t, rootgit.Clone)
	structural.FunctionSignature[func(context.Context, pclone.Source, pclone.PopulateTarget, rootgit.CloneIntoOptions) (rootgit.CloneIntoResult, error)](t, rootgit.CloneInto)
	structural.FunctionSignature[func(context.Context, remote.CopySource, remote.CopyDestination, rootgit.CopyOptions) (rootgit.CopyResult, error)](t, rootgit.Copy)
}

func TestPorcelainLogAndDiffStructuralContracts(t *testing.T) {
	t.Parallel()

	assertComparableType[plog.ErrorKind]()
	assertComparableType[plog.EventKind]()
	assertComparableType[plog.DiffMergesMode]()
	assertComparableType[plog.HiddenRefSection]()
	assertComparableType[plog.SelectorKind]()
	assertComparableType[plog.DecorationMode]()
	assertComparableType[plog.DecorationKind]()
	assertComparableType[pdiff.ErrorKind]()
	assertComparableType[pdiff.EventKind]()
	assertComparableType[pdiff.Mode]()

	structural.Implements[plog.EventSink](t, (plog.EventSinkFunc)(nil))
	structural.Implements[plog.AlternateRefSource](t, (plog.AlternateRefSourceFunc)(nil))
	structural.Implements[plog.WorktreeRefSource](t, (plog.WorktreeRefSourceFunc)(nil))
	structural.Implements[pdiff.EventSink](t, (pdiff.EventSinkFunc)(nil))
	structural.Implements[pdiff.SubmoduleInspector](t, (pdiff.SubmoduleInspectorFunc)(nil))
	structural.Implements[object.StoredSizeReader](t, (*gitdir.ObjectStore)(nil))

	structural.FunctionSignature[func() plog.RevisionQueryOptions](t, plog.DefaultRevisionQueryOptions)
	structural.FunctionSignature[func(context.Context, plog.Target, plog.Options) (plog.Result, error)](t, plog.Log)
	structural.FunctionSignature[func(context.Context, plog.Target, plog.ShowOptions) (plog.ShowResult, error)](t, plog.Show)
	structural.FunctionSignature[func(context.Context, plog.Target, plog.LastModifiedOptions) (plog.LastModifiedResult, error)](t, plog.LastModified)
	structural.FunctionSignature[func(context.Context, plog.Target, plog.RevisionQueryOptions) (plog.CountResult, error)](t, plog.RevListCount)
	structural.FunctionSignature[func(context.Context, plog.Target, plog.DiskUsageOptions) (plog.DiskUsageResult, error)](t, plog.DiskUsage)
	structural.FunctionSignature[func(diff.InboundConverter) worktree.Filter](t, pdiff.NewInboundFilter)
	structural.FunctionSignature[func(context.Context, pdiff.Target, pdiff.Options) (pdiff.Result, error)](t, pdiff.Diff)
	structural.FunctionSignature[func(context.Context, pdiff.NoIndexSide, pdiff.NoIndexSide, pdiff.NoIndexOptions) (pdiff.Result, error)](t, pdiff.NoIndex)
}

func TestPorcelainRefsWorktreeAndStashStructuralContracts(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-programmatic",
		"REQ-porcelain-inputs",
		"REQ-porcelain-config",
		"REQ-porcelain-patch-selection",
		"REQ-stash-inputs",
		"REQ-stash-composition",
	)

	structural.Implements[filetree.Renamer](t, (*filetree.OSTree)(nil))
	structural.Implements[filetree.Renamer](t, (*filetree.MemTree)(nil))
	structural.Implements[worktree.WorkspaceRenamer](t, (*wtfs.Workspace)(nil))
	structural.Implements[worktree.WorkspaceRenamer](t, (*worktree.TreeWorkspace)(nil))

	structural.Implements[prefs.ConfigReader](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[prefs.ConfigStore](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[pworktree.ConfigReader](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[pworktree.ConfigStore](t, (*cfgremote.RepositoryConfigStore)(nil))
	structural.Implements[prefs.WorktreeSource](t, (prefs.WorktreeSourceFunc)(nil))
	structural.Implements[prefs.EventSink](t, (prefs.EventSinkFunc)(nil))
	structural.Implements[pworktree.CandidateSelector](t, (pworktree.CandidateSelectorFunc)(nil))
	structural.Implements[pworktree.EventSink](t, (pworktree.EventSinkFunc)(nil))
	structural.Implements[pstash.EventSink](t, (pstash.EventSinkFunc)(nil))

	assertComparableType[prefs.ErrorKind]()
	assertComparableType[prefs.TrackMode]()
	assertComparableType[cfgsettings.AutoMergePolicy]()
	assertComparableType[cfgsettings.AutoRebasePolicy]()
	assertComparableType[prefs.ListNamespace]()
	assertComparableType[pworktree.ErrorKind]()
	assertComparableType[pworktree.SwitchMode]()
	assertComparableType[pworktree.OrphanTreeMode]()
	assertComparableType[pworktree.LocalChangePolicy]()
	assertComparableType[pworktree.SwitchTarget]()
	assertComparableType[pworktree.SwitchStartPoint]()
	assertComparableType[pworktree.GuessMode]()
	assertComparableType[pworktree.SubmoduleRecurseMode]()
	assertComparableType[pworktree.SwitchOutcome]()
	assertComparableType[pworktree.ConflictStageChoice]()
	assertComparableType[pstash.ErrorKind]()
	assertComparableType[pstash.ApplyOutcome]()
	assertComparableType[pstash.SelectorKind]()
	assertComparableType[pstash.Selector]()
	assertComparableType[pstash.KeepIndexMode]()

	structural.FunctionSignature[func() pstash.Selector](t, pstash.DefaultSelector)
	structural.FunctionSignature[func(int) pstash.Selector](t, pstash.AtOrdinal)
	structural.FunctionSignature[func(string) pstash.Selector](t, pstash.AtRevision)
	structural.FunctionSignature[func(object.ID) pstash.Selector](t, pstash.AtID)

	structural.FunctionSignature[func(any) (worktree.WorkspaceRenamer, bool)](t, worktree.UnwrapWorkspaceAs[worktree.WorkspaceRenamer])
	structural.FunctionSignature[func(*worktree.Worktree) (prefs.Target, error)](t, prefs.ForWorktree)
	structural.FunctionSignature[func(*repository.Repository) (prefs.Target, error)](t, prefs.ForRepository)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (prefs.Target, error)](t, prefs.ForStores)
	structural.FunctionSignature[func(*worktree.Worktree) (pworktree.Target, error)](t, pworktree.ForWorktree)
	structural.FunctionSignature[func(*repository.Repository) (pworktree.Target, error)](t, pworktree.ForRepository)
	structural.FunctionSignature[func(worktree.Workspace, index.Reader) (pworktree.Target, error)](t, pworktree.ForWorkspace)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pworktree.Target, error)](t, pworktree.ForStores)

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	fset := token.NewFileSet()
	for _, relPkg := range []string{"porcelain/refs", "porcelain/worktree", "porcelain/stash"} {
		pkgDir := filepath.Join(repoRoot, filepath.FromSlash(relPkg))
		entries, rErr := os.ReadDir(pkgDir)
		if rErr != nil {
			t.Fatalf("ReadDir(%s): %v", pkgDir, rErr)
		}
		for _, de := range entries {
			name := de.Name()
			if de.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, pErr := parser.ParseFile(fset, filepath.Join(pkgDir, name), nil, parser.ImportsOnly)
			if pErr != nil {
				t.Fatalf("ParseFile(%s/%s): %v", relPkg, name, pErr)
			}
			for _, imp := range f.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				forbiddenCfg := impPath == mod+"/config" ||
					(strings.HasPrefix(impPath, mod+"/config/") && (relPkg == "porcelain/stash" || impPath != mod+"/config/settings"))
				if impPath == "os" || impPath == "path/filepath" || impPath == "syscall" || impPath == "os/exec" ||
					forbiddenCfg ||
					impPath == mod+"/gitdir" || strings.HasPrefix(impPath, mod+"/stores/") ||
					impPath == mod+"/host" || strings.HasPrefix(impPath, mod+"/host/") {
					t.Errorf("%s/%s directly imports forbidden package %q", relPkg, name, impPath)
				}
			}
		}
	}
	structural.FunctionSignature[func(*worktree.Worktree) (pstash.Target, error)](t, pstash.ForWorktree)
	structural.FunctionSignature[func(*repository.Repository) (pstash.Target, error)](t, pstash.ForRepository)
	structural.FunctionSignature[func(object.Reader, reference.Reader, object.Format) (pstash.Target, error)](t, pstash.ForStores)

	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.CreateBranchOptions) (prefs.CreateBranchResult, error)](t, prefs.CreateBranch)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.DeleteBranchOptions) (prefs.DeleteBranchResult, error)](t, prefs.DeleteBranch)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.DeleteMergedBranchesOptions) (prefs.DeleteMergedBranchesResult, error)](t, prefs.DeleteMergedBranches)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.TransferBranchOptions) (prefs.TransferBranchResult, error)](t, prefs.RenameBranch)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.TransferBranchOptions) (prefs.TransferBranchResult, error)](t, prefs.CopyBranch)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.CreateTagOptions) (prefs.CreateTagResult, error)](t, prefs.CreateTag)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.DeleteTagOptions) (prefs.DeleteTagResult, error)](t, prefs.DeleteTag)
	structural.FunctionSignature[func(context.Context, prefs.Target, prefs.ListReferencesOptions) (prefs.ListReferencesResult, error)](t, prefs.ListReferences)

	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.SwitchOptions) (pworktree.SwitchResult, error)](t, pworktree.Switch)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.RestoreOptions) (pworktree.RestoreResult, error)](t, pworktree.Restore)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.ResetOptions) (pworktree.ResetResult, error)](t, pworktree.Reset)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.ResetPathsOptions) (pworktree.ResetPathsResult, error)](t, pworktree.ResetPaths)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.CleanOptions) (pworktree.CleanResult, error)](t, pworktree.Clean)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.RemovePathsOptions) (pworktree.RemovePathsResult, error)](t, pworktree.RemovePaths)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.MovePathsOptions) (pworktree.MovePathsResult, error)](t, pworktree.MovePaths)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.AddPatchOptions) (pworktree.AddPatchResult, error)](t, pworktree.AddPatch)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.ResetPatchOptions) (pworktree.ResetPatchResult, error)](t, pworktree.ResetPatch)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.RestorePatchOptions) (pworktree.RestorePatchResult, error)](t, pworktree.RestorePatch)
	structural.FunctionSignature[func(context.Context, pworktree.Target, pworktree.CommitPatchOptions) (pworktree.CommitPatchResult, error)](t, pworktree.CommitPatch)

	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.CreateOptions) (pstash.CreateResult, error)](t, pstash.Create)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.StoreOptions) (pstash.StoreResult, error)](t, pstash.Store)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.PushOptions) (pstash.PushResult, error)](t, pstash.Push)
	structural.FunctionSignature[func(context.Context, pstash.Target) ([]pstash.StackEntry, error)](t, pstash.List)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.ShowOptions) (pstash.ShowResult, error)](t, pstash.Show)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.ApplyOptions) (pstash.ApplyResult, error)](t, pstash.Apply)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.ApplyOptions) (pstash.ApplyResult, error)](t, pstash.Pop)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.DropOptions) (pstash.DropResult, error)](t, pstash.Drop)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.ClearOptions) (pstash.ClearResult, error)](t, pstash.Clear)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.BranchOptions) (pstash.BranchResult, error)](t, pstash.Branch)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.ExportOptions) (pstash.ExportResult, error)](t, pstash.Export)
	structural.FunctionSignature[func(context.Context, pstash.Target, pstash.ImportOptions) (pstash.ImportResult, error)](t, pstash.Import)
}

func TestPlainOptionPrimitivesNoMutableGlobalsAndCapabilityUnwrapSync(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-architecture-responsibilities",
		"REQ-architecture-plain-options",
		"REQ-architecture-substitution",
	)

	assertComparableType[opt.Toggle]()
	assertComparableType[opt.Val[int]]()
	assertComparableType[opt.Val[string]]()
	assertComparableType[dirc.ExtensionSignature]()

	structural.FunctionSignature[func(bool) opt.Toggle](t, opt.ToggleOf)
	structural.FunctionSignature[func(int) opt.Val[int]](t, opt.Of[int])
	structural.FunctionSignature[func() opt.Val[int]](t, opt.Unset[int])
	structural.FunctionSignature[func(int, bool) opt.Val[int]](t, opt.FromCond[int])

	// Zero mutable exported package-level var declarations across all public packages.
	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	fset := token.NewFileSet()
	if wErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) ||
				name == "vendor" || name == "testdata" || name == "internal" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		af, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			t.Errorf("ParseFile(%s): %v", path, pErr)
			return nil
		}
		rel, _ := filepath.Rel(repoRoot, path)
		for _, decl := range af.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					if name.IsExported() {
						t.Errorf("%s:%d declares mutable exported package-level var %s (export immutable consts instead)", filepath.ToSlash(rel), fset.Position(name.Pos()).Line, name.Name)
					}
				}
			}
		}
		return nil
	}); wErr != nil {
		t.Fatalf("WalkDir: %v", wErr)
	}

	// Verify (*replace.Reader).CapabilityRestrictions, object.NewVerifyingReader,
	// (*translate.TranslatingReader).CapabilityRestrictions, and object/reference
	// CapabilityRestriction enforcement stay synchronized with every individual
	// non-read-only method of all mutating, maintenance, raw-pack, and accelerator
	// store interfaces.
	origID, _ := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	replID, _ := object.ParseID(object.SHA1, strings.Repeat("2", 40))
	memObjs, _ := objmem.New(object.SHA1, objmem.DefaultOptions())
	fullBase := &archFullCapSyncStore{Store: memObjs}
	activeMap, mErr := replace.NewMap(object.SHA1, replace.Entry{OriginalID: origID, TargetID: replID})
	if mErr != nil {
		t.Fatalf("NewMap: %v", mErr)
	}
	activeRepl, rErr := replace.NewReader(fullBase, activeMap)
	if rErr != nil {
		t.Fatalf("NewReader(active): %v", rErr)
	}
	inactiveRepl, rErr := replace.NewReader(fullBase, nil)
	if rErr != nil {
		t.Fatalf("NewReader(inactive): %v", rErr)
	}
	verifyingBase := object.NewVerifyingReader(fullBase)
	activeRestrictOnly := archRestrictOnlyReader{
		ReaderDecorator: object.ReaderDecorator{Base: fullBase},
		mask:            activeRepl.CapabilityRestrictions(),
	}
	unvalWritesOnly := archRestrictOnlyReader{
		ReaderDecorator: object.ReaderDecorator{Base: fullBase},
		mask:            object.RestrictConcrete | object.RestrictUnvalidatedWrites,
	}
	deletesOnly := archRestrictOnlyReader{
		ReaderDecorator: object.ReaderDecorator{Base: fullBase},
		mask:            object.RestrictConcrete | object.RestrictDeletes,
	}
	maintOnly := archRestrictOnlyReader{
		ReaderDecorator: object.ReaderDecorator{Base: fullBase},
		mask:            object.RestrictConcrete | object.RestrictMaintenance,
	}
	rawPackOnly := archRestrictOnlyReader{
		ReaderDecorator: object.ReaderDecorator{Base: fullBase},
		mask:            object.RestrictConcrete | object.RestrictRawPackAccess,
	}

	readOnlyBases := []reflect.Type{
		reflect.TypeFor[object.Formatter](),
		reflect.TypeFor[promisor.Source](),
		reflect.TypeFor[shallow.Source](),
	}
	nonReadOnlyMethodCount := func(iface reflect.Type) int {
		n := 0
		for i := range iface.NumMethod() {
			mName := iface.Method(i).Name
			isRO := false
			for _, ro := range readOnlyBases {
				if _, ok := ro.MethodByName(mName); ok {
					isRO = true
					break
				}
			}
			if !isRO {
				n++
			}
		}
		return n
	}

	type probeEntry struct {
		typ    reflect.Type
		unwrap func(any) bool
	}
	makeProbe := func(typ reflect.Type, unwrap func(any) bool) probeEntry {
		return probeEntry{typ: typ, unwrap: unwrap}
	}
	type ifaceProbeSpec struct {
		full          reflect.Type
		probes        []probeEntry
		mask          object.CapabilityRestriction
		interceptedBy bool
	}
	mutatingSpecs := []ifaceProbeSpec{
		{
			full: reflect.TypeFor[object.Persister](),
			mask: object.RestrictUnvalidatedWrites,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						Persist(context.Context, ...object.Object) error
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							Persist(context.Context, ...object.Object) error
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[object.Deleter](),
			mask: object.RestrictDeletes,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						Delete(context.Context, ...object.ID) error
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							Delete(context.Context, ...object.ID) error
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[promisor.Persister](),
			mask: object.RestrictUnvalidatedWrites,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						PersistPromisor(context.Context, ...object.Object) error
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							PersistPromisor(context.Context, ...object.Object) error
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[shallow.Store](),
			mask: object.RestrictUnvalidatedWrites,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						ChangeShallow(context.Context, shallow.ChangeOptions) (shallow.ChangeResult, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							ChangeShallow(context.Context, shallow.ChangeOptions) (shallow.ChangeResult, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[pack.IndexedPackPublisher](),
			mask: object.RestrictUnvalidatedWrites,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						PublishPack(context.Context, []byte, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							PublishPack(context.Context, []byte, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[pack.PackStreamPublisher](),
			mask: object.RestrictUnvalidatedWrites,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						PublishPackStream(context.Context, io.Reader, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							PublishPackStream(context.Context, io.Reader, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[repack.PromisorEvictor](),
			mask: object.RestrictDeletes,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						EvictPromisor(context.Context, repack.EvictPromisorOptions) (repack.RemovalRoundResult, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							EvictPromisor(context.Context, repack.EvictPromisorOptions) (repack.RemovalRoundResult, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[objcommitgraph.CommitGraphWriter](),
			mask: object.RestrictMaintenance,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						WriteCommitGraph(context.Context, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							WriteCommitGraph(context.Context, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[repack.ModTimeBumper](),
			mask: object.RestrictMaintenance,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						BumpPackModTime(context.Context, string, time.Time) error
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							BumpPackModTime(context.Context, string, time.Time) error
						}](r)
						return ok
					},
				),
			},
		},
	}
	for _, spec := range mutatingSpecs {
		if got := nonReadOnlyMethodCount(spec.full); got != len(spec.probes) {
			t.Errorf("%v has %d non-read-only methods, but %d single-method sync probes are registered", spec.full, got, len(spec.probes))
		}
		for _, probe := range spec.probes {
			if !spec.full.Implements(probe.typ) {
				t.Errorf("%v does not implement single-method sync probe %v", spec.full, probe.typ)
			}
			if !probe.unwrap(fullBase) {
				t.Errorf("fullBase does not satisfy single-method probe %v", probe.typ)
			}
			if probe.unwrap(inactiveRepl) {
				t.Errorf("object.UnwrapAs[%v](inactive replace.Reader) = true, want false", probe.typ)
			}
			if probe.unwrap(activeRepl) {
				t.Errorf("object.UnwrapAs[%v](active replace.Reader) = true, want false", probe.typ)
			}
			switch spec.mask {
			case object.RestrictUnvalidatedWrites:
				if probe.unwrap(unvalWritesOnly) {
					t.Errorf("object.UnwrapAs[%v](RestrictUnvalidatedWrites) = true, want false", probe.typ)
				}
			case object.RestrictDeletes:
				if probe.unwrap(deletesOnly) {
					t.Errorf("object.UnwrapAs[%v](RestrictDeletes) = true, want false", probe.typ)
				}
			case object.RestrictMaintenance:
				if probe.unwrap(maintOnly) {
					t.Errorf("object.UnwrapAs[%v](RestrictMaintenance) = true, want false", probe.typ)
				}
				// Derived-index/mtime maintenance mutators stay reachable past RestrictUnvalidatedWrites
				// (so validated repo.RawObjects() supports commit-graph and maintenance operations).
				if !probe.unwrap(unvalWritesOnly) {
					t.Errorf("object.UnwrapAs[%v](RestrictUnvalidatedWrites) = false, want true", probe.typ)
				}
			}
		}
	}

	// Verify multi-method brick mutator probes across RestrictUnvalidatedWrites, RestrictDeletes, and RestrictMaintenance.
	for _, brickProbe := range []struct {
		name   string
		target any
		unwrap func(any) bool
	}{
		{
			name:   "LooseHost.WriteLooseObject",
			target: unvalWritesOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					WriteLooseObject(context.Context, object.ID, object.Kind, []byte, time.Time) error
				}](r)
				return ok
			},
		},
		{
			name:   "LooseHost.DeleteLoose",
			target: deletesOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					DeleteLoose(context.Context, object.ID) (string, error)
				}](r)
				return ok
			},
		},
		{
			name:   "LooseHost.UpdateLooseAge",
			target: maintOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					UpdateLooseAge(context.Context, object.ID, time.Time) error
				}](r)
				return ok
			},
		},
		{
			name:   "PackBrick.WriteAndPublishPack",
			target: unvalWritesOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					WriteAndPublishPack(context.Context, object.Reader, []object.ID, pack.WriteOptions, repack.PackPublishSpec) (repack.HostPack, error)
				}](r)
				return ok
			},
		},
		{
			name:   "PackBrick.WriteSplitPacks",
			target: unvalWritesOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					WriteSplitPacks(context.Context, object.Reader, []object.ID, pack.WriteOptions, repack.PackPublishSpec) ([]repack.HostPack, error)
				}](r)
				return ok
			},
		},
		{
			name:   "PackBrick.RetirePack",
			target: deletesOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					RetirePack(context.Context, string) (string, error)
				}](r)
				return ok
			},
		},
		{
			name:   "MIDXHost.WriteLocked",
			target: maintOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					WriteLocked(context.Context, repack.MIDXWriteSpec) (repack.MIDXWriteOutcome, error)
				}](r)
				return ok
			},
		},
		{
			name:   "MIDXHost.RetireActive",
			target: deletesOnly,
			unwrap: func(r any) bool {
				_, ok := object.UnwrapAs[interface {
					RetireActive(context.Context, time.Duration) ([]string, error)
				}](r)
				return ok
			},
		},
	} {
		if !brickProbe.unwrap(fullBase) {
			t.Errorf("fullBase does not satisfy %s", brickProbe.name)
		}
		if brickProbe.unwrap(brickProbe.target) {
			t.Errorf("%s bypassed its object.CapabilityRestriction guard", brickProbe.name)
		}
		if brickProbe.unwrap(inactiveRepl) {
			t.Errorf("%s bypassed read-only replace.Reader", brickProbe.name)
		}
	}

	accelSpecs := []ifaceProbeSpec{
		{
			full: reflect.TypeFor[revision.GraphAccelerator](),
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						CommitterTime(context.Context, object.ID) (int64, bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							CommitterTime(context.Context, object.ID) (int64, bool, error)
						}](r)
						return ok
					},
				),
				makeProbe(
					reflect.TypeFor[interface {
						CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error)
						}](r)
						return ok
					},
				),
				makeProbe(
					reflect.TypeFor[interface {
						MayContainChangedPath(context.Context, object.ID, string) (bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							MayContainChangedPath(context.Context, object.ID, string) (bool, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[revision.ObjectReachabilityAccelerator](),
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						AccelerateObjectWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							AccelerateObjectWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[revision.PreWalkObjectAccelerator](),
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						AccelerateObjectWalkPreWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							AccelerateObjectWalkPreWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[bitmap.ReachabilityProvider](),
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						ComputeReachability(context.Context, bitmap.ReachabilityRequest) (bitmap.ReachabilityResult, bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							ComputeReachability(context.Context, bitmap.ReachabilityRequest) (bitmap.ReachabilityResult, bool, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[pack.StoredEntrySource](),
			mask: object.RestrictRawPackAccess,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						ReadStoredEntry(context.Context, object.ID) (pack.StoredEntry, bool, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							ReadStoredEntry(context.Context, object.ID) (pack.StoredEntry, bool, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full: reflect.TypeFor[pack.ChunkSource](),
			mask: object.RestrictRawPackAccess,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						PlanPackChunks(context.Context, []object.ID, pack.ChunkOptions) ([]pack.ChunkSpan, []object.ID, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							PlanPackChunks(context.Context, []object.ID, pack.ChunkOptions) ([]pack.ChunkSpan, []object.ID, error)
						}](r)
						return ok
					},
				),
				makeProbe(
					reflect.TypeFor[interface {
						OpenPackChunk(context.Context, pack.ChunkSpan) (pack.Chunk, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							OpenPackChunk(context.Context, pack.ChunkSpan) (pack.Chunk, error)
						}](r)
						return ok
					},
				),
			},
		},
		{
			full:          reflect.TypeFor[object.StoredSizeReader](),
			interceptedBy: true,
			probes: []probeEntry{
				makeProbe(
					reflect.TypeFor[interface {
						StoredSize(context.Context, object.ID) (uint64, error)
					}](),
					func(r any) bool {
						_, ok := object.UnwrapAs[interface {
							StoredSize(context.Context, object.ID) (uint64, error)
						}](r)
						return ok
					},
				),
			},
		},
	}
	for _, spec := range accelSpecs {
		if got := nonReadOnlyMethodCount(spec.full); got != len(spec.probes) {
			t.Errorf("%v has %d non-read-only methods, but %d single-method sync probes are registered", spec.full, got, len(spec.probes))
		}
		for _, probe := range spec.probes {
			if !spec.full.Implements(probe.typ) {
				t.Errorf("%v does not implement single-method sync probe %v", spec.full, probe.typ)
			}
			if !probe.unwrap(fullBase) {
				t.Errorf("fullBase does not satisfy single-method probe %v", probe.typ)
			}
			if !probe.unwrap(inactiveRepl) {
				t.Errorf("object.UnwrapAs[%v](inactive replace.Reader) = false, want true", probe.typ)
			}
			if probe.unwrap(activeRestrictOnly) {
				t.Errorf("object.UnwrapAs[%v](active CapabilityRestrictions) = true, want false", probe.typ)
			}
			if !spec.interceptedBy && probe.unwrap(activeRepl) {
				t.Errorf("object.UnwrapAs[%v](active replace.Reader) = true, want false", probe.typ)
			}
			if spec.mask == object.RestrictRawPackAccess {
				if probe.unwrap(rawPackOnly) {
					t.Errorf("object.UnwrapAs[%v](RestrictRawPackAccess) = true, want false", probe.typ)
				}
				if probe.unwrap(verifyingBase) {
					t.Errorf("object.UnwrapAs[%v](NewVerifyingReader) = true, want false", probe.typ)
				}
			}
		}
	}
	if ssr, ok := object.UnwrapAs[object.StoredSizeReader](activeRepl); !ok || ssr == fullBase {
		t.Fatalf("object.UnwrapAs[StoredSizeReader](active replace.Reader) must return intercepted replacement-aware adapter, got (%T, %v)", ssr, ok)
	}
	if _, ok := object.UnwrapAs[object.StoredSizeReader](verifyingBase); !ok {
		t.Fatal("object.UnwrapAs[StoredSizeReader](NewVerifyingReader) must remain allowed")
	}

	// Verify reference.CapabilityRestriction enforcement stays synchronized with
	// every reference, reflog, partition-overlay, and maintenance mutation/read/raw-unwrap method.
	memRefs, _ := refmem.New(object.SHA1, refmem.DefaultOptions())
	fullRefBase := &archFullRefCapSyncStore{Store: memRefs}
	refMutGuard := archRefRestrictOnly{base: fullRefBase, mask: reference.RestrictConcrete | reference.RestrictMutations}
	refReadGuard := archRefRestrictOnly{base: fullRefBase, mask: reference.RestrictConcrete | reference.RestrictReads}
	refLHGuard := archRefRestrictOnly{base: fullRefBase, mask: reference.RestrictConcrete | reference.RestrictLookupAndHistory}
	refRawGuard := archRefRestrictOnly{base: fullRefBase, mask: reference.RestrictConcrete | reference.RestrictRawUnwrap}
	refRawStoreGuard := archRefStoreRestrictOnly{StoreDecorator: reference.StoreDecorator{Base: fullRefBase}, mask: reference.RestrictConcrete | reference.RestrictRawUnwrap}

	for _, refProbe := range []struct {
		name   string
		target any
		unwrap func(any) bool
	}{
		{"reference.Updater.Update", refMutGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.Updater](r); return ok }},
		{"reflog.BatchUpdater.UpdateWithLog", refMutGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.BatchUpdater](r); return ok }},
		{"reflog.Appender.AppendHistory", refMutGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Appender](r); return ok }},
		{"reflog.Importer.ImportHistory", refMutGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Importer](r); return ok }},
		{"reflog.Deleter.DeleteHistory", refMutGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Deleter](r); return ok }},
		{"reflog.Transferrer.TransferHistory", refMutGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Transferrer](r); return ok }},
		{"reflog.Backend.SetHistory", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				SetHistory(context.Context, reference.Name, []reflog.Entry, bool) error
			}](r)
			return ok
		}},
		{"partition.PeerCoordinator.BindPeers", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				BindPeers(reference.Store, reference.Store, func(string) bool) (reference.Store, reference.Store, bool)
			}](r)
			return ok
		}},
		{"partition.PeerCoordinator.OverlayBatch", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				OverlayBatch(context.Context, reference.Store, reference.Store, func(string) bool, reference.Validator, reference.Batch) (reference.BatchResult, error)
			}](r)
			return ok
		}},
		{"partition.PeerCoordinator.OverlayBatchWithLog", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				OverlayBatchWithLog(context.Context, reference.Store, reference.Store, func(string) bool, reference.Validator, reflog.Batch) (reflog.BatchResult, error)
			}](r)
			return ok
		}},
		{"partition.PeerCoordinator.OverlayTransfer", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				OverlayTransfer(context.Context, reference.Store, reference.Store, func(string) bool, reflog.Properties, reflog.TransferRequest) (reflog.Result, error)
			}](r)
			return ok
		}},
		{"PackRefs", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				PackRefs(context.Context, reffiles.PackOptions) (reffiles.PackResult, error)
			}](r)
			return ok
		}},
		{"Compact", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				Compact(context.Context, reftable.CompactOptions) (reftable.CompactResult, error)
			}](r)
			return ok
		}},
		{"CleanUnlisted", refMutGuard, func(r any) bool {
			_, ok := reference.UnwrapAs[interface {
				CleanUnlisted(context.Context, time.Duration) (int, error)
			}](r)
			return ok
		}},
		{"reference.Reader.Lookup", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.Reader](r); return ok }},
		{"reference.Scanner.Each", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.Scanner](r); return ok }},
		{"reference.PeeledScanner.EachPeeled", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.PeeledScanner](r); return ok }},
		{"reference.ObjectIndexReader.RefsForObject", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.ObjectIndexReader](r); return ok }},
		{"reflog.Reader.History", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Reader](r); return ok }},
		{"reflog.Checker.HasHistory", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Checker](r); return ok }},
		{"reflog.Lister.HistoryNames", refReadGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Lister](r); return ok }},
		{"RestrictLookupAndHistory.Lookup", refLHGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.Reader](r); return ok }},
		{"RestrictLookupAndHistory.History", refLHGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Reader](r); return ok }},
		{"RestrictLookupAndHistory.HasHistory", refLHGuard, func(r any) bool { _, ok := reference.UnwrapAs[reflog.Checker](r); return ok }},
		{"reference.RawViewProvider.RawStore", refRawGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.RawViewProvider](r); return ok }},
		{"reference.RawSourceProvider.RawSource", refRawGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.RawSourceProvider](r); return ok }},
		{"reference.ValidatorBindable.WithValidator", refRawGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.ValidatorBindable](r); return ok }},
		{"reference.StoreUnwrapper.UnwrapStore", refRawGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.StoreUnwrapper](r); return ok }},
		{"reference.DecoratorUnwrapper.UnwrapDecorator", refRawStoreGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.DecoratorUnwrapper](r); return ok }},
		{"reference.ValidatorReporter.Validator", refRawGuard, func(r any) bool { _, ok := reference.UnwrapAs[reference.ValidatorReporter](r); return ok }},
	} {
		if !refProbe.unwrap(fullRefBase) {
			t.Errorf("fullRefBase does not satisfy %s", refProbe.name)
		}
		if refProbe.unwrap(refProbe.target) {
			t.Errorf("%s bypassed reference.CapabilityRestriction guard", refProbe.name)
		}
	}
	if _, ok := reference.UnwrapAs[reference.Scanner](refLHGuard); !ok {
		t.Error("reference.Scanner must stay reachable across RestrictLookupAndHistory")
	}
	if _, ok := reference.UnwrapAs[reflog.Lister](refLHGuard); !ok {
		t.Error("reflog.Lister must stay reachable across RestrictLookupAndHistory")
	}
}

type archRestrictOnlyReader struct {
	object.ReaderDecorator
	mask object.CapabilityRestriction
}

func (r archRestrictOnlyReader) CapabilityRestrictions() object.CapabilityRestriction {
	return r.mask
}

type archFullCapSyncStore struct {
	object.Store
}

func (*archFullCapSyncStore) Delete(context.Context, ...object.ID) error { return nil }
func (*archFullCapSyncStore) PromisorObjects(context.Context) ([]object.ID, error) {
	return nil, nil
}
func (*archFullCapSyncStore) PromisedIDs(context.Context) ([]object.ID, error) { return nil, nil }
func (*archFullCapSyncStore) PersistPromisor(context.Context, ...object.Object) error {
	return nil
}
func (*archFullCapSyncStore) ShallowBoundary(context.Context) ([]object.ID, error) {
	return nil, nil
}
func (*archFullCapSyncStore) ChangeShallow(context.Context, shallow.ChangeOptions) (shallow.ChangeResult, error) {
	return shallow.ChangeResult{}, nil
}
func (*archFullCapSyncStore) PublishPack(context.Context, []byte, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error) {
	return "", nil
}
func (*archFullCapSyncStore) PublishPackStream(context.Context, io.Reader, []pack.IndexEntry, object.ID, pack.PublishOptions) (string, error) {
	return "", nil
}
func (*archFullCapSyncStore) WriteLooseObject(context.Context, object.ID, object.Kind, []byte, time.Time) error {
	return nil
}
func (*archFullCapSyncStore) DeleteLoose(context.Context, object.ID) (string, error) { return "", nil }
func (*archFullCapSyncStore) UpdateLooseAge(context.Context, object.ID, time.Time) error {
	return nil
}
func (*archFullCapSyncStore) WriteAndPublishPack(context.Context, object.Reader, []object.ID, pack.WriteOptions, repack.PackPublishSpec) (repack.HostPack, error) {
	return repack.HostPack{}, nil
}
func (*archFullCapSyncStore) WriteSplitPacks(context.Context, object.Reader, []object.ID, pack.WriteOptions, repack.PackPublishSpec) ([]repack.HostPack, error) {
	return nil, nil
}
func (*archFullCapSyncStore) RetirePack(context.Context, string) (string, error) { return "", nil }
func (*archFullCapSyncStore) WriteLocked(context.Context, repack.MIDXWriteSpec) (repack.MIDXWriteOutcome, error) {
	return repack.MIDXWriteOutcome{}, nil
}
func (*archFullCapSyncStore) RetireActive(context.Context, time.Duration) ([]string, error) {
	return nil, nil
}
func (*archFullCapSyncStore) BumpPackModTime(context.Context, string, time.Time) error { return nil }
func (*archFullCapSyncStore) EvictPromisor(context.Context, repack.EvictPromisorOptions) (repack.RemovalRoundResult, error) {
	return repack.RemovalRoundResult{}, nil
}
func (*archFullCapSyncStore) WriteCommitGraph(context.Context, objcommitgraph.WriteOptions) (objcommitgraph.WriteResult, error) {
	return objcommitgraph.WriteResult{}, nil
}
func (*archFullCapSyncStore) CommitterTime(context.Context, object.ID) (int64, bool, error) {
	return 0, false, nil
}
func (*archFullCapSyncStore) CommitGeneration(context.Context, object.ID) (uint32, uint64, bool, error) {
	return 0, 0, false, nil
}
func (*archFullCapSyncStore) MayContainChangedPath(context.Context, object.ID, string) (bool, error) {
	return false, nil
}
func (*archFullCapSyncStore) AccelerateObjectWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
	return revision.ObjectAccelerationPlan{}, false, nil
}
func (*archFullCapSyncStore) AccelerateObjectWalkPreWalk(context.Context, revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
	return revision.ObjectAccelerationPlan{}, false, nil
}
func (*archFullCapSyncStore) ComputeReachability(context.Context, bitmap.ReachabilityRequest) (bitmap.ReachabilityResult, bool, error) {
	return bitmap.ReachabilityResult{}, false, nil
}
func (*archFullCapSyncStore) ReadStoredEntry(context.Context, object.ID) (pack.StoredEntry, bool, error) {
	return pack.StoredEntry{}, false, nil
}
func (*archFullCapSyncStore) PlanPackChunks(context.Context, []object.ID, pack.ChunkOptions) ([]pack.ChunkSpan, []object.ID, error) {
	return nil, nil, nil
}
func (*archFullCapSyncStore) OpenPackChunk(context.Context, pack.ChunkSpan) (pack.Chunk, error) {
	return pack.Chunk{}, nil
}
func (*archFullCapSyncStore) StoredSize(context.Context, object.ID) (uint64, error) { return 0, nil }

type archRefRestrictOnly struct {
	base any
	mask reference.CapabilityRestriction
}

func (r archRefRestrictOnly) UnwrapDecorator() any { return r.base }
func (r archRefRestrictOnly) CapabilityRestrictions() reference.CapabilityRestriction {
	return r.mask
}

type archRefStoreRestrictOnly struct {
	reference.StoreDecorator
	mask reference.CapabilityRestriction
}

func (r archRefStoreRestrictOnly) CapabilityRestrictions() reference.CapabilityRestriction {
	return r.mask
}

type archFullRefCapSyncStore struct {
	reference.Store
}

func (*archFullRefCapSyncStore) EachPeeled(context.Context, string, func(reference.Ref) error) error {
	return nil
}
func (*archFullRefCapSyncStore) RefsForObject(context.Context, object.ID) ([]reference.Name, error) {
	return nil, nil
}
func (*archFullRefCapSyncStore) History(context.Context, reference.Name) ([]reflog.Entry, error) {
	return nil, nil
}
func (*archFullRefCapSyncStore) HasHistory(context.Context, reference.Name) (bool, error) {
	return false, nil
}
func (*archFullRefCapSyncStore) HistoryNames(context.Context) ([]reference.Name, error) {
	return nil, nil
}
func (*archFullRefCapSyncStore) UpdateWithLog(context.Context, reflog.Batch) (reflog.BatchResult, error) {
	return reflog.BatchResult{}, nil
}
func (*archFullRefCapSyncStore) AppendHistory(context.Context, reflog.AppendRequest) error {
	return nil
}
func (*archFullRefCapSyncStore) ImportHistory(context.Context, reference.Name, []reflog.Entry) error {
	return nil
}
func (*archFullRefCapSyncStore) DeleteHistory(context.Context, reflog.DeleteRequest) (reflog.Result, error) {
	return reflog.Result{}, nil
}
func (*archFullRefCapSyncStore) TransferHistory(context.Context, reflog.TransferRequest) (reflog.Result, error) {
	return reflog.Result{}, nil
}
func (*archFullRefCapSyncStore) SetHistory(context.Context, reference.Name, []reflog.Entry, bool) error {
	return nil
}
func (*archFullRefCapSyncStore) BindPeers(reference.Store, reference.Store, func(string) bool) (reference.Store, reference.Store, bool) {
	return nil, nil, false
}
func (*archFullRefCapSyncStore) OverlayBatch(context.Context, reference.Store, reference.Store, func(string) bool, reference.Validator, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}
func (*archFullRefCapSyncStore) OverlayBatchWithLog(context.Context, reference.Store, reference.Store, func(string) bool, reference.Validator, reflog.Batch) (reflog.BatchResult, error) {
	return reflog.BatchResult{}, nil
}
func (*archFullRefCapSyncStore) OverlayTransfer(context.Context, reference.Store, reference.Store, func(string) bool, reflog.Properties, reflog.TransferRequest) (reflog.Result, error) {
	return reflog.Result{}, nil
}
func (*archFullRefCapSyncStore) PackRefs(context.Context, reffiles.PackOptions) (reffiles.PackResult, error) {
	return reffiles.PackResult{}, nil
}
func (*archFullRefCapSyncStore) Compact(context.Context, reftable.CompactOptions) (reftable.CompactResult, error) {
	return reftable.CompactResult{}, nil
}
func (*archFullRefCapSyncStore) CleanUnlisted(context.Context, time.Duration) (int, error) {
	return 0, nil
}
func (s *archFullRefCapSyncStore) RawStore() reference.Store                         { return s }
func (s *archFullRefCapSyncStore) RawSource() reference.Source                       { return s }
func (s *archFullRefCapSyncStore) WithValidator(reference.Validator) reference.Store { return s }
func (s *archFullRefCapSyncStore) UnwrapStore() reference.Store                      { return s.Store }
func (s *archFullRefCapSyncStore) UnwrapDecorator() any                              { return s.Store }
func (*archFullRefCapSyncStore) Validator() reference.Validator                      { return nil }

func docRecvBaseName(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return docRecvBaseName(x.X)
	case *ast.StarExpr:
		return docRecvBaseName(x.X)
	case *ast.IndexExpr:
		return docRecvBaseName(x.X)
	case *ast.IndexListExpr:
		return docRecvBaseName(x.X)
	case *ast.Ident:
		return x.Name
	default:
		return ""
	}
}

// TestPublicGoDocCoverageAndZeroProcessLeakage enforces across every public
// package in the module:
//  1. Zero internal requirement/invariant IDs (REQ-*, INV-*), spec/plan/notes
//     paths, <file>.md citations (except active open docs/issues/<slug>.md
//     deferrals), planning/chunk labels, parenthesized [(*Type).Method] doc
//     links, smart-quote corruption (“/”/‘/’), or standalone punctuation lines
//     in production and example_test.go comments.
//  2. 100% exported go doc comment coverage across all exported types (requiring
//     per-TypeSpec Doc inside multi-spec type (...) blocks), constants,
//     variables, functions, and methods on exported receivers.
//  3. Validated Go 1.19+ doc links via (*doc.Package).Parser() (rejecting bogus
//     relative-slash links mis-classified as stdlib packages and unresolved
//     [pkg.Sym], [Type.Method], [ExportedType], [error], or self-package links).
//  4. A runnable external-package example_test.go suite in every public package
//     where every Example* declaration is well-formed and carries an Output: /
//     Unordered output: assertion.
func TestPublicGoDocCoverageAndZeroProcessLeakage(t *testing.T) {
	t.Parallel()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	reqInvRE := regexp.MustCompile(`\b(?:REQ|INV)-[A-Za-z0-9_.*-]+`)
	internalDocPathRE := regexp.MustCompile(`docs/(?:specs|plans|notes)\b`)
	markdownFileRE := regexp.MustCompile(`\b[A-Za-z0-9_/-]+\.md\b`)
	planLabelRE := regexp.MustCompile(`\b(?:Chunk\s+\d+|S\d+-[A-Z]\d+[a-z]?|MA-\d+|W[12]-\d+|P[12]-\d+)\b`)
	parenDocLinkRE := regexp.MustCompile(`\[\(\*[^]]+\)`)
	smartQuoteRE := regexp.MustCompile(`[“”‘’]`)
	orphanPuncRE := regexp.MustCompile(`^//\s*[.!,:;)\]]+\s*$`)
	unresolvedDocLinkRE := regexp.MustCompile(`\[\*?(?:[A-Za-z_][A-Za-z0-9_]*(?:/[A-Za-z0-9_.-]+)+|[A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_*][A-Za-z0-9_.*]*|[A-Z][A-Za-z0-9_]*[a-z][A-Za-z0-9_]*|[a-z][a-z0-9_]*)\]`)

	isIdentNeighbor := func(s string, idx int, after bool) bool {
		if after {
			if idx >= len(s) {
				return false
			}
			c := s[idx]
			return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || c == '*'
		}
		if idx <= 0 {
			return false
		}
		c := s[idx-1]
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
	}

	hasDoc := func(cg *ast.CommentGroup) bool {
		return cg != nil && strings.TrimSpace(cg.Text()) != ""
	}

	checkCommentGroups := func(fset *token.FileSet, relSlash string, groups []*ast.CommentGroup, skipExampleOutput bool) {
		for _, cg := range groups {
			if skipExampleOutput {
				trimmed := strings.TrimSpace(cg.Text())
				if strings.HasPrefix(trimmed, "Output:") || strings.HasPrefix(trimmed, "Unordered output:") {
					continue
				}
			}
			for _, c := range cg.List {
				baseLine := fset.Position(c.Pos()).Line
				for idx, line := range strings.Split(c.Text, "\n") {
					lineNo := baseLine + idx
					if m := reqInvRE.FindString(line); m != "" {
						t.Errorf("%s:%d leaks internal contract token %q in comment", relSlash, lineNo, m)
					}
					if m := internalDocPathRE.FindString(line); m != "" {
						t.Errorf("%s:%d cites internal doc directory %q in comment", relSlash, lineNo, m)
					}
					for _, m := range markdownFileRE.FindAllString(line, -1) {
						if strings.HasPrefix(m, "docs/issues/") {
							if _, stErr := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(m))); stErr == nil {
								continue
							}
						}
						t.Errorf("%s:%d cites markdown filename %q in comment", relSlash, lineNo, m)
					}
					if m := planLabelRE.FindString(line); m != "" {
						t.Errorf("%s:%d leaks planning/audit label %q in comment", relSlash, lineNo, m)
					}
					if m := parenDocLinkRE.FindString(line); m != "" {
						t.Errorf("%s:%d uses malformed parenthesized Go doc link %q (use [Type.Method] or [*Type.Method])", relSlash, lineNo, m)
					}
					if m := smartQuoteRE.FindString(line); m != "" {
						t.Errorf("%s:%d contains smart-quote character %q in comment", relSlash, lineNo, m)
					}
					if orphanPuncRE.MatchString(line) {
						t.Errorf("%s:%d contains standalone punctuation comment line %q", relSlash, lineNo, strings.TrimSpace(line))
					}
				}
			}
		}
	}

	publicPkgFiles := make(map[string][]string)
	publicPkgNames := make(map[string]bool)
	fset := token.NewFileSet()

	wErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) ||
				name == "vendor" || name == "testdata" || name == "docs" ||
				name == "internal" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		if strings.HasSuffix(d.Name(), "_test.go") {
			relFile, rErr := filepath.Rel(repoRoot, path)
			if rErr != nil {
				return rErr
			}
			relSlash := filepath.ToSlash(relFile)
			taf, pErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if pErr != nil {
				t.Errorf("parse %s: %v", relSlash, pErr)
				return nil
			}
			for _, cg := range taf.Comments {
				for _, c := range cg.List {
					baseLine := fset.Position(c.Pos()).Line
					for idx, line := range strings.Split(c.Text, "\n") {
						if m := planLabelRE.FindString(line); m != "" {
							t.Errorf("%s:%d leaks planning/audit label %q in test comment", relSlash, baseLine+idx, m)
						}
					}
				}
			}
			return nil
		}

		relFile, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(relFile)
		pkgRel := filepath.ToSlash(filepath.Dir(relFile))
		publicPkgFiles[pkgRel] = append(publicPkgFiles[pkgRel], path)

		af, pErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if pErr != nil {
			t.Errorf("parse %s: %v", relSlash, pErr)
			return nil
		}
		publicPkgNames[af.Name.Name] = true

		checkCommentGroups(fset, relSlash, af.Comments, false)

		for _, decl := range af.Decls {
			switch x := decl.(type) {
			case *ast.GenDecl:
				groupDoc := hasDoc(x.Doc)
				singleSpecTypeGroupDoc := len(x.Specs) == 1 && groupDoc
				for _, spec := range x.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() && !singleSpecTypeGroupDoc && !hasDoc(s.Doc) {
							t.Errorf("%s:%d exported type %s lacks a go doc comment", relSlash, fset.Position(s.Pos()).Line, s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() && !groupDoc && !hasDoc(s.Doc) {
								t.Errorf("%s:%d exported %s %s lacks a preceding go doc comment", relSlash, fset.Position(n.Pos()).Line, x.Tok, n.Name)
							}
						}
					}
				}
			case *ast.FuncDecl:
				if !x.Name.IsExported() {
					continue
				}
				if x.Recv == nil {
					if !hasDoc(x.Doc) {
						t.Errorf("%s:%d exported func %s lacks a go doc comment", relSlash, fset.Position(x.Pos()).Line, x.Name.Name)
					}
				} else if len(x.Recv.List) > 0 {
					rName := docRecvBaseName(x.Recv.List[0].Type)
					if ast.IsExported(rName) && !hasDoc(x.Doc) {
						t.Errorf("%s:%d exported method (%s).%s lacks a go doc comment", relSlash, fset.Position(x.Pos()).Line, rName, x.Name.Name)
					}
				}
			}
		}
		return nil
	})
	if wErr != nil {
		t.Fatalf("walk public packages: %v", wErr)
	}
	if len(publicPkgFiles) == 0 {
		t.Fatal("discovered 0 public packages")
	}

	const modPath = "github.com/greatliontech/git-go"
	checkParsedDoc := func(pkgRel, sym string, pr *comment.Parser, docText string) {
		if strings.TrimSpace(docText) == "" {
			return
		}
		parsed := pr.Parse(docText)
		var walkBlocks func([]comment.Block)
		var walkTexts func([]comment.Text)
		walkTexts = func(ts []comment.Text) {
			var plainBuf strings.Builder
			for _, item := range ts {
				switch v := item.(type) {
				case comment.Plain:
					plainBuf.WriteString(string(v))
				case comment.Italic:
					plainBuf.WriteString(string(v))
				case *comment.DocLink:
					if v.ImportPath != "" && !strings.Contains(strings.Split(v.ImportPath, "/")[0], ".") {
						if _, stErr := os.Stat(filepath.Join(runtime.GOROOT(), "src", filepath.FromSlash(v.ImportPath))); stErr != nil {
							t.Errorf("package %s (%s): doc link [%s] resolves as non-existent Go stdlib package; prefix with %s/", pkgRel, sym, v.ImportPath, modPath)
						}
					}
					plainBuf.WriteString(" <<DOCLINK>> ")
				case *comment.Link:
					plainBuf.WriteString(" <<LINK>> ")
				}
			}
			plain := plainBuf.String()
			for _, loc := range unresolvedDocLinkRE.FindAllStringIndex(plain, -1) {
				if isIdentNeighbor(plain, loc[0], false) || isIdentNeighbor(plain, loc[1], true) {
					continue
				}
				tok := plain[loc[0]:loc[1]]
				inner := strings.TrimPrefix(tok[1:len(tok)-1], "*")
				if strings.Contains(inner, "/") || strings.Contains(inner, ".") || (inner[0] >= 'A' && inner[0] <= 'Z') {
					t.Errorf("package %s (%s): unresolved Go doc link %s", pkgRel, sym, tok)
					continue
				}
				if inner == "error" || (publicPkgNames[inner] && !(pkgRel == "rules/attr" && inner == "attr")) {
					t.Errorf("package %s (%s): unresolved Go doc link %s", pkgRel, sym, tok)
				}
			}
		}
		walkBlocks = func(bs []comment.Block) {
			for _, b := range bs {
				switch v := b.(type) {
				case *comment.Paragraph:
					walkTexts(v.Text)
				case *comment.Heading:
					walkTexts(v.Text)
				case *comment.List:
					for _, it := range v.Items {
						walkBlocks(it.Content)
					}
				}
			}
		}
		walkBlocks(parsed.Content)
	}

	for pkgRel, filePaths := range publicPkgFiles {
		pkgFset := token.NewFileSet()
		var pkgASTs []*ast.File
		for _, fp := range filePaths {
			af, pErr := parser.ParseFile(pkgFset, fp, nil, parser.ParseComments)
			if pErr != nil {
				t.Errorf("parse %s: %v", fp, pErr)
				continue
			}
			pkgASTs = append(pkgASTs, af)
		}
		impPath := modPath
		if pkgRel != "." {
			impPath = modPath + "/" + pkgRel
		}
		dPkg, dErr := doc.NewFromFiles(pkgFset, pkgASTs, impPath)
		if dErr != nil {
			var filtered []*ast.File
			for i, fp := range filePaths {
				base := filepath.Base(fp)
				if strings.Contains(base, "_windows") || strings.Contains(base, "_other") || strings.Contains(base, "_nonunix") || strings.Contains(base, "_darwin") {
					continue
				}
				filtered = append(filtered, pkgASTs[i])
			}
			dPkg, dErr = doc.NewFromFiles(pkgFset, filtered, impPath)
		}
		if dErr != nil {
			t.Errorf("doc.NewFromFiles(%s): %v", pkgRel, dErr)
		} else {
			pr := dPkg.Parser()
			checkParsedDoc(pkgRel, "package", pr, dPkg.Doc)
			for _, c := range dPkg.Consts {
				checkParsedDoc(pkgRel, "const "+strings.Join(c.Names, ","), pr, c.Doc)
			}
			for _, v := range dPkg.Vars {
				checkParsedDoc(pkgRel, "var "+strings.Join(v.Names, ","), pr, v.Doc)
			}
			for _, f := range dPkg.Funcs {
				checkParsedDoc(pkgRel, "func "+f.Name, pr, f.Doc)
			}
			for _, dt := range dPkg.Types {
				checkParsedDoc(pkgRel, "type "+dt.Name, pr, dt.Doc)
				for _, c := range dt.Consts {
					checkParsedDoc(pkgRel, "const "+strings.Join(c.Names, ","), pr, c.Doc)
				}
				for _, v := range dt.Vars {
					checkParsedDoc(pkgRel, "var "+strings.Join(v.Names, ","), pr, v.Doc)
				}
				for _, f := range dt.Funcs {
					checkParsedDoc(pkgRel, "func "+f.Name, pr, f.Doc)
				}
				for _, m := range dt.Methods {
					checkParsedDoc(pkgRel, "method "+dt.Name+"."+m.Name, pr, m.Doc)
				}
			}
		}

		exPath := filepath.Join(repoRoot, filepath.FromSlash(pkgRel), "example_test.go")
		exRel := filepath.ToSlash(filepath.Join(filepath.FromSlash(pkgRel), "example_test.go"))
		exFset := token.NewFileSet()
		exAST, pErr := parser.ParseFile(exFset, exPath, nil, parser.ParseComments)
		if pErr != nil {
			t.Errorf("public package %s missing parseable example_test.go (%s): %v", pkgRel, exRel, pErr)
			continue
		}
		if !strings.HasSuffix(exAST.Name.Name, "_test") {
			t.Errorf("%s uses package %s, want external black-box package *_test", exRel, exAST.Name.Name)
		}
		checkCommentGroups(exFset, exRel, exAST.Comments, true)

		rawExampleFuncCount := 0
		for _, decl := range exAST.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name != nil && strings.HasPrefix(fn.Name.Name, "Example") {
				rawExampleFuncCount++
			}
		}
		examples := doc.Examples(exAST)
		if len(examples) == 0 {
			t.Errorf("%s defines 0 valid Example* functions", exRel)
			continue
		}
		if len(examples) != rawExampleFuncCount {
			t.Errorf("%s declares %d func Example* declaration(s) but go/doc.Examples accepted only %d (check signature and suffix capitalization)", exRel, rawExampleFuncCount, len(examples))
		}
		for _, ex := range examples {
			if ex.Output == "" && !ex.EmptyOutput {
				t.Errorf("%s Example%s lacks an // Output: or // Unordered output: assertion", exRel, ex.Name)
			}
		}
	}
}

// TestExamplesDirectoryConventions enforces across examples/:
//  1. examples/ root contains only README.md plus <slug>/ subdirectories (>= 26).
//  2. Every examples/<slug>/ directory is a standalone Go module containing only
//     go.mod, go.sum, README.md, and gofmt-clean .go files, with go version
//     parity against root go.mod (or >= root go.mod when an extra direct
//     showcase dependency requires a newer Go floor), zero replace, exclude, or
//     toolchain directives, a package-level go doc comment on package main, a
//     runnable func main(), and at least one Test* function in *_test.go.
//  3. examples/README.md links every <slug>/ directory 1:1 and all relative
//     Markdown links in examples/README.md and examples/<slug>/README.md
//     resolve on disk.
//  4. Zero internal REQ-*/INV-* tokens, internal docs/{specs,plans,notes,issues}
//     paths, planning labels, or smart quotes in examples/.
func TestExamplesDirectoryConventions(t *testing.T) {
	t.Parallel()

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	examplesRoot := filepath.Join(repoRoot, "examples")
	entries, err := os.ReadDir(examplesRoot)
	if err != nil {
		t.Fatalf("ReadDir(examples): %v", err)
	}

	slugs := make(map[string]bool)
	hasRootReadme := false
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() {
			if name == "README.md" {
				hasRootReadme = true
			} else {
				t.Errorf("examples/%s: unexpected file at examples/ root (only README.md and <slug>/ directories are allowed)", name)
			}
			continue
		}
		if strings.HasPrefix(name, ".") {
			t.Errorf("examples/%s: unexpected hidden directory", name)
			continue
		}
		slugs[name] = true
	}
	if !hasRootReadme {
		t.Fatal("examples/README.md is missing")
	}
	if len(slugs) < 26 {
		t.Errorf("examples/ contains %d example directories, want at least 26", len(slugs))
	}

	readmeRaw, err := os.ReadFile(filepath.Join(examplesRoot, "README.md"))
	if err != nil {
		t.Fatalf("read examples/README.md: %v", err)
	}
	mdLinkRE := regexp.MustCompile(`\]\(([^)#\s]+)(?:#[^)\s]*)?\)`)
	linkedSlugs := make(map[string]bool)
	for _, m := range mdLinkRE.FindAllStringSubmatch(string(readmeRaw), -1) {
		rawTarget := m[1]
		if strings.HasPrefix(rawTarget, "http://") || strings.HasPrefix(rawTarget, "https://") || strings.HasPrefix(rawTarget, "mailto:") {
			continue
		}
		resolved := filepath.Join(examplesRoot, filepath.FromSlash(rawTarget))
		if _, stErr := os.Stat(resolved); stErr != nil {
			t.Errorf("examples/README.md contains broken relative link %q: %v", rawTarget, stErr)
		}
		trimmed := strings.TrimSuffix(rawTarget, "/")
		if !strings.Contains(trimmed, "/") && trimmed != "README.md" {
			linkedSlugs[trimmed] = true
			if !slugs[trimmed] {
				t.Errorf("examples/README.md links non-existent showcase directory %q", rawTarget)
			}
		}
	}
	for slug := range slugs {
		if !linkedSlugs[slug] {
			t.Errorf("examples/%s is not linked in examples/README.md", slug)
		}
	}

	rootGoModRaw, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read root go.mod: %v", err)
	}
	type goModSummary struct {
		modulePath   string
		goVer        string
		hasReplace   bool
		hasExclude   bool
		hasToolchain bool
		directDeps   map[string]string
	}
	parseGoMod := func(text string) goModSummary {
		s := goModSummary{directDeps: make(map[string]string)}
		block := ""
		for _, rawLine := range strings.Split(text, "\n") {
			code, comment, hasComment := strings.Cut(rawLine, "//")
			code = strings.TrimSpace(code)
			isIndirect := hasComment && strings.TrimSpace(comment) == "indirect"
			if code == "" {
				continue
			}
			if block != "" {
				if code == ")" {
					block = ""
					continue
				}
				if block == "require" && !isIndirect {
					fields := strings.Fields(code)
					if len(fields) >= 2 {
						s.directDeps[strings.Trim(fields[0], `"`)] = fields[1]
					}
				}
				continue
			}
			fields := strings.Fields(code)
			if len(fields) == 0 {
				continue
			}
			kw := fields[0]
			opensBlock := strings.HasSuffix(kw, "(") || (len(fields) >= 2 && fields[1] == "(")
			kw = strings.TrimSuffix(kw, "(")
			switch kw {
			case "module":
				if len(fields) >= 2 {
					s.modulePath = strings.Trim(fields[1], `"`)
				}
			case "go":
				if len(fields) >= 2 {
					s.goVer = "go" + fields[1]
				}
			case "replace":
				s.hasReplace = true
			case "exclude":
				s.hasExclude = true
			case "toolchain":
				s.hasToolchain = true
			case "require":
				if !opensBlock && !isIndirect && len(fields) >= 3 {
					s.directDeps[strings.Trim(fields[1], `"`)] = fields[2]
				}
			}
			if opensBlock && !strings.HasSuffix(code, ")") {
				block = kw
			}
		}
		return s
	}

	rootMod := parseGoMod(string(rootGoModRaw))
	if rootMod.modulePath == "" || !version.IsValid(rootMod.goVer) {
		t.Fatalf("root go.mod missing valid module/go directive: module=%q go=%q", rootMod.modulePath, rootMod.goVer)
	}
	reqInvRE := regexp.MustCompile(`\b(?:REQ|INV)-[A-Za-z0-9_.*-]+`)
	internalDocPathRE := regexp.MustCompile(`docs/(?:specs|plans|notes|issues)\b`)
	planLabelRE := regexp.MustCompile(`\b(?:Chunk\s+\d+|S\d+-[A-Z]\d+[a-z]?|MA-\d+|W[12]-\d+|P[12]-\d+)\b`)
	smartQuoteRE := regexp.MustCompile(`[“”‘’]`)
	checkHygieneText := func(relSlash, text string) {
		for idx, line := range strings.Split(text, "\n") {
			ln := idx + 1
			if m := reqInvRE.FindString(line); m != "" {
				t.Errorf("%s:%d leaks internal contract token %q", relSlash, ln, m)
			}
			if m := internalDocPathRE.FindString(line); m != "" {
				t.Errorf("%s:%d cites internal doc directory %q", relSlash, ln, m)
			}
			if m := planLabelRE.FindString(line); m != "" {
				t.Errorf("%s:%d leaks planning/audit label %q", relSlash, ln, m)
			}
			if m := smartQuoteRE.FindString(line); m != "" {
				t.Errorf("%s:%d contains smart-quote character %q", relSlash, ln, m)
			}
		}
	}
	checkHygieneText("examples/README.md", string(readmeRaw))
	fset := token.NewFileSet()

	for slug := range slugs {
		modDir := filepath.Join(examplesRoot, slug)
		goModPath := filepath.Join(modDir, "go.mod")
		goModRaw, rErr := os.ReadFile(goModPath)
		if rErr != nil {
			t.Errorf("examples/%s missing go.mod: %v", slug, rErr)
			continue
		}
		exMod := parseGoMod(string(goModRaw))
		wantModulePath := "github.com/greatliontech/git-go/examples/" + slug
		if exMod.modulePath != wantModulePath {
			t.Errorf("examples/%s/go.mod has module %q, want %q", slug, exMod.modulePath, wantModulePath)
		}
		hasExternalShowcaseDep := false
		for modPath, ver := range exMod.directDeps {
			if modPath == rootMod.modulePath {
				continue
			}
			if rootVer, inRoot := rootMod.directDeps[modPath]; inRoot && rootVer == ver {
				continue
			}
			hasExternalShowcaseDep = true
			break
		}
		if !version.IsValid(exMod.goVer) {
			t.Errorf("examples/%s/go.mod missing valid go version directive (got %q)", slug, exMod.goVer)
		} else if version.Compare(exMod.goVer, rootMod.goVer) < 0 {
			t.Errorf("examples/%s/go.mod has %s, older than root go.mod %s", slug, exMod.goVer, rootMod.goVer)
		} else if !hasExternalShowcaseDep && version.Compare(exMod.goVer, rootMod.goVer) != 0 {
			t.Errorf("examples/%s/go.mod has %s, want %s matching root go.mod", slug, exMod.goVer, rootMod.goVer)
		}
		if exMod.hasReplace {
			t.Errorf("examples/%s/go.mod contains a forbidden replace directive (standalone examples must use published module versions only)", slug)
		}
		if exMod.hasExclude {
			t.Errorf("examples/%s/go.mod contains a forbidden exclude directive", slug)
		}
		if exMod.hasToolchain {
			t.Errorf("examples/%s/go.mod contains a forbidden toolchain directive", slug)
		}
		checkHygieneText("examples/"+slug+"/go.mod", string(goModRaw))

		subEntries, dErr := os.ReadDir(modDir)
		if dErr != nil {
			t.Errorf("ReadDir(examples/%s): %v", slug, dErr)
			continue
		}
		hasMainFunc := false
		hasTestFunc := false
		hasPkgDoc := false
		hasModReadme := false
		for _, se := range subEntries {
			name := se.Name()
			relSlash := "examples/" + slug + "/" + name
			if se.IsDir() {
				t.Errorf("%s: unexpected subdirectory inside showcase module", relSlash)
				continue
			}
			if name == "go.mod" || name == "go.sum" {
				continue
			}
			if name == "README.md" {
				hasModReadme = true
				modReadmeRaw, rmErr := os.ReadFile(filepath.Join(modDir, name))
				if rmErr != nil {
					t.Errorf("read %s: %v", relSlash, rmErr)
					continue
				}
				checkHygieneText(relSlash, string(modReadmeRaw))
				for _, m := range mdLinkRE.FindAllStringSubmatch(string(modReadmeRaw), -1) {
					rawTarget := m[1]
					if strings.HasPrefix(rawTarget, "http://") || strings.HasPrefix(rawTarget, "https://") || strings.HasPrefix(rawTarget, "mailto:") {
						continue
					}
					resolved := filepath.Join(modDir, filepath.FromSlash(rawTarget))
					if _, stErr := os.Stat(resolved); stErr != nil {
						t.Errorf("%s contains broken relative link %q: %v", relSlash, rawTarget, stErr)
					}
				}
				continue
			}
			if !strings.HasSuffix(name, ".go") {
				t.Errorf("%s: unexpected non-Go file inside showcase module", relSlash)
				continue
			}
			fp := filepath.Join(modDir, name)
			rawBytes, fErr := os.ReadFile(fp)
			if fErr != nil {
				t.Errorf("read %s: %v", relSlash, fErr)
				continue
			}
			formatted, fmtErr := format.Source(rawBytes)
			if fmtErr != nil {
				t.Errorf("gofmt %s: %v", relSlash, fmtErr)
			} else if !bytes.Equal(rawBytes, formatted) {
				t.Errorf("%s is not gofmt-formatted", relSlash)
			}
			checkHygieneText(relSlash, string(rawBytes))
			af, pErr := parser.ParseFile(fset, fp, rawBytes, parser.ParseComments)
			if pErr != nil {
				t.Errorf("parse %s: %v", relSlash, pErr)
				continue
			}
			isTest := strings.HasSuffix(name, "_test.go")
			if isTest {
				if af.Doc != nil && strings.TrimSpace(af.Doc.Text()) != "" {
					t.Errorf("%s carries a package doc comment on a test file; attach package doc to main.go only", relSlash)
				}
			} else {
				if af.Name.Name != "main" {
					t.Errorf("%s declares package %s, want package main", relSlash, af.Name.Name)
				}
				if af.Doc != nil && strings.TrimSpace(af.Doc.Text()) != "" {
					hasPkgDoc = true
				}
			}
			for _, decl := range af.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name == nil {
					continue
				}
				if !isTest && fn.Name.Name == "main" {
					hasMainFunc = true
				}
				if isTest && strings.HasPrefix(fn.Name.Name, "Test") {
					hasTestFunc = true
				}
			}
		}
		if !hasModReadme {
			t.Errorf("examples/%s is missing README.md", slug)
		}
		if !hasPkgDoc {
			t.Errorf("examples/%s defines no package-level go doc comment on package main", slug)
		}
		if !hasMainFunc {
			t.Errorf("examples/%s defines no func main()", slug)
		}
		if !hasTestFunc {
			t.Errorf("examples/%s defines no Test* function in *_test.go", slug)
		}
	}
}

// TestPerformanceHarnessAndBenchmarkSurfaceProofs proves
// REQ-conformance-performance-surface and REQ-conformance-performance-harness:
//  1. Taskfile.yml defines bench:smoke running standard `go test` with `-bench=`,
//     and .gitignore excludes ephemeral `/.bench/` scratch storage.
//  2. Zero binary `.prof` / `.pprof` files are tracked or present in non-dot
//     repository directories, zero external benchmark harnesses (`pew`) appear in
//     go.mod or Go imports, and zero production `.go` files import `"testing"`,
//     `"runtime/pprof"`, or `"net/http/pprof"`.
//  3. Reproducible `*_bench_test.go` benchmark populations (>= 75 suites) span all
//     five architectural tiers and exercise distinct hash-format, policy/verifier,
//     sub-benchmark scale, and parallel workload dimensions.
func TestPerformanceHarnessAndBenchmarkSurfaceProofs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-conformance-performance-surface", "REQ-conformance-performance-harness")

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	taskfileRaw, err := os.ReadFile(filepath.Join(repoRoot, "Taskfile.yml"))
	if err != nil {
		t.Fatalf("read Taskfile.yml: %v", err)
	}
	taskfileText := string(taskfileRaw)
	if !strings.Contains(taskfileText, "bench:smoke:") || !strings.Contains(taskfileText, "go test -run=^$ -bench=.") {
		t.Errorf("Taskfile.yml must define bench:smoke running standard `go test -run=^$ -bench=.`")
	}
	if strings.Contains(strings.ToLower(taskfileText), "pew") {
		t.Errorf("Taskfile.yml must not reference external benchmark harness `pew`")
	}

	gitignoreRaw, err := os.ReadFile(filepath.Join(repoRoot, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	hasBenchIgnore := false
	for _, line := range strings.Split(string(gitignoreRaw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "/.bench/" || trimmed == ".bench/" || trimmed == "/.bench" || trimmed == ".bench" {
			hasBenchIgnore = true
			break
		}
	}
	if !hasBenchIgnore {
		t.Errorf(".gitignore must ignore ephemeral /.bench/ scratch directory")
	}

	goModRaw, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	if strings.Contains(strings.ToLower(string(goModRaw)), "pew") {
		t.Errorf("go.mod must not depend on external benchmark harness `pew`")
	}

	fset := token.NewFileSet()
	var benchFileCount int
	var tier0Count, tier1Count, tier2Count, tier3Count, tier4Count int
	var sawSHA1, sawSHA256, sawSubBench, sawParallel, sawPolicyOrVerify bool

	isTestingBParam := func(fl *ast.FieldList) (string, bool) {
		if fl == nil || len(fl.List) != 1 || len(fl.List[0].Names) != 1 {
			return "", false
		}
		star, ok := fl.List[0].Type.(*ast.StarExpr)
		if !ok {
			return "", false
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok || pkgIdent.Name != "testing" || sel.Sel.Name != "B" {
			return "", false
		}
		return fl.List[0].Names[0].Name, true
	}

	wErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) ||
				name == "vendor" || name == "testdata" || name == "docs" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		lowerName := strings.ToLower(d.Name())
		if strings.HasSuffix(lowerName, ".prof") || strings.HasSuffix(lowerName, ".pprof") {
			rel, _ := filepath.Rel(repoRoot, path)
			t.Errorf("committed or untracked profile blob outside .bench/: %s", filepath.ToSlash(rel))
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}

		relFile, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(relFile)
		pkgRel := filepath.ToSlash(filepath.Dir(relFile))
		isTest := strings.HasSuffix(d.Name(), "_test.go")

		rawBytes, fErr := os.ReadFile(path)
		if fErr != nil {
			t.Errorf("read %s: %v", relSlash, fErr)
			return nil
		}
		af, pErr := parser.ParseFile(fset, path, rawBytes, 0)
		if pErr != nil {
			t.Errorf("parse %s: %v", relSlash, pErr)
			return nil
		}

		for _, imp := range af.Imports {
			impVal, uErr := strconv.Unquote(imp.Path.Value)
			if uErr != nil {
				continue
			}
			if strings.Contains(strings.ToLower(impVal), "pew") {
				t.Errorf("%s imports external benchmark harness %q", relSlash, impVal)
			}
			if !isTest && pkgRel != "internal" && !strings.HasPrefix(pkgRel, "internal/") &&
				(impVal == "testing" || impVal == "runtime/pprof" || impVal == "net/http/pprof") {
				t.Errorf("production file %s imports verification/profiling package %q", relSlash, impVal)
			}
		}

		if !strings.HasSuffix(d.Name(), "_bench_test.go") {
			return nil
		}
		if strings.HasPrefix(pkgRel, "internal/") || pkgRel == "internal" {
			return nil
		}

		benchFileCount++
		switch {
		case pkgRel == ".":
			tier4Count++
		case strings.HasPrefix(pkgRel, "lib/"):
			tier0Count++
		case isTier1Package(pkgRel):
			tier1Count++
		case pkgRel == "gitdir" || strings.HasPrefix(pkgRel, "stores/"):
			tier2Count++
		case pkgRel == "host" || pkgRel == "config" ||
			strings.HasPrefix(pkgRel, "config/") ||
			strings.HasPrefix(pkgRel, "policy/") ||
			strings.HasPrefix(pkgRel, "syntax/") ||
			strings.HasPrefix(pkgRel, "rules/") ||
			strings.HasPrefix(pkgRel, "porcelain/"):
			tier3Count++
		default:
			t.Errorf("unclassified package tier for benchmark file %s (pkg %s)", relSlash, pkgRel)
		}
		if strings.HasPrefix(pkgRel, "policy/") {
			sawPolicyOrVerify = true
		}

		rawText := string(rawBytes)
		if strings.Contains(rawText, "SHA1") {
			sawSHA1 = true
		}
		if strings.Contains(rawText, "SHA256") {
			sawSHA256 = true
		}
		if strings.Contains(rawText, "NewVerifyingReader") || strings.Contains(rawText, "Verify") {
			sawPolicyOrVerify = true
		}

		fileBenchFuncs := 0
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil || !strings.HasPrefix(fn.Name.Name, "Benchmark") {
				continue
			}
			if _, ok := isTestingBParam(fn.Type.Params); !ok {
				t.Errorf("%s: %s does not have signature func(*testing.B)", relSlash, fn.Name.Name)
				continue
			}
			fileBenchFuncs++
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if ok && sel.Sel != nil {
					switch sel.Sel.Name {
					case "Run":
						sawSubBench = true
					case "RunParallel":
						sawParallel = true
					}
				}
				return true
			})
		}
		if fileBenchFuncs == 0 {
			t.Errorf("%s defines 0 Benchmark*(b *testing.B) functions", relSlash)
		}
		return nil
	})
	if wErr != nil {
		t.Fatalf("WalkDir: %v", wErr)
	}

	if benchFileCount < 75 {
		t.Errorf("found %d *_bench_test.go files, want at least 75", benchFileCount)
	}
	if tier0Count == 0 || tier1Count == 0 || tier2Count == 0 || tier3Count == 0 || tier4Count == 0 {
		t.Errorf("benchmark coverage missing across tiers: tier0=%d tier1=%d tier2=%d tier3=%d tier4=%d",
			tier0Count, tier1Count, tier2Count, tier3Count, tier4Count)
	}
	if !sawSHA1 || !sawSHA256 || !sawSubBench || !sawParallel || !sawPolicyOrVerify {
		t.Errorf("benchmark population missing required dimensions: sha1=%v sha256=%v subBench=%v parallel=%v policyOrVerify=%v",
			sawSHA1, sawSHA256, sawSubBench, sawParallel, sawPolicyOrVerify)
	}
}

// TestBenchmarkWorkloadHygieneInvariants checks REQ-conformance-performance-workload
// across every `*_bench_test.go` suite in the repository:
//  1. `*_bench_test.go` files contain exclusively benchmark declarations and
//     helpers (zero `Test*`, `Fuzz*`, or `Example*` top-level functions).
//  2. Every `func Benchmark*(b *testing.B)` drives non-empty measured work via
//     `b.N`, `b.Loop()`, `b.Run(...)`, `b.RunParallel(...)`, or delegation of `b`
//     to a package benchmark helper that drives the loop.
//  3. Every benchmarked package invokes `ReportAllocs()` so allocation bytes and
//     allocation counts are recorded alongside elapsed cost.
func TestBenchmarkWorkloadHygieneInvariants(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-conformance-performance-workload")

	repoRoot, err := testoracle.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}

	fset := token.NewFileSet()
	type pkgTestASTs struct {
		benchFiles map[string]*ast.File
		allTestAST []*ast.File
	}
	pkgs := make(map[string]*pkgTestASTs)

	wErr := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if (path != repoRoot && strings.HasPrefix(name, ".")) ||
				name == "vendor" || name == "testdata" || name == "docs" ||
				name == "internal" || name == "examples" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		relFile, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(relFile)
		pkgRel := filepath.ToSlash(filepath.Dir(relFile))

		af, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			t.Errorf("parse %s: %v", relSlash, pErr)
			return nil
		}
		entry := pkgs[pkgRel]
		if entry == nil {
			entry = &pkgTestASTs{benchFiles: make(map[string]*ast.File)}
			pkgs[pkgRel] = entry
		}
		entry.allTestAST = append(entry.allTestAST, af)
		if strings.HasSuffix(d.Name(), "_bench_test.go") {
			entry.benchFiles[relSlash] = af
		}
		return nil
	})
	if wErr != nil {
		t.Fatalf("WalkDir: %v", wErr)
	}

	bodyDrivesTestingB := func(body *ast.BlockStmt, bName string) (drivesLoop bool, delegatesB bool) {
		if body == nil {
			return false, false
		}
		ast.Inspect(body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && id.Name == bName && x.Sel != nil {
					switch x.Sel.Name {
					case "N", "Loop", "Run", "RunParallel":
						drivesLoop = true
					}
				}
			case *ast.CallExpr:
				for _, arg := range x.Args {
					if id, ok := arg.(*ast.Ident); ok && id.Name == bName {
						delegatesB = true
					}
				}
			}
			return true
		})
		return drivesLoop, delegatesB
	}

	checkedBenchmarks := 0
	for pkgRel, entry := range pkgs {
		if len(entry.benchFiles) == 0 {
			continue
		}
		pkgHasReportAllocs := false
		pkgHelperDrivesLoop := false
		for _, af := range entry.allTestAST {
			ast.Inspect(af, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if ok && sel.Sel != nil {
					switch sel.Sel.Name {
					case "ReportAllocs":
						pkgHasReportAllocs = true
					case "N", "Loop", "Run", "RunParallel":
						pkgHelperDrivesLoop = true
					}
				}
				return true
			})
		}
		if !pkgHasReportAllocs {
			t.Errorf("package %s has *_bench_test.go suites without calling ReportAllocs()", pkgRel)
		}

		for relSlash, af := range entry.benchFiles {
			for _, decl := range af.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name == nil {
					continue
				}
				name := fn.Name.Name
				if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example") {
					t.Errorf("%s declares non-benchmark function %s in a *_bench_test.go file", relSlash, name)
					continue
				}
				if !strings.HasPrefix(name, "Benchmark") {
					continue
				}
				checkedBenchmarks++
				if fn.Body == nil || len(fn.Body.List) == 0 {
					t.Errorf("%s: %s has an empty body", relSlash, name)
					continue
				}
				bName := "b"
				if fn.Type.Params != nil && len(fn.Type.Params.List) == 1 && len(fn.Type.Params.List[0].Names) == 1 {
					bName = fn.Type.Params.List[0].Names[0].Name
				}
				drives, delegates := bodyDrivesTestingB(fn.Body, bName)
				if !drives && !(delegates && pkgHelperDrivesLoop) {
					t.Errorf("%s: %s neither drives %s.{N,Loop,Run,RunParallel} nor delegates %s to a benchmark helper", relSlash, name, bName, bName)
				}
			}
		}
	}
	if checkedBenchmarks == 0 {
		t.Fatal("discovered 0 Benchmark* functions across repository")
	}
}
