package remote

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/static"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

// ErrMutuallyExclusiveFilterSpec reports that both structured Filter and raw
// FilterSpec were populated on [FetchTransferOptions].
var errMutuallyExclusiveFilterSpec = errors.New("Filter and FilterSpec are mutually exclusive")

// IsMutuallyExclusiveFilterSpec reports whether err indicates that structured
// [FetchTransferOptions.Filter] and raw [FetchTransferOptions.FilterSpec] were
// both set.
func IsMutuallyExclusiveFilterSpec(err error) bool {
	return errors.Is(err, errMutuallyExclusiveFilterSpec)
}

// EffectiveFilterSpec validates mutual exclusion between [FetchTransferOptions.Filter]
// and [FetchTransferOptions.FilterSpec] and returns the canonical wire filter
// specification string (or `""` when neither is set).
func (tr FetchTransferOptions) EffectiveFilterSpec() (string, error) {
	if !tr.Filter.IsZero() && tr.FilterSpec != "" {
		return "", errMutuallyExclusiveFilterSpec
	}
	if !tr.Filter.IsZero() {
		return revision.FormatFilterSpec(tr.Filter)
	}
	return tr.FilterSpec, nil
}

// LocalDirDialTarget normalizes a filesystem path into a dial target string
// that [transport.Dial] will not misparse as an SCP-like `host:path` address
// when a relative directory name contains a colon.
func LocalDirDialTarget(path string) string {
	if path == "" || path == "." || path == ".." ||
		strings.HasPrefix(path, "/") || strings.HasPrefix(path, "\\") ||
		strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") ||
		strings.HasPrefix(path, ".\\") || strings.HasPrefix(path, "..\\") {
		return path
	}
	if len(path) >= 3 && ((path[0] >= 'a' && path[0] <= 'z') || (path[0] >= 'A' && path[0] <= 'Z')) &&
		path[1] == ':' && (path[2] == '/' || path[2] == '\\') {
		return path
	}
	if strings.Contains(path, ":") {
		return "./" + path
	}
	return path
}

type headAliasedRefSource struct {
	base    transport.ReferenceSource
	headRef reference.Name
}

var (
	_ transport.ReferenceSource       = headAliasedRefSource{}
	_ reference.PeeledScanner         = headAliasedRefSource{}
	_ reference.DecoratorUnwrapper    = headAliasedRefSource{}
	_ reference.CapabilityInterceptor = headAliasedRefSource{}
	_ reference.CapabilityRestrictor  = headAliasedRefSource{}
)

func (s headAliasedRefSource) UnwrapDecorator() any { return s.base }

func (s headAliasedRefSource) CapabilityRestrictions() reference.CapabilityRestriction {
	return reference.RestrictConcrete |
		reference.RestrictMutations |
		reference.RestrictReads |
		reference.RestrictRawUnwrap
}

func (s headAliasedRefSource) InterceptedCapabilities() []any {
	if fm, ok := reference.UnwrapAs[reference.Formatter](s.base); ok {
		return []any{headAliasedFormattedSource{
			headAliasedRefSource: s,
			formatter:            fm,
		}}
	}
	return nil
}

type headAliasedFormattedSource struct {
	headAliasedRefSource
	formatter reference.Formatter
}

var _ reference.Source = headAliasedFormattedSource{}

func (s headAliasedFormattedSource) Format() object.Format {
	return s.formatter.Format()
}

func (s headAliasedRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if name.String() == "HEAD" {
		return s.base.Lookup(ctx, s.headRef)
	}
	return s.base.Lookup(ctx, name)
}

func (s headAliasedRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.scan(ctx, prefix, s.base.Each, fn)
}

func (s headAliasedRefSource) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ps, ok := reference.UnwrapAs[reference.PeeledScanner](s.base); ok {
		return s.scan(ctx, prefix, ps.EachPeeled, fn)
	}
	return s.scan(ctx, prefix, s.base.Each, fn)
}

func (s headAliasedRefSource) scan(
	ctx context.Context,
	prefix string,
	iter func(context.Context, string, func(reference.Ref) error) error,
	fn func(reference.Ref) error,
) error {
	if prefix == "" || strings.HasPrefix("HEAD", prefix) {
		if hv, err := s.base.Lookup(ctx, s.headRef); err == nil && !hv.IsZero() {
			if cErr := fn(reference.Ref{
				Name:      "HEAD",
				ValidName: reference.MustNewName("HEAD"),
				Value:     hv,
			}); cErr != nil {
				return cErr
			}
		} else if err != nil && !errors.Is(err, reference.ErrNotExist) {
			return err
		}
	}
	return iter(ctx, prefix, func(ent reference.Ref) error {
		if ent.Name == "HEAD" {
			return nil
		}
		return fn(ent)
	})
}

