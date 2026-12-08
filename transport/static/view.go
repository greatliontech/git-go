// Package static implements Git's static ("dumb") repository transfer stack:
// advertisement codecs (info/refs, objects/info/packs, and HEAD), read-by-path
// [View] composition, HTTP/FTP/WebDAV path trees ([HTTPPathTree],
// [FTPPathTree], [WebDAVTree]), static fetch and WebDAV push ([Fetch],
// [PushWebDAV]), and opt-in [transport.Carrier] and HTTP fallback integration
// ([NewHTTPFallbackHandler], [NewFTPCarrier]).
//
// Keeping the advertisement codecs ([DecodeInfoRefs], [EncodeInfoRefs],
// [DecodeInfoPacks], [OrderInfoPacks], [FormatInfoPacks]) alongside the opt-in
// static HTTP/FTP/WebDAV transfer stack lets callers omit static transport
// support from smart-protocol-only binaries while allowing local .git
// server-info maintenance in gitdir to share the same codecs.
package static

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// PathReader reads complete regular-file payloads by slash-separated path
// relative to a repository root without directory enumeration. An absent path
// (such as HTTP 404 or ENOENT) MUST be reported as an error matching [ErrNoEntry].
type PathReader interface {
	ReadPath(ctx context.Context, path string) ([]byte, error)
}

// PathReaderFunc adapts an ordinary function to [PathReader].
type PathReaderFunc func(ctx context.Context, path string) ([]byte, error)

// ReadPath invokes f(ctx, path), or returns [*CarrierFailureError] if f is nil.
func (f PathReaderFunc) ReadPath(ctx context.Context, path string) ([]byte, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in PathReaderFunc.ReadPath is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, &CarrierFailureError{Path: path, Reason: "nil PathReaderFunc"}
	}
	return f(ctx, path)
}

// AlternateOpener opens a read-only [PathReader] for an admitted alternate
// repository base URL (sharing the operation's budget and HTTP/FTP settings)
// without recursively expanding alternates from that root.
type AlternateOpener interface {
	OpenAlternate(ctx context.Context, baseURL string, origin urlpolicy.Origin) (PathReader, error)
}

// AlternateOpenerFunc adapts a plain function to [AlternateOpener].
type AlternateOpenerFunc func(ctx context.Context, baseURL string, origin urlpolicy.Origin) (PathReader, error)

