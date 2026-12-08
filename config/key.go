package config

import "strings"

// SectionKey identifies a configuration section and optional subsection.
type SectionKey struct {
	section       string
	subsection    string
	hasSubsection bool
}

// NewSection constructs a validated SectionKey from a section name and optional
// subsection. When subsection is empty, HasSubsection is false; use
// NewSectionWithEmptySubsection to construct [section ""].
func NewSection(section, subsection string) (SectionKey, error) {
	return newSection(section, subsection, subsection != "")
}

// NewSectionWithEmptySubsection constructs a validated SectionKey representing
// [section ""] (an explicit empty subsection).
func NewSectionWithEmptySubsection(section string) (SectionKey, error) {
	return newSection(section, "", true)
}

func formatSectionErrorInput(section, subsection string, hasSubsection bool) string {
	if hasSubsection {
		return section + "." + subsection
	}
	return section
}

func newSection(section, subsection string, hasSubsection bool) (SectionKey, error) {
	canonSec, ok := CanonicalizeSectionName(section)
	if !ok {
		return SectionKey{}, &InvalidKeyError{
			Input:     formatSectionErrorInput(section, subsection, hasSubsection),
			IsSection: true,
			Reason:    "section must be non-empty ASCII alphanumeric or '-'",
		}
	}
	if !isValidSubsection(subsection) {
		return SectionKey{}, &InvalidKeyError{
			Input:     formatSectionErrorInput(section, subsection, hasSubsection),
			IsSection: true,
			Reason:    "subsection must not contain newline or NUL byte",
		}
	}
	if !hasSubsection {
		subsection = ""
	}
	return SectionKey{
		section:       canonSec,
		subsection:    subsection,
		hasSubsection: hasSubsection,
	}, nil
}

// MustNewSection is like NewSection but panics if the section or subsection is invalid.
func MustNewSection(section, subsection string) SectionKey {
	sk, err := NewSection(section, subsection)
	if err != nil {
		panic(err)
	}
	return sk
}

// ParseSection parses a "section" or "section.subsection" string into a
// validated SectionKey.
func ParseSection(raw string) (SectionKey, error) {
	if raw == "" {
		return SectionKey{}, &InvalidKeyError{
			Input:     raw,
			IsSection: true,
			Reason:    "empty section name",
		}
	}
	dot := strings.IndexByte(raw, '.')
	if dot < 0 {
		return newSection(raw, "", false)
	}
	return newSection(raw[:dot], raw[dot+1:], true)
}

// Section returns the lowercase canonical section name.
func (s SectionKey) Section() string { return s.section }

// Subsection returns the exact-byte subsection name.
func (s SectionKey) Subsection() string { return s.subsection }

// HasSubsection reports whether the section carries a subsection (including an
// explicit empty subsection [section ""]).
func (s SectionKey) HasSubsection() bool { return s.hasSubsection }

// IsZero reports whether s is the zero SectionKey.
func (s SectionKey) IsZero() bool {
	return s.section == "" && s.subsection == "" && !s.hasSubsection
}

// Validate checks that s is a well-formed SectionKey and returns its canonical form.
func (s SectionKey) Validate() (SectionKey, error) {
	return newSection(s.section, s.subsection, s.hasSubsection || s.subsection != "")
}

// Equal reports whether s and other name the same section and subsection
func (s SectionKey) Equal(other SectionKey) bool {
	sHas := s.hasSubsection || s.subsection != ""
	oHas := other.hasSubsection || other.subsection != ""
	if sHas != oHas || s.subsection != other.subsection {
		return false
	}
	return equalFoldASCII(s.section, other.section)
}

// String returns the canonical "section" or "section.subsection" string.
func (s SectionKey) String() string {
	sec := toLowerASCIIString(s.section)
	if s.hasSubsection || s.subsection != "" {
		return sec + "." + s.subsection
	}
	return sec
}

// Key identifies a configuration variable by section, optional subsection, and
// variable name.
type Key struct {
	section       string
	subsection    string
	hasSubsection bool
	name          string
}

// NewKey constructs a validated Key directly from section, optional subsection,
// and variable name without dotted-key parsing. When subsection is empty,
// HasSubsection is false; use NewKeyWithEmptySubsection to construct [section
// ""] variable keys.
func NewKey(section, subsection, name string) (Key, error) {
	return newKey(section, subsection, subsection != "", name)
}

// NewKeyWithEmptySubsection constructs a validated Key under [section ""] (an
// explicit empty subsection).
func NewKeyWithEmptySubsection(section, name string) (Key, error) {
	return newKey(section, "", true, name)
}

func formatKeyErrorInput(section, subsection string, hasSubsection bool, name string) string {
	if hasSubsection {
		return section + "." + subsection + "." + name
	}
	return section + "." + name
}

func newKey(section, subsection string, hasSubsection bool, name string) (Key, error) {
	canonSec, ok := CanonicalizeSectionName(section)
	if !ok {
		return Key{}, &InvalidKeyError{
			Input:  formatKeyErrorInput(section, subsection, hasSubsection, name),
			Reason: "section must be non-empty ASCII alphanumeric or '-'",
		}
	}
	if !isValidSubsection(subsection) {
		return Key{}, &InvalidKeyError{
			Input:  formatKeyErrorInput(section, subsection, hasSubsection, name),
			Reason: "subsection must not contain newline or NUL byte",
		}
	}
	canonName, ok := CanonicalizeVariableName(name)
	if !ok {
		return Key{}, &InvalidKeyError{
			Input:  formatKeyErrorInput(section, subsection, hasSubsection, name),
			Reason: "variable name must start with an ASCII letter followed by ASCII alphanumeric or '-'",
		}
	}
	if !hasSubsection {
		subsection = ""
	}
	return Key{
		section:       canonSec,
		subsection:    subsection,
		hasSubsection: hasSubsection,
		name:          canonName,
	}, nil
}

