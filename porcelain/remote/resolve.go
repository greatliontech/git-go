package remote

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
)

// FetchPeer is the minimal remote peer capability required by [ResolveRevision]
// (satisfied implicitly by [transport.Peer]).
type FetchPeer interface {
	object.Formatter
	transport.Fetcher
	ListRefs(ctx context.Context, opts transport.ListRefsOptions) (transport.ListResult, error)
}

// ResolvedRevisionKind identifies which resolution stage matched in
// [ResolveRevision].
type ResolvedRevisionKind uint8

const (
	// ResolvedAdvertisedRef reports an exact or shorthand-expanded match against
	// an advertised reference without any object fetch.
	ResolvedAdvertisedRef ResolvedRevisionKind = iota + 1
	// ResolvedAdvertisedPrefix reports a unique hex prefix match among advertised
	// tips, peeled tag targets, extra haves, or shallow boundaries without any
	// object fetch.
	ResolvedAdvertisedPrefix
	// ResolvedDirectOID reports a full-length object ID resolved from local/quarantine
	// storage or via a direct single-object fetch.
	ResolvedDirectOID
	// ResolvedSkeletonPrefix reports a hex prefix or unadvertised reachable OID
	// resolved via an opt-in blob:none advertised-tip skeleton fetch.
	ResolvedSkeletonPrefix
)

// Valid reports whether k is a defined [ResolvedRevisionKind] constant.
func (k ResolvedRevisionKind) Valid() bool {
	return k >= ResolvedAdvertisedRef && k <= ResolvedSkeletonPrefix
}

// String returns the canonical stage name of k.
func (k ResolvedRevisionKind) String() string {
	switch k {
	case ResolvedAdvertisedRef:
		return "advertised-ref"
	case ResolvedAdvertisedPrefix:
		return "advertised-prefix"
	case ResolvedDirectOID:
		return "direct-oid"
	case ResolvedSkeletonPrefix:
		return "skeleton-prefix"
	default:
		return fmt.Sprintf("ResolvedRevisionKind(%d)", k)
	}
}

// ResolveRevisionOptions configures [ResolveRevision] using plain scalar fields
// and narrow capability seams paired with [DefaultResolveRevisionOptions].
type ResolveRevisionOptions struct {
	Format           object.Format
	Listing          *transport.ListResult
	RefPrefixes      []string
	Objects          object.Reader
	Quarantine       *transport.FetchQuarantine
	KeepQuarantine   bool
	MinPrefixLength  int
	AllowDirectFetch bool
	AllowTipSkeleton bool
	MaxSkeletonTips  int
	Events           transport.EventSink
}

// DefaultResolveRevisionOptions returns standard [ResolveRevisionOptions] with
// `MinPrefixLength: 4`, `AllowDirectFetch: true`, and `AllowTipSkeleton: false`.
func DefaultResolveRevisionOptions() ResolveRevisionOptions {
	return ResolveRevisionOptions{
		MinPrefixLength:  4,
		AllowDirectFetch: true,
		AllowTipSkeleton: false,
	}
}

// ResolveRevisionResult summarizes a remote revision resolved by
// [ResolveRevision].
type ResolveRevisionResult struct {
	ID         object.ID
	MatchedRef reference.Name
	PeeledID   object.ID
	Kind       ResolvedRevisionKind
	Fetched    bool
	Quarantine *transport.FetchQuarantine
}