// OpenAlternate invokes f(ctx, baseURL, origin), returning [*CarrierFailureError]
// when f is nil.
func (f AlternateOpenerFunc) OpenAlternate(ctx context.Context, baseURL string, origin urlpolicy.Origin) (PathReader, error) {
	if ctx == nil {
		panic("transport/static: nil context.Context in AlternateOpenerFunc.OpenAlternate is misuse")
	}
	if f == nil {
		return nil, &CarrierFailureError{Operation: "alternates", Destination: urlpolicy.RedactURL(baseURL), Reason: "nil AlternateOpenerFunc"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, baseURL, origin)
}

// Observation records a single file-read observation made by [Open] or
// [View.Object], without claiming a cross-file snapshot.
type Observation struct {
	Root    string
	Path    string
	Present bool
	Bytes   int64
	Err     error
}

// OpenOptions configures [Open]. Zero scalar values carry literal zero/false
// semantics; a non-nil DiscoveryInfoRefs slice (including an empty slice)
// supplies pre-fetched `info/refs` bytes without re-reading `"info/refs"` from
// tree. Use [DefaultOpenOptions] for standard decode bounds.
type OpenOptions struct {
	Format            object.Format
	Bounds            DecodeBounds
	DiscoveryInfoRefs []byte
	BaseURL           string
	RedirectMode      transport.RedirectMode
	AllowedSchemes    AllowedSchemes
	URLPolicy         urlpolicy.Policy
	AlternateOpener   AlternateOpener
	MaxAlternates     int
	Events            EventSink
}

// DefaultOpenOptions returns [OpenOptions] initialized with
// [DefaultDecodeBounds] and [DefaultAllowedSchemes].
func DefaultOpenOptions() OpenOptions {
	return OpenOptions{
		Bounds:         DefaultDecodeBounds(),
		AllowedSchemes: DefaultAllowedSchemes(),
		MaxAlternates:  32,
	}
}

type cachedPackIndex struct {
	idx      *pack.Index
	idxBytes []byte
}

type alternateRoot struct {
	baseURL         string
	redactedURL     string
	tree            PathReader
	packMu          sync.Mutex
	infoPacksLoaded bool
	packNames       []string
	cachedIdx       map[string]cachedPackIndex
	cachedPacks     map[string]*pack.IndexedPack
}

// View exposes a read-only static repository view ([object.Formatter] and
// [object.Reader], plus advertised reference and `HEAD` metadata) over a
// [PathReader] and optional admitted alternate roots.
type View struct {
	tree           PathReader
	baseURL        string
	redactedURL    string
	format         object.Format
	suppliedFormat object.Format
	bounds         DecodeBounds
	openOpts       OpenOptions
	recognized     bool

	refs      []AdvertisedRef
	refByName map[reference.Name]AdvertisedRef

	headVal      reference.Value
	headResolved object.ID
	hasHead      bool
	headUnborn   bool

	obsMu        sync.Mutex
	observations []Observation

	altMu      sync.Mutex
	altsLoaded bool
	alternates []*alternateRoot

	packMu          sync.Mutex
	infoPacksLoaded bool
	packNames       []string
	cachedIdx       map[string]cachedPackIndex
	cachedPacks     map[string]*pack.IndexedPack
}

// Open opens a read-only [View] over tree, decoding `info/refs`
// (from opts.DiscoveryInfoRefs when non-nil, or from
// tree.ReadPath(ctx, "info/refs") otherwise) and `HEAD`.
func Open(ctx context.Context, tree PathReader, opts OpenOptions) (*View, error) {
	if ctx == nil {
		panic("static: nil context.Context in Open is misuse")
	}
	if tree == nil {
		panic("static: nil PathReader in Open is misuse")
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return nil, &object.InvalidIDError{Format: opts.Format}
	}
	if err := validateDecodeBounds(opts.Bounds); err != nil {
		return nil, err
	}
	if !opts.RedirectMode.Valid() {
		return nil, &InvalidOptionsError{Field: "RedirectMode", Value: fmt.Sprintf("%d", opts.RedirectMode), Reason: "unknown RedirectMode"}
	}
	if opts.MaxAlternates < 0 {
		return nil, &InvalidOptionsError{Field: "MaxAlternates", Value: fmt.Sprintf("%d", opts.MaxAlternates), Reason: "must be non-negative"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cleanBase := strings.TrimRight(opts.BaseURL, "/")
	if cleanBase == "" {
		if bp, ok := tree.(interface{ BaseURL() string }); ok {
			cleanBase = strings.TrimRight(bp.BaseURL(), "/")
		}
	}
	v := &View{
		tree:           tree,
		baseURL:        cleanBase,
		redactedURL:    urlpolicy.RedactURL(cleanBase),
		suppliedFormat: opts.Format,
		bounds:         opts.Bounds,
		openOpts:       opts,
		cachedIdx:      make(map[string]cachedPackIndex),
		cachedPacks:    make(map[string]*pack.IndexedPack),
	}
	syncTreeBase := func() {
		if bp, ok := tree.(interface{ BaseURL() string }); ok {
			if tb := strings.TrimRight(bp.BaseURL(), "/"); tb != "" {
				v.baseURL = tb
				v.redactedURL = urlpolicy.RedactURL(tb)
			}
		}
	}

	var rawInfoRefs []byte
	if opts.DiscoveryInfoRefs != nil {
		rawInfoRefs = opts.DiscoveryInfoRefs
		v.recordObservation(Observation{
			Path:    "info/refs",
			Present: true,
			Bytes:   int64(len(rawInfoRefs)),
		})
	} else {
		data, err := v.readObserved(ctx, "info/refs")
		if err != nil {
			return nil, err
		}
		syncTreeBase()
		rawInfoRefs = data
	}

	decoded, err := DecodeInfoRefs(ctx, opts.Format, bytes.NewReader(rawInfoRefs), opts.Bounds)
	if err != nil {
		return nil, err
	}
	v.format = decoded.Format
	v.recognized = decoded.Recognized
	v.refs = decoded.Refs
	v.refByName = make(map[reference.Name]AdvertisedRef, len(decoded.Refs))
	for _, ar := range decoded.Refs {
		v.refByName[ar.Name] = ar
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	headBytes, headErr := v.readObserved(ctx, "HEAD")
	if headErr != nil {
		if !errors.Is(headErr, ErrNoEntry) {
			return nil, headErr
		}
		syncTreeBase()
		return v, nil
	}
	syncTreeBase()

	if err := v.decodeHead(headBytes); err != nil {
		return nil, err
	}
	return v, nil
}

func (v *View) decodeHead(headBytes []byte) error {
	if int64(len(headBytes)) > v.bounds.MaxBytes {
		return &CorruptError{
			File:   "HEAD",
			Offset: v.bounds.MaxBytes,
			Field:  "MaxBytes",
			Reason: fmt.Sprintf("HEAD exceeds MaxBytes (%d)", v.bounds.MaxBytes),
		}
	}
	if nulIdx := bytes.IndexByte(headBytes, 0); nulIdx >= 0 {
		return &CorruptError{
			File:   "HEAD",
			Offset: int64(nulIdx),
			Field:  "HEAD",
			Reason: "contains NUL byte",
		}
	}

	trimmed := trimRightASCIISpace(string(headBytes))
	if trimmed == "" {
		return &CorruptError{
			File:   "HEAD",
			Offset: 0,
			Field:  "HEAD",
			Reason: "empty HEAD content",
		}
	}

	if strings.HasPrefix(trimmed, "ref: ") {
		symRaw := trimmed[len("ref: "):]
		if !isValidAdvertisedRefName(symRaw) {
			return &CorruptError{
				File:   "HEAD",
				Offset: int64(len("ref: ")),
				Field:  "target",
				Reason: fmt.Sprintf("invalid symbolic HEAD target %q", symRaw),
			}
		}
		targetName := reference.MustNewName(symRaw)
		v.headVal = reference.MustSymbolic(targetName)
		v.hasHead = true
		if ar, ok := v.refByName[targetName]; ok {
			v.headResolved = ar.ID
			v.headUnborn = false
		} else {
			v.headResolved = object.ID{}
			v.headUnborn = true
		}
		return nil
	}

	id, _, idErr := parseInfoRefHexID(v.suppliedFormat, v.format, []byte(trimmed), "HEAD", 0)
	if idErr != nil {
		return idErr
	}
	v.headVal = reference.MustDirect(id)
	v.headResolved = id
	v.hasHead = true
	v.headUnborn = false
	return nil
}

func trimRightASCIISpace(s string) string {
	end := len(s)
	for end > 0 {
		switch s[end-1] {
		case ' ', '\t', '\n', '\r', '\v', '\f':
			end--
		default:
			return s[:end]
		}
	}
	return ""
}

func (v *View) recordObservation(obs Observation) {
	v.obsMu.Lock()
	v.observations = append(v.observations, obs)
	v.obsMu.Unlock()
}

func (v *View) readObserved(ctx context.Context, path string) ([]byte, error) {
	return v.readObservedFrom(ctx, v.tree, v.redactedURL, path)
}

func (v *View) readObservedFrom(ctx context.Context, tree PathReader, rootLabel, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := tree.ReadPath(ctx, path)
	v.recordObservation(Observation{
		Root:    rootLabel,
		Path:    path,
		Present: err == nil,
		Bytes:   int64(len(data)),
		Err:     err,
	})
	return data, err
}

// Format returns the supplied or inferred repository hash format.
func (v *View) Format() object.Format {
	if v == nil {
		return object.FormatUnset
	}
	return v.format
}

// Destination returns the secret-redacted repository base URL or label of v.
func (v *View) Destination() string {
	if v == nil {
		return ""
	}
	return v.redactedURL
}

// Tree returns the primary confined [PathReader] of v.
func (v *View) Tree() PathReader {
	if v == nil {
		return nil
	}
	return v.tree
}

// Recognized reports whether repository recognition was established by a valid
// `info/refs` advertisement.
func (v *View) Recognized() bool {
	if v == nil {
		return false
	}
	return v.recognized
}

// AdvertisedRefs returns a snapshot copy of the decoded `info/refs` entries.
func (v *View) AdvertisedRefs() []AdvertisedRef {
	if v == nil {
		return nil
	}
	return slices.Clone(v.refs)
}

// AdvertisedRefsPrefix returns all advertised references whose names start with
// prefix, preserving decoded order.
func (v *View) AdvertisedRefsPrefix(prefix string) []AdvertisedRef {
	if v == nil {
		return nil
	}
	if prefix == "" {
		return slices.Clone(v.refs)
	}
	var out []AdvertisedRef
	for _, ar := range v.refs {
		if strings.HasPrefix(ar.Name.String(), prefix) {
			out = append(out, ar)
		}
	}
	return out
}

// LookupRef returns the advertised reference entry for name when present.
func (v *View) LookupRef(name reference.Name) (AdvertisedRef, bool) {
	if v == nil {
		return AdvertisedRef{}, false
	}
	ar, ok := v.refByName[name]
	return ar, ok
}

// PeeledID returns the advertised peeled non-tag target ID for name when one
// was recorded in `info/refs`.
func (v *View) PeeledID(name reference.Name) (object.ID, bool) {
	if v == nil {
		return object.ID{}, false
	}
	ar, ok := v.refByName[name]
	if !ok || !ar.HasPeeled {
		return object.ID{}, false
	}
	return ar.PeeledID, true
}

// HasHead reports whether `HEAD` was present when opening v.
func (v *View) HasHead() bool {
	if v == nil {
		return false
	}
	return v.hasHead
}

// Head returns the decoded `HEAD` value, its resolved direct or advertised
// target ID, whether `HEAD` was present, and whether symbolic `HEAD` targets an
// unadvertised (unborn) branch.
func (v *View) Head() (val reference.Value, resolved object.ID, hasHead bool, unborn bool) {
	if v == nil || !v.hasHead {
		return reference.Value{}, object.ID{}, false, false
	}
	return v.headVal, v.headResolved, true, v.headUnborn
}

// Observations returns a snapshot copy of all file-read observations recorded
// by v in chronological order.
func (v *View) Observations() []Observation {
	if v == nil {
		return nil
	}
	v.obsMu.Lock()
	defer v.obsMu.Unlock()
	return slices.Clone(v.observations)
}

func isTerminalReadError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	var polRef interface{ IsURLPolicyRefusal() bool }
	if errors.As(err, &polRef) && polRef.IsURLPolicyRefusal() {
		return true
	}
	var boundEx interface{ IsBoundExhausted() bool }
	if errors.As(err, &boundEx) && boundEx.IsBoundExhausted() {
		return true
	}
	return false
}

// Object looks up and verifies id by reading its loose object path first and
// falling back across advertised pack indexes (`objects/info/packs` ->
// `objects/pack/pack-<hex>.idx`) before downloading a matching `.pack` only
// when needed. Non-terminal loose or pack transfer/verification failures are
// retained as candidate failures while continuing through remaining candidates,
// returning [*FetchIncompleteError] if no candidate supplies a verified copy,
// or [*object.MissingObjectError] if all candidates cleanly report absence.
func (v *View) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if v == nil {
		panic("static: nil View in Object is misuse")
	}
	if err := object.AdmitLookup(ctx, v.format, id); err != nil {
		return nil, err
	}

	var failures []CandidateFailure

	// 1. Loose candidate lookup in original root (`objects/<xx>/<yy...>`).
	relLoose, err := loose.RelativePath(id)
	if err != nil {
		return nil, err
	}
	loosePath := "objects/" + relLoose
	if obj, termErr := v.tryLooseRoot(ctx, v.tree, v.redactedURL, loosePath, id, &failures); obj != nil || termErr != nil {
		return obj, termErr
	}

	// 2. On loose miss in original root, load alternates (once, non-recursively)
	// and try alternate loose roots!
	alts, altFails, altTermErr := v.ensureAlternates(ctx)
	if altTermErr != nil {
		return nil, altTermErr
	}
	failures = append(failures, altFails...)
	for _, alt := range alts {
		if obj, termErr := v.tryLooseRoot(ctx, alt.tree, alt.redactedURL, loosePath, id, &failures); obj != nil || termErr != nil {
			return obj, termErr
		}
	}

	// 3. Original advertised packs lookup (`objects/info/packs`).
	if obj, termErr := v.tryRootPacks(ctx, nil, id, &failures); obj != nil || termErr != nil {
		return obj, termErr
	}

	// 4. Admitted alternate advertised packs lookup.
	for _, alt := range alts {
		if obj, termErr := v.tryRootPacks(ctx, alt, id, &failures); obj != nil || termErr != nil {
			return obj, termErr
		}
	}

	if len(failures) > 0 {
		return nil, &FetchIncompleteError{
			ID:         id,
			Candidates: failures,
		}
	}
	return nil, &object.MissingObjectError{ID: id}
}

func (v *View) tryLooseRoot(
	ctx context.Context,
	tree PathReader,
	rootLabel string,
	loosePath string,
	id object.ID,
	failures *[]CandidateFailure,
) (object.Object, error) {
	looseBytes, lErr := v.readObservedFrom(ctx, tree, rootLabel, loosePath)
	switch {
	case lErr == nil:
		obj, vErr := v.decodeAndVerifyLoose(ctx, loosePath, id, looseBytes)
		if vErr == nil {
			return obj, nil
		}
		if isTerminalReadError(ctx, vErr) {
			return nil, vErr
		}
		cf := CandidateFailure{Root: rootLabel, Path: loosePath, Err: vErr}
		*failures = append(*failures, cf)
		emitStaticEvent(v.openOpts.Events, Event{
			Kind:        EventCandidateFailed,
			Operation:   "fetch",
			Phase:       "loose",
			Destination: rootLabel,
			Path:        loosePath,
			ID:          id,
			Err:         vErr,
		})
	case errors.Is(lErr, ErrNoEntry):
		// Clean loose miss.
	default:
		if isTerminalReadError(ctx, lErr) {
			return nil, lErr
		}
		cf := CandidateFailure{Root: rootLabel, Path: loosePath, Err: lErr}
		*failures = append(*failures, cf)
		emitStaticEvent(v.openOpts.Events, Event{
			Kind:        EventCandidateFailed,
			Operation:   "fetch",
			Phase:       "loose",
			Destination: rootLabel,
			Path:        loosePath,
			ID:          id,
			Err:         lErr,
		})
	}
	return nil, nil
}

func (v *View) tryRootPacks(
	ctx context.Context,
	alt *alternateRoot,
	id object.ID,
	failures *[]CandidateFailure,
) (object.Object, error) {
	rootLabel := v.redactedURL
	if alt != nil {
		rootLabel = alt.redactedURL
	}
	packNames, ipFail, termErr := v.ensureRootInfoPacks(ctx, alt)
	if termErr != nil {
		return nil, termErr
	}
	if ipFail != nil {
		*failures = append(*failures, *ipFail)
	}

	for _, packName := range packNames {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stem := strings.TrimSuffix(packName, ".pack")
		idxPath := "objects/pack/" + stem + ".idx"
		packPath := "objects/pack/" + packName

		idxInfo, idxFail, idxTermErr := v.ensureRootPackIndex(ctx, alt, packName, idxPath)
		if idxTermErr != nil {
			return nil, idxTermErr
		}
		if idxFail != nil {
			*failures = append(*failures, *idxFail)
			continue
		}

		if _, _, present := idxInfo.idx.Lookup(id); !present {
			continue
		}

		ip, pkFail, pkTermErr := v.ensureRootIndexedPack(ctx, alt, packName, stem, idxPath, packPath, idxInfo)
		if pkTermErr != nil {
			return nil, pkTermErr
		}
		if pkFail != nil {
			*failures = append(*failures, *pkFail)
			continue
		}

		rawObj, oErr := ip.Object(ctx, id)
		if oErr != nil {
			if isTerminalReadError(ctx, oErr) {
				return nil, oErr
			}
			*failures = append(*failures, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: oErr})
			continue
		}
		payload, rErr := object.ReadAll(ctx, rawObj)
		if rErr != nil {
			if isTerminalReadError(ctx, rErr) {
				return nil, rErr
			}
			*failures = append(*failures, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: rErr})
			continue
		}
		boundObj, bErr := object.NewLazyObject(id, rawObj.Kind(), object.NewBytesContent(payload), v)
		if bErr != nil {
			*failures = append(*failures, CandidateFailure{Root: rootLabel, Path: packPath, Pack: packName, Err: bErr})
			continue
		}
		return boundObj, nil
	}
	return nil, nil
}

