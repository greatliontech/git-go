package submodule

import (
	"fmt"

	"github.com/greatliontech/git-go/config"
)

// GitmodulesIssueKind classifies an integrity finding discovered while
// inspecting a `.gitmodules` blob.
type GitmodulesIssueKind uint8

const (
	// GitmodulesIssueParse reports a configuration syntax error in `.gitmodules`.
	GitmodulesIssueParse GitmodulesIssueKind = iota + 1
	// GitmodulesIssueName reports an unsafe submodule subsection name.
	GitmodulesIssueName
	// GitmodulesIssuePath reports a command-line-option-like submodule path.
	GitmodulesIssuePath
	// GitmodulesIssueUpdate reports a custom `!command` update setting in `.gitmodules`.
	GitmodulesIssueUpdate
	// GitmodulesIssueURL reports an unsafe or unnormalizable submodule URL.
	GitmodulesIssueURL
)

// String returns the canonical hyphenated issue kind label.
func (k GitmodulesIssueKind) String() string {
	switch k {
	case GitmodulesIssueParse:
		return "parse"
	case GitmodulesIssueName:
		return "name"
	case GitmodulesIssuePath:
		return "path"
	case GitmodulesIssueUpdate:
		return "update"
	case GitmodulesIssueURL:
		return "url"
	default:
		return fmt.Sprintf("gitmodules-issue(%d)", uint8(k))
	}
}

// GitmodulesIssue describes one contextual `.gitmodules` integrity violation.
type GitmodulesIssue struct {
	Kind      GitmodulesIssueKind
	Submodule string
	Value     string
	Line      int
	Detail    string
}

// InspectGitmodulesBlob parses raw `.gitmodules` blob bytes and checks every
// `submodule.<name>.*` entry against submodule name, path, URL, and update
// safety invariants, retaining any prefix findings alongside a trailing
// [GitmodulesIssueParse] record when INI syntax parsing fails.
func InspectGitmodulesBlob(data []byte) []GitmodulesIssue {
	origin := config.Origin{
		Kind: config.OriginKindBlob,
		Name: ".gitmodules",
	}
	entries, parseErr := config.ParsePartial(data, origin)
	var issues []GitmodulesIssue

	for _, e := range entries {
		if e.Key.Section() != "submodule" || !e.Key.HasSubsection() {
			continue
		}
		subName := e.Key.Subsection()
		if cause, ok := CheckName(subName); !ok {
			issues = append(issues, GitmodulesIssue{
				Kind:      GitmodulesIssueName,
				Submodule: subName,
				Line:      e.Origin.Line,
				Detail:    fmt.Sprintf("disallowed submodule name %q: %s", subName, unsafeCauseDetail(cause)),
			})
		}
		if e.Valueless {
			continue
		}
		switch e.Key.Name() {
		case "url":
			if cause, ok := CheckURL(e.Value); !ok {
				issues = append(issues, GitmodulesIssue{
					Kind:      GitmodulesIssueURL,
					Submodule: subName,
					Value:     e.Value,
					Line:      e.Origin.Line,
					Detail:    fmt.Sprintf("disallowed submodule url %q: %s", e.Value, unsafeCauseDetail(cause)),
				})
			}
		case "path":
			if cause, ok := CheckPath(e.Value); !ok {
				issues = append(issues, GitmodulesIssue{
					Kind:      GitmodulesIssuePath,
					Submodule: subName,
					Value:     e.Value,
					Line:      e.Origin.Line,
					Detail:    fmt.Sprintf("disallowed submodule path %q: %s", e.Value, unsafeCauseDetail(cause)),
				})
			}
		case "update":
			if strat, ok := ParseUpdateStrategy(e.Value); ok && strat.Kind == UpdateCommand {
				issues = append(issues, GitmodulesIssue{
					Kind:      GitmodulesIssueUpdate,
					Submodule: subName,
					Value:     e.Value,
					Line:      e.Origin.Line,
					Detail:    fmt.Sprintf("disallowed submodule update setting %q: %s", e.Value, unsafeCauseDetail(UnsafeCommandUpdate)),
				})
			}
		}
	}

	if parseErr != nil {
		line := 0
		if synErr, ok := parseErr.(*config.SyntaxError); ok {
			line = synErr.Origin.Line
		}
		issues = append(issues, GitmodulesIssue{
			Kind:   GitmodulesIssueParse,
			Line:   line,
			Detail: parseErr.Error(),
		})
	}
	return issues
}
