package transport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
)

// ServerExchange carries the carrier-decoded conversation kind, version
// parameters, and raw byte streams for one server-side [ServeUploadPack],
// [ServeReceivePack], or archive serving call.
type ServerExchange struct {
	Kind              ConversationKind
	AdvertiseOnly     bool
	Version           opt.Val[ProtocolVersion]
	ExtraParameters   []string
	AuthenticatedUser string
	PeerAddress       string
	RepositoryPath    string
	Reader            io.Reader
	Writer            io.Writer
	Closer            io.Closer
}

// ServerExchangeFromStream wraps a [ServerStream] (such as from
// [NewInMemoryStream]) as a continuous [ConversationStream] [ServerExchange]
// whose Closer closes srv when the serving call finishes.
func ServerExchangeFromStream(srv ServerStream, extraParams ...string) ServerExchange {
	if srv == nil {
		return ServerExchange{Kind: ConversationStream, ExtraParameters: slices.Clone(extraParams)}
	}
	return ServerExchange{
		Kind:            ConversationStream,
		ExtraParameters: slices.Clone(extraParams),
		Reader:          srv.Reader(),
		Writer:          srv.Writer(),
		Closer:          srv,
	}
}

// ReferenceSource combines the narrow read-only reference capabilities consumed
// by [ServeUploadPack], [ServeReceivePack], and [SnapshotServedView].
type ReferenceSource interface {
	reference.Reader
	reference.Scanner
}

// RefPredicate classifies whether a reference name matches a serving rule
// (such as hidden-reference exclusion).
type RefPredicate interface {
	MatchRef(name reference.Name) bool
}

// RefPredicateFunc adapts a plain function to [RefPredicate].
type RefPredicateFunc func(name reference.Name) bool

// MatchRef invokes f(name), returning false when f is nil.
func (f RefPredicateFunc) MatchRef(name reference.Name) bool {
	if f == nil {
		return false
	}
	return f(name)
}

func hasRefPredicate(p RefPredicate) bool {
	if p == nil {
		return false
	}
	if fn, ok := p.(RefPredicateFunc); ok && fn == nil {
		return false
	}
	return true
}

// ServedRef describes one reference inside an immutable [*ServedView] or client
// [ListResult].
type ServedRef struct {
	Name            reference.Name
	ID              object.ID
	Unborn          bool
	UnknownID       bool
	Unchanged       bool
	SymrefTarget    reference.Name
	HasSymref       bool
	PeeledID        object.ID
	HasPeeled       bool
	PeeledCertified bool
}

// ServedView is an immutable, concurrency-safe snapshot of the reference names,
// direct object IDs, within-view symbolic targets, and optional peeled tag
// targets exposed to one or more serving calls. [*ServedView] satisfies
// [object.Formatter], [reference.Reader], [reference.Scanner], and
// [reference.PeeledScanner] directly.
type ServedView struct {
	format  object.Format
	entries []ServedRef
	byName  map[string]int
}

var (
	_ object.Formatter        = (*ServedView)(nil)
	_ ReferenceSource         = (*ServedView)(nil)
	_ reference.PeeledScanner = (*ServedView)(nil)
)

// NewServedView constructs an immutable [*ServedView] in format from refs,
// sorting entries in unsigned-byte Name order, stripping any SymrefTarget that
// points outside the supplied served names, and rejecting format mismatches,
// invalid wire names, duplicate names, or non-HEAD unborn entries.
func NewServedView(format object.Format, refs ...ServedRef) (*ServedView, error) {
	if !format.Valid() {
		return nil, &InvalidServingPolicyError{
			Field:  "Format",
			Reason: fmt.Sprintf("invalid ServedView object format %v", format),
		}
	}
	for _, r := range refs {
		if r.ID.IsSet() && r.ID.Format() != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: r.ID.Format(), ID: r.ID}
		}
		if r.HasPeeled && r.PeeledID.IsSet() && r.PeeledID.Format() != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: r.PeeledID.Format(), ID: r.PeeledID}
		}
	}

	cleaned := make([]ServedRef, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, r := range refs {
		if _, err := ValidateWireRefName(r.Name.String(), "ServedRef.Name", pktline.DirectionWrite, ServiceUploadPack, ProtocolV0, true, "view", 0); err != nil {
			return nil, &InvalidServingPolicyError{
				Field:  "ServedView",
				Value:  r.Name.String(),
				Reason: err.Error(),
				Cause:  err,
			}
		}
		if _, dup := seen[r.Name.String()]; dup {
			return nil, &InvalidServingPolicyError{
				Field:  "ServedView",
				Value:  r.Name.String(),
				Reason: fmt.Sprintf("duplicate reference %q in ServedView", r.Name),
			}
		}
		seen[r.Name.String()] = struct{}{}

		if r.UnknownID {
			return nil, &InvalidServingPolicyError{
				Field:  "ServedView",
				Value:  r.Name.String(),
				Reason: fmt.Sprintf("ServedRef %q with UnknownID cannot be placed in a server ServedView", r.Name),
			}
		}
		if r.Unborn {
			if r.Name.String() != "HEAD" || !r.HasSymref || r.ID.IsSet() || r.HasPeeled {
				return nil, &InvalidServingPolicyError{
					Field:  "ServedView",
					Value:  r.Name.String(),
					Reason: "unborn ServedRef must be HEAD with a symbolic target and no object ID",
				}
			}
		} else {
			if !r.ID.IsSet() || r.ID.IsNull() {
				return nil, &InvalidServingPolicyError{
					Field:  "ServedView",
					Value:  r.Name.String(),
					Reason: fmt.Sprintf("ServedRef %q must have a non-null direct ID", r.Name),
				}
			}
		}
		if r.HasSymref {
			if _, err := ValidateWireRefName(r.SymrefTarget.String(), "ServedRef.SymrefTarget", pktline.DirectionWrite, ServiceUploadPack, ProtocolV0, true, "view", 0); err != nil {
				return nil, &InvalidServingPolicyError{
					Field:  "ServedView",
					Value:  r.SymrefTarget.String(),
					Reason: err.Error(),
					Cause:  err,
				}
			}
		}
		if r.HasPeeled {
			if !r.PeeledID.IsSet() || r.PeeledID.IsNull() {
				return nil, &InvalidServingPolicyError{
					Field:  "ServedView",
					Value:  r.Name.String(),
					Reason: fmt.Sprintf("ServedRef %q has unset or null PeeledID", r.Name),
				}
			}
			r.PeeledCertified = true
		}
		cleaned = append(cleaned, r)
	}

	// Never expose symbolic targets outside the served names unless unborn HEAD
	// targets an unborn branch name not hidden from view.
	for i := range cleaned {
		if cleaned[i].HasSymref && !cleaned[i].Unborn {
			if _, inView := seen[cleaned[i].SymrefTarget.String()]; !inView {
				cleaned[i].SymrefTarget = reference.Name{}
				cleaned[i].HasSymref = false
			}
		}
	}

	slices.SortFunc(cleaned, func(a, b ServedRef) int {
		return reference.Compare(a.Name, b.Name)
	})
	byName := make(map[string]int, len(cleaned))
	for i, r := range cleaned {
		byName[r.Name.String()] = i
	}
	return &ServedView{
		format:  format,
		entries: cleaned,
		byName:  byName,
	}, nil
}

// Format returns the hash format of v.
func (v *ServedView) Format() object.Format {
	if v == nil {
		return object.FormatUnset
	}
	return v.format
}

// Entries returns a defensive copy of all [ServedRef] records in v in ascending
// unsigned-byte Name order.
func (v *ServedView) Entries() []ServedRef {
	if v == nil || len(v.entries) == 0 {
		return nil
	}
	return slices.Clone(v.entries)
}

// Entry looks up name in v.
func (v *ServedView) Entry(name reference.Name) (ServedRef, bool) {
	if v == nil {
		return ServedRef{}, false
	}
	idx, ok := v.byName[name.String()]
	if !ok {
		return ServedRef{}, false
	}
	return v.entries[idx], true
}

// Lookup implements [reference.Reader] strictly over v's served references.
func (v *ServedView) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ServedView.Lookup is misuse")
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	ent, ok := v.Entry(name)
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if ent.HasSymref {
		return reference.NewSymbolic(ent.SymrefTarget)
	}
	if ent.HasPeeled {
		return reference.NewDirectPeeled(ent.ID, ent.PeeledID)
	}
	return reference.NewDirect(ent.ID)
}

// Each implements [reference.Scanner] strictly over v's served references in
// ascending unsigned-byte Name order.
func (v *ServedView) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("transport: nil context.Context in ServedView.Each is misuse")
	}
	if fn == nil {
		panic("transport: nil callback in ServedView.Each is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if v == nil || strings.IndexByte(prefix, 0) >= 0 {
		return nil
	}
	for _, ent := range v.entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw := ent.Name.String()
		if !strings.HasPrefix(raw, prefix) {
			continue
		}
		var val reference.Value
		var vErr error
		if ent.HasSymref {
			val, vErr = reference.NewSymbolic(ent.SymrefTarget)
		} else if ent.HasPeeled {
			val, vErr = reference.NewDirectPeeled(ent.ID, ent.PeeledID)
		} else {
			val, vErr = reference.NewDirect(ent.ID)
		}
		if vErr != nil {
			return vErr
		}
		if err := fn(reference.Ref{
			Name:          raw,
			ValidName:     ent.Name,
			Value:         val,
			PeelCertified: !ent.Unborn && !ent.HasSymref && ent.PeeledCertified,
		}); err != nil {
			return err
		}
	}
	return nil
}

// EachPeeled implements [reference.PeeledScanner] over v.
func (v *ServedView) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return v.Each(ctx, prefix, fn)
}

// SnapshotServedView captures an immutable [*ServedView] from src (and optional
// objs when peelTags is true), using [reference.PeeledScanner] via
// [reference.UnwrapAs] when available so pre-recorded peeled targets and
// [reference.Ref.PeelCertified] entries skip [object.Reader] lookups, and
// disabling fetch-on-miss on any fallback tag peeling.
func SnapshotServedView(
	ctx context.Context,
	format object.Format,
	src ReferenceSource,
	objs object.Reader,
	peelTags bool,
	isHidden RefPredicate,
) (*ServedView, error) {
	if ctx == nil {
		panic("transport: nil context.Context in SnapshotServedView is misuse")
	}
	if !format.Valid() {
		return nil, &InvalidServingPolicyError{Field: "Format", Reason: "invalid format"}
	}
	if src == nil {
		return nil, &InvalidServingPolicyError{Field: "References", Reason: "nil ReferenceSource"}
	}
	if sv, ok := src.(*ServedView); ok && sv != nil && !hasRefPredicate(isHidden) {
		if sv.format != format {
			return nil, &object.FormatMismatchError{Expected: format, Actual: sv.format}
		}
		if !peelTags || objs == nil {
			return sv, nil
		}
		// Check whether all entries already have peeled/certified info.
		allCertified := true
		for _, e := range sv.entries {
			if !e.Unborn && !e.HasPeeled && !e.PeeledCertified {
				allCertified = false
				break
			}
		}
		if allCertified {
			return sv, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	noFetchCtx := promisor.WithoutFetch(ctx)
	var rawRefs []reference.Ref
	scanFn := src.Each
	if peelTags {
		if ps, ok := reference.UnwrapAs[reference.PeeledScanner](src); ok {
			scanFn = ps.EachPeeled
		}
	}

	if err := scanFn(noFetchCtx, "", func(r reference.Ref) error {
		if r.Broken {
			return &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
		}
		rawRefs = append(rawRefs, r)
		return nil
	}); err != nil {
		return nil, err
	}

	// Build raw map for fast within-snapshot symbolic resolution without a second store scan.
	rawByName := make(map[string]reference.Ref, len(rawRefs))
	for _, r := range rawRefs {
		rawByName[r.Name] = r
	}
	// Also probe explicit "HEAD" via Lookup if Each omitted root symrefs (e.g. under a scan filter).
	if headName, hErr := reference.NewName("HEAD"); hErr == nil {
		if _, hasHead := rawByName["HEAD"]; !hasHead {
			if hv, lErr := src.Lookup(noFetchCtx, headName); lErr == nil {
				rawRefs = append(rawRefs, reference.Ref{
					Name:      "HEAD",
					ValidName: headName,
					Value:     hv,
				})
				rawByName["HEAD"] = rawRefs[len(rawRefs)-1]
			} else if !errors.Is(lErr, reference.ErrNotExist) && !errors.Is(lErr, reference.ErrInvalidName) {
				return nil, lErr
			}
		}
	}

	memStore := snapshotMapReader{byName: rawByName}
	hidden := func(n reference.Name) bool {
		return hasRefPredicate(isHidden) && isHidden.MatchRef(n)
	}
	visibleNames := make(map[string]bool, len(rawRefs))
	for _, r := range rawRefs {
		vName := r.ValidName
		if vName.IsZero() {
			var err error
			vName, err = reference.NewName(r.Name)
			if err != nil {
				continue
			}
		}
		if hidden(vName) {
			continue
		}
		visibleNames[vName.String()] = true
	}

	var served []ServedRef
	for _, r := range rawRefs {
		if err := noFetchCtx.Err(); err != nil {
			return nil, err
		}
		vName := r.ValidName
		if vName.IsZero() {
			var err error
			vName, err = reference.NewName(r.Name)
			if err != nil {
				continue
			}
		}
		if !visibleNames[vName.String()] {
			continue
		}
		if _, err := ValidateWireRefName(vName.String(), "Ref.Name", pktline.DirectionWrite, ServiceUploadPack, ProtocolV0, true, "advertisement", 0); err != nil {
			continue
		}

		var sr ServedRef
		sr.Name = vName

		if r.Value.IsDirect() {
			id := r.Value.TargetID()
			if !id.IsSet() || id.IsNull() {
				continue
			}
			if id.Format() != format {
				return nil, &object.FormatMismatchError{Expected: format, Actual: id.Format(), ID: id}
			}
			sr.ID = id
			if pID, hasP := r.Value.PeeledID(); hasP && pID.IsSet() && !pID.IsNull() {
				if pID.Format() != format {
					return nil, &object.FormatMismatchError{Expected: format, Actual: pID.Format(), ID: pID}
				}
				sr.PeeledID = pID
				sr.HasPeeled = true
				sr.PeeledCertified = true
			} else if r.PeelCertified {
				sr.PeeledCertified = true
			} else if peelTags && objs != nil {
				pID, peeled, pErr := peelTagObjectStrict(noFetchCtx, objs, id)
				if pErr != nil {
					return nil, pErr
				}
				if peeled {
					sr.PeeledID = pID
					sr.HasPeeled = true
				}
				sr.PeeledCertified = true
			}
			served = append(served, sr)
			continue
		}

		if r.Value.IsSymbolic() {
			immTarget := r.Value.Target()
			res, resErr := resolveInSnapshotMap(memStore, vName)
			if resErr != nil {
				if errors.Is(resErr, reference.ErrUnresolvable) || errors.Is(resErr, reference.ErrNotExist) {
					continue
				}
				return nil, resErr
			}
			if res.Unborn {
				if vName.String() != "HEAD" {
					continue
				}
				// Advertise unborn HEAD only when it directly targets a single-hop,
				// non-hidden unborn branch name (never leaking hidden or intermediate
				// non-HEAD unborn symrefs).
				if immTarget != res.Name || hidden(immTarget) {
					continue
				}
				hiddenHop := false
				for _, hop := range res.Chain {
					if hidden(hop) {
						hiddenHop = true
						break
					}
				}
				if hiddenHop {
					continue
				}
				sr.Unborn = true
				sr.SymrefTarget = immTarget
				sr.HasSymref = true
				served = append(served, sr)
				continue
			}
			if res.ID.Format() != format {
				return nil, &object.FormatMismatchError{Expected: format, Actual: res.ID.Format(), ID: res.ID}
			}
			sr.ID = res.ID
			// Advertise symref target ONLY if the target (and every hop) is in the visible served view!
			if visibleNames[immTarget.String()] && allChainVisible(res.Chain, visibleNames) {
				sr.SymrefTarget = immTarget
				sr.HasSymref = true
			}
			if peelTags && objs != nil {
				// Check if resolved leaf ref in rawByName already carried peeled info.
				if leafRef, ok := rawByName[res.Name.String()]; ok && leafRef.Value.IsDirect() {
					if pID, hasP := leafRef.Value.PeeledID(); hasP && pID.IsSet() && !pID.IsNull() {
						sr.PeeledID = pID
						sr.HasPeeled = true
						sr.PeeledCertified = true
					} else if leafRef.PeelCertified {
						sr.PeeledCertified = true
					}
				}
				if !sr.PeeledCertified {
					pID, peeled, pErr := peelTagObjectStrict(noFetchCtx, objs, res.ID)
					if pErr != nil {
						return nil, pErr
					}
					if peeled {
						sr.PeeledID = pID
						sr.HasPeeled = true
					}
					sr.PeeledCertified = true
				}
			}
			served = append(served, sr)
		}
	}

	return NewServedView(format, served...)
}

type snapshotMapReader struct {
	byName map[string]reference.Ref
}

func (m snapshotMapReader) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	r, ok := m.byName[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return r.Value, nil
}

func resolveInSnapshotMap(m snapshotMapReader, start reference.Name) (reference.Resolution, error) {
	return reference.ResolveWithOptions(context.Background(), m, start, reference.ResolveOptions{MaxSymrefDepth: 64, Validator: reference.AllowAllValidator()})
}

func allChainVisible(chain []reference.Name, visible map[string]bool) bool {
	for _, n := range chain {
		if !visible[n.String()] {
			return false
		}
	}
	return true
}

func peelTagObjectStrict(noFetchCtx context.Context, objs object.Reader, id object.ID) (object.ID, bool, error) {
	firstObj, err := objs.Object(noFetchCtx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return object.ID{}, false, nil
		}
		return object.ID{}, false, err
	}
	if firstObj.Kind() != object.KindTag {
		return object.ID{}, false, nil
	}
	visited := map[object.ID]bool{id: true}
	cur := firstObj
	for {
		tag, ok := cur.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
			if wErr != nil {
				return object.ID{}, false, wErr
			}
			tag = wrapped.(object.Tag)
		}
		target, tErr := tag.Target(noFetchCtx)
		if tErr != nil {
			if errors.Is(tErr, object.ErrNotFound) || errors.Is(tErr, promisor.ErrPromised) {
				return object.ID{}, false, nil
			}
			return object.ID{}, false, tErr
		}
		nextID := target.ID()
		if visited[nextID] {
			return object.ID{}, false, &object.CorruptError{ID: id, Detail: "tag cycle while peeling served reference"}
		}
		visited[nextID] = true
		nextObj, nErr := objs.Object(noFetchCtx, nextID)
		if nErr != nil {
			if errors.Is(nErr, object.ErrNotFound) || errors.Is(nErr, promisor.ErrPromised) {
				return object.ID{}, false, nil
			}
			return object.ID{}, false, nErr
		}
		if nextObj.Kind() != object.KindTag {
			return nextObj.ID(), true, nil
		}
		cur = nextObj
	}
}

// IDPolicy selects the uniform served-view object-authority level across
// [ServeUploadPack], [ServeReceivePack], and archive serving.
//
// Zero ([IDPolicyUnset]) defaults to [IDPolicyWithinView] unless
// [UploadPackOptions.NativeAuthority] is configured.
type IDPolicy uint8

const (
	// IDPolicyUnset leaves the policy unset so callers inherit [IDPolicyWithinView] (or native authority when configured).
	IDPolicyUnset IDPolicy = 0
	// IDPolicyWithinView admits objects reachable within the served reference view.
	IDPolicyWithinView IDPolicy = 1
	// IDPolicyTipsOnly restricts explicit object requests to advertised reference tips.
	IDPolicyTipsOnly IDPolicy = 2
	// IDPolicyAnythingInStore admits any object present in the backing object store.
	IDPolicyAnythingInStore IDPolicy = 3
)

// Valid reports whether p is a defined [IDPolicy] constant.
func (p IDPolicy) Valid() bool {
	return p <= IDPolicyAnythingInStore
}

// String returns the canonical name of p.
func (p IDPolicy) String() string {
	switch p {
	case IDPolicyUnset:
		return "unset"
	case IDPolicyWithinView:
		return "within-view"
	case IDPolicyTipsOnly:
		return "tips-only"
	case IDPolicyAnythingInStore:
		return "anything-in-store"
	default:
		return fmt.Sprintf("IDPolicy(%d)", p)
	}
}

// ProofPolicy selects how view-restricted membership checks prove non-tip
// object reachability.
//
// Zero ([ProofPolicyExact]) uses indexed evidence when available and falls back
// to bounded authoritative traversal; [ProofPolicyIndexedOnly] requires indexed
// evidence and reports inconclusive proof when no corresponding index covers
// the query without walking raw trees.
type ProofPolicy uint8

const (
	// ProofPolicyExact uses indexed membership evidence when available and falls back to bounded traversal.
	ProofPolicyExact ProofPolicy = 0
	// ProofPolicyIndexedOnly requires indexed membership evidence without walking raw trees.
	ProofPolicyIndexedOnly ProofPolicy = 1
)

// Valid reports whether p is a defined [ProofPolicy] constant.
func (p ProofPolicy) Valid() bool {
	return p <= ProofPolicyIndexedOnly
}

// String returns the canonical name of p.
func (p ProofPolicy) String() string {
	switch p {
	case ProofPolicyExact:
		return "exact"
	case ProofPolicyIndexedOnly:
		return "indexed-only"
	default:
		return fmt.Sprintf("ProofPolicy(%d)", p)
	}
}

// MembershipBounds bounds the aggregate object/commit visits consumed while
// proving view-restricted object membership within a single serving call.
//
// Zero MaxVisitedObjects permits zero authoritative traversal visits; use
// [DefaultMembershipBounds] for standard finite bounds.
type MembershipBounds struct {
	MaxVisitedObjects int64
}

// DefaultMembershipBounds returns standard finite [MembershipBounds].
func DefaultMembershipBounds() MembershipBounds {
	return MembershipBounds{
		MaxVisitedObjects: 262144,
	}
}

// ProofDisposition classifies the outcome of evaluating one object ID's
// membership in a [*ServedView].
type ProofDisposition uint8

const (
	// ProofAdmittedTip indicates that the object was admitted directly as a served tip or peeled tag target.
	ProofAdmittedTip ProofDisposition = 1
	// ProofAdmittedIndexed indicates that reachability was proved from indexed accelerator data.
	ProofAdmittedIndexed ProofDisposition = 2
	// ProofAdmittedTraversal indicates that reachability was proved by bounded object/commit traversal.
	ProofAdmittedTraversal ProofDisposition = 3
	// ProofAdmittedStorePresent indicates that the object was admitted by store presence under [IDPolicyAnythingInStore].
	ProofAdmittedStorePresent ProofDisposition = 4
	// ProofAdmittedNative indicates that the object was admitted under a configured native authority profile.
	ProofAdmittedNative ProofDisposition = 5
	// ProofAbsent indicates that the object does not exist in the store or proved unreachable from the served view.
	ProofAbsent ProofDisposition = 6
	// ProofOutsidePolicy indicates that the object is disallowed by the active [IDPolicy].
	ProofOutsidePolicy ProofDisposition = 7
	// ProofInconclusive indicates that membership could not be proved within the active [ProofPolicy] or visit bounds.
	ProofInconclusive ProofDisposition = 8
)

// String returns the canonical name of d.
func (d ProofDisposition) String() string {
	switch d {
	case ProofAdmittedTip:
		return "admitted-tip"
	case ProofAdmittedIndexed:
		return "admitted-indexed"
	case ProofAdmittedTraversal:
		return "admitted-traversal"
	case ProofAdmittedStorePresent:
		return "admitted-store-present"
	case ProofAdmittedNative:
		return "admitted-native"
	case ProofAbsent:
		return "absent"
	case ProofOutsidePolicy:
		return "outside-policy"
	case ProofInconclusive:
		return "inconclusive"
	default:
		return fmt.Sprintf("ProofDisposition(%d)", d)
	}
}

// Admitted reports whether d grants access to the evaluated object.
func (d ProofDisposition) Admitted() bool {
	switch d {
	case ProofAdmittedTip, ProofAdmittedIndexed, ProofAdmittedTraversal, ProofAdmittedStorePresent, ProofAdmittedNative:
		return true
	default:
		return false
	}
}

// ObjectMembershipRecord records the proof disposition for one evaluated
// client-supplied or offered object ID.
type ObjectMembershipRecord struct {
	Route        string
	ID           object.ID
	Disposition  ProofDisposition
	HiddenAccess bool
}

// MembershipQuery describes an optional caller-supplied membership-index query
// against a [*ServedView]'s root tips.
type MembershipQuery struct {
	View  *ServedView
	Roots []object.ID
	ID    object.ID
	Kind  object.Kind
}

// MembershipAnswer reports a [MembershipProvider]'s answer: Known=false means
// the index cannot conclusively decide membership (falling back to traversal
// under [ProofPolicyExact] or reporting [ProofInconclusive] under
// [ProofPolicyIndexedOnly]).
type MembershipAnswer struct {
	Known  bool
	Member bool
}

// MembershipProvider is an optional capability for answering view-membership
// queries from precomputed indices without authoritative tree walks.
type MembershipProvider interface {
	CheckMembership(ctx context.Context, q MembershipQuery) (MembershipAnswer, error)
}

// MembershipProviderFunc adapts a plain function to [MembershipProvider].
type MembershipProviderFunc func(ctx context.Context, q MembershipQuery) (MembershipAnswer, error)

// CheckMembership invokes f(ctx, q), returning Known=false when f is nil.
func (f MembershipProviderFunc) CheckMembership(ctx context.Context, q MembershipQuery) (MembershipAnswer, error) {
	if ctx == nil {
		panic("transport: nil context.Context in MembershipProviderFunc.CheckMembership is misuse")
	}
	if f == nil {
		return MembershipAnswer{}, nil
	}
	if err := ctx.Err(); err != nil {
		return MembershipAnswer{}, err
	}
	return f(ctx, q)
}

// NativeUploadAuthority explicitly selects native Git upload-pack's per-route
// object-access and hidden-ref capability rules when configured on
// [UploadPackOptions].
type NativeUploadAuthority struct {
	AllReferences            ReferenceSource
	IsHidden                 RefPredicate
	AllowTipSHA1InWant       bool
	AllowReachableSHA1InWant bool
	AllowAnySHA1InWant       bool
}

type membershipEvaluator struct {
	service      Service
	version      ProtocolVersion
	hasVersion   bool
	objs         object.Reader
	view         *ServedView
	proofPolicy  ProofPolicy
	bounds       MembershipBounds
	provider     MembershipProvider
	objAccel     revision.ObjectReachabilityAccelerator
	visitedUsed  int64
	records      []ObjectMembershipRecord
	tipIDs       map[object.ID]bool
	roots        []object.ID
	commitTips   []object.Commit
	tipsLoaded   bool
	tagLinks     map[object.ID]bool
	tagsLoaded   bool
	reachSet     map[object.ID]bool
	reachBuilt   bool
	reachIndexed bool
}

func newMembershipEvaluator(
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	objs object.Reader,
	view *ServedView,
	proofPolicy ProofPolicy,
	bounds MembershipBounds,
	provider MembershipProvider,
	objAccel revision.ObjectReachabilityAccelerator,
) *membershipEvaluator {
	tips := make(map[object.ID]bool)
	var roots []object.ID
	if view != nil {
		for _, r := range view.entries {
			if !r.Unborn && r.ID.IsSet() && !r.ID.IsNull() {
				if !tips[r.ID] {
					tips[r.ID] = true
					roots = append(roots, r.ID)
				}
			}
		}
	}
	if objAccel == nil && objs != nil {
		if a, ok := object.UnwrapAs[revision.ObjectReachabilityAccelerator](objs); ok {
			objAccel = a
		}
	}
	return &membershipEvaluator{
		service:     service,
		version:     version,
		hasVersion:  hasVersion,
		objs:        objs,
		view:        view,
		proofPolicy: proofPolicy,
		bounds:      bounds,
		provider:    provider,
		objAccel:    objAccel,
		tipIDs:      tips,
		roots:       roots,
	}
}

func (m *membershipEvaluator) record(route string, id object.ID, disp ProofDisposition, hidden bool) ProofDisposition {
	m.records = append(m.records, ObjectMembershipRecord{
		Route:        route,
		ID:           id,
		Disposition:  disp,
		HiddenAccess: hidden,
	})
	return disp
}

func (m *membershipEvaluator) consumeVisit(n int64) bool {
	if m.bounds.MaxVisitedObjects < 0 {
		return false
	}
	if m.visitedUsed+n > m.bounds.MaxVisitedObjects {
		m.visitedUsed = m.bounds.MaxVisitedObjects + 1
		return false
	}
	m.visitedUsed += n
	return true
}

func (m *membershipEvaluator) ensureTagLinksAndCommitTips(noFetchCtx context.Context) (complete bool, err error) {
	if m.tipsLoaded && m.tagsLoaded {
		return true, nil
	}
	m.tagLinks = make(map[object.ID]bool)
	var commitTips []object.Commit
	seenCommit := make(map[object.ID]bool)

	for _, rootID := range m.roots {
		if err := noFetchCtx.Err(); err != nil {
			return false, err
		}
		if !m.consumeVisit(1) {
			return false, nil
		}
		obj, oErr := m.objs.Object(noFetchCtx, rootID)
		if oErr != nil {
			if errors.Is(oErr, object.ErrNotFound) || errors.Is(oErr, promisor.ErrPromised) {
				continue
			}
			return false, oErr
		}
		cur := obj
		visitedTags := map[object.ID]bool{cur.ID(): true}
		for cur.Kind() == object.KindTag {
			m.tagLinks[cur.ID()] = true
			tag, ok := cur.(object.Tag)
			if !ok {
				wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, m.objs)
				if wErr != nil {
					return false, wErr
				}
				tag = wrapped.(object.Tag)
			}
			tgt, tErr := tag.Target(noFetchCtx)
			if tErr != nil {
				if errors.Is(tErr, object.ErrNotFound) || errors.Is(tErr, promisor.ErrPromised) {
					cur = nil
					break
				}
				return false, tErr
			}
			if visitedTags[tgt.ID()] {
				cur = nil
				break
			}
			visitedTags[tgt.ID()] = true
			if !m.consumeVisit(1) {
				return false, nil
			}
			nxt, nErr := m.objs.Object(noFetchCtx, tgt.ID())
			if nErr != nil {
				if errors.Is(nErr, object.ErrNotFound) || errors.Is(nErr, promisor.ErrPromised) {
					cur = nil
					break
				}
				return false, nErr
			}
			cur = nxt
		}
		if cur != nil && cur.Kind() == object.KindCommit && !seenCommit[cur.ID()] {
			seenCommit[cur.ID()] = true
			if cm, ok := cur.(object.Commit); ok {
				commitTips = append(commitTips, cm)
			} else if wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindCommit, cur, m.objs); wErr == nil {
				commitTips = append(commitTips, wrapped.(object.Commit))
			}
		}
	}
	m.commitTips = commitTips
	m.tipsLoaded = true
	m.tagsLoaded = true
	return true, nil
}

