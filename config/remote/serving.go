package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/archive"
)

// DefaultReceiveUnpackLimit and DefaultFastImportUnpackLimit define the
// compatibility 100-object threshold.
const (
	DefaultReceiveUnpackLimit    = 100
	DefaultFastImportUnpackLimit = 100
	DefaultTarUmask              = 0o002
)

func resolveServingNamespacePrefix(rawNamespace string) (string, error) {
	pfx, err := repo.ResolveNamespacePrefix(rawNamespace)
	if err != nil {
		reason := err.Error()
		var ce *config.ConversionError
		if errors.As(err, &ce) && ce != nil && ce.Detail != "" {
			reason = ce.Detail
		}
		return "", &transport.InvalidServingPolicyError{
			Field:  "GIT_NAMESPACE",
			Value:  rawNamespace,
			Reason: reason,
			Cause:  err,
		}
	}
	return pfx.String(), nil
}

func parseServingHideRefRules(view *config.View, section string) ([]refpolicy.HideRefRule, error) {
	rules, err := repo.TranslateHideRefRules(view, section)
	if err != nil {
		var ce *config.ConversionError
		if errors.As(err, &ce) && ce != nil {
			if ce.Valueless {
				return nil, &InvalidConfigError{
					Key:    ce.Key.String(),
					Origin: ce.Origin,
					Reason: ce.Detail,
				}
			}
			return nil, wrapConversionErr(ce.Key.String(), ce.Value, ce.Origin, ce.Error(), err)
		}
		return nil, err
	}
	return rules, nil
}

type filteredReferenceSource struct {
	inner     transport.ReferenceSource
	nsPrefix  string
	hideRules []refpolicy.HideRefRule
}

func (f *filteredReferenceSource) fullName(stripped string) string {
	if f.nsPrefix == "" {
		return stripped
	}
	return f.nsPrefix + stripped
}

func (f *filteredReferenceSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if refpolicy.IsReferenceHidden(name.String(), f.fullName(name.String()), f.hideRules) {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return f.inner.Lookup(ctx, name)
}

func (f *filteredReferenceSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return f.inner.Each(ctx, prefix, func(r reference.Ref) error {
		if refpolicy.IsReferenceHidden(r.Name, f.fullName(r.Name), f.hideRules) {
			return nil
		}
		return fn(r)
	})
}

func (f *filteredReferenceSource) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ps, ok := f.inner.(reference.PeeledScanner); ok {
		return ps.EachPeeled(ctx, prefix, func(r reference.Ref) error {
			if refpolicy.IsReferenceHidden(r.Name, f.fullName(r.Name), f.hideRules) {
				return nil
			}
			return fn(r)
		})
	}
	return f.Each(ctx, prefix, fn)
}

type readOnlyNamespacedSource struct {
	inner  transport.ReferenceSource
	prefix string
}

func wrapNamespacedReferenceSource(src transport.ReferenceSource, pfx namespace.Prefix) transport.ReferenceSource {
	if src == nil || pfx.IsZero() {
		return src
	}
	if rs, ok := src.(reference.Store); ok {
		return namespace.Wrap(rs, pfx)
	}
	return &readOnlyNamespacedSource{
		inner:  src,
		prefix: pfx.String(),
	}
}

func (s *readOnlyNamespacedSource) mapRefValue(tenantName reference.Name, rawVal reference.Value) (reference.Value, error) {
	if !rawVal.IsSymbolic() {
		return rawVal, nil
	}
	rawTarget := rawVal.Target().String()
	strippedTarget, ok := strings.CutPrefix(rawTarget, s.prefix)
	if !ok || strippedTarget == "" {
		return reference.Value{}, &reference.CorruptError{
			Location: tenantName.String(),
			Detail:   "symbolic reference points outside namespace",
		}
	}
	tn, err := reference.NewName(strippedTarget)
	if err != nil {
		return reference.Value{}, &reference.CorruptError{
			Location: tenantName.String(),
			Detail:   err.Error(),
		}
	}
	return reference.NewSymbolic(tn)
}

func (s *readOnlyNamespacedSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	full, err := reference.NewName(s.prefix + name.String())
	if err != nil {
		return reference.Value{}, err
	}
	val, err := s.inner.Lookup(ctx, full)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return reference.Value{}, &reference.NotExistError{Name: name}
		}
		return reference.Value{}, err
	}
	return s.mapRefValue(name, val)
}

func (s *readOnlyNamespacedSource) transformEntry(r reference.Ref) (reference.Ref, bool) {
	stripped, ok := strings.CutPrefix(r.Name, s.prefix)
	if !ok || stripped == "" {
		return reference.Ref{}, false
	}
	tn, err := reference.NewName(stripped)
	if err != nil {
		return reference.Ref{
			Name:         stripped,
			Broken:       true,
			BrokenDetail: err.Error(),
		}, true
	}
	if r.Broken {
		r.Name = stripped
		r.ValidName = tn
		return r, true
	}
	mappedVal, mErr := s.mapRefValue(tn, r.Value)
	if mErr != nil {
		return reference.Ref{
			Name:         stripped,
			ValidName:    tn,
			Broken:       true,
			BrokenDetail: mErr.Error(),
		}, true
	}
	r.Name = stripped
	r.ValidName = tn
	r.Value = mappedVal
	return r, true
}

func (s *readOnlyNamespacedSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.inner.Each(ctx, s.prefix+prefix, func(r reference.Ref) error {
		tr, ok := s.transformEntry(r)
		if !ok {
			return nil
		}
		return fn(tr)
	})
}

func (s *readOnlyNamespacedSource) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ps, ok := s.inner.(reference.PeeledScanner); ok {
		return ps.EachPeeled(ctx, s.prefix+prefix, func(r reference.Ref) error {
			tr, ok := s.transformEntry(r)
			if !ok {
				return nil
			}
			return fn(tr)
		})
	}
	return s.Each(ctx, prefix, fn)
}

// TranslateUploadPackInputs configures [TranslateUploadPackOptions] using plain
// scalar fields paired with [DefaultTranslateUploadPackInputs].
type TranslateUploadPackInputs struct {
	View               *config.View
	Environment        host.Environment
	Format             object.Format
	Objects            object.Reader
	References         transport.ReferenceSource
	ProtocolVersion    transport.ProtocolVersion
	Kind               transport.ConversationKind
	UseNativeAuthority bool
	SessionID          string
	WorkingDir         string
	Authorizer         host.ProgramAuthorizer
	Streamer           host.ProgramStreamer
	Events             transport.EventSink
}

