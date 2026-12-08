package text

import (
	"bytes"
	"context"
	"fmt"
	"math"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

const (
	// DefaultMaxInputSize is the default maximum input byte size (1023 MiB =
	// 1072693248 bytes) admitted by the built-in text and union line engines before
	// selecting binary fallback.
	DefaultMaxInputSize int64 = lines.DefaultMaxComparisonSize

	// DefaultMaxResultSize is the default finite nonnegative byte bound on accepted
	// merged output.
	DefaultMaxResultSize int64 = lines.DefaultMaxComparisonSize

	// DefaultMarkerSize is the default conflict marker width (`<<<<<<<`).
	DefaultMarkerSize int = 7

	// BinarySniffWindow is the byte prefix length (8000 bytes) inspected for a NUL
	// byte under automatic text/binary classification.
	BinarySniffWindow int = 8000
)

// Profile selects the conflict-refinement profile for merge-style text
// analysis.
type Profile uint8

const (
	// ProfileStandalone selects standalone-file merge refinement: adjacent
	// conflicts are coalesced when every separating line contains no Unicode
	// letter or digit.
	ProfileStandalone Profile = 0
	// ProfileTree selects tree-merge refinement: adjacent conflicts are
	// coalesced only when every separating line is whitespace-only.
	ProfileTree Profile = 1
)

// Valid reports whether p is [ProfileStandalone] or [ProfileTree].
func (p Profile) Valid() bool {
	return p <= ProfileTree
}

// String returns the canonical name of p.
func (p Profile) String() string {
	switch p {
	case ProfileStandalone:
		return "standalone"
	case ProfileTree:
		return "tree"
	default:
		return fmt.Sprintf("Profile(%d)", uint8(p))
	}
}

// Classification selects how built-in text and union drivers decide between
// line merging and binary fallback.
type Classification uint8

const (
	// ClassifyAuto inspects the initial min(size, 8000) bytes of each input for NUL.
	ClassifyAuto Classification = 0
	// ClassifyText bypasses the NUL byte check while retaining size-bound fallback.
	ClassifyText Classification = 1
	// ClassifyBinary unconditionally selects binary fallback.
	ClassifyBinary Classification = 2
)

// Valid reports whether c is [ClassifyAuto], [ClassifyText], or [ClassifyBinary].
func (c Classification) Valid() bool {
	return c <= ClassifyBinary
}

// String returns the canonical name of c.
func (c Classification) String() string {
	switch c {
	case ClassifyAuto:
		return "auto"
	case ClassifyText:
		return "text"
	case ClassifyBinary:
		return "binary"
	default:
		return fmt.Sprintf("Classification(%d)", uint8(c))
	}
}

// ConflictStyle selects both region-refinement rules and default conflict
// marker presentation.
type ConflictStyle uint8

const (
	// StyleMerge selects 2-way conflict markers (`<`, `=`, `>`) with internal
	// postimage refinement and profile-selected gap coalescing.
	StyleMerge ConflictStyle = 0
	// StyleDiff3 selects 3-way conflict markers (`<`, `|`, `=`, `>`) over
	// combined conflict regions without internal refinement or gap coalescing.
	StyleDiff3 ConflictStyle = 1
	// StyleZDiff3 selects 3-way conflict markers (`<`, `|`, `=`, `>`) over
	// combined conflict regions with common prefix/suffix trimming on postimages
	// while retaining the untrimmed base extent.
	StyleZDiff3 ConflictStyle = 2
)

// Valid reports whether s is [StyleMerge], [StyleDiff3], or [StyleZDiff3].
func (s ConflictStyle) Valid() bool {
	return s <= StyleZDiff3
}

// String returns the canonical name of s.
func (s ConflictStyle) String() string {
	switch s {
	case StyleMerge:
		return "merge"
	case StyleDiff3:
		return "diff3"
	case StyleZDiff3:
		return "zdiff3"
	default:
		return fmt.Sprintf("ConflictStyle(%d)", uint8(s))
	}
}

// ParseConflictStyle parses a Git conflict-style name ("merge", "diff3", or
// "zdiff3") into a [ConflictStyle].
func ParseConflictStyle(value string) (ConflictStyle, bool) {
	switch value {
	case "merge":
		return StyleMerge, true
	case "diff3":
		return StyleDiff3, true
	case "zdiff3":
		return StyleZDiff3, true
	default:
		return 0, false
	}
}

// Favor selects automatic conflict side preference for the default text region
// resolver and for binary merges.
type Favor uint8

const (
	// FavorNone leaves conflicting regions unresolved.
	FavorNone Favor = 0
	// FavorOurs settles conflicts in favor of ours (in outer merges).
	FavorOurs Favor = 1
	// FavorTheirs settles conflicts in favor of theirs (in outer merges).
	FavorTheirs Favor = 2
)

// Valid reports whether f is [FavorNone], [FavorOurs], or [FavorTheirs].
func (f Favor) Valid() bool {
	return f <= FavorTheirs
}

// String returns the canonical name of f.
func (f Favor) String() string {
	switch f {
	case FavorNone:
		return "none"
	case FavorOurs:
		return "ours"
	case FavorTheirs:
		return "theirs"
	default:
		return fmt.Sprintf("Favor(%d)", uint8(f))
	}
}

// MergeAttrMode classifies the evaluated state of a path's `merge` attribute
// without importing Tier 3 attribute rule packages.
type MergeAttrMode uint8

const (
	// MergeAttrUnspecified indicates no `merge` attribute assignment matched.
	MergeAttrUnspecified MergeAttrMode = 0
	// MergeAttrSet indicates `merge` (set/true), selecting built-in text.
	MergeAttrSet MergeAttrMode = 1
	// MergeAttrUnset indicates `-merge` (unset/false, as expanded by `binary`),
	// selecting built-in binary.
	MergeAttrUnset MergeAttrMode = 2
	// MergeAttrValue indicates `merge=<name>`, selecting named driver lookup.
	MergeAttrValue MergeAttrMode = 3
)

// Valid reports whether m is a defined [MergeAttrMode].
func (m MergeAttrMode) Valid() bool {
	return m <= MergeAttrValue
}

// String returns the canonical name of m.
func (m MergeAttrMode) String() string {
	switch m {
	case MergeAttrUnspecified:
		return "unspecified"
	case MergeAttrSet:
		return "set"
	case MergeAttrUnset:
		return "unset"
	case MergeAttrValue:
		return "value"
	default:
		return fmt.Sprintf("MergeAttrMode(%d)", uint8(m))
	}
}

// MergeAttr is an immutable value representing the evaluated `merge` attribute
// for a path.
type MergeAttr struct {
	mode  MergeAttrMode
	value string
}

// UnspecifiedMergeAttr returns the default unspecified [MergeAttr].
func UnspecifiedMergeAttr() MergeAttr {
	return MergeAttr{mode: MergeAttrUnspecified}
}

// SetMergeAttr returns a set (`merge`) [MergeAttr].
func SetMergeAttr() MergeAttr {
	return MergeAttr{mode: MergeAttrSet}
}

// UnsetMergeAttr returns an unset (`-merge`) [MergeAttr].
func UnsetMergeAttr() MergeAttr {
	return MergeAttr{mode: MergeAttrUnset}
}

// ValueMergeAttr returns a string-valued (`merge=<value>`) [MergeAttr].
func ValueMergeAttr(value string) MergeAttr {
	return MergeAttr{mode: MergeAttrValue, value: value}
}

// Mode returns a's [MergeAttrMode].
func (a MergeAttr) Mode() MergeAttrMode { return a.mode }

// Value returns a's string value when Mode() == [MergeAttrValue], or "".
func (a MergeAttr) Value() string {
	if a.mode != MergeAttrValue {
		return ""
	}
	return a.value
}

// PathAttributes holds resolved merge attributes (`merge` and optional
// `conflict-marker-size`) for a single path, along with any structured notice
// emitted while parsing `conflict-marker-size`.
//
// MarkerSize == 0 indicates no attribute marker-size override (retaining
// Options.MarkerSize); a positive MarkerSize overrides Options.MarkerSize.
type PathAttributes struct {
	Merge               MergeAttr
	MarkerSize          int
	MarkerSizeNotice    MarkerSizeNotice
	HasMarkerSizeNotice bool
}

// AttributeResolver resolves merge-relevant path attributes (`merge` and
// optional `conflict-marker-size`) for path.
type AttributeResolver interface {
	ResolveMergeAttributes(ctx context.Context, path string) (PathAttributes, error)
}

// AttributeResolverFunc adapts an ordinary function to [AttributeResolver].
type AttributeResolverFunc func(ctx context.Context, path string) (PathAttributes, error)

// ResolveMergeAttributes invokes f(ctx, path), or fails with
// [ErrInvalidMergeOptions] when f is nil.
func (f AttributeResolverFunc) ResolveMergeAttributes(ctx context.Context, path string) (PathAttributes, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in AttributeResolverFunc.ResolveMergeAttributes is misuse")
	}
	if f == nil {
		return PathAttributes{}, &InvalidMergeOptionsError{
			Path:   path,
			Option: "Attributes",
			Reason: "nil AttributeResolverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return PathAttributes{}, err
	}
	return f(ctx, path)
}

type staticAttributesResolver struct {
	attrs PathAttributes
}

// StaticAttributes wraps pre-resolved [PathAttributes] as an
// [AttributeResolver] without requiring any external rule engine.
func StaticAttributes(attrs PathAttributes) AttributeResolver {
	return staticAttributesResolver{attrs: attrs}
}

func (r staticAttributesResolver) ResolveMergeAttributes(ctx context.Context, _ string) (PathAttributes, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in StaticAttributes.ResolveMergeAttributes is misuse")
	}
	if err := ctx.Err(); err != nil {
		return PathAttributes{}, err
	}
	return r.attrs, nil
}