// DialAndResolveRevision dials rawURL with dial, closes the opened peer when
// complete, and resolves rev via [ResolveRevision].
func DialAndResolveRevision(
	ctx context.Context,
	rawURL string,
	dial transport.DialOptions,
	rev string,
	opts ResolveRevisionOptions,
) (ResolveRevisionResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in DialAndResolveRevision is misuse")
	}
	if rawURL == "" {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "DialAndResolveRevision requires a non-empty rawURL", nil)
	}
	if !isValidRevisionToken(rev) {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "DialAndResolveRevision requires a non-empty revision without whitespace or control characters", nil)
	}
	if opts.MinPrefixLength < 0 {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", fmt.Sprintf("invalid MinPrefixLength %d: must be >= 0", opts.MinPrefixLength), nil)
	}
	if opts.MinPrefixLength > object.SHA256.HexSize() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevisionOptions.MinPrefixLength exceeds hash hex length", nil)
	}
	if opts.MaxSkeletonTips < 0 {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", fmt.Sprintf("invalid MaxSkeletonTips %d: must be >= 0", opts.MaxSkeletonTips), nil)
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", fmt.Sprintf("invalid ResolveRevisionOptions.Format %v", opts.Format), nil)
	}
	if opts.Quarantine != nil && opts.Quarantine.IsClosed() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevisionOptions.Quarantine is closed", nil)
	}
	if err := ctx.Err(); err != nil {
		return ResolveRevisionResult{}, err
	}
	if dial.Events == nil {
		dial.Events = opts.Events
	}
	peer, err := transport.Dial(ctx, rawURL, dial)
	if err != nil {
		return ResolveRevisionResult{}, err
	}
	defer func() { _ = peer.Close() }()
	return ResolveRevision(ctx, peer, rev, opts)
}