func (v *View) decodeAndVerifyLoose(ctx context.Context, loosePath string, id object.ID, looseBytes []byte) (object.Object, error) {
	var rep object.VerifyReport
	if err := loose.VerifyLooseStream(ctx, v.format, bytes.NewReader(looseBytes), loosePath, id, &rep); err != nil {
		return nil, err
	}
	if !rep.OK() {
		f := rep.Findings[0]
		return nil, &CorruptError{
			File:   loosePath,
			Offset: int64(f.Offset),
			Field:  f.Check,
			Reason: f.Observed,
		}
	}
	kind, declSize, err := loose.ReadHeaderFrom(bytes.NewReader(looseBytes), id, loosePath)
	if err != nil {
		return nil, &CorruptError{
			File:   loosePath,
			Field:  "header",
			Reason: err.Error(),
			Cause:  err,
		}
	}
	rc, err := loose.OpenStreamFrom(ctx, io.NopCloser(bytes.NewReader(looseBytes)), id, loosePath, kind, declSize)
	if err != nil {
		return nil, err
	}
	payload, rErr := io.ReadAll(rc)
	if cErr := rc.Close(); rErr != nil || cErr != nil {
		return nil, cmp.Or(rErr, cErr)
	}
	return object.NewLazyObject(id, kind, object.NewBytesContent(payload), v)
}