// checkCommitReachableGraphOnly checks commit reachability from m.commitTips
// using Commit.Parents only, without reading commit messages, identities, or
// signatures.
func (m *membershipEvaluator) checkCommitReachableGraphOnly(noFetchCtx context.Context, target object.Commit) (disp ProofDisposition, err error) {
	okTips, err := m.ensureTagLinksAndCommitTips(noFetchCtx)
	if err != nil {
		return 0, err
	}
	if !okTips {
		return ProofInconclusive, nil
	}
	if m.provider != nil {
		ans, pErr := m.provider.CheckMembership(noFetchCtx, MembershipQuery{
			View:  m.view,
			Roots: slices.Clone(m.roots),
			ID:    target.ID(),
			Kind:  object.KindCommit,
		})
		if pErr != nil {
			return 0, &ServingFunctionFailedError{
				Service:    m.service,
				Version:    m.version,
				HasVersion: m.hasVersion,
				Phase:      "membership",
				Role:       "MembershipProvider",
				ID:         target.ID(),
				Reason:     pErr.Error(),
				Cause:      pErr,
			}
		}
		if ans.Known {
			if ans.Member {
				return ProofAdmittedIndexed, nil
			}
			return ProofOutsidePolicy, nil
		}
	}
	if m.proofPolicy == ProofPolicyIndexedOnly {
		// Check whether commit-graph accelerator is attached to m.objs; if not,
		// indexed-only cannot walk raw commits.
		if _, hasGraph := lookupCommitGraphCapability(m.objs); !hasGraph {
			return ProofInconclusive, nil
		}
	}
	for _, tip := range m.commitTips {
		if tip.ID() == target.ID() {
			return ProofAdmittedTip, nil
		}
	}
	// Bounded BFS from m.commitTips using Commit.Parents (which uses commit-graph
	// topology when attached to m.objs without reading commit messages/identities).
	visited := make(map[object.ID]bool, len(m.commitTips))
	queue := make([]object.Commit, 0, len(m.commitTips))
	for _, tip := range m.commitTips {
		if !visited[tip.ID()] {
			visited[tip.ID()] = true
			queue = append(queue, tip)
		}
	}
	for len(queue) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return 0, err
		}
		cur := queue[0]
		queue = queue[1:]
		if !m.consumeVisit(1) {
			return ProofInconclusive, nil
		}
		if cur.ID() == target.ID() {
			if m.proofPolicy == ProofPolicyIndexedOnly {
				return ProofAdmittedIndexed, nil
			}
			return ProofAdmittedTraversal, nil
		}
		parents, pErr := cur.Parents(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return 0, pErr
		}
		for _, p := range parents {
			if p.ID() == target.ID() {
				if m.proofPolicy == ProofPolicyIndexedOnly {
					return ProofAdmittedIndexed, nil
				}
				return ProofAdmittedTraversal, nil
			}
			if !visited[p.ID()] {
				visited[p.ID()] = true
				queue = append(queue, p)
			}
		}
	}
	return ProofOutsidePolicy, nil
}

func lookupCommitGraphCapability(objs object.Reader) (revision.GraphAccelerator, bool) {
	return object.UnwrapAs[revision.GraphAccelerator](objs)
}

func (m *membershipEvaluator) checkTreeOrBlobMembership(noFetchCtx context.Context, id object.ID, kind object.Kind) (ProofDisposition, error) {
	if m.provider != nil {
		ans, pErr := m.provider.CheckMembership(noFetchCtx, MembershipQuery{
			View:  m.view,
			Roots: slices.Clone(m.roots),
			ID:    id,
			Kind:  kind,
		})
		if pErr != nil {
			return 0, &ServingFunctionFailedError{
				Service:    m.service,
				Version:    m.version,
				HasVersion: m.hasVersion,
				Phase:      "membership",
				Role:       "MembershipProvider",
				ID:         id,
				Reason:     pErr.Error(),
				Cause:      pErr,
			}
		}
		if ans.Known {
			if ans.Member {
				return ProofAdmittedIndexed, nil
			}
			return ProofOutsidePolicy, nil
		}
	}

	if m.reachBuilt {
		if m.reachSet[id] {
			if m.reachIndexed {
				return ProofAdmittedIndexed, nil
			}
			return ProofAdmittedTraversal, nil
		}
		return ProofOutsidePolicy, nil
	}

	okTips, err := m.ensureTagLinksAndCommitTips(noFetchCtx)
	if err != nil {
		return 0, err
	}
	if !okTips {
		return ProofInconclusive, nil
	}

	// Build explicit roots for non-commit tips (e.g. direct tree/blob/tag refs).
	var explicitRoots []revision.ExplicitRoot
	for _, rootID := range m.roots {
		explicitRoots = append(explicitRoots, revision.ExplicitIDRoot(rootID))
	}

	if m.proofPolicy == ProofPolicyIndexedOnly {
		if m.objAccel == nil {
			return ProofInconclusive, nil
		}
		// Require accelerator execution without falling back to unindexed tree walk.
		usedAccel := false
		reach := make(map[object.ID]bool)
		wrappedAccel := revision.ObjectReachabilityAcceleratorFunc(func(aCtx context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
			plan, ok, aErr := m.objAccel.AccelerateObjectWalk(aCtx, req)
			if aErr != nil || !ok {
				return plan, ok, aErr
			}
			usedAccel = true
			return plan, true, nil
		})
		errStopNoAccel := errors.New("indexed-only proof unavailable")
		def := revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:  slices.Clone(m.commitTips),
				Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
			},
			Roots: explicitRoots,
			Options: revision.ObjectWalkOptions{
				MissingPolicy: revision.MissingOmit,
				PathMode:      revision.ObjectPathsNone,
				Accelerator:   wrappedAccel,
			},
		}
		_, wErr := revision.WalkObjects(noFetchCtx, m.objs, def, func(ent revision.ObjectWalkEntry) error {
			if !usedAccel {
				return errStopNoAccel
			}
			if !m.consumeVisit(1) {
				return errStopNoAccel
			}
			reach[ent.ID] = true
			return nil
		})
		if wErr != nil {
			if errors.Is(wErr, errStopNoAccel) {
				return ProofInconclusive, nil
			}
			return 0, wErr
		}
		if !usedAccel && (len(m.commitTips) > 0 || len(explicitRoots) > 0) {
			return ProofInconclusive, nil
		}
		m.reachSet = reach
		m.reachBuilt = true
		m.reachIndexed = true
		if reach[id] {
			return ProofAdmittedIndexed, nil
		}
		return ProofOutsidePolicy, nil
	}

	// ProofPolicyExact: use accelerator when available or bounded authoritative traversal.
	reach := make(map[object.ID]bool)
	usedAccel := false
	var accel revision.ObjectReachabilityAccelerator
	if m.objAccel != nil {
		accel = revision.ObjectReachabilityAcceleratorFunc(func(aCtx context.Context, req revision.ObjectAccelerationRequest) (revision.ObjectAccelerationPlan, bool, error) {
			plan, ok, aErr := m.objAccel.AccelerateObjectWalk(aCtx, req)
			if aErr == nil && ok {
				usedAccel = true
			}
			return plan, ok, aErr
		})
	}
	errBoundExhausted := errors.New("membership proof visit bound exhausted")
	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:  slices.Clone(m.commitTips),
			Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
		},
		Roots: explicitRoots,
		Options: revision.ObjectWalkOptions{
			MissingPolicy: revision.MissingOmit,
			PathMode:      revision.ObjectPathsNone,
			Accelerator:   accel,
		},
	}
	_, wErr := revision.WalkObjects(noFetchCtx, m.objs, def, func(ent revision.ObjectWalkEntry) error {
		if !m.consumeVisit(1) {
			return errBoundExhausted
		}
		reach[ent.ID] = true
		return nil
	})
	if wErr != nil {
		if errors.Is(wErr, errBoundExhausted) {
			return ProofInconclusive, nil
		}
		return 0, wErr
	}
	m.reachSet = reach
	m.reachBuilt = true
	m.reachIndexed = usedAccel
	if reach[id] {
		if usedAccel {
			return ProofAdmittedIndexed, nil
		}
		return ProofAdmittedTraversal, nil
	}
	return ProofOutsidePolicy, nil
}

// EvaluateID evaluates id on route ("want", "object-info", "have", "shallow",
// "deepen-not", "sparse-blob", "thin-base", or "verify") under uniform
// IDPolicy.
func (m *membershipEvaluator) evaluateUniform(
	noFetchCtx context.Context,
	route string,
	id object.ID,
	idPolicy IDPolicy,
) (object.Object, ProofDisposition, error) {
	restrictToTips := idPolicy == IDPolicyTipsOnly && (route == "want" || route == "object-info")
	if restrictToTips && !m.tipIDs[id] {
		return nil, m.record(route, id, ProofOutsidePolicy, false), nil
	}

	obj, err := m.objs.Object(noFetchCtx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, m.record(route, id, ProofAbsent, false), nil
		}
		return nil, 0, err
	}

	if idPolicy == IDPolicyAnythingInStore {
		if m.tipIDs[id] {
			return obj, m.record(route, id, ProofAdmittedTip, false), nil
		}
		return obj, m.record(route, id, ProofAdmittedStorePresent, false), nil
	}

	if m.tipIDs[id] {
		return obj, m.record(route, id, ProofAdmittedTip, false), nil
	}

	switch obj.Kind() {
	case object.KindTag:
		okTags, tErr := m.ensureTagLinksAndCommitTips(noFetchCtx)
		if tErr != nil {
			return nil, 0, tErr
		}
		if !okTags {
			return nil, m.record(route, id, ProofInconclusive, false), nil
		}
		if m.tagLinks[id] {
			return obj, m.record(route, id, ProofAdmittedTraversal, false), nil
		}
		return nil, m.record(route, id, ProofOutsidePolicy, false), nil

	case object.KindCommit:
		var cm object.Commit
		if c, ok := obj.(object.Commit); ok {
			cm = c
		} else {
			wrapped, wErr := object.NewLazyObject(id, object.KindCommit, obj, m.objs)
			if wErr != nil {
				return nil, 0, wErr
			}
			cm = wrapped.(object.Commit)
		}
		disp, cErr := m.checkCommitReachableGraphOnly(noFetchCtx, cm)
		if cErr != nil {
			return nil, 0, cErr
		}
		return obj, m.record(route, id, disp, false), nil

	case object.KindTree, object.KindBlob:
		disp, oErr := m.checkTreeOrBlobMembership(noFetchCtx, id, obj.Kind())
		if oErr != nil {
			return nil, 0, oErr
		}
		return obj, m.record(route, id, disp, false), nil

	default:
		return nil, m.record(route, id, ProofOutsidePolicy, false), nil
	}
}

// ServedViewEvaluator evaluates object membership against a [*ServedView] under
// the shared upload-pack, receive-pack, and upload-archive membership contract.
type ServedViewEvaluator struct {
	inner *membershipEvaluator
}

// NewServedViewEvaluator constructs a [*ServedViewEvaluator] for service over
// objs and view.
func NewServedViewEvaluator(
	service Service,
	version ProtocolVersion,
	hasVersion bool,
	objs object.Reader,
	view *ServedView,
	proofPolicy ProofPolicy,
	bounds MembershipBounds,
	provider MembershipProvider,
	objAccel revision.ObjectReachabilityAccelerator,
) *ServedViewEvaluator {
	return &ServedViewEvaluator{
		inner: newMembershipEvaluator(service, version, hasVersion, objs, view, proofPolicy, bounds, provider, objAccel),
	}
}

