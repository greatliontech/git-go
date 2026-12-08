package refspec

import (
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
)

// SourceKind distinguishes refspec source operand classes without conflating
// literal names, exact object IDs, revision expressions, wildcards, deletions,
// or matching-branch forms.
type SourceKind uint8

const (
	// SourceName is a literal reference name or shorthand (`HEAD`, `main`,
	// `refs/heads/main`), including fetch's empty LHS (`""` -> `"HEAD"`).
	SourceName SourceKind = 1
	// SourceObjectID is an exact full hexadecimal object ID on fetch or push.
	SourceObjectID SourceKind = 2
	// SourcePattern is a single-`*` wildcard pattern (`refs/heads/*`).
	SourcePattern SourceKind = 3
	// SourceExpression is a non-refname revision expression on push (`HEAD~1:refs/heads/main`).
	SourceExpression SourceKind = 4
	// SourceDelete is an empty push source (`:refs/heads/old`) requesting deletion.
	SourceDelete SourceKind = 5
	// SourceMatching is the `:` or `+:` matching-branches push form.
	SourceMatching SourceKind = 6
)

// String returns the human-readable name of k.
func (k SourceKind) String() string {
	switch k {
	case SourceName:
		return "name"
	case SourceObjectID:
		return "object-id"
	case SourcePattern:
		return "pattern"
	case SourceExpression:
		return "expression"
	case SourceDelete:
		return "delete"
	case SourceMatching:
		return "matching"
	default:
		return "invalid"
	}
}

// DestinationKind distinguishes omitted, explicit-empty, literal-name, and
// wildcard-pattern destinations.
type DestinationKind uint8

const (
	// DestOmitted indicates no `:<dst>` suffix was present (`main`, `^refs/heads/wip`).
	DestOmitted DestinationKind = 1
	// DestEmpty indicates an explicit empty `:<dst>` on fetch (`refs/heads/main:`,
	// meaning `FETCH_HEAD` only with no local ref update) or the `:` push matching form.
	DestEmpty DestinationKind = 2
	// DestName is a literal destination name or shorthand (`refs/heads/main`, `main`).
	DestName DestinationKind = 3
	// DestPattern is a single-`*` wildcard destination (`refs/remotes/origin/*`).
	DestPattern DestinationKind = 4
)

// String returns the human-readable name of k.
func (k DestinationKind) String() string {
	switch k {
	case DestOmitted:
		return "omitted"
	case DestEmpty:
		return "empty"
	case DestName:
		return "name"
	case DestPattern:
		return "pattern"
	default:
		return "invalid"
	}
}

// WildcardPattern holds the prefix and suffix around a single `*` in a
// patterned refspec side.
type WildcardPattern struct {
	Prefix string
	Suffix string
}

// String reconstructs `<Prefix>*<Suffix>`.
func (p WildcardPattern) String() string { return p.Prefix + "*" + p.Suffix }

// Match matches `name` against `<Prefix>*<Suffix>` (where `*` matches zero or
// more bytes including `/`), returning the captured middle substring.
func (p WildcardPattern) Match(name string) (captured string, ok bool) {
	if len(name) < len(p.Prefix)+len(p.Suffix) {
		return "", false
	}
	if !strings.HasPrefix(name, p.Prefix) || !strings.HasSuffix(name, p.Suffix) {
		return "", false
	}
	return name[len(p.Prefix) : len(name)-len(p.Suffix)], true
}

// Expand substitutes `captured` into `<Prefix><captured><Suffix>`.
func (p WildcardPattern) Expand(captured string) string {
	return p.Prefix + captured + p.Suffix
}

// Spec is an immutable semantic refspec constructed either by [Parse] or by
// typed programmatic constructors.
type Spec struct {
	mode          Mode
	force         bool
	negative      bool
	srcKind       SourceKind
	src           string
	srcID         object.ID
	srcPat        WildcardPattern
	dstKind       DestinationKind
	dst           string
	dstPat        WildcardPattern
	rawProvenance string
}

// Mode returns s's [Mode] (`ModeFetch` or `ModePush`).
func (s Spec) Mode() Mode { return s.mode }

// Force reports whether s carries the `+` force mark.
func (s Spec) Force() bool { return s.force }

// Negative reports whether s is a `^` exclusion refspec.
func (s Spec) Negative() bool { return s.negative }

