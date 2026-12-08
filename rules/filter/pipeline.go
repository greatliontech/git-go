// Package filter implements explicit content-conversion pipelines and the
// Git-profile worktree/blob conversion engine: filter driver invocation and
// passthrough policies, strict Unicode working-tree-encoding codecs and BOM /
// round-trip validation, line-ending selection, binary statistics,
// recorded-CRLF preservation and safety checks, and $Id$ keyword collapse and
// expansion.
package filter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/worktree"
)

// StepContext carries the resolved per-invocation metadata passed to each
// [Step] in an explicit [Pipeline].
type StepContext struct {
	Path            string
	Direction       worktree.FilterDirection
	Format          object.Format
	ComparisonOnly  bool
	Renormalize     bool
	CheckoutRef     reference.Name
	CheckoutTreeish object.ID
	CheckoutBlob    object.ID
}

// ReplayEvidence describes whether a [Step] or [Pipeline] execution for a
// specific [StepContext] can be deterministically replayed or compared via
// Token without rerunning external transformations.
type ReplayEvidence struct {
	Deterministic bool
	Token         string
}

// Step is a single ordered stream transformation in a [Pipeline].
type Step interface {
	Name() string
	ReplayEvidence(sctx StepContext) ReplayEvidence
	Transform(ctx context.Context, sctx StepContext, src io.Reader) (io.ReadCloser, error)
}

type funcStep struct {
	name      string
	evidence  func(StepContext) ReplayEvidence
	transform func(ctx context.Context, sctx StepContext, src io.Reader) (io.ReadCloser, error)
}

func (s *funcStep) Name() string { return s.name }

func (s *funcStep) ReplayEvidence(sctx StepContext) ReplayEvidence {
	if s.evidence == nil {
		return ReplayEvidence{}
	}
	ev := s.evidence(sctx)
	if !ev.Deterministic || ev.Token == "" {
		return ReplayEvidence{}
	}
	return ev
}

func (s *funcStep) Transform(ctx context.Context, sctx StepContext, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in Step.Transform is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.transform == nil {
		return io.NopCloser(src), nil
	}
	return s.transform(ctx, sctx, src)
}

// NewStep constructs a [Step] from an explicit name, optional replay-evidence
// function, and stream transformation callback.
//
// When evidence is nil or returns Deterministic == false or an empty Token,
// replay evidence is reported as unavailable rather than inferred from name or
// function identity.
func NewStep(
	name string,
	evidence func(StepContext) ReplayEvidence,
	transform func(ctx context.Context, sctx StepContext, src io.Reader) (io.ReadCloser, error),
) Step {
	return &funcStep{
		name:      name,
		evidence:  evidence,
		transform: transform,
	}
}

// Pipeline executes an explicitly ordered sequence of [Step] transformations
// without consulting Git attributes or reordering stages.
type Pipeline struct {
	steps []Step
}

// NewPipeline constructs a [Pipeline] over steps in the exact order supplied.
// An empty pipeline acts as an identity stream transformation.
func NewPipeline(steps ...Step) *Pipeline {
	return &Pipeline{
		steps: slices.Clone(steps),
	}
}

// Steps returns a copy of p's ordered transformation steps.
func (p *Pipeline) Steps() []Step {
	if p == nil || len(p.steps) == 0 {
		return nil
	}
	return slices.Clone(p.steps)
}

// ReplayEvidence aggregates replay evidence across every step in p for sctx. If
// any step is nil or reports unavailable/non-deterministic evidence, the
// pipeline reports Deterministic == false.
func (p *Pipeline) ReplayEvidence(sctx StepContext) ReplayEvidence {
	if p == nil || len(p.steps) == 0 {
		return ReplayEvidence{Deterministic: true, Token: "identity"}
	}
	var b strings.Builder
	b.WriteString("pipeline:")
	for _, st := range p.steps {
		if st == nil {
			return ReplayEvidence{}
		}
		ev := st.ReplayEvidence(sctx)
		if !ev.Deterministic || ev.Token == "" {
			return ReplayEvidence{}
		}
		_, _ = fmt.Fprintf(&b, "%d:%s;", len(ev.Token), ev.Token)
	}
	return ReplayEvidence{
		Deterministic: true,
		Token:         b.String(),
	}
}

