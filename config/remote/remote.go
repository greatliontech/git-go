package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/objpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
)

// DefaultFetchUnpackLimit is the standard compatibility threshold (100 entries)
// below which incoming fetch packs unpack loose objects rather than publishing
// an indexed pack directly.
const DefaultFetchUnpackLimit = 100

// CredentialsInURLMode classifies `transfer.credentialsInUrl`.
type CredentialsInURLMode uint8

const (
	// CredentialsInURLAllow permits inline credentials in remote URLs silently.
	CredentialsInURLAllow CredentialsInURLMode = iota
	// CredentialsInURLWarn permits inline credentials in remote URLs while emitting a warning.
	CredentialsInURLWarn
	// CredentialsInURLDie rejects inline credentials in remote URLs with an error.
	CredentialsInURLDie
)

// Valid reports whether m is a defined [CredentialsInURLMode].
func (m CredentialsInURLMode) Valid() bool {
	return m <= CredentialsInURLDie
}

// String returns `"allow"`, `"warn"`, or `"die"`.
func (m CredentialsInURLMode) String() string {
	switch m {
	case CredentialsInURLAllow:
		return "allow"
	case CredentialsInURLWarn:
		return "warn"
	case CredentialsInURLDie:
		return "die"
	default:
		return fmt.Sprintf("CredentialsInURLMode(%d)", m)
	}
}

// FollowRemoteHEADPolicy carries the resolved [settings.FollowRemoteHeadMode]
// together with any exempted branch from `warn-if-not-<branch>`.
type FollowRemoteHEADPolicy struct {
	Mode               settings.FollowRemoteHeadMode
	WarnExemptedBranch string
}

// PushSignMode classifies `push.gpgSign` (`false`, `true`, or `if-asked`).
type PushSignMode uint8

const (
	// PushSignFalse disables cryptographic push certificate signing.
	PushSignFalse PushSignMode = iota
	// PushSignTrue requires cryptographic push certificate signing.
	PushSignTrue
	// PushSignIfAsked signs a push certificate only when advertised by the server.
	PushSignIfAsked
)

// Valid reports whether m is a defined [PushSignMode].
func (m PushSignMode) Valid() bool {
	return m <= PushSignIfAsked
}

// String returns `"false"`, `"true"`, or `"if-asked"`.
func (m PushSignMode) String() string {
	switch m {
	case PushSignFalse:
		return "false"
	case PushSignTrue:
		return "true"
	case PushSignIfAsked:
		return "if-asked"
	default:
		return fmt.Sprintf("PushSignMode(%d)", m)
	}
}

// URL carries one resolved fetch or push URL together with its original
// pre-rewrite spelling, configuration [config.Origin], and indirect
// [urlpolicy.Origin] provenance.
type URL struct {
	Raw          string
	Effective    string
	ConfigOrigin config.Origin
	URLOrigin    urlpolicy.Origin
}

// Config is the immutable pure typed Go representation of a configured,
// legacy-file, or anonymous remote translated by [ResolveOperand] or
// [TranslateRemotes].
type Config struct {
	Name                  string
	Source                settings.OperandSourceKind
	FetchURLs             []URL
	PushURLs              []URL
	FetchSpecs            []refspec.Spec
	PushSpecs             []refspec.Spec
	TagMode               settings.TagFollowMode
	HasTagMode            bool
	Prune                 bool
	HasPrune              bool
	PruneTags             bool
	HasPruneTags          bool
	Promisor              bool
	PartialCloneFilter    string
	HasPartialCloneFilter bool
	Mirror                bool
	ServerOptions         []string
	NegotiationRestrict   []string
	NegotiationInclude    []string
	SkipFetchAll          bool
	FollowRemoteHEAD      FollowRemoteHEADPolicy
	HasFollowRemoteHEAD   bool
	VCS                   string
	Proxy                 string
	HasProxy              bool
	ProxyAuthMethod       string
	HasProxyAuthMethod    bool
	AdvertisedAs          string
	Token                 string
	UploadPackProgram     string
	ReceivePackProgram    string
}

// EffectiveFetchURL returns the first fetch URL when present.
func (r Config) EffectiveFetchURL() (URL, bool) {
	if len(r.FetchURLs) == 0 {
		return URL{}, false
	}
	return r.FetchURLs[0], true
}

// EffectivePushURLs returns explicit push URLs when present, otherwise all
// fetch URLs.
func (r Config) EffectivePushURLs() []URL {
	if len(r.PushURLs) > 0 {
		return slices.Clone(r.PushURLs)
	}
	return slices.Clone(r.FetchURLs)
}

// EffectiveAddressForCarrier applies `remote.<name>.vcs` (`git-remote-<vcs>::`)
// unless the URL already carries an explicit `<helper>::` prefix.
func (r Config) EffectiveAddressForCarrier(u URL) string {
	eff := u.Effective
	if r.VCS == "" || hasExplicitHelperPrefix(eff) {
		return eff
	}
	return r.VCS + "::" + eff
}

func hasExplicitHelperPrefix(addr string) bool {
	idx := strings.Index(addr, "::")
	if idx <= 0 {
		return false
	}
	prefix := addr[:idx]
	return !strings.ContainsAny(prefix, "/\\@:")
}

// ResolveOptions configures [ResolveOperand] and [TranslateRemotes]
// using plain scalar fields paired with [DefaultResolveOptions].
type ResolveOptions struct {
	Format        object.Format
	GitDir        string
	CommonDir     string
	LegacyTree    filetree.Reader
	HasRepository bool
	DefaultBranch string
	Events        transport.EventSink
}

// DefaultResolveOptions returns standard [ResolveOptions] with
// `Format: object.SHA1`.
func DefaultResolveOptions() ResolveOptions {
	return ResolveOptions{
		Format: object.SHA1,
	}
}

func collectURLRewrites(view *config.View) (insteadOf, pushInsteadOf []config.URLRewriteRule, err error) {
	if view == nil {
		return nil, nil, nil
	}
	insteadOf, pushInsteadOf, err = config.TranslateURLRewrites(*view)
	if err != nil {
		var convErr *config.ConversionError
		if errors.As(err, &convErr) && convErr != nil {
			return nil, nil, wrapConversionErr(convErr.Key.String(), convErr.Value, convErr.Origin, convErr.Error(), convErr)
		}
		return nil, nil, err
	}
	return insteadOf, pushInsteadOf, nil
}

// ParseCredentialsInURL resolves `transfer.credentialsInUrl` from view (`allow`
// by default, `warn`, or `die`; any other value fails as
// [*InvalidConfigError]).
func ParseCredentialsInURL(view *config.View) (CredentialsInURLMode, error) {
	if view == nil {
		return CredentialsInURLAllow, nil
	}
	entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("transfer", "", "credentialsInUrl"), config.SelectAllValues())
	if err != nil {
		return 0, err
	}
	if !ok {
		return CredentialsInURLAllow, nil
	}
	raw, vErr := entry.StringValue()
	if vErr != nil {
		return 0, wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, vErr.Error(), vErr)
	}
	switch raw {
	case "allow":
		return CredentialsInURLAllow, nil
	case "warn":
		return CredentialsInURLWarn, nil
	case "die":
		return CredentialsInURLDie, nil
	default:
		return 0, &InvalidConfigError{
			Key:    entry.Key.String(),
			Value:  raw,
			Origin: entry.Origin,
			Reason: fmt.Sprintf("unknown transfer.credentialsInUrl value %q (want allow, warn, or die)", raw),
		}
	}
}

func checkFetchURLCredentials(rawURL string, mode CredentialsInURLMode, events transport.EventSink) error {
	if mode == CredentialsInURLAllow {
		return nil
	}
	norm, err := urlpolicy.NormalizeURL(rawURL)
	if err != nil || !norm.HasPassword() {
		return nil
	}
	redacted := redactPasswordLiteral(rawURL)
	switch mode {
	case CredentialsInURLWarn:
		emitNotice(events, "credentials-in-url", fmt.Sprintf("warning: URL %q uses plaintext credentials\n", redacted))
		return nil
	case CredentialsInURLDie:
		return &InvalidConfigError{
			Key:    "transfer.credentialsInUrl",
			Value:  redacted,
			Reason: fmt.Sprintf("URL %q contains embedded password prohibited by transfer.credentialsInUrl=die", redacted),
		}
	default:
		return nil
	}
}

