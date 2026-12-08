package repo

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
)

// FormatNumberedMode selects how `format.numbered` numbers generated patch
// subjects.
type FormatNumberedMode uint8

const (
	// FormatNumberedUnnumbered omits `[PATCH n/m]` numbering even on multi-patch series.
	FormatNumberedUnnumbered FormatNumberedMode = 0
	// FormatNumberedAuto numbers subjects only when a series has more than one patch.
	FormatNumberedAuto FormatNumberedMode = 1
	// FormatNumberedAlways numbers subjects even for a single patch (`[PATCH 1/1]`).
	FormatNumberedAlways FormatNumberedMode = 2
)

// Valid reports whether m is a defined [FormatNumberedMode].
func (m FormatNumberedMode) Valid() bool {
	return m <= FormatNumberedAlways
}

// FormatThreadMode selects `format.thread` message threading style.
type FormatThreadMode uint8

const (
	// FormatThreadNone disables `In-Reply-To` / `References` threading.
	FormatThreadNone FormatThreadMode = 0
	// FormatThreadShallow makes patches 2..N reply to the root/first message.
	FormatThreadShallow FormatThreadMode = 1
	// FormatThreadDeep makes each patch reply to the immediately preceding patch.
	FormatThreadDeep FormatThreadMode = 2
)

// Valid reports whether m is a defined [FormatThreadMode].
func (m FormatThreadMode) Valid() bool {
	return m <= FormatThreadDeep
}

// FormatAutoBaseMode selects `format.useAutoBase` behavior.
type FormatAutoBaseMode uint8

const (
	// FormatAutoBaseNever disables automatic `base-commit` calculation.
	FormatAutoBaseNever FormatAutoBaseMode = 0
	// FormatAutoBaseAlways enables automatic `base-commit` calculation and fails if unavailable.
	FormatAutoBaseAlways FormatAutoBaseMode = 1
	// FormatAutoBaseWhenAble enables automatic `base-commit` calculation when uniquely resolvable.
	FormatAutoBaseWhenAble FormatAutoBaseMode = 2
)

// Valid reports whether m is a defined [FormatAutoBaseMode].
func (m FormatAutoBaseMode) Valid() bool {
	return m <= FormatAutoBaseWhenAble
}

// SignatureLoader loads explicit signature file contents for
// `format.signatureFile` without implicit ambient filesystem access.
type SignatureLoader interface {
	LoadSignatureFile(ctx context.Context, path string) ([]byte, error)
}

// SignatureLoaderFunc adapts an ordinary function to [SignatureLoader].
type SignatureLoaderFunc func(ctx context.Context, path string) ([]byte, error)