// EvaluateNonWantRoute evaluates id on a non-want route (such as `"archive"`,
// `"have"`, or `"thin-base"`) under idPolicy with fetch-on-miss disabled.
func (e *ServedViewEvaluator) EvaluateNonWantRoute(
	ctx context.Context,
	route string,
	id object.ID,
	idPolicy IDPolicy,
) (object.Object, ProofDisposition, error) {
	if ctx == nil {
		panic("transport: nil context.Context in ServedViewEvaluator.EvaluateNonWantRoute is misuse")
	}
	if e == nil || e.inner == nil {
		return nil, ProofOutsidePolicy, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if route == "want" || route == "object-info" {
		route = "archive"
	}
	return e.inner.evaluateUniform(promisor.WithoutFetch(ctx), route, id, cmp.Or(idPolicy, IDPolicyWithinView))
}

// VisitedObjects returns the cumulative traversal object count consumed by e.
func (e *ServedViewEvaluator) VisitedObjects() int64 {
	if e == nil || e.inner == nil {
		return 0
	}
	return e.inner.visitedUsed
}

// Records returns a defensive copy of all [ObjectMembershipRecord] evaluations
// performed on e.
func (e *ServedViewEvaluator) Records() []ObjectMembershipRecord {
	if e == nil || e.inner == nil || len(e.inner.records) == 0 {
		return nil
	}
	return slices.Clone(e.inner.records)
}

// OfferedBundle describes one bundle entry offered by the host for protocol v2
// `bundle-uri`, along with optional readable content bytes when
// `UploadPackOptions.VerifyOfferedContent` is enabled.
type OfferedBundle struct {
	ID            string
	URI           string
	CreationToken opt.Val[uint64]
	Asserted      bool
	Content       []byte
}

// OfferedPackfileURI describes one offloaded packfile URI offered by a host or
// [PackProvider] for protocol v2 `packfile-uris`.
type OfferedPackfileURI struct {
	Checksum     object.ID
	URI          string
	CoveredIDs   []object.ID
	Asserted     bool
	PackContents []byte
}

// UploadPackFeatures configures the protocol features offered by
// [ServeUploadPack] using plain scalar fields paired with
// [DefaultUploadPackFeatures].
type UploadPackFeatures struct {
	Shallow                   bool
	Filter                    bool
	AllowedFilterForms        []string
	MaxFilterTreeDepth        opt.Val[int]
	RefInWant                 bool
	ObjectInfo                bool
	ObjectInfoSize            bool
	ObjectInfoType            bool
	LsRefsUnborn              bool
	BundleURI                 bool
	BundleMode                BundleListMode
	BundleHeuristic           string
	PackfileURIs              bool
	WaitForDone               bool
	SidebandAll               bool
	ServerOptions             bool
	AdvertiseSHA1ObjectFormat bool
	Agent                     string
	SessionID                 string
	PromisorRemotes           []PromisorRemoteInfo
}

// DefaultUploadPackFeatures returns standard upload-pack feature offers
// (`Shallow`, `Filter`, `RefInWant`, `ObjectInfo` with `size` and `type`,
// `LsRefsUnborn`, `WaitForDone`, `SidebandAll`, and `ServerOptions` enabled).
func DefaultUploadPackFeatures() UploadPackFeatures {
	return UploadPackFeatures{
		Shallow:        true,
		Filter:         true,
		RefInWant:      true,
		ObjectInfo:     true,
		ObjectInfoSize: true,
		ObjectInfoType: true,
		LsRefsUnborn:   true,
		WaitForDone:    true,
		SidebandAll:    true,
		ServerOptions:  true,
	}
}

// UploadPackLimits holds finite serving bounds for [ServeUploadPack], counting
// repeated client records as well as distinct IDs.
//
// Zero count or byte bounds permit none; use [DefaultUploadPackLimits] for
// standard finite serving bounds.
type UploadPackLimits struct {
	Wire             WireLimits
	MaxWantRecords   int
	MaxHaveRecords   int
	MaxShallowIDs    int
	MaxArgumentCount int
	MaxArgumentBytes int64
	PriorRounds      int
}

// DefaultUploadPackLimits returns standard finite [UploadPackLimits].
func DefaultUploadPackLimits() UploadPackLimits {
	return UploadPackLimits{
		Wire:             DefaultWireLimits(),
		MaxWantRecords:   32768,
		MaxHaveRecords:   262144,
		MaxShallowIDs:    32768,
		MaxArgumentCount: 262144,
		MaxArgumentBytes: 64 << 20,
	}
}

// UploadApprovalRequest carries the parsed, grammar-validated client request
// submitted once to [RequestApprover] before object-info reads, negotiation,
// shallow computation, object walking, or pack production.
type UploadApprovalRequest struct {
	Version               ProtocolVersion
	Kind                  ConversationKind
	Command               string
	Format                object.Format
	AuthenticatedUser     string
	PeerAddress           string
	RepositoryPath        string
	Wants                 []object.ID
	WantRefs              []reference.Name
	Haves                 []object.ID
	Done                  bool
	WaitForDone           bool
	Shallow               []object.ID
	Depth                 DepthSpec
	FilterSpec            string
	LsRefs                V2LsRefsArgs
	ObjectInfo            V2ObjectInfoArgs
	Capabilities          CapabilityList
	ServerOptions         []string
	AcceptedPromisorNames []string
}

// UploadApprovalDecision reports whether a [RequestApprover] approved or denied
// an [UploadApprovalRequest].
type UploadApprovalDecision struct {
	Approved bool
	Reason   string
}

// RequestApprover approves or denies a parsed [UploadApprovalRequest] before
// server graph/pack work begins.
type RequestApprover interface {
	ApproveUpload(ctx context.Context, req UploadApprovalRequest) (UploadApprovalDecision, error)
}

// RequestApproverFunc adapts a plain function to [RequestApprover]. A nil
// function approves the request.
type RequestApproverFunc func(ctx context.Context, req UploadApprovalRequest) (UploadApprovalDecision, error)

// ApproveUpload invokes f(ctx, req), approving when f is nil.
func (f RequestApproverFunc) ApproveUpload(ctx context.Context, req UploadApprovalRequest) (UploadApprovalDecision, error) {
	if ctx == nil {
		panic("transport: nil context.Context in RequestApproverFunc.ApproveUpload is misuse")
	}
	if f == nil {
		return UploadApprovalDecision{Approved: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return UploadApprovalDecision{}, err
	}
	return f(ctx, req)
}

// PackProviderRequest supplies the selected object set, authorized receiver-has
// set, negotiation/filter/island context, path hints, and pack-write options to
// a [PackProvider].
type PackProviderRequest struct {
	Format               object.Format
	Objects              object.Reader
	AuthenticatedUser    string
	PeerAddress          string
	RepositoryPath       string
	Wants                []object.ID
	CommonIDs            []object.ID
	Filter               revision.ObjectFilter
	IslandRefs           map[string]object.ID
	ServedView           *ServedView
	Accelerator          revision.ObjectReachabilityAccelerator
	SelectedIDs          []object.ID
	ReceiverHasIDs       []object.ID
	PathHints            map[object.ID]string
	ThinPack             bool
	OFSDelta             bool
	PackfileURIProtocols []string
	OfferedPackfileURIs  []OfferedPackfileURI
	WriteOptions         pack.WriteOptions
	Events               EventSink
}

// PackProviderResult holds the pack stream (or buffered pack bytes) and any
// offloaded packfile URIs produced by a [PackProvider].
type PackProviderResult struct {
	Pack         io.ReadCloser
	PackChecksum object.ID
	PackfileURIs []OfferedPackfileURI
	ObjectCount  int
	Asserted     bool
}

// PackProvider produces the pack stream for an approved fetch.
type PackProvider interface {
	ProvidePack(ctx context.Context, req PackProviderRequest) (PackProviderResult, error)
}

// PackPlanRequest supplies the pre-selection fetch plan inputs to an optional
// [PackPlanProvider] so bitmap-backed verbatim pack reuse can stream a pack
// without materializing the full selected or receiver-has object ID slices.
type PackPlanRequest struct {
	Format               object.Format
	Objects              object.Reader
	AuthenticatedUser    string
	PeerAddress          string
	RepositoryPath       string
	Wants                []object.Object
	ExtraStartObjects    []object.Object
	CommonObjects        []object.Object
	Filter               revision.ObjectFilter
	IncludeTag           bool
	PromisorAccepted     bool
	IslandRefs           map[string]object.ID
	ServedView           *ServedView
	Accelerator          revision.ObjectReachabilityAccelerator
	SparsePatternParser  pattern.PathPatternParser
	ThinPack             bool
	OFSDelta             bool
	PackfileURIProtocols []string
	OfferedPackfileURIs  []OfferedPackfileURI
	WriteOptions         pack.WriteOptions
	Events               EventSink
}

// PackPlanProvider is an optional capability implemented by a [PackProvider]
// that can satisfy an approved fetch directly from [PackPlanRequest] before
// falling back to [PackProvider.ProvidePack].
//
// When [UploadPackOptions.VerifyOfferedContent] is true, [ServeUploadPack]
// bypasses ProvidePlannedPack so exact SelectedIDs can be enumerated and
// checked against the offered pack. When ProvidePlannedPack returns
// handled == true, [ServeUploadPack] streams res.Pack without enumerating
// SelectedIDs or ReceiverHasIDs, leaving [UploadPackRecord.SelectedIDs] and
// [UploadPackRecord.EmittedIDs] nil unless populated elsewhere. When
// ProvidePlannedPack returns handled == false and err == nil, [ServeUploadPack]
// computes SelectedIDs and ReceiverHasIDs and invokes [PackProvider.ProvidePack].
type PackPlanProvider interface {
	ProvidePlannedPack(ctx context.Context, req PackPlanRequest) (res PackProviderResult, handled bool, err error)
}

// PackProviderFunc adapts a plain function to [PackProvider].
type PackProviderFunc func(ctx context.Context, req PackProviderRequest) (PackProviderResult, error)

// ProvidePack invokes f(ctx, req), failing with [*ServingFunctionFailedError] when f is nil.
func (f PackProviderFunc) ProvidePack(ctx context.Context, req PackProviderRequest) (PackProviderResult, error) {
	if ctx == nil {
		panic("transport: nil context.Context in PackProviderFunc.ProvidePack is misuse")
	}
	if f == nil {
		return PackProviderResult{}, &ServingFunctionFailedError{
			Service: ServiceUploadPack,
			Phase:   "pack-provider",
			Role:    "PackProvider",
			Reason:  "nil PackProviderFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return PackProviderResult{}, err
	}
	return f(ctx, req)
}

// DefaultPackProvider returns the standard streaming [PackProvider] backed by
// [pack.OpenWriter], partitioning any matching [OfferedPackfileURI] entries
// when packfile-uris is requested and falling back to full-object encoding
// whenever a stored delta base is outside the allowed thin or in-pack base set.
func DefaultPackProvider() PackProvider {
	return PackProviderFunc(func(ctx context.Context, req PackProviderRequest) (PackProviderResult, error) {
		noFetchCtx := promisor.WithoutFetch(ctx)
		selectedSet := make(map[object.ID]bool, len(req.SelectedIDs))
		for _, id := range req.SelectedIDs {
			selectedSet[id] = true
		}

		var chosenURIs []OfferedPackfileURI
		offloadedSet := make(map[object.ID]bool)
		if len(req.PackfileURIProtocols) > 0 && len(req.OfferedPackfileURIs) > 0 {
			allowedProto := make(map[string]bool, len(req.PackfileURIProtocols))
			for _, p := range req.PackfileURIProtocols {
				allowedProto[strings.ToLower(p)] = true
			}
			for _, cand := range req.OfferedPackfileURIs {
				scheme, rest, ok := strings.Cut(cand.URI, "://")
				if !ok || rest == "" || !allowedProto[strings.ToLower(scheme)] {
					continue
				}
				if len(cand.CoveredIDs) == 0 {
					continue
				}
				allInSelected := true
				for _, cid := range cand.CoveredIDs {
					if !selectedSet[cid] {
						allInSelected = false
						break
					}
				}
				if !allInSelected {
					continue
				}
				chosenURIs = append(chosenURIs, cand)
				for _, cid := range cand.CoveredIDs {
					offloadedSet[cid] = true
				}
			}
		}

		inlineIDs := make([]object.ID, 0, len(req.SelectedIDs)-len(offloadedSet))
		for _, id := range req.SelectedIDs {
			if !offloadedSet[id] {
				inlineIDs = append(inlineIDs, id)
			}
		}

		wOpts := req.WriteOptions
		if wOpts.Version == 0 {
			wOpts.Version = pack.Version2
		}
		wOpts.AllowThin = req.ThinPack
		wOpts.AllowOFSDelta = req.OFSDelta
		if req.ThinPack {
			wOpts.ReceiverHasIDs = slices.Clone(req.ReceiverHasIDs)
		} else {
			wOpts.ReceiverHasIDs = nil
		}
		if len(wOpts.PathHints) == 0 {
			wOpts.PathHints = req.PathHints
		}
		if len(wOpts.IslandRefs) == 0 && len(req.IslandRefs) > 0 {
			wOpts.IslandRefs = req.IslandRefs
		}
		wOpts.MaxPackSize = 0

		packStream, err := pack.OpenWriter(noFetchCtx, req.Objects, inlineIDs, wOpts)
		if err != nil {
			return PackProviderResult{}, err
		}
		return PackProviderResult{
			Pack:         packStream,
			PackfileURIs: chosenURIs,
			Asserted:     true,
		}, nil
	})
}

type packHookStdoutStream struct {
	ctx      context.Context
	proc     RunningProcess
	program  string
	stdout   io.Reader
	rAdapter *deadlineReaderAdapter
	rGate    streamDeadlineGate
	stopWake func()
	idle     time.Duration
	events   EventSink
	stdinWG  sync.WaitGroup
	stdinErr error
	reapOnce sync.Once
	reapErr  error
	closed   bool
}

func (s *packHookStdoutStream) finishAndReap(aborted bool) error {
	s.reapOnce.Do(func() {
		if s.stopWake != nil {
			s.stopWake()
		}
		if aborted {
			if in := s.proc.Stdin(); in != nil {
				_ = in.Close()
			}
			if out := s.proc.Stdout(); out != nil {
				_ = out.Close()
			}
			_ = s.proc.Close()
		}
		s.stdinWG.Wait()
		if out := s.proc.Stdout(); out != nil {
			_ = out.Close()
		}
		if s.rAdapter != nil {
			s.rAdapter.joinInFlight()
		}
		exitCode, waitErr, timedOut := waitProcessBounded(s.ctx, s.proc, s.idle)
		_ = s.proc.Close()
		if rawStderr := s.proc.Stderr(); len(rawStderr) > 0 {
			emitEvent(s.events, Event{
				Kind:    EventProgramMessage,
				Service: ServiceUploadPack,
				Carrier: "pack-hook",
				Phase:   "pack-hook",
				Message: rawStderr,
			})
		}
		if timedOut {
			s.reapErr = &ServingFunctionFailedError{
				Service: ServiceUploadPack,
				Phase:   "pack-hook",
				Role:    "PackObjectsHook",
				Subject: s.program,
				Reason:  "packObjectsHook timed out",
			}
			return
		}
		if s.stdinErr != nil && waitErr == nil && exitCode == 0 {
			s.reapErr = &ServingFunctionFailedError{
				Service: ServiceUploadPack,
				Phase:   "pack-hook",
				Role:    "PackObjectsHook",
				Subject: s.program,
				Reason:  "failed writing object list to packObjectsHook",
				Cause:   s.stdinErr,
			}
			return
		}
		if waitErr != nil || exitCode != 0 {
			if s.ctx.Err() != nil {
				s.reapErr = s.ctx.Err()
				return
			}
			s.reapErr = &ServingFunctionFailedError{
				Service: ServiceUploadPack,
				Phase:   "pack-hook",
				Role:    "PackObjectsHook",
				Subject: s.program,
				Reason:  fmt.Sprintf("packObjectsHook failed (exit=%d)", exitCode),
				Cause:   cmp.Or(waitErr, s.stdinErr),
			}
		}
	})
	return s.reapErr
}

func (s *packHookStdoutStream) Read(p []byte) (int, error) {
	if s.closed {
		return 0, io.ErrClosedPipe
	}
	if err := s.ctx.Err(); err != nil {
		_ = s.finishAndReap(true)
		return 0, err
	}
	if s.stdout == nil {
		if err := s.finishAndReap(false); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	n, rErr := readWithStreamDeadlines(s.stdout, s.rAdapter, &s.rGate, p, s.idle, s.proc, "pack-hook", ConversationStream, "pack-hook", s.program)
	if rErr != nil {
		if errors.Is(rErr, io.EOF) {
			if err := s.finishAndReap(false); err != nil {
				return n, err
			}
			return n, io.EOF
		}
		_ = s.finishAndReap(true)
		if s.ctx.Err() != nil {
			return n, s.ctx.Err()
		}
		var cfe *CarrierFailureError
		if errors.As(rErr, &cfe) && cfe.Bound == CarrierLimitIdle {
			return n, &ServingFunctionFailedError{
				Service: ServiceUploadPack,
				Phase:   "pack-hook",
				Role:    "PackObjectsHook",
				Subject: s.program,
				Reason:  "packObjectsHook timed out",
				Cause:   rErr,
			}
		}
		return n, &ServingFunctionFailedError{
			Service: ServiceUploadPack,
			Phase:   "pack-hook",
			Role:    "PackObjectsHook",
			Subject: s.program,
			Reason:  rErr.Error(),
			Cause:   rErr,
		}
	}
	return n, nil
}

func (s *packHookStdoutStream) Close() error {
	s.closed = true
	return s.finishAndReap(true)
}

// PackObjectsHookOptions configures [NewPackObjectsHookProvider] for an
// external `uploadpack.packObjectsHook` subprocess authorized via
// [ProgramAuthorizer] and started via [ProcessStreamer].
type PackObjectsHookOptions struct {
	Program     string
	Args        []string
	Env         []string
	WorkingDir  string
	IdleTimeout time.Duration
	Authorizer  ProgramAuthorizer
	Streamer    ProcessStreamer
}

// DefaultPackObjectsHookOptions returns default [PackObjectsHookOptions] with a
// 5-minute idle timeout.
func DefaultPackObjectsHookOptions() PackObjectsHookOptions {
	return PackObjectsHookOptions{
		IdleTimeout: 5 * time.Minute,
	}
}

// NewPackObjectsHookProvider constructs a [PackProvider] that streams
// `pack-objects` revision/object stdin (`<oid>\n` and `^<have>\n` when thin) to
// an authorized external hook program and streams the resulting pack from
// stdout while forwarding hook stderr to [EventSink].
func NewPackObjectsHookProvider(opts PackObjectsHookOptions) PackProvider {
	return PackProviderFunc(func(ctx context.Context, req PackProviderRequest) (PackProviderResult, error) {
		if opts.Program == "" {
			return PackProviderResult{}, &ServingFunctionFailedError{
				Service: ServiceUploadPack,
				Phase:   "pack-hook",
				Role:    "PackObjectsHook",
				Reason:  "empty packObjectsHook program",
			}
		}
		args := slices.Clone(opts.Args)
		args = append(args, "pack-objects", "--stdout", "--revs")
		if req.ThinPack {
			args = append(args, "--thin")
		}
		if req.OFSDelta {
			args = append(args, "--delta-base-offset")
		}

		procReq := ProcessRequest{
			Program:    opts.Program,
			Args:       args,
			Env:        slices.Clone(opts.Env),
			WorkingDir: opts.WorkingDir,
			Role:       "uploadpack.packObjectsHook",
		}
		proc, err := startAuthorizedProcess(ctx, procReq, opts.Authorizer, opts.Streamer, "pack-hook", opts.Program)
		if err != nil {
			return PackProviderResult{}, err
		}

		var stdinBuf bytes.Buffer
		if req.ThinPack {
			for _, hid := range req.ReceiverHasIDs {
				stdinBuf.WriteByte('^')
				stdinBuf.WriteString(hid.String())
				stdinBuf.WriteByte('\n')
			}
		}
		stdinBuf.WriteString("--not\n--not\n")
		for _, id := range req.SelectedIDs {
			stdinBuf.WriteString(id.String())
			stdinBuf.WriteByte('\n')
		}

		idle := cmp.Or(opts.IdleTimeout, 5*time.Minute)
		wrappedOut, rAdapter := wrapPersistentStreamReaderNoAutoClose(proc.Stdout())
		stream := &packHookStdoutStream{
			ctx:      ctx,
			proc:     proc,
			program:  opts.Program,
			stdout:   wrappedOut,
			rAdapter: rAdapter,
			idle:     idle,
			events:   req.Events,
		}
		stream.stopWake = stream.rGate.installContextReadWake(ctx, wrappedOut)

		if in := proc.Stdin(); in != nil {
			stdinBytes := stdinBuf.Bytes()
			stream.stdinWG.Add(1)
			go func() {
				defer stream.stdinWG.Done()
				if _, wErr := in.Write(stdinBytes); wErr != nil {
					stream.stdinErr = wErr
				}
				_ = in.Close()
			}()
		}

		return PackProviderResult{
			Pack:     stream,
			Asserted: true,
		}, nil
	})
}

// UploadPackOptions configures [ServeUploadPack] using narrow capabilities and
// plain scalar toggles/bounds paired with [DefaultUploadPackOptions].
type UploadPackOptions struct {
	Format                  object.Format
	Objects                 object.Reader
	References              ReferenceSource
	Shallow                 shallow.Source
	Promisor                promisor.Source
	GraphAccelerator        revision.GraphAccelerator
	ReachabilityAccelerator revision.ObjectReachabilityAccelerator
	MembershipProvider      MembershipProvider
	BlobResolver            revision.BlobExpressionResolver
	SparsePatternParser     pattern.PathPatternParser
	IDPolicy                IDPolicy
	NativeAuthority         *NativeUploadAuthority
	ProofPolicy             ProofPolicy
	MembershipBounds        MembershipBounds
	Features                UploadPackFeatures
	Limits                  UploadPackLimits
	Approver                RequestApprover
	PackProvider            PackProvider
	WriteOptions            pack.WriteOptions
	OfferedBundles          []OfferedBundle
	OfferedPackfileURIs     []OfferedPackfileURI
	VerifyOfferedContent    bool
	ForwardProgressBand2    bool
	Events                  EventSink
}

// DefaultUploadPackOptions returns standard [UploadPackOptions] with
// [IDPolicyUnset] (defaulting to [IDPolicyWithinView] unless [NativeUploadAuthority]
// is configured), [ProofPolicyExact], [DefaultMembershipBounds],
// [DefaultUploadPackFeatures], [DefaultUploadPackLimits], and
// [pack.DefaultWriteOptions] (`VerifyOfferedContent: false`).
func DefaultUploadPackOptions() UploadPackOptions {
	return UploadPackOptions{
		IDPolicy:             IDPolicyUnset,
		ProofPolicy:          ProofPolicyExact,
		MembershipBounds:     DefaultMembershipBounds(),
		Features:             DefaultUploadPackFeatures(),
		Limits:               DefaultUploadPackLimits(),
		WriteOptions:         pack.DefaultWriteOptions(),
		ForwardProgressBand2: true,
	}
}

// ContentAssertionRecord summarizes one host/provider pack, packfile-URI, or
// bundle assertion and its optional content-verification result.
type ContentAssertionRecord struct {
	Kind         string
	Identifier   string
	Checksum     object.ID
	Asserted     bool
	Verified     bool
	ObjectCount  int
	ViolationErr error
}

// UploadPackRecord is the immutable host record returned on every completion or
// failure of [ServeUploadPack]. When a [PackPlanProvider] handles a fetch
// directly without ID enumeration, SelectedIDs and EmittedIDs remain nil while
// PackBytesSent and TransferCompleted record the streamed transfer.
type UploadPackRecord struct {
	Version                  ProtocolVersion
	HasVersion               bool
	Kind                     ConversationKind
	AuthenticatedUser        string
	PeerAddress              string
	RepositoryPath           string
	Phase                    string
	Command                  string
	AuthorityProfile         string
	IDPolicy                 IDPolicy
	EffectiveAllowTip        bool
	EffectiveAllowReachable  bool
	EffectiveAllowAny        bool
	ProofPolicy              ProofPolicy
	MembershipVisitsConsumed int64
	MembershipRecords        []ObjectMembershipRecord
	ListedRefs               []ServedRef
	RequestedWants           []object.ID
	RequestedWantRefs        []reference.Name
	ResolvedWants            []object.ID
	NegotiationRounds        int
	TotalNegotiationRounds   int
	CommonIDs                []object.ID
	ShallowUpdate            ShallowUpdate
	SelectedIDs              []object.ID
	EmittedIDs               []object.ID
	PackBytesSent            int64
	TransferCompleted        bool
	Approved                 bool
	ApprovalChecked          bool
	ApprovalReason           string
	ContentAssertions        []ContentAssertionRecord
}

type oneBytePrefixReader struct {
	first   byte
	hasByte bool
	rest    io.Reader
}

func (r *oneBytePrefixReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.hasByte {
		p[0] = r.first
		r.hasByte = false
		return 1, nil
	}
	return r.rest.Read(p)
}

func (r *oneBytePrefixReader) SetReadDeadline(t time.Time) error {
	if rds, ok := r.rest.(pktline.ReadDeadlineSetter); ok {
		return rds.SetReadDeadline(t)
	}
	return nil
}

type countingWriter struct {
	w     io.Writer
	count *int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 && c.count != nil {
		*c.count += int64(n)
	}
	return n, err
}

func (c *countingWriter) SetWriteDeadline(t time.Time) error {
	if wds, ok := c.w.(pktline.WriteDeadlineSetter); ok {
		return wds.SetWriteDeadline(t)
	}
	return nil
}

func isUploadPackIdleTimeout(err error) bool {
	if err == nil || errors.Is(err, ErrCarrierFailure) {
		return false
	}
	var perr *ProtocolError
	if errors.As(err, &perr) && perr.Limit == LimitIdle {
		return true
	}
	var pktErr *pktline.ProtocolError
	if errors.As(err, &pktErr) && pktErr.Limit == pktline.LimitIdle {
		return true
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

func mapUploadPackServingTimeout(ctx context.Context, err error, req ServiceServerRequest, servingTimeoutActive bool) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if servingTimeoutActive && isUploadPackIdleTimeout(err) {
		cerr := NewCarrierFailureError("server", req.Kind, "serve-timeout", req.RepositoryPath, "upload-pack serving timeout exceeded", err)
		cerr.Bound = CarrierLimitIdle
		cerr.IdleBound = req.ServingTimeout
		return cerr
	}
	return err
}

func readInterCommandV2Byte(ctx context.Context, r *countingReader, idle time.Duration) (int, byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	var rds pktline.ReadDeadlineSetter
	if s, ok := any(r).(pktline.ReadDeadlineSetter); ok {
		rds = s
	}
	if rds != nil {
		defer func() { _ = rds.SetReadDeadline(time.Time{}) }()
		dl := time.Now()
		if idle > 0 {
			dl = dl.Add(idle)
		}
		if err := rds.SetReadDeadline(dl); err != nil && !errors.Is(err, io.ErrClosedPipe) {
			return 0, 0, err
		}
	}
	var stop func() bool
	var afterDone chan struct{}
	if rds != nil && ctx.Done() != nil {
		afterDone = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(afterDone)
			_ = rds.SetReadDeadline(time.Now())
		})
	}
	var first [1]byte
	n, rErr := r.Read(first[:])
	if stop != nil && !stop() {
		<-afterDone
	}
	if n == 0 && rErr != nil {
		if errors.Is(rErr, io.EOF) {
			return 0, 0, io.EOF
		}
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		var te interface{ Timeout() bool }
		if errors.As(rErr, &te) && te.Timeout() && !errors.Is(rErr, ErrCarrierFailure) {
			return 0, 0, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      "command",
				Direction:  pktline.DirectionRead,
				Field:      "command",
				Limit:      LimitIdle,
				IdleBound:  idle,
				Reason:     "protocol v2 inter-command idle timeout exceeded",
				Cause:      rErr,
			}
		}
		return 0, 0, rErr
	}
	return n, first[0], rErr
}

// NewUploadPackHandler adapts opts into a [ServiceHandler] for
// [ServeHTTPRequest], [ServeGitTCP], and [ServeSSH], enforcing
// [ServiceServerRequest.ServingTimeout] as a per-demand inactivity timeout and
// preserving deadline-wakeup capabilities across multi-command protocol v2
// streams.
func NewUploadPackHandler(opts UploadPackOptions) ServiceHandler {
	return ServiceHandlerFunc(func(ctx context.Context, req ServiceServerRequest, streams *ServiceStreams) error {
		if req.Service != ServiceUploadPack {
			return NewCarrierFailureError("server", req.Kind, "dispatch", req.RepositoryPath, fmt.Sprintf("NewUploadPackHandler cannot serve %q", req.Service), nil)
		}
		if req.ServingTimeout < 0 {
			cerr := NewCarrierFailureError("server", req.Kind, "preflight", req.RepositoryPath, "negative ServingTimeout", nil)
			cerr.Bound = CarrierLimitIdle
			cerr.IdleBound = req.ServingTimeout
			return cerr
		}
		if streams == nil {
			return NewCarrierFailureError("server", req.Kind, "dispatch", req.RepositoryPath, "nil ServiceStreams", nil)
		}
		ver := req.Version
		if ver == ProtocolV0 && len(req.ExtraParameters) > 0 {
			ver = SelectServerVersion(ServiceUploadPack, req.ExtraParameters)
		}
		if err := ValidateWireLimits(opts.Limits.Wire, pktline.DirectionRead, ServiceUploadPack, opt.Of(ver), "preflight"); err != nil {
			return &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "Limits.Wire",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
		callOpts := opts
		if callOpts.Events == nil && streams.Events != nil {
			callOpts.Events = streams.Events
		}
		servingTimeoutActive := false
		if req.ServingTimeout > 0 && req.ServingTimeout <= callOpts.Limits.Wire.IdleTimeout {
			callOpts.Limits.Wire.IdleTimeout = req.ServingTimeout
			servingTimeoutActive = true
		}
		if req.Kind == ConversationStream && !req.AdvertiseOnly && ver == ProtocolV2 {
			var readTotal, writeTotal int64
			baseReader := &countingReader{r: wrapReaderForDeadlines(streams.Reader), count: &readTotal}
			baseWriter := &countingWriter{w: wrapWriterForDeadlines(streams.Writer), count: &writeTotal}
			maxTotalBytes := callOpts.Limits.Wire.MaxTotalBytes
			maxRounds := callOpts.Limits.Wire.MaxNegotiationRounds
			cmdCount := callOpts.Limits.PriorRounds

			if _, err := ServeUploadPack(ctx, ServerExchange{
				Kind:              ConversationStream,
				AdvertiseOnly:     true,
				Version:           opt.Of(ProtocolV2),
				ExtraParameters:   slices.Clone(req.ExtraParameters),
				AuthenticatedUser: req.AuthenticatedUser,
				PeerAddress:       req.PeerAddress,
				RepositoryPath:    req.RepositoryPath,
				Writer:            baseWriter,
			}, callOpts); err != nil {
				return mapUploadPackServingTimeout(ctx, err, req, servingTimeoutActive)
			}
			for {
				n, firstByte, rErr := readInterCommandV2Byte(ctx, baseReader, callOpts.Limits.Wire.IdleTimeout)
				if n == 0 && errors.Is(rErr, io.EOF) {
					return nil
				}
				if n == 0 && rErr != nil {
					return mapUploadPackServingTimeout(ctx, rErr, req, servingTimeoutActive)
				}
				cmdCount++
				if maxRounds > 0 && cmdCount > maxRounds {
					return &ProtocolError{
						Service:    ServiceUploadPack,
						Version:    ProtocolV2,
						HasVersion: true,
						Phase:      "command",
						Direction:  pktline.DirectionRead,
						Field:      "negotiation-rounds",
						Limit:      LimitNegotiationRounds,
						Bound:      int64(maxRounds),
						Observed:   int64(cmdCount),
						Reason:     "protocol v2 stream command limit exceeded",
					}
				}
				iterOpts := callOpts
				if maxTotalBytes > 0 {
					consumed := max(readTotal, writeTotal)
					// Subtract the 1 peeked byte from readTotal so it is not double-counted inside NewProtocolReader.
					if n > 0 && readTotal > 0 {
						consumed = max(readTotal-int64(n), writeTotal)
					}
					if consumed >= maxTotalBytes {
						return &ProtocolError{
							Service:    ServiceUploadPack,
							Version:    ProtocolV2,
							HasVersion: true,
							Phase:      "command",
							Direction:  pktline.DirectionRead,
							Field:      "total-bytes",
							Limit:      LimitTotalBytes,
							Bound:      maxTotalBytes,
							Observed:   consumed + int64(n),
							Reason:     "protocol v2 stream total byte limit exceeded",
						}
					}
					iterOpts.Limits.Wire.MaxTotalBytes = maxTotalBytes - consumed
				}
				cmdReader := io.Reader(&oneBytePrefixReader{
					first:   firstByte,
					hasByte: n > 0,
					rest:    baseReader,
				})
				rec, err := ServeUploadPack(ctx, ServerExchange{
					Kind:              ConversationStream,
					Version:           opt.Of(ProtocolV2),
					ExtraParameters:   slices.Clone(req.ExtraParameters),
					AuthenticatedUser: req.AuthenticatedUser,
					PeerAddress:       req.PeerAddress,
					RepositoryPath:    req.RepositoryPath,
					Reader:            cmdReader,
					Writer:            baseWriter,
				}, iterOpts)
				if err != nil {
					return mapUploadPackServingTimeout(ctx, err, req, servingTimeoutActive)
				}
				callOpts.Limits.PriorRounds = max(rec.TotalNegotiationRounds, cmdCount)
				if rec.Phase == "eof" {
					return nil
				}
			}
		}
		_, err := ServeUploadPack(ctx, ServerExchange{
			Kind:              req.Kind,
			AdvertiseOnly:     req.AdvertiseOnly,
			Version:           opt.Of(ver),
			ExtraParameters:   slices.Clone(req.ExtraParameters),
			AuthenticatedUser: req.AuthenticatedUser,
			PeerAddress:       req.PeerAddress,
			RepositoryPath:    req.RepositoryPath,
			Reader:            streams.Reader,
			Writer:            streams.Writer,
		}, callOpts)
		return mapUploadPackServingTimeout(ctx, err, req, servingTimeoutActive)
	})
}

// NewUploadPackStatelessHandler adapts opts into a [StatelessRoundHandler] for
// [NewInMemoryStateless].
func NewUploadPackStatelessHandler(opts UploadPackOptions, extraParams ...string) StatelessRoundHandler {
	clonedExtras := slices.Clone(extraParams)
	return StatelessRoundHandlerFunc(func(ctx context.Context, advertise bool, req io.Reader, resp io.Writer) error {
		_, err := ServeUploadPack(ctx, ServerExchange{
			Kind:            ConversationStateless,
			AdvertiseOnly:   advertise,
			ExtraParameters: slices.Clone(clonedExtras),
			Reader:          req,
			Writer:          resp,
		}, opts)
		return err
	})
}

func detectStorageAndCompatFormat(objs object.Reader) (storageFmt, compatFmt object.Format, isTranslating bool) {
	if objs == nil {
		return object.FormatUnset, object.FormatUnset, false
	}
	if tr, ok := translate.ReaderOf(objs); ok && tr != nil {
		return tr.Format(), tr.CompatFormat(), true
	}
	if f, ok := object.UnwrapAs[object.Formatter](objs); ok {
		return f.Format(), object.FormatUnset, false
	}
	return object.FormatUnset, object.FormatUnset, false
}

func preflightUploadPack(ex ServerExchange, opts UploadPackOptions) (object.Format, ProtocolVersion, error) {
	// 1. Locally detectable format mismatch FIRST.
	var resolvedFmt object.Format
	storageFmt, compatFmt, isTranslating := detectStorageAndCompatFormat(opts.Objects)
	if storageFmt.Valid() {
		resolvedFmt = storageFmt
	}
	if opts.Format != object.FormatUnset {
		if !opts.Format.Valid() {
			return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "Format",
				Reason:  fmt.Sprintf("invalid object format %v", opts.Format),
			}
		}
		if isTranslating && opts.Format == compatFmt {
			return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
				Expected: storageFmt,
				Actual:   opts.Format,
			}
		}
		if resolvedFmt.Valid() && opts.Format != resolvedFmt {
			return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
				Expected: resolvedFmt,
				Actual:   opts.Format,
			}
		}
		resolvedFmt = opts.Format
	}
	if opts.References != nil {
		if rf, ok := reference.UnwrapAs[object.Formatter](opts.References); ok && rf.Format().Valid() {
			if resolvedFmt.Valid() && rf.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   rf.Format(),
				}
			}
			resolvedFmt = rf.Format()
		}
	}
	if opts.NativeAuthority != nil && opts.NativeAuthority.AllReferences != nil {
		if af, ok := reference.UnwrapAs[object.Formatter](opts.NativeAuthority.AllReferences); ok && af.Format().Valid() {
			if resolvedFmt.Valid() && af.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   af.Format(),
				}
			}
			resolvedFmt = af.Format()
		}
	}
	if resolvedFmt.Valid() {
		for _, u := range opts.OfferedPackfileURIs {
			if u.Checksum.IsSet() && u.Checksum.Format() != resolvedFmt {
				return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
					Expected: resolvedFmt,
					Actual:   u.Checksum.Format(),
					ID:       u.Checksum,
				}
			}
			for _, cid := range u.CoveredIDs {
				if cid.IsSet() && cid.Format() != resolvedFmt {
					return object.FormatUnset, ProtocolV0, &object.FormatMismatchError{
						Expected: resolvedFmt,
						Actual:   cid.Format(),
						ID:       cid,
					}
				}
			}
		}
	}

	// 2. Locally detectable invalid serving policy SECOND.
	if !resolvedFmt.Valid() {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Format",
			Reason:  "unable to determine valid repository object format",
		}
	}
	if opts.Objects == nil {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Objects",
			Reason:  "nil object.Reader",
		}
	}
	if opts.References == nil && (opts.NativeAuthority == nil || opts.NativeAuthority.AllReferences == nil) {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "References",
			Reason:  "nil ReferenceSource",
		}
	}
	if !ex.Kind.Valid() || ex.Kind == ConversationUnknown {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Exchange.Kind",
			Reason:  "ServerExchange.Kind must be ConversationStream or ConversationStateless",
		}
	}
	if ex.Writer == nil || (!ex.AdvertiseOnly && ex.Reader == nil) {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Exchange",
			Reason:  "nil ServerExchange Reader or Writer",
		}
	}

	ver, hasExVer := ex.Version.Get()
	if !hasExVer {
		ver = SelectServerVersion(ServiceUploadPack, ex.ExtraParameters)
	} else if !ver.Valid() {
		return object.FormatUnset, ProtocolV0, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Exchange.Version",
			Value:   ver.String(),
			Reason:  "invalid protocol version",
		}
	}

	if !opts.IDPolicy.Valid() {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "IDPolicy",
			Value:   opts.IDPolicy.String(),
			Reason:  "unknown IDPolicy value",
		}
	}
	if !opts.ProofPolicy.Valid() {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "ProofPolicy",
			Value:   opts.ProofPolicy.String(),
			Reason:  "unknown ProofPolicy value",
		}
	}
	if opts.MembershipBounds.MaxVisitedObjects < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "MembershipBounds.MaxVisitedObjects",
			Value:   strconv.FormatInt(opts.MembershipBounds.MaxVisitedObjects, 10),
			Reason:  "negative MaxVisitedObjects",
		}
	}
	if opts.Limits.MaxWantRecords < 0 || opts.Limits.MaxHaveRecords < 0 || opts.Limits.MaxShallowIDs < 0 || opts.Limits.MaxArgumentCount < 0 || opts.Limits.MaxArgumentBytes < 0 || opts.Limits.PriorRounds < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Limits",
			Reason:  "negative upload-pack serving limit",
		}
	}
	if err := ValidateWireLimits(opts.Limits.Wire, pktline.DirectionRead, ServiceUploadPack, opt.Of(ver), "preflight"); err != nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Limits.Wire",
			Reason:  err.Error(),
			Cause:   err,
		}
	}
	if maxTreeDepth, ok := opts.Features.MaxFilterTreeDepth.Get(); ok && maxTreeDepth < 0 {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Features.MaxFilterTreeDepth",
			Reason:  "negative MaxFilterTreeDepth",
		}
	}
	if opts.Features.ObjectInfo && !opts.Features.ObjectInfoSize && !opts.Features.ObjectInfoType {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "Features.ObjectInfo",
			Reason:  "ObjectInfo enabled without size or type attribute",
		}
	}
	if opts.Features.BundleURI {
		if len(opts.OfferedBundles) == 0 {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "OfferedBundles",
				Reason:  "Features.BundleURI enabled without OfferedBundles",
			}
		}
		if opts.Features.BundleMode != "" && opts.Features.BundleMode != BundleModeAll && opts.Features.BundleMode != BundleModeAny {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "Features.BundleMode",
				Value:   string(opts.Features.BundleMode),
				Reason:  "BundleMode must be 'all' or 'any'",
			}
		}
		for _, b := range opts.OfferedBundles {
			if b.ID == "" || b.URI == "" || !b.Asserted {
				return object.FormatUnset, ver, &InvalidServingPolicyError{
					Service: ServiceUploadPack,
					Field:   "OfferedBundles",
					Value:   b.ID,
					Reason:  "each OfferedBundle requires non-empty ID, URI, and Asserted=true",
				}
			}
			if opts.VerifyOfferedContent && len(b.Content) == 0 {
				return object.FormatUnset, ver, &InvalidServingPolicyError{
					Service: ServiceUploadPack,
					Field:   "OfferedBundles.Content",
					Value:   b.ID,
					Reason:  "VerifyOfferedContent requires readable Content for every OfferedBundle",
				}
			}
		}
	}
	if opts.Features.PackfileURIs {
		if len(opts.OfferedPackfileURIs) == 0 && opts.PackProvider == nil {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "OfferedPackfileURIs",
				Reason:  "Features.PackfileURIs enabled without OfferedPackfileURIs or custom PackProvider",
			}
		}
		for _, u := range opts.OfferedPackfileURIs {
			if !u.Checksum.IsSet() || u.Checksum.IsNull() || u.URI == "" || !u.Asserted {
				return object.FormatUnset, ver, &InvalidServingPolicyError{
					Service: ServiceUploadPack,
					Field:   "OfferedPackfileURIs",
					Value:   u.URI,
					Reason:  "each OfferedPackfileURI requires non-null Checksum, URI, and Asserted=true",
				}
			}
			if opts.VerifyOfferedContent && len(u.PackContents) == 0 {
				return object.FormatUnset, ver, &InvalidServingPolicyError{
					Service: ServiceUploadPack,
					Field:   "OfferedPackfileURIs.PackContents",
					Value:   u.URI,
					Reason:  "VerifyOfferedContent requires readable PackContents for every OfferedPackfileURI",
				}
			}
		}
	}
	if len(opts.Features.PromisorRemotes) > 0 {
		if _, err := FormatPromisorRemoteCapability(opts.Features.PromisorRemotes); err != nil {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "Features.PromisorRemotes",
				Reason:  err.Error(),
				Cause:   err,
			}
		}
	}

	if fn, ok := opts.PackProvider.(PackProviderFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "PackProvider",
			Reason:  "nil PackProviderFunc",
		}
	}
	if fn, ok := opts.MembershipProvider.(MembershipProviderFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "MembershipProvider",
			Reason:  "nil MembershipProviderFunc",
		}
	}
	if fn, ok := opts.BlobResolver.(revision.BlobExpressionResolverFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "BlobResolver",
			Reason:  "nil BlobExpressionResolverFunc",
		}
	}
	if fn, ok := opts.SparsePatternParser.(pattern.PathPatternParserFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "SparsePatternParser",
			Reason:  "nil PathPatternParserFunc",
		}
	}
	if fn, ok := opts.ReachabilityAccelerator.(revision.ObjectReachabilityAcceleratorFunc); ok && fn == nil {
		return object.FormatUnset, ver, &InvalidServingPolicyError{
			Service: ServiceUploadPack,
			Field:   "ReachabilityAccelerator",
			Reason:  "nil ObjectReachabilityAcceleratorFunc",
		}
	}

	// Check conflict between NativeAuthority and an explicitly required stricter
	// uniform IDPolicy.
	if opts.NativeAuthority != nil {
		na := opts.NativeAuthority
		if opts.IDPolicy == IDPolicyTipsOnly && (na.AllowTipSHA1InWant || na.AllowReachableSHA1InWant || na.AllowAnySHA1InWant || ver == ProtocolV2 || ex.Kind == ConversationStateless) {
			return object.FormatUnset, ver, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "NativeAuthority",
				Reason:  "NativeUploadAuthority conflicts with stricter IDPolicyTipsOnly boundary",
			}
		}
		if opts.IDPolicy == IDPolicyWithinView {
			widensBeyondView := na.AllowAnySHA1InWant || ver == ProtocolV2 || ex.Kind == ConversationStateless ||
				((na.AllowTipSHA1InWant || na.AllowReachableSHA1InWant) && (hasRefPredicate(na.IsHidden) || (na.AllReferences != nil && opts.References != nil)))
			if widensBeyondView {
				return object.FormatUnset, ver, &InvalidServingPolicyError{
					Service: ServiceUploadPack,
					Field:   "NativeAuthority",
					Reason:  "NativeUploadAuthority widens access beyond explicitly required IDPolicyWithinView",
				}
			}
		}
	}

	// Check ExtraParameters for client-selected format mismatch in GIT_PROTOCOL if any!
	for _, rawParam := range ex.ExtraParameters {
		for tok := range strings.SplitSeq(rawParam, ":") {
			if after, ok := strings.CutPrefix(tok, "object-format="); ok && after != "" {
				if f, fErr := ParseWireFormat(after, pktline.DirectionRead, ServiceUploadPack, ver, true, "preflight"); fErr == nil && f != resolvedFmt {
					return object.FormatUnset, ver, &object.FormatMismatchError{
						Expected: resolvedFmt,
						Actual:   f,
					}
				}
			}
		}
	}

	return resolvedFmt, ver, nil
}

func buildUploadV0Capabilities(
	format object.Format,
	view *ServedView,
	exKind ConversationKind,
	opts UploadPackOptions,
) CapabilityList {
	var caps CapabilityList
	caps.Add("multi_ack")
	caps.Add("thin-pack")
	caps.Add("side-band")
	caps.Add("side-band-64k")
	caps.Add("ofs-delta")
	if opts.Features.Shallow {
		caps.Add("shallow")
		caps.Add("deepen-since")
		caps.Add("deepen-not")
		caps.Add("deepen-relative")
	}
	caps.Add("no-progress")
	caps.Add("include-tag")
	caps.Add("multi_ack_detailed")

	if opts.NativeAuthority != nil {
		effTip := opts.NativeAuthority.AllowTipSHA1InWant || opts.NativeAuthority.AllowAnySHA1InWant
		effReach := opts.NativeAuthority.AllowReachableSHA1InWant || opts.NativeAuthority.AllowAnySHA1InWant
		if effTip {
			caps.Add("allow-tip-sha1-in-want")
		}
		if effReach {
			caps.Add("allow-reachable-sha1-in-want")
		}
	} else {
		switch opts.IDPolicy {
		case IDPolicyTipsOnly:
			// Neither allow-tip-sha1-in-want nor allow-reachable-sha1-in-want.
		case IDPolicyWithinView:
			caps.Add("allow-reachable-sha1-in-want")
		case IDPolicyAnythingInStore:
			caps.Add("allow-tip-sha1-in-want")
			caps.Add("allow-reachable-sha1-in-want")
		}
	}

	if exKind == ConversationStateless {
		caps.Add("no-done")
	}
	if view != nil {
		// HEAD symref first, then remaining symrefs in ServedView order.
		if headEnt, ok := view.Entry(mustRefName("HEAD")); ok && headEnt.HasSymref && !headEnt.Unborn {
			caps.AddSymref(headEnt.Name, headEnt.SymrefTarget)
		}
		for _, ent := range view.entries {
			if ent.Name.String() != "HEAD" && ent.HasSymref && !ent.Unborn {
				caps.AddSymref(ent.Name, ent.SymrefTarget)
			}
		}
	}
	if opts.Features.Filter {
		caps.Add("filter")
	}
	if opts.Features.SessionID != "" {
		caps.AddValue("session-id", opts.Features.SessionID)
	}
	if format == object.SHA256 {
		caps.AddValue("object-format", "sha256")
	} else if opts.Features.AdvertiseSHA1ObjectFormat {
		caps.AddValue("object-format", "sha1")
	}
	if opts.Features.Agent != "" {
		caps.AddValue("agent", opts.Features.Agent)
	}
	return caps
}

