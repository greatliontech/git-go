//go:build gitgo_oracle

package config_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestConfigOracleNativeReadAndWrite(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-native-write", "REQ-config-native-read")

	ctx := context.Background()
	oracle := testoracle.NewHarness(t)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")

	// Apply a sequence of EditOps via EditBytes, write to disk, and verify
	// native git config --list --null reads the exact same key/value sequence
	// (REQ-config-native-write, REQ-config-native-read).
	ops := []config.EditOp{
		{
			Kind:  config.EditSet,
			Key:   config.MustNewKey("core", "", "bare"),
			Value: "false",
		},
		{
			Kind:    config.EditSet,
			Key:     config.MustNewKey("user", "", "name"),
			Value:   "  Alice  \"Builder\" \\ \t ",
			Comment: opt.Of("inline comment"),
		},
		{
			Kind:  config.EditAdd,
			Key:   config.MustNewKey("remote", "origin", "fetch"),
			Value: "+refs/heads/*:refs/remotes/origin/*",
		},
		{
			Kind:  config.EditAdd,
			Key:   config.MustNewKey("remote", "origin", "fetch"),
			Value: "+refs/tags/*:refs/tags/*",
		},
		{
			Kind:      config.EditSet,
			Key:       config.MustNewKey("feature", "Sub \"Quote\"", "enabled"),
			Valueless: true,
		},
	}

	origin := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: cfgPath}
	var data []byte
	for _, op := range ops {
		var err error
		data, err = config.EditBytes(data, origin, op)
		if err != nil {
			t.Fatalf("EditBytes(%+v): %v", op, err)
		}
	}
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	out := string(oracle.Run(ctx, dir, "config", "--list", "--null", "--file", cfgPath))
	records := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")

	parsed, err := config.Parse(data, origin)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(records) != len(parsed.Entries) {
		t.Fatalf("oracle record count = %d (%q), want %d", len(records), records, len(parsed.Entries))
	}
	for i, rec := range records {
		e := parsed.Entries[i]
		nl := strings.IndexByte(rec, '\n')
		if e.Valueless {
			if nl >= 0 || rec != e.Key.String() {
				t.Fatalf("record[%d] = %q, want valueless %q", i, rec, e.Key.String())
			}
		} else {
			if nl < 0 {
				t.Fatalf("record[%d] = %q, expected newline separator", i, rec)
			}
			gotKey := rec[:nl]
			gotVal := rec[nl+1:]
			if gotKey != e.Key.String() || gotVal != e.Value {
				t.Fatalf("record[%d] = (%q, %q), want (%q, %q)", i, gotKey, gotVal, e.Key.String(), e.Value)
			}
		}
	}
}

