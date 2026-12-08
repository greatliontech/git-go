package filter

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
)

// AutoCRLFMode configures fallback line-ending selection when path attributes
// leave text conversion unresolved.
type AutoCRLFMode uint8

const (
	// AutoCRLFFalse leaves unresolved paths unconverted.
	AutoCRLFFalse AutoCRLFMode = 0
	// AutoCRLFTrue selects automatic text classification with CRLF output.
	AutoCRLFTrue AutoCRLFMode = 1
	// AutoCRLFInput selects automatic text classification with LF output.
	AutoCRLFInput AutoCRLFMode = 2
)

// Valid reports whether m is a defined [AutoCRLFMode].
func (m AutoCRLFMode) Valid() bool {
	return m <= AutoCRLFInput
}

// String returns the canonical name of m.
func (m AutoCRLFMode) String() string {
	switch m {
	case AutoCRLFFalse:
		return "false"
	case AutoCRLFTrue:
		return "true"
	case AutoCRLFInput:
		return "input"
	default:
		return fmt.Sprintf("AutoCRLFMode(%d)", uint8(m))
	}
}

// EOLStyle selects the outbound line-ending representation.
type EOLStyle uint8

const (
	// EOLUnset represents no explicit output line-ending choice.
	EOLUnset EOLStyle = 0
	// EOLLF selects LF line endings.
	EOLLF EOLStyle = 1
	// EOLCRLF selects CRLF line endings.
	EOLCRLF EOLStyle = 2
	// EOLNative delegates output selection to EOLOptions.Native.
	EOLNative EOLStyle = 3
)

// Valid reports whether s is [EOLLF], [EOLCRLF], or [EOLNative].
func (s EOLStyle) Valid() bool {
	return s >= EOLLF && s <= EOLNative
}

// String returns the canonical name of s.
func (s EOLStyle) String() string {
	switch s {
	case EOLUnset:
		return "unset"
	case EOLLF:
		return "lf"
	case EOLCRLF:
		return "crlf"
	case EOLNative:
		return "native"
	default:
		return fmt.Sprintf("EOLStyle(%d)", uint8(s))
	}
}

// SafetyMode configures inbound line-ending reversibility checking.
type SafetyMode uint8

const (
	// SafetyOff disables line-ending loss checking.
	SafetyOff SafetyMode = 0
	// SafetyReport records any loss finding in Result without failing conversion.
	SafetyReport SafetyMode = 1
	// SafetyReject fails conversion with ErrIrreversibleEOL on any loss finding.
	SafetyReject SafetyMode = 2
)

// Valid reports whether m is a defined [SafetyMode].
func (m SafetyMode) Valid() bool {
	return m <= SafetyReject
}

// String returns the canonical name of m.
func (m SafetyMode) String() string {
	switch m {
	case SafetyOff:
		return "off"
	case SafetyReport:
		return "report"
	case SafetyReject:
		return "reject"
	default:
		return fmt.Sprintf("SafetyMode(%d)", uint8(m))
	}
}

// EOLOptions holds pure typed line-ending conversion options.
//
// Zero-value fields default to AutoCRLFFalse, EOLLF (via EOLUnset on Output),
// and SafetyOff. When Output is EOLNative, Native must be EOLLF or EOLCRLF.
type EOLOptions struct {
	AutoCRLF AutoCRLFMode
	Output   EOLStyle
	Native   EOLStyle
	Safety   SafetyMode
}

// DefaultEOLOptions returns core default line-ending options: AutoCRLFFalse,
// EOLLF output, and SafetyOff.
func DefaultEOLOptions() EOLOptions {
	return EOLOptions{
		AutoCRLF: AutoCRLFFalse,
		Output:   EOLLF,
		Safety:   SafetyOff,
	}
}