func buildUploadV2Capabilities(format object.Format, opts UploadPackOptions) (CapabilityList, error) {
	var caps CapabilityList
	if opts.Features.Agent != "" {
		caps.AddValue("agent", opts.Features.Agent)
	}
	if opts.Features.LsRefsUnborn {
		caps.AddValue("ls-refs", "unborn")
	} else {
		caps.Add("ls-refs")
	}

	var fetchSub []string
	if opts.Features.Shallow {
		fetchSub = append(fetchSub, "shallow")
	}
	if opts.Features.WaitForDone {
		fetchSub = append(fetchSub, "wait-for-done")
	}
	if opts.Features.Filter {
		fetchSub = append(fetchSub, "filter")
	}
	if opts.Features.RefInWant {
		fetchSub = append(fetchSub, "ref-in-want")
	}
	if opts.Features.SidebandAll {
		fetchSub = append(fetchSub, "sideband-all")
	}
	if opts.Features.PackfileURIs {
		fetchSub = append(fetchSub, "packfile-uris")
	}
	if len(fetchSub) > 0 {
		caps.AddValue("fetch", strings.Join(fetchSub, " "))
	} else {
		caps.Add("fetch")
	}

	if opts.Features.ServerOptions {
		caps.Add("server-option")
	}
	if format == object.SHA256 {
		caps.AddValue("object-format", "sha256")
	} else if opts.Features.AdvertiseSHA1ObjectFormat {
		caps.AddValue("object-format", "sha1")
	}
	if opts.Features.SessionID != "" {
		caps.AddValue("session-id", opts.Features.SessionID)
	}
	if opts.Features.ObjectInfo {
		var oiAttrs []string
		if opts.Features.ObjectInfoSize {
			oiAttrs = append(oiAttrs, "size")
		}
		if opts.Features.ObjectInfoType {
			oiAttrs = append(oiAttrs, "type")
		}
		caps.AddValue("object-info", strings.Join(oiAttrs, " "))
	}
	if opts.Features.BundleURI {
		caps.Add("bundle-uri")
	}
	if len(opts.Features.PromisorRemotes) > 0 {
		val, err := FormatPromisorRemoteCapability(opts.Features.PromisorRemotes)
		if err != nil {
			return CapabilityList{}, err
		}
		caps.AddValue("promisor-remote", val)
	}
	return caps, nil
}

func mustRefName(raw string) reference.Name {
	n, err := reference.NewName(raw)
	if err != nil {
		panic(err)
	}
	return n
}

func writeUploadError(ctx context.Context, pw *pktline.Writer, sidebandAll bool, msg string) {
	if pw == nil {
		return
	}
	clean := strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, msg)
	if sidebandAll {
		if mux, err := pktline.NewSidebandMux(pw, pktline.Sideband64k); err == nil {
			_, _ = mux.WriteText(ctx, pktline.BandError, clean)
		}
		return
	}
	_ = pw.WriteErr(ctx, clean)
}

func writeClientSafeUploadError(ctx context.Context, pw *pktline.Writer, msg string) {
	writeUploadError(ctx, pw, false, msg)
}

func resolveUploadViews(
	noFetchCtx context.Context,
	format object.Format,
	objs object.Reader,
	peelTags bool,
	needAllView bool,
	opts UploadPackOptions,
) (servedView *ServedView, allView *ServedView, err error) {
	advSrc := opts.References
	var hiddenPred RefPredicate
	if opts.NativeAuthority != nil {
		if advSrc == nil {
			advSrc = opts.NativeAuthority.AllReferences
		}
		hiddenPred = opts.NativeAuthority.IsHidden
	}
	servedView, err = SnapshotServedView(noFetchCtx, format, advSrc, objs, peelTags, hiddenPred)
	if err != nil {
		return nil, nil, err
	}
	if needAllView && opts.NativeAuthority != nil {
		if opts.NativeAuthority.AllReferences != nil {
			allView, err = SnapshotServedView(noFetchCtx, format, opts.NativeAuthority.AllReferences, objs, false, nil)
			if err != nil {
				return nil, nil, err
			}
		} else if hasRefPredicate(hiddenPred) {
			allView, err = SnapshotServedView(noFetchCtx, format, advSrc, objs, false, nil)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return servedView, allView, nil
}

// ServeUploadPack executes one server-side git-upload-pack operation
// (advertisement, v2 ls-refs / object-info / bundle-uri / fetch, continuous
// v0/v1 fetch, or stateless v0/v1 negotiation/fetch round) over ex and opts,
// returning an immutable [UploadPackRecord] on every ending without mutating
// repository state.
func ServeUploadPack(ctx context.Context, ex ServerExchange, opts UploadPackOptions) (rec UploadPackRecord, retErr error) {
	if ctx == nil {
		panic("transport: nil context.Context in ServeUploadPack is misuse")
	}
	defer func() {
		if ex.Closer == nil {
			return
		}
		// In ProtocolV2 on a continuous stream, close Closer only when this call ended
		// the conversation (EOF flush or error), not after an advertisement or
		// intermediate command.
		if ex.Kind == ConversationStream && rec.HasVersion && rec.Version == ProtocolV2 && retErr == nil && rec.Phase != "eof" {
			return
		}
		_ = ex.Closer.Close()
	}()

	rec.Kind = ex.Kind
	rec.AuthenticatedUser = ex.AuthenticatedUser
	rec.PeerAddress = ex.PeerAddress
	rec.RepositoryPath = ex.RepositoryPath
	effIDPolicy := cmp.Or(opts.IDPolicy, IDPolicyWithinView)
	rec.IDPolicy = effIDPolicy
	rec.ProofPolicy = opts.ProofPolicy
	rec.TotalNegotiationRounds = opts.Limits.PriorRounds
	if opts.NativeAuthority != nil {
		rec.AuthorityProfile = "native-upload-pack"
		rec.EffectiveAllowTip = opts.NativeAuthority.AllowTipSHA1InWant || opts.NativeAuthority.AllowAnySHA1InWant
		rec.EffectiveAllowReachable = opts.NativeAuthority.AllowReachableSHA1InWant || opts.NativeAuthority.AllowAnySHA1InWant
		rec.EffectiveAllowAny = opts.NativeAuthority.AllowAnySHA1InWant
	} else {
		rec.AuthorityProfile = effIDPolicy.String()
		rec.EffectiveAllowTip = effIDPolicy == IDPolicyAnythingInStore
		rec.EffectiveAllowReachable = effIDPolicy == IDPolicyWithinView || effIDPolicy == IDPolicyAnythingInStore
		rec.EffectiveAllowAny = effIDPolicy == IDPolicyAnythingInStore
	}

	// 1. Preflight format mismatch -> invalid serving policy -> cancellation.
	format, ver, err := preflightUploadPack(ex, opts)
	if err != nil {
		rec.Version = ver
		rec.HasVersion = ex.Version.IsSet() || ver != ProtocolV0
		rec.Phase = "preflight"
		return rec, err
	}
	opts.IDPolicy = effIDPolicy
	rec.Version = ver
	rec.HasVersion = true
	if err := ctx.Err(); err != nil {
		rec.Phase = "preflight"
		return rec, err
	}

	// 2. Disable fetch-on-miss across all composed calls.
	noFetchCtx := promisor.WithoutFetch(ctx)
	objs := opts.Objects
	if opts.GraphAccelerator != nil || opts.ReachabilityAccelerator != nil || opts.Promisor != nil {
		objs = wrapReaderWithAccelerators(objs, opts.GraphAccelerator, opts.ReachabilityAccelerator, opts.Promisor)
	}
	if opts.Promisor != nil {
		objs = promisor.NewClassifierReader(objs)
	} else if _, hasPS := object.UnwrapAs[promisor.Source](objs); hasPS {
		if _, hasPC := object.UnwrapAs[promisor.Checker](objs); !hasPC {
			objs = promisor.NewClassifierReader(objs)
		}
	}

	shallowSrc := opts.Shallow
	if shallowSrc == nil {
		if ss, ok := object.UnwrapAs[shallow.Source](objs); ok {
			shallowSrc = ss
		}
	}
	var repoShallow []object.ID
	if shallowSrc != nil {
		shIDs, sErr := shallowSrc.ShallowBoundary(noFetchCtx)
		if sErr != nil {
			rec.Phase = "shallow-source"
			return rec, sErr
		}
		repoShallow = object.NormalizeIDSet(shIDs)
		if len(repoShallow) > 0 {
			if _, active := object.UnwrapAs[shallow.ActiveSource](objs); !active {
				objs = shallow.WithBoundaries(objs, repoShallow)
			}
		}
	}

	pw, err := NewProtocolWriter(ex.Writer, ServiceUploadPack, opt.Of(ver), "advertisement", opts.Limits.Wire)
	if err != nil {
		rec.Phase = "init"
		return rec, err
	}

	// 3. Protocol v2 serving (`advertisement` or single command).
	if ver == ProtocolV2 {
		v2Caps, cErr := buildUploadV2Capabilities(format, opts)
		if cErr != nil {
			rec.Phase = "advertisement"
			return rec, &InvalidServingPolicyError{
				Service: ServiceUploadPack,
				Field:   "Features",
				Reason:  cErr.Error(),
				Cause:   cErr,
			}
		}
		if ex.AdvertiseOnly {
			rec.Phase = "advertisement"
			if err := WriteV2Advertisement(noFetchCtx, pw, V2Advertisement{
				Service:      ServiceUploadPack,
				Format:       format,
				Capabilities: v2Caps,
			}, opts.Limits.Wire); err != nil {
				return rec, err
			}
			return rec, nil
		}

		pr, rErr := NewProtocolReader(ex.Reader, ServiceUploadPack, opt.Of(ProtocolV2), "command", opts.Limits.Wire)
		if rErr != nil {
			rec.Phase = "command"
			return rec, rErr
		}
		return serveUploadPackV2Command(noFetchCtx, pr, pw, ex, format, objs, repoShallow, v2Caps, opts, &rec)
	}

	// 4. Protocol v0/v1 serving (`advertisement`, continuous stream fetch, or stateless round).
	view, allView, vErr := resolveUploadViews(noFetchCtx, format, objs, true, !ex.AdvertiseOnly, opts)
	if vErr != nil {
		rec.Phase = "view"
		return rec, vErr
	}
	v0Caps := buildUploadV0Capabilities(format, view, ex.Kind, opts)

	if ex.Kind == ConversationStream || ex.AdvertiseOnly {
		rec.Phase = "advertisement"
		var advRefs []AdvertisedRef
		var listed []ServedRef
		for _, sr := range view.entries {
			if sr.Unborn {
				continue
			}
			listed = append(listed, sr)
			advRefs = append(advRefs, AdvertisedRef{
				Name:      sr.Name,
				ID:        sr.ID,
				PeeledID:  sr.PeeledID,
				HasPeeled: sr.HasPeeled,
			})
		}
		rec.ListedRefs = listed
		var advShallow []object.ID
		if opts.Features.Shallow && len(repoShallow) > 0 {
			// Only advertise repository shallow commits that are admitted in view.
			memEval := newMembershipEvaluator(ServiceUploadPack, ver, true, objs, view, opts.ProofPolicy, opts.MembershipBounds, opts.MembershipProvider, opts.ReachabilityAccelerator)
			for _, sid := range repoShallow {
				if opts.IDPolicy == IDPolicyAnythingInStore || opts.NativeAuthority != nil {
					advShallow = append(advShallow, sid)
				} else if _, disp, mErr := memEval.evaluateUniform(noFetchCtx, "shallow", sid, opts.IDPolicy); mErr == nil && disp.Admitted() {
					advShallow = append(advShallow, sid)
				}
			}
		}
		if err := WriteV0Advertisement(noFetchCtx, pw, V0Advertisement{
			Version:      ver,
			Service:      ServiceUploadPack,
			Format:       format,
			Capabilities: v0Caps,
			Refs:         advRefs,
			Shallow:      advShallow,
		}, opts.Limits.Wire); err != nil {
			return rec, err
		}
		if ex.AdvertiseOnly {
			return rec, nil
		}
	}

	pr, rErr := NewProtocolReader(ex.Reader, ServiceUploadPack, opt.Of(ver), "wants", opts.Limits.Wire)
	if rErr != nil {
		rec.Phase = "wants"
		return rec, rErr
	}
	return serveUploadPackV0Fetch(noFetchCtx, pr, pw, ex, ver, format, objs, view, allView, repoShallow, v0Caps, opts, &rec)
}

type readerWithAccelerators struct {
	object.ReaderDecorator
	graphAccel  revision.GraphAccelerator
	objAccel    revision.ObjectReachabilityAccelerator
	promisorSrc promisor.Source
}

func wrapReaderWithAccelerators(base object.Reader, ga revision.GraphAccelerator, oa revision.ObjectReachabilityAccelerator, ps promisor.Source) object.Reader {
	if base == nil {
		return nil
	}
	r := readerWithAccelerators{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		graphAccel:      ga,
		objAccel:        oa,
		promisorSrc:     ps,
	}
	if f, ok := object.UnwrapAs[object.Formatter](base); ok {
		return &formatterReaderWithAccelerators{readerWithAccelerators: r, fmt: f}
	}
	return &r
}

type formatterReaderWithAccelerators struct {
	readerWithAccelerators
	fmt object.Formatter
}

func (r *formatterReaderWithAccelerators) Format() object.Format {
	return r.fmt.Format()
}

func (r *formatterReaderWithAccelerators) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(obj.ID(), obj.Kind(), obj, r)
}

func (r *readerWithAccelerators) Object(ctx context.Context, id object.ID) (object.Object, error) {
	obj, err := r.Base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.NewLazyObject(obj.ID(), obj.Kind(), obj, r)
}

func (r *readerWithAccelerators) InterceptedCapabilities() []any {
	var caps []any
	if r.graphAccel != nil {
		caps = append(caps, r.graphAccel)
	}
	if r.objAccel != nil {
		caps = append(caps, r.objAccel)
	}
	if r.promisorSrc != nil {
		caps = append(caps, r.promisorSrc)
	}
	return caps
}

func checkUploadApproval(
	ctx context.Context,
	pw *pktline.Writer,
	sidebandAll bool,
	approver RequestApprover,
	req UploadApprovalRequest,
	rec *UploadPackRecord,
) error {
	rec.ApprovalChecked = true
	if approver == nil {
		rec.Approved = true
		return nil
	}
	if fn, ok := approver.(RequestApproverFunc); ok && fn == nil {
		rec.Approved = true
		return nil
	}
	dec, err := approver.ApproveUpload(ctx, req)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return ctx.Err()
		}
		writeUploadError(ctx, pw, sidebandAll, "upload-pack: internal server error")
		return &ServingFunctionFailedError{
			Service:    ServiceUploadPack,
			Version:    req.Version,
			HasVersion: true,
			Phase:      "approval",
			Role:       "RequestApprover",
			Subject:    req.Command,
			Reason:     err.Error(),
			Cause:      err,
		}
	}
	if !dec.Approved {
		rec.Approved = false
		rec.ApprovalReason = dec.Reason
		clientMsg := cmp.Or(dec.Reason, "request denied")
		writeUploadError(ctx, pw, sidebandAll, clientMsg)
		return &RequestDeniedError{
			Service:    ServiceUploadPack,
			Version:    req.Version,
			HasVersion: true,
			Phase:      "approval",
			Command:    req.Command,
			Reason:     clientMsg,
		}
	}
	rec.Approved = true
	rec.ApprovalReason = dec.Reason
	return nil
}

type uploadAuthorityEvaluator struct {
	version       ProtocolVersion
	kind          ConversationKind
	objs          object.Reader
	servedView    *ServedView
	allView       *ServedView
	idPolicy      IDPolicy
	native        *NativeUploadAuthority
	mem           *membershipEvaluator
	ourRefTipIDs  map[object.ID]bool
	advTipIDs     map[object.ID]bool
	hiddenCommits []object.Commit
	ourCommits    []object.Commit
	nativeLoaded  bool
}

func newUploadAuthorityEvaluator(
	version ProtocolVersion,
	kind ConversationKind,
	objs object.Reader,
	servedView *ServedView,
	allView *ServedView,
	opts UploadPackOptions,
) *uploadAuthorityEvaluator {
	mem := newMembershipEvaluator(
		ServiceUploadPack,
		version,
		true,
		objs,
		servedView,
		opts.ProofPolicy,
		opts.MembershipBounds,
		opts.MembershipProvider,
		opts.ReachabilityAccelerator,
	)
	advTips := make(map[object.ID]bool)
	if servedView != nil {
		for _, r := range servedView.entries {
			if !r.Unborn && r.ID.IsSet() && !r.ID.IsNull() {
				advTips[r.ID] = true
			}
		}
	}
	ourTips := make(map[object.ID]bool, len(advTips))
	for k := range advTips {
		ourTips[k] = true
	}
	if opts.NativeAuthority != nil {
		effTip := opts.NativeAuthority.AllowTipSHA1InWant || opts.NativeAuthority.AllowAnySHA1InWant
		effReach := opts.NativeAuthority.AllowReachableSHA1InWant || opts.NativeAuthority.AllowAnySHA1InWant
		if (effTip || effReach) && allView != nil {
			for _, r := range allView.entries {
				if !r.Unborn && r.ID.IsSet() && !r.ID.IsNull() {
					ourTips[r.ID] = true
				}
			}
		}
	}
	return &uploadAuthorityEvaluator{
		version:      version,
		kind:         kind,
		objs:         objs,
		servedView:   servedView,
		allView:      allView,
		idPolicy:     opts.IDPolicy,
		native:       opts.NativeAuthority,
		mem:          mem,
		ourRefTipIDs: ourTips,
		advTipIDs:    advTips,
	}
}

func (a *uploadAuthorityEvaluator) syncRecord(rec *UploadPackRecord) {
	rec.MembershipVisitsConsumed = a.mem.visitedUsed
	rec.MembershipRecords = slices.Clone(a.mem.records)
}

func (a *uploadAuthorityEvaluator) ensureNativeCommits(noFetchCtx context.Context) (bool, error) {
	if a.nativeLoaded {
		return true, nil
	}
	seen := make(map[object.ID]bool)
	for tipID := range a.ourRefTipIDs {
		if err := noFetchCtx.Err(); err != nil {
			return false, err
		}
		if !a.mem.consumeVisit(1) {
			return false, nil
		}
		obj, err := a.objs.Object(noFetchCtx, tipID)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				continue
			}
			return false, err
		}
		cur := obj
		visited := map[object.ID]bool{cur.ID(): true}
		for cur.Kind() == object.KindTag {
			tag, ok := cur.(object.Tag)
			if !ok {
				wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindTag, cur, a.objs)
				if wErr != nil {
					return false, wErr
				}
				tag = wrapped.(object.Tag)
			}
			tgt, tErr := tag.Target(noFetchCtx)
			if tErr != nil {
				cur = nil
				break
			}
			if visited[tgt.ID()] {
				cur = nil
				break
			}
			visited[tgt.ID()] = true
			if !a.mem.consumeVisit(1) {
				return false, nil
			}
			nxt, nErr := a.objs.Object(noFetchCtx, tgt.ID())
			if nErr != nil {
				cur = nil
				break
			}
			cur = nxt
		}
		if cur != nil && cur.Kind() == object.KindCommit && !seen[cur.ID()] {
			seen[cur.ID()] = true
			if cm, ok := cur.(object.Commit); ok {
				a.ourCommits = append(a.ourCommits, cm)
			} else if wrapped, wErr := object.NewLazyObject(cur.ID(), object.KindCommit, cur, a.objs); wErr == nil {
				a.ourCommits = append(a.ourCommits, wrapped.(object.Commit))
			}
		}
	}
	a.nativeLoaded = true
	return true, nil
}

func (a *uploadAuthorityEvaluator) evaluate(noFetchCtx context.Context, route string, id object.ID) (object.Object, ProofDisposition, error) {
	if a.native == nil {
		return a.mem.evaluateUniform(noFetchCtx, route, id, a.idPolicy)
	}

	// Native upload authority per-route rules.
	obj, err := a.objs.Object(noFetchCtx, id)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, a.mem.record(route, id, ProofAbsent, false), nil
		}
		return nil, 0, err
	}

	effTip := a.native.AllowTipSHA1InWant || a.native.AllowAnySHA1InWant
	effReach := a.native.AllowReachableSHA1InWant || a.native.AllowAnySHA1InWant
	effAny := a.native.AllowAnySHA1InWant

	// In protocol v2, or on haves/shallow/deepen-not/sparse-blob, or when AllowAnySHA1InWant is set,
	// native Git upload-pack admits any held object by ID.
	if a.version == ProtocolV2 || effAny || (route != "want" && route != "object-info") {
		hidden := !a.advTipIDs[id]
		return obj, a.mem.record(route, id, ProofAdmittedNative, hidden), nil
	}

	// V0/v1 explicit want:
	if a.ourRefTipIDs[id] {
		hidden := !a.advTipIDs[id]
		if !hidden {
			return obj, a.mem.record(route, id, ProofAdmittedTip, false), nil
		}
		return obj, a.mem.record(route, id, ProofAdmittedNative, true), nil
	}
	_ = effTip

	if a.kind != ConversationStateless && !effReach {
		return nil, a.mem.record(route, id, ProofOutsidePolicy, false), nil
	}

	// Stateless v0/v1 or allowReachableSHA1InWant: non-tip commit reachability
	// check from ourRefTips (peeling tags to commits; non-commit trees/blobs
	// produce empty rev-list output in native Git and are admitted).
	targetObj := obj
	visitedTags := map[object.ID]bool{targetObj.ID(): true}
	for targetObj.Kind() == object.KindTag {
		tag, ok := targetObj.(object.Tag)
		if !ok {
			wrapped, wErr := object.NewLazyObject(targetObj.ID(), object.KindTag, targetObj, a.objs)
			if wErr != nil {
				return nil, 0, wErr
			}
			tag = wrapped.(object.Tag)
		}
		tgt, tErr := tag.Target(noFetchCtx)
		if tErr != nil {
			if errors.Is(tErr, object.ErrNotFound) || errors.Is(tErr, promisor.ErrPromised) {
				return nil, a.mem.record(route, id, ProofAbsent, false), nil
			}
			return nil, 0, tErr
		}
		if visitedTags[tgt.ID()] {
			break
		}
		visitedTags[tgt.ID()] = true
		if !a.mem.consumeVisit(1) {
			return nil, a.mem.record(route, id, ProofInconclusive, false), nil
		}
		nxt, nErr := a.objs.Object(noFetchCtx, tgt.ID())
		if nErr != nil {
			if errors.Is(nErr, object.ErrNotFound) || errors.Is(nErr, promisor.ErrPromised) {
				return nil, a.mem.record(route, id, ProofAbsent, false), nil
			}
			return nil, 0, nErr
		}
		targetObj = nxt
	}

	if targetObj.Kind() != object.KindCommit {
		return obj, a.mem.record(route, id, ProofAdmittedNative, true), nil
	}

	okLoaded, lErr := a.ensureNativeCommits(noFetchCtx)
	if lErr != nil {
		return nil, 0, lErr
	}
	if !okLoaded {
		return nil, a.mem.record(route, id, ProofInconclusive, false), nil
	}

	visited := make(map[object.ID]bool, len(a.ourCommits))
	queue := make([]object.Commit, 0, len(a.ourCommits))
	for _, tip := range a.ourCommits {
		if !visited[tip.ID()] {
			visited[tip.ID()] = true
			queue = append(queue, tip)
		}
	}
	for len(queue) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return nil, 0, err
		}
		cur := queue[0]
		queue = queue[1:]
		if !a.mem.consumeVisit(1) {
			return nil, a.mem.record(route, id, ProofInconclusive, false), nil
		}
		if cur.ID() == targetObj.ID() {
			return obj, a.mem.record(route, id, ProofAdmittedNative, !a.advTipIDs[id]), nil
		}
		parents, pErr := cur.Parents(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return nil, 0, pErr
		}
		for _, p := range parents {
			if p.ID() == targetObj.ID() {
				return obj, a.mem.record(route, id, ProofAdmittedNative, !a.advTipIDs[id]), nil
			}
			if !visited[p.ID()] {
				visited[p.ID()] = true
				queue = append(queue, p)
			}
		}
	}
	return nil, a.mem.record(route, id, ProofOutsidePolicy, false), nil
}

func (a *uploadAuthorityEvaluator) evaluateBundleContent(noFetchCtx context.Context, id object.ID) (object.Object, ProofDisposition, error) {
	pol := IDPolicyWithinView
	if a.idPolicy == IDPolicyAnythingInStore || (a.native != nil && a.native.AllowAnySHA1InWant) {
		pol = IDPolicyAnythingInStore
	}
	return a.mem.evaluateUniform(noFetchCtx, "bundle-verify", id, pol)
}

func (a *uploadAuthorityEvaluator) evaluatePackContent(noFetchCtx context.Context, id object.ID) (object.Object, ProofDisposition, error) {
	if a.native != nil {
		return a.evaluate(noFetchCtx, "verify", id)
	}
	pol := a.idPolicy
	if pol == IDPolicyTipsOnly {
		pol = IDPolicyWithinView
	}
	return a.mem.evaluateUniform(noFetchCtx, "verify", id, pol)
}

func (a *uploadAuthorityEvaluator) requiredDispositionError(phase string, id object.ID, disp ProofDisposition) error {
	if disp == ProofInconclusive {
		return &MembershipUnavailableError{
			Service:     ServiceUploadPack,
			Version:     a.version,
			HasVersion:  true,
			Phase:       phase,
			ID:          id,
			ProofPolicy: a.mem.proofPolicy.String(),
			Bound:       a.mem.bounds.MaxVisitedObjects,
			Observed:    a.mem.visitedUsed,
			Reason:      "membership proof inconclusive under active proof policy or bounds",
		}
	}
	return &OutsideViewError{
		Service:    ServiceUploadPack,
		Version:    a.version,
		HasVersion: true,
		Phase:      phase,
		ID:         id,
		Policy:     a.idPolicy.String(),
		Reason:     fmt.Sprintf("object %s is unavailable under %s (%s)", id, a.idPolicy, disp),
	}
}

func checkFilterAllowedByFeatures(filterSpec string, feats UploadPackFeatures, ver ProtocolVersion, phase string) error {
	if filterSpec == "" {
		return nil
	}
	if !feats.Filter {
		return &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      phase,
			Direction:  pktline.DirectionRead,
			Field:      "filter",
			Reason:     "filter capability is disabled",
		}
	}
	var allowed map[string]bool
	if len(feats.AllowedFilterForms) > 0 {
		allowed = make(map[string]bool, len(feats.AllowedFilterForms))
		for _, form := range feats.AllowedFilterForms {
			allowed[strings.ToLower(strings.TrimSpace(form))] = true
		}
	}
	var inspect func(sub string, inCombine bool) error
	inspect = func(sub string, inCombine bool) error {
		raw := sub
		if inCombine {
			dec, err := urlUnescapeFilterSub(sub)
			if err != nil {
				return &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "filter", Reason: err.Error(), Cause: err}
			}
			raw = dec
		}
		if rest, ok := strings.CutPrefix(raw, "combine:"); ok {
			if allowed != nil && !allowed["combine"] {
				return &ProtocolError{Service: ServiceUploadPack, Version: ver, HasVersion: true, Phase: phase, Direction: pktline.DirectionRead, Field: "filter", Reason: "filter 'combine' not supported"}
			}
			for part := range strings.SplitSeq(rest, "+") {
				if err := inspect(part, true); err != nil {
					return err
				}
			}
			return nil
		}
		var formKey string
		switch {
		case raw == "blob:none":
			formKey = "blob:none"
		case strings.HasPrefix(raw, "blob:limit="):
			formKey = "blob:limit"
		case strings.HasPrefix(raw, "tree:"):
			formKey = "tree"
			if maxTreeDepth, ok := feats.MaxFilterTreeDepth.Get(); ok {
				d, err := strconv.Atoi(strings.TrimPrefix(raw, "tree:"))
				if err != nil || d > maxTreeDepth {
					return &ProtocolError{
						Service:    ServiceUploadPack,
						Version:    ver,
						HasVersion: true,
						Phase:      phase,
						Direction:  pktline.DirectionRead,
						Field:      "filter",
						Reason:     fmt.Sprintf("tree filter depth exceeds maximum %d", maxTreeDepth),
					}
				}
			}
		case strings.HasPrefix(raw, "sparse:oid="):
			formKey = "sparse:oid"
		case strings.HasPrefix(raw, "object:type="):
			formKey = "object:type"
		}
		if allowed != nil && !allowed[formKey] {
			return &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      phase,
				Direction:  pktline.DirectionRead,
				Field:      "filter",
				Reason:     fmt.Sprintf("filter %q not supported", formKey),
			}
		}
		return nil
	}
	return inspect(filterSpec, false)
}

func resolveRefNameInServedView(view *ServedView, raw string) (ServedRef, bool) {
	if view == nil || raw == "" {
		return ServedRef{}, false
	}
	candidates := []string{
		raw,
		"refs/" + raw,
		"refs/tags/" + raw,
		"refs/heads/" + raw,
		"refs/remotes/" + raw,
		"refs/remotes/" + raw + "/HEAD",
	}
	for _, cand := range candidates {
		n, err := reference.NewName(cand)
		if err != nil {
			continue
		}
		if ent, ok := view.Entry(n); ok && !ent.Unborn {
			return ent, true
		}
	}
	return ServedRef{}, false
}