func TestConfigIncludeOracleShowOriginAndShowScope(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-origin", "REQ-config-native-read")

	ctx := context.Background()
	oracle := testoracle.NewHarness(t)

	dir := t.TempDir()
	if evalDir, err := filepath.EvalSymlinks(dir); err == nil {
		dir = evalDir
	}
	oracle.Run(ctx, dir, "init")
	gitDir := filepath.Join(dir, ".git")
	incPath := filepath.Join(gitDir, "inc.cfg")
	mainPath := filepath.Join(gitDir, "config")

	incContent := "[http \"https://weak.example.com\"]\n\tsslVerify = false\n\tcookieFile = /tmp/cookie.txt\n"
	mainContent := "[core]\n\trepositoryformatversion = 0\n[http]\n\tsslVerify = true\n[include]\n\tpath = inc.cfg\n"

	if err := os.WriteFile(incPath, []byte(incContent), 0o600); err != nil {
		t.Fatalf("WriteFile inc: %v", err)
	}
	if err := os.WriteFile(mainPath, []byte(mainContent), 0o600); err != nil {
		t.Fatalf("WriteFile main: %v", err)
	}

	mainSrc, err := config.Parse([]byte(mainContent), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  mainPath,
	})
	if err != nil {
		t.Fatalf("config.Parse main: %v", err)
	}

	loader := config.IncludeLoaderFunc(func(ctx context.Context, from config.Origin, requestedPath, targetPath string) (config.IncludeLoadResult, error) {
		raw, err := os.ReadFile(targetPath)
		if err != nil {
			if os.IsNotExist(err) {
				return config.IncludeLoadResult{ResolvedPath: targetPath, Permitted: true, Found: false}, nil
			}
			return config.IncludeLoadResult{}, err
		}
		return config.IncludeLoadResult{Raw: raw, ResolvedPath: targetPath, Permitted: true, Found: true}, nil
	})

	view, err := config.ExpandView(
		ctx,
		[]config.Source{mainSrc},
		loader,
		nil,
		config.PathContext{},
	)
	if err != nil {
		t.Fatalf("ExpandView: %v", err)
	}

	gitList := strings.TrimSpace(string(oracle.Run(ctx, dir, "--git-dir="+gitDir, "config", "--list", "--show-origin", "--show-scope", "--includes", "--local")))
	gitLines := strings.Split(gitList, "\n")

	entries, _ := view.Entries()
	if len(entries) != len(gitLines) {
		t.Fatalf("entries len = %d, git lines = %d (%q)", len(entries), len(gitLines), gitLines)
	}
	for i, e := range entries {
		wantLine := e.Origin.Scope.String() + "\t" + e.Origin.Kind.String() + ":" + e.Origin.Name + "\t" + e.Key.String() + "=" + e.Value
		if gitLines[i] != wantLine {
			t.Errorf("line[%d] = %q, want %q", i, gitLines[i], wantLine)
		}
	}
}

func TestConfigURLMatchOracleGetURLMatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-url-lookup", "REQ-config-url-match")

	ctx := context.Background()
	oracle := testoracle.NewHarness(t)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	content := "[core]\n\trepositoryformatversion = 0\n" +
		"[http]\n\tsslVerify = true\n" +
		"[http \"https://weak.example.com\"]\n\tsslVerify = false\n\tcookieFile = /tmp/cookie.txt\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	src, err := config.NewValueSource(
		config.ScopeLocal,
		cfgPath,
		config.Entry{Key: config.MustNewKey("core", "", "repositoryformatversion"), Value: "0"},
		config.Entry{Key: config.MustNewKey("http", "", "sslVerify"), Value: "true"},
		config.Entry{Key: config.MustNewKey("http", "https://weak.example.com", "sslVerify"), Value: "false"},
		config.Entry{Key: config.MustNewKey("http", "https://weak.example.com", "cookieFile"), Value: "/tmp/cookie.txt"},
	)
	if err != nil {
		t.Fatalf("NewValueSource: %v", err)
	}

	gitURLMatch := strings.TrimSpace(string(oracle.Run(ctx, dir, "config", "--file", cfgPath, "--get-urlmatch", "HTTP", "https://weak.example.com")))
	urlEntries, err := config.LookupURLSection(src.Entries, "HTTP", "https://weak.example.com")
	if err != nil {
		t.Fatalf("LookupURLSection: %v", err)
	}
	var gotURLLines []string
	for _, ue := range urlEntries {
		gotURLLines = append(gotURLLines, ue.Key.String()+" "+ue.Value)
	}
	if strings.Join(gotURLLines, "\n") != gitURLMatch {
		t.Errorf("LookupURLSection = %q, git --get-urlmatch = %q", strings.Join(gotURLLines, "\n"), gitURLMatch)
	}

	gotSingle, ok, err := config.LookupURL(src.Entries, config.MustNewKey("http", "", "sslVerify"), "https://weak.example.com")
	if err != nil || !ok || gotSingle.Value != "false" {
		t.Fatalf("LookupURL(http.sslVerify) = (%+v, %v, %v), want false", gotSingle, ok, err)
	}
}