// redactPasswordLiteral replaces the URL password component with `<redacted>`
// and strips query/fragment components while preserving non-secret scheme,
// username, host, and path bytes.
func redactPasswordLiteral(rawURL string) string {
	schemeIdx := strings.Index(rawURL, "://")
	if schemeIdx <= 0 {
		return urlpolicy.RedactURL(rawURL)
	}
	rest := rawURL[schemeIdx+3:]
	endAuth := len(rest)
	for i := range len(rest) {
		if rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
			endAuth = i
			break
		}
	}
	auth := rest[:endAuth]
	tail := rest[endAuth:]
	if qIdx := strings.IndexAny(tail, "?#"); qIdx >= 0 {
		tail = tail[:qIdx]
	}
	atIdx := strings.LastIndexByte(auth, '@')
	if atIdx < 0 {
		return rawURL[:schemeIdx+3] + auth + tail
	}
	userinfo := auth[:atIdx]
	colonIdx := strings.IndexByte(userinfo, ':')
	if colonIdx < 0 {
		return rawURL[:schemeIdx+3] + auth + tail
	}
	return rawURL[:schemeIdx+3] + userinfo[:colonIdx+1] + "<redacted>" + auth[atIdx:] + tail
}

func emitNotice(events transport.EventSink, phase string, msg string) {
	if events == nil {
		return
	}
	if fn, ok := events.(transport.EventSinkFunc); ok && fn == nil {
		return
	}
	events.OnEvent(transport.Event{
		Kind:    transport.EventNotice,
		Phase:   phase,
		Message: []byte(msg),
	})
}

func parseFollowRemoteHEADValue(raw string, isPerRemote bool, key string, origin config.Origin) (FollowRemoteHEADPolicy, error) {
	switch raw {
	case "create":
		return FollowRemoteHEADPolicy{Mode: settings.FollowRemoteHeadCreate}, nil
	case "warn":
		return FollowRemoteHEADPolicy{Mode: settings.FollowRemoteHeadWarn}, nil
	case "always":
		return FollowRemoteHEADPolicy{Mode: settings.FollowRemoteHeadAlways}, nil
	case "never":
		return FollowRemoteHEADPolicy{Mode: settings.FollowRemoteHeadNever}, nil
	default:
		if isPerRemote {
			if branch, ok := strings.CutPrefix(raw, "warn-if-not-"); ok && branch != "" {
				return FollowRemoteHEADPolicy{
					Mode:               settings.FollowRemoteHeadWarn,
					WarnExemptedBranch: branch,
				}, nil
			}
		}
		return FollowRemoteHEADPolicy{}, &InvalidConfigError{
			Key:    key,
			Value:  raw,
			Origin: origin,
			Reason: fmt.Sprintf("invalid followRemoteHEAD value %q", raw),
		}
	}
}

// TranslateRemotes translates all `[remote "<name>"]` stanzas in view in
// configuration order, applying `url.<base>.insteadOf`,
// `url.<base>.pushInsteadOf` (when no explicit `pushurl` exists), and
// `transfer.credentialsInUrl` on each resolved fetch URL.
func TranslateRemotes(ctx context.Context, view *config.View, opts ResolveOptions) ([]Config, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslateRemotes is misuse")
	}
	format := opts.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return nil, &object.InvalidIDError{Format: opts.Format}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	credMode, err := ParseCredentialsInURL(view)
	if err != nil {
		return nil, err
	}
	insteadOf, pushInsteadOf, err := collectURLRewrites(view)
	if err != nil {
		return nil, err
	}
	if view == nil {
		return nil, nil
	}

	var remotes []Config
	indexByName := make(map[string]int)
	getOrCreate := func(name string) *Config {
		idx, ok := indexByName[name]
		if !ok {
			idx = len(remotes)
			indexByName[name] = idx
			remotes = append(remotes, Config{
				Name:   name,
				Source: settings.OperandConfiguredRemote,
			})
		}
		return &remotes[idx]
	}

	entries, _ := view.Entries()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.Key.Section() != "remote" || !entry.Key.HasSubsection() {
			continue
		}
		rName := entry.Key.Subsection()
		if rName == "" || rName[0] == '/' {
			continue
		}
		rem := getOrCreate(rName)
		keyStr := entry.Key.String()

		switch entry.Key.Name() {
		case "url":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.FetchURLs = nil
			} else {
				rem.FetchURLs = append(rem.FetchURLs, URL{
					Raw:          val,
					Effective:    val,
					ConfigOrigin: entry.Origin,
					URLOrigin:    urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: rName, Key: keyStr},
				})
			}

		case "pushurl":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.PushURLs = nil
			} else {
				rem.PushURLs = append(rem.PushURLs, URL{
					Raw:          val,
					Effective:    val,
					ConfigOrigin: entry.Origin,
					URLOrigin:    urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: rName, Key: keyStr},
				})
			}

		case "fetch":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.FetchSpecs = nil
				continue
			}
			sp, pErr := refspec.Parse(val, refspec.ModeFetch, format)
			if pErr != nil {
				return nil, wrapConversionErr(keyStr, val, entry.Origin, pErr.Error(), pErr)
			}
			rem.FetchSpecs = append(rem.FetchSpecs, sp)

		case "push":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.PushSpecs = nil
				continue
			}
			sp, pErr := refspec.Parse(val, refspec.ModePush, format)
			if pErr != nil {
				return nil, wrapConversionErr(keyStr, val, entry.Origin, pErr.Error(), pErr)
			}
			rem.PushSpecs = append(rem.PushSpecs, sp)

		case "tagopt":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			switch val {
			case "--no-tags":
				rem.TagMode = settings.TagsNone
				rem.HasTagMode = true
			case "--tags":
				rem.TagMode = settings.TagsAll
				rem.HasTagMode = true
			case "":
				rem.TagMode = settings.TagsAuto
				rem.HasTagMode = true
			default:
				return nil, &InvalidConfigError{
					Key:    keyStr,
					Value:  val,
					Origin: entry.Origin,
					Reason: fmt.Sprintf("unsupported remote.%s.tagOpt value %q (want --tags or --no-tags)", rName, val),
				}
			}

		case "prune":
			b, bErr := entry.Bool()
			if bErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			rem.Prune = b
			rem.HasPrune = true

		case "prunetags":
			b, bErr := entry.Bool()
			if bErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			rem.PruneTags = b
			rem.HasPruneTags = true

		case "promisor":
			b, bErr := entry.Bool()
			if bErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			rem.Promisor = b

		case "partialclonefilter":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.PartialCloneFilter = val
			rem.HasPartialCloneFilter = true

		case "mirror":
			b, bErr := entry.Bool()
			if bErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			rem.Mirror = b

		case "serveroption":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.ServerOptions = nil
			} else {
				rem.ServerOptions = append(rem.ServerOptions, val)
			}

		case "negotiationrestrict":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.NegotiationRestrict = nil
			} else {
				rem.NegotiationRestrict = append(rem.NegotiationRestrict, val)
			}

		case "negotiationinclude":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			if val == "" {
				rem.NegotiationInclude = nil
			} else {
				rem.NegotiationInclude = append(rem.NegotiationInclude, val)
			}

		case "skipfetchall", "skipdefaultupdate":
			b, bErr := entry.Bool()
			if bErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
			}
			rem.SkipFetchAll = b

		case "followremotehead":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			pol, pErr := parseFollowRemoteHEADValue(val, true, keyStr, entry.Origin)
			if pErr != nil {
				return nil, pErr
			}
			rem.FollowRemoteHEAD = pol
			rem.HasFollowRemoteHEAD = true

		case "vcs":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.VCS = val

		case "proxy":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.Proxy = val
			rem.HasProxy = true

		case "proxyauthmethod":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.ProxyAuthMethod = val
			rem.HasProxyAuthMethod = true

		case "advertisedas":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.AdvertisedAs = val

		case "token":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.Token = val

		case "uploadpack":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.UploadPackProgram = val

		case "receivepack":
			val, vErr := entry.StringValue()
			if vErr != nil {
				return nil, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
			}
			rem.ReceivePackProgram = val
		}
	}

	for i := range remotes {
		if err := applyURLRewritesAndCheck(&remotes[i], insteadOf, pushInsteadOf, credMode, opts.Events); err != nil {
			return nil, err
		}
	}
	return remotes, nil
}