// resolveSparseFilterInView parses filterSpec strictly against view without
// consulting hidden refs, reflogs, index entries, or host paths, and verifies
// every resolved sparse-blob ID against auth before any walk reads its patterns.
func resolveSparseFilterInView(
	noFetchCtx context.Context,
	format object.Format,
	filterSpec string,
	view *ServedView,
	objs object.Reader,
	customResolver revision.BlobExpressionResolver,
	auth *uploadAuthorityEvaluator,
	pw *pktline.Writer,
	sidebandAll bool,
	ver ProtocolVersion,
) (revision.ObjectFilter, error) {
	if filterSpec == "" {
		return revision.ObjectFilter{}, nil
	}
	viewResolver := servedViewBlobResolver{
		customResolver: customResolver,
		view:           view,
		objs:           objs,
		auth:           auth,
	}
	allowedForms := revision.FormSpecialName | revision.FormReferenceName | revision.FormFullID | revision.FormAncestorStep | revision.FormParentStep | revision.FormPeeling | revision.FormTreePath
	parsed, err := revision.ParseFilterSpec(noFetchCtx, format, filterSpec, revision.ParseFilterOptions{
		BlobResolver: viewResolver,
		AllowedForms: allowedForms,
	})
	if err != nil {
		if noFetchCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return revision.ObjectFilter{}, noFetchCtx.Err()
		}
		if errors.Is(err, ErrOutsideView) || errors.Is(err, ErrMembershipUnavailable) {
			writeUploadError(noFetchCtx, pw, sidebandAll, "cannot access sparseoid blob")
			return revision.ObjectFilter{}, err
		}
		if errors.Is(err, object.ErrStorageFailure) || errors.Is(err, object.ErrCorrupt) {
			writeUploadError(noFetchCtx, pw, sidebandAll, "upload-pack: internal server error")
			return revision.ObjectFilter{}, err
		}
		writeUploadError(noFetchCtx, pw, sidebandAll, "invalid filter-spec")
		return revision.ObjectFilter{}, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "filter",
			Direction:  pktline.DirectionRead,
			Field:      "filter",
			Reason:     err.Error(),
			Cause:      err,
		}
	}

	var checkSparseIDs func(f revision.ObjectFilter) error
	checkSparseIDs = func(f revision.ObjectFilter) error {
		switch f.Kind() {
		case revision.FilterKindSparseBlob:
			blobID, _ := f.SparseBlobID()
			blobObj, disp, eErr := auth.evaluate(noFetchCtx, "sparse-blob", blobID)
			if eErr != nil {
				writeUploadError(noFetchCtx, pw, sidebandAll, "upload-pack: internal server error")
				return eErr
			}
			if !disp.Admitted() {
				writeUploadError(noFetchCtx, pw, sidebandAll, "cannot access sparseoid blob")
				return auth.requiredDispositionError("filter", blobID, disp)
			}
			if blobObj.Kind() != object.KindBlob {
				writeUploadError(noFetchCtx, pw, sidebandAll, "sparse:oid did not resolve to a blob")
				return &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "filter",
					Direction:  pktline.DirectionRead,
					Field:      "sparse:oid",
					Reason:     fmt.Sprintf("sparse:oid %s has kind %s, expected blob", blobID, blobObj.Kind()),
				}
			}
		case revision.FilterKindCombine:
			for _, sub := range f.Subfilters() {
				if err := checkSparseIDs(sub); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := checkSparseIDs(parsed); err != nil {
		return revision.ObjectFilter{}, err
	}
	return parsed, nil
}

type servedViewBlobResolver struct {
	customResolver revision.BlobExpressionResolver
	view           *ServedView
	objs           object.Reader
	auth           *uploadAuthorityEvaluator
}

func (r servedViewBlobResolver) CheckBlobExpression(format object.Format, expr string, allowed revision.FormCategory) error {
	if r.customResolver != nil {
		if checker, ok := r.customResolver.(revision.BlobExpressionChecker); ok {
			return checker.CheckBlobExpression(format, expr, allowed)
		}
		return nil
	}
	return checkServedViewBlobExprSyntax(format, expr, allowed)
}

func (r servedViewBlobResolver) ResolveBlobExpression(
	ctx context.Context,
	format object.Format,
	expr string,
	allowed revision.FormCategory,
) (revision.BlobExpressionResult, error) {
	if r.customResolver != nil {
		return r.customResolver.ResolveBlobExpression(ctx, format, expr, allowed)
	}
	if err := checkServedViewBlobExprSyntax(format, expr, allowed); err != nil {
		return revision.BlobExpressionResult{}, err
	}
	return evalServedViewBlobExpr(ctx, format, expr, r.view, r.objs, r.auth)
}

func splitTopLevelRevTreePath(expr string) (revPart, treePath string, hasTreePath bool) {
	braceDepth := 0
	for i := 0; i < len(expr); i++ {
		if i+1 < len(expr) && (expr[i] == '^' || expr[i] == '@') && expr[i+1] == '{' {
			braceDepth++
			i++
			continue
		}
		if expr[i] == '}' && braceDepth > 0 {
			braceDepth--
			continue
		}
		if expr[i] == ':' && braceDepth == 0 {
			return expr[:i], expr[i+1:], true
		}
	}
	return expr, "", false
}

func checkServedViewBlobExprSyntax(format object.Format, expr string, allowed revision.FormCategory) error {
	if expr == "" || strings.ContainsAny(expr, "\x00\r\n") || strings.HasPrefix(expr, "-") {
		return &revision.InvalidExpressionError{
			Expression: expr,
			Operand:    expr,
			Reason:     "invalid sparse:oid expression",
		}
	}
	if len(expr) > 2 && strings.HasPrefix(expr, ":/") {
		if !allowed.Has(revision.FormMessageSearch) {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    expr,
				Form:       "message-search",
				Categories: revision.FormMessageSearch,
			}
		}
	} else if strings.HasPrefix(expr, ":") {
		if !allowed.Has(revision.FormIndexPath) {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    expr,
				Form:       "index-path",
				Categories: revision.FormIndexPath,
			}
		}
	}
	if id, pErr := object.ParseID(format, expr); pErr == nil {
		if !allowed.Has(revision.FormFullID) && !allowed.Has(revision.FormReferenceName) {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    expr,
				Form:       "full-id",
				Categories: revision.FormFullID | revision.FormReferenceName,
			}
		}
		if id.IsNull() {
			return &revision.InvalidObjectFilterError{
				Spec:   "sparse:oid=" + expr,
				Reason: "sparse:oid resolved to zero ID",
			}
		}
		return nil
	}

	revPart, _, hasTreePath := splitTopLevelRevTreePath(expr)
	if hasTreePath && !allowed.Has(revision.FormTreePath) {
		return &revision.FormRefusedError{
			Expression: expr,
			Operand:    expr,
			Form:       "tree-path",
			Categories: revision.FormTreePath,
		}
	}
	if revPart == "" || strings.HasPrefix(revPart, "-") {
		return &revision.InvalidExpressionError{
			Expression: expr,
			Operand:    revPart,
			Reason:     "invalid sparse:oid revision base",
		}
	}
	if strings.Contains(revPart, "^{/") {
		if !allowed.Has(revision.FormMessageSearch) {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    revPart,
				Form:       "message-search",
				Categories: revision.FormMessageSearch,
			}
		}
	}
	if strings.Contains(revPart, "@{") {
		if allowed&(revision.FormReferenceHistory|revision.FormTracking) == 0 {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    revPart,
				Form:       "reference-history",
				Categories: revision.FormReferenceHistory | revision.FormTracking,
			}
		}
	}
	if strings.Contains(revPart, "..") || (strings.HasPrefix(revPart, "^") && !strings.HasPrefix(revPart, "^{")) {
		if !allowed.Has(revision.FormRange) {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    revPart,
				Form:       "range",
				Categories: revision.FormRange,
			}
		}
	}
	if strings.Contains(revPart, "^!") || strings.Contains(revPart, "^@") || strings.Contains(revPart, "^-") {
		if !allowed.Has(revision.FormParentSet) {
			return &revision.FormRefusedError{
				Expression: expr,
				Operand:    revPart,
				Form:       "parent-set",
				Categories: revision.FormParentSet,
			}
		}
	}

	s := revPart
	for len(s) > 0 {
		if strings.HasSuffix(s, "}") {
			idx := strings.LastIndex(s[:len(s)-1], "^{")
			if idx < 0 {
				return &revision.InvalidExpressionError{
					Expression: expr,
					Operand:    revPart,
					Reason:     "unmatched closing brace in sparse:oid revision",
				}
			}
			inside := s[idx+2 : len(s)-1]
			switch inside {
			case "", "commit", "tree", "blob", "tag", "object":
				if !allowed.Has(revision.FormPeeling) {
					return &revision.FormRefusedError{
						Expression: expr,
						Operand:    revPart,
						Form:       "peeling",
						Categories: revision.FormPeeling,
					}
				}
			default:
				return &revision.InvalidExpressionError{
					Expression: expr,
					Operand:    revPart,
					Reason:     fmt.Sprintf("unknown peel type %q in sparse:oid revision", inside),
				}
			}
			s = s[:idx]
			continue
		}
		dStart := len(s)
		for dStart > 0 && s[dStart-1] >= '0' && s[dStart-1] <= '9' {
			dStart--
		}
		if dStart > 0 && (s[dStart-1] == '~' || s[dStart-1] == '^') {
			opCh := s[dStart-1]
			if dStart < len(s) {
				if _, err := strconv.Atoi(s[dStart:]); err != nil {
					return &revision.InvalidExpressionError{
						Expression: expr,
						Operand:    revPart,
						Reason:     "invalid step count in sparse:oid revision",
					}
				}
			}
			if opCh == '~' && !allowed.Has(revision.FormAncestorStep) {
				return &revision.FormRefusedError{
					Expression: expr,
					Operand:    revPart,
					Form:       "ancestor-step",
					Categories: revision.FormAncestorStep,
				}
			}
			if opCh == '^' && !allowed.Has(revision.FormParentStep) {
				return &revision.FormRefusedError{
					Expression: expr,
					Operand:    revPart,
					Form:       "parent-step",
					Categories: revision.FormParentStep,
				}
			}
			s = s[:dStart-1]
			continue
		}
		break
	}
	if s == "" || (s != "@" && strings.ContainsAny(s, "~^{}@")) {
		return &revision.InvalidExpressionError{
			Expression: expr,
			Operand:    revPart,
			Reason:     "malformed revision syntax in sparse:oid",
		}
	}
	if id, pErr := object.ParseID(format, s); pErr == nil && id.IsNull() {
		return &revision.InvalidObjectFilterError{
			Spec:   "sparse:oid=" + expr,
			Reason: "sparse:oid base resolved to zero ID",
		}
	}
	return nil
}

func evalServedViewBlobExpr(
	noFetchCtx context.Context,
	format object.Format,
	expr string,
	view *ServedView,
	objs object.Reader,
	auth *uploadAuthorityEvaluator,
) (revision.BlobExpressionResult, error) {
	if err := checkServedViewBlobExprSyntax(format, expr, revision.FormSpecialName|revision.FormReferenceName|revision.FormFullID|revision.FormAncestorStep|revision.FormParentStep|revision.FormPeeling|revision.FormTreePath); err != nil {
		return revision.BlobExpressionResult{}, err
	}
	// Full storage-format hex OID directly: leave KindKnown=false so checkSparseIDs
	// evaluates membership BEFORE checking Kind == KindBlob (uniformly reporting
	// "cannot access sparseoid blob" for both absent and hidden objects).
	if id, pErr := object.ParseID(format, expr); pErr == nil && !id.IsNull() {
		return revision.BlobExpressionResult{ID: id}, nil
	}

	revPart, treePath, hasTreePath := splitTopLevelRevTreePath(expr)

	// Validate treePath syntax upfront BEFORE opening or evaluating any revision object!
	var parts []string
	cleanPath := ""
	if hasTreePath {
		cleanPath = strings.TrimPrefix(treePath, "/")
		if cleanPath != "" {
			parts = strings.Split(cleanPath, "/")
			for _, comp := range parts {
				if comp == "" || comp == "." || comp == ".." {
					return revision.BlobExpressionResult{}, &ProtocolError{
						Service: ServiceUploadPack,
						Phase:   "filter",
						Field:   "sparse:oid",
						Reason:  "invalid tree path component in sparse:oid",
					}
				}
			}
		}
	}

	curObj, err := evalServedViewRevObject(noFetchCtx, format, revPart, view, objs, auth)
	if err != nil {
		return revision.BlobExpressionResult{}, err
	}
	if !hasTreePath {
		return revision.BlobExpressionResult{
			ID: curObj.ID(),
		}, nil
	}

	// Peel curObj to a tree and walk treePath components.
	treeObj, err := peelObjectToTree(noFetchCtx, curObj, objs)
	if err != nil {
		return revision.BlobExpressionResult{}, err
	}
	if cleanPath == "" {
		return revision.BlobExpressionResult{
			ID: treeObj.ID(),
		}, nil
	}
	curTree := treeObj
	for idx, comp := range parts {
		entries, tErr := curTree.Entries(noFetchCtx)
		if tErr != nil {
			return revision.BlobExpressionResult{}, tErr
		}
		var matched object.Entry
		for _, ent := range entries {
			if ent.Name() == comp {
				matched = ent
				break
			}
		}
		if matched == nil {
			return revision.BlobExpressionResult{}, &OutsideViewError{
				Service: ServiceUploadPack,
				Phase:   "filter",
				Reason:  "sparse:oid tree path not found",
			}
		}
		matchedID := matched.TargetID()
		isLast := idx == len(parts)-1
		if isLast {
			return revision.BlobExpressionResult{
				ID: matchedID,
			}, nil
		}
		nextObj, oErr := objs.Object(noFetchCtx, matchedID)
		if oErr != nil {
			return revision.BlobExpressionResult{}, &OutsideViewError{
				Service: ServiceUploadPack,
				Phase:   "filter",
				ID:      matchedID,
				Reason:  "sparse:oid intermediate tree unavailable",
			}
		}
		if nextObj.Kind() != object.KindTree {
			return revision.BlobExpressionResult{}, &ProtocolError{
				Service: ServiceUploadPack,
				Phase:   "filter",
				Field:   "sparse:oid",
				Reason:  "non-tree intermediate component in sparse:oid path",
			}
		}
		if tr, ok := nextObj.(object.Tree); ok {
			curTree = tr
		} else {
			wrapped, wErr := object.NewLazyObject(nextObj.ID(), object.KindTree, nextObj, objs)
			if wErr != nil {
				return revision.BlobExpressionResult{}, wErr
			}
			curTree = wrapped.(object.Tree)
		}
	}
	return revision.BlobExpressionResult{}, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "unresolved sparse:oid"}
}

type revStepOp struct {
	kind  byte // '~', '^', 'p' (peel)
	count int
	peel  string
}

func evalServedViewRevObject(
	noFetchCtx context.Context,
	format object.Format,
	rev string,
	view *ServedView,
	objs object.Reader,
	auth *uploadAuthorityEvaluator,
) (object.Object, error) {
	var ops []revStepOp
	s := rev
	for len(s) > 0 {
		if strings.HasSuffix(s, "}") {
			if idx := strings.LastIndex(s[:len(s)-1], "^{"); idx >= 0 {
				inside := s[idx+2 : len(s)-1]
				ops = append(ops, revStepOp{kind: 'p', peel: inside})
				s = s[:idx]
				continue
			}
		}
		dStart := len(s)
		for dStart > 0 && s[dStart-1] >= '0' && s[dStart-1] <= '9' {
			dStart--
		}
		if dStart > 0 && (s[dStart-1] == '~' || s[dStart-1] == '^') {
			opCh := s[dStart-1]
			n := 1
			if dStart < len(s) {
				v, err := strconv.Atoi(s[dStart:])
				if err != nil {
					return nil, &ProtocolError{Service: ServiceUploadPack, Phase: "filter", Field: "sparse:oid", Reason: "invalid step count"}
				}
				n = v
			}
			ops = append(ops, revStepOp{kind: opCh, count: n})
			s = s[:dStart-1]
			continue
		}
		break
	}
	if s == "@" {
		s = "HEAD"
	}
	var baseID object.ID
	if sr, ok := resolveRefNameInServedView(view, s); ok {
		baseID = sr.ID
	} else if parsedID, pErr := object.ParseID(format, s); pErr == nil && !parsedID.IsNull() {
		baseID = parsedID
	} else {
		return nil, &OutsideViewError{
			Service: ServiceUploadPack,
			Phase:   "filter",
			Reason:  fmt.Sprintf("unknown or hidden revision %q in sparse:oid", s),
		}
	}

	// Enforce view/membership authority on baseID BEFORE opening, peeling, stepping,
	// or walking trees so hidden objects can never be probed via `<oid>:path` or `<oid>^{...}`!
	if auth != nil {
		_, disp, eErr := auth.evaluate(noFetchCtx, "sparse-blob", baseID)
		if eErr != nil {
			return nil, eErr
		}
		if !disp.Admitted() {
			return nil, auth.requiredDispositionError("filter", baseID, disp)
		}
	}

	cur, err := objs.Object(noFetchCtx, baseID)
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", ID: baseID, Reason: "sparse:oid base absent"}
		}
		return nil, err
	}

	// Apply ops in reverse (left-to-right)!
	slices.Reverse(ops)
	for _, op := range ops {
		switch op.kind {
		case 'p':
			cur, err = peelObjectByTarget(noFetchCtx, cur, op.peel, objs)
			if err != nil {
				return nil, err
			}
		case '~':
			cm, cErr := peelObjectToCommit(noFetchCtx, cur, objs)
			if cErr != nil {
				return nil, cErr
			}
			for range op.count {
				parents, pErr := cm.Parents(noFetchCtx)
				if pErr != nil || len(parents) == 0 {
					return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "ancestor step outside available history"}
				}
				cm = parents[0]
			}
			cur = cm
		case '^':
			cm, cErr := peelObjectToCommit(noFetchCtx, cur, objs)
			if cErr != nil {
				return nil, cErr
			}
			if op.count == 0 {
				cur = cm
			} else {
				parents, pErr := cm.Parents(noFetchCtx)
				if pErr != nil || op.count > len(parents) {
					return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "parent step outside available history"}
				}
				cur = parents[op.count-1]
			}
		}
	}
	return cur, nil
}

func peelObjectToCommit(noFetchCtx context.Context, obj object.Object, objs object.Reader) (object.Commit, error) {
	cur := obj
	visited := map[object.ID]bool{cur.ID(): true}
	for cur.Kind() == object.KindTag {
		tag, ok := cur.(object.Tag)
		if !ok {
			wrapped, err := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
			if err != nil {
				return nil, err
			}
			tag = wrapped.(object.Tag)
		}
		tgt, err := tag.Target(noFetchCtx)
		if err != nil || visited[tgt.ID()] {
			return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "unable to peel tag to commit"}
		}
		visited[tgt.ID()] = true
		cur, err = objs.Object(noFetchCtx, tgt.ID())
		if err != nil {
			return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "peeled commit absent"}
		}
	}
	if cur.Kind() != object.KindCommit {
		return nil, &ProtocolError{Service: ServiceUploadPack, Phase: "filter", Field: "sparse:oid", Reason: "expected commit-ish"}
	}
	if cm, ok := cur.(object.Commit); ok {
		return cm, nil
	}
	wrapped, err := object.NewLazyObject(cur.ID(), object.KindCommit, cur, objs)
	if err != nil {
		return nil, err
	}
	return wrapped.(object.Commit), nil
}

func resolveCommitRootTree(noFetchCtx context.Context, cm object.Commit, objs object.Reader) (object.Tree, error) {
	trLink, err := cm.Tree(noFetchCtx)
	if err != nil {
		return nil, err
	}
	tObj, err := objs.Object(noFetchCtx, trLink.ID())
	if err != nil {
		if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
			return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", ID: trLink.ID(), Reason: "commit root tree absent"}
		}
		return nil, err
	}
	if tObj.Kind() != object.KindTree {
		return nil, &object.UnexpectedObjectTypeError{ID: trLink.ID(), Expected: object.KindTree, Actual: tObj.Kind()}
	}
	if tr, ok := tObj.(object.Tree); ok {
		return tr, nil
	}
	wrapped, err := object.NewLazyObject(tObj.ID(), object.KindTree, tObj, objs)
	if err != nil {
		return nil, err
	}
	return wrapped.(object.Tree), nil
}

func peelObjectToTree(noFetchCtx context.Context, obj object.Object, objs object.Reader) (object.Tree, error) {
	cur := obj
	if cur.Kind() == object.KindTag {
		cm, err := peelObjectToCommit(noFetchCtx, cur, objs)
		if err == nil {
			return resolveCommitRootTree(noFetchCtx, cm, objs)
		}
	}
	visited := map[object.ID]bool{cur.ID(): true}
	for cur.Kind() == object.KindTag {
		tag, ok := cur.(object.Tag)
		if !ok {
			wrapped, err := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
			if err != nil {
				return nil, err
			}
			tag = wrapped.(object.Tag)
		}
		tgt, err := tag.Target(noFetchCtx)
		if err != nil || visited[tgt.ID()] {
			return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "unable to peel tag to tree"}
		}
		visited[tgt.ID()] = true
		cur, err = objs.Object(noFetchCtx, tgt.ID())
		if err != nil {
			return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "peeled tree absent"}
		}
	}
	if cur.Kind() == object.KindCommit {
		cm, err := peelObjectToCommit(noFetchCtx, cur, objs)
		if err != nil {
			return nil, err
		}
		return resolveCommitRootTree(noFetchCtx, cm, objs)
	}
	if cur.Kind() != object.KindTree {
		return nil, &ProtocolError{Service: ServiceUploadPack, Phase: "filter", Field: "sparse:oid", Reason: "expected tree-ish"}
	}
	if tr, ok := cur.(object.Tree); ok {
		return tr, nil
	}
	wrapped, err := object.NewLazyObject(cur.ID(), object.KindTree, cur, objs)
	if err != nil {
		return nil, err
	}
	return wrapped.(object.Tree), nil
}

func peelObjectByTarget(noFetchCtx context.Context, obj object.Object, target string, objs object.Reader) (object.Object, error) {
	switch target {
	case "", "object":
		cur := obj
		visited := map[object.ID]bool{cur.ID(): true}
		for cur.Kind() == object.KindTag {
			tag, ok := cur.(object.Tag)
			if !ok {
				wrapped, err := object.NewLazyObject(cur.ID(), object.KindTag, cur, objs)
				if err != nil {
					return nil, err
				}
				tag = wrapped.(object.Tag)
			}
			tgt, err := tag.Target(noFetchCtx)
			if err != nil || visited[tgt.ID()] {
				return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "unable to peel tag"}
			}
			visited[tgt.ID()] = true
			cur, err = objs.Object(noFetchCtx, tgt.ID())
			if err != nil {
				return nil, &OutsideViewError{Service: ServiceUploadPack, Phase: "filter", Reason: "peeled target absent"}
			}
			if target == "object" {
				return cur, nil
			}
		}
		return cur, nil
	case "commit":
		return peelObjectToCommit(noFetchCtx, obj, objs)
	case "tree":
		return peelObjectToTree(noFetchCtx, obj, objs)
	case "blob":
		peeled, err := peelObjectByTarget(noFetchCtx, obj, "", objs)
		if err != nil {
			return nil, err
		}
		if peeled.Kind() != object.KindBlob {
			return nil, &ProtocolError{Service: ServiceUploadPack, Phase: "filter", Field: "sparse:oid", Reason: "expected blob"}
		}
		return peeled, nil
	case "tag":
		if obj.Kind() != object.KindTag {
			return nil, &ProtocolError{Service: ServiceUploadPack, Phase: "filter", Field: "sparse:oid", Reason: "expected tag"}
		}
		return obj, nil
	default:
		return nil, &ProtocolError{Service: ServiceUploadPack, Phase: "filter", Field: "sparse:oid", Reason: fmt.Sprintf("unsupported peel target %q", target)}
	}
}

func evaluateClientShallowDeclarations(
	noFetchCtx context.Context,
	rawShallow []object.ID,
	auth *uploadAuthorityEvaluator,
	pw *pktline.Writer,
	sidebandAll bool,
	ver ProtocolVersion,
) ([]object.ID, error) {
	var admitted []object.ID
	seen := make(map[object.ID]bool, len(rawShallow))
	for _, sid := range rawShallow {
		if seen[sid] {
			continue
		}
		obj, disp, err := auth.evaluate(noFetchCtx, "shallow", sid)
		if err != nil {
			writeUploadError(noFetchCtx, pw, sidebandAll, "upload-pack: internal server error")
			return nil, err
		}
		if !disp.Admitted() {
			// absent, inadmissible, or inconclusive shallow declaration is IGNORED!
			continue
		}
		if obj.Kind() != object.KindCommit {
			writeUploadError(noFetchCtx, pw, sidebandAll, fmt.Sprintf("shallow must be a commit, not a %s", obj.Kind()))
			return nil, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "shallow",
				Direction:  pktline.DirectionRead,
				Field:      "shallow",
				Reason:     fmt.Sprintf("client shallow %s has kind %s, expected commit", sid, obj.Kind()),
			}
		}
		seen[sid] = true
		admitted = append(admitted, sid)
	}
	return admitted, nil
}

// computeUploadShallow computes the request-local shallow boundary, any
// unshallowed parent seed commits, and the shallow/unshallow wire reply for
// depth, deepen-relative, deepen-since, deepen-not, and shallow-server v2
// fetches without mutating the repository's shallow store.
func computeUploadShallow(
	noFetchCtx context.Context,
	baseObjs object.Reader,
	repoShallow []object.ID,
	wantObjects []object.Object,
	clientShallow []object.ID,
	depth DepthSpec,
	view *ServedView,
	auth *uploadAuthorityEvaluator,
	pw *pktline.Writer,
	sidebandAll bool,
	ver ProtocolVersion,
) (ShallowUpdate, []object.ID, []object.Object, bool, error) {
	hasDepth := depth.Deepen > 0 || depth.DeepenSince.IsSet() || len(depth.DeepenNot) > 0
	serverShallowV2 := ver == ProtocolV2 && len(repoShallow) > 0
	if !hasDepth && len(clientShallow) == 0 && !serverShallowV2 {
		return ShallowUpdate{}, repoShallow, nil, false, nil
	}

	// Collect wanted commits (peeling wanted tags to commits).
	var wantCommits []object.Commit
	seenWantCommit := make(map[object.ID]bool)
	for _, wo := range wantObjects {
		cm, err := peelObjectToCommit(noFetchCtx, wo, baseObjs)
		if err == nil && cm != nil && !seenWantCommit[cm.ID()] {
			seenWantCommit[cm.ID()] = true
			wantCommits = append(wantCommits, cm)
		}
	}

	if !hasDepth && !serverShallowV2 {
		// Client supplied shallow lines without deepening on v0/v1 (or non-shallow v2):
		// effective boundary is repoShallow ∪ clientShallow.
		merged := object.NormalizeIDSet(slices.Concat(repoShallow, clientShallow))
		return ShallowUpdate{}, merged, nil, false, nil
	}

	// Resolve deepen-not references strictly in view.
	var notCommits []object.Commit
	for _, rawRev := range depth.DeepenNot {
		sr, ok := resolveRefNameInServedView(view, rawRev)
		if !ok {
			writeUploadError(noFetchCtx, pw, sidebandAll, fmt.Sprintf("Cannot find deepen-not ref %s", rawRev))
			return ShallowUpdate{}, nil, nil, false, &OutsideViewError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "deepen-not",
				Reason:     fmt.Sprintf("deepen-not reference %q not in served view", rawRev),
			}
		}
		notObj, disp, eErr := auth.evaluate(noFetchCtx, "deepen-not", sr.ID)
		if eErr != nil {
			writeUploadError(noFetchCtx, pw, sidebandAll, "upload-pack: internal server error")
			return ShallowUpdate{}, nil, nil, false, eErr
		}
		if !disp.Admitted() {
			writeUploadError(noFetchCtx, pw, sidebandAll, fmt.Sprintf("Cannot find deepen-not ref %s", rawRev))
			return ShallowUpdate{}, nil, nil, false, auth.requiredDispositionError("deepen-not", sr.ID, disp)
		}
		cm, cErr := peelObjectToCommit(noFetchCtx, notObj, baseObjs)
		if cErr != nil {
			writeUploadError(noFetchCtx, pw, sidebandAll, fmt.Sprintf("deepen-not %s is not a commit", rawRev))
			return ShallowUpdate{}, nil, nil, false, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "deepen-not",
				Direction:  pktline.DirectionRead,
				Field:      "deepen-not",
				Reason:     fmt.Sprintf("deepen-not %q does not peel to a commit", rawRev),
			}
		}
		notCommits = append(notCommits, cm)
	}

	if len(wantCommits) == 0 {
		merged := object.NormalizeIDSet(slices.Concat(repoShallow, clientShallow))
		return ShallowUpdate{}, merged, nil, hasDepth, nil
	}

	repoShallowSet := make(map[object.ID]bool, len(repoShallow))
	for _, id := range repoShallow {
		repoShallowSet[id] = true
	}
	clientShallowSet := make(map[object.ID]bool, len(clientShallow))
	for _, id := range clientShallow {
		clientShallowSet[id] = true
	}

	// Compute excluded commit closure of notCommits (in baseObjs respecting repoShallow).
	notReachable := make(map[object.ID]bool)
	if len(notCommits) > 0 {
		q := slices.Clone(notCommits)
		for _, nc := range q {
			notReachable[nc.ID()] = true
		}
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			if repoShallowSet[cur.ID()] {
				continue
			}
			parents, pErr := cur.Parents(noFetchCtx)
			if pErr != nil {
				return ShallowUpdate{}, nil, nil, false, pErr
			}
			for _, p := range parents {
				if !notReachable[p.ID()] {
					notReachable[p.ID()] = true
					q = append(q, p)
				}
			}
		}
	}

	type depthNode struct {
		commit object.Commit
		depth  int
	}

	// For deepen-relative with numeric deepen: compute the minimum 1-based depth
	// from wantCommits to any reachable clientShallow commit (`minShallowDepth`).
	// If no clientShallow commit is reachable (`minShallowDepth == 0`), return an
	// empty ShallowUpdate while keeping existing boundaries!
	maxDepth := math.MaxInt32
	if hasDepth && depth.Deepen > 0 && depth.Deepen < math.MaxInt32 {
		maxDepth = depth.Deepen
		if depth.DeepenRelative {
			if len(clientShallowSet) == 0 {
				merged := object.NormalizeIDSet(slices.Concat(repoShallow, clientShallow))
				return ShallowUpdate{}, merged, nil, true, nil
			}
			minShallowDepth := 0
			probeBest := make(map[object.ID]int)
			var probeQ []depthNode
			for _, wc := range wantCommits {
				if notReachable[wc.ID()] {
					continue
				}
				probeBest[wc.ID()] = 1
				probeQ = append(probeQ, depthNode{commit: wc, depth: 1})
			}
			for len(probeQ) > 0 {
				if err := noFetchCtx.Err(); err != nil {
					return ShallowUpdate{}, nil, nil, false, err
				}
				cur := probeQ[0]
				probeQ = probeQ[1:]
				if cur.depth > probeBest[cur.commit.ID()] {
					continue
				}
				if clientShallowSet[cur.commit.ID()] && (minShallowDepth == 0 || cur.depth < minShallowDepth) {
					minShallowDepth = cur.depth
				}
				if repoShallowSet[cur.commit.ID()] {
					continue
				}
				parents, pErr := cur.commit.Parents(noFetchCtx)
				if pErr != nil {
					if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
						continue
					}
					return ShallowUpdate{}, nil, nil, false, pErr
				}
				nextD := cur.depth + 1
				for _, p := range parents {
					if notReachable[p.ID()] {
						continue
					}
					if prev, seen := probeBest[p.ID()]; !seen || nextD < prev {
						probeBest[p.ID()] = nextD
						probeQ = append(probeQ, depthNode{commit: p, depth: nextD})
					}
				}
			}
			if minShallowDepth == 0 {
				merged := object.NormalizeIDSet(slices.Concat(repoShallow, clientShallow))
				return ShallowUpdate{}, merged, nil, true, nil
			}
			if int64(depth.Deepen)+int64(minShallowDepth) >= math.MaxInt32 {
				maxDepth = math.MaxInt32
			} else {
				maxDepth = depth.Deepen + minShallowDepth
			}
		}
	}

	bestDepth := make(map[object.ID]int)
	commitsByID := make(map[object.ID]object.Commit)
	var discoveryOrder []object.ID

	enqueue := func(cm object.Commit, d int, queue *[]depthNode) error {
		id := cm.ID()
		if notReachable[id] {
			return nil
		}
		if sinceTS, ok := depth.DeepenSince.Get(); ok {
			ts, tsErr := commitTimestampSeconds(noFetchCtx, baseObjs, cm)
			if tsErr != nil {
				return tsErr
			}
			if ts < sinceTS {
				return nil
			}
		}
		if prev, seen := bestDepth[id]; seen && d >= prev {
			return nil
		}
		if _, seen := commitsByID[id]; !seen {
			commitsByID[id] = cm
			discoveryOrder = append(discoveryOrder, id)
		}
		bestDepth[id] = d
		*queue = append(*queue, depthNode{commit: cm, depth: d})
		return nil
	}

	var queue []depthNode
	for _, wc := range wantCommits {
		if eErr := enqueue(wc, 1, &queue); eErr != nil {
			return ShallowUpdate{}, nil, nil, false, eErr
		}
	}

	if len(bestDepth) == 0 {
		if hasDepth {
			// every wanted commit was excluded by deepen-since / deepen-not!
			writeUploadError(noFetchCtx, pw, sidebandAll, "no commits selected for shallow requests")
			return ShallowUpdate{}, nil, nil, false, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "shallow",
				Direction:  pktline.DirectionRead,
				Field:      "deepen",
				Reason:     "depth selection excluded every wanted commit",
			}
		}
		merged := object.NormalizeIDSet(slices.Concat(repoShallow, clientShallow))
		return ShallowUpdate{}, merged, nil, false, nil
	}

	for len(queue) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return ShallowUpdate{}, nil, nil, false, err
		}
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > bestDepth[cur.commit.ID()] {
			continue
		}
		if repoShallowSet[cur.commit.ID()] || cur.depth >= maxDepth {
			continue
		}
		nextDepth := cur.depth + 1
		parents, pErr := cur.commit.Parents(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return ShallowUpdate{}, nil, nil, false, pErr
		}
		for _, p := range parents {
			if eErr := enqueue(p, nextDepth, &queue); eErr != nil {
				return ShallowUpdate{}, nil, nil, false, eErr
			}
		}
	}

	// Classify each included commit in discoveryOrder:
	// - Included commit is a shallow boundary iff repoShallowSet[id], or (when
	//   numeric maxDepth is finite) bestDepth[id] >= maxDepth, or it has at least
	//   one parent omitted from bestDepth!
	// - Otherwise it is an unshallowed interior commit (if it was in clientShallowSet
	//   and hasDepth is true, emit in Unshallow and seed its kept parents into pack selection!).
	var newShallow []object.ID
	var unshallow []object.ID
	var unshallowParents []object.Object
	seenUnshallowParent := make(map[object.ID]bool)
	var effectiveBoundary []object.ID
	effectiveSet := make(map[object.ID]bool)

	for _, id := range discoveryOrder {
		cm := commitsByID[id]
		isBoundary := repoShallowSet[id] || (maxDepth < math.MaxInt32 && bestDepth[id] >= maxDepth)
		parents, pErr := cm.Parents(noFetchCtx)
		if pErr != nil && !errors.Is(pErr, object.ErrNotFound) && !errors.Is(pErr, promisor.ErrPromised) {
			return ShallowUpdate{}, nil, nil, false, pErr
		}
		if !isBoundary {
			for _, p := range parents {
				if _, kept := bestDepth[p.ID()]; !kept {
					isBoundary = true
					break
				}
			}
		}
		if isBoundary {
			if !effectiveSet[id] {
				effectiveSet[id] = true
				effectiveBoundary = append(effectiveBoundary, id)
			}
			if !clientShallowSet[id] {
				newShallow = append(newShallow, id)
			}
		} else if hasDepth && clientShallowSet[id] && !repoShallowSet[id] {
			unshallow = append(unshallow, id)
			for _, p := range parents {
				if _, kept := bestDepth[p.ID()]; kept && !seenUnshallowParent[p.ID()] {
					seenUnshallowParent[p.ID()] = true
					unshallowParents = append(unshallowParents, p)
				}
			}
		}
	}
	// Preserve any repoShallow IDs outside discoveryOrder as server-side boundaries.
	for _, rsid := range repoShallow {
		if !effectiveSet[rsid] {
			effectiveSet[rsid] = true
			effectiveBoundary = append(effectiveBoundary, rsid)
		}
	}
	// Keep all clientShallow commits in effectiveBoundary for negotiation and
	// excluded-have cuts (so `have <unshallowed>` never prunes newly unshallowed
	// parents, while `unshallowParents` seeds those newly unshallowed parents!).
	for _, csid := range clientShallow {
		if !effectiveSet[csid] {
			effectiveSet[csid] = true
			effectiveBoundary = append(effectiveBoundary, csid)
		}
	}

	return ShallowUpdate{
		Shallow:   newShallow,
		Unshallow: unshallow,
	}, object.NormalizeIDSet(effectiveBoundary), unshallowParents, true, nil
}

