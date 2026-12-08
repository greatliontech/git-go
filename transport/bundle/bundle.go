package bundle

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"slices"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/revision"
)

// VerifyPrerequisites walks the object closure reachable from hdr.Prerequisites
// in objs (with promisor fetching suppressed and without excusing missing
// parents across shallow boundaries), returning [*PrerequisiteMissingError]
// carrying all missing object IDs if any prerequisite commit or reachable
// ancestor/tree/blob is absent.
func VerifyPrerequisites(ctx context.Context, objs object.Reader, hdr Header) ([]object.ID, error) {
	if ctx == nil {
		panic("transport/bundle: nil context.Context in VerifyPrerequisites is misuse")
	}
	if objs == nil {
		return nil, &InvalidBundleError{Field: "Objects", Reason: "nil object.Reader in VerifyPrerequisites"}
	}

	var storeFmt object.Format
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
		storeFmt = f.Format()
	}
	if storeFmt.Valid() {
		if hdr.Format.Valid() && hdr.Format != storeFmt {
			return nil, &object.FormatMismatchError{Expected: storeFmt, Actual: hdr.Format}
		}
		for _, p := range hdr.Prerequisites {
			if p.ID.IsSet() && p.ID.Format() != storeFmt {
				return nil, &object.FormatMismatchError{Expected: storeFmt, Actual: p.ID.Format(), ID: p.ID}
			}
		}
		for _, h := range hdr.Heads {
			if h.ID.IsSet() && h.ID.Format() != storeFmt {
				return nil, &object.FormatMismatchError{Expected: storeFmt, Actual: h.ID.Format(), ID: h.ID}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(hdr.Prerequisites) == 0 {
		return nil, nil
	}

	effFmt := hdr.Format
	if !effFmt.Valid() {
		effFmt = storeFmt
	}
	if !effFmt.Valid() && len(hdr.Prerequisites) > 0 {
		effFmt = hdr.Prerequisites[0].ID.Format()
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	visitedFull := make(map[object.ID]bool)
	visitedPromised := make(map[object.ID]bool)
	reachableSet := make(map[object.ID]bool)
	var reachable []object.ID
	var missing []object.ID

	type prereqFrame struct {
		id            object.ID
		allowPromised bool
	}
	stack := make([]prereqFrame, 0, len(hdr.Prerequisites))
	for i := len(hdr.Prerequisites) - 1; i >= 0; i-- {
		stack = append(stack, prereqFrame{id: hdr.Prerequisites[i].ID, allowPromised: false})
	}

	for len(stack) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return nil, err
		}
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		id := cur.id
		if !id.IsSet() || id.IsNull() || visitedFull[id] {
			continue
		}
		if cur.allowPromised && visitedPromised[id] {
			continue
		}
		if cur.allowPromised {
			visitedPromised[id] = true
		} else {
			visitedFull[id] = true
		}

		obj, err := objs.Object(noFetchCtx, id)
		if err != nil {
			if cur.allowPromised && errors.Is(err, promisor.ErrPromised) {
				continue
			}
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				missing = append(missing, id)
				continue
			}
			return nil, err
		}
		visitedFull[id] = true
		if !reachableSet[id] {
			reachableSet[id] = true
			reachable = append(reachable, id)
		}

		switch obj.Kind() {
		case object.KindCommit:
			// Parse raw commit wire headers directly so active shallow-boundary
			// decorators on objs never hide or excuse missing real commit parents.
			rawBytes, rErr := object.ReadAll(noFetchCtx, obj)
			if rErr != nil {
				return nil, rErr
			}
			hdrs, _, _, hErr := object.InspectHeaders(rawBytes)
			if hErr != nil {
				return nil, hErr
			}
			var treeID object.ID
			var parentIDs []object.ID
			for _, rh := range hdrs {
				switch rh.Name {
				case "tree":
					tid, pErr := object.ParseID(effFmt, rh.Value)
					if pErr != nil || tid.IsNull() {
						return nil, &object.MalformedObjectError{ID: id, Field: "tree"}
					}
					treeID = tid
				case "parent":
					pid, pErr := object.ParseID(effFmt, rh.Value)
					if pErr != nil || pid.IsNull() {
						return nil, &object.MalformedObjectError{ID: id, Field: "parent"}
					}
					parentIDs = append(parentIDs, pid)
				}
			}
			if !treeID.IsSet() {
				return nil, &object.MalformedObjectError{ID: id, Field: "tree"}
			}
			for i := len(parentIDs) - 1; i >= 0; i-- {
				stack = append(stack, prereqFrame{id: parentIDs[i], allowPromised: false})
			}
			stack = append(stack, prereqFrame{id: treeID, allowPromised: true})

		case object.KindTree:
			tr, ok := obj.(object.Tree)
			if !ok {
				wrapped, wErr := object.NewLazyObject(id, object.KindTree, obj, objs)
				if wErr != nil {
					return nil, wErr
				}
				tr = wrapped.(object.Tree)
			}
			entries, eErr := tr.Entries(noFetchCtx)
			if eErr != nil {
				return nil, eErr
			}
			for i := len(entries) - 1; i >= 0; i-- {
				ent := entries[i]
				if ent.Mode() == object.ModeGitlink {
					continue
				}
				stack = append(stack, prereqFrame{id: ent.TargetID(), allowPromised: true})
			}

		case object.KindTag:
			tg, ok := obj.(object.Tag)
			if !ok {
				wrapped, wErr := object.NewLazyObject(id, object.KindTag, obj, objs)
				if wErr != nil {
					return nil, wErr
				}
				tg = wrapped.(object.Tag)
			}
			target, tErr := tg.Target(noFetchCtx)
			if tErr != nil {
				return nil, tErr
			}
			stack = append(stack, prereqFrame{id: target.ID(), allowPromised: false})
		}
	}

	if len(missing) > 0 {
		return nil, &PrerequisiteMissingError{
			MissingIDs: cloneMissingIDs(missing),
			Reason:     "receiver lacks prerequisite commit or reachable ancestor history",
		}
	}
	object.SortIDs(reachable)
	return reachable, nil
}

