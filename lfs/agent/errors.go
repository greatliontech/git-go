// Package agent implements the standalone symmetric Git LFS custom transfer
// agent line-delimited JSON protocol (init, upload, download, progress,
// complete, terminate, and the lfs-standalone-file wire profile) for both
// caller-side worker pools and custom-agent server binaries.
package agent

import (
	"fmt"
	"net/url"
	"strings"
)

// ErrorKind classifies `lfs/agent` errors for [errors.Is] matching.
type ErrorKind string

// Error returns the canonical sentinel text of k.
func (k ErrorKind) Error() string { return string(k) }

// IsProgramRefusal reports whether k classifies a refused external program execution.
func (k ErrorKind) IsProgramRefusal() bool { return k == ErrProgramRefused }

const (
	// ErrInvalidOptions indicates invalid local options, bounds, OIDs, or non-UTF-8 paths.
	ErrInvalidOptions ErrorKind = "lfs/agent: invalid options"
	// ErrLimitExceeded indicates an exceeded JSON line, aggregate byte, message-count, stderr, or idle bound.
	ErrLimitExceeded ErrorKind = "lfs/agent: limit exceeded"
	// ErrAgentFailed indicates an agent handshake error, malformed/unexpected JSON message, or per-item error reply.
	ErrAgentFailed ErrorKind = "lfs/agent: agent failed"
	// ErrOutcomeUnknown indicates a broken upload agent exchange leaving remote mutation uncertain.
	ErrOutcomeUnknown ErrorKind = "lfs/agent: outcome unknown"
	// ErrProgramRefused indicates caller program permission denied starting a custom transfer agent subprocess.
	ErrProgramRefused ErrorKind = "lfs/agent: program refused"
)

// RedactText scrubs inline URL credentials/queries, Authorization headers, and
// common secret key=value tokens from s using only standard-library primitives.
func RedactText(s string) string {
	if s == "" {
		return ""
	}
	out := redactInlineURLs(s)
	out = redactBearerAndBasic(out)
	return out
}

func redactInlineURLs(s string) string {
	var b strings.Builder
	rem := s
	for {
		idx := strings.Index(rem, "://")
		if idx < 0 {
			b.WriteString(rem)
			break
		}
		start := idx
		for start > 0 {
			c := rem[start-1]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.' {
				start--
			} else {
				break
			}
		}
		if start == idx {
			b.WriteString(rem[:idx+3])
			rem = rem[idx+3:]
			continue
		}
		b.WriteString(rem[:start])
		rest := rem[start:]
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if c <= 0x20 || c == '"' || c == '\'' || c == '<' || c == '>' || c == ')' || c == ']' || c == '}' {
				end = i
				break
			}
		}
		token := strings.TrimRight(rest[:end], ".,;:")
		suffix := rest[len(token):end]
		b.WriteString(redactSingleURL(token))
		b.WriteString(suffix)
		rem = rest[end:]
	}
	return b.String()
}

func redactSingleURL(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	return redactMalformedURL(raw)
}

func redactMalformedURL(raw string) string {
	s := raw
	if qIdx := strings.IndexAny(s, "?#"); qIdx >= 0 {
		s = s[:qIdx]
	}
	if sIdx := strings.Index(s, "://"); sIdx >= 0 {
		schemePrefix := s[:sIdx+3]
		afterScheme := s[sIdx+3:]
		slashIdx := strings.IndexByte(afterScheme, '/')
		authority := afterScheme
		pathPart := ""
		if slashIdx >= 0 {
			authority = afterScheme[:slashIdx]
			pathPart = afterScheme[slashIdx:]
		}
		if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
			authority = authority[atIdx+1:]
		}
		return schemePrefix + authority + pathPart
	}
	return s
}