// ResolveRevision resolves revision (an exact or shorthand reference name, a
// full object ID, or a short hex object ID prefix) against peer through a
// four-stage pipeline:
//  1. Exact or shorthand-expanded advertised reference lookup (zero fetches).
//  2. Unique hex prefix match across advertised/peeled/extra/shallow IDs (zero fetches).
//  3. Full-length object ID check against local/quarantine objects or an optimistic
//     shallow `blob:none` direct want into an unpromoted [transport.FetchQuarantine].
//  4. Opt-in `blob:none` advertised-tip skeleton fetch into an unpromoted
//     [transport.FetchQuarantine] followed by prefix resolution over `UnionView()`.
func ResolveRevision(
	ctx context.Context,
	peer FetchPeer,
	rev string,
	opts ResolveRevisionOptions,
) (ResolveRevisionResult, error) {
	if ctx == nil {
		panic("remote: nil context.Context in ResolveRevision is misuse")
	}
	if peer == nil {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevision requires a non-nil peer", nil)
	}
	if !isValidRevisionToken(rev) {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevision requires a non-empty revision without whitespace or control characters", nil)
	}
	if opts.MinPrefixLength < 0 {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", fmt.Sprintf("invalid MinPrefixLength %d: must be >= 0", opts.MinPrefixLength), nil)
	}
	if opts.MinPrefixLength > object.SHA256.HexSize() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevisionOptions.MinPrefixLength exceeds hash hex length", nil)
	}
	if opts.MaxSkeletonTips < 0 {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", fmt.Sprintf("invalid MaxSkeletonTips %d: must be >= 0", opts.MaxSkeletonTips), nil)
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", fmt.Sprintf("invalid ResolveRevisionOptions.Format %v", opts.Format), nil)
	}
	if opts.Quarantine != nil && opts.Quarantine.IsClosed() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevisionOptions.Quarantine is closed", nil)
	}
	if err := ctx.Err(); err != nil {
		return ResolveRevisionResult{}, err
	}

	var listing transport.ListResult
	if opts.Listing != nil {
		listing = *opts.Listing
	} else {
		listOpts := transport.DefaultListRefsOptions()
		listOpts.Service = transport.ServiceUploadPack
		listOpts.RefPrefixes = slices.Clone(opts.RefPrefixes)
		listOpts.Symrefs = true
		listOpts.Peel = true
		listOpts.Events = opts.Events
		var err error
		listing, err = peer.ListRefs(ctx, listOpts)
		if err != nil {
			return ResolveRevisionResult{}, err
		}
	}

	format, err := resolveRevisionFormat(listing, peer, opts)
	if err != nil {
		return ResolveRevisionResult{}, err
	}
	if opts.MinPrefixLength > format.HexSize() {
		return ResolveRevisionResult{}, newInvalidPlanError(refspec.ModeFetch, "", rev, "", "ResolveRevisionOptions.MinPrefixLength exceeds hash hex length", nil)
	}

	// Step 1: Exact or shorthand-expanded advertised ref.
	if res, ok := matchAdvertisedRef(listing.Refs, rev, opts.Quarantine); ok {
		return res, nil
	}

	// Step 2: Unique hex prefix among advertised, peeled, extra-have, and shallow OIDs.
	hexRev := strings.ToLower(rev)
	minLen := max(opts.MinPrefixLength, 1)
	if !isLowerASCIIHex(hexRev) || len(hexRev) < minLen || len(hexRev) > format.HexSize() {
		return ResolveRevisionResult{}, &revision.UnknownRevisionError{
			Expression: rev,
			Operand:    rev,
			Reason:     "revision did not match any advertised reference or valid object ID prefix",
		}
	}

	advMatches, uniqueRef, uniquePeeled := matchAdvertisedPrefix(listing, hexRev)
	if len(advMatches) > 1 {
		return ResolveRevisionResult{}, &object.AmbiguousPrefixError{
			Prefix:     hexRev,
			Candidates: advMatches,
		}
	}
	if len(advMatches) == 1 {
		return ResolveRevisionResult{
			ID:         advMatches[0],
			MatchedRef: uniqueRef,
			PeeledID:   uniquePeeled,
			Kind:       ResolvedAdvertisedPrefix,
			Fetched:    false,
			Quarantine: opts.Quarantine,
		}, nil
	}

	noFetchCtx := object.WithoutPromisorFetch(ctx)
	supportsFilter, supportsShallow := advertisedFetchFeatures(listing)

	quar := opts.Quarantine
	createdQuar := false
	keepQuar := false
	defer func() {
		if createdQuar && quar != nil && !keepQuar {
			_ = quar.Discard()
		}
	}()

	ensureQuarantine := func() error {
		if quar != nil && !quar.IsClosed() {
			return nil
		}
		baseObjs := opts.Objects
		if baseObjs == nil && opts.Quarantine != nil {
			baseObjs = opts.Quarantine.BaseObjects()
		}
		opened, qErr := transport.OpenFetchQuarantine(noFetchCtx, transport.OpenQuarantineOptions{
			Format:  format,
			Objects: baseObjs,
		})
		if qErr != nil {
			return qErr
		}
		quar = opened
		createdQuar = true
		return nil
	}

	resultQuarantine := func() *transport.FetchQuarantine {
		if opts.Quarantine != nil && !opts.Quarantine.IsClosed() {
			return opts.Quarantine
		}
		if opts.KeepQuarantine || opts.Quarantine != nil {
			keepQuar = true
			return quar
		}
		return nil
	}

	// Step 3: Full-length OID direct resolution.
	var step3Err error
	if len(hexRev) == format.HexSize() {
		targetID, pErr := object.ParseID(format, hexRev)
		if pErr != nil {
			return ResolveRevisionResult{}, pErr
		}
		if targetID.IsNull() {
			return ResolveRevisionResult{}, &object.MissingObjectError{ID: targetID}
		}

		if opts.Quarantine != nil {
			ok, hErr := readerHasObject(noFetchCtx, opts.Quarantine.UnionView(), targetID)
			if hErr != nil {
				return ResolveRevisionResult{}, hErr
			}
			if ok {
				return ResolveRevisionResult{
					ID:         targetID,
					Kind:       ResolvedDirectOID,
					Fetched:    false,
					Quarantine: opts.Quarantine,
				}, nil
			}
			if opts.Objects != nil && !sameObjectReader(opts.Objects, opts.Quarantine.BaseObjects()) {
				ok, hErr = readerHasObject(noFetchCtx, opts.Objects, targetID)
				if hErr != nil {
					return ResolveRevisionResult{}, hErr
				}
				if ok {
					return ResolveRevisionResult{
						ID:         targetID,
						Kind:       ResolvedDirectOID,
						Fetched:    false,
						Quarantine: opts.Quarantine,
					}, nil
				}
			}
		} else if opts.Objects != nil {
			ok, hErr := readerHasObject(noFetchCtx, opts.Objects, targetID)
			if hErr != nil {
				return ResolveRevisionResult{}, hErr
			}
			if ok {
				return ResolveRevisionResult{
					ID:      targetID,
					Kind:    ResolvedDirectOID,
					Fetched: false,
				}, nil
			}
		}

		if !opts.AllowDirectFetch {
			if !opts.AllowTipSkeleton {
				return ResolveRevisionResult{}, &object.MissingObjectError{ID: targetID}
			}
		} else {
			if qErr := ensureQuarantine(); qErr != nil {
				return ResolveRevisionResult{}, qErr
			}
			fOpts := transport.DefaultFetchOptions()
			fOpts.Format = format
			fOpts.Objects = opts.Objects
			fOpts.Quarantine = quar
			fOpts.Listing = &listing
			fOpts.WantIDs = []object.ID{targetID}
			fOpts.TagFollowing = transport.FetchTagsNone
			fOpts.UnpromotedDelivery = true
			fOpts.Events = opts.Events
			if supportsFilter {
				fOpts.FilterSpec = "blob:none"
			}
			if supportsShallow {
				fOpts.Depth = transport.DepthSpec{Deepen: 1}
			}

			fRes, fErr := peer.Fetch(ctx, fOpts)
			if fErr == nil {
				if fRes.Quarantine != nil {
					quar = fRes.Quarantine
				}
				ok, hErr := readerHasObject(noFetchCtx, quar.UnionView(), targetID)
				if hErr != nil {
					return ResolveRevisionResult{}, hErr
				}
				if !ok && opts.Objects != nil && !sameObjectReader(opts.Objects, quar.BaseObjects()) {
					ok, hErr = readerHasObject(noFetchCtx, opts.Objects, targetID)
					if hErr != nil {
						return ResolveRevisionResult{}, hErr
					}
				}
				if !ok {
					return ResolveRevisionResult{}, &object.MissingObjectError{ID: targetID}
				}
				return ResolveRevisionResult{
					ID:         targetID,
					Kind:       ResolvedDirectOID,
					Fetched:    true,
					Quarantine: resultQuarantine(),
				}, nil
			}
			if errors.Is(fErr, context.Canceled) || errors.Is(fErr, context.DeadlineExceeded) {
				return ResolveRevisionResult{}, fErr
			}
			if !opts.AllowTipSkeleton || !isDirectWantRefusal(fErr) {
				return ResolveRevisionResult{}, fErr
			}
			step3Err = fErr
		}
	}

	// Step 4: Opt-in blob:none advertised-tip skeleton fetch.
	if !opts.AllowTipSkeleton {
		if step3Err != nil {
			return ResolveRevisionResult{}, step3Err
		}
		return ResolveRevisionResult{}, &object.MissingObjectError{}
	}
	if len(hexRev) < format.HexSize() {
		var qBase, qStage object.Reader
		if opts.Quarantine != nil {
			qBase = opts.Quarantine.BaseObjects()
			qStage = opts.Quarantine.Staging()
		}
		if !supportsShortPrefixResolution(opts.Objects) ||
			!supportsShortPrefixResolution(qBase) ||
			!supportsShortPrefixResolution(qStage) {
			return ResolveRevisionResult{}, &object.CapabilityUnavailableError{
				Capability: "object.PrefixResolver",
				Subject:    "ResolveRevision",
			}
		}
	}
	if !supportsFilter {
		return ResolveRevisionResult{}, &transport.CapabilityMissingError{
			Service:    transport.ServiceUploadPack,
			Version:    listing.Version,
			HasVersion: listing.HasVersion,
			Phase:      "fetch",
			Feature:    "filter",
			Advertised: listing.Capabilities,
			Reason:     "remote peer does not advertise filter capability required for blob:none tip-skeleton resolution",
		}
	}

	tipIDs := collectSkeletonTipIDs(listing.Refs, opts.MaxSkeletonTips)
	if len(tipIDs) == 0 {
		if step3Err != nil {
			return ResolveRevisionResult{}, step3Err
		}
		return ResolveRevisionResult{}, &object.MissingObjectError{}
	}

	if qErr := ensureQuarantine(); qErr != nil {
		return ResolveRevisionResult{}, qErr
	}

	skelOpts := transport.DefaultFetchOptions()
	skelOpts.Format = format
	skelOpts.Objects = opts.Objects
	skelOpts.Quarantine = quar
	skelOpts.Listing = &listing
	skelOpts.WantIDs = tipIDs
	skelOpts.FilterSpec = "blob:none"
	skelOpts.TagFollowing = transport.FetchTagsNone
	skelOpts.UnpromotedDelivery = true
	skelOpts.Events = opts.Events

	sRes, sErr := peer.Fetch(ctx, skelOpts)
	if sErr != nil {
		return ResolveRevisionResult{}, sErr
	}
	if sRes.Quarantine != nil {
		quar = sRes.Quarantine
	}

	quarReader := quar.UnionView()
	if quar.BaseObjects() == nil && quar.Staging() != nil {
		quarReader = quar.Staging()
	}
	seen := make(map[object.ID]struct{})
	merged, rErr := collectReaderPrefixMatches(noFetchCtx, format, quarReader, hexRev, seen, nil)
	if rErr != nil {
		return ResolveRevisionResult{}, rErr
	}
	if opts.Objects != nil && !sameObjectReader(opts.Objects, quar.BaseObjects()) {
		merged, rErr = collectReaderPrefixMatches(noFetchCtx, format, opts.Objects, hexRev, seen, merged)
		if rErr != nil {
			return ResolveRevisionResult{}, rErr
		}
	}
	switch len(merged) {
	case 0:
		return ResolveRevisionResult{}, &object.MissingObjectError{}
	case 1:
		return ResolveRevisionResult{
			ID:         merged[0],
			Kind:       ResolvedSkeletonPrefix,
			Fetched:    true,
			Quarantine: resultQuarantine(),
		}, nil
	default:
		object.SortIDs(merged)
		return ResolveRevisionResult{}, &object.AmbiguousPrefixError{
			Prefix:     hexRev,
			Candidates: merged,
		}
	}
}

