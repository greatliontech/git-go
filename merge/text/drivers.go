package text

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
)

const (
	// DriverText is the canonical name of the built-in 3-way text merge driver.
	DriverText = "text"
	// DriverBinary is the canonical name of the built-in binary merge driver.
	DriverBinary = "binary"
	// DriverUnion is the canonical name of the built-in union merge driver.
	DriverUnion = "union"
)

// Conflict describes one unresolved conflict with zero-based half-open line
// ranges in base, ours, theirs, and the merged result.
type Conflict struct {
	Base   lines.Range
	Ours   lines.Range
	Theirs lines.Range
	Result lines.Range
}

// DriverRequest carries the three byte contents and resolved context passed to
// a content-merge [Driver] without granting object-store or tree mutation
// authority.
type DriverRequest struct {
	Base          []byte
	Ours          []byte
	Theirs        []byte
	BasePresent   bool
	BaseID        object.ID
	OursID        object.ID
	TheirsID      object.ID
	Path          string
	BaseLabel     string
	OursLabel     string
	TheirsLabel   string
	Inner         bool
	Depth         int
	MarkerSize    int
	Favor         Favor
	Style         ConflictStyle
	MaxResultSize opt.Val[int64]
}

// DriverResult holds the merged output bytes, clean status, optional explicit
// conflict ranges, optional settlement provenance records, and binary-conflict
// indicator returned by a [Driver].
//
// When Clean is false and Conflicts is nil, [Merge] synthesizes a single
// whole-file [Conflict] spanning all three inputs and the entire result. When
// Clean is false and Conflicts is non-nil, Conflicts must be non-empty,
// in-bounds, and ordered with disjoint result extents. When Clean is true and
// Settlements is nil, [Merge] synthesizes a whole-file [SettlementDriver]
// record for opaque whole-file drivers; region-aware drivers that observed zero
// settled changed regions return a non-nil empty Settlements slice
// (`[]Settlement{}`) so no whole-file settlement is fabricated.
type DriverResult struct {
	Content        []byte
	Clean          bool
	Conflicts      []Conflict
	Settlements    []Settlement
	BinaryConflict bool
}

// Driver merges three byte sequences into a [DriverResult].
type Driver interface {
	MergeContent(ctx context.Context, req DriverRequest) (DriverResult, error)
}

// DriverFunc adapts an ordinary function to [Driver].
type DriverFunc func(ctx context.Context, req DriverRequest) (DriverResult, error)

// MergeContent invokes f(ctx, req), or fails with [ErrInvalidMergeOptions]
// when f is nil.
func (f DriverFunc) MergeContent(ctx context.Context, req DriverRequest) (DriverResult, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in DriverFunc.MergeContent is misuse")
	}
	if f == nil {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Driver",
			Reason: "nil DriverFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return DriverResult{}, err
	}
	return f(ctx, req)
}

// NamedDriver registers a named configured or caller-supplied merge driver in a
// [DriverSet], optionally declaring a single-step inner-merge substitute name
// (`Recursive`) or recording that a configured driver lacked its `.driver`
// command (`MissingCommand`, refused with [ErrInvalidMergeOptions] if
// selected).
type NamedDriver struct {
	Name           string
	Description    string
	Driver         Driver
	Recursive      opt.Val[string]
	MissingCommand bool
}

type defaultBuiltinDriver struct {
	name string
}

func (d defaultBuiltinDriver) MergeContent(ctx context.Context, req DriverRequest) (DriverResult, error) {
	return configuredBuiltinDriver{name: d.name, opts: DefaultOptions()}.MergeContent(ctx, req)
}

type configuredBuiltinDriver struct {
	name string
	opts Options
}

