package file_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfgfile "github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestConcurrentReadersAndAtomicEditors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-file-read", "REQ-config-edit-guarantee", "REQ-config-lock-pid")

	dir := t.TempDir()
	cfgPath := writeTempConfigFile(t, dir, "config", "[counter]\n\tval = 0\n")
	key := config.MustNewKey("counter", "", "val")

	const (
		numWriters = 4
		writesEach = 10
		numReaders = 4
	)

	ctx := context.Background()
	var wg sync.WaitGroup
	stopReaders := make(chan struct{})
	errCh := make(chan error, numWriters+numReaders)

	for r := range numReaders {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				src, found, err := cfgfile.Load(ctx, cfgPath, config.ScopeLocal, false)
				if err != nil {
					errCh <- fmt.Errorf("reader %d LoadFile: %w", readerID, err)
					return
				}
				if !found || len(src.Entries) == 0 {
					errCh <- fmt.Errorf("reader %d saw empty/missing file: found=%v entries=%d", readerID, found, len(src.Entries))
					return
				}
			}
		}(r)
	}

	var writeWG sync.WaitGroup
	for w := range numWriters {
		writeWG.Add(1)
		go func(writerID int) {
			defer writeWG.Done()
			for i := range writesEach {
				_, err := cfgfile.EditFile(ctx, cfgPath, cfgfile.EditOptions{
					WaitBound:   5 * time.Second,
					LockfilePID: true,
					PID:         1000 + writerID,
				}, config.EditOp{
					Kind:  config.EditSet,
					Key:   key,
					Value: fmt.Sprintf("w%d-%d", writerID, i),
				})
				if err != nil {
					errCh <- fmt.Errorf("writer %d iter %d: %w", writerID, i, err)
					return
				}
			}
		}(w)
	}

	writeWG.Wait()
	close(stopReaders)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	if _, stErr := os.Lstat(cfgfile.PIDCompanionLockPath(cfgPath)); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("companion ~pid.lock left behind after concurrent edits: %v", stErr)
	}

	src, found, err := cfgfile.Load(ctx, filepath.Clean(cfgPath), config.ScopeLocal, false)
	if err != nil || !found || len(src.Entries) != 1 {
		t.Fatalf("final LoadFile: found=%v entries=%+v err=%v", found, src.Entries, err)
	}
}