func sameObjectReader(a, b object.Reader) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	return va.Comparable() && vb.Comparable() && a == b
}

func supportsShortPrefixResolution(r object.Reader) bool {
	if r == nil {
		return true
	}
	if pr, ok := object.UnwrapAs[object.PrefixResolver](r); ok && pr != nil {
		return true
	}
	if sc, ok := object.UnwrapAs[object.Scanner](r); ok && sc != nil {
		return true
	}
	return false
}

func collectReaderPrefixMatches(
	ctx context.Context,
	format object.Format,
	rd object.Reader,
	hexPrefix string,
	seen map[object.ID]struct{},
	dst []object.ID,
) ([]object.ID, error) {
	if rd == nil {
		return dst, nil
	}
	add := func(id object.ID) {
		if !id.IsSet() || id.IsNull() {
			return
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			dst = append(dst, id)
		}
	}
	if pr, ok := object.UnwrapAs[object.PrefixResolver](rd); ok && pr != nil {
		id, pErr := pr.ResolvePrefix(ctx, hexPrefix)
		if pErr == nil {
			add(id)
			return dst, nil
		}
		var amb *object.AmbiguousPrefixError
		if errors.As(pErr, &amb) && amb != nil {
			for _, cid := range amb.Candidates {
				add(cid)
			}
			return dst, nil
		}
		if errors.Is(pErr, object.ErrNotFound) {
			return dst, nil
		}
		return dst, pErr
	}
	if sc, ok := object.UnwrapAs[object.Scanner](rd); ok && sc != nil {
		if err := sc.Each(ctx, func(id object.ID) error {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			if object.MatchesPrefix(id, hexPrefix) {
				add(id)
			}
			return nil
		}); err != nil {
			return dst, err
		}
		return dst, nil
	}
	if len(hexPrefix) == format.HexSize() {
		id, pErr := object.ParseID(format, hexPrefix)
		if pErr != nil {
			return dst, pErr
		}
		if !id.IsNull() {
			has, hErr := readerHasObject(ctx, rd, id)
			if hErr != nil {
				return dst, hErr
			}
			if has {
				add(id)
			}
		}
		return dst, nil
	}
	return dst, &object.CapabilityUnavailableError{
		Capability: "object.PrefixResolver",
		Subject:    "ResolveRevision",
	}
}

