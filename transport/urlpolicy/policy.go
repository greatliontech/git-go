// Package urlpolicy defines caller-supplied URL consent policies, indirect
// destination provenance tracking, and secret-redacting refusal errors for
// transport carriers, remote alternates, bundle/pack URIs, submodules, and
// external repository directory locations.
//
// Indirect URLs taken from repository content, configuration, environment
// variables, peers, or carrier redirects require explicit [Policy] consent
// before any connection, request, subprocess launch, or local-file open occurs.
// Passing a nil [Policy] to [Check] denies by default with [ErrURLRefused], and
// provenance helpers ([ResolvePreservingOrigin] and [URLCheckRequest.WithRedirect])
// retain the original indirect [Origin] across relative resolution, URL
// rewrites, and redirects rather than converting indirect addresses into
// caller-chosen ones.
package urlpolicy

import (
	"context"
	"errors"
)

// OriginKind identifies the source class of an indirect URL or local path.
type OriginKind string

const (
	// OriginRedirect identifies a URL supplied by an HTTP or protocol redirect.
	OriginRedirect OriginKind = "redirect"
	// OriginRemoteConfig identifies a URL read from remote configuration.
	OriginRemoteConfig OriginKind = "remote-config"
	// OriginAlternates identifies an object alternate location (`objects/info/alternates` or `http-alternates`).
	OriginAlternates OriginKind = "alternates"
	// OriginSubmodule identifies a submodule repository URL (such as from `.gitmodules`).
	OriginSubmodule OriginKind = "submodule"
	// OriginBundleURI identifies an advertised or configured `bundle-uri` location.
	OriginBundleURI OriginKind = "bundle-uri"
	// OriginPackURI identifies a protocol-v2 `packfile-uris` pack URL.
	OriginPackURI OriginKind = "pack-uri"
	// OriginHelper identifies an address delegated to or returned by a remote helper.
	OriginHelper OriginKind = "helper"
	// OriginEnvironment identifies a URL or path read from host environment variables.
	OriginEnvironment OriginKind = "environment"
	// OriginContent identifies a URL embedded inside repository or wire content.
	OriginContent OriginKind = "content"
)

// Origin describes where an indirect URL or path came from, including its
// resolution base when resolved from a relative entry or redirect.
type Origin struct {
	Kind   OriginKind
	Source string
	Key    string
	Base   string
}

// Sanitize returns a copy of o with Source and Base redacted via [RedactURL].
func (o Origin) Sanitize() Origin {
	o.Source = RedactURL(o.Source)
	o.Base = RedactURL(o.Base)
	return o
}

// URLCheckRequest carries a candidate destination URL or local path and its
// provenance to [Policy.CheckURL].
type URLCheckRequest struct {
	Target string
	Origin Origin
}

// Sanitize returns a copy of r with Target and Origin.Base redacted via [RedactURL].
func (r URLCheckRequest) Sanitize() URLCheckRequest {
	return URLCheckRequest{
		Target: RedactURL(r.Target),
		Origin: r.Origin.Sanitize(),
	}
}

// WithRedirect derives the [URLCheckRequest] for a carrier redirect to
// nextTarget, preserving any existing indirect [Origin] provenance or
// recording [OriginRedirect] with Base set to the redirecting Target when the
// initial request had no indirect OriginKind.
func (r URLCheckRequest) WithRedirect(nextTarget string) URLCheckRequest {
	orig := r.Origin
	if orig.Kind == "" {
		orig.Kind = OriginRedirect
		if orig.Base == "" {
			orig.Base = r.Target
		}
	} else if orig.Base == "" && r.Target != "" {
		orig.Base = r.Target
	}
	return URLCheckRequest{
		Target: nextTarget,
		Origin: orig,
	}
}

// ResolvePreservingOrigin returns a derived [URLCheckRequest] for resolvedTarget
// (after relative resolution, URL rewriting, or helper handoff) that preserves
// req's indirect [Origin] provenance intact rather than converting it into a
// caller-chosen address.
func ResolvePreservingOrigin(req URLCheckRequest, resolvedTarget string) URLCheckRequest {
	orig := req.Origin
	if orig.Base == "" && req.Target != "" && req.Target != resolvedTarget {
		orig.Base = req.Target
	}
	return URLCheckRequest{
		Target: resolvedTarget,
		Origin: orig,
	}
}

// Policy decides whether a destination URL or local path and its [Origin]
// may be accessed.
type Policy interface {
	CheckURL(ctx context.Context, req URLCheckRequest) error
}

// PolicyFunc adapts an ordinary function to [Policy]. A nil function
// denies all destinations with [ErrURLRefused].
type PolicyFunc func(ctx context.Context, req URLCheckRequest) error

// CheckURL invokes f(ctx, req), or refuses req if f is nil.
func (f PolicyFunc) CheckURL(ctx context.Context, req URLCheckRequest) error {
	if ctx == nil {
		panic("urlpolicy: nil context.Context in PolicyFunc.CheckURL is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f == nil {
		return NewRefusedError(req, "nil PolicyFunc", nil)
	}
	return f(ctx, req)
}

type denyAllPolicy struct{}

func (denyAllPolicy) CheckURL(ctx context.Context, req URLCheckRequest) error {
	if ctx == nil {
		panic("urlpolicy: nil context.Context in DenyAll.CheckURL is misuse")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return NewRefusedError(req, "denied by default URL policy", nil)
}

type allowAllPolicy struct{}

func (allowAllPolicy) CheckURL(ctx context.Context, _ URLCheckRequest) error {
	if ctx == nil {
		panic("urlpolicy: nil context.Context in AllowAll.CheckURL is misuse")
	}
	return ctx.Err()
}

// DenyAll returns a [Policy] that refuses every destination with [ErrURLRefused].
func DenyAll() Policy { return denyAllPolicy{} }

// AllowAll returns a [Policy] that admits every destination while still
// honoring context cancellation.
func AllowAll() Policy { return allowAllPolicy{} }

func isNilPolicy(p Policy) bool {
	if p == nil {
		return true
	}
	if fn, ok := p.(PolicyFunc); ok && fn == nil {
		return true
	}
	return false
}

// Check evaluates policy for req, denying by default with [ErrURLRefused] when
// policy is nil, checking context cancellation before invoking policy, and
// ensuring any policy denial matches [ErrURLRefused] and carries a sanitized
// [*URLRefusedError].
func Check(ctx context.Context, policy Policy, req URLCheckRequest) error {
	if ctx == nil {
		panic("urlpolicy: nil context.Context in Check is misuse")
	}
	if isNilPolicy(policy) {
		return NewRefusedError(req, "no URL policy configured", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := policy.CheckURL(ctx, req)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && !errors.Is(err, ErrURLRefused) {
		return err
	}
	var refErr *URLRefusedError
	if errors.As(err, &refErr) && refErr != nil {
		rawRefReq := URLCheckRequest{Target: refErr.Target, Origin: refErr.Origin}
		merged := *refErr
		if merged.Target == "" {
			merged.Target = req.Target
		}
		if merged.Origin.Kind == "" {
			merged.Origin.Kind = req.Origin.Kind
		}
		if merged.Origin.Source == "" {
			merged.Origin.Source = req.Origin.Source
		}
		if merged.Origin.Key == "" {
			merged.Origin.Key = req.Origin.Key
		}
		if merged.Origin.Base == "" {
			merged.Origin.Base = req.Origin.Base
		}
		merged.Reason = sanitizeReason(merged.Reason, req, rawRefReq)
		return merged.Sanitized()
	}
	return NewRefusedError(req, err.Error(), err)
}