func applyURLRewritesAndCheck(
	rem *Config,
	insteadOf []config.URLRewriteRule,
	pushInsteadOf []config.URLRewriteRule,
	credMode CredentialsInURLMode,
	events transport.EventSink,
) error {
	hasExplicitPushURL := len(rem.PushURLs) > 0
	for i := range rem.PushURLs {
		rewritten, _, _ := config.RewriteURL(rem.PushURLs[i].Raw, insteadOf)
		rem.PushURLs[i].Effective = rewritten
	}
	for i := range rem.FetchURLs {
		orig := rem.FetchURLs[i].Raw
		if !hasExplicitPushURL {
			if pushRewritten, pushRwOrigin, ok := config.RewriteURL(orig, pushInsteadOf); ok {
				pushOrigin := rem.FetchURLs[i].URLOrigin
				if pushOrigin.Kind == "" {
					pushOrigin = pushRwOrigin
				}
				rem.PushURLs = append(rem.PushURLs, URL{
					Raw:          orig,
					Effective:    pushRewritten,
					ConfigOrigin: rem.FetchURLs[i].ConfigOrigin,
					URLOrigin:    pushOrigin,
				})
			}
		}
		rewritten, rwOrigin, ok := config.RewriteURL(orig, insteadOf)
		rem.FetchURLs[i].Effective = rewritten
		if ok && rem.FetchURLs[i].URLOrigin.Kind == "" {
			rem.FetchURLs[i].URLOrigin = rwOrigin
		}
		if err := checkFetchURLCredentials(rewritten, credMode, events); err != nil {
			return err
		}
	}
	return nil
}

// ParseLegacyFile parses the bytes of a legacy `<gitDir>/remotes/<name>` file
// (`URL:`, `Push:`, `Pull:` lines) without touching disk.
func ParseLegacyFile(name string, data []byte, format object.Format) (Config, bool, error) {
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return Config{}, false, &object.InvalidIDError{Format: format}
	}
	rem := Config{
		Name:   name,
		Source: settings.OperandLegacyRemotesFile,
	}
	text := string(data)
	for rawLine := range strings.SplitSeq(text, "\n") {
		line := strings.TrimRight(rawLine, " \t\r")
		switch {
		case strings.HasPrefix(line, "URL:"):
			u := strings.TrimLeft(line[len("URL:"):], " \t")
			if u != "" {
				ru := URL{
					Raw:       u,
					Effective: u,
					URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: name, Key: "remotes/" + name},
				}
				rem.FetchURLs = append(rem.FetchURLs, ru)
			}
		case strings.HasPrefix(line, "Push:"):
			rawSpec := strings.TrimLeft(line[len("Push:"):], " \t")
			if rawSpec != "" {
				sp, err := refspec.Parse(rawSpec, refspec.ModePush, format)
				if err != nil {
					return Config{}, false, err
				}
				rem.PushSpecs = append(rem.PushSpecs, sp)
			}
		case strings.HasPrefix(line, "Pull:"):
			rawSpec := strings.TrimLeft(line[len("Pull:"):], " \t")
			if rawSpec != "" {
				sp, err := refspec.Parse(rawSpec, refspec.ModeFetch, format)
				if err != nil {
					return Config{}, false, err
				}
				rem.FetchSpecs = append(rem.FetchSpecs, sp)
			}
		}
	}
	if len(rem.FetchURLs) == 0 && len(rem.PushURLs) == 0 {
		return Config{}, false, nil
	}
	return rem, true, nil
}

// ParseBranchesFile parses the bytes of a legacy `<gitDir>/branches/<name>`
// file (`<url>[#<head>]`, defaulting `<head>` to defaultBranch) without
// touching disk.
func ParseBranchesFile(name string, data []byte, defaultBranch string, format object.Format) (Config, bool, error) {
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return Config{}, false, &object.InvalidIDError{Format: format}
	}
	firstLine, _, _ := strings.Cut(string(data), "\n")
	trimmed := strings.TrimSpace(firstLine)
	if trimmed == "" {
		return Config{}, false, nil
	}
	rawURL := trimmed
	head := cmp.Or(defaultBranch, "master")
	if hashIdx := strings.IndexByte(trimmed, '#'); hashIdx >= 0 {
		rawURL = trimmed[:hashIdx]
		if trimmed[hashIdx+1:] != "" {
			head = trimmed[hashIdx+1:]
		}
	}
	if rawURL == "" {
		return Config{}, false, nil
	}
	fetchSpec, err := refspec.Parse("refs/heads/"+head+":refs/heads/"+name, refspec.ModeFetch, format)
	if err != nil {
		return Config{}, false, err
	}
	pushSpec, err := refspec.Parse("HEAD:refs/heads/"+head, refspec.ModePush, format)
	if err != nil {
		return Config{}, false, err
	}
	return Config{
		Name:   name,
		Source: settings.OperandLegacyBranchesFile,
		FetchURLs: []URL{{
			Raw:       rawURL,
			Effective: rawURL,
			URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Source: name, Key: "branches/" + name},
		}},
		FetchSpecs: []refspec.Spec{fetchSpec},
		PushSpecs:  []refspec.Spec{pushSpec},
		TagMode:    settings.TagsAuto,
		HasTagMode: true,
	}, true, nil
}

func resolveDefaultBranchName(view *config.View, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if view != nil {
		if entry, ok, _, err := config.LookupEffective(*view, config.MustNewKey("init", "", "defaultBranch"), config.SelectAllValues()); err == nil && ok {
			if s, sErr := entry.StringValue(); sErr == nil && s != "" {
				return s
			}
		}
	}
	return "master"
}

func canUseLegacyRemoteFileName(operand string) bool {
	if operand == "" || operand == "." || operand == ".." {
		return false
	}
	return !strings.ContainsAny(operand, "/\\\x00")
}

// ResolveOperand resolves operand using standard remote lookup order:
//  1. A configured `[remote "<operand>"]` stanza carrying at least one `url` or `pushurl`;
//  2. When `opts.HasRepository` is true and operand contains no directory separators
//     and is neither `"."` nor `".."`, `<commonOrGitDir>/remotes/<operand>` (emitting a
//     deprecation notice);
//  3. Otherwise `<commonOrGitDir>/branches/<operand>` (emitting a deprecation notice);
//  4. Otherwise an anonymous URL remote (`Name: ""`, `Source: settings.OperandDirectURL`),
//     still applying `url.<base>.insteadOf`, `url.<base>.pushInsteadOf`, and
//     `transfer.credentialsInUrl`.
func ResolveOperand(ctx context.Context, view *config.View, operand string, opts ResolveOptions) (Config, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in ResolveOperand is misuse")
	}
	if operand == "" {
		return Config{}, &InvalidConfigError{Reason: "empty remote operand"}
	}
	format := opts.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return Config{}, &object.InvalidIDError{Format: opts.Format}
	}
	if err := ctx.Err(); err != nil {
		return Config{}, err
	}

	remotes, err := TranslateRemotes(ctx, view, ResolveOptions{
		Format: opts.Format,
		// Defer credentials-in-url notices/errors to the selected remote only!
	})
	if err != nil {
		return Config{}, err
	}
	credMode, err := ParseCredentialsInURL(view)
	if err != nil {
		return Config{}, err
	}
	insteadOf, pushInsteadOf, err := collectURLRewrites(view)
	if err != nil {
		return Config{}, err
	}

	for _, r := range remotes {
		if r.Name == operand && (len(r.FetchURLs) > 0 || len(r.PushURLs) > 0) {
			for _, u := range r.FetchURLs {
				if cErr := checkFetchURLCredentials(u.Effective, credMode, opts.Events); cErr != nil {
					return Config{}, cErr
				}
			}
			return r, nil
		}
	}

	repoBaseDir := cmp.Or(opts.CommonDir, opts.GitDir)
	if opts.HasRepository && (repoBaseDir != "" || opts.LegacyTree != nil) && canUseLegacyRemoteFileName(operand) {
		readLegacy := func(subDir string) ([]byte, bool, error) {
			if opts.LegacyTree != nil {
				data, rErr := opts.LegacyTree.ReadFile(ctx, subDir+"/"+operand)
				if rErr == nil {
					return data, true, nil
				}
				if errors.Is(rErr, filetree.ErrNoEntry) {
					return nil, false, nil
				}
				return nil, false, rErr
			}
			_, data, rErr := fsio.ReadNonDir(filepath.Join(repoBaseDir, subDir, operand))
			if rErr == nil {
				return data, true, nil
			}
			if errors.Is(rErr, os.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, rErr
		}
		if data, found, rErr := readLegacy("remotes"); rErr != nil {
			return Config{}, rErr
		} else if found {
			rem, ok, pErr := ParseLegacyFile(operand, data, format)
			if pErr != nil {
				return Config{}, pErr
			}
			if ok {
				emitNotice(opts.Events, "legacy-remote", fmt.Sprintf("warning: reading legacy remotes/%s file; migrate to .git/config\n", operand))
				if err := applyURLRewritesAndCheck(&rem, insteadOf, pushInsteadOf, credMode, opts.Events); err != nil {
					return Config{}, err
				}
				return rem, nil
			}
		}

		if data, found, rErr := readLegacy("branches"); rErr != nil {
			return Config{}, rErr
		} else if found {
			defBranch := resolveDefaultBranchName(view, opts.DefaultBranch)
			rem, ok, pErr := ParseBranchesFile(operand, data, defBranch, format)
			if pErr != nil {
				return Config{}, pErr
			}
			if ok {
				emitNotice(opts.Events, "legacy-remote", fmt.Sprintf("warning: reading legacy branches/%s file; migrate to .git/config\n", operand))
				if err := applyURLRewritesAndCheck(&rem, insteadOf, pushInsteadOf, credMode, opts.Events); err != nil {
					return Config{}, err
				}
				return rem, nil
			}
		}
	}

	var urlOrigin urlpolicy.Origin
	if _, rwOrigin, rew := config.RewriteURL(operand, insteadOf); rew {
		urlOrigin = rwOrigin
	}
	anon := Config{
		Source: settings.OperandDirectURL,
		FetchURLs: []URL{{
			Raw:       operand,
			Effective: operand,
			URLOrigin: urlOrigin,
		}},
	}
	if err := applyURLRewritesAndCheck(&anon, insteadOf, pushInsteadOf, credMode, opts.Events); err != nil {
		return Config{}, err
	}
	return anon, nil
}