// Execute validates sctx and src, runs p's steps in exact supplied order, and
// returns a [Stream] delivering the transformed output.
func (p *Pipeline) Execute(ctx context.Context, sctx StepContext, src io.Reader) (*Stream, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in Pipeline.Execute is misuse")
	}
	if err := worktree.ValidatePath(sctx.Path, false); err != nil {
		return nil, &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "filter",
			Path:  sctx.Path,
			Cause: err,
		}
	}
	if sctx.Direction != worktree.FilterClean && sctx.Direction != worktree.FilterSmudge {
		return nil, &InvalidOptionsError{
			Path:      sctx.Path,
			Direction: sctx.Direction,
			Option:    "Direction",
			Value:     sctx.Direction.String(),
			Reason:    "direction must be clean or smudge",
		}
	}
	if sctx.Format != object.FormatUnset && !sctx.Format.Valid() {
		return nil, &InvalidOptionsError{
			Path:      sctx.Path,
			Direction: sctx.Direction,
			Option:    "Format",
			Value:     sctx.Format.String(),
			Reason:    "invalid hash format",
		}
	}
	if src == nil {
		return nil, &InvalidOptionsError{
			Path:      sctx.Path,
			Direction: sctx.Direction,
			Option:    "Source",
			Reason:    "nil source reader",
		}
	}
	var steps []Step
	if p != nil {
		steps = p.steps
	}
	for _, st := range steps {
		if st == nil {
			return nil, &InvalidOptionsError{
				Path:      sctx.Path,
				Direction: sctx.Direction,
				Option:    "Step",
				Reason:    "nil pipeline step",
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var closers []io.Closer
	if sc, ok := src.(io.Closer); ok {
		closers = append(closers, sc)
	}

	tracker := &sourceErrorTracker{ctx: ctx, src: src}
	cur := io.Reader(tracker)

	if len(steps) == 0 {
		return newStream(ctx, cur, tracker, nil, closers, Result{}), nil
	}

	var stepClosers []io.Closer
	closeStepClosers := func() {
		for i := len(stepClosers) - 1; i >= 0; i-- {
			_ = stepClosers[i].Close()
		}
	}

	for _, st := range steps {
		if err := ctx.Err(); err != nil {
			closeStepClosers()
			return nil, err
		}
		rc, err := st.Transform(ctx, sctx, cur)
		if err != nil {
			closeStepClosers()
			if sErr := tracker.firstSourceError(); sErr != nil {
				return nil, sErr
			}
			return nil, err
		}
		if rc == nil {
			closeStepClosers()
			return nil, &InvalidOptionsError{
				Path:      sctx.Path,
				Direction: sctx.Direction,
				Option:    "Step",
				Value:     st.Name(),
				Reason:    "pipeline step returned nil ReadCloser",
			}
		}
		stepClosers = append(stepClosers, rc)
		cur = &contextGuardedReader{ctx: ctx, r: rc}
	}

	// Close downstream step readers before upstream ones, and close src after
	// draining any unread source input on EOF.
	orderedSteps := make([]io.Closer, 0, len(stepClosers))
	for i := len(stepClosers) - 1; i >= 0; i-- {
		orderedSteps = append(orderedSteps, stepClosers[i])
	}

	return newStream(ctx, cur, tracker, orderedSteps, closers, Result{}), nil
}

type pipelineWorktreeFilter struct {
	p      *Pipeline
	format object.Format
}

func (f pipelineWorktreeFilter) Convert(ctx context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in Pipeline.Filter.Convert is misuse")
	}
	sctx := StepContext{
		Path:      req.Path,
		Direction: req.Direction,
		Format:    f.format,
	}
	if req.Direction == worktree.FilterSmudge {
		sctx.CheckoutBlob = req.TreeBlobID
	}
	return f.p.Execute(ctx, sctx, src)
}

// Filter adapts p into a [worktree.Filter] using format for
// [StepContext.Format].
func (p *Pipeline) Filter(format object.Format) worktree.Filter {
	return pipelineWorktreeFilter{p: p, format: format}
}

type contextGuardedReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextGuardedReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// ResolvedAttributes supplies pre-evaluated conversion attributes for a path,
// bypassing [Options.Attrs] lookup when set on [Request.Attributes].
type ResolvedAttributes struct {
	Text     attr.State
	CRLF     attr.State
	EOL      attr.State
	Encoding attr.State
	Ident    attr.State
	Filter   attr.State
}

// Options configures a Git-profile [Converter] without consulting ambient
// configuration, environment variables, or host filesystem state.
type Options struct {
	Attrs              attr.Reader
	Format             object.Format
	EOL                EOLOptions
	Encoding           EncodingConverter
	RoundTrip          RoundTripChecker
	Drivers            DriverRegistry
	AllowMissingDriver bool
	AllowFailedDriver  bool
}

// DefaultOptions returns core Git-profile conversion options for format with
// [DefaultEOLOptions] and [DefaultUnicodeConverter].
func DefaultOptions(format object.Format) Options {
	return Options{
		Format:   format,
		EOL:      DefaultEOLOptions(),
		Encoding: DefaultUnicodeConverter(),
	}
}

// Request describes a single inbound or outbound Git-profile conversion
// invocation on [Converter.ConvertStream]. A non-nil RecordedContent (including
// an empty slice) indicates that previously recorded content is available.
type Request struct {
	Path            string
	Direction       worktree.FilterDirection
	Format          object.Format
	Attributes      opt.Val[ResolvedAttributes]
	ComparisonOnly  bool
	Renormalize     bool
	RecordedContent []byte
	CheckoutRef     reference.Name
	CheckoutTreeish object.ID
	CheckoutBlob    object.ID
}

// Result holds structured findings and permitted driver fallback records
// available after a [Stream] reaches clean EOF completion.
type Result struct {
	SafetyFindings []SafetyFinding
	Fallbacks      []DriverFallback
}

func (r Result) clone() Result {
	return Result{
		SafetyFindings: slices.Clone(r.SafetyFindings),
		Fallbacks:      slices.Clone(r.Fallbacks),
	}
}

// Stream delivers converted bytes as an [io.ReadCloser] and exposes terminal
// conversion metadata via [Stream.Result] once reading completes cleanly.
type Stream struct {
	ctx         context.Context
	r           io.Reader
	tracker     *sourceErrorTracker
	stepClosers []io.Closer
	srcClosers  []io.Closer

	mu            sync.Mutex
	res           Result
	completed     bool
	failed        bool
	closed        bool
	stepCloseOnce sync.Once
	stepCloseErr  error
	srcCloseOnce  sync.Once
	srcCloseErr   error
}

func newStream(
	ctx context.Context,
	r io.Reader,
	tracker *sourceErrorTracker,
	stepClosers []io.Closer,
	srcClosers []io.Closer,
	initial Result,
) *Stream {
	return &Stream{
		ctx:         ctx,
		r:           r,
		tracker:     tracker,
		stepClosers: stepClosers,
		srcClosers:  srcClosers,
		res:         initial.clone(),
	}
}

func (s *Stream) addFallback(fb DriverFallback) {
	s.mu.Lock()
	s.res.Fallbacks = append(s.res.Fallbacks, fb)
	s.mu.Unlock()
}

func closeAllClosers(closers []io.Closer) error {
	var errs []error
	for _, c := range closers {
		if c != nil {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(errs) == 1 {
		return errs[0]
	}
	if len(errs) > 1 {
		return errors.Join(errs...)
	}
	return nil
}

func (s *Stream) closeStepResources() error {
	s.stepCloseOnce.Do(func() {
		s.stepCloseErr = closeAllClosers(s.stepClosers)
	})
	return s.stepCloseErr
}

func (s *Stream) closeResources() error {
	stepErr := s.closeStepResources()
	s.srcCloseOnce.Do(func() {
		s.srcCloseErr = closeAllClosers(s.srcClosers)
	})
	if stepErr != nil && s.srcCloseErr != nil {
		return errors.Join(stepErr, s.srcCloseErr)
	}
	if stepErr != nil {
		return stepErr
	}
	return s.srcCloseErr
}

// Read reads converted bytes into p, checking context cancellation ahead of
// making any underlying source or driver demand.
func (s *Stream) Read(p []byte) (int, error) {
	if s == nil {
		return 0, errors.New("rules/filter: nil Stream")
	}
	if err := s.ctx.Err(); err != nil {
		s.mu.Lock()
		if !s.completed {
			s.failed = true
		}
		s.mu.Unlock()
		return 0, err
	}

	s.mu.Lock()
	if s.closed {
		done := s.completed
		s.mu.Unlock()
		if done {
			return 0, io.EOF
		}
		return 0, errors.New("rules/filter: conversion stream closed before completion")
	}
	if s.completed {
		s.mu.Unlock()
		return 0, io.EOF
	}
	s.mu.Unlock()

	n, err := s.r.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			_ = s.closeStepResources()
			if s.tracker != nil {
				s.tracker.stopRetaining()
				if sErr := s.tracker.drainToEOF(); sErr != nil {
					_ = s.closeResources()
					s.mu.Lock()
					s.failed = true
					s.mu.Unlock()
					return n, sErr
				}
			}
			if cErr := s.closeResources(); cErr != nil {
				s.mu.Lock()
				s.failed = true
				s.mu.Unlock()
				return n, cErr
			}
			s.mu.Lock()
			if !s.failed && !s.closed {
				s.completed = true
			}
			s.mu.Unlock()
			return n, io.EOF
		}
		_ = s.closeResources()
		s.mu.Lock()
		s.failed = true
		s.mu.Unlock()
		if s.tracker != nil {
			if sErr := s.tracker.firstSourceError(); sErr != nil {
				return n, sErr
			}
		}
		return n, err
	}
	return n, nil
}

// Close releases the underlying source stream (when closable) and any active
// per-invocation step or driver streams idempotently.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	if !s.completed {
		s.failed = true
	}
	s.mu.Unlock()
	return s.closeResources()
}