// LoadSignatureFile invokes f(ctx, path).
func (f SignatureLoaderFunc) LoadSignatureFile(ctx context.Context, path string) ([]byte, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in SignatureLoaderFunc.LoadSignatureFile is misuse")
	}
	if f == nil {
		return nil, &config.ConversionError{
			Type:   "SignatureLoader",
			Detail: "nil SignatureLoaderFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f(ctx, path)
}

// FormatPatchConfig holds the typed `format.*` configuration values translated
// by [TranslateFormatPatchConfig].
type FormatPatchConfig struct {
	ExtraHeaders       []string
	To                 []string
	Cc                 []string
	SubjectPrefix      string
	Suffix             string
	Numbered           FormatNumberedMode
	Thread             FormatThreadMode
	Attach             bool
	AttachBoundary     string
	Signature          string
	SignatureFile      string
	FilenameMaxLength  int
	From               string
	FromCommitter      bool
	ForceInBodyFrom    bool
	EncodeEmailHeaders bool
	ShowNotes          bool
	NoteRefs           []string
	SignOff            bool
	UseAutoBase        FormatAutoBaseMode
	OutputDirectory    string
}

// DefaultFormatPatchConfig returns standard `format-patch` configuration
// defaults (`SubjectPrefix: "PATCH"`, `Suffix: ".patch"`,
// `Numbered: FormatNumberedAuto`, `FilenameMaxLength: 64`,
// `EncodeEmailHeaders: true`).
func DefaultFormatPatchConfig() FormatPatchConfig {
	return FormatPatchConfig{
		SubjectPrefix:      "PATCH",
		Suffix:             ".patch",
		Numbered:           FormatNumberedAuto,
		FilenameMaxLength:  64,
		EncodeEmailHeaders: true,
	}
}

// FormatAttachOverride specifies an explicit caller `--attach` / `--no-attach`
// override in [FormatPatchConfigInput].
type FormatAttachOverride struct {
	Enabled  bool
	Boundary string
}

// FormatFromOverride specifies an explicit caller `--from` / `--no-from`
// override in [FormatPatchConfigInput].
type FormatFromOverride struct {
	UseCommitter bool
	Author       string
}

// FormatNotesOverride specifies an explicit caller `--notes` / `--no-notes`
// override in [FormatPatchConfigInput].
type FormatNotesOverride struct {
	Show bool
	Refs []string
}

// FormatPatchConfigInput supplies optional caller overrides, committer
// `Name <email>` formatting for `format.from=true`, and an optional
// [SignatureLoader] for `format.signatureFile`.
type FormatPatchConfigInput struct {
	CommitterFrom      string
	SignatureLoader    SignatureLoader
	ExtraHeaders       opt.Val[[]string]
	To                 opt.Val[[]string]
	Cc                 opt.Val[[]string]
	SubjectPrefix      opt.Val[string]
	Suffix             opt.Val[string]
	Numbered           opt.Val[FormatNumberedMode]
	Thread             opt.Val[FormatThreadMode]
	Attach             opt.Val[FormatAttachOverride]
	Signature          opt.Val[string]
	SignatureFile      opt.Val[string]
	FilenameMaxLength  opt.Val[int]
	From               opt.Val[FormatFromOverride]
	ForceInBodyFrom    opt.Toggle
	EncodeEmailHeaders opt.Toggle
	Notes              opt.Val[FormatNotesOverride]
	SignOff            opt.Toggle
	UseAutoBase        opt.Val[FormatAutoBaseMode]
	OutputDirectory    opt.Val[string]
}

// DefaultFormatPatchConfigInput returns zero-initialized
// [FormatPatchConfigInput].
func DefaultFormatPatchConfigInput() FormatPatchConfigInput {
	return FormatPatchConfigInput{}
}

// TranslateFormatPatchConfig translates `format.headers`, `format.to`,
// `format.cc`, `format.subjectPrefix`, `format.suffix`, `format.numbered`,
// `format.thread`, `format.attach`, `format.signature`, `format.signatureFile`,
// `format.filenameMaxLength`, `format.from`, `format.forceInBodyFrom`,
// `format.encodeEmailHeaders`, `format.notes`, `format.signOff`,
// `format.useAutoBase`, and `format.outputDirectory` with native precedence and
// explicit caller overrides.
func TranslateFormatPatchConfig(
	ctx context.Context,
	view *config.View,
	input FormatPatchConfigInput,
) (FormatPatchConfig, error) {
	if ctx == nil {
		panic("config/repo: nil context.Context in TranslateFormatPatchConfig is misuse")
	}
	if fn, ok := input.SignatureLoader.(SignatureLoaderFunc); ok && fn == nil {
		return FormatPatchConfig{}, &config.ConversionError{
			Type:   "SignatureLoader",
			Detail: "nil SignatureLoaderFunc",
		}
	}
	for _, fld := range [...]struct {
		name string
		val  opt.Toggle
	}{
		{"ForceInBodyFrom", input.ForceInBodyFrom},
		{"EncodeEmailHeaders", input.EncodeEmailHeaders},
		{"SignOff", input.SignOff},
	} {
		if !fld.val.Valid() {
			return FormatPatchConfig{}, &config.ConversionError{
				Type:   fld.name,
				Value:  fld.val.String(),
				Detail: fmt.Sprintf("invalid %s toggle override %v", fld.name, fld.val),
			}
		}
	}
	if num, ok := input.Numbered.Get(); ok && !num.Valid() {
		return FormatPatchConfig{}, &config.ConversionError{
			Type:   "Numbered",
			Value:  fmt.Sprint(num),
			Detail: fmt.Sprintf("invalid Numbered override %v", num),
		}
	}
	if thr, ok := input.Thread.Get(); ok && !thr.Valid() {
		return FormatPatchConfig{}, &config.ConversionError{
			Type:   "Thread",
			Value:  fmt.Sprint(thr),
			Detail: fmt.Sprintf("invalid Thread override %v", thr),
		}
	}
	if uab, ok := input.UseAutoBase.Get(); ok && !uab.Valid() {
		return FormatPatchConfig{}, &config.ConversionError{
			Type:   "UseAutoBase",
			Value:  fmt.Sprint(uab),
			Detail: fmt.Sprintf("invalid UseAutoBase override %v", uab),
		}
	}
	if err := ctx.Err(); err != nil {
		return FormatPatchConfig{}, err
	}

	out := DefaultFormatPatchConfig()

	var cfgExtra []string
	var cfgTo []string
	var cfgCc []string
	var cfgNoteRefs []string
	cfgShowNotes := false
	hasCfgNotes := false
	var cfgSig *string
	var cfgSigFile *string
	var cfgSigFileOrigin config.Origin

	if view != nil {
		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "format" || entry.Key.Subsection() != "" {
				continue
			}
			switch entry.Key.Name() {
			case "headers":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				trimmed := strings.TrimRight(val, "\n")
				lower := strings.ToLower(trimmed)
				switch {
				case strings.HasPrefix(lower, "to: "):
					cfgTo = append(cfgTo, trimmed[4:])
				case strings.HasPrefix(lower, "cc: "):
					cfgCc = append(cfgCc, trimmed[4:])
				default:
					cfgExtra = append(cfgExtra, trimmed)
				}

			case "to":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				cfgTo = append(cfgTo, val)

			case "cc":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				cfgCc = append(cfgCc, val)

			case "subjectprefix":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.SubjectPrefix = val

			case "suffix":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.Suffix = val

			case "numbered":
				if !entry.Valueless {
					val, sErr := entry.StringValue()
					if sErr == nil && strings.EqualFold(val, "auto") {
						out.Numbered = FormatNumberedAuto
						continue
					}
				}
				b, err := entry.Bool()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if b {
					out.Numbered = FormatNumberedAlways
				} else {
					out.Numbered = FormatNumberedUnnumbered
				}

			case "thread":
				if !entry.Valueless {
					val, sErr := entry.StringValue()
					if sErr == nil {
						if strings.EqualFold(val, "deep") {
							out.Thread = FormatThreadDeep
							continue
						}
						if strings.EqualFold(val, "shallow") {
							out.Thread = FormatThreadShallow
							continue
						}
					}
				}
				b, err := entry.Bool()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if b {
					out.Thread = FormatThreadShallow
				} else {
					out.Thread = FormatThreadNone
				}

			case "attach":
				if entry.Valueless {
					out.Attach = true
					out.AttachBoundary = ""
					continue
				}
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if val == "" {
					out.Attach = false
					out.AttachBoundary = ""
				} else {
					out.Attach = true
					out.AttachBoundary = val
				}

			case "signature":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				vCopy := val
				cfgSig = &vCopy

			case "signaturefile":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if val == "" {
					return FormatPatchConfig{}, &config.ConversionError{
						Key:    entry.Key,
						Type:   "pathname",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: "format.signatureFile must not be empty",
					}
				}
				vCopy := val
				cfgSigFile = &vCopy
				cfgSigFileOrigin = entry.Origin

			case "filenamemaxlength":
				v, err := entry.Int64()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if v < 0 {
					return FormatPatchConfig{}, &config.ConversionError{
						Key:    entry.Key,
						Type:   "format.filenameMaxLength",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: fmt.Sprintf("format.filenameMaxLength %d must be non-negative", v),
					}
				}
				out.FilenameMaxLength = int(v)

			case "from":
				if entry.Valueless {
					out.FromCommitter = true
					out.From = input.CommitterFrom
					continue
				}
				if b, bErr := entry.Bool(); bErr == nil {
					if b {
						out.FromCommitter = true
						out.From = input.CommitterFrom
					} else {
						out.FromCommitter = false
						out.From = ""
					}
					continue
				}
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.FromCommitter = false
				out.From = val

			case "forceinbodyfrom":
				b, err := entry.Bool()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.ForceInBodyFrom = b

			case "encodeemailheaders":
				b, err := entry.Bool()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.EncodeEmailHeaders = b

			case "notes":
				hasCfgNotes = true
				if entry.Valueless {
					cfgShowNotes = true
					continue
				}
				if b, bErr := entry.Bool(); bErr == nil {
					if b {
						cfgShowNotes = true
					} else {
						cfgShowNotes = false
						cfgNoteRefs = nil
					}
					continue
				}
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if strings.TrimSpace(val) == "" {
					return FormatPatchConfig{}, &config.ConversionError{
						Key:    entry.Key,
						Type:   "format.notes",
						Value:  entry.Value,
						Origin: entry.Origin,
						Detail: "empty format.notes reference spelling",
					}
				}
				cfgShowNotes = true
				cfgNoteRefs = append(cfgNoteRefs, expandFormatNotesSpelling(val))

			case "signoff":
				b, err := entry.Bool()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.SignOff = b

			case "useautobase":
				if !entry.Valueless {
					val, sErr := entry.StringValue()
					if sErr == nil && strings.EqualFold(val, "whenAble") {
						out.UseAutoBase = FormatAutoBaseWhenAble
						continue
					}
				}
				b, err := entry.Bool()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				if b {
					out.UseAutoBase = FormatAutoBaseAlways
				} else {
					out.UseAutoBase = FormatAutoBaseNever
				}

			case "outputdirectory":
				val, err := entry.StringValue()
				if err != nil {
					return FormatPatchConfig{}, err
				}
				out.OutputDirectory = val
			}
		}
	}

	if ov, ok := input.ExtraHeaders.Get(); ok {
		out.ExtraHeaders = slices.Clone(ov)
	} else {
		out.ExtraHeaders = cfgExtra
	}
	if ov, ok := input.To.Get(); ok {
		out.To = slices.Clone(ov)
	} else {
		out.To = cfgTo
	}
	if ov, ok := input.Cc.Get(); ok {
		out.Cc = slices.Clone(ov)
	} else {
		out.Cc = cfgCc
	}
	if ov, ok := input.SubjectPrefix.Get(); ok {
		out.SubjectPrefix = ov
	}
	if ov, ok := input.Suffix.Get(); ok {
		out.Suffix = ov
	}
	if ov, ok := input.Numbered.Get(); ok {
		out.Numbered = ov
	}
	if ov, ok := input.Thread.Get(); ok {
		out.Thread = ov
	}
	if ov, ok := input.Attach.Get(); ok {
		out.Attach = ov.Enabled
		if ov.Enabled {
			out.AttachBoundary = ov.Boundary
		} else {
			out.AttachBoundary = ""
		}
	}
	if ov, ok := input.FilenameMaxLength.Get(); ok {
		out.FilenameMaxLength = ov
	}
	if ov, ok := input.From.Get(); ok {
		out.FromCommitter = ov.UseCommitter
		if ov.UseCommitter {
			out.From = input.CommitterFrom
		} else {
			out.From = ov.Author
		}
	}
	if ov, ok := input.ForceInBodyFrom.Get(); ok {
		out.ForceInBodyFrom = ov
	}
	if ov, ok := input.EncodeEmailHeaders.Get(); ok {
		out.EncodeEmailHeaders = ov
	}
	if ov, ok := input.Notes.Get(); ok {
		out.ShowNotes = ov.Show
		if ov.Show {
			out.NoteRefs = slices.Clone(ov.Refs)
		} else {
			out.NoteRefs = nil
		}
	} else if hasCfgNotes {
		out.ShowNotes = cfgShowNotes
		out.NoteRefs = cfgNoteRefs
	}
	if ov, ok := input.SignOff.Get(); ok {
		out.SignOff = ov
	}
	if ov, ok := input.UseAutoBase.Get(); ok {
		out.UseAutoBase = ov
	}
	if ov, ok := input.OutputDirectory.Get(); ok {
		out.OutputDirectory = ov
	}

	// Native signature precedence: 1. Explicit Signature (`--signature` /
	// `--no-signature`) 2. Explicit SignatureFile (`--signature-file`) 3.
	// `format.signature` 4. `format.signatureFile` 5. Default empty string
	switch {
	case input.Signature.IsSet():
		sig, _ := input.Signature.Get()
		out.Signature = sig
	case input.SignatureFile.IsSet():
		sigFile, _ := input.SignatureFile.Get()
		out.SignatureFile = sigFile
		if sigFile != "" {
			if input.SignatureLoader == nil {
				return FormatPatchConfig{}, &config.ConversionError{
					Type:   "SignatureFile",
					Value:  sigFile,
					Detail: fmt.Sprintf("SignatureLoader is required to load SignatureFile %q", sigFile),
				}
			}
			sigBytes, lErr := input.SignatureLoader.LoadSignatureFile(ctx, sigFile)
			if lErr != nil {
				return FormatPatchConfig{}, lErr
			}
			out.Signature = string(sigBytes)
		}
	case cfgSig != nil:
		out.Signature = *cfgSig
	case cfgSigFile != nil:
		out.SignatureFile = *cfgSigFile
		if input.SignatureLoader == nil {
			return FormatPatchConfig{}, &config.ConversionError{
				Key:    config.MustNewKey("format", "", "signatureFile"),
				Type:   "format.signatureFile",
				Value:  *cfgSigFile,
				Origin: cfgSigFileOrigin,
				Detail: fmt.Sprintf("SignatureLoader is required to load format.signatureFile %q", *cfgSigFile),
			}
		}
		sigBytes, lErr := input.SignatureLoader.LoadSignatureFile(ctx, *cfgSigFile)
		if lErr != nil {
			return FormatPatchConfig{}, lErr
		}
		out.Signature = string(sigBytes)
	}

	return out, nil
}