// UnbundleOptions configures [Unbundle] using plain scalar fields paired with
// [DefaultUnbundleOptions].
type UnbundleOptions struct {
	Format              object.Format
	HeaderBounds        HeaderBounds
	Objects             object.Reader
	Store               object.Persister
	Publisher           pack.IndexedPackPublisher
	PublishOptions      pack.PublishOptions
	Validator           object.Validator
	FixThin             bool
	FixedThinDest       pack.RandomAccessStorage
	Backing             pack.BackingStorage
	MaxPackBytes        uint64
	MaxWholeObjectBytes uint64
	MaxDeltaResultBytes uint64
	MaxDeltaChainDepth  uint64
	MaxWorkspaceBytes   uint64
}

// DefaultUnbundleOptions returns standard [UnbundleOptions] with
// [DefaultHeaderBounds] and finite pack receipt bounds.
func DefaultUnbundleOptions() UnbundleOptions {
	return UnbundleOptions{
		HeaderBounds:        DefaultHeaderBounds(),
		MaxPackBytes:        2 << 30,
		MaxWholeObjectBytes: 512 << 20,
		MaxDeltaResultBytes: 512 << 20,
		MaxDeltaChainDepth:  500,
		MaxWorkspaceBytes:   512 << 20,
	}
}

// UnbundleResult holds the parsed [Header], pack receipt metadata, optional
// published packfile name, and promised-object filter declaration produced by
// [Unbundle].
type UnbundleResult struct {
	Header            Header
	Pack              pack.IngestResult
	PublishedPackName string
	FilterSpec        string
	MarkPromisor      bool
	ReachableBases    []object.ID
}