func (d configuredBuiltinDriver) MergeContent(ctx context.Context, req DriverRequest) (DriverResult, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in built-in Driver.MergeContent is misuse")
	}
	if !req.Style.Valid() {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Style",
			Value:  req.Style.String(),
			Reason: "conflict style must be merge, diff3, or zdiff3",
		}
	}
	if !req.Favor.Valid() {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Favor",
			Value:  req.Favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	if req.MarkerSize < 0 || req.MarkerSize > math.MaxInt32 {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MarkerSize",
			Value:  fmt.Sprintf("%d", req.MarkerSize),
			Reason: "marker size must be in [0, 2147483647]",
		}
	}
	maxRes, hasMaxRes := req.MaxResultSize.Get()
	if hasMaxRes && maxRes < 0 {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "MaxResultSize",
			Value:  fmt.Sprintf("%d", maxRes),
			Reason: "result byte bound must be nonnegative",
		}
	}
	if req.Depth < 0 {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Depth",
			Value:  fmt.Sprintf("%d", req.Depth),
			Reason: "recursion depth must be nonnegative",
		}
	}
	if req.Inner != (req.Depth > 0) {
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Inner",
			Value:  fmt.Sprintf("inner=%v,depth=%d", req.Inner, req.Depth),
			Reason: "inner flag must be true if and only if depth > 0",
		}
	}
	switch d.name {
	case DriverBinary:
		if err := ctx.Err(); err != nil {
			return DriverResult{}, err
		}
		res := runBinaryDriverResult(req)
		if hasMaxRes && int64(len(res.Content)) > maxRes {
			return DriverResult{}, &DriverResultTooLargeError{
				Path:   req.Path,
				Driver: DriverBinary,
				Size:   int64(len(res.Content)),
				Bound:  maxRes,
			}
		}
		return res, nil
	case DriverText, DriverUnion:
		mOpts := d.opts
		mOpts.Style = req.Style
		if req.MarkerSize > 0 {
			mOpts.MarkerSize = req.MarkerSize
		}
		if hasMaxRes {
			mOpts.MaxResultSize = opt.Of(maxRes)
		}
		mOpts.Favor = req.Favor
		mOpts.Drivers = nil
		mOpts.Selector = nil
		attr := SetMergeAttr()
		if d.name == DriverUnion {
			attr = ValueMergeAttr(DriverUnion)
		}
		mOpts.Attributes = StaticAttributes(PathAttributes{
			Merge:      attr,
			MarkerSize: mOpts.MarkerSize,
		})
		res, err := Merge(ctx, mOpts, Request{
			Base:        req.Base,
			Ours:        req.Ours,
			Theirs:      req.Theirs,
			BasePresent: opt.ToggleOf(req.BasePresent),
			BaseID:      req.BaseID,
			OursID:      req.OursID,
			TheirsID:    req.TheirsID,
			Path:        req.Path,
			BaseLabel:   req.BaseLabel,
			OursLabel:   req.OursLabel,
			TheirsLabel: req.TheirsLabel,
			Inner:       req.Inner,
			Depth:       req.Depth,
		})
		if err != nil {
			return DriverResult{}, err
		}
		settlements := res.Settlements
		if settlements == nil && res.Clean {
			settlements = []Settlement{}
		}
		return DriverResult{
			Content:        res.Content,
			Clean:          res.Clean,
			Conflicts:      res.Conflicts,
			Settlements:    settlements,
			BinaryConflict: res.BinaryConflict,
		}, nil
	default:
		return DriverResult{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Driver",
			Value:  d.name,
			Reason: "unknown built-in driver",
		}
	}
}

// BinaryDriver returns the ready-made built-in binary [Driver].
func BinaryDriver() Driver {
	return configuredBuiltinDriver{name: DriverBinary}
}

// LineDriver returns the ready-made built-in 3-way line-based text [Driver]
// using opts.
func LineDriver(opts Options) Driver {
	return configuredBuiltinDriver{name: DriverText, opts: opts}
}

// UnionDriver returns the ready-made built-in union [Driver] using opts.
func UnionDriver(opts Options) Driver {
	return configuredBuiltinDriver{name: DriverUnion, opts: opts}
}