func (v *View) ensureRootInfoPacks(ctx context.Context, alt *alternateRoot) ([]string, *CandidateFailure, error) {
	if alt == nil {
		return v.ensureInfoPacks(ctx)
	}
	alt.packMu.Lock()
	if alt.infoPacksLoaded {
		names := slices.Clone(alt.packNames)
		alt.packMu.Unlock()
		return names, nil, nil
	}
	alt.packMu.Unlock()

	data, err := v.readObservedFrom(ctx, alt.tree, alt.redactedURL, "objects/info/packs")
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			alt.packMu.Lock()
			alt.infoPacksLoaded = true
			alt.packNames = nil
			alt.packMu.Unlock()
			return nil, nil, nil
		}
		if isTerminalReadError(ctx, err) {
			return nil, nil, err
		}
		return nil, &CandidateFailure{Root: alt.redactedURL, Path: "objects/info/packs", Err: err}, nil
	}

	names, decErr := DecodeInfoPacks(ctx, v.format, bytes.NewReader(data), v.bounds)
	if decErr != nil {
		return nil, nil, decErr
	}

	alt.packMu.Lock()
	if !alt.infoPacksLoaded {
		alt.infoPacksLoaded = true
		alt.packNames = names
	}
	out := slices.Clone(alt.packNames)
	alt.packMu.Unlock()
	return out, nil, nil
}