// Unbundle reads a bundle's header from r, verifies store format compatibility
// and prerequisite reachability in opts.Objects, and ingests its single pack
// into opts.Store (admitting external delta bases reachable from its
// prerequisites and rejecting trailing bytes after the pack trailer).
func Unbundle(ctx context.Context, r io.Reader, opts UnbundleOptions) (UnbundleResult, error) {
	if ctx == nil {
		panic("transport/bundle: nil context.Context in Unbundle is misuse")
	}
	if r == nil {
		panic("transport/bundle: nil io.Reader in Unbundle is misuse")
	}

	var expectedFmt object.Format
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return UnbundleResult{}, &object.InvalidIDError{Format: opts.Format}
		}
		expectedFmt = opts.Format
	}
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() {
			if expectedFmt.Valid() && expectedFmt != f.Format() {
				return UnbundleResult{}, &object.FormatMismatchError{Expected: expectedFmt, Actual: f.Format()}
			}
			expectedFmt = f.Format()
		}
	}
	if opts.Store != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Store); ok && f.Format().Valid() {
			if expectedFmt.Valid() && expectedFmt != f.Format() {
				return UnbundleResult{}, &object.FormatMismatchError{Expected: expectedFmt, Actual: f.Format()}
			}
			expectedFmt = f.Format()
		}
	}
	if opts.Publisher != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Publisher); ok && f.Format().Valid() {
			if expectedFmt.Valid() && expectedFmt != f.Format() {
				return UnbundleResult{}, &object.FormatMismatchError{Expected: expectedFmt, Actual: f.Format()}
			}
			expectedFmt = f.Format()
		}
	}
	if err := ValidateHeaderBounds(opts.HeaderBounds); err != nil {
		return UnbundleResult{}, err
	}
	if opts.Store == nil && opts.Publisher == nil {
		return UnbundleResult{}, &InvalidBundleError{Field: "Store", Reason: "Unbundle requires non-nil Store (object.Persister) or Publisher (pack.IndexedPackPublisher)"}
	}
	if err := ctx.Err(); err != nil {
		return UnbundleResult{}, err
	}

	hdr, err := ReadHeader(ctx, r, ReadHeaderOptions{
		ExpectedFormat: expectedFmt,
		Bounds:         opts.HeaderBounds,
	})
	if err != nil {
		return UnbundleResult{}, err
	}

	var reachableBases []object.ID
	if len(hdr.Prerequisites) > 0 {
		if opts.Objects == nil {
			missing := make([]object.ID, 0, len(hdr.Prerequisites))
			for _, p := range hdr.Prerequisites {
				missing = append(missing, p.ID)
			}
			return UnbundleResult{Header: hdr}, &PrerequisiteMissingError{
				MissingIDs: cloneMissingIDs(missing),
				Reason:     "bundle declares prerequisites but no receiving object.Reader was supplied",
			}
		}
		reachableBases, err = VerifyPrerequisites(ctx, opts.Objects, hdr)
		if err != nil {
			return UnbundleResult{Header: hdr}, err
		}
	}

	allowedBaseSet := make(map[object.ID]bool, len(reachableBases))
	for _, id := range reachableBases {
		allowedBaseSet[id] = true
	}

	var baseAdmitter pack.BaseAdmitter
	var baseSource object.Reader
	if len(hdr.Prerequisites) > 0 && opts.Objects != nil {
		baseSource = opts.Objects
		baseAdmitter = pack.BaseAdmitterFunc(func(_ context.Context, baseID object.ID) (bool, error) {
			return allowedBaseSet[baseID], nil
		})
	}

	// Enforce literal 0 == admit none on MaxPackBytes!
	if opts.MaxPackBytes == 0 {
		var probe [1]byte
		n, _ := r.Read(probe[:])
		return UnbundleResult{Header: hdr}, &CarrierFailureError{
			Phase:    "pack",
			Bound:    "MaxPackBytes",
			Limit:    0,
			Observed: int64(n),
			Offset:   hdr.HeaderBytes,
		}
	}

	var staged *deferredBundlePersister
	var ingestStore object.Persister
	fixThin := opts.FixThin
	var packStartOff int64
	var seekablePack io.ReadSeeker

	if opts.Publisher != nil {
		if opts.FixedThinDest != nil {
			fixThin = true
		} else if rs, ok := r.(io.ReadSeeker); ok && len(hdr.Prerequisites) == 0 && !opts.FixThin {
			if off, sErr := rs.Seek(0, io.SeekCurrent); sErr == nil {
				seekablePack = rs
				packStartOff = off
			} else {
				fixThin = true
			}
		} else {
			fixThin = true
		}
	} else if opts.Store != nil {
		staged = &deferredBundlePersister{format: hdr.Format}
		ingestStore = staged
	}

	truncateScratch := func() {
		if opts.FixedThinDest != nil {
			_ = opts.FixedThinDest.Truncate(0)
		}
	}

	ingestRes, iErr := pack.Ingest(ctx, hdr.Format, r, pack.IngestOptions{
		Store:                 ingestStore,
		BaseSource:            baseSource,
		AllowThin:             len(hdr.Prerequisites) > 0,
		ExternalBaseAdmission: baseAdmitter,
		RecordEntries:         true,
		FixThin:               fixThin,
		FixedThinDest:         opts.FixedThinDest,
		Backing:               opts.Backing,
		Policy:                opts.Validator,
		MaxInputBytes:         opts.MaxPackBytes,
		MaxWholeObjectBytes:   opts.MaxWholeObjectBytes,
		MaxDeltaResultBytes:   opts.MaxDeltaResultBytes,
		MaxDeltaChainDepth:    opts.MaxDeltaChainDepth,
		MaxWorkspaceBytes:     opts.MaxWorkspaceBytes,
	})
	if iErr != nil {
		truncateScratch()
		return UnbundleResult{Header: hdr}, iErr
	}

	// A bundle must contain a single pack after the blank line; verify EOF
	// before publishing the pack or committing staged objects.
	var trailing [1]byte
	if n, tErr := r.Read(trailing[:]); n > 0 {
		truncateScratch()
		return UnbundleResult{Header: hdr}, &InvalidBundleError{
			Offset: hdr.HeaderBytes + int64(ingestRes.ConsumedBytes),
			Field:  "pack",
			Reason: "unexpected trailing bytes after bundle pack trailer",
		}
	} else if tErr != nil && !errors.Is(tErr, io.EOF) {
		truncateScratch()
		return UnbundleResult{Header: hdr}, &CarrierFailureError{
			Phase:  "pack",
			Offset: hdr.HeaderBytes + int64(ingestRes.ConsumedBytes),
			Reason: "error checking EOF after bundle pack trailer",
			Cause:  tErr,
		}
	}

	var publishedPackName string
	if opts.Publisher != nil && len(ingestRes.Entries) > 0 {
		defer truncateScratch()
		idxEntries := pack.IndexEntriesFromReceived(ingestRes.Entries)
		pubOpts := opts.PublishOptions
		if hdr.FilterSpec != "" {
			pubOpts.Promisor = true
		}
		streamPub, hasStreamPub := object.UnwrapAs[pack.PackStreamPublisher](opts.Publisher)
		switch {
		case opts.FixedThinDest != nil && ingestRes.FixedThinSize > 0:
			if ingestRes.FixedThinSize > math.MaxInt64 {
				return UnbundleResult{Header: hdr}, &CarrierFailureError{
					Phase:  "Unbundle",
					Reason: "completed pack size overflows int64",
				}
			}
			secR := io.NewSectionReader(opts.FixedThinDest, 0, int64(ingestRes.FixedThinSize))
			if hasStreamPub {
				pName, pErr := streamPub.PublishPackStream(ctx, secR, idxEntries, ingestRes.PackChecksum, pubOpts)
				if pErr != nil {
					return UnbundleResult{Header: hdr}, pErr
				}
				publishedPackName = pName
			} else {
				rawPack, rErr := io.ReadAll(secR)
				if rErr != nil {
					return UnbundleResult{Header: hdr}, rErr
				}
				pName, pErr := opts.Publisher.PublishPack(ctx, rawPack, idxEntries, ingestRes.PackChecksum, pubOpts)
				if pErr != nil {
					return UnbundleResult{Header: hdr}, pErr
				}
				publishedPackName = pName
			}
		case seekablePack != nil:
			if _, sErr := seekablePack.Seek(packStartOff, io.SeekStart); sErr != nil {
				return UnbundleResult{Header: hdr}, sErr
			}
			limR := io.LimitReader(seekablePack, int64(ingestRes.ConsumedBytes))
			if hasStreamPub {
				pName, pErr := streamPub.PublishPackStream(ctx, limR, idxEntries, ingestRes.PackChecksum, pubOpts)
				if pErr != nil {
					return UnbundleResult{Header: hdr}, pErr
				}
				publishedPackName = pName
			} else {
				rawPack, rErr := io.ReadAll(limR)
				if rErr != nil {
					return UnbundleResult{Header: hdr}, rErr
				}
				pName, pErr := opts.Publisher.PublishPack(ctx, rawPack, idxEntries, ingestRes.PackChecksum, pubOpts)
				if pErr != nil {
					return UnbundleResult{Header: hdr}, pErr
				}
				publishedPackName = pName
			}
		default:
			if hasStreamPub {
				pName, pErr := streamPub.PublishPackStream(ctx, bytes.NewReader(ingestRes.FixedThinPack), idxEntries, ingestRes.PackChecksum, pubOpts)
				if pErr != nil {
					return UnbundleResult{Header: hdr}, pErr
				}
				publishedPackName = pName
			} else {
				pName, pErr := opts.Publisher.PublishPack(ctx, ingestRes.FixedThinPack, idxEntries, ingestRes.PackChecksum, pubOpts)
				if pErr != nil {
					return UnbundleResult{Header: hdr}, pErr
				}
				publishedPackName = pName
			}
		}
	} else {
		truncateScratch()
		if staged != nil && len(staged.objs) > 0 {
			if pErr := opts.Store.Persist(ctx, staged.objs...); pErr != nil {
				return UnbundleResult{Header: hdr}, pErr
			}
		}
	}

	return UnbundleResult{
		Header:            hdr,
		Pack:              *ingestRes,
		PublishedPackName: publishedPackName,
		FilterSpec:        hdr.FilterSpec,
		MarkPromisor:      hdr.FilterSpec != "",
		ReachableBases:    reachableBases,
	}, nil
}