// SelectRemoteOptions configures [SelectRemoteName] using plain scalar fields
// paired with [DefaultSelectRemoteOptions].
type SelectRemoteOptions struct {
	ExplicitRemote string
	CurrentBranch  string
	ForPush        bool
}

// DefaultSelectRemoteOptions returns zero-initialized [SelectRemoteOptions].
func DefaultSelectRemoteOptions() SelectRemoteOptions {
	return SelectRemoteOptions{}
}

// SelectRemoteName chooses the target remote name or `"."` (local repository)
// for fetch or push:
//   - Fetch: `ExplicitRemote` > `branch.<CurrentBranch>.remote` > sole configured
//     remote > `"origin"`.
//   - Push: `ExplicitRemote` > `branch.<CurrentBranch>.pushRemote` >
//     `remote.pushDefault` > `branch.<CurrentBranch>.remote` > sole configured
//     remote > `"origin"`.
func SelectRemoteName(view *config.View, opts SelectRemoteOptions) (string, error) {
	if opts.ExplicitRemote != "" {
		return opts.ExplicitRemote, nil
	}
	if view == nil {
		return "origin", nil
	}

	var (
		branchRemote     string
		hasBranchRemote  bool
		branchPushRemote string
		hasBranchPush    bool
		pushDefault      string
		hasPushDefault   bool
		configuredNames  []string
		seenRemotes      = make(map[string]bool)
	)

	entries, _ := view.Entries()
	for _, entry := range entries {
		switch entry.Key.Section() {
		case "branch":
			if !entry.Key.HasSubsection() || opts.CurrentBranch == "" || entry.Key.Subsection() != opts.CurrentBranch {
				continue
			}
			switch entry.Key.Name() {
			case "remote":
				val, err := entry.StringValue()
				if err != nil {
					return "", wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, err.Error(), err)
				}
				if val != "" {
					branchRemote = val
					hasBranchRemote = true
				}
			case "pushremote":
				val, err := entry.StringValue()
				if err != nil {
					return "", wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, err.Error(), err)
				}
				if val != "" {
					branchPushRemote = val
					hasBranchPush = true
				}
			}
		case "remote":
			if !entry.Key.HasSubsection() {
				if entry.Key.Name() == "pushdefault" {
					val, err := entry.StringValue()
					if err != nil {
						return "", wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, err.Error(), err)
					}
					if val != "" {
						pushDefault = val
						hasPushDefault = true
					}
				}
				continue
			}
			rName := entry.Key.Subsection()
			if rName != "" && !seenRemotes[rName] && (entry.Key.Name() == "url" || entry.Key.Name() == "pushurl") {
				seenRemotes[rName] = true
				configuredNames = append(configuredNames, rName)
			}
		}
	}

	if opts.ForPush {
		if hasBranchPush {
			return branchPushRemote, nil
		}
		if hasPushDefault {
			return pushDefault, nil
		}
		if hasBranchRemote {
			return branchRemote, nil
		}
	} else if hasBranchRemote {
		return branchRemote, nil
	}

	if len(configuredNames) == 1 {
		return configuredNames[0], nil
	}
	return "origin", nil
}

// TranslateTracking delegates branch-tracking, `push.default`, and URL-rewrite
// resolution to [repo.TranslateTracking] so callers have a single
// tracking source of truth.
func TranslateTracking(
	ctx context.Context,
	view *config.View,
	refs reference.Reader,
	format object.Format,
) (revision.TrackingSource, settings.PushDefaultMode, error) {
	tc, err := repo.TranslateTracking(ctx, view, repo.TranslateTrackingOptions{
		References: refs,
		Format:     format,
	})
	if err != nil {
		return nil, 0, err
	}
	return tc, tc.PushDefault(), nil
}

// FetchRequestOverrides carries explicit caller overrides that take precedence
// ahead of `remote.<name>.*` and global `fetch.*`/`transfer.*` settings. For
// slice fields (`ServerOptions`, `NegotiationRestrict`, `NegotiationInclude`),
// a nil slice inherits configured values whereas a non-nil slice (including
// `[]string{}`) overrides them.
type FetchRequestOverrides struct {
	Prune               opt.Toggle
	PruneTags           opt.Toggle
	TagMode             opt.Val[settings.TagFollowMode]
	Negotiation         opt.Val[transport.NegotiationAlgorithm]
	ServerOptions       []string
	NegotiationRestrict []string
	NegotiationInclude  []string
	KeepPack            bool
	ShowForcedUpdates   opt.Toggle
	Refetch             bool
	ReflogActionPrefix  string
	BundleURI           string
	HostFiles           config.HostFileReader
}

// DefaultFetchRequestOverrides returns zero-initialized [FetchRequestOverrides]
// with hermetic host-file isolation (`HostFiles == nil`).
func DefaultFetchRequestOverrides() FetchRequestOverrides {
	return FetchRequestOverrides{}
}

// TranslatedFetchSettings holds the resolved pure typed Go fetch options
// translated from explicit overrides, `[remote "<name>"]`, `fetch.*`,
// `transfer.*`, `feature.experimental`, and `GIT_REFLOG_ACTION`.
type TranslatedFetchSettings struct {
	Prune                       bool
	PruneTags                   bool
	TagMode                     settings.TagFollowMode
	FollowRemoteHEAD            FollowRemoteHEADPolicy
	Negotiation                 transport.NegotiationAlgorithm
	ServerOptions               []string
	NegotiationRestrict         []string
	NegotiationInclude          []string
	KeepPack                    bool
	UnpackLimit                 int
	ShowForcedUpdates           bool
	Refetch                     bool
	EnableObjectCheck           bool
	ObjectCheck                 transport.ArrivedObjectCheckOptions
	ReflogActionPrefix          string
	AdvertiseBundleURI          bool
	ConfiguredBundleURI         string
	SavedBundleCreationToken    uint64
	HasSavedBundleCreationToken bool
}