// ValidateEOLOptions validates opts and resolves the effective default output
// style ([EOLLF] or [EOLCRLF]).
func ValidateEOLOptions(opts EOLOptions, path string, dir worktree.FilterDirection) (EOLStyle, error) {
	if !opts.AutoCRLF.Valid() {
		return EOLUnset, &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "AutoCRLF",
			Value:     opts.AutoCRLF.String(),
			Reason:    "autocrlf mode must be false, true, or input",
		}
	}
	if opts.Output != EOLUnset && !opts.Output.Valid() {
		return EOLUnset, &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "Output",
			Value:     opts.Output.String(),
			Reason:    "output line-ending style must be unset, lf, crlf, or native",
		}
	}
	if opts.Native != EOLUnset && opts.Native != EOLLF && opts.Native != EOLCRLF {
		return EOLUnset, &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "Native",
			Value:     opts.Native.String(),
			Reason:    "native line-ending style must be unset, lf, or crlf",
		}
	}
	if !opts.Safety.Valid() {
		return EOLUnset, &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "Safety",
			Value:     opts.Safety.String(),
			Reason:    "safety mode must be off, report, or reject",
		}
	}

	effective := opts.Output
	if effective == EOLUnset {
		effective = EOLLF
	}
	if effective == EOLNative {
		if opts.Native != EOLLF && opts.Native != EOLCRLF {
			return EOLUnset, &InvalidOptionsError{
				Path:      path,
				Direction: dir,
				Option:    "Native",
				Value:     opts.Native.String(),
				Reason:    "native line-ending style must be lf or crlf when Output is native",
			}
		}
		effective = opts.Native
	}
	return effective, nil
}

// TextMode classifies whether line-ending conversion is disabled, forced, or
// gated by automatic binary detection.
type TextMode uint8

const (
	// TextUnresolved indicates no text decision has been selected yet.
	TextUnresolved TextMode = 0
	// TextDisabled disables line-ending conversion (-text).
	TextDisabled TextMode = 1
	// TextForced enables unconditional text line-ending conversion.
	TextForced TextMode = 2
	// TextAuto enables text line-ending conversion subject to binary statistics.
	TextAuto TextMode = 3
)

// Valid reports whether m is a defined [TextMode].
func (m TextMode) Valid() bool {
	return m <= TextAuto
}

// String returns the canonical name of m.
func (m TextMode) String() string {
	switch m {
	case TextUnresolved:
		return "unresolved"
	case TextDisabled:
		return "disabled"
	case TextForced:
		return "forced"
	case TextAuto:
		return "auto"
	default:
		return fmt.Sprintf("TextMode(%d)", uint8(m))
	}
}

// EOLAction holds the resolved text classification mode and output line-ending
// style for a path. When Text is [TextForced] or [TextAuto], Output is always
// [EOLLF] or [EOLCRLF].
type EOLAction struct {
	Text   TextMode
	Output EOLStyle
}

func parseTextState(st attr.State) (TextMode, EOLStyle) {
	switch st.Mode() {
	case attr.Set:
		return TextForced, EOLUnset
	case attr.Unset:
		return TextDisabled, EOLUnset
	case attr.Value:
		switch st.Value() {
		case "auto":
			return TextAuto, EOLUnset
		case "input":
			return TextForced, EOLLF
		default:
			return TextUnresolved, EOLUnset
		}
	default:
		return TextUnresolved, EOLUnset
	}
}

func parseEOLState(st attr.State) EOLStyle {
	if st.Mode() != attr.Value {
		return EOLUnset
	}
	switch st.Value() {
	case "lf":
		return EOLLF
	case "crlf":
		return EOLCRLF
	default:
		return EOLUnset
	}
}

// SelectEOL resolves the effective [EOLAction] from evaluated `text`, `crlf`,
// and `eol` attributes and [EOLOptions].
func SelectEOL(
	textAttr, crlfAttr, eolAttr attr.State,
	opts EOLOptions,
	path string,
	dir worktree.FilterDirection,
) (EOLAction, error) {
	defaultOut, err := ValidateEOLOptions(opts, path, dir)
	if err != nil {
		return EOLAction{}, err
	}

	mode, outStyle := parseTextState(textAttr)
	if mode == TextUnresolved {
		mode, outStyle = parseTextState(crlfAttr)
	}

	if mode != TextDisabled {
		if explicitEOL := parseEOLState(eolAttr); explicitEOL == EOLLF || explicitEOL == EOLCRLF {
			if mode == TextAuto {
				outStyle = explicitEOL
			} else {
				mode = TextForced
				outStyle = explicitEOL
			}
		}
	}

	fallbackOut := defaultOut
	switch opts.AutoCRLF {
	case AutoCRLFTrue:
		fallbackOut = EOLCRLF
	case AutoCRLFInput:
		fallbackOut = EOLLF
	}

	switch mode {
	case TextDisabled:
		return EOLAction{Text: TextDisabled, Output: EOLUnset}, nil
	case TextUnresolved:
		switch opts.AutoCRLF {
		case AutoCRLFTrue:
			return EOLAction{Text: TextAuto, Output: EOLCRLF}, nil
		case AutoCRLFInput:
			return EOLAction{Text: TextAuto, Output: EOLLF}, nil
		default:
			return EOLAction{Text: TextDisabled, Output: EOLUnset}, nil
		}
	case TextForced, TextAuto:
		if outStyle == EOLUnset {
			outStyle = fallbackOut
		}
		return EOLAction{Text: mode, Output: outStyle}, nil
	default:
		return EOLAction{Text: TextDisabled, Output: EOLUnset}, nil
	}
}