func expandFormatNotesSpelling(raw string) string {
	switch {
	case strings.HasPrefix(raw, "refs/notes/"):
		return raw
	case strings.HasPrefix(raw, "notes/"):
		return "refs/" + raw
	default:
		return "refs/notes/" + raw
	}
}

// QuotedCRAction selects how `mailinfo.quotedCR` handles CRLF produced by
// base64 or quoted-printable transfer decoding.
type QuotedCRAction uint8

const (
	// QuotedCRNowarn (the plain zero value) retains decoded CR without warning.
	QuotedCRNowarn QuotedCRAction = 0
	// QuotedCRWarn (the explicit default) retains decoded CR and reports a warning fact.
	QuotedCRWarn QuotedCRAction = 1
	// QuotedCRStrip strips decoded trailing CR from CRLF lines.
	QuotedCRStrip QuotedCRAction = 2
)

// Valid reports whether a is a defined [QuotedCRAction].
func (a QuotedCRAction) Valid() bool {
	return a <= QuotedCRStrip
}

// String returns the canonical Git name of a.
func (a QuotedCRAction) String() string {
	switch a {
	case QuotedCRNowarn:
		return "nowarn"
	case QuotedCRWarn:
		return "warn"
	case QuotedCRStrip:
		return "strip"
	default:
		return fmt.Sprintf("QuotedCRAction(%d)", uint8(a))
	}
}