func runBinaryDriverResult(req DriverRequest) DriverResult {
	var chosen []byte
	var clean bool
	var mech string
	var usedFavor Favor

	switch {
	case req.Inner:
		chosen = slices.Clone(req.Base)
		clean = true
		mech = "binary:inner-base"
	case req.Favor == FavorOurs:
		chosen = slices.Clone(req.Ours)
		clean = true
		mech = "binary:ours"
		usedFavor = FavorOurs
	case req.Favor == FavorTheirs:
		chosen = slices.Clone(req.Theirs)
		clean = true
		mech = "binary:theirs"
		usedFavor = FavorTheirs
	default:
		chosen = slices.Clone(req.Ours)
		clean = false
	}
	if chosen == nil {
		chosen = []byte{}
	}

	baseLen := len(lines.SplitLines(req.Base))
	oursLen := len(lines.SplitLines(req.Ours))
	theirsLen := len(lines.SplitLines(req.Theirs))
	resLen := len(lines.SplitLines(chosen))

	if clean {
		return DriverResult{
			Content: chosen,
			Clean:   true,
			Settlements: []Settlement{{
				Kind:      SettlementBinary,
				Base:      lines.Range{Start: 0, Count: baseLen},
				Ours:      lines.Range{Start: 0, Count: oursLen},
				Theirs:    lines.Range{Start: 0, Count: theirsLen},
				Result:    lines.Range{Start: 0, Count: resLen},
				Mechanism: mech,
				Favor:     usedFavor,
				Driver:    DriverBinary,
			}},
		}
	}
	return DriverResult{
		Content:        chosen,
		Clean:          false,
		BinaryConflict: true,
		Conflicts: []Conflict{{
			Base:   lines.Range{Start: 0, Count: baseLen},
			Ours:   lines.Range{Start: 0, Count: oursLen},
			Theirs: lines.Range{Start: 0, Count: theirsLen},
			Result: lines.Range{Start: 0, Count: resLen},
		}},
	}
}

// DriverSet holds the three required built-in drivers ("text", "binary",
// "union") and zero or more named configured/caller drivers, preferring a
// configured driver over a same-named built-in during named lookup.
type DriverSet struct {
	builtins       map[string]Driver
	configured     map[string]NamedDriver
	configuredList []string
	availableList  []string
}

// DefaultDriverSet constructs a [*DriverSet] containing the standard built-in
// "text", "binary", and "union" drivers together with configured, rejecting
// empty or duplicate configured driver names with [ErrInvalidMergeOptions].
func DefaultDriverSet(configured ...NamedDriver) (*DriverSet, error) {
	builtins := map[string]Driver{
		DriverText:   defaultBuiltinDriver{name: DriverText},
		DriverBinary: defaultBuiltinDriver{name: DriverBinary},
		DriverUnion:  defaultBuiltinDriver{name: DriverUnion},
	}
	return newDriverSetInternal(builtins, configured...)
}

// NewDriverSet constructs a [*DriverSet] from an explicit built-in driver map
// (which must provide non-nil "text", "binary", and "union" drivers) and
// configured drivers, rejecting missing required built-ins or duplicate
// configured driver names with [ErrInvalidMergeOptions].
func NewDriverSet(builtins map[string]Driver, configured ...NamedDriver) (*DriverSet, error) {
	return newDriverSetInternal(builtins, configured...)
}

func isNilDriver(drv Driver) bool {
	if drv == nil {
		return true
	}
	if fn, ok := drv.(DriverFunc); ok && fn == nil {
		return true
	}
	return false
}

func validateBuiltinDriverOptions(path string, drv Driver) error {
	cb, ok := drv.(configuredBuiltinDriver)
	if !ok || (cb.name != DriverText && cb.name != DriverUnion) {
		return nil
	}
	o := cb.opts
	if !o.Profile.Valid() {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Profile",
			Value:  o.Profile.String(),
			Reason: "profile must be standalone or tree",
		}
	}
	if !o.Classification.Valid() {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Classification",
			Value:  o.Classification.String(),
			Reason: "classification must be auto, text, or binary",
		}
	}
	if o.Algorithm == nil {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Algorithm",
			Reason: "line diff algorithm is required",
		}
	}
	if fn, ok := o.Algorithm.(lines.AlgorithmFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Algorithm",
			Reason: "nil AlgorithmFunc",
		}
	}
	if fn, ok := o.RegionPolicy.(RegionPolicyFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "RegionPolicy",
			Reason: "nil RegionPolicyFunc",
		}
	}
	if fn, ok := o.Resolver.(ResolverFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Resolver",
			Reason: "nil ResolverFunc",
		}
	}
	if fr, ok := o.Resolver.(favorResolver); ok && !fr.favor.Valid() {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Favor",
			Value:  fr.favor.String(),
			Reason: "favor must be none, ours, or theirs",
		}
	}
	if fn, ok := o.Presenter.(PresenterFunc); ok && fn == nil {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "Presenter",
			Reason: "nil PresenterFunc",
		}
	}
	if v, ok := o.MaxInputSize.Get(); ok && v < 0 {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "MaxInputSize",
			Value:  fmt.Sprintf("%d", v),
			Reason: "input size threshold must be nonnegative",
		}
	}
	if v, ok := o.MaxResultSize.Get(); ok && v < 0 {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "MaxResultSize",
			Value:  fmt.Sprintf("%d", v),
			Reason: "result byte bound must be nonnegative",
		}
	}
	if o.MarkerSize < 0 || o.MarkerSize > math.MaxInt32 {
		return &InvalidMergeOptionsError{
			Path:   path,
			Option: "MarkerSize",
			Value:  fmt.Sprintf("%d", o.MarkerSize),
			Reason: "marker size must be in [0, 2147483647]",
		}
	}
	return nil
}