func redactBearerAndBasic(s string) string {
	lower := strings.ToLower(s)
	for _, marker := range []string{"authorization:", "bearer ", "basic ", "token=", "password="} {
		idx := strings.Index(lower, marker)
		for idx >= 0 {
			valStart := idx + len(marker)
			for valStart < len(s) && (s[valStart] == ' ' || s[valStart] == '\t') {
				valStart++
			}
			// If `Authorization: Bearer <tok>`, skip the scheme word so `<redacted>` replaces the secret.
			if marker == "authorization:" {
				restLower := strings.ToLower(s[valStart:])
				if strings.HasPrefix(restLower, "bearer ") {
					valStart += len("bearer ")
				} else if strings.HasPrefix(restLower, "basic ") {
					valStart += len("basic ")
				}
				for valStart < len(s) && (s[valStart] == ' ' || s[valStart] == '\t') {
					valStart++
				}
			}
			valEnd := valStart
			for valEnd < len(s) {
				c := s[valEnd]
				if c <= 0x20 || c == '"' || c == '\'' || c == ',' || c == ';' || c == '&' {
					break
				}
				valEnd++
			}
			if valEnd > valStart {
				s = s[:valStart] + "<redacted>" + s[valEnd:]
				lower = strings.ToLower(s)
				idx = strings.Index(lower[valStart+len("<redacted>"):], marker)
				if idx >= 0 {
					idx += valStart + len("<redacted>")
				}
			} else {
				break
			}
		}
	}
	return s
}

// InvalidOptionsError reports locally invalid `lfs/agent` options, bounds,
// OIDs, or non-UTF-8 file paths.
type InvalidOptionsError struct {
	Op     string
	Option string
	Value  string
	Reason string
	Cause  error
}

// Error formats e with secrets redacted.
func (e *InvalidOptionsError) Error() string {
	if e == nil {
		return ErrInvalidOptions.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Option != "" {
		meta = append(meta, "option="+e.Option)
	}
	if e.Value != "" {
		meta = append(meta, fmt.Sprintf("value=%q", RedactText(e.Value)))
	}
	reason := RedactText(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrInvalidOptions, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrInvalidOptions, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrInvalidOptions, reason)
	}
	return ErrInvalidOptions.Error()
}

// GoString formats e with secrets redacted.
func (e *InvalidOptionsError) GoString() string {
	if e == nil {
		return "(*agent.InvalidOptionsError)(nil)"
	}
	return fmt.Sprintf("&agent.InvalidOptionsError{%q}", e.Error())
}

// Kind returns [ErrInvalidOptions], or "" if e is nil.
func (e *InvalidOptionsError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrInvalidOptions
}

// Is matches [ErrInvalidOptions].
func (e *InvalidOptionsError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrInvalidOptions
}

// Unwrap returns e.Cause.
func (e *InvalidOptionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// LimitExceededError reports an exceeded line, aggregate byte, message-count,
// stderr, or idle timeout bound.
type LimitExceededError struct {
	Op          string
	LimitName   string
	Limit       int64
	Observed    int64
	HasObserved bool
	Reason      string
	Cause       error
}

// Error formats e.
func (e *LimitExceededError) Error() string {
	if e == nil {
		return ErrLimitExceeded.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.LimitName != "" {
		meta = append(meta, fmt.Sprintf("%s=%d", e.LimitName, e.Limit))
	}
	if e.HasObserved {
		meta = append(meta, fmt.Sprintf("observed=%d", e.Observed))
	}
	reason := RedactText(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrLimitExceeded, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrLimitExceeded, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrLimitExceeded, reason)
	}
	return ErrLimitExceeded.Error()
}

// GoString formats e.
func (e *LimitExceededError) GoString() string {
	if e == nil {
		return "(*agent.LimitExceededError)(nil)"
	}
	return fmt.Sprintf("&agent.LimitExceededError{%q}", e.Error())
}

// Kind returns [ErrLimitExceeded], or "" if e is nil.
func (e *LimitExceededError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrLimitExceeded
}

// Is matches [ErrLimitExceeded].
func (e *LimitExceededError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrLimitExceeded
}

// Unwrap returns e.Cause.
func (e *LimitExceededError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// FailedError reports an agent `init` failure, start failure, premature exit,
// malformed/unexpected JSON control record, or per-item error reply.
type FailedError struct {
	Op          string
	Phase       string
	Agent       string
	OID         string
	Size        int64
	Code        int
	HasCode     bool
	ExitCode    int
	HasExitCode bool
	Message     string
	Cause       error
}

// Error formats e with Message redacted.
func (e *FailedError) Error() string {
	if e == nil {
		return ErrAgentFailed.Error()
	}
	var meta []string
	if e.Op != "" {
		meta = append(meta, "op="+e.Op)
	}
	if e.Phase != "" && e.Phase != e.Op {
		meta = append(meta, "phase="+e.Phase)
	}
	if e.Agent != "" {
		meta = append(meta, "agent="+e.Agent)
	}
	if e.OID != "" {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.OID, e.Size))
	}
	if e.HasCode || e.Code != 0 {
		meta = append(meta, fmt.Sprintf("code=%d", e.Code))
	}
	if e.HasExitCode {
		meta = append(meta, fmt.Sprintf("exit=%d", e.ExitCode))
	}
	msg := RedactText(e.Message)
	if len(meta) > 0 && msg != "" {
		return fmt.Sprintf("%s (%s): %s", ErrAgentFailed, strings.Join(meta, ", "), msg)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrAgentFailed, strings.Join(meta, ", "))
	}
	if msg != "" {
		return fmt.Sprintf("%s: %s", ErrAgentFailed, msg)
	}
	return ErrAgentFailed.Error()
}