// DefaultTranslateUploadPackInputs returns standard [TranslateUploadPackInputs]
// with `Format: object.SHA1`.
func DefaultTranslateUploadPackInputs() TranslateUploadPackInputs {
	return TranslateUploadPackInputs{
		Format: object.SHA1,
	}
}

// TranslateUploadPackOptions translates `uploadpack.*`, `transfer.*`,
// `uploadpackfilter.*`, `lsrefs.unborn`, `promisor.advertise`,
// `promisor.sendFields`, and `GIT_NAMESPACE` into pure
// [transport.UploadPackOptions] without core configuration reads.
func TranslateUploadPackOptions(ctx context.Context, in TranslateUploadPackInputs) (transport.UploadPackOptions, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslateUploadPackOptions is misuse")
	}
	format := in.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return transport.UploadPackOptions{}, &object.InvalidIDError{Format: in.Format}
	}
	if err := ctx.Err(); err != nil {
		return transport.UploadPackOptions{}, err
	}

	nsPrefix, err := resolveServingNamespacePrefix(in.Environment.Getenv("GIT_NAMESPACE"))
	if err != nil {
		return transport.UploadPackOptions{}, err
	}
	hideRules, err := parseServingHideRefRules(in.View, "uploadpack")
	if err != nil {
		return transport.UploadPackOptions{}, err
	}

	var baseRefs transport.ReferenceSource = in.References
	if nsPrefix != "" && in.References != nil {
		pfx, nErr := namespace.NewPrefix(nsPrefix)
		if nErr != nil {
			return transport.UploadPackOptions{}, &transport.InvalidServingPolicyError{
				Service: transport.ServiceUploadPack,
				Field:   "GIT_NAMESPACE",
				Reason:  nErr.Error(),
				Cause:   nErr,
			}
		}
		baseRefs = wrapNamespacedReferenceSource(in.References, pfx)
	}
	var visibleRefs transport.ReferenceSource = baseRefs
	if len(hideRules) > 0 && baseRefs != nil {
		visibleRefs = &filteredReferenceSource{
			inner:     baseRefs,
			nsPrefix:  nsPrefix,
			hideRules: hideRules,
		}
	}

	opts := transport.DefaultUploadPackOptions()
	opts.Format = format
	opts.Objects = in.Objects
	opts.References = visibleRefs
	opts.Events = in.Events

	var (
		allowTip       bool
		allowReachable bool
		allowAny       bool
		filterAllow    = true
		hasFilterAllow bool
		upAllowFilter  bool
		hasUpFilter    bool
		promAdvertise  bool
		sendFieldRaws  []string
		hookTimeout    time.Duration
	)

	if in.View != nil {
		entries, _ := in.View.Entries()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return transport.UploadPackOptions{}, err
			}
			sec := entry.Key.Section()
			sub := entry.Key.Subsection()
			hasSub := entry.Key.HasSubsection()
			name := entry.Key.Name()
			keyStr := entry.Key.String()

			switch {
			case sec == "uploadpack" && !hasSub:
				switch name {
				case "allowtipsha1inwant":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					allowTip = b
				case "allowreachablesha1inwant":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					allowReachable = b
				case "allowanysha1inwant":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					allowAny = b
				case "allowfilter":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					upAllowFilter = b
					hasUpFilter = true
				case "allowrefinwant":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					opts.Features.RefInWant = b
				case "keepalive":
					if _, iErr := entry.Int64(); iErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
				case "timeout":
					v, iErr := entry.Int64()
					if iErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
					if v > 0 {
						hookTimeout = time.Duration(v) * time.Second
					}
				}

			case sec == "uploadpackfilter" && !hasSub && name == "allow":
				b, bErr := entry.Bool()
				if bErr != nil {
					return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				filterAllow = b
				hasFilterAllow = true

			case sec == "uploadpackfilter" && hasSub && strings.EqualFold(sub, "tree") && name == "maxdepth":
				v, iErr := entry.Int64()
				if iErr != nil {
					return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
				}
				if v < 0 {
					return transport.UploadPackOptions{}, &InvalidConfigError{Key: keyStr, Value: entry.Value, Origin: entry.Origin, Reason: "negative uploadpackfilter.tree.maxDepth"}
				}
				opts.Features.MaxFilterTreeDepth = opt.Of(int(v))

			case sec == "transfer" && !hasSub:
				switch name {
				case "advertiseobjectinfo":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					opts.Features.ObjectInfo = b
				case "advertisesid":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					if b {
						opts.Features.SessionID = cmp.Or(in.SessionID, "git-go")
					}
				}

			case sec == "lsrefs" && !hasSub && name == "unborn":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "advertise", "allow":
					opts.Features.LsRefsUnborn = true
				case "ignore":
					opts.Features.LsRefsUnborn = false
				default:
					return transport.UploadPackOptions{}, &InvalidConfigError{
						Key:    keyStr,
						Value:  val,
						Origin: entry.Origin,
						Reason: fmt.Sprintf("invalid lsrefs.unborn %q (want advertise, allow, or ignore)", val),
					}
				}

			case sec == "promisor" && !hasSub:
				switch name {
				case "advertise":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					promAdvertise = b
				case "sendfields":
					val, sErr := entry.StringValue()
					if sErr != nil {
						return transport.UploadPackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
					}
					sendFieldRaws = append(sendFieldRaws, val)
				}
			}
		}
	}

	if hasUpFilter {
		opts.Features.Filter = upAllowFilter && (!hasFilterAllow || filterAllow)
	} else if hasFilterAllow {
		opts.Features.Filter = filterAllow
	}

	// select uniform IDPolicy or NativeUploadAuthority!
	if in.UseNativeAuthority {
		opts.NativeAuthority = &transport.NativeUploadAuthority{
			AllReferences: baseRefs,
			IsHidden: transport.RefPredicateFunc(func(n reference.Name) bool {
				return refpolicy.IsReferenceHidden(n.String(), fullNameForNS(nsPrefix, n.String()), hideRules)
			}),
			AllowTipSHA1InWant:       allowTip,
			AllowReachableSHA1InWant: allowReachable,
			AllowAnySHA1InWant:       allowAny,
		}
	} else {
		// Uniform served-view authority:
		// If hidden refs exist and allowTip/allowReachable is enabled without allowAny,
		// hidden-tip / hidden-history permission is unrepresentable by the uniform view -> refuse!
		hasHiddenRefs, hErr := anyHiddenReferenceExists(ctx, baseRefs, nsPrefix, hideRules)
		if hErr != nil {
			return transport.UploadPackOptions{}, hErr
		}
		if (allowTip || allowReachable) && !allowAny && hasHiddenRefs {
			return transport.UploadPackOptions{}, &transport.InvalidServingPolicyError{
				Service: transport.ServiceUploadPack,
				Field:   "IDPolicy",
				Reason:  "allowTipSHA1InWant/allowReachableSHA1InWant over hidden references cannot be represented under uniform served-view authority without NativeUploadAuthority",
			}
		}
		switch {
		case allowAny || in.ProtocolVersion == transport.ProtocolV2:
			opts.IDPolicy = transport.IDPolicyAnythingInStore
		case in.Kind == transport.ConversationStateless || allowReachable:
			opts.IDPolicy = transport.IDPolicyWithinView
		default:
			opts.IDPolicy = transport.IDPolicyTipsOnly
		}
	}

	// protected scopes only!
	hookProv, hasHook, err := ResolvePackObjectsHook(in.View, in.Environment, in.WorkingDir, hookTimeout, in.Authorizer, in.Streamer)
	if err != nil {
		return transport.UploadPackOptions{}, err
	}
	if hasHook {
		opts.PackProvider = hookProv
	}

	if promAdvertise && in.View != nil {
		sendFields := parsePromisorFieldList(strings.Join(sendFieldRaws, ","), "promisor.sendFields", in.Events)
		rems, rErr := TranslateRemotes(ctx, in.View, ResolveOptions{Format: format})
		if rErr != nil {
			return transport.UploadPackOptions{}, rErr
		}
		var advList []transport.PromisorRemoteInfo
		for _, r := range rems {
			if !r.Promisor && !r.HasPartialCloneFilter {
				continue
			}
			u, hasU := r.EffectiveFetchURL()
			if !hasU || u.Effective == "" {
				continue
			}
			rec := transport.PromisorRemoteInfo{
				Name: r.Name,
				URL:  u.Effective,
			}
			for _, sf := range sendFields {
				switch sf {
				case transport.PromisorFieldPartialCloneFilter:
					if r.PartialCloneFilter != "" {
						rec.PartialCloneFilter = r.PartialCloneFilter
					}
				case transport.PromisorFieldToken:
					if r.Token != "" {
						rec.Token = r.Token
					}
				}
			}
			advList = append(advList, rec)
		}
		if len(advList) > 0 {
			opts.Features.PromisorRemotes = advList
		}
	}

	opts.SparsePatternParser = wildmatch.PathPatternParser(wildmatch.PathPatternOptions{})

	return opts, nil
}