func (v *View) ensureRootPackIndex(ctx context.Context, alt *alternateRoot, packName, idxPath string) (cachedPackIndex, *CandidateFailure, error) {
	if alt == nil {
		return v.ensurePackIndex(ctx, packName, idxPath)
	}
	alt.packMu.Lock()
	if cached, ok := alt.cachedIdx[packName]; ok {
		alt.packMu.Unlock()
		return cached, nil, nil
	}
	alt.packMu.Unlock()

	idxBytes, err := v.readObservedFrom(ctx, alt.tree, alt.redactedURL, idxPath)
	if err != nil {
		if isTerminalReadError(ctx, err) {
			return cachedPackIndex{}, nil, err
		}
		return cachedPackIndex{}, &CandidateFailure{Root: alt.redactedURL, Path: idxPath, Pack: packName, Err: err}, nil
	}

	parsedIdx, pErr := pack.OpenIndexView(v.format, idxBytes)
	if pErr != nil {
		cErr := &CorruptError{
			File:   idxPath,
			Field:  "index",
			Reason: pErr.Error(),
			Cause:  pErr,
		}
		return cachedPackIndex{}, &CandidateFailure{Root: alt.redactedURL, Path: idxPath, Pack: packName, Err: cErr}, nil
	}

	entry := cachedPackIndex{
		idx:      parsedIdx,
		idxBytes: idxBytes,
	}
	alt.packMu.Lock()
	alt.cachedIdx[packName] = entry
	alt.packMu.Unlock()
	return entry, nil, nil
}