func validatePathAttributes(path string, attrs PathAttributes) error {
	if !attrs.Merge.Mode().Valid() {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Attributes.Merge",
			Value:  attrs.Merge.Mode().String(),
			Reason: "invalid merge attribute mode",
		}
	}
	if attrs.MarkerSize < 0 || attrs.MarkerSize > math.MaxInt32 {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Attributes.MarkerSize",
			Value:  fmt.Sprintf("%d", attrs.MarkerSize),
			Reason: "resolved attribute marker size must be in [0, 2147483647]",
		}
	}
	return nil
}

// MarkerSizeNotice reports invalid numeric syntax, trailing bytes, or 32-bit
// signed integer overflow/underflow in a `conflict-marker-size` attribute
// value.
type MarkerSizeNotice struct {
	Path  string
	Value string
}

// ParseMarkerSizeAttribute parses a `conflict-marker-size` string attribute in
// the C locale as a base-10 signed 32-bit two's-complement integer: skipping
// leading ASCII whitespace (' ', '\t', '\n', '\v', '\f', '\r'), accepting an
// optional '+' or '-' sign followed by one or more ASCII decimal digits
// ('0'-'9') with no trailing bytes, within [-2147483648, 2147483647].
//
// Positive integers return that marker size with nil notice; in-range zero or
// negative integers return [DefaultMarkerSize] (7) with nil notice; invalid
// numeric syntax, trailing bytes, or 32-bit signed overflow/underflow return
// [DefaultMarkerSize] (7) together with a non-nil [*MarkerSizeNotice].
func ParseMarkerSizeAttribute(path, raw string) (int, *MarkerSizeNotice) {
	i := 0
	for i < len(raw) && isCLocaleSpace(raw[i]) {
		i++
	}
	if i >= len(raw) {
		return DefaultMarkerSize, &MarkerSizeNotice{Path: path, Value: raw}
	}

	neg := false
	if raw[i] == '+' {
		i++
	} else if raw[i] == '-' {
		neg = true
		i++
	}
	if i >= len(raw) || raw[i] < '0' || raw[i] > '9' {
		return DefaultMarkerSize, &MarkerSizeNotice{Path: path, Value: raw}
	}

	const maxAbsPos uint64 = math.MaxInt32
	const maxAbsNeg uint64 = uint64(math.MaxInt32) + 1 // 2147483648
	limit := maxAbsPos
	if neg {
		limit = maxAbsNeg
	}

	var acc uint64
	overflow := false
	for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
		d := uint64(raw[i] - '0')
		if !overflow {
			if acc > (limit-d)/10 {
				overflow = true
			} else {
				acc = acc*10 + d
			}
		}
		i++
	}
	if i != len(raw) || overflow {
		return DefaultMarkerSize, &MarkerSizeNotice{Path: path, Value: raw}
	}
	if neg || acc == 0 {
		return DefaultMarkerSize, nil
	}
	return int(acc), nil
}

func isCLocaleSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

// Options configures pure three-way content merging without consulting ambient
// configuration, global driver registries, or host files.
type Options struct {
	Algorithm       lines.Algorithm
	Identity        lines.IdentityRule
	IndentHeuristic bool
	Profile         Profile
	Classification  Classification
	MaxInputSize    opt.Val[int64]
	Style           ConflictStyle
	MarkerSize      int
	Favor           Favor
	RegionPolicy    RegionPolicy
	Resolver        Resolver
	Presenter       Presenter
	Drivers         *DriverSet
	Selector        DriverSelector
	Attributes      AttributeResolver
	MaxResultSize   opt.Val[int64]
}

// DefaultOptions returns the specification's default content-merge options:
// Histogram diff algorithm, exact line identity, indent heuristic off,
// automatic classification, 1072693248-byte input and result thresholds,
// standalone-file profile, merge presentation style, marker size 7, and favor
// none.
func DefaultOptions() Options {
	return Options{
		Algorithm:       lines.Histogram(),
		Identity:        lines.ExactIdentity(),
		IndentHeuristic: false,
		Profile:         ProfileStandalone,
		Classification:  ClassifyAuto,
		MaxInputSize:    opt.Of(DefaultMaxInputSize),
		Style:           StyleMerge,
		MarkerSize:      DefaultMarkerSize,
		Favor:           FavorNone,
		MaxResultSize:   opt.Of(DefaultMaxResultSize),
	}
}