func newDriverSetInternal(builtins map[string]Driver, configured ...NamedDriver) (*DriverSet, error) {
	for _, reqName := range []string{DriverText, DriverBinary, DriverUnion} {
		drv, ok := builtins[reqName]
		if !ok || isNilDriver(drv) {
			return nil, &InvalidMergeOptionsError{
				Option: "Drivers",
				Value:  reqName,
				Reason: "driver set is missing required built-in driver",
			}
		}
	}

	bCopy := make(map[string]Driver, len(builtins))
	availSet := make(map[string]bool, len(builtins)+len(configured))
	var avail []string

	builtinNames := make([]string, 0, len(builtins))
	for name, drv := range builtins {
		if name == "" || isNilDriver(drv) {
			return nil, &InvalidMergeOptionsError{
				Option: "Drivers",
				Value:  name,
				Reason: "built-in driver name must be non-empty and non-nil",
			}
		}
		bCopy[name] = drv
		builtinNames = append(builtinNames, name)
	}
	slices.Sort(builtinNames)
	for _, bName := range builtinNames {
		if err := validateBuiltinDriverOptions("", bCopy[bName]); err != nil {
			return nil, err
		}
	}

	cfgMap := make(map[string]NamedDriver, len(configured))
	cfgNames := make([]string, 0, len(configured))
	for _, nd := range configured {
		if nd.Name == "" {
			return nil, &InvalidMergeOptionsError{
				Option: "Drivers",
				Reason: "configured driver name must not be empty",
			}
		}
		if _, dup := cfgMap[nd.Name]; dup {
			return nil, &InvalidMergeOptionsError{
				Option: "Drivers",
				Value:  nd.Name,
				Reason: "duplicate configured driver name",
			}
		}
		if !nd.MissingCommand {
			if isNilDriver(nd.Driver) {
				return nil, &InvalidMergeOptionsError{
					Option: "Drivers",
					Value:  nd.Name,
					Reason: "configured driver has nil Driver implementation",
				}
			}
			if err := validateBuiltinDriverOptions("", nd.Driver); err != nil {
				return nil, err
			}
		}
		cfgMap[nd.Name] = nd
		cfgNames = append(cfgNames, nd.Name)
		if !availSet[nd.Name] {
			availSet[nd.Name] = true
			avail = append(avail, nd.Name)
		}
	}

	for _, bName := range builtinNames {
		if !availSet[bName] {
			availSet[bName] = true
			avail = append(avail, bName)
		}
	}

	return &DriverSet{
		builtins:       bCopy,
		configured:     cfgMap,
		configuredList: cfgNames,
		availableList:  avail,
	}, nil
}

func (s *DriverSet) validateRequiredBuiltins(path string) error {
	if s == nil {
		return nil
	}
	for _, reqName := range []string{DriverText, DriverBinary, DriverUnion} {
		drv, ok := s.builtins[reqName]
		if !ok || isNilDriver(drv) {
			return &InvalidMergeOptionsError{
				Path:   path,
				Option: "Drivers",
				Value:  reqName,
				Reason: "driver set is missing required built-in driver",
			}
		}
		if err := validateBuiltinDriverOptions(path, drv); err != nil {
			return err
		}
	}
	for _, cfgName := range s.configuredList {
		nd := s.configured[cfgName]
		if !nd.MissingCommand {
			if err := validateBuiltinDriverOptions(path, nd.Driver); err != nil {
				return err
			}
		}
	}
	return nil
}

