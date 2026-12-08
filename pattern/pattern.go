// Package pattern defines the narrow string/byte-string pattern-matching,
// subtree-pruning, and glob-compilation capability interfaces shared across
// git-go subsystems.
//
// Callers may supply any compiled matcher whose Match method accepts a string
// (for example, github.com/greatliontech/glob's *glob.Pattern, a native Git
// wildmatch implementation, or a Func predicate) without coupling core stores
// or selectors to a concrete pattern engine.
package pattern

import "fmt"

// MaxPatternFileSize is the 100 MiB upper bound on exclude and sparse-checkout
// pattern files and blobs.
const MaxPatternFileSize = 100 * 1024 * 1024

// PatternDecision reports the tri-state outcome of matching a path against an
// ordered path-pattern list.
//
// In non-cone sparse-checkout evaluation, [DecisionInclude] includes the path
// and [DecisionExclude] excludes it; in ignore-rule evaluation,
// [DecisionInclude] ignores the path and [DecisionExclude] re-includes
// (un-ignores) it; in both domains [DecisionUndecided] means no rule matched at
// this level.
type PatternDecision int8

const (
	// DecisionUndecided indicates that no pattern in the list matched the path.
	DecisionUndecided PatternDecision = 0
	// DecisionInclude indicates that the last matching pattern was positive.
	DecisionInclude PatternDecision = 1
	// DecisionExclude indicates that the last matching pattern was '!'-negated.
	DecisionExclude PatternDecision = -1
)

// Valid reports whether d is a recognized [PatternDecision].
func (d PatternDecision) Valid() bool {
	return d == DecisionUndecided || d == DecisionInclude || d == DecisionExclude
}

// String returns the human-readable name of d.
func (d PatternDecision) String() string {
	switch d {
	case DecisionUndecided:
		return "undecided"
	case DecisionInclude:
		return "include"
	case DecisionExclude:
		return "exclude"
	default:
		return fmt.Sprintf("PatternDecision(%d)", int8(d))
	}
}

// PathPatternMatcher evaluates ordered path-pattern inclusion or exclusion
// decisions for files and directories.
type PathPatternMatcher interface {
	Match(path string, isDir bool) PatternDecision
}

// PathPatternMatcherFunc adapts an ordinary function to [PathPatternMatcher].
type PathPatternMatcherFunc func(path string, isDir bool) PatternDecision

// Match invokes f(path, isDir), returning [DecisionUndecided] when f is nil.
func (f PathPatternMatcherFunc) Match(path string, isDir bool) PatternDecision {
	if f == nil {
		return DecisionUndecided
	}
	return f(path, isDir)
}

// PathPatternParser compiles raw newline-separated path-pattern bytes (such as
// non-cone sparse-checkout or ignore blobs) into a reusable [PathPatternMatcher].
type PathPatternParser interface {
	ParsePathPatterns(data []byte) (PathPatternMatcher, error)
}

// PathPatternParserFunc adapts an ordinary function to [PathPatternParser].
type PathPatternParserFunc func(data []byte) (PathPatternMatcher, error)

// ParsePathPatterns invokes f(data), returning (nil, nil) when f is nil.
func (f PathPatternParserFunc) ParsePathPatterns(data []byte) (PathPatternMatcher, error) {
	if f == nil {
		return nil, nil
	}
	return f(data)
}

// Matcher reports whether input matches a pattern.
// In Go, string holds arbitrary byte sequences as well as UTF-8 text.
type Matcher interface {
	Match(input string) bool
}

// Func adapts an ordinary predicate function to the [Matcher] interface.
type Func func(input string) bool

// Match calls f(input), returning false when f is nil.
func (f Func) Match(input string) bool {
	if f == nil {
		return false
	}
	return f(input)
}

// SubtreeMatcher is an optional capability on [Matcher] reporting whether a
// directory subtree may contain any matching relative file path.
//
// Callers pass childPrefix as "" for the root tree or a '/'-terminated
// directory prefix such as "a/b/" or "/". Returning false proves that
// Match(childPrefix + rel) is false for every non-empty valid relative file
// path rel (without leading '/', trailing '/', or "//"). Returning true permits
// traversal when a descendant match cannot be ruled out.
type SubtreeMatcher interface {
	Matcher
	CanMatchInSubtree(childPrefix string) bool
}

// GlobOptions configures byte-level glob compilation via [GlobCompiler].
type GlobOptions struct {
	// Pathname prevents ordinary wildcards ('*', '?', '[...]') from matching '/'
	// and enables component-bounded '**' where supported.
	Pathname bool

	// CaseFold folds ASCII uppercase bytes ('A'..'Z') to lowercase ('a'..'z')
	// during matching.
	CaseFold bool
}

// GlobCompiler compiles a byte-level glob pattern under opts into a reusable
// [Matcher], returning a non-nil error when pattern syntax or opts are rejected
// by the provider.
type GlobCompiler interface {
	CompileGlob(pattern string, opts GlobOptions) (Matcher, error)
}

// GlobCompilerFunc adapts an ordinary function to [GlobCompiler].
type GlobCompilerFunc func(pattern string, opts GlobOptions) (Matcher, error)

// CompileGlob calls f(pattern, opts), returning (nil, nil) when f is nil.
func (f GlobCompilerFunc) CompileGlob(pattern string, opts GlobOptions) (Matcher, error) {
	if f == nil {
		return nil, nil
	}
	return f(pattern, opts)
}