// Result returns the conversion [Result] and true only after s has reached a
// clean EOF without error or early release.
func (s *Stream) Result() (Result, bool) {
	if s == nil {
		return Result{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.completed || s.failed {
		return Result{}, false
	}
	return s.res.clone(), true
}

// Converter implements Git-profile inbound and outbound content conversions and
// satisfies [worktree.Filter].
type Converter struct {
	opts Options
}

var _ worktree.Filter = (*Converter)(nil)

// NewConverter constructs an immutable [Converter] from opts.
func NewConverter(opts Options) *Converter {
	return &Converter{opts: opts}
}

func (c *Converter) effectiveOptions() Options {
	if c == nil {
		return Options{}
	}
	return c.opts
}

var conversionAttrNames = []string{
	"text",
	"crlf",
	"eol",
	"working-tree-encoding",
	"ident",
	"filter",
}

func resolveConversionAttributes(ctx context.Context, reader attr.Reader, path string, supplied opt.Val[ResolvedAttributes]) (ResolvedAttributes, error) {
	if resolved, ok := supplied.Get(); ok {
		return resolved, nil
	}
	if reader == nil {
		return ResolvedAttributes{}, nil
	}
	states, err := attr.Check(ctx, reader, path, conversionAttrNames...)
	if err != nil {
		return ResolvedAttributes{}, err
	}
	return ResolvedAttributes{
		Text:     states[0],
		CRLF:     states[1],
		EOL:      states[2],
		Encoding: states[3],
		Ident:    states[4],
		Filter:   states[5],
	}, nil
}

func selectEncodingCodec(st attr.State, path string, dir worktree.FilterDirection) (string, error) {
	switch st.Mode() {
	case attr.Unspecified:
		return "", nil
	case attr.Set, attr.Unset:
		return "", &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "working-tree-encoding",
			Value:     st.String(),
			Reason:    "true/false boolean states are not valid working-tree-encoding values",
		}
	case attr.Value:
		val := st.Value()
		if val == "" || IsUTF8Encoding(val) {
			return "", nil
		}
		return val, nil
	default:
		return "", &InvalidOptionsError{
			Path:      path,
			Direction: dir,
			Option:    "working-tree-encoding",
			Value:     st.String(),
			Reason:    "invalid working-tree-encoding attribute mode",
		}
	}
}

// Convert implements [worktree.Filter] by delegating to
// [Converter.ConvertStream].
func (c *Converter) Convert(ctx context.Context, req worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in Converter.Convert is misuse")
	}
	convReq := Request{
		Path:      req.Path,
		Direction: req.Direction,
	}
	if req.Direction == worktree.FilterSmudge {
		convReq.CheckoutBlob = req.TreeBlobID
	}
	return c.ConvertStream(ctx, convReq, src)
}

