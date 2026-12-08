package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	porclog "github.com/greatliontech/git-go/porcelain/log"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
)

// bloblessInspector holds the pure-memory partial-clone stores and lazy
// promisor reader wired against a remote Smart HTTP repository.
type bloblessInspector struct {
	format        object.Format
	remoteURL     string
	dial          transport.DialOptions
	baseObjs      *objmem.Store
	promStore     *promisor.Store
	localRefs     *refmem.Store
	lazyReader    object.Reader
	hydratedBlobs atomic.Int64
}

func newBloblessInspector(format object.Format, remoteURL string) (*bloblessInspector, error) {
	httpCarrier, err := transport.NewHTTPCarrierFromSettings(
		transport.DefaultHTTPClientSettings(),
		transport.DefaultHTTPCarrierOptions(),
	)
	if err != nil {
		return nil, err
	}
	dial := transport.DefaultDialOptions()
	dial.UserInitiated = true
	dial.Carriers = transport.NewCarrierSet(
		transport.CarrierEntry{Name: "http", Carrier: httpCarrier},
	)

	baseObjs, err := objmem.New(format, objmem.DefaultOptions())
	if err != nil {
		return nil, err
	}
	// Wrap baseObjs with promisor provenance tracking so objects delivered from
	// a partial-clone fetch are recorded as promised and can be backfilled later.
	promStore := promisor.WrapStore(baseObjs)
	localRefs, err := refmem.New(format, refmem.DefaultOptions())
	if err != nil {
		return nil, err
	}

	insp := &bloblessInspector{
		format:    format,
		remoteURL: remoteURL,
		dial:      dial,
		baseObjs:  baseObjs,
		promStore: promStore,
		localRefs: localRefs,
	}

	// Wire on-demand blob hydration through remote.NewPromisorFetcher and count
	// how many missing blobs are fetched during subsequent inspection.
	pfOpts := remote.DefaultPromisorFetcherOptions()
	pfOpts.Format = format
	pfOpts.Objects = promStore
	pfOpts.Persister = promStore
	pfOpts.Promisor = promStore
	pfOpts.Dial = dial
	pfOpts.ConfiguredRemotes = []remote.Remote{{
		Name:      "origin",
		FetchURLs: []string{remoteURL},
		Promisor:  true,
	}}
	baseFetcher := remote.NewPromisorFetcher(pfOpts)
	countingFetcher := promisor.FetcherFunc(func(fCtx context.Context, ids ...object.ID) error {
		insp.hydratedBlobs.Add(int64(len(ids)))
		return baseFetcher.Fetch(fCtx, ids...)
	})
	insp.lazyReader = promisor.NewReader(promStore, countingFetcher)
	return insp, nil
}

// fetchBlobless downloads commits and trees with FilterSpec "blob:none" into an
// isolated FetchQuarantine, verifies quarantine isolation before promoting, and
// updates branch + HEAD in localRefs.
func (insp *bloblessInspector) fetchBlobless(
	ctx context.Context,
	branch reference.Name,
	expectedTipID object.ID,
) error {
	quar, err := transport.OpenFetchQuarantine(ctx, transport.OpenQuarantineOptions{
		Format:    insp.format,
		Objects:   insp.promStore,
		Persister: insp.promStore,
	})
	if err != nil {
		return err
	}
	defer func() { _ = quar.Discard() }()

	// UnpromotedDelivery keeps fetched objects inside quar so callers can verify
	// or inspect the pack before PromoteFetchQuarantine exposes them to baseObjs.
	fetchOpts := transport.DefaultFetchOptions()
	fetchOpts.Format = insp.format
	fetchOpts.Objects = insp.promStore
	fetchOpts.Quarantine = quar
	fetchOpts.Promisor = insp.promStore
	fetchOpts.WantRefs = []reference.Name{branch}
	fetchOpts.FilterSpec = "blob:none"
	fetchOpts.FromPromisor = true
	fetchOpts.UnpromotedDelivery = true

	fetchRes, err := transport.Fetch(ctx, insp.remoteURL, insp.dial, fetchOpts)
	if err != nil {
		return fmt.Errorf("blobless fetch: %w", err)
	}

	heldBeforePromote, err := insp.baseObjs.Has(ctx, expectedTipID)
	if err != nil {
		return err
	}
	if heldBeforePromote {
		return errors.New("expected tip commit to remain quarantined prior to PromoteFetchQuarantine")
	}

	promOpts := transport.DefaultPromoteQuarantineOptions()
	promOpts.Persister = insp.promStore
	promOpts.Promisor = insp.promStore
	if err := transport.PromoteFetchQuarantine(ctx, quar, promOpts, &fetchRes); err != nil {
		return fmt.Errorf("promote quarantine: %w", err)
	}

	if err := reference.Apply(ctx, insp.localRefs, reference.Update{
		Name: branch,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(fetchRes.WantedRefs[branch]),
	}); err != nil {
		return err
	}
	return reference.Apply(ctx, insp.localRefs, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		Old:     reference.ExpectNoRef(),
		New:     reference.SetSymbolic(branch),
		NoDeref: true,
	})
}

// verifyPromisedAbsent checks that none of the given blobs were downloaded
// locally and that each is recognized as promised. promisor.WithoutFetch(ctx)
// suppresses lazy backfill while checking provenance.
func (insp *bloblessInspector) verifyPromisedAbsent(ctx context.Context, ids []object.ID) error {
	for _, id := range ids {
		has, err := insp.baseObjs.Has(ctx, id)
		if err != nil {
			return err
		}
		if has {
			return fmt.Errorf("blob %s unexpectedly downloaded during blob:none fetch", id)
		}
		_, promised, err := promisor.IsPromised(promisor.WithoutFetch(ctx), insp.promStore, id)
		if err != nil {
			return err
		}
		if !promised {
			return fmt.Errorf("expected blob %s to be marked promised", id)
		}
	}
	return nil
}

// inspectFileHistory runs a path-pruned commit log with unified patches over
// lazyReader so only blobs belonging to filePath are backfilled from the remote.
func (insp *bloblessInspector) inspectFileHistory(
	ctx context.Context,
	rev string,
	filePath string,
) (porclog.Result, error) {
	logTarget, err := porclog.ForStores(insp.lazyReader, insp.localRefs, insp.format)
	if err != nil {
		return porclog.Result{}, err
	}
	logOpts := porclog.DefaultOptions()
	logOpts.Operands = []string{rev}
	logOpts.Pathspecs = []string{filePath}
	logOpts.GlobCompiler = wildmatch.Compiler()
	logOpts.IncludeTreeDiff = true
	logOpts.IncludePatch = true
	logOpts.Pipeline.Detection.Policy = diff.GitDetectionPolicy(diff.DefaultGitDetectionOptions())

	return porclog.Log(ctx, logTarget, logOpts)
}
