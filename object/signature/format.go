package signature

import (
	"slices"
	"strings"

	"github.com/greatliontech/git-go/object"
)

// ArmorBlock defines a matching line-initial opening marker prefix and exact
// closing marker line for an ASCII-armored signature envelope.
type ArmorBlock struct {
	OpenMarker  string
	CloseMarker string
}

// Format describes an armored cryptographic signature envelope grammar.
// Callers may construct custom formats via [NewArmorFormat] or implement Format
// directly alongside the built-in [OpenPGP], [X509], and [SSH] formats.
type Format interface {
	Name() string
	ArmorBlocks() []ArmorBlock
}

type armorFormat struct {
	name   string
	blocks []ArmorBlock
}

func (f *armorFormat) Name() string              { return f.name }
func (f *armorFormat) ArmorBlocks() []ArmorBlock { return slices.Clone(f.blocks) }
func (f *armorFormat) String() string            { return f.name }

func validateFormatSpec(name string, blocks []ArmorBlock) error {
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return &InvalidFormatError{Format: name, Detail: "format name must be non-empty without NUL, CR, or LF"}
	}
	if len(blocks) == 0 {
		return &InvalidFormatError{Format: name, Detail: "format must declare at least one armor block"}
	}
	for _, b := range blocks {
		if b.OpenMarker == "" || strings.ContainsAny(b.OpenMarker, "\x00\r\n") {
			return &InvalidFormatError{Format: name, Detail: "opening marker must be non-empty without NUL, CR, or LF"}
		}
		if b.CloseMarker == "" || strings.ContainsAny(b.CloseMarker, "\x00\r\n") {
			return &InvalidFormatError{Format: name, Detail: "closing marker must be non-empty without NUL, CR, or LF"}
		}
	}
	return nil
}

// NewArmorFormat constructs an immutable [Format] for name and blocks.
func NewArmorFormat(name string, blocks ...ArmorBlock) (Format, error) {
	if err := validateFormatSpec(name, blocks); err != nil {
		return nil, err
	}
	return &armorFormat{name: name, blocks: slices.Clone(blocks)}, nil
}

// MustNewArmorFormat is like [NewArmorFormat] but panics on invalid inputs.
func MustNewArmorFormat(name string, blocks ...ArmorBlock) Format {
	f, err := NewArmorFormat(name, blocks...)
	if err != nil {
		panic(err.Error())
	}
	return f
}

// BuiltInFormat identifies one of Git's standard built-in ASCII-armored
// signature formats ([OpenPGP], [X509], [SSH]) and implements [Format].
type BuiltInFormat uint8

const (
	// OpenPGP is the standard Git OpenPGP ASCII-armored signature format.
	OpenPGP BuiltInFormat = iota + 1
	// X509 is the standard Git X.509 CMS ASCII-armored signature format.
	X509
	// SSH is the standard Git SSH ASCII-armored signature format.
	SSH
)

// Name returns the canonical lowercase format name ("openpgp", "x509", or "ssh").
func (f BuiltInFormat) Name() string {
	switch f {
	case OpenPGP:
		return "openpgp"
	case X509:
		return "x509"
	case SSH:
		return "ssh"
	default:
		return ""
	}
}

// String returns f.Name().
func (f BuiltInFormat) String() string { return f.Name() }

// ArmorBlocks returns a fresh slice of the armor marker pairs for f.
func (f BuiltInFormat) ArmorBlocks() []ArmorBlock {
	switch f {
	case OpenPGP:
		return []ArmorBlock{
			{OpenMarker: "-----BEGIN PGP SIGNATURE-----", CloseMarker: "-----END PGP SIGNATURE-----"},
			{OpenMarker: "-----BEGIN PGP MESSAGE-----", CloseMarker: "-----END PGP MESSAGE-----"},
		}
	case X509:
		return []ArmorBlock{
			{OpenMarker: "-----BEGIN SIGNED MESSAGE-----", CloseMarker: "-----END SIGNED MESSAGE-----"},
		}
	case SSH:
		return []ArmorBlock{
			{OpenMarker: "-----BEGIN SSH SIGNATURE-----", CloseMarker: "-----END SSH SIGNATURE-----"},
		}
	default:
		return nil
	}
}

// DefaultFormats returns a fresh slice of the default Git signature formats
// ([OpenPGP], [X509], [SSH]).
func DefaultFormats() []Format {
	return []Format{OpenPGP, X509, SSH}
}

type armorMarkerSpec struct {
	openMarker  string
	closeMarker string
	format      Format
}