// ParseQuotedCRAction parses `"nowarn"`, `"warn"`, or `"strip"` into a
// [QuotedCRAction].
func ParseQuotedCRAction(raw string) (QuotedCRAction, bool) {
	switch raw {
	case "nowarn":
		return QuotedCRNowarn, true
	case "warn":
		return QuotedCRWarn, true
	case "strip":
		return QuotedCRStrip, true
	default:
		return QuotedCRNowarn, false
	}
}

// MailInfoConfig holds resolved `mailinfo.scissors`, `mailinfo.quotedCR`, and
// `i18n.commitEncoding` values, where empty `OutputEncoding` skips metadata
// charset recoding.
type MailInfoConfig struct {
	Scissors       bool
	QuotedCR       QuotedCRAction
	OutputEncoding string
}

// DefaultMailInfoConfig returns standard mail-reading defaults
// (`QuotedCR: QuotedCRWarn`, `OutputEncoding: "UTF-8"`).
func DefaultMailInfoConfig() MailInfoConfig {
	return MailInfoConfig{
		QuotedCR:       QuotedCRWarn,
		OutputEncoding: "UTF-8",
	}
}

// MailInfoConfigInput supplies optional caller overrides for
// [TranslateMailInfoConfig].
type MailInfoConfigInput struct {
	DisableRecode  bool
	Scissors       opt.Toggle
	QuotedCR       opt.Val[QuotedCRAction]
	OutputEncoding opt.Val[string]
}