type uploadNegotiationState struct {
	objs          object.Reader
	wantObjects   []object.Object
	wantCommits   []object.Commit
	admitted      map[object.ID]bool
	commonOrder   []object.ID
	commonObjs    []object.Object
	commonCommits []object.Commit
	oldestHave    int64
	hasOldest     bool
}

func newUploadNegotiationState(noFetchCtx context.Context, objs object.Reader, wantObjects []object.Object) (*uploadNegotiationState, error) {
	var wantCommits []object.Commit
	seen := make(map[object.ID]bool)
	for _, wo := range wantObjects {
		// Re-bind commit to the active (possibly shallow-wrapped) objs reader!
		rebound, err := objs.Object(noFetchCtx, wo.ID())
		if err != nil {
			rebound = wo
		}
		cm, cErr := peelObjectToCommit(noFetchCtx, rebound, objs)
		if cErr == nil && cm != nil && !seen[cm.ID()] {
			seen[cm.ID()] = true
			wantCommits = append(wantCommits, cm)
		}
	}
	return &uploadNegotiationState{
		objs:        objs,
		wantObjects: wantObjects,
		wantCommits: wantCommits,
		admitted:    make(map[object.ID]bool),
	}, nil
}

func commitTimestampSeconds(noFetchCtx context.Context, objs object.Reader, cm object.Commit) (int64, error) {
	if ga, ok := lookupCommitGraphCapability(objs); ok && ga != nil {
		if sec, found, err := ga.CommitterTime(noFetchCtx, cm.ID()); err == nil && found {
			return sec, nil
		}
	}
	ident, err := cm.Committer(noFetchCtx)
	if err != nil {
		return 0, err
	}
	return ident.When.Seconds, nil
}

// addAdmittedHave records an admitted have object in first-seen order,
// deduplicating exact repeated have IDs and tracking oldestHave without
// parent/child arrival-order suppression.
func (n *uploadNegotiationState) addAdmittedHave(noFetchCtx context.Context, id object.ID) (newlyAdded bool, err error) {
	if n.admitted[id] {
		return false, nil
	}
	obj, err := n.objs.Object(noFetchCtx, id)
	if err != nil {
		return false, err
	}
	var cm object.Commit
	if obj.Kind() == object.KindCommit {
		if c, ok := obj.(object.Commit); ok {
			cm = c
		} else {
			wrapped, wErr := object.NewLazyObject(id, object.KindCommit, obj, n.objs)
			if wErr != nil {
				return false, wErr
			}
			cm = wrapped.(object.Commit)
		}
		ts, tsErr := commitTimestampSeconds(noFetchCtx, n.objs, cm)
		if tsErr != nil {
			return false, tsErr
		}
		if !n.hasOldest || ts < n.oldestHave {
			n.oldestHave = ts
			n.hasOldest = true
		}
	}
	n.admitted[id] = true
	n.commonOrder = append(n.commonOrder, id)
	n.commonObjs = append(n.commonObjs, obj)
	if cm != nil {
		n.commonCommits = append(n.commonCommits, cm)
	}
	return true, nil
}

// canStopNegotiating evaluates negotiation readiness: with at least one common
// object known, every wanted history path can reach a known common object or
// its ancestors within the oldest-have timestamp cutoff under the active
// negotiation graph.
func (n *uploadNegotiationState) canStopNegotiating(noFetchCtx context.Context) (bool, error) {
	if len(n.commonOrder) == 0 {
		return false, nil
	}
	for _, wo := range n.wantObjects {
		if wo.Kind() != object.KindCommit && wo.Kind() != object.KindTag {
			if !n.admitted[wo.ID()] {
				return false, nil
			}
		}
	}
	if len(n.wantCommits) == 0 {
		return true, nil
	}

	covered := make(map[object.ID]bool, len(n.admitted)+len(n.commonCommits)*2)
	for id := range n.admitted {
		covered[id] = true
	}
	expanded := make(map[object.ID]bool, len(n.commonCommits))
	stack := make([]object.Commit, 0, len(n.commonCommits))
	for _, cm := range n.commonCommits {
		if !expanded[cm.ID()] {
			expanded[cm.ID()] = true
			stack = append(stack, cm)
		}
	}
	for len(stack) > 0 {
		if err := noFetchCtx.Err(); err != nil {
			return false, err
		}
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		parents, pErr := cur.Parents(noFetchCtx)
		if pErr != nil {
			if errors.Is(pErr, object.ErrNotFound) || errors.Is(pErr, promisor.ErrPromised) {
				continue
			}
			return false, pErr
		}
		for _, p := range parents {
			pid := p.ID()
			covered[pid] = true
			if expanded[pid] {
				continue
			}
			if n.hasOldest {
				ts, tsErr := commitTimestampSeconds(noFetchCtx, n.objs, p)
				if tsErr != nil {
					if errors.Is(tsErr, object.ErrNotFound) || errors.Is(tsErr, promisor.ErrPromised) {
						continue
					}
					return false, tsErr
				}
				if ts < n.oldestHave {
					continue
				}
			}
			expanded[pid] = true
			stack = append(stack, p)
		}
	}

	// Memoized DFS: state 0=unvisited, 1=visiting, 2=covered, 3=uncovered
	memo := make(map[object.ID]uint8)
	var allPathsCovered func(cm object.Commit) (bool, error)
	allPathsCovered = func(cm object.Commit) (bool, error) {
		id := cm.ID()
		if covered[id] {
			return true, nil
		}
		switch memo[id] {
		case 2:
			return true, nil
		case 3, 1:
			return false, nil
		}
		if n.hasOldest {
			ts, tsErr := commitTimestampSeconds(noFetchCtx, n.objs, cm)
			if tsErr != nil {
				if errors.Is(tsErr, object.ErrNotFound) || errors.Is(tsErr, promisor.ErrPromised) {
					memo[id] = 3
					return false, nil
				}
				return false, tsErr
			}
			if ts < n.oldestHave {
				memo[id] = 3
				return false, nil
			}
		}
		memo[id] = 1
		parents, err := cm.Parents(noFetchCtx)
		if err != nil {
			if errors.Is(err, object.ErrNotFound) || errors.Is(err, promisor.ErrPromised) {
				memo[id] = 3
				return false, nil
			}
			return false, err
		}
		if len(parents) == 0 {
			memo[id] = 3
			return false, nil
		}
		for _, p := range parents {
			ok, pErr := allPathsCovered(p)
			if pErr != nil {
				return false, pErr
			}
			if !ok {
				memo[id] = 3
				return false, nil
			}
		}
		memo[id] = 2
		return true, nil
	}

	for _, wc := range n.wantCommits {
		if err := noFetchCtx.Err(); err != nil {
			return false, err
		}
		ok, err := allPathsCovered(wc)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// collectReceiverHasClosure computes the authorized receiver-has object set
// from admitted common objects and their client-held reachable closure,
// respecting the active shallow cuts.
func collectReceiverHasClosure(
	noFetchCtx context.Context,
	walkObjs object.Reader,
	commonObjs []object.Object,
	objAccel revision.ObjectReachabilityAccelerator,
) ([]object.ID, error) {
	if len(commonObjs) == 0 {
		return nil, nil
	}
	var commonCommits []object.Commit
	var explicitRoots []revision.ExplicitRoot
	seen := make(map[object.ID]bool)
	for _, co := range commonObjs {
		if seen[co.ID()] {
			continue
		}
		seen[co.ID()] = true
		if co.Kind() == object.KindCommit {
			rebound, err := walkObjs.Object(noFetchCtx, co.ID())
			if err == nil {
				if cm, ok := rebound.(object.Commit); ok {
					commonCommits = append(commonCommits, cm)
					continue
				}
			}
		}
		explicitRoots = append(explicitRoots, revision.ExplicitIDRoot(co.ID()))
	}

	var receiverHas []object.ID
	hasSet := make(map[object.ID]bool)
	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts: commonCommits,
		},
		Roots: explicitRoots,
		Options: revision.ObjectWalkOptions{
			MissingPolicy: revision.MissingOmit,
			PathMode:      revision.ObjectPathsNone,
			Accelerator:   objAccel,
		},
	}
	_, err := revision.WalkObjects(noFetchCtx, walkObjs, def, func(ent revision.ObjectWalkEntry) error {
		if !hasSet[ent.ID] {
			hasSet[ent.ID] = true
			receiverHas = append(receiverHas, ent.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receiverHas, nil
}

// selectFetchObjects walks wanted roots minus common history using
// ExclusionPlain (ordinary lower-bound object exclusion plus exact commit
// exclusion), adding include-tag annotated tags strictly from ServedView whose
// peeled targets were selected, and rejecting unaccepted promised cuts or leaves.
func selectFetchObjects(
	noFetchCtx context.Context,
	walkObjs object.Reader,
	wantObjects []object.Object,
	extraStartObjects []object.Object,
	commonObjs []object.Object,
	filter revision.ObjectFilter,
	includeTag bool,
	promisorAccepted bool,
	servedView *ServedView,
	objAccel revision.ObjectReachabilityAccelerator,
	sparseParser pattern.PathPatternParser,
) ([]object.ID, map[object.ID]string, error) {
	var startCommits []object.Commit
	var excludeCommits []object.Commit
	var roots []revision.ExplicitRoot

	seenStart := make(map[object.ID]bool)
	for _, wo := range slices.Concat(wantObjects, extraStartObjects) {
		if seenStart[wo.ID()] {
			continue
		}
		seenStart[wo.ID()] = true
		rebound, err := walkObjs.Object(noFetchCtx, wo.ID())
		if err != nil {
			return nil, nil, err
		}
		if rebound.Kind() == object.KindCommit {
			if cm, ok := rebound.(object.Commit); ok {
				startCommits = append(startCommits, cm)
				continue
			}
		}
		roots = append(roots, revision.ExplicitObjectRoot(rebound))
	}

	seenExcl := make(map[object.ID]bool)
	for _, co := range commonObjs {
		if seenExcl[co.ID()] {
			continue
		}
		seenExcl[co.ID()] = true
		rebound, err := walkObjs.Object(noFetchCtx, co.ID())
		if err != nil {
			continue
		}
		if rebound.Kind() == object.KindCommit {
			if cm, ok := rebound.(object.Commit); ok {
				excludeCommits = append(excludeCommits, cm)
				continue
			}
		}
		roots = append(roots, revision.ExplicitIDRoot(rebound.ID()).WithExcluded(true))
	}

	selectedIDs := make([]object.ID, 0)
	selectedSet := make(map[object.ID]bool)
	pathHints := make(map[object.ID]string)

	reportOmitted := false
	if !promisorAccepted && !filter.IsZero() {
		hasProm, pErr := promisor.HasActivePromisor(noFetchCtx, walkObjs)
		if pErr != nil {
			return nil, nil, pErr
		}
		reportOmitted = hasProm
	}

	def := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   startCommits,
			Excludes: excludeCommits,
		},
		Roots: roots,
		Options: revision.ObjectWalkOptions{
			Filter:              filter,
			Exclusion:           revision.ExclusionPlain,
			PathMode:            revision.ObjectPathsOptional,
			ReportOmitted:       reportOmitted,
			Accelerator:         objAccel,
			SparsePatternParser: sparseParser,
		},
	}
	rep, err := revision.WalkObjects(noFetchCtx, walkObjs, def, func(ent revision.ObjectWalkEntry) error {
		if !selectedSet[ent.ID] {
			selectedSet[ent.ID] = true
			selectedIDs = append(selectedIDs, ent.ID)
			if ent.HasPath && ent.Path != "" {
				pathHints[ent.ID] = ent.Path
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// Reject promised cuts or non-omitted promised leaves when the client has
	// not accepted promisor objects from this server.
	if !promisorAccepted {
		if len(rep.PromisedCuts) > 0 {
			return nil, nil, &promisor.PromisedError{ID: rep.PromisedCuts[0].ID}
		}
		if len(rep.PromisedLeaves) > 0 {
			omittedSet := make(map[object.ID]bool, len(rep.Omitted))
			for _, oid := range rep.Omitted {
				omittedSet[oid] = true
			}
			for _, leaf := range rep.PromisedLeaves {
				if leaf.Unclassified || !omittedSet[leaf.ID] {
					return nil, nil, &promisor.PromisedError{ID: leaf.ID}
				}
			}
		}
	}

	// include-tag adds ONLY annotated tag objects in ServedView whose peeled
	// targets are in selectedSet (including at anything-in-store)!
	if includeTag && servedView != nil {
		for _, sr := range servedView.entries {
			if sr.Unborn || !sr.HasPeeled || !selectedSet[sr.PeeledID] || selectedSet[sr.ID] {
				continue
			}
			// Walk tag chain from sr.ID down to sr.PeeledID, adding each tag object!
			curID := sr.ID
			visited := map[object.ID]bool{curID: true}
			var chain []object.ID
			validChain := true
			for curID != sr.PeeledID {
				tobj, tErr := walkObjs.Object(noFetchCtx, curID)
				if tErr != nil || tobj.Kind() != object.KindTag {
					validChain = false
					break
				}
				chain = append(chain, curID)
				tag, ok := tobj.(object.Tag)
				if !ok {
					wrapped, wErr := object.NewLazyObject(curID, object.KindTag, tobj, walkObjs)
					if wErr != nil {
						validChain = false
						break
					}
					tag = wrapped.(object.Tag)
				}
				tgt, tgErr := tag.Target(noFetchCtx)
				if tgErr != nil || visited[tgt.ID()] {
					validChain = false
					break
				}
				visited[tgt.ID()] = true
				curID = tgt.ID()
			}
			if validChain {
				for _, tid := range chain {
					if !selectedSet[tid] {
						selectedSet[tid] = true
						selectedIDs = append(selectedIDs, tid)
					}
				}
			}
		}
	}

	return selectedIDs, pathHints, nil
}

// verifyFetchPackContent buffers and verifies pack bytes via pack.Ingest when
// VerifyOfferedContent is true, ensuring every represented object is in
// selectedSet and admitted by auth.
func verifyFetchPackContent(
	noFetchCtx context.Context,
	format object.Format,
	packBytes []byte,
	walkObjs object.Reader,
	allowThin bool,
	receiverHasSet map[object.ID]bool,
	selectedSet map[object.ID]bool,
	auth *uploadAuthorityEvaluator,
	kindLabel string,
	identifier string,
	ver ProtocolVersion,
) (ContentAssertionRecord, []object.ID, error) {
	ingRes, err := pack.Ingest(noFetchCtx, format, bytes.NewReader(packBytes), pack.IngestOptions{
		BaseSource: walkObjs,
		AllowThin:  allowThin,
		ExternalBaseAdmission: pack.BaseAdmitterFunc(func(_ context.Context, baseID object.ID) (bool, error) {
			return allowThin && receiverHasSet[baseID], nil
		}),
	})
	if err != nil {
		verr := &ServingFunctionFailedError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "content-verification",
			Role:       kindLabel,
			Subject:    identifier,
			Reason:     fmt.Sprintf("offered %s failed pack verification: %v", kindLabel, err),
			Cause:      err,
		}
		return ContentAssertionRecord{
			Kind:         kindLabel,
			Identifier:   identifier,
			Asserted:     true,
			Verified:     false,
			ViolationErr: verr,
		}, nil, verr
	}
	entryIDs := make([]object.ID, 0, len(ingRes.Entries))
	for _, ent := range ingRes.Entries {
		entryIDs = append(entryIDs, ent.ID)
		if !selectedSet[ent.ID] {
			verr := &ServingFunctionFailedError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "content-verification",
				Role:       kindLabel,
				Subject:    identifier,
				ID:         ent.ID,
				Reason:     fmt.Sprintf("offered %s contains unselected object %s", kindLabel, ent.ID),
			}
			return ContentAssertionRecord{
				Kind:         kindLabel,
				Identifier:   identifier,
				Checksum:     ingRes.PackChecksum,
				Asserted:     true,
				Verified:     false,
				ObjectCount:  len(ingRes.Entries),
				ViolationErr: verr,
			}, entryIDs, verr
		}
		_, disp, eErr := auth.evaluatePackContent(noFetchCtx, ent.ID)
		if eErr != nil {
			return ContentAssertionRecord{}, nil, eErr
		}
		if !disp.Admitted() {
			verr := &ServingFunctionFailedError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "content-verification",
				Role:       kindLabel,
				Subject:    identifier,
				ID:         ent.ID,
				Reason:     fmt.Sprintf("offered %s contains inadmissible object %s (%s)", kindLabel, ent.ID, disp),
			}
			return ContentAssertionRecord{
				Kind:         kindLabel,
				Identifier:   identifier,
				Checksum:     ingRes.PackChecksum,
				Asserted:     true,
				Verified:     false,
				ObjectCount:  len(ingRes.Entries),
				ViolationErr: verr,
			}, entryIDs, verr
		}
	}
	return ContentAssertionRecord{
		Kind:        kindLabel,
		Identifier:  identifier,
		Checksum:    ingRes.PackChecksum,
		Asserted:    true,
		Verified:    true,
		ObjectCount: len(ingRes.Entries),
	}, entryIDs, nil
}

// verifyOfferedBundleContent verifies an offered bundle's header, prerequisites
// (and their reachable history in objs), heads, and embedded pack entries
// without opening any URI.
func verifyOfferedBundleContent(
	noFetchCtx context.Context,
	format object.Format,
	bundle OfferedBundle,
	objs object.Reader,
	auth *uploadAuthorityEvaluator,
) (ContentAssertionRecord, error) {
	fail := func(id object.ID, reason string, cause error) (ContentAssertionRecord, error) {
		verr := &ServingFunctionFailedError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "bundle-verification",
			Role:       "OfferedBundle",
			Subject:    bundle.ID,
			ID:         id,
			Reason:     reason,
			Cause:      cause,
		}
		return ContentAssertionRecord{
			Kind:         "bundle",
			Identifier:   bundle.ID,
			Asserted:     bundle.Asserted,
			Verified:     false,
			ViolationErr: verr,
		}, verr
	}

	raw := bundle.Content
	nl := bytes.IndexByte(raw, '\n')
	if nl < 0 {
		return fail(object.ID{}, "malformed bundle header", nil)
	}
	sigLine := string(raw[:nl])
	pos := nl + 1
	var bundleVer int
	switch sigLine {
	case "# v2 git bundle":
		bundleVer = 2
		if format != object.SHA1 {
			return fail(object.ID{}, "v2 bundle requires sha1 format", nil)
		}
	case "# v3 git bundle":
		bundleVer = 3
	default:
		return fail(object.ID{}, fmt.Sprintf("unsupported bundle signature %q", sigLine), nil)
	}

	var prereqIDs []object.ID
	var headIDs []object.ID
	stage := 0 // 0=caps, 1=prereqs, 2=heads
	foundPackBoundary := false

	for pos < len(raw) {
		lineEnd := bytes.IndexByte(raw[pos:], '\n')
		if lineEnd < 0 {
			break
		}
		line := string(raw[pos : pos+lineEnd])
		pos += lineEnd + 1
		if line == "" {
			foundPackBoundary = true
			break
		}
		if strings.HasPrefix(line, "@") {
			if bundleVer != 3 || stage > 0 {
				return fail(object.ID{}, "unexpected bundle capability line", nil)
			}
			k, v, ok := strings.Cut(line[1:], "=")
			if ok && k == "object-format" {
				bf, fErr := ParseWireFormat(v, pktline.DirectionRead, ServiceUploadPack, ProtocolV2, true, "bundle-uri")
				if fErr != nil || bf != format {
					return fail(object.ID{}, "bundle object-format mismatch", fErr)
				}
			}
			continue
		}
		if strings.HasPrefix(line, "-") {
			if stage > 1 {
				return fail(object.ID{}, "bundle prerequisite after head record", nil)
			}
			stage = 1
			rest := line[1:]
			oidHex, _, _ := strings.Cut(rest, " ")
			pid, pErr := object.ParseID(format, oidHex)
			if pErr != nil || pid.IsNull() {
				return fail(object.ID{}, "invalid bundle prerequisite ID", pErr)
			}
			prereqIDs = append(prereqIDs, pid)
			continue
		}
		stage = 2
		oidHex, refRaw, hasSP := strings.Cut(line, " ")
		if !hasSP || refRaw == "" {
			return fail(object.ID{}, "malformed bundle head line", nil)
		}
		hid, hErr := object.ParseID(format, oidHex)
		if hErr != nil || hid.IsNull() {
			return fail(object.ID{}, "invalid bundle head ID", hErr)
		}
		headIDs = append(headIDs, hid)
	}
	if !foundPackBoundary || len(headIDs) == 0 {
		return fail(object.ID{}, "bundle missing head records or pack section", nil)
	}

	// Verify prerequisites and their reachable history are held by objs!
	var prereqCommits []object.Commit
	for _, pid := range prereqIDs {
		pobj, oErr := objs.Object(noFetchCtx, pid)
		if oErr != nil {
			return fail(pid, fmt.Sprintf("bundle prerequisite %s not held by repository", pid), oErr)
		}
		cm, cErr := peelObjectToCommit(noFetchCtx, pobj, objs)
		if cErr != nil {
			return fail(pid, fmt.Sprintf("bundle prerequisite %s is not a commit", pid), cErr)
		}
		prereqCommits = append(prereqCommits, cm)
	}
	prereqReachable := make(map[object.ID]bool)
	if len(prereqCommits) > 0 {
		def := revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{
				Starts:  prereqCommits,
				Options: revision.WalkOptions{Order: revision.OrderTopologyOnly},
			},
			Options: revision.ObjectWalkOptions{
				PathMode: revision.ObjectPathsNone,
			},
		}
		rep, wErr := revision.WalkObjects(noFetchCtx, objs, def, func(ent revision.ObjectWalkEntry) error {
			prereqReachable[ent.ID] = true
			return nil
		})
		if wErr != nil || len(rep.PromisedCuts) > 0 || len(rep.PromisedLeaves) > 0 {
			return fail(object.ID{}, "bundle prerequisite history is incomplete in repository", wErr)
		}
	}

	// Verify every bundle head is admitted by auth and collect derived reachable set from bundle heads minus prereqs.
	var headCommits []object.Commit
	var headRoots []revision.ExplicitRoot
	for _, hid := range headIDs {
		hobj, disp, eErr := auth.evaluateBundleContent(noFetchCtx, hid)
		if eErr != nil {
			return ContentAssertionRecord{}, eErr
		}
		if !disp.Admitted() {
			return fail(hid, fmt.Sprintf("bundle head %s is outside view (%s)", hid, disp), nil)
		}
		if hobj.Kind() == object.KindCommit {
			if cm, ok := hobj.(object.Commit); ok {
				headCommits = append(headCommits, cm)
				continue
			}
		}
		headRoots = append(headRoots, revision.ExplicitObjectRoot(hobj))
	}

	derivedFromHeads := make(map[object.ID]bool)
	headWalkDef := revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{
			Starts:   headCommits,
			Excludes: prereqCommits,
			Options:  revision.WalkOptions{Order: revision.OrderTopologyOnly},
		},
		Roots: headRoots,
		Options: revision.ObjectWalkOptions{
			Exclusion: revision.ExclusionPlain,
			PathMode:  revision.ObjectPathsNone,
		},
	}
	if _, wErr := revision.WalkObjects(noFetchCtx, objs, headWalkDef, func(ent revision.ObjectWalkEntry) error {
		derivedFromHeads[ent.ID] = true
		return nil
	}); wErr != nil {
		return fail(object.ID{}, "bundle head history walk failed", wErr)
	}

	packBytes := raw[pos:]
	ingRes, ingErr := pack.Ingest(noFetchCtx, format, bytes.NewReader(packBytes), pack.IngestOptions{
		BaseSource: objs,
		AllowThin:  true,
		ExternalBaseAdmission: pack.BaseAdmitterFunc(func(_ context.Context, baseID object.ID) (bool, error) {
			return prereqReachable[baseID], nil
		}),
	})
	if ingErr != nil {
		return fail(object.ID{}, fmt.Sprintf("bundle pack verification failed: %v", ingErr), ingErr)
	}

	for _, ent := range ingRes.Entries {
		if !derivedFromHeads[ent.ID] && !prereqReachable[ent.ID] {
			return fail(ent.ID, fmt.Sprintf("bundle pack contains object %s not derived from bundle heads", ent.ID), nil)
		}
		_, disp, eErr := auth.evaluateBundleContent(noFetchCtx, ent.ID)
		if eErr != nil {
			return ContentAssertionRecord{}, eErr
		}
		if !disp.Admitted() {
			return fail(ent.ID, fmt.Sprintf("bundle pack contains inadmissible object %s (%s)", ent.ID, disp), nil)
		}
	}

	return ContentAssertionRecord{
		Kind:        "bundle",
		Identifier:  bundle.ID,
		Checksum:    ingRes.PackChecksum,
		Asserted:    true,
		Verified:    true,
		ObjectCount: len(ingRes.Entries),
	}, nil
}