type deferredBundlePersister struct {
	format object.Format
	objs   []object.Object
}

func (p *deferredBundlePersister) Format() object.Format { return p.format }

func (p *deferredBundlePersister) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.objs = append(p.objs, objs...)
	return nil
}

// WriteOptions configures [OpenWriteStream] and [WriteBundle] using plain
// scalar fields paired with [DefaultWriteOptions].
//
// Callers may either supply a pre-encoded verified pack via PackReader OR
// supply Objects (and optional PackWriteOptions) so the pack closure of
// Header.Heads minus Header.Prerequisites (filtered solely by
// Header.FilterSpec) is computed and streamed directly.
type WriteOptions struct {
	Header                  Header
	ExpectedFormat          object.Format
	Objects                 object.Reader
	PackReader              io.Reader
	PackWriteOptions        pack.WriteOptions
	BlobResolver            revision.BlobExpressionResolver
	SparsePatternParser     pattern.PathPatternParser
	GraphAccelerator        revision.GraphAccelerator
	ReachabilityAccelerator revision.ObjectReachabilityAccelerator
}

// DefaultWriteOptions returns [WriteOptions] initialized with
// [pack.DefaultWriteOptions] (`AllowThin: true`, `AllowOFSDelta: true`).
func DefaultWriteOptions() WriteOptions {
	pw := pack.DefaultWriteOptions()
	pw.AllowThin = true
	pw.AllowOFSDelta = true
	return WriteOptions{
		PackWriteOptions: pw,
	}
}

