package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/repository"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
	wtfs "github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/worktree"
	_ "modernc.org/sqlite"
)

// hybridWorkspace bundles a .git-free repository assembled from independent
// storage bricks so callers can inspect individual backends and close cleanly.
type hybridWorkspace struct {
	rootDir     string
	checkoutDir string
	db          *sql.DB
	sqlRefs     *SQLRefStore
	packStore   *objpack.Store
	looseStore  *objloose.Store
	repo        *repository.Repository
	ws          *wtfs.Workspace
	wt          *worktree.Worktree
}

func openHybridWorkspace(ctx context.Context, format object.Format) (*hybridWorkspace, error) {
	rootDir, err := os.MkdirTemp("", "gitgo-hybrid-repo-*")
	if err != nil {
		return nil, err
	}
	hw := &hybridWorkspace{
		rootDir:     rootDir,
		checkoutDir: filepath.Join(rootDir, "checkout"),
	}
	ok := false
	defer func() {
		if !ok {
			hw.Close()
		}
	}()

	packDir := filepath.Join(rootDir, "packs")
	looseDir := filepath.Join(rootDir, "loose")
	dbPath := filepath.Join(rootDir, "refs.sqlite")
	for _, dir := range []string{packDir, looseDir, hw.checkoutDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	hw.db = db
	// Serialize SQLite connections so read-to-write transaction upgrades in
	// SQLRefStore.Update never race with SQLITE_BUSY.
	db.SetMaxOpenConns(1)

	hw.sqlRefs, err = newSQLRefStore(ctx, db, "acme/hybrid-service", format)
	if err != nil {
		return nil, err
	}

	hw.packStore, err = objpack.Open(ctx, packDir, format, objpack.DefaultOptions())
	if err != nil {
		return nil, err
	}

	looseOpts := objloose.DefaultOptions()
	looseOpts.CreateDir = true
	hw.looseStore, err = objloose.Open(ctx, looseDir, format, looseOpts)
	if err != nil {
		return nil, err
	}

	// Compose pack + loose object tiers: single-object writes (staging blobs)
	// land in looseStore while multi-object batches (clones/commits/trees) write
	// directly to packfiles.
	objs, err := multi.NewCompositeStore(
		format,
		multi.StaticTiers(multi.LocalTier(hw.packStore), multi.LocalTier(hw.looseStore)),
		multi.StoreOptions{
			WriteRouter:         multi.RouteByBatchSize(hw.looseStore, hw.packStore, 1),
			Deleter:             hw.looseStore,
			PrimaryCapabilities: hw.packStore,
		},
	)
	if err != nil {
		return nil, err
	}

	hw.repo, err = repository.NewContext(ctx, objs, hw.sqlRefs, repository.DefaultOptions())
	if err != nil {
		return nil, err
	}

	idx, err := idxmem.New(format, idxmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	hw.ws, err = wtfs.Open(ctx, hw.checkoutDir, wtfs.DefaultOptions())
	if err != nil {
		return nil, err
	}

	hw.wt, err = worktree.Open(hw.repo.Objects(), hw.repo.References(), hw.ws, idx)
	if err != nil {
		return nil, err
	}

	ok = true
	return hw, nil
}

func (hw *hybridWorkspace) Close() {
	if hw.ws != nil {
		_ = hw.ws.Close()
	}
	if hw.repo != nil {
		_ = hw.repo.Close()
	}
	if hw.packStore != nil {
		_ = hw.packStore.Close()
	}
	if hw.db != nil {
		_ = hw.db.Close()
	}
	if hw.rootDir != "" {
		_ = os.RemoveAll(hw.rootDir)
	}
}