// ConvertStream performs a Git-profile inbound or outbound content conversion
// for req and src, returning a [Stream] whose [Stream.Result] becomes available
// upon clean EOF completion.
func (c *Converter) ConvertStream(ctx context.Context, req Request, src io.Reader) (*Stream, error) {
	if ctx == nil {
		panic("rules/filter: nil context.Context in Converter.ConvertStream is misuse")
	}
	if err := worktree.ValidatePath(req.Path, false); err != nil {
		return nil, &worktree.WorkspaceError{
			Kind:  worktree.ErrOutsideRoot,
			Op:    "filter",
			Path:  req.Path,
			Cause: err,
		}
	}

	opts := c.effectiveOptions()

	if req.Direction != worktree.FilterClean && req.Direction != worktree.FilterSmudge {
		return nil, &InvalidOptionsError{
			Path:      req.Path,
			Direction: req.Direction,
			Option:    "Direction",
			Value:     req.Direction.String(),
			Reason:    "direction must be clean or smudge",
		}
	}
	if _, err := ValidateEOLOptions(opts.EOL, req.Path, req.Direction); err != nil {
		return nil, err
	}
	if opts.Format != object.FormatUnset && !opts.Format.Valid() {
		return nil, &InvalidOptionsError{
			Path:      req.Path,
			Direction: req.Direction,
			Option:    "Options.Format",
			Value:     opts.Format.String(),
			Reason:    "invalid hash format",
		}
	}
	if req.Format != object.FormatUnset && !req.Format.Valid() {
		return nil, &InvalidOptionsError{
			Path:      req.Path,
			Direction: req.Direction,
			Option:    "Request.Format",
			Value:     req.Format.String(),
			Reason:    "invalid hash format",
		}
	}
	effectiveFormat := req.Format
	if effectiveFormat == object.FormatUnset {
		effectiveFormat = opts.Format
	}
	if src == nil {
		return nil, &InvalidOptionsError{
			Path:      req.Path,
			Direction: req.Direction,
			Option:    "Source",
			Reason:    "nil source reader",
		}
	}

	// When attributes were supplied inline, validate attribute-derived option
	// errors ahead of context cancellation
	if inlineAttrs, ok := req.Attributes.Get(); ok {
		if _, err := selectEncodingCodec(inlineAttrs.Encoding, req.Path, req.Direction); err != nil {
			return nil, err
		}
		if inlineAttrs.Ident.Mode() == attr.Set && !effectiveFormat.Valid() {
			return nil, &InvalidOptionsError{
				Path:      req.Path,
				Direction: req.Direction,
				Option:    "Format",
				Value:     effectiveFormat.String(),
				Reason:    "valid hash format is required when ident conversion is enabled",
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	attrs, err := resolveConversionAttributes(ctx, opts.Attrs, req.Path, req.Attributes)
	if err != nil {
		return nil, err
	}

	codec, err := selectEncodingCodec(attrs.Encoding, req.Path, req.Direction)
	if err != nil {
		return nil, err
	}
	identEnabled := attrs.Ident.Mode() == attr.Set
	if identEnabled && !effectiveFormat.Valid() {
		return nil, &InvalidOptionsError{
			Path:      req.Path,
			Direction: req.Direction,
			Option:    "Format",
			Value:     effectiveFormat.String(),
			Reason:    "valid hash format is required when ident conversion is enabled",
		}
	}

	eolAction, err := SelectEOL(attrs.Text, attrs.CRLF, attrs.EOL, opts.EOL, req.Path, req.Direction)
	if err != nil {
		return nil, err
	}

	hasDriverAttr := attrs.Filter.Mode() == attr.Value
	driverName := ""
	if hasDriverAttr {
		driverName = attrs.Filter.Value()
	}

	var srcClosers []io.Closer
	if sc, ok := src.(io.Closer); ok {
		srcClosers = append(srcClosers, sc)
	}

	// Fast identity path when no conversion stages are active.
	if !hasDriverAttr && codec == "" && eolAction.Text == TextDisabled && !identEnabled {
		tracker := &sourceErrorTracker{ctx: ctx, src: src}
		return newStream(ctx, tracker, tracker, nil, srcClosers, Result{}), nil
	}

	switch req.Direction {
	case worktree.FilterClean:
		return c.runInbound(ctx, opts, req, src, srcClosers, driverName, hasDriverAttr, codec, eolAction, identEnabled)
	case worktree.FilterSmudge:
		return c.runOutbound(ctx, opts, req, effectiveFormat, src, srcClosers, driverName, hasDriverAttr, codec, eolAction, identEnabled)
	default:
		return nil, &InvalidOptionsError{
			Path:      req.Path,
			Direction: req.Direction,
			Option:    "Direction",
			Value:     req.Direction.String(),
			Reason:    "direction must be clean or smudge",
		}
	}
}

func (c *Converter) buildDriverRequest(req Request) DriverRequest {
	dreq := DriverRequest{
		Path:           req.Path,
		Direction:      req.Direction,
		ComparisonOnly: req.ComparisonOnly,
	}
	if req.Direction == worktree.FilterClean {
		dreq.Renormalize = req.Renormalize
		if req.RecordedContent != nil {
			dreq.RecordedContent = slices.Clone(req.RecordedContent)
		}
	} else {
		dreq.CheckoutRef = req.CheckoutRef
		dreq.CheckoutTreeish = req.CheckoutTreeish
		dreq.CheckoutBlob = req.CheckoutBlob
	}
	return dreq
}

func (c *Converter) runInbound(
	ctx context.Context,
	opts Options,
	req Request,
	src io.Reader,
	srcClosers []io.Closer,
	driverName string,
	hasDriverAttr bool,
	codec string,
	eolAction EOLAction,
	identEnabled bool,
) (*Stream, error) {
	var res Result
	hasPostDriverStages := codec != "" || eolAction.Text != TextDisabled || identEnabled

	// Stage 1: Inbound filter driver.
	if hasDriverAttr && !hasPostDriverStages {
		stream, handledAsStream, err := c.startTerminalDriverStage(ctx, opts, req, src, srcClosers, driverName, res)
		if handledAsStream || err != nil {
			return stream, err
		}
	}

	var curBytes []byte
	if hasDriverAttr {
		var fb *DriverFallback
		var err error
		curBytes, fb, err = c.runBufferedDriverStage(ctx, opts, req, src, driverName)
		if err != nil {
			return nil, err
		}
		if fb != nil {
			res.Fallbacks = append(res.Fallbacks, *fb)
		}
	} else {
		tracker := &sourceErrorTracker{ctx: ctx, src: src}
		var err error
		curBytes, err = readAllWithContext(ctx, tracker)
		if err != nil {
			if sErr := tracker.firstSourceError(); sErr != nil {
				return nil, sErr
			}
			return nil, err
		}
	}

	// Stage 2: Working-tree decoding to UTF-8.
	if codec != "" {
		decoded, err := runInboundEncodingStage(ctx, opts, req, codec, curBytes)
		if err != nil {
			return nil, err
		}
		curBytes = decoded
	}

	// Stage 3: Inbound line-ending normalization & safety check.
	if eolAction.Text != TextDisabled {
		normalized, finding, err := NormalizeInboundEOL(
			curBytes,
			eolAction,
			opts.EOL.Safety,
			req.Renormalize,
			req.RecordedContent,
			req.Path,
		)
		if err != nil {
			return nil, err
		}
		if opts.EOL.Safety == SafetyReport && finding.Loss != LossNone {
			res.SafetyFindings = append(res.SafetyFindings, finding)
		}
		curBytes = normalized
	}

	// Stage 4: Ident collapse.
	if identEnabled {
		curBytes = CollapseIdent(curBytes)
	}

	bodyReader := &encodedBytesReader{ctx: ctx, data: curBytes}
	return newStream(ctx, bodyReader, nil, []io.Closer{bodyReader}, srcClosers, res), nil
}

func (c *Converter) runOutbound(
	ctx context.Context,
	opts Options,
	req Request,
	format object.Format,
	src io.Reader,
	srcClosers []io.Closer,
	driverName string,
	hasDriverAttr bool,
	codec string,
	eolAction EOLAction,
	identEnabled bool,
) (*Stream, error) {
	var res Result
	hasPreDriverStages := identEnabled || eolAction.Text != TextDisabled || codec != ""

	if !hasPreDriverStages && hasDriverAttr {
		stream, handledAsStream, err := c.startTerminalDriverStage(ctx, opts, req, src, srcClosers, driverName, res)
		if handledAsStream || err != nil {
			return stream, err
		}
		tracker := &sourceErrorTracker{ctx: ctx, src: src}
		return newStream(ctx, tracker, tracker, nil, srcClosers, res), nil
	}

	tracker := &sourceErrorTracker{ctx: ctx, src: src}
	curBytes, err := readAllWithContext(ctx, tracker)
	if err != nil {
		if sErr := tracker.firstSourceError(); sErr != nil {
			return nil, sErr
		}
		return nil, err
	}

	// Stage 1: Ident expansion using the hash of the complete original stored bytes
	// before any outbound transformation.
	if identEnabled {
		blobID, err := object.HashObject(ctx, format, object.KindBlob, int64(len(curBytes)), bytes.NewReader(curBytes))
		if err != nil {
			return nil, err
		}
		expanded, err := ExpandIdent(curBytes, blobID)
		if err != nil {
			return nil, err
		}
		curBytes = expanded
	}

	// Stage 2: Outbound line-ending expansion.
	if eolAction.Text != TextDisabled {
		expandedEOL, err := ExpandOutboundEOL(curBytes, eolAction, req.Path)
		if err != nil {
			return nil, err
		}
		curBytes = expandedEOL
	}

	// Stage 3: Outbound working-tree encoding.
	if codec != "" {
		encoded, err := runOutboundEncodingStage(ctx, opts, req, codec, curBytes)
		if err != nil {
			return nil, err
		}
		curBytes = encoded
	}

	// Stage 4: Outbound filter driver.
	if hasDriverAttr {
		stepSrc := bytes.NewReader(curBytes)
		stream, handledAsStream, err := c.startTerminalDriverStage(ctx, opts, req, stepSrc, srcClosers, driverName, res)
		if handledAsStream || err != nil {
			return stream, err
		}
	}

	bodyReader := &encodedBytesReader{ctx: ctx, data: curBytes}
	return newStream(ctx, bodyReader, nil, []io.Closer{bodyReader}, srcClosers, res), nil
}

// startTerminalDriverStage handles a driver step when no subsequent stages
// follow it, keeping driver output streaming (including concurrent delayed
// smudge submissions) rather than eagerly blocking on driver output inside
// ConvertStream.
func (c *Converter) startTerminalDriverStage(
	ctx context.Context,
	opts Options,
	req Request,
	stepInput io.Reader,
	srcClosers []io.Closer,
	driverName string,
	res Result,
) (*Stream, bool, error) {
	var drv Driver
	var found bool
	if opts.Drivers != nil {
		drv, found = opts.Drivers.LookupDriver(driverName)
	}

	if !found {
		if req.Direction == worktree.FilterClean {
			if !opts.AllowMissingDriver {
				return nil, false, &MissingError{
					Path:      req.Path,
					Direction: req.Direction,
					Driver:    driverName,
					Required:  false,
					Reason:    "unconfigured inbound filter driver",
				}
			}
			res.Fallbacks = append(res.Fallbacks, DriverFallback{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Kind:      FallbackMissingDriver,
			})
		}
		tracker := &sourceErrorTracker{ctx: ctx, src: stepInput}
		return newStream(ctx, tracker, tracker, nil, srcClosers, res), true, nil
	}

	drvStream := drv.streamFor(req.Direction)
	if drvStream == nil {
		if drv.Required {
			return nil, false, &MissingError{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Required:  true,
				Reason:    "required filter driver lacks requested direction",
			}
		}
		tracker := &sourceErrorTracker{ctx: ctx, src: stepInput}
		return newStream(ctx, tracker, tracker, nil, srcClosers, res), true, nil
	}

	allowFallback := !drv.Required && opts.AllowFailedDriver
	tracker := &sourceErrorTracker{
		ctx:    ctx,
		src:    stepInput,
		retain: !drv.Required,
	}

	dreq := c.buildDriverRequest(req)
	rc, handled, err := drvStream.ApplyDriver(ctx, dreq, tracker)
	if err != nil {
		mapped, ffErr := classifyDriverErr(ctx, tracker, req.Path, req.Direction, driverName, err)
		if ffErr == nil || !allowFallback {
			return nil, false, mapped
		}
		origBytes, drainErr := tracker.drainAll()
		if drainErr != nil {
			return nil, false, drainErr
		}
		res.Fallbacks = append(res.Fallbacks, DriverFallback{
			Path:      req.Path,
			Direction: req.Direction,
			Driver:    driverName,
			Kind:      FallbackFailedDriver,
			Err:       ffErr,
		})
		bodyReader := &encodedBytesReader{ctx: ctx, data: origBytes}
		return newStream(ctx, bodyReader, nil, []io.Closer{bodyReader}, srcClosers, res), true, nil
	}

	if !handled {
		if rc != nil {
			_ = rc.Close()
		}
		if sErr := tracker.firstSourceError(); sErr != nil {
			return nil, false, sErr
		}
		if drv.Required {
			return nil, false, &MissingError{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Required:  true,
				Reason:    "required filter driver lacks negotiated capability for direction",
			}
		}
		var replay io.Reader = tracker
		if tracker.buf.Len() > 0 {
			replay = io.MultiReader(bytes.NewReader(bytes.Clone(tracker.buf.Bytes())), tracker)
		}
		return newStream(ctx, replay, tracker, nil, srcClosers, res), true, nil
	}

	if !allowFallback {
		tracker.stopRetaining()
	}

	if rc == nil {
		ffErr := &FailedError{
			Path:      req.Path,
			Direction: req.Direction,
			Driver:    driverName,
			Reason:    "filter driver returned nil stream",
		}
		if !allowFallback {
			return nil, false, ffErr
		}
		origBytes, drainErr := tracker.drainAll()
		if drainErr != nil {
			return nil, false, drainErr
		}
		res.Fallbacks = append(res.Fallbacks, DriverFallback{
			Path:      req.Path,
			Direction: req.Direction,
			Driver:    driverName,
			Kind:      FallbackFailedDriver,
			Err:       ffErr,
		})
		bodyReader := &encodedBytesReader{ctx: ctx, data: origBytes}
		return newStream(ctx, bodyReader, nil, []io.Closer{bodyReader}, srcClosers, res), true, nil
	}

	if allowFallback {
		var outStream *Stream
		fbReader := &fallbackDriverReader{
			ctx:        ctx,
			rc:         rc,
			tracker:    tracker,
			path:       req.Path,
			dir:        req.Direction,
			driverName: driverName,
		}
		outStream = newStream(ctx, fbReader, tracker, []io.Closer{fbReader}, srcClosers, res)
		fbReader.onFallback = outStream.addFallback
		return outStream, true, nil
	}

	drvReader := &streamingDriverReader{
		ctx:        ctx,
		rc:         rc,
		tracker:    tracker,
		path:       req.Path,
		dir:        req.Direction,
		driverName: driverName,
	}
	return newStream(ctx, drvReader, tracker, []io.Closer{drvReader}, srcClosers, res), true, nil
}

func (c *Converter) runBufferedDriverStage(
	ctx context.Context,
	opts Options,
	req Request,
	stepInput io.Reader,
	driverName string,
) ([]byte, *DriverFallback, error) {
	var drv Driver
	var found bool
	if opts.Drivers != nil {
		drv, found = opts.Drivers.LookupDriver(driverName)
	}

	if !found {
		if req.Direction == worktree.FilterClean && !opts.AllowMissingDriver {
			return nil, nil, &MissingError{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Required:  false,
				Reason:    "unconfigured inbound filter driver",
			}
		}
		tracker := &sourceErrorTracker{ctx: ctx, src: stepInput}
		raw, err := readAllWithContext(ctx, tracker)
		if err != nil {
			if sErr := tracker.firstSourceError(); sErr != nil {
				return nil, nil, sErr
			}
			return nil, nil, err
		}
		var fb *DriverFallback
		if req.Direction == worktree.FilterClean {
			fb = &DriverFallback{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Kind:      FallbackMissingDriver,
			}
		}
		return raw, fb, nil
	}

	drvStream := drv.streamFor(req.Direction)
	if drvStream == nil {
		if drv.Required {
			return nil, nil, &MissingError{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Required:  true,
				Reason:    "required filter driver lacks requested direction",
			}
		}
		tracker := &sourceErrorTracker{ctx: ctx, src: stepInput}
		raw, err := readAllWithContext(ctx, tracker)
		if err != nil {
			if sErr := tracker.firstSourceError(); sErr != nil {
				return nil, nil, sErr
			}
			return nil, nil, err
		}
		return raw, nil, nil
	}

	// Retain input bytes whenever the driver is optional so unhandled
	// capability negotiation or permitted failed-driver fallback can recover
	// the exact input bytes.
	tracker := &sourceErrorTracker{
		ctx:    ctx,
		src:    stepInput,
		retain: !drv.Required,
	}

	dreq := c.buildDriverRequest(req)
	rc, handled, err := drvStream.ApplyDriver(ctx, dreq, tracker)
	if err != nil {
		mapped, ffErr := classifyDriverErr(ctx, tracker, req.Path, req.Direction, driverName, err)
		if ffErr == nil || drv.Required || !opts.AllowFailedDriver {
			return nil, nil, mapped
		}
		origBytes, drainErr := tracker.drainAll()
		if drainErr != nil {
			return nil, nil, drainErr
		}
		return origBytes, &DriverFallback{
			Path:      req.Path,
			Direction: req.Direction,
			Driver:    driverName,
			Kind:      FallbackFailedDriver,
			Err:       ffErr,
		}, nil
	}

	if !handled {
		if rc != nil {
			_ = rc.Close()
		}
		if sErr := tracker.firstSourceError(); sErr != nil {
			return nil, nil, sErr
		}
		if drv.Required {
			return nil, nil, &MissingError{
				Path:      req.Path,
				Direction: req.Direction,
				Driver:    driverName,
				Required:  true,
				Reason:    "required filter driver lacks negotiated capability for direction",
			}
		}
		origBytes, drainErr := tracker.drainAll()
		if drainErr != nil {
			return nil, nil, drainErr
		}
		return origBytes, nil, nil
	}

	if rc == nil {
		ffErr := &FailedError{
			Path:      req.Path,
			Direction: req.Direction,
			Driver:    driverName,
			Reason:    "filter driver returned nil stream",
		}
		if drv.Required || !opts.AllowFailedDriver {
			return nil, nil, ffErr
		}
		origBytes, drainErr := tracker.drainAll()
		if drainErr != nil {
			return nil, nil, drainErr
		}
		return origBytes, &DriverFallback{
			Path:      req.Path,
			Direction: req.Direction,
			Driver:    driverName,
			Kind:      FallbackFailedDriver,
			Err:       ffErr,
		}, nil
	}

	outBytes, readErr := readAllWithContext(ctx, rc)
	closeErr := rc.Close()

	var drvErr error
	if readErr != nil {
		drvErr = readErr
	} else if closeErr != nil {
		drvErr = closeErr
	}

	if drvErr == nil {
		tracker.stopRetaining()
		if sErr := tracker.drainToEOF(); sErr != nil {
			return nil, nil, sErr
		}
		return outBytes, nil, nil
	}

	mapped, ffErr := classifyDriverErr(ctx, tracker, req.Path, req.Direction, driverName, drvErr)
	if ffErr == nil || drv.Required || !opts.AllowFailedDriver {
		return nil, nil, mapped
	}

	origBytes, drainErr := tracker.drainAll()
	if drainErr != nil {
		return nil, nil, drainErr
	}
	return origBytes, &DriverFallback{
		Path:      req.Path,
		Direction: req.Direction,
		Driver:    driverName,
		Kind:      FallbackFailedDriver,
		Err:       ffErr,
	}, nil
}

func normalizeEncodingStageError(
	ctx context.Context,
	path string,
	dir worktree.FilterDirection,
	codec string,
	operation string,
	err error,
) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ctxErr
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var capErr *object.CapabilityUnavailableError
	if errors.As(err, &capErr) && capErr != nil {
		cp := *capErr
		if cp.Subject == "" {
			cp.Subject = path
		}
		return &cp
	}
	var encErr *EncodingError
	if errors.As(err, &encErr) && encErr != nil {
		cp := *encErr
		cp.Path = path
		cp.Direction = dir
		if cp.Codec == "" {
			cp.Codec = codec
		}
		if operation == "roundtrip" {
			cp.Operation = "roundtrip"
		} else if cp.Operation == "" {
			cp.Operation = operation
		}
		return &cp
	}
	return &EncodingError{
		Path:      path,
		Direction: dir,
		Codec:     codec,
		Operation: operation,
		Reason:    "encoding conversion failed",
		Cause:     err,
	}
}

func runInboundEncodingStage(
	ctx context.Context,
	opts Options,
	req Request,
	codec string,
	inBytes []byte,
) ([]byte, error) {
	if opts.Encoding == nil || !opts.Encoding.SupportsEncoding(codec, EncodeToUTF8) {
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
			Subject:    req.Path,
		}
	}
	checkRT := opts.RoundTrip != nil && opts.RoundTrip.CheckRoundTrip(codec)
	if checkRT && !opts.Encoding.SupportsEncoding(codec, EncodeFromUTF8) {
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
			Subject:    req.Path,
		}
	}
	if len(inBytes) == 0 {
		return slices.Clone(inBytes), nil
	}
	if err := validateInboundUTFBOM(codec, inBytes, req.Path); err != nil {
		return nil, err
	}

	rc, err := opts.Encoding.ConvertEncoding(ctx, codec, EncodeToUTF8, bytes.NewReader(inBytes))
	if err != nil {
		return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterClean, codec, "decode", err)
	}
	decoded, readErr := readAllWithContext(ctx, rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterClean, codec, "decode", readErr)
	}
	if closeErr != nil {
		return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterClean, codec, "decode", closeErr)
	}

	if checkRT {
		reRC, reErr := opts.Encoding.ConvertEncoding(ctx, codec, EncodeFromUTF8, bytes.NewReader(decoded))
		if reErr != nil {
			return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterClean, codec, "roundtrip", reErr)
		}
		reEncoded, reReadErr := readAllWithContext(ctx, reRC)
		reCloseErr := reRC.Close()
		if reReadErr != nil {
			return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterClean, codec, "roundtrip", reReadErr)
		}
		if reCloseErr != nil {
			return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterClean, codec, "roundtrip", reCloseErr)
		}
		if !bytes.Equal(inBytes, reEncoded) {
			return nil, &EncodingError{
				Path:      req.Path,
				Direction: worktree.FilterClean,
				Codec:     codec,
				Operation: "roundtrip",
				Reason:    "re-encoded UTF-8 output does not match original working-tree bytes",
			}
		}
	}

	return decoded, nil
}

func runOutboundEncodingStage(
	ctx context.Context,
	opts Options,
	req Request,
	codec string,
	inBytes []byte,
) ([]byte, error) {
	if opts.Encoding == nil || !opts.Encoding.SupportsEncoding(codec, EncodeFromUTF8) {
		return nil, &object.CapabilityUnavailableError{
			Capability: "working-tree-encoding:" + codec,
			Subject:    req.Path,
		}
	}
	if len(inBytes) == 0 {
		return slices.Clone(inBytes), nil
	}

	rc, err := opts.Encoding.ConvertEncoding(ctx, codec, EncodeFromUTF8, bytes.NewReader(inBytes))
	if err != nil {
		return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterSmudge, codec, "encode", err)
	}
	encoded, readErr := readAllWithContext(ctx, rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterSmudge, codec, "encode", readErr)
	}
	if closeErr != nil {
		return nil, normalizeEncodingStageError(ctx, req.Path, worktree.FilterSmudge, codec, "encode", closeErr)
	}
	return encoded, nil
}