// AvailableNames returns all driver names in s (configured drivers in
// registration order followed by non-shadowed built-ins).
func (s *DriverSet) AvailableNames() []string {
	if s == nil {
		return []string{DriverBinary, DriverText, DriverUnion}
	}
	return slices.Clone(s.availableList)
}

// ConfiguredNames returns the configured driver names registered on s in
// registration order.
func (s *DriverSet) ConfiguredNames() []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.configuredList)
}

// Has reports whether name exists in s (configured or built-in).
func (s *DriverSet) Has(name string) bool {
	if s == nil {
		return name == DriverText || name == DriverBinary || name == DriverUnion
	}
	if _, ok := s.configured[name]; ok {
		return true
	}
	_, ok := s.builtins[name]
	return ok
}

type resolvedDriverEntry struct {
	name             string
	isConfigured     bool
	configured       NamedDriver
	builtin          Driver
	isDefaultContext bool
	defaultName      string
}

func resolveBuiltinDriver(slotName string, drv Driver) resolvedDriverEntry {
	if def, ok := drv.(defaultBuiltinDriver); ok && def.name == slotName {
		return resolvedDriverEntry{
			name:             slotName,
			builtin:          drv,
			isDefaultContext: true,
			defaultName:      def.name,
		}
	}
	return resolvedDriverEntry{
		name:    slotName,
		builtin: drv,
	}
}

func (s *DriverSet) lookupNamed(name string) (resolvedDriverEntry, bool) {
	if s != nil {
		if nd, ok := s.configured[name]; ok {
			return resolvedDriverEntry{
				name:         name,
				isConfigured: true,
				configured:   nd,
			}, true
		}
		if b, ok := s.builtins[name]; ok {
			return resolveBuiltinDriver(name, b), true
		}
		return resolvedDriverEntry{}, false
	}
	switch name {
	case DriverText, DriverBinary, DriverUnion:
		return resolvedDriverEntry{
			name:             name,
			isDefaultContext: true,
			defaultName:      name,
		}, true
	default:
		return resolvedDriverEntry{}, false
	}
}

func (s *DriverSet) lookupBuiltin(name string) (resolvedDriverEntry, bool) {
	if s != nil {
		b, ok := s.builtins[name]
		if !ok {
			return resolvedDriverEntry{}, false
		}
		return resolveBuiltinDriver(name, b), true
	}
	switch name {
	case DriverText, DriverBinary, DriverUnion:
		return resolvedDriverEntry{
			name:             name,
			isDefaultContext: true,
			defaultName:      name,
		}, true
	default:
		return resolvedDriverEntry{}, false
	}
}

func (s *DriverSet) lookupBuiltinDirect(name string) resolvedDriverEntry {
	entry, _ := s.lookupBuiltin(name)
	return entry
}

// DriverChoice represents the driver selection returned by a [DriverSelector],
// distinguishing named lookup (preferring configured drivers over same-named
// built-ins) from direct unshadowed built-in lookup.
type DriverChoice struct {
	name        string
	builtinOnly bool
}

// SelectDriverName constructs a [DriverChoice] that resolves name via named
// lookup (preferring a configured driver over a same-named built-in).
func SelectDriverName(name string) DriverChoice {
	return DriverChoice{name: name, builtinOnly: false}
}

// SelectBuiltinDriver constructs a [DriverChoice] that resolves name directly
// in the built-in driver map without consulting shadowing configured drivers.
func SelectBuiltinDriver(name string) DriverChoice {
	return DriverChoice{name: name, builtinOnly: true}
}

// Name returns the selected driver name.
func (c DriverChoice) Name() string { return c.name }

// BuiltinOnly reports whether c selects an unshadowed built-in slot directly.
func (c DriverChoice) BuiltinOnly() bool { return c.builtinOnly }