func fullNameForNS(nsPrefix, stripped string) string {
	if nsPrefix == "" {
		return stripped
	}
	return nsPrefix + stripped
}

var errFoundHiddenRef = errors.New("found hidden ref")

func anyHiddenReferenceExists(ctx context.Context, baseRefs transport.ReferenceSource, nsPrefix string, rules []refpolicy.HideRefRule) (bool, error) {
	if baseRefs == nil || len(rules) == 0 {
		return false, nil
	}
	err := baseRefs.Each(ctx, "", func(r reference.Ref) error {
		if refpolicy.IsReferenceHidden(r.Name, fullNameForNS(nsPrefix, r.Name), rules) {
			return errFoundHiddenRef
		}
		return nil
	})
	if errors.Is(err, errFoundHiddenRef) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// ResolveHTTPCommitterIdentity derives the reflog committer identity for HTTP
// `receive-pack` serving when neither `GIT_COMMITTER_NAME` nor
// `GIT_COMMITTER_EMAIL` is set in `e`, using `remoteUser` (`"anonymous"` when
// empty) and `<name>@http.<remoteAddr>` (`"(none)"` when `remoteAddr` is
// empty), preserving explicit `GIT_COMMITTER_*` / `user.*` identity variables
// when present and filling any missing component from the sanitized HTTP peer
// fields.
func ResolveHTTPCommitterIdentity(
	view *config.View,
	e host.Environment,
	remoteUser string,
	remoteAddr string,
) (object.Identity, error) {
	_, hasName := e.LookupEnv("GIT_COMMITTER_NAME")
	_, hasEmail := e.LookupEnv("GIT_COMMITTER_EMAIL")
	now := e.Now()

	cleanUser := cmp.Or(repo.SanitizeIdentityField(cmp.Or(remoteUser, e.Getenv("REMOTE_USER"))), "anonymous")
	cleanAddr := cmp.Or(repo.SanitizeIdentityField(cmp.Or(remoteAddr, e.Getenv("REMOTE_ADDR"))), "(none)")
	httpFallback := object.Identity{
		Name:  cleanUser,
		Email: cleanUser + "@http." + cleanAddr,
	}

	if hasName || hasEmail {
		resolver := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
			Environment:     e,
			ConfigView:      view,
			DefaultIdentity: opt.Of(httpFallback),
		})
		id, err := resolver.ResolveIdentity(repo.IdentityResolveRequest{
			Operation: "receive-pack",
			Role:      repo.RoleCommitter,
			When:      now,
		})
		if err == nil {
			return id, nil
		}
		// If user.useConfigOnly blocked fallback for the unset half while the other half was supplied via GIT_COMMITTER_*, fill from httpFallback!
		var noID *repo.NoIdentityError
		if !errors.As(err, &noID) {
			return object.Identity{}, err
		}
		nameVal := httpFallback.Name
		if hasName {
			if s := repo.SanitizeIdentityField(e.Getenv("GIT_COMMITTER_NAME")); s != "" {
				nameVal = s
			}
		}
		emailVal := httpFallback.Email
		if hasEmail {
			if s := repo.SanitizeIdentityField(e.Getenv("GIT_COMMITTER_EMAIL")); s != "" {
				emailVal = s
			}
		}
		_, offSec := now.Zone()
		return object.Identity{
			Name:  nameVal,
			Email: emailVal,
			When: object.RecordedTime{
				Seconds:       now.Unix(),
				OffsetMinutes: int16(offSec / 60),
			},
		}, nil
	}

	_, offSec := now.Zone()
	return object.Identity{
		Name:  httpFallback.Name,
		Email: httpFallback.Email,
		When: object.RecordedTime{
			Seconds:       now.Unix(),
			OffsetMinutes: int16(offSec / 60),
		},
	}, nil
}

