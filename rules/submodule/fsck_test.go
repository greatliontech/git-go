package submodule_test

import (
	"testing"

	"github.com/greatliontech/git-go/rules/submodule"
	"pgregory.net/rapid"
)

func TestInspectGitmodulesBlobAllIssueKindsAndPrefixRetention(t *testing.T) {
	t.Parallel()

	clean := []byte("[submodule \"sub1\"]\n\tpath = libs/sub1\n\turl = https://example.com/sub1.git\n\tupdate = checkout\n")
	if got := submodule.InspectGitmodulesBlob(clean); len(got) != 0 {
		t.Fatalf("InspectGitmodulesBlob(clean) = %+v, want empty", got)
	}

	raw := []byte(
		"[submodule \"../evil\"]\n" +
			"\tpath = --upload-pack=sh\n" +
			"\turl = -bad-url\n" +
			"\tupdate = !run-shell\n" +
			"[unclosed\n",
	)
	issues := submodule.InspectGitmodulesBlob(raw)
	// 3 keys under "../evil" -> 3 name issues + 1 path + 1 url + 1 update + 1 trailing parse = 7 issues.
	var seen map[submodule.GitmodulesIssueKind]int = make(map[submodule.GitmodulesIssueKind]int)
	for _, iss := range issues {
		seen[iss.Kind]++
		if iss.Kind.String() == "" || iss.Detail == "" {
			t.Fatalf("empty String/Detail on issue: %+v", iss)
		}
	}
	if seen[submodule.GitmodulesIssueName] != 3 ||
		seen[submodule.GitmodulesIssuePath] != 1 ||
		seen[submodule.GitmodulesIssueURL] != 1 ||
		seen[submodule.GitmodulesIssueUpdate] != 1 ||
		seen[submodule.GitmodulesIssueParse] != 1 {
		t.Fatalf("unexpected issue counts %+v (issues=%+v)", seen, issues)
	}
	if got := submodule.GitmodulesIssueKind(99).String(); got != "gitmodules-issue(99)" {
		t.Fatalf("unknown GitmodulesIssueKind.String() = %q", got)
	}

	// Valueless entries do not falsely trigger path/url/update value checks.
	valueless := []byte("[submodule \"ok\"]\n\tpath\n\turl\n\tupdate\n")
	if got := submodule.InspectGitmodulesBlob(valueless); len(got) != 0 {
		t.Fatalf("InspectGitmodulesBlob(valueless) = %+v, want empty", got)
	}
}

func TestInspectGitmodulesBlobSafeInputsRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringMatching(`[a-z][a-z0-9_-]{0,12}`).Draw(rt, "name")
		relPath := rapid.StringMatching(`[a-z][a-z0-9/_-]{0,16}`).Draw(rt, "path")
		upd := rapid.SampledFrom([]string{"checkout", "rebase", "merge", "none"}).Draw(rt, "update")
		raw := "[submodule \"" + name + "\"]\n\tpath = " + relPath + "\n\turl = https://example.com/" + name + ".git\n\tupdate = " + upd + "\n"
		if got := submodule.InspectGitmodulesBlob([]byte(raw)); len(got) != 0 {
			rt.Fatalf("InspectGitmodulesBlob(%q) = %+v, want empty", raw, got)
		}
	})
}