// SelectionRequest carries the path, inner context, resolved attributes, and
// registered driver names passed to a [DriverSelector].
type SelectionRequest struct {
	Path              string
	Inner             bool
	Depth             int
	Attributes        PathAttributes
	AvailableDrivers  []string
	ConfiguredDrivers []string
}

// DriverSelector chooses the [DriverChoice] to execute from a
// [SelectionRequest].
type DriverSelector interface {
	SelectDriver(ctx context.Context, req SelectionRequest) (DriverChoice, error)
}

// DriverSelectorFunc adapts an ordinary function to [DriverSelector].
type DriverSelectorFunc func(ctx context.Context, req SelectionRequest) (DriverChoice, error)

// SelectDriver invokes f(ctx, req), or fails with [ErrInvalidMergeOptions] when
// f is nil.
func (f DriverSelectorFunc) SelectDriver(ctx context.Context, req SelectionRequest) (DriverChoice, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in DriverSelectorFunc.SelectDriver is misuse")
	}
	if f == nil {
		return DriverChoice{}, &InvalidMergeOptionsError{
			Path:   req.Path,
			Option: "Selector",
			Reason: "nil DriverSelectorFunc",
		}
	}
	if err := ctx.Err(); err != nil {
		return DriverChoice{}, err
	}
	return f(ctx, req)
}

type defaultSelector struct {
	defaultDriver string
}

// DefaultSelector returns a [DriverSelector] using defaultDriver when the
// per-path `merge` attribute is unspecified:
//   - `merge` (set) -> built-in "text"
//   - `-merge` (unset) -> built-in "binary"
//   - unspecified -> named lookup of defaultDriver when non-empty (falling back to built-in "text" if unknown), else built-in "text"
//   - `merge=<name>` -> named lookup of <name> (falling back to built-in "text" if unknown, without consulting defaultDriver)
func DefaultSelector(defaultDriver string) DriverSelector {
	return defaultSelector{defaultDriver: defaultDriver}
}

func (s defaultSelector) SelectDriver(ctx context.Context, req SelectionRequest) (DriverChoice, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in DefaultSelector.SelectDriver is misuse")
	}
	if err := ctx.Err(); err != nil {
		return DriverChoice{}, err
	}
	switch req.Attributes.Merge.Mode() {
	case MergeAttrSet:
		return SelectBuiltinDriver(DriverText), nil
	case MergeAttrUnset:
		return SelectBuiltinDriver(DriverBinary), nil
	case MergeAttrUnspecified:
		if s.defaultDriver == "" {
			return SelectBuiltinDriver(DriverText), nil
		}
		if slices.Contains(req.AvailableDrivers, s.defaultDriver) {
			return SelectDriverName(s.defaultDriver), nil
		}
		return SelectBuiltinDriver(DriverText), nil
	case MergeAttrValue:
		cand := req.Attributes.Merge.Value()
		if slices.Contains(req.AvailableDrivers, cand) {
			return SelectDriverName(cand), nil
		}
		return SelectBuiltinDriver(DriverText), nil
	default:
		return SelectBuiltinDriver(DriverText), nil
	}
}

func mergeDriverSetConfigured(existing *DriverSet, added ...NamedDriver) (*DriverSet, error) {
	if existing == nil {
		return DefaultDriverSet(added...)
	}
	overridden := make(map[string]struct{}, len(added))
	for _, nd := range added {
		overridden[nd.Name] = struct{}{}
	}
	combined := make([]NamedDriver, 0, len(existing.configuredList)+len(added))
	for _, name := range existing.configuredList {
		if _, skip := overridden[name]; !skip {
			combined = append(combined, existing.configured[name])
		}
	}
	combined = append(combined, added...)
	return newDriverSetInternal(existing.builtins, combined...)
}

// WithDefaultDriver registers driver under name on opts.Drivers (preserving any
// non-overridden configured drivers) and sets opts.Selector to [DefaultSelector](name).
func WithDefaultDriver(opts Options, name string, driver Driver) (Options, error) {
	ds, err := mergeDriverSetConfigured(opts.Drivers, NamedDriver{
		Name:   name,
		Driver: driver,
	})
	if err != nil {
		return Options{}, err
	}
	opts.Drivers = ds
	opts.Selector = DefaultSelector(name)
	return opts, nil
}