// TextStats holds whole-content byte statistics used by automatic text/binary
// classification and line-ending reversibility checks.
type TextStats struct {
	CRLF         int64
	LoneCR       int64
	LoneLF       int64
	NUL          int64
	Printable    int64
	NonPrintable int64
}

// IsBinary reports whether automatic classification treats s as binary content.
func (s TextStats) IsBinary() bool {
	return s.NUL > 0 || s.LoneCR > 0 || s.NonPrintable > s.Printable/128
}

// ScanTextStats scans data and returns its [TextStats].
func ScanTextStats(data []byte) TextStats {
	// A single trailing DOS EOF marker (SUB, 0x1a) is excluded from
	// non-printable counts without altering line-ending or NUL totals.
	scan := data
	if len(scan) > 0 && scan[len(scan)-1] == 0x1a {
		scan = scan[:len(scan)-1]
	}

	var stats TextStats
	for i := 0; i < len(scan); i++ {
		switch b := scan[i]; b {
		case '\r':
			if i+1 < len(scan) && scan[i+1] == '\n' {
				stats.CRLF++
				i++
			} else {
				stats.LoneCR++
			}
		case '\n':
			stats.LoneLF++
		case 0:
			stats.NUL++
			stats.NonPrintable++
		case '\b', '\t', '\f', 0x1b:
			stats.Printable++
		default:
			if b < 0x20 || b == 0x7f {
				stats.NonPrintable++
			} else {
				stats.Printable++
			}
		}
	}
	return stats
}

// LossKind classifies line-ending reversibility findings.
type LossKind uint8

const (
	// LossNone indicates no line-ending class was lost.
	LossNone LossKind = 0
	// LossCRLF indicates CRLF line endings would not be restored outbound.
	LossCRLF LossKind = 1
	// LossLoneLF indicates lone LF line endings would be replaced by CRLF outbound.
	LossLoneLF LossKind = 2
)

// Valid reports whether k is a defined [LossKind].
func (k LossKind) Valid() bool {
	return k <= LossLoneLF
}

// String returns the canonical name of k.
func (k LossKind) String() string {
	switch k {
	case LossNone:
		return "none"
	case LossCRLF:
		return "crlf"
	case LossLoneLF:
		return "lone-lf"
	default:
		return fmt.Sprintf("LossKind(%d)", uint8(k))
	}
}

// SafetyFinding records the input/simulated-output statistics and loss
// classification of an inbound line-ending safety check.
type SafetyFinding struct {
	Path   string
	Output EOLStyle
	Loss   LossKind
	Before TextStats
	After  TextStats
}

func validateEOLAction(action EOLAction, path string, dir worktree.FilterDirection) error {
	if !action.Text.Valid() || action.Text == TextUnresolved {
		return &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "EOLAction.Text",
			Value:     action.Text.String(),
			Reason:    "resolved text mode must be disabled, forced, or auto",
		}
	}
	switch action.Text {
	case TextForced, TextAuto:
		if action.Output != EOLLF && action.Output != EOLCRLF {
			return &InvalidOptionsError{
				Path:      path,
				Direction: dir,
				Option:    "EOLAction.Output",
				Value:     action.Output.String(),
				Reason:    "enabled text conversion requires lf or crlf output style",
			}
		}
	case TextDisabled:
		if action.Output != EOLUnset && action.Output != EOLLF && action.Output != EOLCRLF {
			return &InvalidOptionsError{
				Path:      path,
				Direction: dir,
				Option:    "EOLAction.Output",
				Value:     action.Output.String(),
				Reason:    "invalid output style on disabled text action",
			}
		}
	}
	return nil
}