func isValidRevisionToken(rev string) bool {
	if rev == "" {
		return false
	}
	for i := 0; i < len(rev); i++ {
		c := rev[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func isLowerASCIIHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func resolveRevisionFormat(listing transport.ListResult, peer FetchPeer, opts ResolveRevisionOptions) (object.Format, error) {
	var format object.Format
	if capsFmt, err := advertisedObjectFormat(listing.Capabilities); err == nil && capsFmt.Valid() {
		format = capsFmt
	}
	if !format.Valid() && listing.Format.Valid() {
		format = listing.Format
	}
	if !format.Valid() && peer.Format().Valid() {
		format = peer.Format()
	}
	var objsFmt object.Format
	if opts.Objects != nil {
		if f, ok := object.UnwrapAs[object.Formatter](opts.Objects); ok && f.Format().Valid() {
			objsFmt = f.Format()
			if !format.Valid() {
				format = objsFmt
			}
		}
	}
	if !format.Valid() && opts.Quarantine != nil && opts.Quarantine.Format().Valid() {
		format = opts.Quarantine.Format()
	}
	if !format.Valid() && opts.Format.Valid() {
		format = opts.Format
	}
	if !format.Valid() {
		format = object.SHA1
	}

	if listing.Format.Valid() && listing.Format != format {
		return object.FormatUnset, &object.FormatMismatchError{Expected: format, Actual: listing.Format}
	}
	if objsFmt.Valid() && objsFmt != format {
		return object.FormatUnset, &object.FormatMismatchError{Expected: format, Actual: objsFmt}
	}
	if opts.Quarantine != nil && opts.Quarantine.Format().Valid() && opts.Quarantine.Format() != format {
		return object.FormatUnset, &object.FormatMismatchError{Expected: format, Actual: opts.Quarantine.Format()}
	}
	if opts.Format.Valid() && opts.Format != format {
		return object.FormatUnset, &object.FormatMismatchError{Expected: format, Actual: opts.Format}
	}
	return format, nil
}

func advertisedObjectFormat(caps transport.CapabilityList) (object.Format, error) {
	raw, ok := caps.Value("object-format")
	if !ok || raw == "" {
		return object.FormatUnset, nil
	}
	switch strings.ToLower(raw) {
	case "sha1":
		return object.SHA1, nil
	case "sha256":
		return object.SHA256, nil
	default:
		return object.FormatUnset, nil
	}
}

func matchAdvertisedRef(refs []transport.ServedRef, rev string, quar *transport.FetchQuarantine) (ResolveRevisionResult, bool) {
	byName := make(map[string]transport.ServedRef, len(refs))
	for _, r := range refs {
		key := r.Name.String()
		if _, exists := byName[key]; !exists {
			byName[key] = r
		}
	}

	var candidates []string
	if rev == "HEAD" {
		candidates = []string{"HEAD"}
	} else {
		dwim := refspec.DWIMCandidates(rev)
		candidates = dwim[:]
	}

	for _, cand := range candidates {
		sr, ok := byName[cand]
		if !ok {
			continue
		}
		resolved, ok := resolveAdvertisedSymref(byName, sr)
		if !ok || resolved.Unborn || !resolved.ID.IsSet() || resolved.ID.IsNull() {
			continue
		}
		var peeled object.ID
		if resolved.HasPeeled && resolved.PeeledID.IsSet() && !resolved.PeeledID.IsNull() {
			peeled = resolved.PeeledID
		}
		matchedRef := sr.Name
		if matchedRef.IsZero() {
			if parsed, err := reference.NewName(cand); err == nil {
				matchedRef = parsed
			}
		}
		return ResolveRevisionResult{
			ID:         resolved.ID,
			MatchedRef: matchedRef,
			PeeledID:   peeled,
			Kind:       ResolvedAdvertisedRef,
			Fetched:    false,
			Quarantine: quar,
		}, true
	}
	return ResolveRevisionResult{}, false
}

func resolveAdvertisedSymref(byName map[string]transport.ServedRef, start transport.ServedRef) (transport.ServedRef, bool) {
	cur := start
	for depth := 0; depth < 16; depth++ {
		if !cur.Unborn && cur.ID.IsSet() && !cur.ID.IsNull() {
			return cur, true
		}
		target := cur.SymrefTarget.String()
		if target == "" {
			return transport.ServedRef{}, false
		}
		next, ok := byName[target]
		if !ok {
			return transport.ServedRef{}, false
		}
		cur = next
	}
	return transport.ServedRef{}, false
}

func matchAdvertisedPrefix(listing transport.ListResult, hexPrefix string) ([]object.ID, reference.Name, object.ID) {
	seen := make(map[object.ID]struct{})
	directRefs := make(map[object.ID][]transport.ServedRef)
	peeledRefs := make(map[object.ID][]transport.ServedRef)

	for _, r := range listing.Refs {
		if !r.Unborn && r.ID.IsSet() && !r.ID.IsNull() && object.MatchesPrefix(r.ID, hexPrefix) {
			seen[r.ID] = struct{}{}
			directRefs[r.ID] = append(directRefs[r.ID], r)
		}
		if r.HasPeeled && r.PeeledID.IsSet() && !r.PeeledID.IsNull() && object.MatchesPrefix(r.PeeledID, hexPrefix) {
			seen[r.PeeledID] = struct{}{}
			peeledRefs[r.PeeledID] = append(peeledRefs[r.PeeledID], r)
		}
	}
	for _, id := range listing.ExtraHaves {
		if id.IsSet() && !id.IsNull() && object.MatchesPrefix(id, hexPrefix) {
			seen[id] = struct{}{}
		}
	}
	for _, id := range listing.Shallow {
		if id.IsSet() && !id.IsNull() && object.MatchesPrefix(id, hexPrefix) {
			seen[id] = struct{}{}
		}
	}

	if len(seen) == 0 {
		return nil, reference.Name{}, object.ID{}
	}
	matches := make([]object.ID, 0, len(seen))
	for id := range seen {
		matches = append(matches, id)
	}
	object.SortIDs(matches)
	if len(matches) != 1 {
		return matches, reference.Name{}, object.ID{}
	}

	only := matches[0]
	if refs := directRefs[only]; len(refs) == 1 {
		var peeled object.ID
		if refs[0].HasPeeled && refs[0].PeeledID.IsSet() && !refs[0].PeeledID.IsNull() {
			peeled = refs[0].PeeledID
		}
		return matches, refs[0].Name, peeled
	}
	if len(directRefs[only]) == 0 && len(peeledRefs[only]) == 1 {
		return matches, peeledRefs[only][0].Name, object.ID{}
	}
	return matches, reference.Name{}, object.ID{}
}

func advertisedFetchFeatures(listing transport.ListResult) (supportsFilter, supportsShallow bool) {
	if listing.Mode == transport.TransferModeLocal {
		return true, true
	}
	if listing.Version == transport.ProtocolV2 {
		feats := transport.V2FeatureSet(listing.Capabilities, "fetch")
		return feats["filter"], feats["shallow"]
	}
	return listing.Capabilities.Has("filter"), listing.Capabilities.Has("shallow")
}

func isDirectWantRefusal(err error) bool {
	return errors.Is(err, transport.ErrOutsideView) ||
		errors.Is(err, transport.ErrRemote) ||
		errors.Is(err, transport.ErrCapabilityMissing)
}

func collectSkeletonTipIDs(refs []transport.ServedRef, maxTips int) []object.ID {
	seen := make(map[object.ID]struct{}, len(refs))
	var tips []object.ID
	for _, r := range refs {
		if r.Unborn || !r.ID.IsSet() || r.ID.IsNull() {
			continue
		}
		if _, dup := seen[r.ID]; dup {
			continue
		}
		seen[r.ID] = struct{}{}
		tips = append(tips, r.ID)
		if maxTips > 0 && len(tips) >= maxTips {
			break
		}
	}
	return tips
}