func (v *View) ensureRootIndexedPack(
	ctx context.Context,
	alt *alternateRoot,
	packName, stem, idxPath, packPath string,
	idxInfo cachedPackIndex,
) (*pack.IndexedPack, *CandidateFailure, error) {
	if alt == nil {
		return v.ensureIndexedPack(ctx, packName, stem, idxPath, packPath, idxInfo)
	}
	alt.packMu.Lock()
	if ip, ok := alt.cachedPacks[packName]; ok {
		alt.packMu.Unlock()
		return ip, nil, nil
	}
	alt.packMu.Unlock()

	packBytes, err := v.readObservedFrom(ctx, alt.tree, alt.redactedURL, packPath)
	if err != nil {
		if isTerminalReadError(ctx, err) {
			return nil, nil, err
		}
		return nil, &CandidateFailure{Root: alt.redactedURL, Path: packPath, Pack: packName, Err: err}, nil
	}

	nonNil := func(b []byte) []byte {
		if b == nil {
			return []byte{}
		}
		return b
	}
	var rep object.VerifyReport
	vErr := pack.VerifyPackfile(ctx, v.format, pack.VerifyInput{
		Stem:      stem,
		PackPath:  packPath,
		IdxPath:   idxPath,
		PackBytes: nonNil(packBytes),
		IdxBytes:  nonNil(idxInfo.idxBytes),
	}, &rep)
	if vErr != nil {
		if isTerminalReadError(ctx, vErr) {
			return nil, nil, vErr
		}
		cErr := &CorruptError{
			File:   packPath,
			Field:  "pack",
			Reason: vErr.Error(),
			Cause:  vErr,
		}
		return nil, &CandidateFailure{Root: alt.redactedURL, Path: packPath, Pack: packName, Err: cErr}, nil
	}
	if !rep.OK() {
		var damaged object.VerificationFinding
		for _, f := range rep.Findings {
			if f.Status == object.StatusDamaged {
				damaged = f
				break
			}
		}
		cErr := &CorruptError{
			File:   cmp.Or(damaged.Path, packPath),
			Offset: int64(damaged.Offset),
			Field:  damaged.Check,
			Reason: damaged.Observed,
		}
		return nil, &CandidateFailure{Root: alt.redactedURL, Path: packPath, Pack: packName, Err: cErr}, nil
	}

	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.PackName = stem
	ipOpts.ExternalBaseReader = v
	ip, oErr := pack.OpenIndexedPack(
		bytes.NewReader(packBytes),
		int64(len(packBytes)),
		idxInfo.idx,
		ipOpts,
	)
	if oErr != nil {
		cErr := &CorruptError{
			File:   packPath,
			Field:  "pack",
			Reason: oErr.Error(),
			Cause:  oErr,
		}
		return nil, &CandidateFailure{Root: alt.redactedURL, Path: packPath, Pack: packName, Err: cErr}, nil
	}

	alt.packMu.Lock()
	if existing, ok := alt.cachedPacks[packName]; ok {
		alt.packMu.Unlock()
		return existing, nil, nil
	}
	alt.cachedPacks[packName] = ip
	alt.packMu.Unlock()
	return ip, nil, nil
}