// Pattern reports whether s uses wildcard `*` matching.
func (s Spec) Pattern() bool { return s.srcKind == SourcePattern }

// Matching reports whether s is the `:` / `+:` matching-branches push form.
func (s Spec) Matching() bool { return s.srcKind == SourceMatching }

// ExactObjectID reports whether s is a fetch refspec naming an exact full hex
// [object.ID].
func (s Spec) ExactObjectID() (object.ID, bool) {
	if s.srcKind == SourceObjectID {
		return s.srcID, true
	}
	return object.ID{}, false
}

// SourceKind returns s's [SourceKind].
func (s Spec) SourceKind() SourceKind { return s.srcKind }

// Source returns s's normalized source string (`"HEAD"` for `@` or empty fetch LHS).
func (s Spec) Source() string { return s.src }

// SourcePattern returns s's parsed [WildcardPattern] when `s.Pattern()` is true.
func (s Spec) SourcePattern() (WildcardPattern, bool) {
	if s.srcKind != SourcePattern {
		return WildcardPattern{}, false
	}
	return s.srcPat, true
}

// DestinationKind returns s's [DestinationKind].
func (s Spec) DestinationKind() DestinationKind { return s.dstKind }

// Destination returns s's destination spelling (empty when omitted or explicitly empty).
func (s Spec) Destination() string { return s.dst }

// DestinationPattern returns s's destination [WildcardPattern] when `s.DestinationKind() == DestPattern`.
func (s Spec) DestinationPattern() (WildcardPattern, bool) {
	if s.dstKind != DestPattern {
		return WildcardPattern{}, false
	}
	return s.dstPat, true
}

// Provenance returns the original text spelling when parsed via [Parse], or
// [Spec.CanonicalString] when constructed programmatically.
func (s Spec) Provenance() string {
	if s.rawProvenance != "" {
		return s.rawProvenance
	}
	return s.CanonicalString()
}

// CanonicalString formats s in canonical refspec syntax.
func (s Spec) CanonicalString() string {
	if s.mode == 0 {
		return ""
	}
	var b strings.Builder
	if s.negative {
		b.WriteByte('^')
		b.WriteString(s.src)
		return b.String()
	}
	if s.force {
		b.WriteByte('+')
	}
	if s.srcKind == SourceMatching {
		b.WriteByte(':')
		return b.String()
	}
	b.WriteString(s.src)
	switch s.dstKind {
	case DestOmitted:
	case DestEmpty:
		b.WriteByte(':')
	case DestName, DestPattern:
		b.WriteByte(':')
		b.WriteString(s.dst)
	}
	return b.String()
}

// String returns [Spec.CanonicalString].
func (s Spec) String() string { return s.CanonicalString() }

// MapSourceToDestination maps a single `name` forward from source to
// destination for wildcard or exact literal specs, returning `("", false)` if
// s is negative, has no explicit destination, or does not match `name`.
func (s Spec) MapSourceToDestination(name string) (string, bool) {
	if s.negative || (s.dstKind != DestName && s.dstKind != DestPattern) {
		return "", false
	}
	if s.srcKind == SourcePattern && s.dstKind == DestPattern {
		capStr, ok := s.srcPat.Match(name)
		if !ok {
			return "", false
		}
		return s.dstPat.Expand(capStr), true
	}
	if s.srcKind == SourceName && s.src == name {
		return s.dst, true
	}
	return "", false
}

// MapDestinationToSource maps a destination reference `name` in reverse back to
// its source reference name (used for tracking lookup and prune reverse checks).
func (s Spec) MapDestinationToSource(dstName string) (string, bool) {
	if s.negative || (s.dstKind != DestName && s.dstKind != DestPattern) {
		return "", false
	}
	if s.srcKind == SourcePattern && s.dstKind == DestPattern {
		capStr, ok := s.dstPat.Match(dstName)
		if !ok {
			return "", false
		}
		return s.srcPat.Expand(capStr), true
	}
	if s.srcKind == SourceName && s.dst == dstName {
		return s.src, true
	}
	return "", false
}

// MatchesNegative reports whether negative spec s excludes `refName`.
func (s Spec) MatchesNegative(refName string) bool {
	if !s.negative {
		return false
	}
	if s.srcKind == SourcePattern {
		_, ok := s.srcPat.Match(refName)
		return ok
	}
	return s.src == refName
}