func serveUploadPackV2Command(
	noFetchCtx context.Context,
	pr *pktline.Reader,
	pw *pktline.Writer,
	ex ServerExchange,
	format object.Format,
	objs object.Reader,
	repoShallow []object.ID,
	v2Caps CapabilityList,
	opts UploadPackOptions,
	rec *UploadPackRecord,
) (UploadPackRecord, error) {
	rec.Phase = "command"
	cmdReq, err := ReadV2CommandRequest(noFetchCtx, pr, v2Caps, format, opts.Features.PromisorRemotes, opts.Events, opts.Limits.Wire)
	if err != nil {
		if errors.Is(err, object.ErrFormatMismatch) {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: unsupported object format")
		}
		return *rec, err
	}
	if cmdReq.EOF {
		rec.Phase = "eof"
		return *rec, nil
	}

	rec.Command = cmdReq.Command
	rec.Phase = cmdReq.Command

	// Enforce MaxArgumentCount and MaxArgumentBytes BEFORE command dispatch.
	if len(cmdReq.Args) > opts.Limits.MaxArgumentCount {
		writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: too many command arguments")
		return *rec, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      cmdReq.Command,
			Direction:  pktline.DirectionRead,
			Field:      "args",
			Limit:      LimitArgumentRecords,
			Bound:      int64(opts.Limits.MaxArgumentCount),
			Observed:   int64(len(cmdReq.Args)),
			Reason:     "v2 command argument count exceeds MaxArgumentCount",
		}
	}
	var argBytes int64
	for _, a := range cmdReq.Args {
		argBytes += int64(len(a))
		if argBytes > opts.Limits.MaxArgumentBytes {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: command arguments too large")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      cmdReq.Command,
				Direction:  pktline.DirectionRead,
				Field:      "args",
				Limit:      LimitArgumentBytes,
				Bound:      opts.Limits.MaxArgumentBytes,
				Observed:   argBytes,
				Reason:     "v2 command argument bytes exceed MaxArgumentBytes",
			}
		}
	}

	switch cmdReq.Command {
	case "ls-refs":
		lsArgs, dErr := DecodeV2LsRefsArgs(cmdReq.Args, v2Caps)
		if dErr != nil {
			writeClientSafeUploadError(noFetchCtx, pw, "invalid ls-refs arguments")
			return *rec, dErr
		}
		if err := checkUploadApproval(noFetchCtx, pw, false, opts.Approver, UploadApprovalRequest{
			Version:               ProtocolV2,
			Kind:                  ex.Kind,
			Command:               "ls-refs",
			Format:                format,
			AuthenticatedUser:     ex.AuthenticatedUser,
			PeerAddress:           ex.PeerAddress,
			RepositoryPath:        ex.RepositoryPath,
			LsRefs:                lsArgs,
			Capabilities:          cmdReq.Capabilities,
			ServerOptions:         slices.Clone(cmdReq.ServerOptions),
			AcceptedPromisorNames: slices.Clone(cmdReq.AcceptedPromisorNames),
		}, rec); err != nil {
			return *rec, err
		}

		view, _, vErr := resolveUploadViews(noFetchCtx, format, objs, lsArgs.Peel, false, opts)
		if vErr != nil {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
			return *rec, vErr
		}

		matchesPrefix := func(name string) bool {
			if len(lsArgs.RefPrefixes) == 0 {
				return true
			}
			for _, pfx := range lsArgs.RefPrefixes {
				if strings.HasPrefix(name, pfx) {
					return true
				}
			}
			return false
		}

		var outRecords []V2LsRefRecord
		var listed []ServedRef
		// Emit HEAD first when matched, then ascending unsigned-byte order of remaining refs!
		ordered := make([]ServedRef, 0, len(view.entries))
		if headEnt, ok := view.Entry(mustRefName("HEAD")); ok {
			ordered = append(ordered, headEnt)
		}
		for _, ent := range view.entries {
			if ent.Name.String() != "HEAD" {
				ordered = append(ordered, ent)
			}
		}
		for _, ent := range ordered {
			if !matchesPrefix(ent.Name.String()) {
				continue
			}
			if ent.Unborn && !lsArgs.Unborn {
				continue
			}
			listed = append(listed, ent)
			outRec := V2LsRefRecord{
				Name:   ent.Name,
				ID:     ent.ID,
				Unborn: ent.Unborn,
			}
			if lsArgs.Symrefs && ent.HasSymref {
				outRec.SymrefTarget = ent.SymrefTarget
				outRec.HasSymref = true
			}
			if lsArgs.Peel && !ent.Unborn && ent.HasPeeled {
				outRec.PeeledID = ent.PeeledID
				outRec.HasPeeled = true
			}
			outRecords = append(outRecords, outRec)
		}
		rec.ListedRefs = listed
		if err := WriteV2LsRefsReply(noFetchCtx, pw, format, opts.Features.LsRefsUnborn, outRecords, opts.Limits.Wire); err != nil {
			return *rec, err
		}
		return *rec, nil

	case "object-info":
		oiArgs, dErr := DecodeV2ObjectInfoArgs(cmdReq.Args, format, v2Caps)
		if dErr != nil {
			writeClientSafeUploadError(noFetchCtx, pw, "invalid object-info arguments")
			return *rec, dErr
		}
		if len(oiArgs.IDs) > opts.Limits.MaxWantRecords {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: too many object-info oids")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      "object-info",
				Direction:  pktline.DirectionRead,
				Field:      "oid",
				Limit:      LimitWantRecords,
				Bound:      int64(opts.Limits.MaxWantRecords),
				Observed:   int64(len(oiArgs.IDs)),
				Reason:     "object-info oid count exceeds MaxWantRecords",
			}
		}
		if err := checkUploadApproval(noFetchCtx, pw, false, opts.Approver, UploadApprovalRequest{
			Version:               ProtocolV2,
			Kind:                  ex.Kind,
			Command:               "object-info",
			Format:                format,
			AuthenticatedUser:     ex.AuthenticatedUser,
			PeerAddress:           ex.PeerAddress,
			RepositoryPath:        ex.RepositoryPath,
			Wants:                 slices.Clone(oiArgs.IDs),
			ObjectInfo:            oiArgs,
			Capabilities:          cmdReq.Capabilities,
			ServerOptions:         slices.Clone(cmdReq.ServerOptions),
			AcceptedPromisorNames: slices.Clone(cmdReq.AcceptedPromisorNames),
		}, rec); err != nil {
			return *rec, err
		}

		view, allView, vErr := resolveUploadViews(noFetchCtx, format, objs, false, true, opts)
		if vErr != nil {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
			return *rec, vErr
		}
		auth := newUploadAuthorityEvaluator(ProtocolV2, ex.Kind, objs, view, allView, opts)

		entries := make([]ObjectInfoEntry, len(oiArgs.IDs))
		for i, id := range oiArgs.IDs {
			obj, disp, eErr := auth.evaluate(noFetchCtx, "object-info", id)
			if eErr != nil {
				auth.syncRecord(rec)
				writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
				return *rec, eErr
			}
			if !disp.Admitted() {
				entries[i] = ObjectInfoEntry{ID: id, Available: false}
				continue
			}
			var sz uint64
			if oiArgs.WantSize {
				sVal, sErr := obj.Size(noFetchCtx)
				if sErr != nil {
					auth.syncRecord(rec)
					writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
					return *rec, sErr
				}
				sz = uint64(sVal)
			}
			entries[i] = ObjectInfoEntry{
				ID:        id,
				Available: true,
				Kind:      obj.Kind(),
				Size:      sz,
			}
		}
		auth.syncRecord(rec)
		if err := WriteV2ObjectInfoReply(noFetchCtx, pw, format, oiArgs, entries, opts.Limits.Wire); err != nil {
			return *rec, err
		}
		return *rec, nil

	case "bundle-uri":
		if dErr := DecodeV2BundleURIArgs(cmdReq.Args, v2Caps); dErr != nil {
			writeClientSafeUploadError(noFetchCtx, pw, "invalid bundle-uri arguments")
			return *rec, dErr
		}
		if err := checkUploadApproval(noFetchCtx, pw, false, opts.Approver, UploadApprovalRequest{
			Version:               ProtocolV2,
			Kind:                  ex.Kind,
			Command:               "bundle-uri",
			Format:                format,
			AuthenticatedUser:     ex.AuthenticatedUser,
			PeerAddress:           ex.PeerAddress,
			RepositoryPath:        ex.RepositoryPath,
			Capabilities:          cmdReq.Capabilities,
			ServerOptions:         slices.Clone(cmdReq.ServerOptions),
			AcceptedPromisorNames: slices.Clone(cmdReq.AcceptedPromisorNames),
		}, rec); err != nil {
			return *rec, err
		}

		var auth *uploadAuthorityEvaluator
		if opts.VerifyOfferedContent {
			view, allView, vErr := resolveUploadViews(noFetchCtx, format, objs, false, true, opts)
			if vErr != nil {
				writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
				return *rec, vErr
			}
			auth = newUploadAuthorityEvaluator(ProtocolV2, ex.Kind, objs, view, allView, opts)
		}

		pairs := []KeyValue{
			{Key: "bundle.version", Value: "1"},
			{Key: "bundle.mode", Value: string(cmp.Or(opts.Features.BundleMode, BundleModeAll))},
		}
		if opts.Features.BundleHeuristic != "" {
			pairs = append(pairs, KeyValue{Key: "bundle.heuristic", Value: opts.Features.BundleHeuristic})
		}

		for _, b := range opts.OfferedBundles {
			if opts.VerifyOfferedContent {
				cRec, vErr := verifyOfferedBundleContent(noFetchCtx, format, b, objs, auth)
				if cRec.Kind != "" {
					rec.ContentAssertions = append(rec.ContentAssertions, cRec)
				}
				if vErr != nil {
					auth.syncRecord(rec)
					writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
					return *rec, vErr
				}
			} else {
				rec.ContentAssertions = append(rec.ContentAssertions, ContentAssertionRecord{
					Kind:       "bundle",
					Identifier: b.ID,
					Asserted:   b.Asserted,
				})
			}
			pairs = append(pairs, KeyValue{Key: "bundle." + b.ID + ".uri", Value: b.URI})
			if tok, ok := b.CreationToken.Get(); ok {
				pairs = append(pairs, KeyValue{
					Key:   "bundle." + b.ID + ".creationToken",
					Value: strconv.FormatUint(tok, 10),
				})
			}
		}
		if auth != nil {
			auth.syncRecord(rec)
		}
		if err := WriteV2BundleURIReply(noFetchCtx, pw, pairs, opts.Limits.Wire); err != nil {
			return *rec, err
		}
		return *rec, nil

	case "fetch":
		fetchArgs, dErr := DecodeV2FetchArgs(noFetchCtx, cmdReq.Args, format, v2Caps, pw)
		if dErr != nil {
			return *rec, dErr
		}
		sbAll := fetchArgs.SidebandAll
		rec.RequestedWants = slices.Clone(fetchArgs.Wants)
		rec.RequestedWantRefs = slices.Clone(fetchArgs.WantRefs)

		// Enforce fetch record limits BEFORE approval/work.
		totalWantRecs := len(fetchArgs.Wants) + len(fetchArgs.WantRefs)
		if totalWantRecs > opts.Limits.MaxWantRecords {
			writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: too many want records")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      "fetch",
				Direction:  pktline.DirectionRead,
				Field:      "want",
				Limit:      LimitWantRecords,
				Bound:      int64(opts.Limits.MaxWantRecords),
				Observed:   int64(totalWantRecs),
				Reason:     "want record count exceeds MaxWantRecords",
			}
		}
		if len(fetchArgs.Haves) > opts.Limits.MaxHaveRecords {
			writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: too many have records")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      "fetch",
				Direction:  pktline.DirectionRead,
				Field:      "have",
				Limit:      LimitHaveRecords,
				Bound:      int64(opts.Limits.MaxHaveRecords),
				Observed:   int64(len(fetchArgs.Haves)),
				Reason:     "have record count exceeds MaxHaveRecords",
			}
		}
		if len(fetchArgs.Shallow) > opts.Limits.MaxShallowIDs {
			writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: too many shallow records")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      "fetch",
				Direction:  pktline.DirectionRead,
				Field:      "shallow",
				Limit:      LimitShallowRecords,
				Bound:      int64(opts.Limits.MaxShallowIDs),
				Observed:   int64(len(fetchArgs.Shallow)),
				Reason:     "shallow record count exceeds MaxShallowIDs",
			}
		}
		rec.NegotiationRounds = 1
		rec.TotalNegotiationRounds = opts.Limits.PriorRounds + 1
		if rec.TotalNegotiationRounds > opts.Limits.Wire.MaxNegotiationRounds {
			writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: negotiation round limit exceeded")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ProtocolV2,
				HasVersion: true,
				Phase:      "fetch",
				Direction:  pktline.DirectionRead,
				Field:      "negotiation-rounds",
				Limit:      LimitNegotiationRounds,
				Bound:      int64(opts.Limits.Wire.MaxNegotiationRounds),
				Observed:   int64(rec.TotalNegotiationRounds),
				Reason:     "negotiation round limit exceeded",
			}
		}
		if fErr := checkFilterAllowedByFeatures(fetchArgs.FilterSpec, opts.Features, ProtocolV2, "fetch"); fErr != nil {
			writeUploadError(noFetchCtx, pw, sbAll, fErr.Error())
			return *rec, fErr
		}

		if err := checkUploadApproval(noFetchCtx, pw, sbAll, opts.Approver, UploadApprovalRequest{
			Version:               ProtocolV2,
			Kind:                  ex.Kind,
			Command:               "fetch",
			Format:                format,
			AuthenticatedUser:     ex.AuthenticatedUser,
			PeerAddress:           ex.PeerAddress,
			RepositoryPath:        ex.RepositoryPath,
			Wants:                 slices.Clone(fetchArgs.Wants),
			WantRefs:              slices.Clone(fetchArgs.WantRefs),
			Haves:                 slices.Clone(fetchArgs.Haves),
			Done:                  fetchArgs.Done,
			WaitForDone:           fetchArgs.WaitForDone,
			Shallow:               slices.Clone(fetchArgs.Shallow),
			Depth:                 fetchArgs.Depth,
			FilterSpec:            fetchArgs.FilterSpec,
			Capabilities:          cmdReq.Capabilities,
			ServerOptions:         slices.Clone(cmdReq.ServerOptions),
			AcceptedPromisorNames: slices.Clone(cmdReq.AcceptedPromisorNames),
		}, rec); err != nil {
			return *rec, err
		}

		view, allView, vErr := resolveUploadViews(noFetchCtx, format, objs, fetchArgs.IncludeTag, true, opts)
		if vErr != nil {
			writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
			return *rec, vErr
		}
		auth := newUploadAuthorityEvaluator(ProtocolV2, ex.Kind, objs, view, allView, opts)

		// 1. Resolve want-refs strictly in served view.
		var wantObjects []object.Object
		var wantedRefs []WantedRef
		seenWantID := make(map[object.ID]bool)
		var resolvedWants []object.ID

		for _, wr := range fetchArgs.WantRefs {
			sr, ok := view.Entry(wr)
			if !ok || sr.Unborn {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, fmt.Sprintf("unknown ref %s", wr))
				return *rec, &OutsideViewError{
					Service:    ServiceUploadPack,
					Version:    ProtocolV2,
					HasVersion: true,
					Phase:      "fetch",
					Ref:        wr,
					Policy:     opts.IDPolicy.String(),
					Reason:     fmt.Sprintf("want-ref %q is absent or outside served view", wr),
				}
			}
			wObj, oErr := objs.Object(noFetchCtx, sr.ID)
			if oErr != nil {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
				return *rec, oErr
			}
			wantedRefs = append(wantedRefs, WantedRef{Name: wr, ID: sr.ID})
			if !seenWantID[sr.ID] {
				seenWantID[sr.ID] = true
				resolvedWants = append(resolvedWants, sr.ID)
				wantObjects = append(wantObjects, wObj)
			}
		}

		// 2. Evaluate explicit wants against authority.
		for _, wid := range fetchArgs.Wants {
			wObj, disp, eErr := auth.evaluate(noFetchCtx, "want", wid)
			if eErr != nil {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
				return *rec, eErr
			}
			if !disp.Admitted() {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, fmt.Sprintf("upload-pack: not our ref %s", wid))
				return *rec, auth.requiredDispositionError("fetch", wid, disp)
			}
			if !seenWantID[wid] {
				seenWantID[wid] = true
				resolvedWants = append(resolvedWants, wid)
				wantObjects = append(wantObjects, wObj)
			}
		}
		rec.ResolvedWants = resolvedWants

		// 3. Evaluate client shallow declarations, depth, and sparse filter!
		admittedClientShallow, sErr := evaluateClientShallowDeclarations(noFetchCtx, fetchArgs.Shallow, auth, pw, sbAll, ProtocolV2)
		if sErr != nil {
			auth.syncRecord(rec)
			return *rec, sErr
		}
		shUpdate, effBoundary, unshallowParents, emitShallowInfo, dErr := computeUploadShallow(
			noFetchCtx, objs, repoShallow, wantObjects, admittedClientShallow, fetchArgs.Depth, view, auth, pw, sbAll, ProtocolV2,
		)
		if dErr != nil {
			auth.syncRecord(rec)
			return *rec, dErr
		}
		rec.ShallowUpdate = shUpdate

		// Wrap request-local walk/negotiation reader with effBoundary without mutating repo shallow store!
		walkObjs := objs
		if len(effBoundary) > 0 {
			walkObjs = shallow.WithBoundaries(objs, effBoundary)
		}

		parsedFilter, fErr := resolveSparseFilterInView(noFetchCtx, format, fetchArgs.FilterSpec, view, walkObjs, opts.BlobResolver, auth, pw, sbAll, ProtocolV2)
		if fErr != nil {
			auth.syncRecord(rec)
			return *rec, fErr
		}

		// 4. Negotiate haves & readiness.
		negTargets := slices.Concat(wantObjects, unshallowParents)
		neg, nErr := newUploadNegotiationState(noFetchCtx, walkObjs, negTargets)
		if nErr != nil {
			auth.syncRecord(rec)
			writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
			return *rec, nErr
		}
		var ackIDs []object.ID
		for _, hid := range fetchArgs.Haves {
			_, disp, hErr := auth.evaluate(noFetchCtx, "have", hid)
			if hErr != nil {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
				return *rec, hErr
			}
			if !disp.Admitted() {
				continue
			}
			added, addErr := neg.addAdmittedHave(noFetchCtx, hid)
			if addErr != nil {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
				return *rec, addErr
			}
			if added {
				ackIDs = append(ackIDs, hid)
			}
		}
		rec.CommonIDs = slices.Clone(neg.commonOrder)

		ready := false
		if !fetchArgs.Done && !(fetchArgs.WaitForDone && !fetchArgs.Done) && len(neg.commonOrder) > 0 && len(negTargets) > 0 {
			var rdyErr error
			ready, rdyErr = neg.canStopNegotiating(noFetchCtx)
			if rdyErr != nil {
				auth.syncRecord(rec)
				writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
				return *rec, rdyErr
			}
		}

		effectiveDone := fetchArgs.Done || (hasAnyV2Want(fetchArgs) && len(fetchArgs.Haves) == 0 && !(fetchArgs.WaitForDone && !fetchArgs.Done))
		sendPack := false
		var resp V2FetchResponse

		if fetchArgs.WaitForDone && !fetchArgs.Done {
			resp.HasAcknowledgments = true
			if len(ackIDs) == 0 {
				resp.Acknowledgments.NAK = true
			} else {
				resp.Acknowledgments.ACKs = ackIDs
			}
		} else if effectiveDone {
			sendPack = true
			// omit acknowledgments on done or wants-with-no-haves!
		} else if ready {
			sendPack = true
			resp.HasAcknowledgments = true
			resp.Acknowledgments.ACKs = ackIDs
			resp.Acknowledgments.Ready = true
		} else {
			resp.HasAcknowledgments = true
			if len(ackIDs) == 0 {
				resp.Acknowledgments.NAK = true
			} else {
				resp.Acknowledgments.ACKs = ackIDs
			}
		}

		if !sendPack {
			auth.syncRecord(rec)
			if err := WriteV2FetchResponse(noFetchCtx, pw, format, fetchArgs, resp, nil, opts.Limits.Wire); err != nil {
				return *rec, err
			}
			return *rec, nil
		}

		if emitShallowInfo && (len(shUpdate.Shallow) > 0 || len(shUpdate.Unshallow) > 0) {
			resp.HasShallowInfo = true
			resp.ShallowInfo = shUpdate
		}
		if len(wantedRefs) > 0 {
			resp.HasWantedRefs = true
			resp.WantedRefs = wantedRefs
		}

		return emitSelectedV2Pack(
			noFetchCtx, pw, format, walkObjs, wantObjects, unshallowParents, neg.commonObjs,
			parsedFilter, fetchArgs, len(cmdReq.AcceptedPromisorNames) > 0,
			view, allView, auth, resp, opts, rec,
		)

	default:
		writeClientSafeUploadError(noFetchCtx, pw, fmt.Sprintf("unknown command '%s'", cmdReq.Command))
		return *rec, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ProtocolV2,
			HasVersion: true,
			Phase:      "command",
			Direction:  pktline.DirectionRead,
			Field:      "command",
			Reason:     fmt.Sprintf("unsupported v2 command %q", cmdReq.Command),
		}
	}
}

func buildIslandRefMapForUpload(opts UploadPackOptions, view, allView *ServedView) map[string]object.ID {
	if opts.WriteOptions.IslandClassifier == nil || len(opts.WriteOptions.IslandRefs) > 0 {
		return nil
	}
	if fn, ok := opts.WriteOptions.IslandClassifier.(pack.IslandClassifierFunc); ok && fn == nil {
		return nil
	}
	srcView := cmp.Or(allView, view)
	if srcView == nil || len(srcView.entries) == 0 {
		return nil
	}
	m := make(map[string]object.ID, len(srcView.entries))
	for _, sr := range srcView.entries {
		if sr.Unborn || !sr.ID.IsSet() || sr.ID.IsNull() {
			continue
		}
		m[sr.Name.String()] = sr.ID
	}
	return m
}

func selectAndProduceFetchPack(
	noFetchCtx context.Context,
	format object.Format,
	walkObjs object.Reader,
	wantObjects []object.Object,
	extraStartObjects []object.Object,
	commonObjs []object.Object,
	filter revision.ObjectFilter,
	includeTag bool,
	promisorAccepted bool,
	view *ServedView,
	allView *ServedView,
	thinPack bool,
	ofsDelta bool,
	packfileURIProtocols []string,
	auth *uploadAuthorityEvaluator,
	ver ProtocolVersion,
	opts UploadPackOptions,
	rec *UploadPackRecord,
) (io.ReadCloser, []OfferedPackfileURI, []object.ID, int, error) {
	islandRefs := buildIslandRefMapForUpload(opts, view, allView)
	if !opts.VerifyOfferedContent && opts.PackProvider != nil {
		if planProv, ok := opts.PackProvider.(PackPlanProvider); ok {
			provRes, handled, err := planProv.ProvidePlannedPack(noFetchCtx, PackPlanRequest{
				Format:               format,
				Objects:              walkObjs,
				AuthenticatedUser:    rec.AuthenticatedUser,
				PeerAddress:          rec.PeerAddress,
				RepositoryPath:       rec.RepositoryPath,
				Wants:                slices.Clone(wantObjects),
				ExtraStartObjects:    slices.Clone(extraStartObjects),
				CommonObjects:        slices.Clone(commonObjs),
				Filter:               filter,
				IncludeTag:           includeTag,
				PromisorAccepted:     promisorAccepted,
				IslandRefs:           islandRefs,
				ServedView:           view,
				Accelerator:          opts.ReachabilityAccelerator,
				SparsePatternParser:  opts.SparsePatternParser,
				ThinPack:             thinPack,
				OFSDelta:             ofsDelta,
				PackfileURIProtocols: slices.Clone(packfileURIProtocols),
				OfferedPackfileURIs:  slices.Clone(opts.OfferedPackfileURIs),
				WriteOptions:         opts.WriteOptions,
				Events:               opts.Events,
			})
			if err != nil {
				if noFetchCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
					return nil, nil, nil, 0, noFetchCtx.Err()
				}
				if errors.Is(err, ErrProgramRefused) || errors.Is(err, ErrServingFunctionFailed) {
					return nil, nil, nil, 0, err
				}
				return nil, nil, nil, 0, &ServingFunctionFailedError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "pack-provider",
					Role:       "PackPlanProvider",
					Reason:     err.Error(),
					Cause:      err,
				}
			}
			if handled {
				var selectedIDs []object.ID
				if len(provRes.PackfileURIs) > 0 {
					var selErr error
					selectedIDs, _, selErr = selectFetchObjects(
						noFetchCtx, walkObjs, wantObjects, extraStartObjects, commonObjs, filter, includeTag, promisorAccepted, view, opts.ReachabilityAccelerator, opts.SparsePatternParser,
					)
					if selErr != nil {
						if provRes.Pack != nil {
							_ = provRes.Pack.Close()
						}
						return nil, nil, nil, 0, selErr
					}
					rec.SelectedIDs = slices.Clone(selectedIDs)
				}
				packRC, chosenURIs, vErr := finalizeFetchPackResult(
					noFetchCtx, format, walkObjs, provRes, true, selectedIDs, nil, thinPack, packfileURIProtocols, auth, ver, opts, rec,
				)
				if vErr != nil {
					return nil, nil, nil, 0, vErr
				}
				return packRC, chosenURIs, selectedIDs, max(provRes.ObjectCount, len(selectedIDs)), nil
			}
		}
	}

	selectedIDs, pathHints, selErr := selectFetchObjects(
		noFetchCtx, walkObjs, wantObjects, extraStartObjects, commonObjs, filter, includeTag, promisorAccepted, view, opts.ReachabilityAccelerator, opts.SparsePatternParser,
	)
	if selErr != nil {
		return nil, nil, nil, 0, selErr
	}
	rec.SelectedIDs = slices.Clone(selectedIDs)

	var receiverHas []object.ID
	if thinPack && len(commonObjs) > 0 && len(selectedIDs) > 0 {
		var rErr error
		receiverHas, rErr = collectReceiverHasClosure(noFetchCtx, walkObjs, commonObjs, opts.ReachabilityAccelerator)
		if rErr != nil {
			return nil, nil, nil, 0, rErr
		}
	}

	packRC, chosenURIs, pErr := produceAndVerifyFetchPack(
		noFetchCtx, format, walkObjs, selectedIDs, receiverHas, pathHints,
		filter, islandRefs, view,
		thinPack, ofsDelta, packfileURIProtocols,
		auth, ver, opts, rec,
	)
	if pErr != nil {
		return nil, nil, nil, 0, pErr
	}
	return packRC, chosenURIs, selectedIDs, len(selectedIDs), nil
}

func emitSelectedV2Pack(
	noFetchCtx context.Context,
	pw *pktline.Writer,
	format object.Format,
	walkObjs object.Reader,
	wantObjects []object.Object,
	extraStartObjects []object.Object,
	commonObjs []object.Object,
	filter revision.ObjectFilter,
	fetchArgs V2FetchArgs,
	promisorAccepted bool,
	view *ServedView,
	allView *ServedView,
	auth *uploadAuthorityEvaluator,
	resp V2FetchResponse,
	opts UploadPackOptions,
	rec *UploadPackRecord,
) (UploadPackRecord, error) {
	sbAll := fetchArgs.SidebandAll
	rec.Phase = "selection"
	packRC, chosenURIs, selectedIDs, objCount, pErr := selectAndProduceFetchPack(
		noFetchCtx, format, walkObjs, wantObjects, extraStartObjects, commonObjs,
		filter, fetchArgs.IncludeTag, promisorAccepted, view, allView,
		fetchArgs.ThinPack, fetchArgs.OFSDelta, fetchArgs.PackfileURIProtocols,
		auth, ProtocolV2, opts, rec,
	)
	auth.syncRecord(rec)
	if pErr != nil {
		writeUploadError(noFetchCtx, pw, sbAll, "upload-pack: internal server error")
		return *rec, pErr
	}
	defer func() { _ = packRC.Close() }()

	if len(chosenURIs) > 0 {
		resp.HasPackfileURIs = true
		resp.PackfileURIs = make([]PackfileURI, len(chosenURIs))
		for i, u := range chosenURIs {
			resp.PackfileURIs[i] = PackfileURI{Checksum: u.Checksum, URI: u.URI}
		}
	}

	rec.Phase = "pack"
	var progressMsg []byte
	if opts.ForwardProgressBand2 && !fetchArgs.NoProgress {
		progressMsg = fmt.Appendf(nil, "Counting objects: %d, done.\n", objCount)
		emitEvent(opts.Events, Event{
			Kind:    EventProgress,
			Service: ServiceUploadPack,
			Phase:   "pack",
			Message: progressMsg,
		})
	}

	err := writeV2FetchResponseWithProgress(noFetchCtx, pw, format, fetchArgs, resp, packRC, progressMsg, opts.Limits.Wire, &rec.PackBytesSent)
	if err != nil {
		return *rec, err
	}
	rec.EmittedIDs = slices.Clone(selectedIDs)
	rec.TransferCompleted = true
	return *rec, nil
}