// TranslateReceivePackInputs configures [TranslateReceivePackOptions] using
// plain scalar fields paired with [DefaultTranslateReceivePackInputs].
type TranslateReceivePackInputs struct {
	View               *config.View
	Environment        host.Environment
	Format             object.Format
	Objects            object.Reader
	Persister          object.Persister
	References         reference.Store
	Registry           repository.WorktreeRegistry
	GitDir             string
	CommonDir          string
	WorkingDir         string
	RepositoryArgument string
	BehindHTTP         bool
	AuthenticatedUser  string
	PeerAddress        string
	HostMaxPackBytes   uint64
	Authorizer         host.ProgramAuthorizer
	Streamer           host.ProgramStreamer
	HookMaterializer   transport.QuarantineDirectoryMaterializer
	HostFiles          config.HostFileReader
	Events             transport.EventSink
}

// DefaultTranslateReceivePackInputs returns standard
// [TranslateReceivePackInputs] with `Format: object.SHA1`, a 2 GiB host pack
// cap, and hermetic host-file isolation (`HostFiles == nil`).
func DefaultTranslateReceivePackInputs() TranslateReceivePackInputs {
	return TranslateReceivePackInputs{
		Format:           object.SHA1,
		HostMaxPackBytes: 2 << 30,
	}
}