// TranslateFetchSettings resolves explicit overrides ahead of `rem`, ahead of
// `fetch.*`, `transfer.*`, `feature.experimental`, and `e`
// (`GIT_REFLOG_ACTION`), refusing invalid typed configuration values before any
// network or store call.
func TranslateFetchSettings(
	ctx context.Context,
	view *config.View,
	e host.Environment,
	rem *Config,
	overrides FetchRequestOverrides,
	format object.Format,
	events transport.EventSink,
) (TranslatedFetchSettings, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslateFetchSettings is misuse")
	}
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return TranslatedFetchSettings{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return TranslatedFetchSettings{}, err
	}

	out := TranslatedFetchSettings{
		TagMode:            settings.TagsAuto,
		FollowRemoteHEAD:   FollowRemoteHEADPolicy{Mode: settings.FollowRemoteHeadCreate},
		Negotiation:        transport.NegotiationConsecutive,
		UnpackLimit:        DefaultFetchUnpackLimit,
		ShowForcedUpdates:  true,
		KeepPack:           overrides.KeepPack,
		Refetch:            overrides.Refetch,
		ReflogActionPrefix: "fetch",
	}

	var (
		fetchPrune         bool
		hasFetchPrune      bool
		fetchPruneTags     bool
		hasFetchPruneTags  bool
		experimental       bool
		negAlgoRaw         string
		hasNegAlgo         bool
		negAlgoOrigin      config.Origin
		fetchFollowHEAD    FollowRemoteHEADPolicy
		hasFetchFollowHEAD bool
		fetchUnpack        int
		hasFetchUnpack     bool
		transferUnpack     int
		hasTransferUnpack  bool
		fetchFsck          bool
		hasFetchFsck       bool
		transferFsck       bool
		hasTransferFsck    bool
		fsckOverrides      = make(map[check.ID]check.Severity)
		fsckSkipListPaths  []config.Entry
	)

	if view != nil {
		entries, _ := view.Entries()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return TranslatedFetchSettings{}, err
			}
			sec := entry.Key.Section()
			sub := entry.Key.Subsection()
			hasSub := entry.Key.HasSubsection()
			name := entry.Key.Name()
			keyStr := entry.Key.String()

			switch {
			case sec == "feature" && !hasSub && name == "experimental":
				b, err := entry.Bool()
				if err != nil {
					return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
				}
				experimental = b

			case sec == "fetch" && !hasSub:
				switch name {
				case "prune":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					fetchPrune = b
					hasFetchPrune = true
				case "prunetags":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					fetchPruneTags = b
					hasFetchPruneTags = true
				case "negotiationalgorithm":
					s, err := entry.StringValue()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					negAlgoRaw = s
					hasNegAlgo = true
					negAlgoOrigin = entry.Origin
				case "followremotehead":
					s, err := entry.StringValue()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					pol, pErr := parseFollowRemoteHEADValue(s, false, keyStr, entry.Origin)
					if pErr != nil {
						return TranslatedFetchSettings{}, pErr
					}
					fetchFollowHEAD = pol
					hasFetchFollowHEAD = true
				case "unpacklimit":
					v, err := entry.Int64()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					fetchUnpack = int(v)
					hasFetchUnpack = true
				case "showforcedupdates":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.ShowForcedUpdates = b
				case "fsckobjects":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					fetchFsck = b
					hasFetchFsck = true
				case "bundleuri":
					s, err := entry.StringValue()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.ConfiguredBundleURI = s
				case "bundlecreationtoken":
					s, err := entry.StringValue()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					tok, tErr := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
					if tErr != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, s, entry.Origin, "invalid unsigned 64-bit fetch.bundleCreationToken", tErr)
					}
					out.SavedBundleCreationToken = tok
					out.HasSavedBundleCreationToken = true
				}

			case sec == "fetch" && hasSub && strings.EqualFold(sub, "fsck"):
				if name == "skiplist" {
					fsckSkipListPaths = append(fsckSkipListPaths, entry)
					continue
				}
				sevRaw, err := entry.StringValue()
				if err != nil {
					return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
				}
				if err := applyFsckMsgOverride(name, sevRaw, keyStr, entry.Origin, fsckOverrides, events); err != nil {
					return TranslatedFetchSettings{}, err
				}

			case sec == "transfer" && !hasSub:
				switch name {
				case "unpacklimit":
					v, err := entry.Int64()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					transferUnpack = int(v)
					hasTransferUnpack = true
				case "fsckobjects":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					transferFsck = b
					hasTransferFsck = true
				case "bundleuri":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedFetchSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.AdvertiseBundleURI = b
				}
			}
		}
	}

	// Precedence: explicit > remote.<name>.* > fetch.* / transfer.* / defaults.
	if prune, ok := overrides.Prune.Get(); ok {
		out.Prune = prune
	} else if rem != nil && rem.HasPrune {
		out.Prune = rem.Prune
	} else if hasFetchPrune {
		out.Prune = fetchPrune
	}

	if pruneTags, ok := overrides.PruneTags.Get(); ok {
		out.PruneTags = pruneTags
	} else if rem != nil && rem.HasPruneTags {
		out.PruneTags = rem.PruneTags
	} else if hasFetchPruneTags {
		out.PruneTags = fetchPruneTags
	}

	if tm, ok := overrides.TagMode.Get(); ok {
		if !tm.Valid() {
			return TranslatedFetchSettings{}, &InvalidConfigError{Key: "TagMode", Reason: "invalid TagFollowMode"}
		}
		out.TagMode = tm
	} else if rem != nil && rem.HasTagMode {
		out.TagMode = rem.TagMode
	}

	if rem != nil && rem.HasFollowRemoteHEAD {
		out.FollowRemoteHEAD = rem.FollowRemoteHEAD
	} else if hasFetchFollowHEAD {
		out.FollowRemoteHEAD = fetchFollowHEAD
	}

	if neg, ok := overrides.Negotiation.Get(); ok {
		if !neg.Valid() {
			return TranslatedFetchSettings{}, &InvalidConfigError{Key: "Negotiation", Reason: "invalid NegotiationAlgorithm"}
		}
		out.Negotiation = neg
	} else if hasNegAlgo {
		switch strings.ToLower(negAlgoRaw) {
		case "", "default":
			if experimental {
				out.Negotiation = transport.NegotiationSkipping
			} else {
				out.Negotiation = transport.NegotiationConsecutive
			}
		case "consecutive":
			out.Negotiation = transport.NegotiationConsecutive
		case "skipping":
			out.Negotiation = transport.NegotiationSkipping
		case "noop":
			out.Negotiation = transport.NegotiationNoop
		default:
			return TranslatedFetchSettings{}, &InvalidConfigError{
				Key:    "fetch.negotiationAlgorithm",
				Value:  negAlgoRaw,
				Origin: negAlgoOrigin,
				Reason: fmt.Sprintf("unknown fetch.negotiationAlgorithm %q", negAlgoRaw),
			}
		}
	} else if experimental {
		out.Negotiation = transport.NegotiationSkipping
	}

	if overrides.ServerOptions != nil {
		out.ServerOptions = slices.Clone(overrides.ServerOptions)
	} else if rem != nil && len(rem.ServerOptions) > 0 {
		out.ServerOptions = slices.Clone(rem.ServerOptions)
	}

	if overrides.NegotiationRestrict != nil {
		out.NegotiationRestrict = slices.Clone(overrides.NegotiationRestrict)
	} else if rem != nil && len(rem.NegotiationRestrict) > 0 {
		out.NegotiationRestrict = slices.Clone(rem.NegotiationRestrict)
	}

	if overrides.NegotiationInclude != nil {
		out.NegotiationInclude = slices.Clone(overrides.NegotiationInclude)
	} else if rem != nil && len(rem.NegotiationInclude) > 0 {
		out.NegotiationInclude = slices.Clone(rem.NegotiationInclude)
	}

	if hasFetchUnpack {
		out.UnpackLimit = fetchUnpack
	} else if hasTransferUnpack {
		out.UnpackLimit = transferUnpack
	}
	if out.UnpackLimit < 0 {
		out.UnpackLimit = 0
	}

	if showForced, ok := overrides.ShowForcedUpdates.Get(); ok {
		out.ShowForcedUpdates = showForced
	}

	if overrides.BundleURI != "" {
		out.ConfiguredBundleURI = overrides.BundleURI
	}

	// `fetch.fsckObjects` > `transfer.fsckObjects` > false; never read `fsck.*`.
	if hasFetchFsck {
		out.EnableObjectCheck = fetchFsck
	} else if hasTransferFsck {
		out.EnableObjectCheck = transferFsck
	}
	if out.EnableObjectCheck {
		skipIDs, sErr := loadFsckSkipListEntries(ctx, e, fsckSkipListPaths, format, overrides.HostFiles)
		if sErr != nil {
			return TranslatedFetchSettings{}, sErr
		}
		out.ObjectCheck = buildArrivedObjectCheckOptions(fsckOverrides, skipIDs)
	}

	// explicit > non-empty `GIT_REFLOG_ACTION` > `"fetch"`.
	if overrides.ReflogActionPrefix != "" {
		out.ReflogActionPrefix = overrides.ReflogActionPrefix
	} else if envAct := e.Getenv("GIT_REFLOG_ACTION"); envAct != "" {
		out.ReflogActionPrefix = envAct
	}

	return out, nil
}