func writeV2FetchResponseWithProgress(
	ctx context.Context,
	w *pktline.Writer,
	format object.Format,
	reqArgs V2FetchArgs,
	resp V2FetchResponse,
	packReader io.Reader,
	progressMsg []byte,
	limits WireLimits,
	sentOut *int64,
) error {
	if len(progressMsg) == 0 {
		pr := &countingReader{r: packReader, count: sentOut}
		return WriteV2FetchResponse(ctx, w, format, reqArgs, resp, pr, limits)
	}
	if err := validateV2FetchResponseSections(format, reqArgs, resp, true, pktline.DirectionWrite, "fetch-response"); err != nil {
		return err
	}
	w.ResetPhase("fetch-response")
	w.SetMetadata(string(ServiceUploadPack), opt.Of(int(ProtocolV2)), "fetch-response")
	var allMux *pktline.SidebandMux
	if reqArgs.SidebandAll {
		var mErr error
		allMux, mErr = pktline.NewSidebandMux(w, pktline.Sideband64k)
		if mErr != nil {
			return wrapProtocolError(ctx, mErr, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
		}
	}
	writeLine := func(line string) error {
		if allMux != nil {
			_, err := allMux.WriteText(ctx, pktline.BandData, line)
			return err
		}
		_, err := w.WriteText(ctx, line)
		return err
	}
	wroteSection := false
	nextSec := func(name string) error {
		if wroteSection {
			if allMux != nil {
				if err := allMux.Delim(ctx); err != nil {
					return err
				}
			} else if err := w.WriteDelim(ctx); err != nil {
				return err
			}
		}
		wroteSection = true
		return writeLine(name)
	}
	if resp.HasAcknowledgments {
		if err := nextSec("acknowledgments"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
		}
		if resp.Acknowledgments.NAK {
			if err := writeLine("NAK"); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
		for _, id := range resp.Acknowledgments.ACKs {
			if err := writeLine("ACK " + id.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
		if resp.Acknowledgments.Ready {
			if err := writeLine("ready"); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
	}
	if resp.HasShallowInfo {
		if err := nextSec("shallow-info"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
		}
		for _, id := range resp.ShallowInfo.Shallow {
			if err := writeLine("shallow " + id.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
		for _, id := range resp.ShallowInfo.Unshallow {
			if err := writeLine("unshallow " + id.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
	}
	if resp.HasWantedRefs {
		if err := nextSec("wanted-refs"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
		}
		for _, wr := range resp.WantedRefs {
			if err := writeLine(wr.ID.String() + " " + wr.Name.String()); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
	}
	if resp.HasPackfileURIs {
		if err := nextSec("packfile-uris"); err != nil {
			return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
		}
		for _, u := range resp.PackfileURIs {
			if err := writeLine(u.Checksum.String() + " " + u.URI); err != nil {
				return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
			}
		}
	}
	if err := nextSec("packfile"); err != nil {
		return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
	}
	mux := allMux
	if mux == nil {
		var mErr error
		mux, mErr = pktline.NewSidebandMux(w, pktline.Sideband64k)
		if mErr != nil {
			return wrapProtocolError(ctx, mErr, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
		}
	}
	if _, err := mux.WriteBand(ctx, pktline.BandProgress, progressMsg); err != nil {
		return wrapProtocolError(ctx, err, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
	}
	n, cErr := io.Copy(mux.DataWriter(ctx), packReader)
	*sentOut = n
	if cErr != nil {
		if errors.Is(cErr, ErrServingFunctionFailed) || errors.Is(cErr, ErrProgramRefused) {
			return cErr
		}
		return wrapProtocolError(ctx, cErr, ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
	}
	return wrapProtocolError(ctx, mux.Flush(ctx), ServiceUploadPack, ProtocolV2, true, "fetch-response", limits)
}

type countingReader struct {
	r     io.Reader
	count *int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.count != nil {
		*c.count += int64(n)
	}
	return n, err
}

func (c *countingReader) SetReadDeadline(t time.Time) error {
	if rds, ok := c.r.(pktline.ReadDeadlineSetter); ok {
		return rds.SetReadDeadline(t)
	}
	return nil
}

type providerPackReadCloser struct {
	rc        io.ReadCloser
	ver       ProtocolVersion
	custom    bool
	assertIdx int
	rec       *UploadPackRecord
}

func (p *providerPackReadCloser) Read(b []byte) (int, error) {
	n, err := p.rc.Read(b)
	if err != nil {
		if errors.Is(err, io.EOF) {
			if p.assertIdx >= 0 && p.rec != nil && p.assertIdx < len(p.rec.ContentAssertions) {
				if ws, ok := p.rc.(pack.WrittenPackStream); ok && ws.PackChecksum().IsSet() {
					p.rec.ContentAssertions[p.assertIdx].Checksum = ws.PackChecksum()
				}
			}
			return n, io.EOF
		}
		if p.custom && !errors.Is(err, ErrServingFunctionFailed) && !errors.Is(err, ErrProgramRefused) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return n, &ServingFunctionFailedError{
				Service:    ServiceUploadPack,
				Version:    p.ver,
				HasVersion: true,
				Phase:      "pack-provider",
				Role:       "PackProvider",
				Reason:     err.Error(),
				Cause:      err,
			}
		}
	}
	return n, err
}

func (p *providerPackReadCloser) Close() error {
	return p.rc.Close()
}

func produceAndVerifyFetchPack(
	noFetchCtx context.Context,
	format object.Format,
	walkObjs object.Reader,
	selectedIDs []object.ID,
	receiverHasIDs []object.ID,
	pathHints map[object.ID]string,
	filter revision.ObjectFilter,
	islandRefs map[string]object.ID,
	servedView *ServedView,
	thinPack bool,
	ofsDelta bool,
	packfileURIProtocols []string,
	auth *uploadAuthorityEvaluator,
	ver ProtocolVersion,
	opts UploadPackOptions,
	rec *UploadPackRecord,
) (io.ReadCloser, []OfferedPackfileURI, error) {
	provider := opts.PackProvider
	isCustomProvider := provider != nil
	if provider == nil {
		provider = DefaultPackProvider()
	}

	provRes, err := provider.ProvidePack(noFetchCtx, PackProviderRequest{
		Format:               format,
		Objects:              walkObjs,
		AuthenticatedUser:    rec.AuthenticatedUser,
		PeerAddress:          rec.PeerAddress,
		RepositoryPath:       rec.RepositoryPath,
		Wants:                slices.Clone(rec.ResolvedWants),
		CommonIDs:            slices.Clone(rec.CommonIDs),
		Filter:               filter,
		IslandRefs:           islandRefs,
		ServedView:           servedView,
		Accelerator:          opts.ReachabilityAccelerator,
		SelectedIDs:          slices.Clone(selectedIDs),
		ReceiverHasIDs:       slices.Clone(receiverHasIDs),
		PathHints:            pathHints,
		ThinPack:             thinPack,
		OFSDelta:             ofsDelta,
		PackfileURIProtocols: slices.Clone(packfileURIProtocols),
		OfferedPackfileURIs:  slices.Clone(opts.OfferedPackfileURIs),
		WriteOptions:         opts.WriteOptions,
		Events:               opts.Events,
	})
	if err != nil {
		if noFetchCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, nil, noFetchCtx.Err()
		}
		if errors.Is(err, ErrProgramRefused) || errors.Is(err, ErrServingFunctionFailed) {
			return nil, nil, err
		}
		if isCustomProvider {
			return nil, nil, &ServingFunctionFailedError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "pack-provider",
				Role:       "PackProvider",
				Reason:     err.Error(),
				Cause:      err,
			}
		}
		return nil, nil, err
	}
	return finalizeFetchPackResult(
		noFetchCtx, format, walkObjs, provRes, isCustomProvider, selectedIDs, receiverHasIDs, thinPack, packfileURIProtocols, auth, ver, opts, rec,
	)
}

func finalizeFetchPackResult(
	noFetchCtx context.Context,
	format object.Format,
	walkObjs object.Reader,
	provRes PackProviderResult,
	isCustomProvider bool,
	selectedIDs []object.ID,
	receiverHasIDs []object.ID,
	thinPack bool,
	packfileURIProtocols []string,
	auth *uploadAuthorityEvaluator,
	ver ProtocolVersion,
	opts UploadPackOptions,
	rec *UploadPackRecord,
) (io.ReadCloser, []OfferedPackfileURI, error) {
	if provRes.Pack == nil {
		return nil, nil, &ServingFunctionFailedError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "pack-provider",
			Role:       "PackProvider",
			Reason:     "PackProvider returned nil Pack reader",
		}
	}

	if isCustomProvider && !provRes.Asserted {
		_ = provRes.Pack.Close()
		return nil, nil, &ServingFunctionFailedError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "pack-provider",
			Role:       "PackProvider",
			Reason:     "replacement PackProvider must set Asserted=true",
		}
	}

	selectedSet := make(map[object.ID]bool, len(selectedIDs))
	for _, id := range selectedIDs {
		selectedSet[id] = true
	}

	// Validate any returned PackfileURIs against requested schemes and selectedSet.
	allowedSchemes := make(map[string]bool, len(packfileURIProtocols))
	for _, p := range packfileURIProtocols {
		allowedSchemes[strings.ToLower(p)] = true
	}
	deliveredSet := make(map[object.ID]bool, len(selectedIDs))
	for _, u := range provRes.PackfileURIs {
		scheme, rest, ok := strings.Cut(u.URI, "://")
		if !ok || rest == "" || !allowedSchemes[strings.ToLower(scheme)] || !u.Asserted {
			_ = provRes.Pack.Close()
			return nil, nil, &ServingFunctionFailedError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "packfile-uris",
				Role:       "OfferedPackfileURI",
				Subject:    u.URI,
				Reason:     "disallowed scheme or missing assertion on OfferedPackfileURI",
			}
		}
		for _, cid := range u.CoveredIDs {
			if !selectedSet[cid] {
				_ = provRes.Pack.Close()
				return nil, nil, &ServingFunctionFailedError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "packfile-uris",
					Role:       "OfferedPackfileURI",
					Subject:    u.URI,
					ID:         cid,
					Reason:     fmt.Sprintf("OfferedPackfileURI covers unselected object %s", cid),
				}
			}
		}
		if opts.VerifyOfferedContent {
			if len(u.PackContents) == 0 {
				_ = provRes.Pack.Close()
				return nil, nil, &ServingFunctionFailedError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "packfile-uris",
					Role:       "OfferedPackfileURI",
					Subject:    u.URI,
					Reason:     "VerifyOfferedContent requires PackContents on OfferedPackfileURI",
				}
			}
			cRec, uriIDs, vErr := verifyFetchPackContent(noFetchCtx, format, u.PackContents, walkObjs, false, nil, selectedSet, auth, "packfile-uri", u.URI, ver)
			if vErr == nil && cRec.Checksum != u.Checksum {
				vErr = &ServingFunctionFailedError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "packfile-uris",
					Role:       "OfferedPackfileURI",
					Subject:    u.URI,
					ID:         u.Checksum,
					Reason:     fmt.Sprintf("OfferedPackfileURI checksum %s disagrees with verified pack trailer %s", u.Checksum, cRec.Checksum),
				}
				cRec.Verified = false
				cRec.ViolationErr = vErr
			}
			if cRec.Kind != "" {
				rec.ContentAssertions = append(rec.ContentAssertions, cRec)
			}
			if vErr != nil {
				_ = provRes.Pack.Close()
				return nil, nil, vErr
			}
			for _, id := range uriIDs {
				deliveredSet[id] = true
			}
		} else {
			rec.ContentAssertions = append(rec.ContentAssertions, ContentAssertionRecord{
				Kind:        "packfile-uri",
				Identifier:  u.URI,
				Checksum:    u.Checksum,
				Asserted:    u.Asserted,
				ObjectCount: len(u.CoveredIDs),
			})
		}
	}

	if !opts.VerifyOfferedContent {
		assertIdx := -1
		if isCustomProvider {
			assertIdx = len(rec.ContentAssertions)
			rec.ContentAssertions = append(rec.ContentAssertions, ContentAssertionRecord{
				Kind:       "pack",
				Identifier: "custom-provider",
				Checksum:   provRes.PackChecksum,
				Asserted:   provRes.Asserted,
			})
		}
		return &providerPackReadCloser{
			rc:        provRes.Pack,
			ver:       ver,
			custom:    isCustomProvider,
			assertIdx: assertIdx,
			rec:       rec,
		}, provRes.PackfileURIs, nil
	}

	defer func() { _ = provRes.Pack.Close() }()
	packBytes, rErr := io.ReadAll(provRes.Pack)
	if rErr != nil {
		if isCustomProvider && !errors.Is(rErr, ErrServingFunctionFailed) && !errors.Is(rErr, ErrProgramRefused) {
			return nil, nil, &ServingFunctionFailedError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "pack-provider",
				Role:       "PackProvider",
				Reason:     rErr.Error(),
				Cause:      rErr,
			}
		}
		return nil, nil, rErr
	}

	receiverSet := make(map[object.ID]bool, len(receiverHasIDs))
	for _, id := range receiverHasIDs {
		receiverSet[id] = true
	}

	cRec, inlineIDs, vErr := verifyFetchPackContent(noFetchCtx, format, packBytes, walkObjs, thinPack, receiverSet, selectedSet, auth, "pack", "inline-pack", ver)
	if vErr == nil {
		for _, id := range inlineIDs {
			deliveredSet[id] = true
		}
		for _, reqID := range selectedIDs {
			if !deliveredSet[reqID] {
				vErr = &ServingFunctionFailedError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "content-verification",
					Role:       "pack",
					Subject:    "inline-pack",
					ID:         reqID,
					Reason:     fmt.Sprintf("offered pack and packfile-uris omitted required selected object %s", reqID),
				}
				cRec.Verified = false
				cRec.ViolationErr = vErr
				break
			}
		}
	}
	if cRec.Kind != "" {
		rec.ContentAssertions = append(rec.ContentAssertions, cRec)
	}
	if vErr != nil {
		return nil, nil, vErr
	}

	return io.NopCloser(bytes.NewReader(packBytes)), provRes.PackfileURIs, nil
}

func readInitialStatelessHaveBatch(
	ctx context.Context,
	r *pktline.Reader,
	format object.Format,
	version ProtocolVersion,
	limits WireLimits,
	allowCleanEOF bool,
) (HaveBatch, bool, error) {
	if !allowCleanEOF {
		hb, err := ReadHaveBatch(ctx, r, format, version, limits)
		return hb, false, err
	}
	r.ResetPhase("haves")
	r.SetMetadata(string(ServiceUploadPack), opt.Of(int(version)), "haves")
	var out HaveBatch
	first := true
	for {
		pktOff := r.TotalBytes()
		kind, line, err := r.ReadText(ctx, true)
		if err != nil {
			if first && errors.Is(err, io.EOF) {
				return HaveBatch{}, true, nil
			}
			if errors.Is(err, io.EOF) {
				perr := &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    version,
					HasVersion: true,
					Phase:      "haves",
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "haves",
					Reason:     "unexpected EOF in have negotiation",
					Cause:      io.ErrUnexpectedEOF,
				}
				r.Fail(perr)
				return HaveBatch{}, false, perr
			}
			return HaveBatch{}, false, wrapProtocolError(ctx, err, ServiceUploadPack, version, true, "haves", limits)
		}
		first = false
		if kind == pktline.KindFlush {
			return out, false, nil
		}
		if kind != pktline.KindData {
			perr := &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    version,
				HasVersion: true,
				Phase:      "haves",
				Direction:  pktline.DirectionRead,
				Offset:     pktOff,
				Field:      "haves",
				Reason:     fmt.Sprintf("unexpected %s control packet in have negotiation", kind),
			}
			r.Fail(perr)
			return HaveBatch{}, false, perr
		}
		if line == "done" {
			out.Done = true
			return out, false, nil
		}
		if hidHex, ok := strings.CutPrefix(line, "have "); ok {
			hid, idErr := ParseWireID(format, hidHex, "have", pktline.DirectionRead, ServiceUploadPack, version, true, "haves", pktOff)
			if idErr != nil {
				r.Fail(idErr)
				return HaveBatch{}, false, idErr
			}
			if hid.IsNull() {
				perr := &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    version,
					HasVersion: true,
					Phase:      "haves",
					Direction:  pktline.DirectionRead,
					Offset:     pktOff,
					Field:      "have",
					Reason:     "null have object id",
				}
				r.Fail(perr)
				return HaveBatch{}, false, perr
			}
			out.Haves = append(out.Haves, hid)
			continue
		}
		perr := &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    version,
			HasVersion: true,
			Phase:      "haves",
			Direction:  pktline.DirectionRead,
			Offset:     pktOff,
			Field:      "have",
			Reason:     fmt.Sprintf("unexpected packet %q in have negotiation", line),
		}
		r.Fail(perr)
		return HaveBatch{}, false, perr
	}
}

func serveUploadPackV0Fetch(
	noFetchCtx context.Context,
	pr *pktline.Reader,
	pw *pktline.Writer,
	ex ServerExchange,
	ver ProtocolVersion,
	format object.Format,
	objs object.Reader,
	view *ServedView,
	allView *ServedView,
	repoShallow []object.ID,
	v0Caps CapabilityList,
	opts UploadPackOptions,
	rec *UploadPackRecord,
) (UploadPackRecord, error) {
	rec.Phase = "wants"
	fetchReq, err := ReadV0FetchRequest(noFetchCtx, pr, v0Caps, ex.Kind, ver, format, opts.Limits.Wire)
	if err != nil {
		if errors.Is(err, object.ErrFormatMismatch) {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: unsupported object format")
		}
		return *rec, err
	}
	if fetchReq.Abandoned {
		rec.Phase = "abandoned"
		return *rec, nil
	}

	rec.Command = "fetch"
	rec.RequestedWants = slices.Clone(fetchReq.Wants)
	if len(fetchReq.Wants) > opts.Limits.MaxWantRecords {
		writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: too many want records")
		return *rec, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "wants",
			Direction:  pktline.DirectionRead,
			Field:      "want",
			Limit:      LimitWantRecords,
			Bound:      int64(opts.Limits.MaxWantRecords),
			Observed:   int64(len(fetchReq.Wants)),
			Reason:     "want record count exceeds MaxWantRecords",
		}
	}
	if len(fetchReq.Shallow) > opts.Limits.MaxShallowIDs {
		writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: too many shallow records")
		return *rec, &ProtocolError{
			Service:    ServiceUploadPack,
			Version:    ver,
			HasVersion: true,
			Phase:      "wants",
			Direction:  pktline.DirectionRead,
			Field:      "shallow",
			Limit:      LimitShallowRecords,
			Bound:      int64(opts.Limits.MaxShallowIDs),
			Observed:   int64(len(fetchReq.Shallow)),
			Reason:     "shallow record count exceeds MaxShallowIDs",
		}
	}
	if fErr := checkFilterAllowedByFeatures(fetchReq.FilterSpec, opts.Features, ver, "wants"); fErr != nil {
		writeClientSafeUploadError(noFetchCtx, pw, fErr.Error())
		return *rec, fErr
	}

	effDepth := fetchReq.Depth
	hasDepthReq := effDepth.Deepen > 0 || effDepth.DeepenSince.IsSet() || len(effDepth.DeepenNot) > 0

	// On stateless v0/v1, read the first have batch before approval so
	// ApprovalRequest receives current-round haves while accepting clean EOF
	// right after the wants flush on depth-only round 1.
	var initialStatelessBatch HaveBatch
	statelessCleanEOF := false
	totalHaveRecords := 0
	if ex.Kind == ConversationStateless {
		hb, cleanEOF, hErr := readInitialStatelessHaveBatch(noFetchCtx, pr, format, ver, opts.Limits.Wire, hasDepthReq)
		if hErr != nil {
			return *rec, hErr
		}
		statelessCleanEOF = cleanEOF
		totalHaveRecords += len(hb.Haves)
		if totalHaveRecords > opts.Limits.MaxHaveRecords {
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: too many have records")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "haves",
				Direction:  pktline.DirectionRead,
				Field:      "have",
				Limit:      LimitHaveRecords,
				Bound:      int64(opts.Limits.MaxHaveRecords),
				Observed:   int64(totalHaveRecords),
				Reason:     "have record count exceeds MaxHaveRecords",
			}
		}
		initialStatelessBatch = hb
	}

	selCaps := v0FetchFeaturesToCapabilities(fetchReq.Features)
	if err := checkUploadApproval(noFetchCtx, pw, false, opts.Approver, UploadApprovalRequest{
		Version:           ver,
		Kind:              ex.Kind,
		Command:           "fetch",
		Format:            format,
		AuthenticatedUser: ex.AuthenticatedUser,
		PeerAddress:       ex.PeerAddress,
		RepositoryPath:    ex.RepositoryPath,
		Wants:             slices.Clone(fetchReq.Wants),
		Haves:             slices.Clone(initialStatelessBatch.Haves),
		Done:              initialStatelessBatch.Done,
		Shallow:           slices.Clone(fetchReq.Shallow),
		Depth:             effDepth,
		FilterSpec:        fetchReq.FilterSpec,
		Capabilities:      selCaps,
	}, rec); err != nil {
		return *rec, err
	}

	auth := newUploadAuthorityEvaluator(ver, ex.Kind, objs, view, allView, opts)

	// 1. Evaluate wants!
	var wantObjects []object.Object
	var resolvedWants []object.ID
	seenWant := make(map[object.ID]bool)
	for _, wid := range fetchReq.Wants {
		wObj, disp, eErr := auth.evaluate(noFetchCtx, "want", wid)
		if eErr != nil {
			auth.syncRecord(rec)
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
			return *rec, eErr
		}
		if !disp.Admitted() {
			auth.syncRecord(rec)
			writeClientSafeUploadError(noFetchCtx, pw, fmt.Sprintf("upload-pack: not our ref %s", wid))
			return *rec, auth.requiredDispositionError("wants", wid, disp)
		}
		if !seenWant[wid] {
			seenWant[wid] = true
			resolvedWants = append(resolvedWants, wid)
			wantObjects = append(wantObjects, wObj)
		}
	}
	rec.ResolvedWants = resolvedWants

	// 2. Evaluate shallow, depth, and sparse filter!
	admittedClientShallow, sErr := evaluateClientShallowDeclarations(noFetchCtx, fetchReq.Shallow, auth, pw, false, ver)
	if sErr != nil {
		auth.syncRecord(rec)
		return *rec, sErr
	}
	shUpdate, effBoundary, unshallowParents, emitShallowReply, dErr := computeUploadShallow(
		noFetchCtx, objs, repoShallow, wantObjects, admittedClientShallow, effDepth, view, auth, pw, false, ver,
	)
	if dErr != nil {
		auth.syncRecord(rec)
		return *rec, dErr
	}
	rec.ShallowUpdate = shUpdate

	walkObjs := objs
	if len(effBoundary) > 0 {
		walkObjs = shallow.WithBoundaries(objs, effBoundary)
	}

	parsedFilter, fErr := resolveSparseFilterInView(noFetchCtx, format, fetchReq.FilterSpec, view, walkObjs, opts.BlobResolver, auth, pw, false, ver)
	if fErr != nil {
		auth.syncRecord(rec)
		return *rec, fErr
	}

	if emitShallowReply {
		if err := WriteShallowReply(noFetchCtx, pw, format, fetchReq.Shallow, shUpdate, ver, opts.Limits.Wire); err != nil {
			auth.syncRecord(rec)
			return *rec, err
		}
	}

	if ex.Kind == ConversationStateless && statelessCleanEOF {
		rec.NegotiationRounds = 1
		rec.TotalNegotiationRounds = opts.Limits.PriorRounds + 1
		if rec.TotalNegotiationRounds > opts.Limits.Wire.MaxNegotiationRounds {
			auth.syncRecord(rec)
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: negotiation round limit exceeded")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "negotiation",
				Direction:  pktline.DirectionRead,
				Field:      "negotiation-rounds",
				Limit:      LimitNegotiationRounds,
				Bound:      int64(opts.Limits.Wire.MaxNegotiationRounds),
				Observed:   int64(rec.TotalNegotiationRounds),
				Reason:     "negotiation round limit exceeded",
			}
		}
		auth.syncRecord(rec)
		return *rec, nil
	}

	// 3. Negotiate have batches.
	rec.Phase = "negotiation"
	neg, nErr := newUploadNegotiationState(noFetchCtx, walkObjs, slices.Concat(wantObjects, unshallowParents))
	if nErr != nil {
		auth.syncRecord(rec)
		writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
		return *rec, nErr
	}

	ackMode := EffectiveAckMode(fetchReq.Features)
	hasAnyCommon := false
	var lastCommon object.ID
	singleSent := false
	sentReady := false

	for roundIdx := 0; ; roundIdx++ {
		var batch HaveBatch
		if ex.Kind == ConversationStateless && roundIdx == 0 {
			batch = initialStatelessBatch
		} else {
			var bErr error
			batch, bErr = ReadHaveBatch(noFetchCtx, pr, format, ver, opts.Limits.Wire)
			if bErr != nil {
				auth.syncRecord(rec)
				return *rec, bErr
			}
			totalHaveRecords += len(batch.Haves)
			if totalHaveRecords > opts.Limits.MaxHaveRecords {
				auth.syncRecord(rec)
				writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: too many have records")
				return *rec, &ProtocolError{
					Service:    ServiceUploadPack,
					Version:    ver,
					HasVersion: true,
					Phase:      "haves",
					Direction:  pktline.DirectionRead,
					Field:      "have",
					Limit:      LimitHaveRecords,
					Bound:      int64(opts.Limits.MaxHaveRecords),
					Observed:   int64(totalHaveRecords),
					Reason:     "have record count exceeds MaxHaveRecords",
				}
			}
		}

		rec.NegotiationRounds++
		rec.TotalNegotiationRounds = opts.Limits.PriorRounds + rec.NegotiationRounds
		if rec.TotalNegotiationRounds > opts.Limits.Wire.MaxNegotiationRounds {
			auth.syncRecord(rec)
			writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: negotiation round limit exceeded")
			return *rec, &ProtocolError{
				Service:    ServiceUploadPack,
				Version:    ver,
				HasVersion: true,
				Phase:      "negotiation",
				Direction:  pktline.DirectionRead,
				Field:      "negotiation-rounds",
				Limit:      LimitNegotiationRounds,
				Bound:      int64(opts.Limits.Wire.MaxNegotiationRounds),
				Observed:   int64(rec.TotalNegotiationRounds),
				Reason:     "negotiation round limit exceeded",
			}
		}

		gotCommonInBatch := false
		for _, hid := range batch.Haves {
			_, disp, hErr := auth.evaluate(noFetchCtx, "have", hid)
			if hErr != nil {
				auth.syncRecord(rec)
				writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
				return *rec, hErr
			}
			if !disp.Admitted() {
				// NEVER acknowledge an inadmissible have!
				continue
			}
			added, addErr := neg.addAdmittedHave(noFetchCtx, hid)
			if addErr != nil {
				auth.syncRecord(rec)
				writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
				return *rec, addErr
			}
			if !added {
				continue
			}
			hasAnyCommon = true
			gotCommonInBatch = true
			lastCommon = hid

			switch ackMode {
			case AckModeSingle:
				if !singleSent {
					singleSent = true
					if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckFinal, ID: hid}, ver, opts.Limits.Wire); err != nil {
						auth.syncRecord(rec)
						return *rec, err
					}
				}
			case AckModeMulti:
				if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckContinue, ID: hid}, ver, opts.Limits.Wire); err != nil {
					auth.syncRecord(rec)
					return *rec, err
				}
			case AckModeDetailed:
				if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckCommon, ID: hid}, ver, opts.Limits.Wire); err != nil {
					auth.syncRecord(rec)
					return *rec, err
				}
			}
		}

		if batch.Done {
			if hasAnyCommon {
				if ackMode != AckModeSingle {
					if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckFinal, ID: lastCommon}, ver, opts.Limits.Wire); err != nil {
						auth.syncRecord(rec)
						return *rec, err
					}
				}
			} else if !singleSent {
				if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckNAK}, ver, opts.Limits.Wire); err != nil {
					auth.syncRecord(rec)
					return *rec, err
				}
			}
			break
		}

		// Flushed batch (!batch.Done):
		if ackMode == AckModeDetailed && gotCommonInBatch {
			ready, rdyErr := neg.canStopNegotiating(noFetchCtx)
			if rdyErr != nil {
				auth.syncRecord(rec)
				writeClientSafeUploadError(noFetchCtx, pw, "upload-pack: internal server error")
				return *rec, rdyErr
			}
			if ready {
				sentReady = true
				if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckReady, ID: lastCommon}, ver, opts.Limits.Wire); err != nil {
					auth.syncRecord(rec)
					return *rec, err
				}
			}
		}
		if !hasAnyCommon || ackMode != AckModeSingle {
			if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckNAK}, ver, opts.Limits.Wire); err != nil {
				auth.syncRecord(rec)
				return *rec, err
			}
		}
		if fetchReq.Features.NoDone && sentReady {
			if err := WriteAckPacket(noFetchCtx, pw, format, ackMode, AckPacket{Kind: AckFinal, ID: lastCommon}, ver, opts.Limits.Wire); err != nil {
				auth.syncRecord(rec)
				return *rec, err
			}
			break
		}
		if ex.Kind == ConversationStateless {
			rec.CommonIDs = slices.Clone(neg.commonOrder)
			auth.syncRecord(rec)
			return *rec, nil
		}
	}

	rec.CommonIDs = slices.Clone(neg.commonOrder)

	// 4. Select objects and stream v0/v1 pack!
	rec.Phase = "selection"
	sbMode := pktline.SidebandNone
	if fetchReq.Features.SideBand64k {
		sbMode = pktline.Sideband64k
	} else if fetchReq.Features.SideBand {
		sbMode = pktline.Sideband1000
	}

	writeV0Fatal := func(msg string) {
		if sbMode != pktline.SidebandNone {
			if mux, mErr := pktline.NewSidebandMux(pw, sbMode); mErr == nil {
				_, _ = mux.WriteBand(noFetchCtx, pktline.BandError, []byte(msg))
			}
		}
	}

	packRC, _, selectedIDs, objCount, pErr := selectAndProduceFetchPack(
		noFetchCtx, format, walkObjs, wantObjects, unshallowParents, neg.commonObjs,
		parsedFilter, fetchReq.Features.IncludeTag, false, view, allView,
		fetchReq.Features.ThinPack, fetchReq.Features.OFSDelta, nil,
		auth, ver, opts, rec,
	)
	auth.syncRecord(rec)
	if pErr != nil {
		writeV0Fatal("upload-pack: internal server error")
		return *rec, pErr
	}
	defer func() { _ = packRC.Close() }()

	rec.Phase = "pack"
	if sbMode != pktline.SidebandNone && opts.ForwardProgressBand2 && !fetchReq.Features.NoProgress {
		progressMsg := fmt.Appendf(nil, "Counting objects: %d, done.\n", objCount)
		emitEvent(opts.Events, Event{
			Kind:    EventProgress,
			Service: ServiceUploadPack,
			Phase:   "pack",
			Message: progressMsg,
		})
		mux, mErr := pktline.NewSidebandMux(pw, sbMode)
		if mErr != nil {
			return *rec, wrapProtocolError(noFetchCtx, mErr, ServiceUploadPack, ver, true, "pack", opts.Limits.Wire)
		}
		if _, err := mux.WriteBand(noFetchCtx, pktline.BandProgress, progressMsg); err != nil {
			return *rec, wrapProtocolError(noFetchCtx, err, ServiceUploadPack, ver, true, "pack", opts.Limits.Wire)
		}
		n, cErr := io.Copy(mux.DataWriter(noFetchCtx), packRC)
		rec.PackBytesSent = n
		if cErr != nil {
			if errors.Is(cErr, ErrServingFunctionFailed) || errors.Is(cErr, ErrProgramRefused) {
				return *rec, cErr
			}
			return *rec, wrapProtocolError(noFetchCtx, cErr, ServiceUploadPack, ver, true, "pack", opts.Limits.Wire)
		}
		if fErr := mux.Flush(noFetchCtx); fErr != nil {
			return *rec, wrapProtocolError(noFetchCtx, fErr, ServiceUploadPack, ver, true, "pack", opts.Limits.Wire)
		}
	} else {
		n, wErr := WriteV0PackStream(noFetchCtx, pw, ex.Writer, packRC, sbMode, ver, opts.Limits.Wire)
		rec.PackBytesSent = n
		if wErr != nil {
			if errors.Is(wErr, ErrServingFunctionFailed) || errors.Is(wErr, ErrProgramRefused) {
				return *rec, wErr
			}
			return *rec, wErr
		}
	}
	rec.EmittedIDs = slices.Clone(selectedIDs)
	rec.TransferCompleted = true
	return *rec, nil
}