// MustNewKey is like NewKey but panics if any component is invalid.
func MustNewKey(section, subsection, name string) Key {
	k, err := NewKey(section, subsection, name)
	if err != nil {
		panic(err)
	}
	return k
}

// ParseKey parses a dotted key string ("section.name" or
// "section.subsection.name") into a validated Key.
func ParseKey(raw string) (Key, error) {
	lastDot := strings.LastIndexByte(raw, '.')
	if lastDot <= 0 {
		return Key{}, &InvalidKeyError{
			Input:  raw,
			Reason: "key does not contain a section",
		}
	}
	if lastDot == len(raw)-1 {
		return Key{}, &InvalidKeyError{
			Input:  raw,
			Reason: "key does not contain variable name",
		}
	}
	firstDot := strings.IndexByte(raw, '.')
	section := raw[:firstDot]
	name := raw[lastDot+1:]
	if firstDot == lastDot {
		return newKey(section, "", false, name)
	}
	subsection := raw[firstDot+1 : lastDot]
	return newKey(section, subsection, true, name)
}

// MustParseKey is like ParseKey but panics if raw is invalid.
func MustParseKey(raw string) Key {
	k, err := ParseKey(raw)
	if err != nil {
		panic(err)
	}
	return k
}

// Section returns the lowercase canonical section name.
func (k Key) Section() string { return k.section }

// Subsection returns the exact-byte subsection name.
func (k Key) Subsection() string { return k.subsection }

// HasSubsection reports whether k carries a subsection (including an explicit
// empty subsection "section..name").
func (k Key) HasSubsection() bool { return k.hasSubsection }

// Name returns the lowercase canonical variable name.
func (k Key) Name() string { return k.name }

// SectionKey returns the SectionKey portion of k.
func (k Key) SectionKey() SectionKey {
	return SectionKey{
		section:       k.section,
		subsection:    k.subsection,
		hasSubsection: k.hasSubsection,
	}
}

// IsZero reports whether k is the zero Key.
func (k Key) IsZero() bool {
	return k.section == "" && k.subsection == "" && !k.hasSubsection && k.name == ""
}

// Validate checks that k is a well-formed Key and returns its canonical form.
func (k Key) Validate() (Key, error) {
	return newKey(k.section, k.subsection, k.hasSubsection || k.subsection != "", k.name)
}

// Equal reports whether k and other are equal (case-insensitive ASCII section
// and variable name, exact-byte subsection).
func (k Key) Equal(other Key) bool {
	kHas := k.hasSubsection || k.subsection != ""
	oHas := other.hasSubsection || other.subsection != ""
	if kHas != oHas || k.subsection != other.subsection {
		return false
	}
	return equalFoldASCII(k.section, other.section) && equalFoldASCII(k.name, other.name)
}

// String returns the canonical dotted key representation ("section.name" or
// "section.subsection.name") with section and variable in lowercase ASCII and
// subsection bytes preserved verbatim.
func (k Key) String() string {
	sec := toLowerASCIIString(k.section)
	name := toLowerASCIIString(k.name)
	if k.hasSubsection || k.subsection != "" {
		return sec + "." + k.subsection + "." + name
	}
	return sec + "." + name
}

// IsProtectedKey reports whether k is one of the four protected settings that
// must only be honored from system and global scopes:
//   - safe.directory
//   - safe.bareRepository
//   - uploadpack.packObjectsHook
//   - init.templateDir
func IsProtectedKey(k Key) bool {
	if k.HasSubsection() || k.Subsection() != "" {
		return false
	}
	sec := toLowerASCIIString(k.Section())
	name := toLowerASCIIString(k.Name())
	switch sec {
	case "safe":
		return name == "directory" || name == "barerepository"
	case "uploadpack":
		return name == "packobjectshook"
	case "init":
		return name == "templatedir"
	default:
		return false
	}
}

// CanonicalizeSectionName validates s as a non-empty configuration section name
// consisting of ASCII letters, digits, or '-', returning its lowercase ASCII
// canonical form and true when valid.
func CanonicalizeSectionName(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	hasUpper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !IsKeyChar(c) {
			return "", false
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return s, true
	}
	return toLowerASCIIString(s), true
}

// CanonicalizeVariableName validates s as a configuration variable name
// starting with an ASCII letter followed by ASCII letters, digits, or '-',
// returning its lowercase ASCII canonical form and true when valid.
func CanonicalizeVariableName(s string) (string, bool) {
	if s == "" || !IsASCIILetter(s[0]) {
		return "", false
	}
	hasUpper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !IsKeyChar(c) {
			return "", false
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return s, true
	}
	return toLowerASCIIString(s), true
}

func isValidSubsection(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' || s[i] == 0 {
			return false
		}
	}
	return true
}

// IsASCIILetter reports whether c is an ASCII letter ('a'..'z' or 'A'..'Z').
func IsASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// IsKeyChar reports whether c is a valid configuration section or variable name
// byte: an ASCII letter, ASCII digit, or '-'.
func IsKeyChar(c byte) bool {
	return IsASCIILetter(c) || isASCIIDigit(c) || c == '-'
}

func toLowerASCIIString(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if b == nil {
				b = []byte(s)
			}
			b[i] = c + ('a' - 'A')
		}
	}
	if b == nil {
		return s
	}
	return string(b)
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca := a[i]
		cb := b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