// TranslateReceivePackOptions translates `receive.*`, `transfer.*`,
// `GIT_NAMESPACE`, installed receive/`proc-receive` hooks, verbatim push-cert
// nonce repository identity, `maxInputSize`, `unpackLimit`, and HTTP committer
// identity into pure [transport.ReceivePackOptions].
func TranslateReceivePackOptions(ctx context.Context, in TranslateReceivePackInputs) (transport.ReceivePackOptions, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslateReceivePackOptions is misuse")
	}
	format := in.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return transport.ReceivePackOptions{}, &object.InvalidIDError{Format: in.Format}
	}
	if err := ctx.Err(); err != nil {
		return transport.ReceivePackOptions{}, err
	}

	nsPrefix, err := resolveServingNamespacePrefix(in.Environment.Getenv("GIT_NAMESPACE"))
	if err != nil {
		return transport.ReceivePackOptions{}, err
	}
	hideRules, err := parseServingHideRefRules(in.View, "receive")
	if err != nil {
		return transport.ReceivePackOptions{}, err
	}

	var baseRefs transport.ReferenceSource = in.References
	var upd reference.Updater = in.References
	if nsPrefix != "" && in.References != nil {
		pfx, nErr := namespace.NewPrefix(nsPrefix)
		if nErr != nil {
			return transport.ReceivePackOptions{}, &transport.InvalidServingPolicyError{
				Service: transport.ServiceReceivePack,
				Field:   "GIT_NAMESPACE",
				Reason:  nErr.Error(),
				Cause:   nErr,
			}
		}
		nsStore := namespace.Wrap(in.References, pfx)
		baseRefs = nsStore
		upd = nsStore
	}
	var visibleRefs transport.ReferenceSource = baseRefs
	if len(hideRules) > 0 && baseRefs != nil {
		visibleRefs = &filteredReferenceSource{
			inner:     baseRefs,
			nsPrefix:  nsPrefix,
			hideRules: hideRules,
		}
	}

	opts := transport.DefaultReceivePackOptions()
	opts.Format = format
	opts.Objects = in.Objects
	opts.Persister = in.Persister
	opts.References = visibleRefs
	opts.AllReferences = baseRefs
	opts.Updater = upd
	opts.IDPolicy = transport.IDPolicyAnythingInStore
	opts.UnpackLimit = DefaultReceiveUnpackLimit
	opts.Features.Atomic = true
	opts.Limits.MaxPackBytes = in.HostMaxPackBytes
	opts.Events = in.Events

	// Refuse pushes targeting hidden names.
	if len(hideRules) > 0 {
		opts.NamePolicy = transport.NamePolicyFunc(func(_ context.Context, req transport.NameCheckRequest) error {
			if refpolicy.IsReferenceHidden(req.Name.String(), fullNameForNS(nsPrefix, req.Name.String()), hideRules) {
				return errors.New("deny updating a hidden ref")
			}
			return nil
		})
	}

	var (
		denyDeletes        bool
		denyNonFF          bool
		updateBranchPolicy = transport.CheckedOutRefuse
		deleteBranchPolicy = transport.CheckedOutRefuse
		recvFsck           bool
		hasRecvFsck        bool
		transferFsck       bool
		hasTransferFsck    bool
		fsckOverrides      = make(map[check.ID]check.Severity)
		fsckSkipEntries    []config.Entry
		recvUnpack         int
		hasRecvUnpack      bool
		transferUnpack     int
		hasTransferUnpack  bool
		nonceSeed          string
		nonceSlop          int64
	)

	if in.View != nil {
		entries, _ := in.View.Entries()
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return transport.ReceivePackOptions{}, err
			}
			sec := entry.Key.Section()
			sub := entry.Key.Subsection()
			hasSub := entry.Key.HasSubsection()
			name := entry.Key.Name()
			keyStr := entry.Key.String()

			switch {
			case sec == "receive" && !hasSub:
				switch name {
				case "denydeletes":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					denyDeletes = b
				case "denynonfastforwards":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					denyNonFF = b
				case "denycurrentbranch":
					pol, pErr := parseCheckedOutPolicyEntry(entry, true)
					if pErr != nil {
						return transport.ReceivePackOptions{}, pErr
					}
					updateBranchPolicy = pol
				case "denydeletecurrent":
					pol, pErr := parseCheckedOutPolicyEntry(entry, false)
					if pErr != nil {
						return transport.ReceivePackOptions{}, pErr
					}
					deleteBranchPolicy = pol
				case "fsckobjects":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					recvFsck = b
					hasRecvFsck = true
				case "maxinputsize":
					v, iErr := entry.Int64()
					if iErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
					if v < 0 {
						return transport.ReceivePackOptions{}, &InvalidConfigError{Key: keyStr, Value: entry.Value, Origin: entry.Origin, Reason: "negative receive.maxInputSize"}
					}
					// `0` means no additional config cap, retaining the explicit host bound!
					if v > 0 && uint64(v) < opts.Limits.MaxPackBytes {
						opts.Limits.MaxPackBytes = uint64(v)
					}
				case "unpacklimit":
					v, iErr := entry.Int64()
					if iErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
					recvUnpack = int(v)
					hasRecvUnpack = true
				case "advertiseatomic":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					opts.Features.Atomic = b
				case "advertisepushoptions":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					opts.Features.PushOptions = b
				case "certnonceseed":
					s, sErr := entry.StringValue()
					if sErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
					}
					nonceSeed = s
				case "certnonceslop":
					v, iErr := entry.Int64()
					if iErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
					nonceSlop = v
				case "shallowupdate":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					opts.Features.AllowShallowUpdate = b
				case "keepalive":
					if _, iErr := entry.Int64(); iErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
				}

			case sec == "receive" && hasSub && strings.EqualFold(sub, "fsck"):
				if name == "skiplist" {
					fsckSkipEntries = append(fsckSkipEntries, entry)
					continue
				}
				sevRaw, sErr := entry.StringValue()
				if sErr != nil {
					return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				if err := applyFsckMsgOverride(name, sevRaw, keyStr, entry.Origin, fsckOverrides, in.Events); err != nil {
					return transport.ReceivePackOptions{}, err
				}

			case sec == "transfer" && !hasSub:
				switch name {
				case "fsckobjects":
					b, bErr := entry.Bool()
					if bErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
					}
					transferFsck = b
					hasTransferFsck = true
				case "unpacklimit":
					v, iErr := entry.Int64()
					if iErr != nil {
						return transport.ReceivePackOptions{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, iErr.Error(), iErr)
					}
					transferUnpack = int(v)
					hasTransferUnpack = true
				}
			}
		}
	}

	if hasRecvUnpack {
		opts.UnpackLimit = recvUnpack
	} else if hasTransferUnpack {
		opts.UnpackLimit = transferUnpack
	}
	if opts.UnpackLimit < 0 {
		opts.UnpackLimit = 0
	}

	// Nonce options with verbatim `RepositoryArgument` identity and native Git
	// HMAC key/message order for mixed-fleet stateless HTTP receive-pack parity.
	if nonceSeed != "" {
		opts.Nonce = transport.PushCertNonceOptions{
			Secret:      []byte(nonceSeed),
			Identity:    cmp.Or(in.RepositoryArgument, in.GitDir, in.CommonDir),
			SlopSeconds: nonceSlop,
			Clock:       in.Environment.ObjectClock(),
			Codec:       transport.GitCompatNonceCodec(),
		}
	}

	// Compose verdicts: fsck checker + denyDeletes + denyNonFastForwards + checkedOutBranch + receive hooks!
	var verdicts []transport.PushVerdict

	enableFsck := false
	if hasRecvFsck {
		enableFsck = recvFsck
	} else if hasTransferFsck {
		enableFsck = transferFsck
	}
	if enableFsck {
		skipIDs, sErr := loadFsckSkipListEntries(ctx, in.Environment, fsckSkipEntries, format, in.HostFiles)
		if sErr != nil {
			return transport.ReceivePackOptions{}, sErr
		}
		chkOpts := buildArrivedObjectCheckOptions(fsckOverrides, skipIDs)
		chkVerdict, cErr := transport.NewArrivedObjectCheckerVerdict(chkOpts)
		if cErr != nil {
			return transport.ReceivePackOptions{}, cErr
		}
		verdicts = append(verdicts, chkVerdict)
	}
	if denyDeletes {
		verdicts = append(verdicts, transport.DenyDeletesVerdict())
	}
	if denyNonFF {
		verdicts = append(verdicts, transport.DenyNonFastForwardsVerdict(nil))
	}

	coVerdict, coErr := transport.NewCheckedOutBranchVerdict(repository.CheckedOutSource(in.Registry), baseRefs, updateBranchPolicy, deleteBranchPolicy)
	if coErr != nil {
		return transport.ReceivePackOptions{}, coErr
	}
	verdicts = append(verdicts, coVerdict)

	hooksResolved, hErr := ResolveReceiveHooks(ctx, ResolveReceiveHooksOptions{
		View:             in.View,
		Environment:      in.Environment,
		GitDir:           in.GitDir,
		CommonDir:        in.CommonDir,
		WorkingDir:       in.WorkingDir,
		Format:           format,
		ForwardToBand2:   true,
		MaxOutputBytes:   64 * 1024,
		IdleTimeout:      5 * time.Minute,
		Authorizer:       in.Authorizer,
		Streamer:         in.Streamer,
		HookMaterializer: in.HookMaterializer,
	})
	if hErr != nil {
		return transport.ReceivePackOptions{}, hErr
	}
	verdicts = append(verdicts, hooksResolved.Hooks.Verdict)
	opts.Verdict = transport.ComposePushVerdicts(verdicts...)
	opts.FallThroughHook = hooksResolved.Hooks.FallThrough
	opts.Notifier = hooksResolved.Hooks.Notifier
	opts.TakeoverSelectors = hooksResolved.TakeoverSelectors
	opts.Takeover = hooksResolved.Takeover

	if in.BehindHTTP {
		comm, idErr := ResolveHTTPCommitterIdentity(in.View, in.Environment, in.AuthenticatedUser, in.PeerAddress)
		if idErr != nil {
			return transport.ReceivePackOptions{}, idErr
		}
		opts.Committer = opt.Of(comm)
	}

	return opts, nil
}

