package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"

	"github.com/greatliontech/git-go/lfs"
	lfsfs "github.com/greatliontech/git-go/stores/lfs/fs"
	gossh "golang.org/x/crypto/ssh"
)

// lfsStores bundles the server-side filesystem stores and client local caches
// created inside the demo's temporary directory.
type lfsStores struct {
	serverRoot     string
	payloads       *lfsfs.Store
	tusStore       *lfsfs.TusStore
	lockStore      *lfsfs.LockStore
	clientUpload   *lfsfs.Store
	clientDownload *lfsfs.Store
}

func openLFSStores(ctx context.Context, tmpRoot string) (*lfsStores, error) {
	serverRoot := filepath.Join(tmpRoot, "server-lfs")
	payloads, err := lfsfs.Open(ctx, serverRoot, lfsfs.DefaultOptions())
	if err != nil {
		return nil, err
	}
	tusStore, err := lfsfs.OpenTusStore(ctx, serverRoot, lfsfs.DefaultTusOptions())
	if err != nil {
		_ = payloads.Close()
		return nil, err
	}
	lockStore, err := lfsfs.OpenLockStore(ctx, serverRoot, lfsfs.DefaultLockOptions())
	if err != nil {
		_ = tusStore.Close()
		_ = payloads.Close()
		return nil, err
	}
	clientUpload, err := lfsfs.Open(ctx, filepath.Join(tmpRoot, "cli-upload"), lfsfs.DefaultOptions())
	if err != nil {
		_ = lockStore.Close()
		_ = tusStore.Close()
		_ = payloads.Close()
		return nil, err
	}
	clientDownload, err := lfsfs.Open(ctx, filepath.Join(tmpRoot, "cli-download"), lfsfs.DefaultOptions())
	if err != nil {
		_ = clientUpload.Close()
		_ = lockStore.Close()
		_ = tusStore.Close()
		_ = payloads.Close()
		return nil, err
	}
	return &lfsStores{
		serverRoot:     serverRoot,
		payloads:       payloads,
		tusStore:       tusStore,
		lockStore:      lockStore,
		clientUpload:   clientUpload,
		clientDownload: clientDownload,
	}, nil
}

func (s *lfsStores) Close() error {
	return errors.Join(
		s.clientDownload.Close(),
		s.clientUpload.Close(),
		s.lockStore.Close(),
		s.tusStore.Close(),
		s.payloads.Close(),
	)
}

func deterministicEd25519Signer(seedByte byte) (gossh.Signer, error) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seedByte}, ed25519.SeedSize))
	return gossh.NewSignerFromKey(priv)
}

func seedClientPayload(ctx context.Context, store *lfsfs.Store, data []byte) (lfs.PayloadPair, error) {
	pair, err := lfs.HashBytes(data)
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	putOpts := lfs.DefaultPutPayloadOptions()
	putOpts.Expected = pair
	if _, err := store.PutPayload(ctx, bytes.NewReader(data), putOpts); err != nil {
		return lfs.PayloadPair{}, err
	}
	return pair, nil
}

// seedAndTamperServerPayload writes a valid object into server storage, then flips
// one byte on disk at corruptOffset to simulate storage corruption mid-download.
func seedAndTamperServerPayload(
	ctx context.Context,
	stores *lfsStores,
	repoID lfs.RepositoryID,
	uploader lfs.PrincipalID,
	data []byte,
	corruptOffset int,
) (lfs.PayloadPair, error) {
	pair, err := lfs.HashBytes(data)
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	putOpts := lfs.DefaultPutPayloadOptions()
	putOpts.Expected = pair
	putOpts.Repo = repoID
	putOpts.Uploader = uploader
	putOpts.RecordAvailability = true
	if _, err := stores.payloads.PutPayload(ctx, bytes.NewReader(data), putOpts); err != nil {
		return lfs.PayloadPair{}, err
	}

	relPath, err := lfsfs.ObjectRelPath(pair.OID)
	if err != nil {
		return lfs.PayloadPair{}, err
	}
	diskPath := filepath.Join(stores.serverRoot, filepath.FromSlash(relPath))
	tampered := bytes.Clone(data)
	tampered[corruptOffset] ^= 0xff
	if err := os.Chmod(diskPath, 0o644); err != nil {
		return lfs.PayloadPair{}, err
	}
	if err := os.WriteFile(diskPath, tampered, 0o644); err != nil {
		return lfs.PayloadPair{}, err
	}
	return pair, nil
}