type pathDriverSelector struct {
	selectDriver func(ctx context.Context, path string) (string, bool, error)
	fallback     DriverSelector
}

func (s pathDriverSelector) SelectDriver(ctx context.Context, req SelectionRequest) (DriverChoice, error) {
	if ctx == nil {
		panic("merge/text: nil context.Context in WithPathDrivers selector is misuse")
	}
	if err := ctx.Err(); err != nil {
		return DriverChoice{}, err
	}
	switch req.Attributes.Merge.Mode() {
	case MergeAttrSet:
		return SelectBuiltinDriver(DriverText), nil
	case MergeAttrUnset:
		return SelectBuiltinDriver(DriverBinary), nil
	case MergeAttrValue:
		cand := req.Attributes.Merge.Value()
		if slices.Contains(req.AvailableDrivers, cand) {
			return SelectDriverName(cand), nil
		}
		return SelectBuiltinDriver(DriverText), nil
	default:
		if s.selectDriver != nil {
			name, ok, err := s.selectDriver(ctx, req.Path)
			if err != nil {
				return DriverChoice{}, err
			}
			if ok {
				return SelectDriverName(name), nil
			}
		}
		if s.fallback != nil {
			return s.fallback.SelectDriver(ctx, req)
		}
		return SelectBuiltinDriver(DriverText), nil
	}
}

// WithPathDrivers registers drivers on opts.Drivers and wraps opts.Selector in a
// path-routing [DriverSelector] that invokes selectDriver(ctx, path) when no
// explicit `merge` attribute assignment matched, delegating to any existing
// opts.Selector (such as [WithDefaultDriver] or an earlier [WithPathDrivers]
// layer) or built-in `"text"` when selectDriver returns ok == false.
func WithPathDrivers(
	opts Options,
	selectDriver func(ctx context.Context, path string) (string, bool, error),
	drivers ...NamedDriver,
) (Options, error) {
	if selectDriver == nil {
		return Options{}, &InvalidMergeOptionsError{
			Option: "Selector",
			Reason: "nil path driver selector function",
		}
	}
	if fn, ok := opts.Selector.(DriverSelectorFunc); ok && fn == nil {
		return Options{}, &InvalidMergeOptionsError{
			Option: "Selector",
			Reason: "nil DriverSelectorFunc",
		}
	}
	ds, err := mergeDriverSetConfigured(opts.Drivers, drivers...)
	if err != nil {
		return Options{}, err
	}
	opts.Drivers = ds
	opts.Selector = pathDriverSelector{
		selectDriver: selectDriver,
		fallback:     opts.Selector,
	}
	return opts, nil
}

func validateDriverResultHeader(driverName, path string, res DriverResult) error {
	if res.Clean {
		if len(res.Conflicts) > 0 {
			return &InvalidSeamAnswerError{
				Role:   SeamDriver,
				Seam:   driverName,
				Path:   path,
				Answer: fmt.Sprintf("clean=true,conflicts=%d", len(res.Conflicts)),
				Rule:   "clean_with_conflicts",
				Detail: "clean driver result must not report conflicts",
			}
		}
		if res.BinaryConflict {
			return &InvalidSeamAnswerError{
				Role:   SeamDriver,
				Seam:   driverName,
				Path:   path,
				Answer: "clean=true,binary_conflict=true",
				Rule:   "clean_with_binary_conflict",
				Detail: "clean driver result must not report BinaryConflict",
			}
		}
		return nil
	}
	if res.Conflicts != nil && len(res.Conflicts) == 0 {
		return &InvalidSeamAnswerError{
			Role:   SeamDriver,
			Seam:   driverName,
			Path:   path,
			Answer: "clean=false,conflicts=0",
			Rule:   "conflicted_without_ranges",
			Detail: "conflicted driver result with non-nil Conflicts slice must contain at least one conflict",
		}
	}
	return nil
}