// Parse parses a single refspec string under `mode` and `format` without
// accessing any repository, network, or configuration.
func Parse(raw string, mode Mode, format object.Format) (Spec, error) {
	if !mode.Valid() {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   mode,
			Field:  "mode",
			Reason: "mode must be ModeFetch or ModePush",
		}
	}
	if !format.Valid() {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   mode,
			Field:  "format",
			Reason: "format must be SHA1 or SHA256",
		}
	}

	lhs := raw
	force := false
	negative := false
	if strings.HasPrefix(lhs, "+") {
		force = true
		lhs = lhs[1:]
	} else if strings.HasPrefix(lhs, "^") {
		negative = true
		lhs = lhs[1:]
	}
	if (force && strings.HasPrefix(lhs, "^")) || (negative && strings.HasPrefix(lhs, "+")) {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   mode,
			Field:  "prefix",
			Reason: "'+' and '^' prefixes are mutually exclusive",
		}
	}

	colonIdx := strings.LastIndexByte(lhs, ':')
	hasRHS := colonIdx >= 0
	if negative && hasRHS {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   mode,
			Field:  "destination",
			Reason: "negative refspecs cannot specify a destination",
		}
	}

	// Special push matching form `:` or `+:`.
	if mode == ModePush && lhs == ":" {
		return Spec{
			mode:          ModePush,
			force:         force,
			srcKind:       SourceMatching,
			dstKind:       DestEmpty,
			rawProvenance: raw,
		}, nil
	}

	var srcRaw, dstRaw string
	if hasRHS {
		srcRaw = lhs[:colonIdx]
		dstRaw = lhs[colonIdx+1:]
	} else {
		srcRaw = lhs
	}

	srcHasGlob := strings.Contains(srcRaw, "*")
	dstHasGlob := hasRHS && strings.Contains(dstRaw, "*")
	isGlob := false

	if srcHasGlob {
		if (hasRHS && !dstHasGlob) || (!hasRHS && !negative && mode == ModeFetch) {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   mode,
				Field:  "wildcard",
				Reason: "mismatched or unsupported single-sided wildcard",
			}
		}
		isGlob = true
	} else if dstHasGlob {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   mode,
			Field:  "wildcard",
			Reason: "destination contains '*' without source '*'",
		}
	}

	if srcRaw == "@" {
		srcRaw = "HEAD"
	}

	if negative {
		if srcRaw == "" {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   mode,
				Field:  "source",
				Reason: "negative refspec source must not be empty",
			}
		}
		if len(srcRaw) == format.HexSize() {
			if _, err := object.ParseID(format, srcRaw); err == nil {
				return Spec{}, &InvalidRefspecError{
					Raw:    raw,
					Mode:   mode,
					Field:  "source",
					Reason: "negative refspecs cannot match exact object IDs",
				}
			}
		}
		if !isValidRefspecName(srcRaw, isGlob) {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   mode,
				Field:  "source",
				Reason: "invalid negative refspec source name",
			}
		}
		out := Spec{
			mode:          mode,
			negative:      true,
			src:           srcRaw,
			dstKind:       DestOmitted,
			rawProvenance: raw,
		}
		if isGlob {
			out.srcKind = SourcePattern
			out.srcPat = splitSingleWildcard(srcRaw)
		} else {
			out.srcKind = SourceName
		}
		return out, nil
	}

	if mode == ModeFetch {
		out := Spec{
			mode:          ModeFetch,
			force:         force,
			rawProvenance: raw,
		}
		switch {
		case srcRaw == "":
			out.srcKind = SourceName
			out.src = "HEAD"
		case !isGlob && len(srcRaw) == format.HexSize():
			if id, err := object.ParseID(format, srcRaw); err == nil {
				if id.IsNull() {
					return Spec{}, &InvalidRefspecError{
						Raw:    raw,
						Mode:   ModeFetch,
						Field:  "source",
						Reason: "fetch SourceObjectID requires a non-null ID",
					}
				}
				out.srcKind = SourceObjectID
				out.srcID = id
				out.src = srcRaw
				break
			}
			if !isValidRefspecName(srcRaw, false) {
				return Spec{}, &InvalidRefspecError{
					Raw:    raw,
					Mode:   ModeFetch,
					Field:  "source",
					Reason: "invalid fetch source name",
				}
			}
			out.srcKind = SourceName
			out.src = srcRaw
		default:
			if !isValidRefspecName(srcRaw, isGlob) {
				return Spec{}, &InvalidRefspecError{
					Raw:    raw,
					Mode:   ModeFetch,
					Field:  "source",
					Reason: "invalid fetch source name",
				}
			}
			out.src = srcRaw
			if isGlob {
				out.srcKind = SourcePattern
				out.srcPat = splitSingleWildcard(srcRaw)
			} else {
				out.srcKind = SourceName
			}
		}

		if !hasRHS {
			out.dstKind = DestOmitted
		} else if dstRaw == "" {
			out.dstKind = DestEmpty
		} else {
			if !isValidRefspecName(dstRaw, isGlob) {
				return Spec{}, &InvalidRefspecError{
					Raw:    raw,
					Mode:   ModeFetch,
					Field:  "destination",
					Reason: "invalid fetch destination name",
				}
			}
			out.dst = dstRaw
			if isGlob {
				out.dstKind = DestPattern
				out.dstPat = splitSingleWildcard(dstRaw)
			} else {
				out.dstKind = DestName
			}
		}
		return out, nil
	}

	// ModePush.
	out := Spec{
		mode:          ModePush,
		force:         force,
		rawProvenance: raw,
	}
	if !hasRHS {
		if srcRaw == "" || !isValidRefspecName(srcRaw, isGlob) {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   ModePush,
				Field:  "source",
				Reason: "destination-less push refspec source must satisfy refspec-name syntax",
			}
		}
		out.src = srcRaw
		out.dstKind = DestOmitted
		if isGlob {
			out.srcKind = SourcePattern
			out.srcPat = splitSingleWildcard(srcRaw)
		} else {
			out.srcKind = SourceName
		}
		return out, nil
	}

	if dstRaw == "" {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   ModePush,
			Field:  "destination",
			Reason: "push refspec destination must not be empty",
		}
	}
	if !isValidRefspecName(dstRaw, isGlob) {
		return Spec{}, &InvalidRefspecError{
			Raw:    raw,
			Mode:   ModePush,
			Field:  "destination",
			Reason: "invalid push destination name",
		}
	}
	out.dst = dstRaw
	if isGlob {
		out.dstKind = DestPattern
		out.dstPat = splitSingleWildcard(dstRaw)
	} else {
		out.dstKind = DestName
	}

	switch {
	case srcRaw == "":
		if isGlob {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   ModePush,
				Field:  "destination",
				Reason: "cannot delete wildcard destination",
			}
		}
		out.srcKind = SourceDelete
	case isGlob:
		if !isValidRefspecName(srcRaw, true) {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   ModePush,
				Field:  "source",
				Reason: "invalid patterned push source",
			}
		}
		out.srcKind = SourcePattern
		out.src = srcRaw
		out.srcPat = splitSingleWildcard(srcRaw)
	case isValidRefspecName(srcRaw, false):
		out.srcKind = SourceName
		out.src = srcRaw
	default:
		if strings.ContainsAny(srcRaw, "\x00\r\n") {
			return Spec{}, &InvalidRefspecError{
				Raw:    raw,
				Mode:   ModePush,
				Field:  "source",
				Reason: "push revision expression contains NUL, CR, or LF",
			}
		}
		out.srcKind = SourceExpression
		out.src = srcRaw
	}
	return out, nil
}