// WriteStream is a forward-only [io.ReadCloser] yielding a complete v2 or v3
// bundle stream (header + single pack), reporting Completed == true only after
// the pack's trailer checksum has been delivered.
type WriteStream struct {
	hdr        Header
	format     object.Format
	hdrBuf     *bytes.Reader
	packRC     io.ReadCloser
	hasher     *object.RawHasher
	verifyRaw  bool
	packBytes  uint64
	headerSize int64
	totalRead  int64
	packSum    object.ID
	completed  bool
	closed     bool
	tailWindow []byte
	failedErr  error
}

// Header returns the normalized [Header] emitted at the start of the stream.
func (s *WriteStream) Header() Header {
	if s == nil {
		return Header{}
	}
	return s.hdr
}

// Completed reports whether the complete header and verified pack trailer have
// been delivered to EOF.
func (s *WriteStream) Completed() bool {
	return s != nil && s.completed && s.failedErr == nil
}

// PackChecksum returns the pack trailer checksum once [WriteStream.Completed]
// is true.
func (s *WriteStream) PackChecksum() object.ID {
	if s == nil {
		return object.ID{}
	}
	return s.packSum
}

// BytesEmitted returns total bytes read from s so far.
func (s *WriteStream) BytesEmitted() int64 {
	if s == nil {
		return 0
	}
	return s.totalRead
}