func (v *View) ensureInfoPacks(ctx context.Context) ([]string, *CandidateFailure, error) {
	v.packMu.Lock()
	if v.infoPacksLoaded {
		names := slices.Clone(v.packNames)
		v.packMu.Unlock()
		return names, nil, nil
	}
	v.packMu.Unlock()

	data, err := v.readObserved(ctx, "objects/info/packs")
	if err != nil {
		if errors.Is(err, ErrNoEntry) {
			v.packMu.Lock()
			v.infoPacksLoaded = true
			v.packNames = nil
			v.packMu.Unlock()
			return nil, nil, nil
		}
		if isTerminalReadError(ctx, err) {
			return nil, nil, err
		}
		return nil, &CandidateFailure{Path: "objects/info/packs", Err: err}, nil
	}

	names, decErr := DecodeInfoPacks(ctx, v.format, bytes.NewReader(data), v.bounds)
	if decErr != nil {
		// DecodeInfoPacks only fails on context cancellation or DecodeBounds
		// exhaustion, both of which are terminal
		return nil, nil, decErr
	}

	v.packMu.Lock()
	if !v.infoPacksLoaded {
		v.infoPacksLoaded = true
		v.packNames = names
	}
	out := slices.Clone(v.packNames)
	v.packMu.Unlock()
	return out, nil, nil
}

