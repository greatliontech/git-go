package gitdir

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/repack"
)

func isTemporaryObjectArtifactName(name string) bool {
	return strings.HasPrefix(name, "tmp_") || strings.HasPrefix(name, ".tmp") || strings.HasPrefix(name, "incoming-")
}

// RunRemovalRound executes a store-agnostic object removal and repack round on s.
func (s *ObjectStore) RunRemovalRound(ctx context.Context, opts repack.RemovalRoundOptions) (repack.RemovalRoundResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.RemovalRoundResult{}, err
		}
	}
	return repack.RunRemovalRound(ctx, s.repHost, opts)
}

// Repack executes a retain-all pack-compaction round on s.
func (s *ObjectStore) Repack(ctx context.Context, opts repack.Options) (repack.RemovalRoundResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.RemovalRoundResult{}, err
		}
	}
	return repack.Repack(ctx, s.repHost, opts)
}

// PruneLoose executes a loose-object pruning or covered-loose retirement round on s.
func (s *ObjectStore) PruneLoose(ctx context.Context, opts repack.PruneLooseOptions) (repack.RemovalRoundResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.RemovalRoundResult{}, err
		}
	}
	return repack.PruneLoose(ctx, s.repHost, opts)
}

// GC executes a garbage-collection and repack round on s.
func (s *ObjectStore) GC(ctx context.Context, opts repack.GCOptions) (repack.RemovalRoundResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return repack.RemovalRoundResult{}, err
		}
	}
	return repack.GC(ctx, s.repHost, opts)
}

func (s *ObjectStore) alternateReaders(context.Context) ([]object.Reader, error) {
	alts := s.alternatesList()
	if len(alts) == 0 {
		return nil, nil
	}
	out := make([]object.Reader, 0, len(alts))
	for _, alt := range alts {
		if alt != nil {
			out = append(out, alt)
		}
	}
	return out, nil
}

func (s *ObjectStore) syncInfoPacksIfPresent(ctx context.Context) error {
	if _, stErr := os.Stat(filepath.Join(s.infoDir(), "packs")); stErr == nil {
		_, err := s.UpdateInfoPacks(ctx, false)
		return err
	}
	return nil
}

func (s *ObjectStore) reclaimStaleArtifacts(ctx context.Context, cutoff time.Time, hasGrace bool) ([]string, []string) {
	if checkContext(ctx) != nil {
		return nil, nil
	}
	tryRemove := func(path string, allowDirs bool) bool {
		fi, id, err := fsio.LstatWithIdentity(path)
		if err != nil || (hasGrace && !fi.ModTime().Before(cutoff)) {
			return false
		}
		if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
			return allowDirs && fsio.RemoveTreeNoFollow(ctx, path, nil) == nil
		}
		return fsio.UnlinkOwnedOpenFile(path, nil, id) == nil
	}
	var reclaimedTemps, reclaimedOrphans []string
	var reclaimInDir func(dir string, allowDirs bool) []os.DirEntry
	reclaimInDir = func(dir string, allowDirs bool) []os.DirEntry {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			n, p := e.Name(), filepath.Join(dir, e.Name())
			if isTemporaryObjectArtifactName(n) && tryRemove(p, allowDirs) {
				reclaimedTemps = append(reclaimedTemps, p)
			}
			if allowDirs && e.IsDir() && len(n) == 2 {
				reclaimInDir(p, false)
			}
		}
		return entries
	}
	reclaimInDir(s.objectsDir, true)
	reclaimInDir(s.infoDir(), false)
	pDir := s.packDir()
	pEntries := reclaimInDir(pDir, false)
	listedStems := make(map[string]bool)
	for stem := range s.packStore.DeferredPackfiles() {
		listedStems[stem] = true
	}
	for _, e := range pEntries {
		if !e.IsDir() {
			if stem, ok := corepack.ParseListedIdxFilename(s.format, e.Name(), true); ok {
				listedStems[stem] = true
			}
		}
	}
	for _, e := range pEntries {
		n := e.Name()
		dot := strings.LastIndexByte(n, '.')
		if !e.IsDir() && strings.HasPrefix(n, "pack-") && dot > 0 && !listedStems[n[:dot]] &&
			slices.Contains([]string{".pack", ".rev", ".mtimes", ".bitmap", ".promisor", ".keep"}, n[dot:]) &&
			tryRemove(filepath.Join(pDir, n), false) {
			reclaimedOrphans = append(reclaimedOrphans, filepath.Join(pDir, n))
		}
	}
	slices.Sort(reclaimedTemps)
	slices.Sort(reclaimedOrphans)
	return reclaimedTemps, reclaimedOrphans
}