// ValidateDriverResult validates a custom or built-in [DriverResult] against
// diff-line counts, ordered disjoint conflict result extents, and settlement
// bounds, synthesizing the whole-file [Conflict] when Clean is false and
// Conflicts is nil.
func ValidateDriverResult(
	baseLines, oursLines, theirsLines []lines.Line,
	driverName, path string,
	res DriverResult,
) ([]Conflict, []lines.Line, error) {
	if err := validateDriverResultHeader(driverName, path, res); err != nil {
		return nil, nil, err
	}

	resLines := lines.SplitLines(res.Content)
	baseLen := len(baseLines)
	oursLen := len(oursLines)
	theirsLen := len(theirsLines)
	resLen := len(resLines)

	for i, s := range res.Settlements {
		if !s.Kind.Valid() {
			return nil, nil, &InvalidSeamAnswerError{
				Role:        SeamDriver,
				Seam:        driverName,
				Path:        path,
				RegionIndex: i,
				HasRegion:   true,
				Answer:      s.Kind.String(),
				Rule:        "settlement_kind",
				Detail:      "driver settlement has unknown SettlementKind",
			}
		}
		if !s.Favor.Valid() {
			return nil, nil, &InvalidSeamAnswerError{
				Role:        SeamDriver,
				Seam:        driverName,
				Path:        path,
				RegionIndex: i,
				HasRegion:   true,
				Answer:      s.Favor.String(),
				Rule:        "settlement_favor",
				Detail:      "driver settlement has invalid Favor",
			}
		}
		if !rangeInBounds(s.Base, baseLen) ||
			!rangeInBounds(s.Ours, oursLen) ||
			!rangeInBounds(s.Theirs, theirsLen) ||
			!rangeInBounds(s.Result, resLen) {
			ans := fmt.Sprintf("base=%+v ours=%+v theirs=%+v result=%+v", s.Base, s.Ours, s.Theirs, s.Result)
			return nil, nil, &InvalidSeamAnswerError{
				Role:        SeamDriver,
				Seam:        driverName,
				Path:        path,
				RegionIndex: i,
				HasRegion:   true,
				Answer:      ans,
				Rule:        "settlement_bounds",
				Detail:      fmt.Sprintf("driver settlement %d ranges %s exceed (%d, %d, %d, %d)", i, ans, baseLen, oursLen, theirsLen, resLen),
			}
		}
	}

	if res.Clean {
		return nil, resLines, nil
	}

	if res.Conflicts == nil {
		return []Conflict{{
			Base:   lines.Range{Start: 0, Count: baseLen},
			Ours:   lines.Range{Start: 0, Count: oursLen},
			Theirs: lines.Range{Start: 0, Count: theirsLen},
			Result: lines.Range{Start: 0, Count: resLen},
		}}, resLines, nil
	}

	out := make([]Conflict, len(res.Conflicts))
	for i, c := range res.Conflicts {
		if !rangeInBounds(c.Base, baseLen) ||
			!rangeInBounds(c.Ours, oursLen) ||
			!rangeInBounds(c.Theirs, theirsLen) ||
			!rangeInBounds(c.Result, resLen) {
			ans := fmt.Sprintf("base=%+v ours=%+v theirs=%+v result=%+v", c.Base, c.Ours, c.Theirs, c.Result)
			return nil, nil, &InvalidSeamAnswerError{
				Role:        SeamDriver,
				Seam:        driverName,
				Path:        path,
				RegionIndex: i,
				HasRegion:   true,
				Answer:      ans,
				Rule:        "bounds",
				Detail: fmt.Sprintf("driver conflict %d ranges %s exceed (%d, %d, %d, %d)",
					i, ans, baseLen, oursLen, theirsLen, resLen),
			}
		}
		if i > 0 {
			prev := res.Conflicts[i-1].Result
			cur := c.Result
			if cur.Start < prev.End() || (cur.Start == prev.Start && prev.Count == 0 && cur.Count == 0) {
				ans := fmt.Sprintf("prev=%+v cur=%+v", prev, cur)
				return nil, nil, &InvalidSeamAnswerError{
					Role:        SeamDriver,
					Seam:        driverName,
					Path:        path,
					RegionIndex: i,
					HasRegion:   true,
					Answer:      ans,
					Rule:        "order",
					Detail:      fmt.Sprintf("driver conflict %d result range %+v overlaps or precedes prior range %+v", i, cur, prev),
				}
			}
		}
		out[i] = c
	}
	return out, resLines, nil
}