func (v *View) ensurePackIndex(ctx context.Context, packName, idxPath string) (cachedPackIndex, *CandidateFailure, error) {
	v.packMu.Lock()
	if cached, ok := v.cachedIdx[packName]; ok {
		v.packMu.Unlock()
		return cached, nil, nil
	}
	v.packMu.Unlock()

	idxBytes, err := v.readObserved(ctx, idxPath)
	if err != nil {
		if isTerminalReadError(ctx, err) {
			return cachedPackIndex{}, nil, err
		}
		return cachedPackIndex{}, &CandidateFailure{Path: idxPath, Pack: packName, Err: err}, nil
	}

	parsedIdx, pErr := pack.OpenIndexView(v.format, idxBytes)
	if pErr != nil {
		cErr := &CorruptError{
			File:   idxPath,
			Field:  "index",
			Reason: pErr.Error(),
			Cause:  pErr,
		}
		return cachedPackIndex{}, &CandidateFailure{Path: idxPath, Pack: packName, Err: cErr}, nil
	}

	entry := cachedPackIndex{
		idx:      parsedIdx,
		idxBytes: idxBytes,
	}
	v.packMu.Lock()
	v.cachedIdx[packName] = entry
	v.packMu.Unlock()
	return entry, nil, nil
}

func (v *View) ensureIndexedPack(
	ctx context.Context,
	packName, stem, idxPath, packPath string,
	idxInfo cachedPackIndex,
) (*pack.IndexedPack, *CandidateFailure, error) {
	v.packMu.Lock()
	if ip, ok := v.cachedPacks[packName]; ok {
		v.packMu.Unlock()
		return ip, nil, nil
	}
	v.packMu.Unlock()

	packBytes, err := v.readObserved(ctx, packPath)
	if err != nil {
		if isTerminalReadError(ctx, err) {
			return nil, nil, err
		}
		return nil, &CandidateFailure{Path: packPath, Pack: packName, Err: err}, nil
	}

	nonNil := func(b []byte) []byte {
		if b == nil {
			return []byte{}
		}
		return b
	}
	var rep object.VerifyReport
	vErr := pack.VerifyPackfile(ctx, v.format, pack.VerifyInput{
		Stem:      stem,
		PackPath:  packPath,
		IdxPath:   idxPath,
		PackBytes: nonNil(packBytes),
		IdxBytes:  nonNil(idxInfo.idxBytes),
	}, &rep)
	if vErr != nil {
		if isTerminalReadError(ctx, vErr) {
			return nil, nil, vErr
		}
		cErr := &CorruptError{
			File:   packPath,
			Field:  "pack",
			Reason: vErr.Error(),
			Cause:  vErr,
		}
		return nil, &CandidateFailure{Path: packPath, Pack: packName, Err: cErr}, nil
	}
	if !rep.OK() {
		var damaged object.VerificationFinding
		for _, f := range rep.Findings {
			if f.Status == object.StatusDamaged {
				damaged = f
				break
			}
		}
		cErr := &CorruptError{
			File:   cmp.Or(damaged.Path, packPath),
			Offset: int64(damaged.Offset),
			Field:  damaged.Check,
			Reason: damaged.Observed,
		}
		return nil, &CandidateFailure{Path: packPath, Pack: packName, Err: cErr}, nil
	}

	ipOpts := pack.DefaultIndexedPackOptions()
	ipOpts.PackName = stem
	ipOpts.ExternalBaseReader = v
	ip, oErr := pack.OpenIndexedPack(
		bytes.NewReader(packBytes),
		int64(len(packBytes)),
		idxInfo.idx,
		ipOpts,
	)
	if oErr != nil {
		cErr := &CorruptError{
			File:   packPath,
			Field:  "pack",
			Reason: oErr.Error(),
			Cause:  oErr,
		}
		return nil, &CandidateFailure{Path: packPath, Pack: packName, Err: cErr}, nil
	}

	v.packMu.Lock()
	if existing, ok := v.cachedPacks[packName]; ok {
		v.packMu.Unlock()
		return existing, nil, nil
	}
	v.cachedPacks[packName] = ip
	v.packMu.Unlock()
	return ip, nil, nil
}