func effectiveMaxInputSize(opts Options) int64 {
	if v, ok := opts.MaxInputSize.Get(); ok {
		return v
	}
	return DefaultMaxInputSize
}

func effectiveMaxResultSize(opts Options) int64 {
	if v, ok := opts.MaxResultSize.Get(); ok {
		return v
	}
	return DefaultMaxResultSize
}

// Request carries the three input byte sequences and per-invocation metadata
// for [Analyze] and [Merge].
//
// BasePresent distinguishes an existing (possibly 0-byte) base input from a
// two-way add/add merge with no base (`opt.ToggleFalse`); when unset,
// BasePresent defaults to true. BaseID, OursID, and TheirsID optionally carry
// content-addressed object identities for custom semantic drivers.
// ExtraMarkerSize adds a nonnegative per-call increment (such as tree merging's
// 2*Depth virtual-base width or +1 rename-collision premerge width) to the
// resolved base marker size.
type Request struct {
	Base            []byte
	Ours            []byte
	Theirs          []byte
	BasePresent     opt.Toggle
	BaseID          object.ID
	OursID          object.ID
	TheirsID        object.ID
	Path            string
	BaseLabel       string
	OursLabel       string
	TheirsLabel     string
	Inner           bool
	Depth           int
	ExtraMarkerSize int
}