func parseCheckedOutPolicyEntry(entry config.Entry, allowUpdateInstead bool) (transport.CheckedOutBranchPolicy, error) {
	if !entry.Valueless {
		switch strings.ToLower(strings.TrimSpace(entry.Value)) {
		case "refuse":
			return transport.CheckedOutRefuse, nil
		case "warn":
			return transport.CheckedOutWarn, nil
		case "ignore":
			return transport.CheckedOutIgnore, nil
		case "updateinstead":
			if allowUpdateInstead {
				return transport.CheckedOutUpdateInstead, nil
			}
		}
	}
	b, err := entry.Bool()
	if err != nil {
		return 0, &InvalidConfigError{
			Key:    entry.Key.String(),
			Value:  entry.Value,
			Origin: entry.Origin,
			Reason: fmt.Sprintf("invalid %s=%q", entry.Key.String(), entry.Value),
			Cause:  err,
		}
	}
	if b {
		return transport.CheckedOutRefuse, nil
	}
	return transport.CheckedOutIgnore, nil
}

// ArchiveFilterDefinition describes one configured `tar.<format>.*` archive
// format definition.
type ArchiveFilterDefinition struct {
	Format       string
	Command      string
	HasCommand   bool
	RemoteAllow  bool
	HasRemoteCfg bool
	Origin       config.Origin
}

// TranslatedArchiveConfig holds the resolved `tar.umask`,
// `core.bigFileThreshold`, `tar.<format>.command`, and `tar.<format>.remote`
// settings from a [config.View].
type TranslatedArchiveConfig struct {
	TarUmask         int
	BigFileThreshold uint64
	Formats          map[string]ArchiveFilterDefinition
	OfferedRemote    []string
}