// ParseAll parses a slice of refspec strings under `mode` and `format` in order.
func ParseAll(raws []string, mode Mode, format object.Format) ([]Spec, error) {
	if !mode.Valid() {
		return nil, &InvalidRefspecError{Mode: mode, Field: "mode", Reason: "mode must be ModeFetch or ModePush"}
	}
	if !format.Valid() {
		return nil, &InvalidRefspecError{Mode: mode, Field: "format", Reason: "format must be SHA1 or SHA256"}
	}
	out := make([]Spec, len(raws))
	for i, r := range raws {
		s, err := Parse(r, mode, format)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// DirectSpec configures programmatic refspec construction without text parsing,
// undergoing the exact same semantic validation as [Parse].
type DirectSpec struct {
	Mode            Mode
	Force           bool
	Negative        bool
	SourceKind      SourceKind
	Source          string
	SourceID        object.ID
	SourcePattern   WildcardPattern
	DestinationKind DestinationKind
	Destination     string
	DestPattern     WildcardPattern
}

// Construct validates `d` semantically and returns an immutable [Spec].
func Construct(d DirectSpec, format object.Format) (Spec, error) {
	if !d.Mode.Valid() {
		return Spec{}, &InvalidRefspecError{Mode: d.Mode, Field: "Mode", Reason: "mode must be ModeFetch or ModePush"}
	}
	if !format.Valid() {
		return Spec{}, &InvalidRefspecError{Mode: d.Mode, Field: "Format", Reason: "format must be SHA1 or SHA256"}
	}
	if d.Force && d.Negative {
		return Spec{}, &InvalidRefspecError{Mode: d.Mode, Field: "Force", Reason: "Force and Negative are mutually exclusive"}
	}
	if err := validateDirectVariantFields(d); err != nil {
		return Spec{}, err
	}

	if d.Negative {
		if d.DestinationKind != 0 && d.DestinationKind != DestOmitted {
			return Spec{}, &InvalidRefspecError{Mode: d.Mode, Field: "DestinationKind", Reason: "negative spec cannot carry a destination"}
		}
		switch d.SourceKind {
		case SourceName:
			src := d.Source
			if src == "@" {
				src = "HEAD"
			}
			if src == "" || !isValidRefspecName(src, false) {
				return Spec{}, &InvalidRefspecError{Raw: src, Mode: d.Mode, Field: "Source", Reason: "invalid negative source name"}
			}
			if len(src) == format.HexSize() {
				if _, err := object.ParseID(format, src); err == nil {
					return Spec{}, &InvalidRefspecError{Raw: src, Mode: d.Mode, Field: "Source", Reason: "negative refspecs cannot match exact object IDs"}
				}
			}
			return Spec{mode: d.Mode, negative: true, srcKind: SourceName, src: src, dstKind: DestOmitted}, nil
		case SourcePattern:
			patStr := d.SourcePattern.String()
			if !isValidRefspecName(patStr, true) {
				return Spec{}, &InvalidRefspecError{Raw: patStr, Mode: d.Mode, Field: "SourcePattern", Reason: "invalid negative wildcard pattern"}
			}
			return Spec{mode: d.Mode, negative: true, srcKind: SourcePattern, src: patStr, srcPat: d.SourcePattern, dstKind: DestOmitted}, nil
		default:
			return Spec{}, &InvalidRefspecError{Mode: d.Mode, Field: "SourceKind", Reason: "negative spec must use SourceName or SourcePattern"}
		}
	}

	if d.Mode == ModeFetch {
		out := Spec{mode: ModeFetch, force: d.Force}
		dstKind := d.DestinationKind
		if dstKind == 0 {
			dstKind = DestOmitted
		}
		switch d.SourceKind {
		case SourceName:
			src := d.Source
			if src == "" || src == "@" {
				src = "HEAD"
			}
			if len(src) == format.HexSize() {
				if _, err := object.ParseID(format, src); err == nil {
					return Spec{}, &InvalidRefspecError{Raw: src, Mode: ModeFetch, Field: "SourceKind", Reason: "exact full hex object ID on fetch must use SourceObjectID"}
				}
			}
			if !isValidRefspecName(src, false) {
				return Spec{}, &InvalidRefspecError{Raw: src, Mode: ModeFetch, Field: "Source", Reason: "invalid fetch source name"}
			}
			out.srcKind = SourceName
			out.src = src
		case SourceObjectID:
			if !d.SourceID.IsSet() || d.SourceID.IsNull() || d.SourceID.Format() != format {
				return Spec{}, &InvalidRefspecError{Mode: ModeFetch, Field: "SourceID", Reason: "SourceObjectID requires a non-null ID of matching format"}
			}
			out.srcKind = SourceObjectID
			out.srcID = d.SourceID
			out.src = d.SourceID.String()
		case SourcePattern:
			srcStr := d.SourcePattern.String()
			if !isValidRefspecName(srcStr, true) {
				return Spec{}, &InvalidRefspecError{Raw: srcStr, Mode: ModeFetch, Field: "SourcePattern", Reason: "invalid fetch source pattern"}
			}
			if dstKind != DestPattern {
				return Spec{}, &InvalidRefspecError{Raw: srcStr, Mode: ModeFetch, Field: "DestinationKind", Reason: "positive patterned fetch spec requires DestPattern"}
			}
			out.srcKind = SourcePattern
			out.src = srcStr
			out.srcPat = d.SourcePattern
		default:
			return Spec{}, &InvalidRefspecError{Mode: ModeFetch, Field: "SourceKind", Reason: "unsupported SourceKind for fetch"}
		}

		switch dstKind {
		case DestOmitted, DestEmpty:
			if out.srcKind == SourcePattern {
				return Spec{}, &InvalidRefspecError{Mode: ModeFetch, Field: "DestinationKind", Reason: "patterned fetch spec requires destination pattern"}
			}
			out.dstKind = dstKind
		case DestName:
			if out.srcKind == SourcePattern {
				return Spec{}, &InvalidRefspecError{Mode: ModeFetch, Field: "DestinationKind", Reason: "patterned fetch spec requires DestPattern"}
			}
			if !isValidRefspecName(d.Destination, false) {
				return Spec{}, &InvalidRefspecError{Raw: d.Destination, Mode: ModeFetch, Field: "Destination", Reason: "invalid fetch destination name"}
			}
			out.dstKind = DestName
			out.dst = d.Destination
		case DestPattern:
			if out.srcKind != SourcePattern {
				return Spec{}, &InvalidRefspecError{Mode: ModeFetch, Field: "DestinationKind", Reason: "DestPattern requires SourcePattern"}
			}
			dstStr := d.DestPattern.String()
			if !isValidRefspecName(dstStr, true) {
				return Spec{}, &InvalidRefspecError{Raw: dstStr, Mode: ModeFetch, Field: "DestPattern", Reason: "invalid fetch destination pattern"}
			}
			out.dstKind = DestPattern
			out.dst = dstStr
			out.dstPat = d.DestPattern
		default:
			return Spec{}, &InvalidRefspecError{Mode: ModeFetch, Field: "DestinationKind", Reason: "unknown DestinationKind"}
		}
		return out, nil
	}

	// ModePush.
	if d.SourceKind == SourceMatching {
		if d.DestinationKind != 0 && d.DestinationKind != DestEmpty {
			return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "DestinationKind", Reason: "SourceMatching cannot specify a destination"}
		}
		return Spec{mode: ModePush, force: d.Force, srcKind: SourceMatching, dstKind: DestEmpty}, nil
	}

	out := Spec{mode: ModePush, force: d.Force}
	dstKind := d.DestinationKind
	if dstKind == 0 {
		dstKind = DestOmitted
	}

	switch d.SourceKind {
	case SourceName:
		src := d.Source
		if src == "@" {
			src = "HEAD"
		}
		if src == "" || !isValidRefspecName(src, false) {
			return Spec{}, &InvalidRefspecError{Raw: src, Mode: ModePush, Field: "Source", Reason: "invalid push source name"}
		}
		out.srcKind = SourceName
		out.src = src
	case SourceObjectID:
		if !d.SourceID.IsSet() || d.SourceID.IsNull() || d.SourceID.Format() != format {
			return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "SourceID", Reason: "SourceObjectID requires a non-null ID of matching format"}
		}
		if dstKind != DestName {
			return Spec{}, &InvalidRefspecError{Raw: d.SourceID.String(), Mode: ModePush, Field: "DestinationKind", Reason: "object ID push source requires explicit DestName"}
		}
		out.srcKind = SourceObjectID
		out.srcID = d.SourceID
		out.src = d.SourceID.String()
	case SourceExpression:
		if d.Source == "" || strings.ContainsAny(d.Source, "*\x00\r\n") {
			return Spec{}, &InvalidRefspecError{Raw: d.Source, Mode: ModePush, Field: "Source", Reason: "invalid push source expression"}
		}
		if d.Source == "@" || isValidRefspecName(d.Source, false) {
			return Spec{}, &InvalidRefspecError{Raw: d.Source, Mode: ModePush, Field: "SourceKind", Reason: "refspec-name push source must use SourceName"}
		}
		if (!d.Force && (strings.HasPrefix(d.Source, "+") || strings.HasPrefix(d.Source, "^"))) ||
			(d.Force && strings.HasPrefix(d.Source, "^")) {
			return Spec{}, &InvalidRefspecError{Raw: d.Source, Mode: ModePush, Field: "Source", Reason: "push source expression has unrepresentable '+' or '^' prefix"}
		}
		if dstKind != DestName {
			return Spec{}, &InvalidRefspecError{Raw: d.Source, Mode: ModePush, Field: "DestinationKind", Reason: "expression push source requires explicit DestName"}
		}
		out.srcKind = SourceExpression
		out.src = d.Source
	case SourceDelete:
		if dstKind != DestName {
			return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "DestinationKind", Reason: "push deletion requires explicit DestName"}
		}
		out.srcKind = SourceDelete
	case SourcePattern:
		srcStr := d.SourcePattern.String()
		if !isValidRefspecName(srcStr, true) {
			return Spec{}, &InvalidRefspecError{Raw: srcStr, Mode: ModePush, Field: "SourcePattern", Reason: "invalid push source pattern"}
		}
		if dstKind != DestOmitted && dstKind != DestPattern {
			return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "DestinationKind", Reason: "patterned push spec requires DestOmitted or DestPattern"}
		}
		out.srcKind = SourcePattern
		out.src = srcStr
		out.srcPat = d.SourcePattern
	default:
		return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "SourceKind", Reason: "unsupported SourceKind for push"}
	}

	switch dstKind {
	case DestOmitted:
		out.dstKind = DestOmitted
	case DestName:
		if out.srcKind == SourcePattern {
			return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "DestinationKind", Reason: "patterned push spec requires DestPattern"}
		}
		if !isValidRefspecName(d.Destination, false) {
			return Spec{}, &InvalidRefspecError{Raw: d.Destination, Mode: ModePush, Field: "Destination", Reason: "invalid push destination name"}
		}
		out.dstKind = DestName
		out.dst = d.Destination
	case DestPattern:
		if out.srcKind != SourcePattern {
			return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "DestinationKind", Reason: "DestPattern requires SourcePattern"}
		}
		dstStr := d.DestPattern.String()
		if !isValidRefspecName(dstStr, true) {
			return Spec{}, &InvalidRefspecError{Raw: dstStr, Mode: ModePush, Field: "DestPattern", Reason: "invalid push destination pattern"}
		}
		out.dstKind = DestPattern
		out.dst = dstStr
		out.dstPat = d.DestPattern
	default:
		return Spec{}, &InvalidRefspecError{Mode: ModePush, Field: "DestinationKind", Reason: "explicit empty destination is invalid on push"}
	}
	return out, nil
}