// GoString formats e with Message redacted.
func (e *FailedError) GoString() string {
	if e == nil {
		return "(*agent.FailedError)(nil)"
	}
	return fmt.Sprintf("&agent.FailedError{%q}", e.Error())
}

// Kind returns [ErrAgentFailed], or "" if e is nil.
func (e *FailedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrAgentFailed
}

// Is matches [ErrAgentFailed].
func (e *FailedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrAgentFailed
}

// Unwrap returns e.Cause.
func (e *FailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// OutcomeUnknownError reports a broken upload exchange whose remote side effect
// could not be established.
type OutcomeUnknownError struct {
	Agent  string
	OID    string
	Size   int64
	Reason string
	Cause  error
}

// Error formats e with Reason redacted.
func (e *OutcomeUnknownError) Error() string {
	if e == nil {
		return ErrOutcomeUnknown.Error()
	}
	var meta []string
	if e.Agent != "" {
		meta = append(meta, "agent="+e.Agent)
	}
	if e.OID != "" {
		meta = append(meta, fmt.Sprintf("oid=%s size=%d", e.OID, e.Size))
	}
	reason := RedactText(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrOutcomeUnknown, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrOutcomeUnknown, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrOutcomeUnknown, reason)
	}
	return ErrOutcomeUnknown.Error()
}

// GoString formats e with Reason redacted.
func (e *OutcomeUnknownError) GoString() string {
	if e == nil {
		return "(*agent.OutcomeUnknownError)(nil)"
	}
	return fmt.Sprintf("&agent.OutcomeUnknownError{%q}", e.Error())
}

// Kind returns [ErrOutcomeUnknown], or "" if e is nil.
func (e *OutcomeUnknownError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrOutcomeUnknown
}

// Is matches [ErrOutcomeUnknown].
func (e *OutcomeUnknownError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrOutcomeUnknown
}

// Unwrap returns e.Cause.
func (e *OutcomeUnknownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// ProgramRefusedError reports that caller program permission denied starting a
// custom transfer agent subprocess.
type ProgramRefusedError struct {
	Agent   string
	Program string
	Args    []string
	Reason  string
	Cause   error
}

// Error formats e with Reason redacted.
func (e *ProgramRefusedError) Error() string {
	if e == nil {
		return ErrProgramRefused.Error()
	}
	var meta []string
	if e.Agent != "" {
		meta = append(meta, "agent="+e.Agent)
	}
	if e.Program != "" {
		meta = append(meta, fmt.Sprintf("program=%q", e.Program))
	}
	reason := RedactText(e.Reason)
	if len(meta) > 0 && reason != "" {
		return fmt.Sprintf("%s (%s): %s", ErrProgramRefused, strings.Join(meta, ", "), reason)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("%s (%s)", ErrProgramRefused, strings.Join(meta, ", "))
	}
	if reason != "" {
		return fmt.Sprintf("%s: %s", ErrProgramRefused, reason)
	}
	return ErrProgramRefused.Error()
}

// GoString formats e with Reason redacted.
func (e *ProgramRefusedError) GoString() string {
	if e == nil {
		return "(*agent.ProgramRefusedError)(nil)"
	}
	return fmt.Sprintf("&agent.ProgramRefusedError{%q}", e.Error())
}

// Kind returns [ErrProgramRefused], or "" if e is nil.
func (e *ProgramRefusedError) Kind() ErrorKind {
	if e == nil {
		return ""
	}
	return ErrProgramRefused
}

// Is matches [ErrProgramRefused].
func (e *ProgramRefusedError) Is(target error) bool {
	if e == nil {
		return false
	}
	return target == ErrProgramRefused
}

// Unwrap returns e.Cause.
func (e *ProgramRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsProgramRefusal reports whether e is non-nil for cross-package program
// refusal classification.
func (e *ProgramRefusedError) IsProgramRefusal() bool {
	return e != nil
}