var defaultArmorSpecs = []armorMarkerSpec{
	{openMarker: "-----BEGIN PGP SIGNATURE-----", closeMarker: "-----END PGP SIGNATURE-----", format: OpenPGP},
	{openMarker: "-----BEGIN PGP MESSAGE-----", closeMarker: "-----END PGP MESSAGE-----", format: OpenPGP},
	{openMarker: "-----BEGIN SIGNED MESSAGE-----", closeMarker: "-----END SIGNED MESSAGE-----", format: X509},
	{openMarker: "-----BEGIN SSH SIGNATURE-----", closeMarker: "-----END SSH SIGNATURE-----", format: SSH},
}

func resolveArmorSpecs(formats []Format) ([]armorMarkerSpec, error) {
	if len(formats) == 0 {
		return defaultArmorSpecs, nil
	}
	var specs []armorMarkerSpec
	for _, f := range formats {
		if f == nil {
			panic(panicNilFormat)
		}
		if af, ok := f.(*armorFormat); ok && af != nil {
			for _, b := range af.blocks {
				specs = append(specs, armorMarkerSpec{openMarker: b.OpenMarker, closeMarker: b.CloseMarker, format: f})
			}
			continue
		}
		name := f.Name()
		blocks := f.ArmorBlocks()
		if err := validateFormatSpec(name, blocks); err != nil {
			return nil, err
		}
		for _, b := range blocks {
			specs = append(specs, armorMarkerSpec{openMarker: b.OpenMarker, closeMarker: b.CloseMarker, format: f})
		}
	}
	return specs, nil
}

// ValidateFormats validates formats (defaulting to [DefaultFormats] when empty),
// panicking if any element is nil and returning [*InvalidFormatError] if any
// format name or armor block is invalid.
func ValidateFormats(formats ...Format) error {
	_, err := resolveArmorSpecs(formats)
	return err
}

func resolveArmorSpecsLenient(formats []Format) []armorMarkerSpec {
	if len(formats) == 0 {
		return defaultArmorSpecs
	}
	var specs []armorMarkerSpec
	for _, f := range formats {
		if f == nil {
			panic(panicNilFormat)
		}
		blocks := f.ArmorBlocks()
		if validateFormatSpec(f.Name(), blocks) != nil {
			continue
		}
		for _, b := range blocks {
			specs = append(specs, armorMarkerSpec{openMarker: b.OpenMarker, closeMarker: b.CloseMarker, format: f})
		}
	}
	return specs
}

func matchOpeningMarker(line string, specs []armorMarkerSpec) (armorMarkerSpec, bool) {
	for _, m := range specs {
		if strings.HasPrefix(line, m.openMarker) {
			return m, true
		}
	}
	return armorMarkerSpec{}, false
}

// DetectFormat detects the [Format] from the opening marker at the start of sig
// against formats (defaulting to [DefaultFormats] when empty).
func DetectFormat(sig []byte, formats ...Format) (Format, bool) {
	specs := resolveArmorSpecsLenient(formats)
	firstLine, _, _ := strings.Cut(string(sig), "\n")
	m, ok := matchOpeningMarker(strings.TrimSuffix(firstLine, "\r"), specs)
	if !ok {
		return nil, false
	}
	return m.format, true
}

// HasMarkerPrefix reports whether line begins with a recognized signature
// opening marker in formats (defaulting to [DefaultFormats] when empty).
func HasMarkerPrefix(line string, formats ...Format) bool {
	specs := resolveArmorSpecsLenient(formats)
	_, ok := matchOpeningMarker(line, specs)
	return ok
}

// FindTagBoundary locates the byte offset of the last line-initial signature
// opening marker in data against formats (defaulting to [DefaultFormats] when empty).
func FindTagBoundary(data string, formats ...Format) (int, bool) {
	specs := resolveArmorSpecsLenient(formats)
	offsets := findAllMarkerLineOffsets(data, 0, specs)
	if len(offsets) == 0 {
		return 0, false
	}
	return offsets[len(offsets)-1], true
}

func isSignatureHeaderName(name string) bool {
	return name == headerNameGPGSig || name == headerNameGPGSigS2
}

// HeaderName returns the Git header field name for signatures of format
// ("gpgsig" or "gpgsig-sha256").
func HeaderName(format object.Format) string {
	if format == object.SHA256 {
		return headerNameGPGSigS2
	}
	return headerNameGPGSig
}

// FoldHeader formats a trailing-LF-terminated signature block as a folded Git
// commit or tag wire header line using [object.FormatHeader].
func FoldHeader(headerName, sig string) string {
	return object.FormatHeader(headerName, strings.TrimSuffix(sig, "\n"))
}