// HeadAliasedReferenceSource returns a read-only [transport.ReferenceSource]
// presenting `headRef` as `"HEAD"` during reference lookup, enumeration, and
// [reference.UnwrapAs] ([reference.Source] and [reference.PeeledScanner])
// while withholding mutating and unaliased read capabilities. When base is nil
// or headRef is zero or `"HEAD"`, base is returned unchanged.
func HeadAliasedReferenceSource(base transport.ReferenceSource, headRef reference.Name) transport.ReferenceSource {
	if base == nil || headRef.IsZero() || headRef.String() == "HEAD" {
		return base
	}
	return headAliasedRefSource{base: base, headRef: headRef}
}

// CheckLocalRepoDialPolicy enforces `file` carrier registration (when
// requireFileCarrier is true), context cancellation, [urlpolicy.Check] over
// `dial.Origin` / `dial.URLPolicy`, and [transport.DialOptions.SchemePolicy]
// admission for `"file"` (`UserInitiated: dial.UserInitiated && dial.Origin.Kind == ""`)
// before opening a local repository directly.
func CheckLocalRepoDialPolicy(
	ctx context.Context,
	rawTarget string,
	dial transport.DialOptions,
	requireFileCarrier bool,
) error {
	if requireFileCarrier {
		if _, ok := dial.Carriers.Lookup("file"); !ok {
			return transport.NewCarrierFailureError("file", transport.ConversationUnknown, "open", rawTarget, "no carrier available for \"file\"", nil)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if dial.Origin.Kind != "" || dial.URLPolicy != nil {
		if err := urlpolicy.Check(ctx, dial.URLPolicy, urlpolicy.URLCheckRequest{
			Target: rawTarget,
			Origin: dial.Origin,
		}); err != nil {
			return err
		}
	}
	if dial.SchemePolicy == nil {
		return transport.NewCarrierFailureError("file", transport.ConversationUnknown, "policy", rawTarget, "protocol \"file\" is disabled (nil SchemePolicy)", nil)
	}
	if fn, ok := dial.SchemePolicy.(transport.SchemePolicyFunc); ok && fn == nil {
		return transport.NewCarrierFailureError("file", transport.ConversationUnknown, "policy", rawTarget, "protocol \"file\" is disabled (nil SchemePolicyFunc)", nil)
	}
	userInitiated := dial.UserInitiated && dial.Origin.Kind == ""
	if !dial.SchemePolicy.AllowScheme(transport.SchemeCheckRequest{Scheme: "file", UserInitiated: userInitiated}) {
		return transport.NewCarrierFailureError("file", transport.ConversationUnknown, "policy", rawTarget, "protocol \"file\" is not allowed", nil)
	}
	return nil
}

// NewPureGoNetworkCarriers constructs the hermetic pure-Go network
// [transport.CarrierSet] (`http`, `https` with static fallback, `ftp`, `ftps`,
// and `git`), appending any caller-supplied extra carrier entries (such as an
// in-process `"file"` carrier).
func NewPureGoNetworkCarriers(extra ...transport.CarrierEntry) transport.CarrierSet {
	httpOpts := transport.DefaultHTTPCarrierOptions()
	httpOpts.StaticFallback = static.NewHTTPFallbackHandler()
	httpCarrier, _ := transport.NewHTTPCarrierFromSettings(
		transport.DefaultHTTPClientSettings(),
		httpOpts,
	)
	ftpCarrier := static.NewFTPCarrier(static.DefaultFTPCarrierOptions())
	gitCarrier := transport.NewGitTCPCarrier(transport.GitTCPOptions{})
	entries := make([]transport.CarrierEntry, 0, 5+len(extra))
	entries = append(entries,
		transport.CarrierEntry{Name: "http", Carrier: httpCarrier},
		transport.CarrierEntry{Name: "https", Carrier: httpCarrier},
		transport.CarrierEntry{Name: "ftp", Carrier: ftpCarrier},
		transport.CarrierEntry{Name: "ftps", Carrier: ftpCarrier},
		transport.CarrierEntry{Name: "git", Carrier: gitCarrier},
	)
	entries = append(entries, extra...)
	return transport.NewCarrierSet(entries...)
}

// PeelCommitInStore iteratively peels annotated tag objects in objs up to 64
// hops and returns the target [object.Commit], failing with
// [*object.UnexpectedObjectTypeError] for non-commit/non-tag targets or
// [*object.CorruptError] on tag-peel depth overflow.
func PeelCommitInStore(ctx context.Context, objs object.Reader, id object.ID) (object.Commit, error) {
	cur := id
	for range 64 {
		o, err := objs.Object(ctx, cur)
		if err != nil {
			return nil, err
		}
		if cm, ok := o.(object.Commit); ok {
			return cm, nil
		}
		tg, ok := o.(object.Tag)
		if !ok {
			return nil, &object.UnexpectedObjectTypeError{ID: cur, Expected: object.KindCommit, Actual: o.Kind()}
		}
		tgt, tErr := tg.Target(ctx)
		if tErr != nil {
			return nil, tErr
		}
		cur = tgt.ID()
	}
	return nil, &object.CorruptError{ID: id, Detail: "tag peel depth exceeded"}
}

// GuessRemoteDefaultBranch selects a `refs/heads/*` branch matching advHeadID
// from advertised refs in wire order, preferring initialBranch first, then
// `refs/heads/master`, and finally the first advertised matching branch.
func GuessRemoteDefaultBranch(
	advertised []transport.ServedRef,
	advHeadID object.ID,
	initialBranch reference.Name,
) reference.Name {
	if advHeadID.IsAbsent() {
		return reference.Name{}
	}
	var matchingHeads []reference.Name
	for _, r := range advertised {
		if strings.HasPrefix(r.Name.String(), "refs/heads/") && r.ID == advHeadID {
			matchingHeads = append(matchingHeads, r.Name)
		}
	}
	if len(matchingHeads) == 0 {
		return reference.Name{}
	}
	if !initialBranch.IsZero() {
		for _, mh := range matchingHeads {
			if mh == initialBranch {
				return mh
			}
		}
	}
	masterRef := reference.MustNewName("refs/heads/master")
	for _, mh := range matchingHeads {
		if mh == masterRef {
			return mh
		}
	}
	return matchingHeads[0]
}

// InitialCheckoutOptions configures [CheckoutInitialCloneWorktree].
type InitialCheckoutOptions struct {
	TargetHeadRef     reference.Name
	SparseCone        bool
	AllowOverwriteAll bool
	LockWaitBound     time.Duration
}

// DefaultInitialCheckoutOptions returns zero-value [InitialCheckoutOptions].
func DefaultInitialCheckoutOptions() InitialCheckoutOptions {
	return InitialCheckoutOptions{}
}

// CheckoutInitialCloneWorktree resolves opts.TargetHeadRef (or wt.HeadRef()
// when non-zero, defaulting to `"HEAD"`), peels the target object to a commit
// in objs, and materializes its root tree into wt using
// [worktree.CheckoutReset].
func CheckoutInitialCloneWorktree(
	ctx context.Context,
	objs object.Reader,
	refs reference.Reader,
	wt *worktree.Worktree,
	opts InitialCheckoutOptions,
) (worktree.CheckoutResult, error) {
	effHead := opts.TargetHeadRef
	if wt != nil && !wt.HeadRef().IsZero() {
		effHead = wt.HeadRef()
	}
	if effHead.IsZero() {
		effHead = reference.MustNewName("HEAD")
	}
	resolved, err := reference.Resolve(ctx, refs, effHead)
	if err != nil {
		return worktree.CheckoutResult{}, err
	}
	if resolved.Unborn || resolved.ID.IsAbsent() {
		return worktree.CheckoutResult{}, nil
	}
	cm, err := PeelCommitInStore(ctx, objs, resolved.ID)
	if err != nil {
		return worktree.CheckoutResult{}, err
	}
	tr, err := cm.Tree(ctx)
	if err != nil {
		return worktree.CheckoutResult{}, err
	}
	chkOpts := worktree.DefaultCheckoutOptions()
	chkOpts.Mode = worktree.CheckoutReset
	chkOpts.TargetTree = tr
	chkOpts.AllowOverwriteAll = opts.AllowOverwriteAll
	chkOpts.LockWaitBound = opts.LockWaitBound
	if opts.SparseCone {
		chkOpts.Sparse = worktree.SparseMatcherFunc(func(_ context.Context, p string) (bool, error) {
			return !strings.Contains(p, "/"), nil
		})
	}
	return wt.Checkout(ctx, chkOpts)
}