// TranslateArchiveConfig translates `tar.umask` (including `"user"` from an
// explicitly supplied `processUmask`), `core.bigFileThreshold`,
// `tar.<format>.command`, and `tar.<format>.remote` without running any
// external program.
func TranslateArchiveConfig(view *config.View, processUmask int) (TranslatedArchiveConfig, error) {
	out := TranslatedArchiveConfig{
		TarUmask:         DefaultTarUmask,
		BigFileThreshold: repo.DefaultBigFileThreshold,
		Formats:          make(map[string]ArchiveFilterDefinition),
	}
	if view != nil {
		lineCfg, err := repo.TranslateLineDiffConfig(view)
		if err != nil {
			return TranslatedArchiveConfig{}, err
		}
		out.BigFileThreshold = lineCfg.BigFileThreshold

		entries, _ := view.Entries()
		for _, entry := range entries {
			if entry.Key.Section() != "tar" {
				continue
			}
			keyStr := entry.Key.String()
			if !entry.Key.HasSubsection() {
				if entry.Key.Name() == "umask" {
					val, sErr := entry.StringValue()
					if sErr != nil {
						return TranslatedArchiveConfig{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
					}
					if strings.EqualFold(strings.TrimSpace(val), "user") {
						if processUmask < 0 || processUmask > 0o777 {
							return TranslatedArchiveConfig{}, &InvalidConfigError{
								Key:    keyStr,
								Value:  val,
								Origin: entry.Origin,
								Reason: "processUmask out of range 0..0777 for tar.umask=user",
							}
						}
						out.TarUmask = processUmask
					} else {
						parsed, pErr := strconv.ParseInt(strings.TrimSpace(val), 8, 32)
						if pErr != nil || parsed < 0 || parsed > 0o777 {
							return TranslatedArchiveConfig{}, &InvalidConfigError{
								Key:    keyStr,
								Value:  val,
								Origin: entry.Origin,
								Reason: fmt.Sprintf("invalid octal tar.umask %q", val),
								Cause:  pErr,
							}
						}
						out.TarUmask = int(parsed)
					}
				}
				continue
			}

			fmtName := entry.Key.Subsection()
			if fmtName == "" {
				continue
			}
			def := out.Formats[fmtName]
			def.Format = fmtName
			def.Origin = entry.Origin

			switch entry.Key.Name() {
			case "command":
				val, sErr := entry.StringValue()
				if sErr != nil {
					return TranslatedArchiveConfig{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, sErr.Error(), sErr)
				}
				if val == "" {
					def.Command = ""
					def.HasCommand = false
				} else {
					def.Command = val
					def.HasCommand = true
				}
			case "remote":
				b, bErr := entry.Bool()
				if bErr != nil {
					return TranslatedArchiveConfig{}, wrapConversionErr(keyStr, entry.Value, entry.Origin, bErr.Error(), bErr)
				}
				def.RemoteAllow = b
				def.HasRemoteCfg = true
			}
			out.Formats[fmtName] = def
		}
	}

	// Build remote format allowlist (`tar`, `tgz`, `tar.gz`, `zip` by default
	// unless `tar.<fmt>.remote=false`, plus custom `remote=true` formats).
	builtins := []string{"tar", "tgz", "tar.gz", "zip"}
	for _, b := range builtins {
		if def, ok := out.Formats[b]; ok && def.HasRemoteCfg && !def.RemoteAllow {
			continue
		}
		out.OfferedRemote = append(out.OfferedRemote, b)
	}
	customNames := make([]string, 0, len(out.Formats))
	for k := range out.Formats {
		if !slices.Contains(builtins, k) {
			customNames = append(customNames, k)
		}
	}
	slices.Sort(customNames)
	for _, cn := range customNames {
		def := out.Formats[cn]
		if def.RemoteAllow && def.HasCommand {
			out.OfferedRemote = append(out.OfferedRemote, cn)
		}
	}
	return out, nil
}

// ResolveArchiveGenerationFormat applies [TranslatedArchiveConfig] to `opts`
// for its requested format:
//   - Under the default confined profile (`archive.ProfileConfinedExport`),
//     selecting any format with a configured `tar.<format>.command` fails as
//     [*archive.InvalidOptionsError] rather than running the command or
//     substituting another format.
//   - Under `archive.ProfileNative`, `"git archive gzip"` selects in-process
//     gzip compression, while any external command constructs an
//     [archive.CustomTarFilter] authorized via `auth` (`RoleArchiveFilter`) and
//     streamed through `streamer` (`<cmd>` with ` -N` appended when compression
//     level `N >= 0` is supplied).
func ResolveArchiveGenerationFormat(
	cfg TranslatedArchiveConfig,
	e host.Environment,
	opts *archive.GenerateOptions,
	auth host.ProgramAuthorizer,
	streamer host.ProgramStreamer,
	events transport.EventSink,
) error {
	if opts == nil {
		return &archive.InvalidOptionsError{Option: "GenerateOptions", Reason: "nil GenerateOptions"}
	}
	opts.TarUmask = cfg.TarUmask
	opts.BigFileThreshold = cfg.BigFileThreshold
	if !opts.Timestamp.IsSet() && opts.Commit == nil && opts.Clock == nil {
		opts.Clock = e.ObjectClock()
	}

	custom := buildCustomTarFilters(cfg, e, auth, streamer, events)
	if len(custom) > 0 {
		opts.CustomFilters = custom
	}

	fmtName := cmp.Or(opts.Format, archive.FormatTar)
	def, hasDef := cfg.Formats[fmtName]
	if !hasDef || !def.HasCommand {
		return nil
	}
	if opts.Profile == archive.ProfileConfinedExport {
		return &archive.InvalidOptionsError{
			Option: "Format",
			Value:  fmtName,
			Reason: fmt.Sprintf("configured archive command filter for %q is refused under confined export profile", fmtName),
		}
	}
	return nil
}

func buildCustomTarFilters(
	cfg TranslatedArchiveConfig,
	e host.Environment,
	auth host.ProgramAuthorizer,
	streamer host.ProgramStreamer,
	events transport.EventSink,
) []archive.CustomTarFilter {
	if len(cfg.Formats) == 0 {
		return nil
	}
	names := make([]string, 0, len(cfg.Formats))
	for k := range cfg.Formats {
		names = append(names, k)
	}
	slices.Sort(names)

	var out []archive.CustomTarFilter
	for _, fmtName := range names {
		def := cfg.Formats[fmtName]
		if !def.HasCommand {
			continue
		}
		if strings.TrimSpace(def.Command) == "git archive gzip" {
			out = append(out, archive.CustomTarFilter{
				Name:          fmtName,
				Command:       def.Command,
				RemoteEnabled: def.RemoteAllow || (!def.HasRemoteCfg && slices.Contains([]string{"tar", "tgz", "tar.gz", "zip"}, fmtName)),
				InProcessGzip: true,
			})
			continue
		}
		defCopy := def
		out = append(out, archive.CustomTarFilter{
			Name:          fmtName,
			Command:       defCopy.Command,
			RemoteEnabled: defCopy.RemoteAllow || (!defCopy.HasRemoteCfg && slices.Contains([]string{"tar", "tgz", "tar.gz", "zip"}, fmtName)),
			Filter:        newExternalArchiveTarFilter(defCopy, e, auth, streamer, events),
		})
	}
	return out
}

func newExternalArchiveTarFilter(
	def ArchiveFilterDefinition,
	e host.Environment,
	auth host.ProgramAuthorizer,
	streamer host.ProgramStreamer,
	events transport.EventSink,
) archive.TarStreamFilter {
	return archive.TarStreamFilterFunc(func(ctx context.Context, fReq archive.TarStreamFilterRequest) error {
		cmdStr := def.Command
		if lvl, ok := fReq.CompressionLevel.Get(); ok && lvl >= 0 {
			cmdStr += " -" + strconv.Itoa(lvl)
		}
		prog, args := "/bin/sh", []string{"-c", cmdStr}
		req := host.ProgramRequest{
			Program:    prog,
			Role:       host.RoleArchiveFilter,
			Args:       args,
			WorkingDir: e.WorkingDir(),
			Env:        flattenEnvironment(e),
			Origin:     def.Origin,
		}
		hasStreamer := streamer != nil
		if fn, ok := streamer.(host.ProgramStreamerFunc); ok && fn == nil {
			hasStreamer = false
		}
		if aErr := host.AuthorizeProgram(ctx, req, auth, hasStreamer); aErr != nil {
			if errors.Is(aErr, host.ErrProgramRefused) {
				return newDualTransportProgramRefusedError(def.Command, string(host.RoleArchiveFilter), args, def.Origin, aErr)
			}
			return aErr
		}

		rp, sErr := streamer.StartProgram(ctx, req)
		if sErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(sErr, host.ErrProgramRefused) {
				return newDualTransportProgramRefusedError(def.Command, string(host.RoleArchiveFilter), args, def.Origin, sErr)
			}
			return &archive.FilterFailedError{
				Filter: def.Command,
				Phase:  "start",
				Cause:  sErr,
			}
		}
		defer func() { _ = rp.Close() }()

		copyErrCh := make(chan error, 1)
		go func() {
			in := rp.Stdin()
			if in == nil {
				copyErrCh <- nil
				return
			}
			var wErr error
			if fReq.WriteTar != nil {
				wErr = fReq.WriteTar(ctx, in)
			}
			cErr := in.Close()
			copyErrCh <- cmp.Or(wErr, cErr)
		}()

		var delivered int64
		var outErr error
		if stdout := rp.Stdout(); stdout != nil {
			delivered, outErr = io.Copy(fReq.Output, stdout)
			_ = stdout.Close()
		}
		if outErr != nil {
			_ = rp.Close()
		}
		inErr := <-copyErrCh
		exitCode, waitErr := rp.Wait()
		sink := fReq.Events
		if sink == nil {
			sink = events
		}
		if rawStderr := rp.Stderr(); len(rawStderr) > 0 {
			emitRedactedProgramStderr(sink, "archive-filter", rawStderr)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if outErr != nil {
			return outErr
		}
		if waitErr == nil && exitCode == 0 && fsio.IsBrokenPipe(inErr) {
			inErr = nil
		}
		if waitErr != nil || exitCode != 0 || inErr != nil {
			return &archive.FilterFailedError{
				Filter:         def.Command,
				Phase:          "run",
				ExitCode:       exitCode,
				BytesDelivered: delivered,
				Cause:          cmp.Or(waitErr, inErr, fmt.Errorf("archive filter exited with status %d", exitCode)),
			}
		}
		return nil
	})
}

// TranslateUploadArchiveInputs configures [TranslateUploadArchiveOptions] using
// plain scalar fields paired with [DefaultTranslateUploadArchiveInputs].
type TranslateUploadArchiveInputs struct {
	View         *config.View
	Environment  host.Environment
	Format       object.Format
	Objects      object.Reader
	References   transport.ReferenceSource
	ProcessUmask int
	Profile      archive.Profile
	HostIDPolicy transport.IDPolicy
	Authorizer   host.ProgramAuthorizer
	Streamer     host.ProgramStreamer
	Events       transport.EventSink
}

// DefaultTranslateUploadArchiveInputs returns standard
// [TranslateUploadArchiveInputs] with `Format: object.SHA1` and `ProcessUmask:
// 0002`.
func DefaultTranslateUploadArchiveInputs() TranslateUploadArchiveInputs {
	return TranslateUploadArchiveInputs{
		Format:       object.SHA1,
		ProcessUmask: DefaultTarUmask,
	}
}

// TranslateUploadArchiveOptions translates `uploadarchive.allowUnreachable`,
// `uploadpack.hideRefs`/`transfer.hideRefs`, `GIT_NAMESPACE`, `tar.umask`,
// `tar.<format>.remote`, and `tar.<format>.command` into pure
// [archive.ServeArchiveOptions].
func TranslateUploadArchiveOptions(ctx context.Context, in TranslateUploadArchiveInputs) (archive.ServeArchiveOptions, error) {
	if ctx == nil {
		panic("config/remote: nil context.Context in TranslateUploadArchiveOptions is misuse")
	}
	format := in.Format
	if format == object.FormatUnset {
		format = object.SHA1
	} else if !format.Valid() {
		return archive.ServeArchiveOptions{}, &object.InvalidIDError{Format: in.Format}
	}
	if err := ctx.Err(); err != nil {
		return archive.ServeArchiveOptions{}, err
	}

	nsPrefix, err := resolveServingNamespacePrefix(in.Environment.Getenv("GIT_NAMESPACE"))
	if err != nil {
		return archive.ServeArchiveOptions{}, err
	}
	hideRules, err := parseServingHideRefRules(in.View, "uploadpack")
	if err != nil {
		return archive.ServeArchiveOptions{}, err
	}

	var baseRefs transport.ReferenceSource = in.References
	if nsPrefix != "" && in.References != nil {
		pfx, nErr := namespace.NewPrefix(nsPrefix)
		if nErr != nil {
			return archive.ServeArchiveOptions{}, &transport.InvalidServingPolicyError{
				Service: transport.ServiceUploadArchive,
				Field:   "GIT_NAMESPACE",
				Reason:  nErr.Error(),
				Cause:   nErr,
			}
		}
		baseRefs = wrapNamespacedReferenceSource(in.References, pfx)
	}
	allowUnreachable := false
	if in.View != nil {
		if ent, ok, _, lErr := config.LookupEffective(*in.View, config.MustNewKey("uploadarchive", "", "allowUnreachable"), config.SelectAllValues()); lErr != nil {
			return archive.ServeArchiveOptions{}, lErr
		} else if ok {
			b, bErr := ent.Bool()
			if bErr != nil {
				return archive.ServeArchiveOptions{}, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, bErr.Error(), bErr)
			}
			allowUnreachable = b
		}
	}

	archCfg, err := TranslateArchiveConfig(in.View, in.ProcessUmask)
	if err != nil {
		return archive.ServeArchiveOptions{}, err
	}

	opts := archive.DefaultServeArchiveOptions()
	opts.Format = format
	opts.Objects = in.Objects
	opts.References = baseRefs
	if len(hideRules) > 0 {
		opts.IsHidden = transport.RefPredicateFunc(func(n reference.Name) bool {
			return refpolicy.IsReferenceHidden(n.String(), fullNameForNS(nsPrefix, n.String()), hideRules)
		})
	}
	opts.Clock = in.Environment.ObjectClock()
	opts.Profile = in.Profile
	opts.TarUmask = archCfg.TarUmask
	opts.BigFileThreshold = archCfg.BigFileThreshold
	opts.OfferedFormats = slices.Clone(archCfg.OfferedRemote)
	opts.CustomFilters = buildCustomTarFilters(archCfg, in.Environment, in.Authorizer, in.Streamer, in.Events)
	opts.Events = in.Events

	if allowUnreachable {
		opts.SyntaxPolicy = archive.SyntaxRevisionExpression
		opts.IDPolicy = transport.IDPolicyAnythingInStore
		if in.HostIDPolicy != transport.IDPolicyUnset && in.HostIDPolicy < opts.IDPolicy {
			opts.IDPolicy = in.HostIDPolicy
		}
	} else {
		opts.SyntaxPolicy = archive.SyntaxRefOrRefPath
		opts.IDPolicy = transport.IDPolicyWithinView
		if in.HostIDPolicy == transport.IDPolicyTipsOnly {
			opts.IDPolicy = transport.IDPolicyTipsOnly
		}
	}

	return opts, nil
}