// Read streams the bundle header followed by the pack bytes.
func (s *WriteStream) Read(p []byte) (int, error) {
	if s == nil || s.closed {
		return 0, io.ErrClosedPipe
	}
	if s.failedErr != nil {
		return 0, s.failedErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.hdrBuf.Len() > 0 {
		n, err := s.hdrBuf.Read(p)
		s.totalRead += int64(n)
		if err == io.EOF {
			err = nil
		}
		return n, err
	}
	if s.completed {
		return 0, io.EOF
	}

	n, err := s.packRC.Read(p)
	if n > 0 {
		s.totalRead += int64(n)
		s.packBytes += uint64(n)
		if s.verifyRaw {
			rawLen := s.format.RawSize()
			combined := append(s.tailWindow, p[:n]...)
			if len(combined) > rawLen {
				toHash := combined[:len(combined)-rawLen]
				_, _ = s.hasher.Write(toHash)
				s.tailWindow = slices.Clone(combined[len(combined)-rawLen:])
			} else {
				s.tailWindow = slices.Clone(combined)
			}
		}
	}
	if err == io.EOF {
		if s.verifyRaw {
			minPackLen := uint64(pack.HeaderSize + s.format.RawSize())
			if s.packBytes < minPackLen || len(s.tailWindow) != s.format.RawSize() {
				s.failedErr = &InvalidBundleError{
					Offset: s.headerSize + int64(s.packBytes),
					Field:  "pack",
					Reason: "supplied PackReader shorter than pack header + trailer",
				}
				return n, s.failedErr
			}
			wantSum, _ := s.hasher.SumID()
			gotSum, idErr := object.IDFromRawBytes(s.format, s.tailWindow)
			if idErr != nil || wantSum != gotSum {
				s.failedErr = &InvalidBundleError{
					Offset: s.headerSize + int64(s.packBytes),
					Field:  "pack",
					Reason: "supplied PackReader trailer checksum mismatch",
				}
				return n, s.failedErr
			}
			s.packSum = gotSum
		} else if wps, ok := s.packRC.(pack.WrittenPackStream); ok {
			s.packSum = wps.PackChecksum()
		}
		s.completed = true
		return n, io.EOF
	}
	if err != nil {
		s.failedErr = err
		return n, err
	}
	return n, nil
}

// Close releases the underlying pack stream.
func (s *WriteStream) Close() error {
	if s == nil || s.closed {
		return nil
	}
	s.closed = true
	if s.packRC != nil {
		return s.packRC.Close()
	}
	return nil
}

// OpenWriteStream validates opts (enforcing format-mismatch precedence over
// invalid-bundle checks before cancellation or object walks) and returns a
// forward-only [*WriteStream].
func OpenWriteStream(ctx context.Context, opts WriteOptions) (*WriteStream, error) {
	if ctx == nil {
		panic("transport/bundle: nil context.Context in OpenWriteStream is misuse")
	}

	expectedFmt := opts.ExpectedFormat
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() {
			if expectedFmt.Valid() && expectedFmt != f.Format() {
				return nil, &object.FormatMismatchError{Expected: expectedFmt, Actual: f.Format()}
			}
			expectedFmt = f.Format()
		}
	}

	// 1. Validate header & format-mismatch BEFORE cancellation or pack generation!
	effVer, effFmt, err := ValidateHeaderForWrite(opts.Header, expectedFmt)
	if err != nil {
		return nil, err
	}
	if (opts.Objects == nil && opts.PackReader == nil) || (opts.Objects != nil && opts.PackReader != nil) {
		return nil, &InvalidBundleError{
			Field:  "Objects/PackReader",
			Reason: "exactly one of Objects or PackReader must be supplied",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	normHdr := opts.Header
	normHdr.Version = effVer
	normHdr.Format = effFmt

	var parsedFilter revision.ObjectFilter
	if opts.PackReader == nil && normHdr.FilterSpec != "" {
		pOpts := revision.DefaultParseFilterOptions()
		pOpts.BlobResolver = opts.BlobResolver
		var fErr error
		parsedFilter, fErr = revision.ParseFilterSpec(ctx, effFmt, normHdr.FilterSpec, pOpts)
		if fErr != nil {
			return nil, &InvalidBundleError{
				Field:  "FilterSpec",
				Value:  normHdr.FilterSpec,
				Reason: fErr.Error(),
				Cause:  fErr,
			}
		}
	}

	var hdrBytes bytes.Buffer
	if _, err := WriteHeader(ctx, &hdrBytes, normHdr, effFmt); err != nil {
		return nil, err
	}
	normHdr.HeaderBytes = int64(hdrBytes.Len())

	var (
		packRC    io.ReadCloser
		hasher    *object.RawHasher
		verifyRaw bool
	)

	if opts.PackReader != nil {
		// Verify magic "PACK" + version 2/3 up front before yielding stream!
		var hdrPeek [pack.HeaderSize]byte
		if _, err := io.ReadFull(opts.PackReader, hdrPeek[:]); err != nil {
			return nil, &InvalidBundleError{
				Offset: normHdr.HeaderBytes,
				Field:  "pack",
				Reason: "supplied PackReader missing valid 12-byte PACK header",
				Cause:  err,
			}
		}
		if string(hdrPeek[:4]) != "PACK" {
			return nil, &InvalidBundleError{
				Offset: normHdr.HeaderBytes,
				Field:  "pack",
				Reason: "supplied PackReader does not start with 'PACK' signature",
			}
		}
		hasher, _ = object.NewRawHasher(effFmt)
		var rc io.ReadCloser
		if c, ok := opts.PackReader.(io.ReadCloser); ok {
			rc = &chainedReadCloser{r: io.MultiReader(bytes.NewReader(hdrPeek[:]), c), closer: c}
		} else {
			rc = io.NopCloser(io.MultiReader(bytes.NewReader(hdrPeek[:]), opts.PackReader))
		}
		packRC = rc
		verifyRaw = true
	} else {
		selectedIDs, receiverHas, pathHints, wErr := collectBundleObjectSet(
			ctx,
			opts.Objects,
			normHdr,
			parsedFilter,
			opts.SparsePatternParser,
			opts.GraphAccelerator,
			opts.ReachabilityAccelerator,
		)
		if wErr != nil {
			return nil, wErr
		}
		pwOpts := opts.PackWriteOptions
		pwOpts.MaxPackSize = 0
		if len(normHdr.Prerequisites) == 0 {
			// thin-pack delta bases are allowed ONLY when prerequisites are declared!
			pwOpts.AllowThin = false
			pwOpts.ReceiverHasIDs = nil
		} else if len(receiverHas) > 0 {
			mergedHas := make([]object.ID, 0, len(pwOpts.ReceiverHasIDs)+len(receiverHas))
			mergedHas = append(mergedHas, pwOpts.ReceiverHasIDs...)
			mergedHas = append(mergedHas, receiverHas...)
			pwOpts.ReceiverHasIDs = object.NormalizeIDSet(mergedHas)
		}
		if len(pathHints) > 0 && pwOpts.PathHints == nil {
			pwOpts.PathHints = pathHints
		}
		rc, oErr := pack.OpenWriter(ctx, opts.Objects, selectedIDs, pwOpts)
		if oErr != nil {
			return nil, oErr
		}
		packRC = rc
	}

	return &WriteStream{
		hdr:        normHdr,
		format:     effFmt,
		hdrBuf:     bytes.NewReader(hdrBytes.Bytes()),
		packRC:     packRC,
		hasher:     hasher,
		verifyRaw:  verifyRaw,
		headerSize: normHdr.HeaderBytes,
	}, nil
}

type chainedReadCloser struct {
	r      io.Reader
	closer io.Closer
}

func (c *chainedReadCloser) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *chainedReadCloser) Close() error               { return c.closer.Close() }

type bundleGraphAccelReader struct {
	object.Reader
	accel revision.GraphAccelerator
}

func (a bundleGraphAccelReader) UnwrapStore() object.Reader { return a.Reader }

func (a bundleGraphAccelReader) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	return a.accel.CommitterTime(ctx, id)
}