// ValidateOptions validates opts and req for structural domain consistency
// ahead of context cancellation, attribute lookup, or seam invocation.
func ValidateOptions(opts Options, req Request) error {
	if !opts.Profile.Valid() {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Profile",
			Value:  opts.Profile.String(),
			Reason: "profile must be standalone or tree",
		}
	}
	if !opts.Classification.Valid() {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Classification",
			Value:  opts.Classification.String(),
			Reason: "classification must be auto, text, or binary",
		}
	}
	if !opts.Style.Valid() {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Style",
			Value:  opts.Style.String(),
			Reason: "conflict style must be merge, diff3, or zdiff3",
		}
	}
	if !opts.Favor.Valid() {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Favor",
			Value:  opts.Favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	if opts.Algorithm == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Algorithm",
			Reason: "line diff algorithm must not be nil",
		}
	}
	if fn, ok := opts.Algorithm.(lines.AlgorithmFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Algorithm",
			Reason: "nil AlgorithmFunc",
		}
	}
	if fn, ok := opts.RegionPolicy.(RegionPolicyFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "RegionPolicy",
			Reason: "nil RegionPolicyFunc",
		}
	}
	if fn, ok := opts.Resolver.(ResolverFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Resolver",
			Reason: "nil ResolverFunc",
		}
	}
	if fr, ok := opts.Resolver.(favorResolver); ok && !fr.favor.Valid() {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Favor",
			Value:  fr.favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	if fn, ok := opts.Presenter.(PresenterFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Presenter",
			Reason: "nil PresenterFunc",
		}
	}
	if fn, ok := opts.Selector.(DriverSelectorFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Selector",
			Reason: "nil DriverSelectorFunc",
		}
	}
	if fn, ok := opts.Attributes.(AttributeResolverFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Attributes",
			Reason: "nil AttributeResolverFunc",
		}
	}
	if v, ok := opts.MaxInputSize.Get(); ok && v < 0 {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MaxInputSize",
			Value:  fmt.Sprintf("%d", v),
			Reason: "input size threshold must be nonnegative",
		}
	}
	if v, ok := opts.MaxResultSize.Get(); ok && v < 0 {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MaxResultSize",
			Value:  fmt.Sprintf("%d", v),
			Reason: "result byte bound must be nonnegative",
		}
	}
	if opts.MarkerSize <= 0 || opts.MarkerSize > math.MaxInt32 {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MarkerSize",
			Value:  fmt.Sprintf("%d", opts.MarkerSize),
			Reason: "marker size must be in [1, 2147483647]",
		}
	}
	if req.ExtraMarkerSize < 0 || opts.MarkerSize > math.MaxInt32-req.ExtraMarkerSize {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "ExtraMarkerSize",
			Value:  fmt.Sprintf("%d", req.ExtraMarkerSize),
			Reason: "extra marker size must be nonnegative and not overflow",
		}
	}
	if sa, ok := opts.Attributes.(staticAttributesResolver); ok {
		if err := validatePathAttributes(req.Path, sa.attrs); err != nil {
			return err
		}
		if _, err := effectiveMarkerSize(opts, req, sa.attrs); err != nil {
			return err
		}
	}
	if !req.BasePresent.Valid() {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "BasePresent",
			Value:  req.BasePresent.String(),
			Reason: "BasePresent must be unset, false, or true",
		}
	}
	if req.Depth < 0 {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Depth",
			Value:  fmt.Sprintf("%d", req.Depth),
			Reason: "recursion depth must be nonnegative",
		}
	}
	if req.Inner != (req.Depth > 0) {
		return &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Inner",
			Value:  fmt.Sprintf("inner=%v,depth=%d", req.Inner, req.Depth),
			Reason: "inner flag must be true if and only if depth > 0",
		}
	}
	if opts.Drivers != nil {
		if err := opts.Drivers.validateRequiredBuiltins(req.Path); err != nil {
			return err
		}
	}
	return nil
}

func shouldSelectBinary(base, ours, theirs []byte, class Classification, threshold int64) bool {
	if class == ClassifyBinary {
		return true
	}
	effLimit := min(threshold, DefaultMaxInputSize)
	if int64(len(base)) > effLimit || int64(len(ours)) > effLimit || int64(len(theirs)) > effLimit {
		return true
	}
	if class == ClassifyText {
		return false
	}
	return hasInitialNUL(base) || hasInitialNUL(ours) || hasInitialNUL(theirs)
}

func hasInitialNUL(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), BinarySniffWindow)], 0) >= 0
}