func resolveCanonicalFsckCheckID(lowerMsgID string) (check.ID, bool) {
	return fsck.LookupCheckIDCaseInsensitive(lowerMsgID)
}

func applyFsckMsgOverride(
	lowerName string,
	rawSeverity string,
	keyStr string,
	origin config.Origin,
	dst map[check.ID]check.Severity,
	events transport.EventSink,
) error {
	var sev check.Severity
	switch strings.ToLower(strings.TrimSpace(rawSeverity)) {
	case "error":
		sev = check.SeverityError
	case "warn":
		sev = check.SeverityWarning
	case "ignore":
		sev = check.SeverityIgnore
	default:
		return &InvalidConfigError{
			Key:    keyStr,
			Value:  rawSeverity,
			Origin: origin,
			Reason: fmt.Sprintf("invalid fsck severity %q (want error, warn, or ignore)", rawSeverity),
		}
	}
	canonID, ok := resolveCanonicalFsckCheckID(lowerName)
	if !ok {
		emitNotice(events, "fsck-config", fmt.Sprintf("warning: ignoring unknown fsck message id %q\n", lowerName))
		return nil
	}
	if fsck.IsFatalCheck(canonID) {
		if sev != check.SeverityError {
			return &InvalidConfigError{
				Key:    keyStr,
				Value:  rawSeverity,
				Origin: origin,
				Reason: fmt.Sprintf("cannot demote fatal fsck check %q to %q", canonID, rawSeverity),
			}
		}
		sev = check.SeverityFatal
	}
	dst[canonID] = sev
	return nil
}

func readRemoteHostFile(ctx context.Context, hostFiles config.HostFileReader, subject, path string) ([]byte, bool, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in " + subject + " is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if hostFiles == nil {
		return nil, false, &object.CapabilityUnavailableError{
			Capability: "config.HostFileReader",
			Subject:    subject,
		}
	}
	return hostFiles.ReadHostFile(ctx, path)
}

func loadFsckSkipListEntries(
	ctx context.Context,
	e host.Environment,
	entries []config.Entry,
	format object.Format,
	hostFiles config.HostFileReader,
) (map[object.ID]bool, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[object.ID]bool)
	pctx := e.PathContext()
	pctx.PathExists = nil
	workDir := e.WorkingDir()
	var reader config.HostFileReader
	if hostFiles != nil {
		reader = config.HostFileReaderFunc(func(rCtx context.Context, p string) ([]byte, bool, error) {
			resolved := p
			if !filepath.IsAbs(resolved) && workDir != "" {
				resolved = filepath.Join(workDir, resolved)
			}
			return hostFiles.ReadHostFile(rCtx, resolved)
		})
	}
	for _, entry := range entries {
		if !entry.Valueless && entry.Value == "" {
			continue
		}
		ids, present, err := repo.ReadSkipListEntry(ctx, entry, format, reader, pctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, wrapConversionErr(entry.Key.String(), entry.Value, entry.Origin, err.Error(), err)
		}
		if !present {
			continue
		}
		for _, id := range ids {
			out[id] = true
		}
	}
	return out, nil
}

func buildArrivedObjectCheckOptions(overrides map[check.ID]check.Severity, skipIDs map[object.ID]bool) transport.ArrivedObjectCheckOptions {
	var objOverrides map[check.ID]check.Severity
	for id, sev := range overrides {
		if _, ok := objpolicy.Catalog().DefaultSeverity(id); ok {
			if objOverrides == nil {
				objOverrides = make(map[check.ID]check.Severity)
			}
			objOverrides[id] = sev
		}
	}
	polOpts := objpolicy.Options{
		Overrides:          objOverrides,
		LargePathnameLimit: objpolicy.DefaultLargePathnameLimit,
	}
	rawInsp := transport.RawObjectInspectorFunc(func(ctx context.Context, id object.ID, kind object.Kind, content []byte) ([]transport.CheckedObjectFinding, error) {
		rep, err := objpolicy.CheckRawObject(ctx, id.Format(), []byte(kind.String()), object.NewBytesContent(content), polOpts)
		if err != nil {
			return nil, err
		}
		if rep.Passed() {
			return nil, nil
		}
		findings := make([]transport.CheckedObjectFinding, 0, len(rep.Findings))
		for _, f := range rep.Findings {
			findings = append(findings, transport.CheckedObjectFinding{
				Check:    f.Check,
				ObjectID: id,
				Message:  f.Detail,
			})
		}
		return findings, nil
	})
	metaInsp := transport.MetadataBlobInspectorFunc(func(ctx context.Context, fileName string, blobID object.ID, content []byte) ([]transport.CheckedObjectFinding, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mfs := fsck.InspectMetadataEntry(fileName, content)
		if len(mfs) == 0 {
			return nil, nil
		}
		findings := make([]transport.CheckedObjectFinding, 0, len(mfs))
		for _, mf := range mfs {
			findings = append(findings, transport.CheckedObjectFinding{
				Check:    mf.Check,
				ObjectID: blobID,
				Message:  mf.Detail,
			})
		}
		return findings, nil
	})
	return transport.ArrivedObjectCheckOptions{
		Catalog:           fsck.Catalog(),
		Policy:            check.Policy{Overrides: maps.Clone(overrides)},
		SkipIDs:           skipIDs,
		RawInspector:      rawInsp,
		MetadataInspector: metaInsp,
	}
}

// PushRequestOverrides carries explicit caller overrides for
// [TranslatePushSettings] paired with [DefaultPushRequestOverrides]. For slice
// fields (`PushOptions`, `NegotiationRestrict`, `NegotiationInclude`), a nil
// slice inherits configured values whereas a non-nil slice (including
// `[]string{}`) overrides them.
type PushRequestOverrides struct {
	FollowTags          opt.Toggle
	SignMode            opt.Val[PushSignMode]
	PushOptions         []string
	ForceIfIncludes     opt.Toggle
	SubmoduleMode       opt.Val[settings.SubmodulePushMode]
	Negotiate           opt.Toggle
	NegotiationRestrict []string
	NegotiationInclude  []string
	AutoSetupRemote     opt.Toggle
}

// DefaultPushRequestOverrides returns zero-initialized [PushRequestOverrides].
func DefaultPushRequestOverrides() PushRequestOverrides {
	return PushRequestOverrides{}
}

// TranslatedPushSettings holds the resolved pure typed Go push options
// translated from explicit overrides, `[remote "<name>"]`, `push.*`, and
// `submodule.recurse`.
type TranslatedPushSettings struct {
	PushDefault         settings.PushDefaultMode
	FollowTags          bool
	SignMode            PushSignMode
	PushOptions         []string
	ForceIfIncludes     bool
	UseBitmaps          bool
	SubmoduleMode       settings.SubmodulePushMode
	Negotiate           bool
	NegotiationRestrict []string
	NegotiationInclude  []string
	AutoSetupRemote     bool
}

