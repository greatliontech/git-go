package main

import (
	"context"
	"errors"
	"os"
	"sync/atomic"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/transport"
)

// newQuarantineOpener stages every incoming push pack in temporary files outside
// the main object store. Verdicts inspect the quarantined objects first; if any
// check rejects the push, Discard removes the temp files so zero objects ever
// become visible to repository readers.
func newQuarantineOpener(quarantineDir string, opened *atomic.Int32) transport.QuarantineOpener {
	return transport.QuarantineOpenerFunc(func(_ context.Context, _ object.Format) (transport.QuarantineSession, error) {
		opened.Add(1)

		rawPack, err := os.CreateTemp(quarantineDir, "quarantine-raw-*.pack")
		if err != nil {
			return transport.QuarantineSession{}, err
		}
		thinOut, err := os.CreateTemp(quarantineDir, "quarantine-fixed-*.pack")
		if err != nil {
			_ = rawPack.Close()
			_ = os.Remove(rawPack.Name())
			return transport.QuarantineSession{}, err
		}

		cleanup := func() error {
			e1 := rawPack.Close()
			e2 := thinOut.Close()
			e3 := os.Remove(rawPack.Name())
			e4 := os.Remove(thinOut.Name())
			if errors.Is(e3, os.ErrNotExist) {
				e3 = nil
			}
			if errors.Is(e4, os.ErrNotExist) {
				e4 = nil
			}
			return errors.Join(e1, e2, e3, e4)
		}

		return transport.QuarantineSession{
			Backing:       pack.NewFileBackingStorage(rawPack),
			FixedThinDest: thinOut,
			Discard:       cleanup,
		}, nil
	})
}