func hasRecordedNonBinaryCRLF(recorded []byte) bool {
	if len(recorded) == 0 || !bytes.Contains(recorded, []byte{'\r'}) {
		return false
	}
	stats := ScanTextStats(recorded)
	return !stats.IsBinary() && stats.CRLF > 0
}

func willConvertLFToCRLF(stats TextStats, action EOLAction) bool {
	if action.Output != EOLCRLF || stats.LoneLF == 0 {
		return false
	}
	if action.Text == TextAuto {
		if stats.CRLF > 0 || stats.IsBinary() {
			return false
		}
	}
	return true
}

// NormalizeInboundEOL applies inbound CRLF-to-LF normalization, recorded-CRLF
// preservation (when recorded is non-nil), renormalization, and requested
// line-ending safety checks.
func NormalizeInboundEOL(
	data []byte,
	action EOLAction,
	safety SafetyMode,
	renormalize bool,
	recorded []byte,
	path string,
) ([]byte, SafetyFinding, error) {
	if err := validateEOLAction(action, path, worktree.FilterClean); err != nil {
		return nil, SafetyFinding{}, err
	}
	if !safety.Valid() {
		return nil, SafetyFinding{}, &InvalidOptionsError{
			Path:      path,
			Direction: worktree.FilterClean,
			Option:    "Safety",
			Value:     safety.String(),
			Reason:    "safety mode must be off, report, or reject",
		}
	}

	if action.Text == TextDisabled || len(data) == 0 {
		return slices.Clone(data), SafetyFinding{
			Path:   path,
			Output: action.Output,
			Loss:   LossNone,
		}, nil
	}

	before := ScanTextStats(data)
	convertCRLF := before.CRLF > 0

	if action.Text == TextAuto {
		if before.IsBinary() {
			return slices.Clone(data), SafetyFinding{
				Path:   path,
				Output: action.Output,
				Loss:   LossNone,
				Before: before,
				After:  before,
			}, nil
		}
		if !renormalize && recorded != nil && hasRecordedNonBinaryCRLF(recorded) {
			convertCRLF = false
		}
	}

	finding := SafetyFinding{
		Path:   path,
		Output: action.Output,
		Loss:   LossNone,
		Before: before,
		After:  before,
	}

	if safety != SafetyOff {
		after := before
		if convertCRLF {
			after.LoneLF += after.CRLF
			after.CRLF = 0
		}
		if willConvertLFToCRLF(after, action) {
			after.CRLF += after.LoneLF
			after.LoneLF = 0
		}
		loss := LossNone
		if before.CRLF > 0 && after.CRLF == 0 {
			loss = LossCRLF
		} else if before.LoneLF > 0 && after.LoneLF == 0 {
			loss = LossLoneLF
		}
		finding = SafetyFinding{
			Path:   path,
			Output: action.Output,
			Loss:   loss,
			Before: before,
			After:  after,
		}
		if loss != LossNone && safety == SafetyReject {
			return nil, finding, &IrreversibleEOLError{
				Path:      path,
				Direction: worktree.FilterClean,
				Finding:   finding,
			}
		}
	}

	if !convertCRLF {
		return slices.Clone(data), finding, nil
	}

	out := make([]byte, 0, len(data)-int(before.CRLF))
	for i := 0; i < len(data); i++ {
		if data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			out = append(out, '\n')
			i++
			continue
		}
		out = append(out, data[i])
	}
	return out, finding, nil
}

// ExpandOutboundEOL applies outbound LF-to-CRLF line-ending expansion according
// to action.
func ExpandOutboundEOL(data []byte, action EOLAction, path string) ([]byte, error) {
	if err := validateEOLAction(action, path, worktree.FilterSmudge); err != nil {
		return nil, err
	}
	if action.Text == TextDisabled || action.Output != EOLCRLF || len(data) == 0 {
		return slices.Clone(data), nil
	}

	stats := ScanTextStats(data)
	if !willConvertLFToCRLF(stats, action) {
		return slices.Clone(data), nil
	}

	out := make([]byte, 0, len(data)+int(stats.LoneLF))
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' && (i == 0 || data[i-1] != '\r') {
			out = append(out, '\r', '\n')
			continue
		}
		out = append(out, data[i])
	}
	return out, nil
}