func validateDirectVariantFields(d DirectSpec) error {
	if d.SourceKind != SourceName && d.SourceKind != SourceExpression && d.Source != "" {
		return &InvalidRefspecError{Raw: d.Source, Mode: d.Mode, Field: "Source", Reason: "Source must be empty for the selected SourceKind"}
	}
	if d.SourceKind != SourceObjectID && d.SourceID.IsSet() {
		return &InvalidRefspecError{Mode: d.Mode, Field: "SourceID", Reason: "SourceID must be unset unless SourceKind is SourceObjectID"}
	}
	if d.SourceKind != SourcePattern && d.SourcePattern != (WildcardPattern{}) {
		return &InvalidRefspecError{Mode: d.Mode, Field: "SourcePattern", Reason: "SourcePattern must be zero unless SourceKind is SourcePattern"}
	}
	if d.DestinationKind != DestName && d.Destination != "" {
		return &InvalidRefspecError{Raw: d.Destination, Mode: d.Mode, Field: "Destination", Reason: "Destination must be empty unless DestinationKind is DestName"}
	}
	if d.DestinationKind != DestPattern && d.DestPattern != (WildcardPattern{}) {
		return &InvalidRefspecError{Mode: d.Mode, Field: "DestPattern", Reason: "DestPattern must be zero unless DestinationKind is DestPattern"}
	}
	return nil
}

func isValidRefspecName(raw string, allowSingleWildcard bool) bool {
	if raw == "" {
		return false
	}
	if allowSingleWildcard {
		if strings.Count(raw, "*") != 1 {
			return false
		}
		replaced := strings.Replace(raw, "*", "x", 1)
		return refpolicy.IsValidNativeRefSyntax(replaced, true)
	}
	return refpolicy.IsValidNativeRefSyntax(raw, true)
}

func splitSingleWildcard(s string) WildcardPattern {
	idx := strings.IndexByte(s, '*')
	if idx < 0 {
		return WildcardPattern{Prefix: s}
	}
	return WildcardPattern{
		Prefix: s[:idx],
		Suffix: s[idx+1:],
	}
}