// TranslateFastImportUnpackLimit resolves `fastimport.unpackLimit`, otherwise
// `transfer.unpackLimit`, otherwise 100 into a plain integer unpack-limit
// value.
func TranslateFastImportUnpackLimit(view *config.View) (int, error) {
	if view == nil {
		return DefaultFastImportUnpackLimit, nil
	}
	if ent, ok, _, err := config.LookupEffective(*view, config.MustNewKey("fastimport", "", "unpackLimit"), config.SelectAllValues()); err != nil {
		return 0, err
	} else if ok {
		v, vErr := ent.Int64()
		if vErr != nil {
			return 0, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, vErr.Error(), vErr)
		}
		if v < 0 {
			return 0, &InvalidConfigError{Key: ent.Key.String(), Value: ent.Value, Origin: ent.Origin, Reason: "negative fastimport.unpackLimit"}
		}
		return int(v), nil
	}
	if ent, ok, _, err := config.LookupEffective(*view, config.MustNewKey("transfer", "", "unpackLimit"), config.SelectAllValues()); err != nil {
		return 0, err
	} else if ok {
		v, vErr := ent.Int64()
		if vErr != nil {
			return 0, wrapConversionErr(ent.Key.String(), ent.Value, ent.Origin, vErr.Error(), vErr)
		}
		if v < 0 {
			return 0, &InvalidConfigError{Key: ent.Key.String(), Value: ent.Value, Origin: ent.Origin, Reason: "negative transfer.unpackLimit"}
		}
		return int(v), nil
	}
	return DefaultFastImportUnpackLimit, nil
}