func (a bundleGraphAccelReader) CommitGeneration(ctx context.Context, id object.ID) (uint32, uint64, bool, error) {
	return a.accel.CommitGeneration(ctx, id)
}

func (a bundleGraphAccelReader) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	return a.accel.MayContainChangedPath(ctx, id, path)
}

func collectBundleObjectSet(
	ctx context.Context,
	objs object.Reader,
	hdr Header,
	filter revision.ObjectFilter,
	sparseParser pattern.PathPatternParser,
	graphAccel revision.GraphAccelerator,
	reachAccel revision.ObjectReachabilityAccelerator,
) (selectedIDs []object.ID, receiverHas []object.ID, pathHints map[object.ID]string, err error) {
	noFetchCtx := promisor.WithoutFetch(ctx)
	walkObjs := objs
	if graphAccel != nil {
		walkObjs = bundleGraphAccelReader{Reader: objs, accel: graphAccel}
	}
	var starts []object.Commit
	var stops []object.Commit
	var explicitRoots []revision.ExplicitRoot
	var prereqObjs []object.Object

	for _, p := range hdr.Prerequisites {
		o, oErr := objs.Object(noFetchCtx, p.ID)
		if oErr != nil {
			return nil, nil, nil, oErr
		}
		prereqObjs = append(prereqObjs, o)
		cm, cErr := peelToCommitForBundle(noFetchCtx, objs, o)
		if cErr != nil {
			return nil, nil, nil, cErr
		}
		if cm != nil {
			stops = append(stops, cm)
		} else {
			explicitRoots = append(explicitRoots, revision.ExplicitIDRoot(o.ID()).WithExcluded(true))
		}
	}

	for _, h := range hdr.Heads {
		o, oErr := objs.Object(noFetchCtx, h.ID)
		if oErr != nil {
			return nil, nil, nil, oErr
		}
		switch o.Kind() {
		case object.KindCommit:
			cm, cErr := peelToCommitForBundle(noFetchCtx, objs, o)
			if cErr != nil {
				return nil, nil, nil, cErr
			}
			starts = append(starts, cm)
		case object.KindTag:
			explicitRoots = append(explicitRoots, revision.ExplicitObjectRoot(o))
			if cm, cErr := peelToCommitForBundle(noFetchCtx, objs, o); cErr == nil && cm != nil {
				starts = append(starts, cm)
			} else {
				cur := o
				for cur.Kind() == object.KindTag {
					tg, ok := cur.(object.Tag)
					if !ok {
						wrapped, _ := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
						tg = wrapped.(object.Tag)
					}
					tgt, tErr := tg.Target(noFetchCtx)
					if tErr != nil {
						return nil, nil, nil, tErr
					}
					nxt, nErr := objs.Object(noFetchCtx, tgt.ID())
					if nErr != nil {
						return nil, nil, nil, nErr
					}
					explicitRoots = append(explicitRoots, revision.ExplicitObjectRoot(nxt))
					cur = nxt
				}
			}
		case object.KindTree, object.KindBlob:
			explicitRoots = append(explicitRoots, revision.ExplicitObjectRoot(o))
		}
	}

	var collected []object.ID
	seen := make(map[object.ID]bool)
	hints := make(map[object.ID]string)
	_, wErr := revision.WalkObjects(noFetchCtx, walkObjs, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   starts,
			Excludes: stops,
			Options: revision.WalkOptions{
				Order: revision.OrderDefault,
			},
		},
		Roots: explicitRoots,
		Options: revision.ObjectWalkOptions{
			Filter:              filter,
			Exclusion:           revision.ExclusionPlain,
			PathMode:            revision.ObjectPathsOptional,
			SparsePatternParser: sparseParser,
			Accelerator:         reachAccel,
		},
	}, func(oe revision.ObjectWalkEntry) error {
		if !seen[oe.ID] {
			seen[oe.ID] = true
			collected = append(collected, oe.ID)
			if oe.HasPath && oe.Path != "" {
				hints[oe.ID] = oe.Path
			}
		}
		return nil
	})
	if wErr != nil {
		return nil, nil, nil, wErr
	}

	if len(prereqObjs) > 0 {
		var hasRoots []revision.ExplicitRoot
		for _, po := range prereqObjs {
			if po.Kind() != object.KindCommit {
				hasRoots = append(hasRoots, revision.ExplicitObjectRoot(po))
			}
		}
		hasSet := make(map[object.ID]bool)
		_, hErr := revision.WalkObjects(noFetchCtx, walkObjs, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts: stops,
				Options: revision.WalkOptions{
					Order: revision.OrderDefault,
				},
			},
			Roots: hasRoots,
			Options: revision.ObjectWalkOptions{
				MissingPolicy: revision.MissingOmit,
				PathMode:      revision.ObjectPathsNone,
				Accelerator:   reachAccel,
			},
		}, func(oe revision.ObjectWalkEntry) error {
			if !hasSet[oe.ID] {
				hasSet[oe.ID] = true
				receiverHas = append(receiverHas, oe.ID)
			}
			return nil
		})
		if hErr != nil {
			return nil, nil, nil, hErr
		}
	}

	return collected, object.NormalizeIDSet(receiverHas), hints, nil
}