// TranslatePushSettings resolves explicit push overrides ahead of `rem` and
// `push.*`/`submodule.recurse`, refusing invalid `push.gpgSign`,
// `push.default`, or `push.recurseSubmodules` values before contacting any
// peer.
func TranslatePushSettings(
	ctx context.Context,
	view *config.View,
	rem *Config,
	overrides PushRequestOverrides,
) (TranslatedPushSettings, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslatePushSettings is misuse")
	}
	if err := ctx.Err(); err != nil {
		return TranslatedPushSettings{}, err
	}

	out := TranslatedPushSettings{
		PushDefault: settings.PushDefaultSimple,
		SignMode:    PushSignFalse,
		UseBitmaps:  true,
	}

	var (
		cfgSubmoduleMode    settings.SubmodulePushMode
		hasCfgSubmoduleMode bool
		submoduleRecurse    bool
	)

	if view != nil {
		entries, _ := view.Entries()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return TranslatedPushSettings{}, err
			}
			sec := entry.Key.Section()
			hasSub := entry.Key.HasSubsection()
			name := entry.Key.Name()
			keyStr := entry.Key.String()

			switch {
			case sec == "submodule" && !hasSub && name == "recurse":
				b, err := entry.Bool()
				if err != nil {
					return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
				}
				submoduleRecurse = b

			case sec == "push" && !hasSub:
				switch name {
				case "default":
					s, err := entry.StringValue()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					switch s {
					case "nothing":
						out.PushDefault = settings.PushDefaultNothing
					case "matching":
						out.PushDefault = settings.PushDefaultMatching
					case "simple":
						out.PushDefault = settings.PushDefaultSimple
					case "upstream", "tracking":
						out.PushDefault = settings.PushDefaultUpstream
					case "current":
						out.PushDefault = settings.PushDefaultCurrent
					default:
						return TranslatedPushSettings{}, &InvalidConfigError{
							Key:    keyStr,
							Value:  s,
							Origin: entry.Origin,
							Reason: fmt.Sprintf("invalid push.default %q", s),
						}
					}
				case "followtags":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.FollowTags = b
				case "gpgsign":
					if !entry.Valueless && strings.EqualFold(strings.TrimSpace(entry.Value), "if-asked") {
						out.SignMode = PushSignIfAsked
					} else {
						b, err := entry.Bool()
						if err != nil {
							return TranslatedPushSettings{}, &InvalidConfigError{
								Key:    keyStr,
								Value:  entry.Value,
								Origin: entry.Origin,
								Reason: fmt.Sprintf("invalid push.gpgSign %q (want boolean or if-asked)", entry.Value),
								Cause:  err,
							}
						}
						if b {
							out.SignMode = PushSignTrue
						} else {
							out.SignMode = PushSignFalse
						}
					}
				case "pushoption":
					s, err := entry.StringValue()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					if s == "" {
						out.PushOptions = nil
					} else {
						out.PushOptions = append(out.PushOptions, s)
					}
				case "useforceifincludes":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.ForceIfIncludes = b
				case "usebitmaps":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.UseBitmaps = b
				case "negotiate":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.Negotiate = b
				case "autosetupremote":
					b, err := entry.Bool()
					if err != nil {
						return TranslatedPushSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, err.Error(), err)
					}
					out.AutoSetupRemote = b
				case "recursesubmodules":
					mode, pErr := parseSubmodulePushEntry(entry)
					if pErr != nil {
						return TranslatedPushSettings{}, pErr
					}
					cfgSubmoduleMode = mode
					hasCfgSubmoduleMode = true
				}
			}
		}
	}

	if followTags, ok := overrides.FollowTags.Get(); ok {
		out.FollowTags = followTags
	}
	if sm, ok := overrides.SignMode.Get(); ok {
		if !sm.Valid() {
			return TranslatedPushSettings{}, &InvalidConfigError{Key: "SignMode", Reason: "invalid PushSignMode"}
		}
		out.SignMode = sm
	}
	if overrides.PushOptions != nil {
		out.PushOptions = slices.Clone(overrides.PushOptions)
	}
	if forceIfInc, ok := overrides.ForceIfIncludes.Get(); ok {
		out.ForceIfIncludes = forceIfInc
	}
	if negotiate, ok := overrides.Negotiate.Get(); ok {
		out.Negotiate = negotiate
	}
	if autoSetup, ok := overrides.AutoSetupRemote.Get(); ok {
		out.AutoSetupRemote = autoSetup
	}

	if subMode, ok := overrides.SubmoduleMode.Get(); ok {
		if !subMode.Valid() {
			return TranslatedPushSettings{}, &InvalidConfigError{Key: "SubmoduleMode", Reason: "invalid SubmodulePushMode"}
		}
		out.SubmoduleMode = subMode
	} else if hasCfgSubmoduleMode {
		out.SubmoduleMode = cfgSubmoduleMode
	} else if submoduleRecurse {
		out.SubmoduleMode = settings.SubmodulePushOnDemand
	} else {
		out.SubmoduleMode = settings.SubmodulePushNo
	}

	if overrides.NegotiationRestrict != nil {
		out.NegotiationRestrict = slices.Clone(overrides.NegotiationRestrict)
	} else if rem != nil && len(rem.NegotiationRestrict) > 0 {
		out.NegotiationRestrict = slices.Clone(rem.NegotiationRestrict)
	}
	if overrides.NegotiationInclude != nil {
		out.NegotiationInclude = slices.Clone(overrides.NegotiationInclude)
	} else if rem != nil && len(rem.NegotiationInclude) > 0 {
		out.NegotiationInclude = slices.Clone(rem.NegotiationInclude)
	}

	return out, nil
}

func parseSubmodulePushEntry(entry config.Entry) (settings.SubmodulePushMode, error) {
	if !entry.Valueless {
		switch strings.ToLower(strings.TrimSpace(entry.Value)) {
		case "check":
			return settings.SubmodulePushCheck, nil
		case "on-demand":
			return settings.SubmodulePushOnDemand, nil
		case "only":
			return settings.SubmodulePushOnly, nil
		}
	}
	b, err := entry.Bool()
	if err != nil {
		return 0, &InvalidConfigError{
			Key:    entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Reason: fmt.Sprintf("invalid push.recurseSubmodules %q", entry.Value),
			Cause:  err,
		}
	}
	if b {
		return settings.SubmodulePushOnDemand, nil
	}
	return settings.SubmodulePushNo, nil
}

// TranslatedPromisorSettings holds the resolved promisor-acceptance policy and
// ordered configured promisor remotes from `promisor.*` and `[remote
// "<name>"]`.
type TranslatedPromisorSettings struct {
	AcceptOptions     transport.PromisorAcceptOptions
	ConfiguredRemotes []transport.ConfiguredPromisorRemote
}

// OrderPromisorRemotesForRetrieval returns configured promisor remotes with
// remotes accepted in the current exchange first in configuration order,
// followed by the remaining configured promisor remotes in configuration order.
func OrderPromisorRemotesForRetrieval(
	configured []transport.ConfiguredPromisorRemote,
	acceptedLocalNames []string,
) []transport.ConfiguredPromisorRemote {
	acceptedSet := make(map[string]bool, len(acceptedLocalNames))
	for _, n := range acceptedLocalNames {
		acceptedSet[n] = true
	}
	out := make([]transport.ConfiguredPromisorRemote, 0, len(configured))
	for _, r := range configured {
		if acceptedSet[r.Name] {
			out = append(out, r)
		}
	}
	for _, r := range configured {
		if !acceptedSet[r.Name] {
			out = append(out, r)
		}
	}
	return out
}

func parsePromisorFieldList(raw string, phase string, events transport.EventSink) []transport.PromisorField {
	var fields []transport.PromisorField
	for tok := range strings.FieldsFuncSeq(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	}) {
		if tok == "" {
			continue
		}
		switch {
		case strings.EqualFold(tok, "partialCloneFilter"):
			if !slices.Contains(fields, transport.PromisorFieldPartialCloneFilter) {
				fields = append(fields, transport.PromisorFieldPartialCloneFilter)
			}
		case strings.EqualFold(tok, "token"):
			if !slices.Contains(fields, transport.PromisorFieldToken) {
				fields = append(fields, transport.PromisorFieldToken)
			}
		default:
			emitNotice(events, phase, fmt.Sprintf("warning: dropping unknown promisor field %q\n", tok))
		}
	}
	return fields
}

func isValidPromisorRemoteName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") {
		return false
	}
	_, err := refspec.Parse("refs/heads/test:refs/remotes/"+name+"/test", refspec.ModeFetch, object.SHA1)
	return err == nil
}

func hasControlByte(s string) bool {
	for i := range len(s) {
		if s[i] < 32 || s[i] == 127 {
			return true
		}
	}
	return false
}