// DefaultMailInfoConfigInput returns zero-initialized [MailInfoConfigInput].
func DefaultMailInfoConfigInput() MailInfoConfigInput {
	return MailInfoConfigInput{}
}

// TranslateMailInfoConfig translates `mailinfo.scissors`, `mailinfo.quotedCR`,
// and `i18n.commitEncoding` from view with explicit-option precedence.
func TranslateMailInfoConfig(view *config.View, input MailInfoConfigInput) (MailInfoConfig, error) {
	if !input.Scissors.Valid() {
		return MailInfoConfig{}, &config.ConversionError{
			Type:   "Scissors",
			Value:  input.Scissors.String(),
			Detail: fmt.Sprintf("invalid Scissors toggle override %v", input.Scissors),
		}
	}
	if qcr, ok := input.QuotedCR.Get(); ok && !qcr.Valid() {
		return MailInfoConfig{}, &config.ConversionError{
			Type:   "QuotedCR",
			Value:  fmt.Sprint(qcr),
			Detail: fmt.Sprintf("invalid QuotedCR override %v", qcr),
		}
	}

	out := DefaultMailInfoConfig()
	if input.DisableRecode {
		out.OutputEncoding = ""
	}
	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("mailinfo", "", "scissors"), config.SelectAllValues()); err != nil {
			return MailInfoConfig{}, err
		} else if ok {
			b, bErr := entry.Bool()
			if bErr != nil {
				return MailInfoConfig{}, bErr
			}
			out.Scissors = b
		}

		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("mailinfo", "", "quotedCR"), config.SelectAllValues()); err != nil {
			return MailInfoConfig{}, err
		} else if ok {
			val, sErr := entry.StringValue()
			if sErr != nil {
				return MailInfoConfig{}, sErr
			}
			act, valid := ParseQuotedCRAction(val)
			if !valid {
				return MailInfoConfig{}, &config.ConversionError{
					Key:    entry.Key,
					Type:   "mailinfo.quotedCR",
					Value:  entry.Value,
					Origin: entry.Origin,
					Detail: fmt.Sprintf("bad action %q for mailinfo.quotedCR", val),
				}
			}
			out.QuotedCR = act
		}

		if !input.DisableRecode {
			if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("i18n", "", "commitEncoding"), config.SelectAllValues()); err != nil {
				return MailInfoConfig{}, err
			} else if ok {
				val, sErr := entry.StringValue()
				if sErr != nil {
					return MailInfoConfig{}, sErr
				}
				if strings.TrimSpace(val) != "" {
					out.OutputEncoding = strings.TrimSpace(val)
				}
			}
		}
	}

	if v, ok := input.Scissors.Get(); ok {
		out.Scissors = v
	}
	if v, ok := input.QuotedCR.Get(); ok {
		out.QuotedCR = v
	}
	if !input.DisableRecode {
		if v, ok := input.OutputEncoding.Get(); ok {
			out.OutputEncoding = v
		}
	}

	return out, nil
}