func peelToCommitForBundle(ctx context.Context, objs object.Reader, o object.Object) (object.Commit, error) {
	cur := o
	visited := map[object.ID]bool{cur.ID(): true}
	for cur != nil {
		switch cur.Kind() {
		case object.KindCommit:
			if cm, ok := cur.(object.Commit); ok {
				return cm, nil
			}
			wrapped, err := object.NewLazyObject(cur.ID(), object.KindCommit, cur, objs)
			if err != nil {
				return nil, err
			}
			return wrapped.(object.Commit), nil
		case object.KindTag:
			tg, ok := cur.(object.Tag)
			if !ok {
				wrapped, err := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
				if err != nil {
					return nil, err
				}
				tg = wrapped.(object.Tag)
			}
			tgt, err := tg.Target(ctx)
			if err != nil {
				return nil, err
			}
			if visited[tgt.ID()] {
				return nil, &object.MalformedObjectError{ID: cur.ID(), Field: "object", Detail: "cyclic tag chain"}
			}
			visited[tgt.ID()] = true
			nxt, err := objs.Object(ctx, tgt.ID())
			if err != nil {
				return nil, err
			}
			cur = nxt
		default:
			return nil, nil
		}
	}
	return nil, nil
}

// WriteResult reports the completed header, pack checksum, and total bytes
// written by [WriteBundle].
type WriteResult struct {
	Header       Header
	PackChecksum object.ID
	BytesWritten int64
}

// WriteBundle writes a complete v2 or v3 bundle to w, returning success only
// after the pack trailer checksum has been delivered.
func WriteBundle(ctx context.Context, w io.Writer, opts WriteOptions) (WriteResult, error) {
	if ctx == nil {
		panic("transport/bundle: nil context.Context in WriteBundle is misuse")
	}
	if w == nil {
		panic("transport/bundle: nil io.Writer in WriteBundle is misuse")
	}
	stream, err := OpenWriteStream(ctx, opts)
	if err != nil {
		return WriteResult{}, err
	}
	defer func() { _ = stream.Close() }()

	written, cErr := io.Copy(w, stream)
	if cErr != nil {
		if ctx.Err() != nil && (errors.Is(cErr, context.Canceled) || errors.Is(cErr, context.DeadlineExceeded)) {
			return WriteResult{Header: stream.Header(), BytesWritten: written}, ctx.Err()
		}
		if errors.Is(cErr, ErrInvalidBundle) {
			return WriteResult{Header: stream.Header(), BytesWritten: written}, cErr
		}
		return WriteResult{Header: stream.Header(), BytesWritten: written}, &CarrierFailureError{
			Phase:  "write",
			Offset: written,
			Reason: "failed writing bundle stream",
			Cause:  cErr,
		}
	}
	if !stream.Completed() {
		return WriteResult{Header: stream.Header(), BytesWritten: written}, &InvalidBundleError{
			Offset: written,
			Field:  "pack",
			Reason: "bundle stream ended before pack trailer was delivered",
		}
	}
	return WriteResult{
		Header:       stream.Header(),
		PackChecksum: stream.PackChecksum(),
		BytesWritten: written,
	}, nil
}

// RefusePush returns the canonical [*CarrierFailureError] for an attempted push
// to a read-only bundle remote.
func RefusePush() error {
	return &CarrierFailureError{
		Phase:  "push",
		Reason: "cannot push to a read-only Git bundle",
	}
}