// TranslatePromisorSettings translates `promisor.acceptFromServer`,
// `promisor.acceptFromServerUrl`, `promisor.checkFields`,
// `promisor.storeFields`, and configured promisor `[remote "<name>"]` stanzas
// into pure typed [TranslatedPromisorSettings] using [wildmatch] component
// globbing.
func TranslatePromisorSettings(
	ctx context.Context,
	view *config.View,
	format object.Format,
	events transport.EventSink,
) (TranslatedPromisorSettings, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslatePromisorSettings is misuse")
	}
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return TranslatedPromisorSettings{}, &object.InvalidIDError{Format: format}
	}
	if err := ctx.Err(); err != nil {
		return TranslatedPromisorSettings{}, err
	}

	opts := transport.DefaultPromisorAcceptOptions()
	opts.Format = format
	opts.GlobCompiler = wildmatch.Compiler()
	opts.Events = events

	remotes, err := TranslateRemotes(ctx, view, ResolveOptions{Format: format})
	if err != nil {
		return TranslatedPromisorSettings{}, err
	}

	var configured []transport.ConfiguredPromisorRemote
	for _, r := range remotes {
		firstURL := ""
		if u, ok := r.EffectiveFetchURL(); ok {
			firstURL = u.Effective
		}
		if r.Promisor || r.HasPartialCloneFilter || firstURL != "" {
			configured = append(configured, transport.ConfiguredPromisorRemote{
				Name:               r.Name,
				URL:                firstURL,
				Promisor:           r.Promisor || r.HasPartialCloneFilter,
				PartialCloneFilter: r.PartialCloneFilter,
				Token:              r.Token,
			})
		}
	}

	if view != nil {
		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "promisor" || entry.Key.HasSubsection() {
				continue
			}
			keyStr := entry.Key.String()
			switch entry.Key.Name() {
			case "acceptfromserver":
				val, vErr := entry.StringValue()
				if vErr != nil {
					return TranslatedPromisorSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
				}
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "", "none":
					opts.Policy = transport.PromisorAcceptNone
				case "all":
					opts.Policy = transport.PromisorAcceptAll
				case "knownname":
					opts.Policy = transport.PromisorAcceptKnownName
				case "knownurl":
					opts.Policy = transport.PromisorAcceptKnownURL
				default:
					opts.Policy = transport.PromisorAcceptNone
					emitNotice(events, "promisor", fmt.Sprintf("warning: unknown promisor.acceptFromServer %q; treating as none\n", val))
				}

			case "checkfields":
				val, vErr := entry.StringValue()
				if vErr != nil {
					return TranslatedPromisorSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
				}
				opts.CheckFields = parsePromisorFieldList(val, "promisor.checkFields", events)

			case "storefields":
				val, vErr := entry.StringValue()
				if vErr != nil {
					return TranslatedPromisorSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
				}
				opts.StoreFields = parsePromisorFieldList(val, "promisor.storeFields", events)

			case "acceptfromserverurl":
				val, vErr := entry.StringValue()
				if vErr != nil {
					return TranslatedPromisorSettings{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, vErr.Error(), vErr)
				}
				rule, ok := parsePromisorAllowURLEntry(val, events)
				if ok {
					opts.AllowURLs = append(opts.AllowURLs, rule)
				}
			}
		}
	}

	return TranslatedPromisorSettings{
		AcceptOptions:     opts,
		ConfiguredRemotes: configured,
	}, nil
}

func parsePromisorAllowURLEntry(raw string, events transport.EventSink) (transport.PromisorAllowURLRule, bool) {
	if raw == "" || hasControlByte(raw) {
		emitNotice(events, "promisor.acceptFromServerUrl", "warning: dropping empty or control-byte promisor.acceptFromServerUrl entry\n")
		return transport.PromisorAllowURLRule{}, false
	}
	var localName string
	patternStr := raw
	if eqIdx := strings.IndexByte(raw, '='); eqIdx >= 0 {
		schemeIdx := strings.Index(raw, "://")
		if schemeIdx < 0 || eqIdx < schemeIdx {
			localName = raw[:eqIdx]
			patternStr = raw[eqIdx+1:]
			if !isValidPromisorRemoteName(localName) {
				emitNotice(events, "promisor.acceptFromServerUrl", fmt.Sprintf("warning: dropping promisor.acceptFromServerUrl with invalid remote name %q\n", localName))
				return transport.PromisorAllowURLRule{}, false
			}
		}
	}
	if patternStr == "" || hasControlByte(patternStr) {
		emitNotice(events, "promisor.acceptFromServerUrl", "warning: dropping malformed promisor.acceptFromServerUrl pattern\n")
		return transport.PromisorAllowURLRule{}, false
	}
	// Verify URL pattern normalises cleanly when wildcards are replaced with safe
	// ASCII placeholders.
	probe := strings.NewReplacer("*", "wildcard", "?", "x", "[", "a", "]", "b").Replace(patternStr)
	if _, err := urlpolicy.NormalizeURLPattern(probe); err != nil {
		emitNotice(events, "promisor.acceptFromServerUrl", fmt.Sprintf("warning: dropping unnormalizable promisor.acceptFromServerUrl %q\n", urlpolicy.RedactURL(patternStr)))
		return transport.PromisorAllowURLRule{}, false
	}
	return transport.PromisorAllowURLRule{
		LocalName:  localName,
		URLPattern: patternStr,
	}, true
}

// ProposePromisorEdits translates proposed promisor remote edits into pure
// backend-agnostic [config.EditOp] mutations without touching disk.
func ProposePromisorEdits(edits []transport.ProposedPromisorEdit) ([]config.EditOp, error) {
	if len(edits) == 0 {
		return nil, nil
	}
	ops := make([]config.EditOp, 0, len(edits))
	for _, pe := range edits {
		k, err := config.NewKey("remote", pe.RemoteName, pe.Field.String())
		if err != nil {
			return nil, err
		}
		ops = append(ops, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   k,
			Value: pe.Value,
		})
	}
	return ops, nil
}

// ApplyProposedPromisorEdits applies proposed promisor configuration edits to
// targetPath atomically under lockfile protection (`<targetPath>.lock`),
// registering `remote.<name>.promisor=true` (and optional URL) when ingestion
// relies on an unrecorded remote.
func ApplyProposedPromisorEdits(
	ctx context.Context,
	targetPath string,
	edits []transport.ProposedPromisorEdit,
	opts file.EditOptions,
) error {
	if ctx == nil {
		panic("config/remote: nil context.Context in ApplyProposedPromisorEdits is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ops, err := ProposePromisorEdits(edits)
	if err != nil || len(ops) == 0 {
		return err
	}
	_, err = file.EditFile(ctx, targetPath, opts, ops...)
	return err
}

// PartialCloneRegistration holds the proposed configuration edits registering a
// newly filtered remote as a promisor remote and enabling the repository's
// `extensions.partialclone` extension after a successful filtered fetch.
type PartialCloneRegistration struct {
	Edits []config.EditOp
}

// ProposePartialCloneRegistration computes the configuration edits required
// after a successful filtered fetch (`filterSpelling != ""`) from a named
// remote that is not yet configured as a promisor remote, preserving `auto` as
// `"auto"` and leaving any existing `remote.<name>.partialclonefilter`
// unchanged.
func ProposePartialCloneRegistration(rem Config, filterSpelling string) PartialCloneRegistration {
	if rem.Name == "" || filterSpelling == "" || rem.Promisor {
		return PartialCloneRegistration{}
	}
	var edits []config.EditOp
	edits = append(edits, config.EditOp{
		Kind:  config.EditReplaceAll,
		Key:   config.MustNewKey("remote", rem.Name, "promisor"),
		Value: "true",
	})
	if !rem.HasPartialCloneFilter {
		edits = append(edits, config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("remote", rem.Name, "partialclonefilter"),
			Value: filterSpelling,
		})
	}
	edits = append(edits,
		config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("core", "", "repositoryformatversion"),
			Value: "1",
		},
		config.EditOp{
			Kind:  config.EditReplaceAll,
			Key:   config.MustNewKey("extensions", "", "partialclone"),
			Value: rem.Name,
		},
	)
	return PartialCloneRegistration{Edits: edits}
}
