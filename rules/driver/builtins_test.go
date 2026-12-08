package driver_test

import (
	"context"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/git-go/rules/driver"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestBuiltinsCatalogue(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-driver-values", "REQ-patch-driver-builtins", "REQ-line-diff-function-pattern")

	wantNames := []string{
		"bash", "cpp", "csharp", "css", "golang", "html", "ini", "java",
		"javascript", "markdown", "php", "python", "ruby", "rust", "swift",
		"tex", "typescript", "default",
	}
	gotNames := driver.BuiltinNames()
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("BuiltinNames() = %v, want %v", gotNames, wantNames)
	}

	all := driver.Builtins()
	if len(all) != len(wantNames) {
		t.Fatalf("expected %d built-in drivers, got %d", len(wantNames), len(all))
	}

	// Returned slice must be an immutable defensive copy.
	all[0].Name = "mutated"
	if again := driver.Builtins(); again[0].Name != wantNames[0] {
		t.Fatalf("Builtins() aliased internal catalog: got %q", again[0].Name)
	}
	all = driver.Builtins()

	icaseSet := map[string]bool{
		"css":  true,
		"html": true,
	}

	ctx := context.Background()
	compiler := stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})

	for _, spec := range all {
		lookedUp, ok := driver.Builtin(spec.Name)
		if !ok || lookedUp != spec {
			t.Fatalf("Builtin(%q) mismatch: %+v vs %+v", spec.Name, lookedUp, spec)
		}
		drv, ok := driver.BuiltinDriver(spec.Name)
		if !ok || drv.Binary != diff.BinaryAuto || drv.Funcname != spec.Funcname {
			t.Fatalf("BuiltinDriver(%q) unexpected: %+v", spec.Name, drv)
		}

		if spec.Name == "default" {
			if spec.Funcname.Pattern != "" {
				t.Fatalf("expected default driver to have empty patterns, got %+v", spec)
			}
			continue
		}

		if spec.Funcname.Pattern == "" {
			t.Fatalf("built-in %q has empty Funcname", spec.Name)
		}
		if spec.Funcname.Dialect != regex.DialectERE {
			t.Fatalf("built-in %q expected DialectERE, got %v", spec.Name, spec.Funcname.Dialect)
		}
		if spec.Funcname.CaseInsensitive != icaseSet[spec.Name] {
			t.Fatalf("built-in %q CaseInsensitive = %v, want %v", spec.Name, spec.Funcname.CaseInsensitive, icaseSet[spec.Name])
		}
		if _, err := content.CompileFuncname(ctx, compiler, spec.Funcname, "C"); err != nil {
			t.Fatalf("built-in %q failed CompileFuncname: %v", spec.Name, err)
		}
	}

	if _, ok := driver.Builtin("nonexistent"); ok {
		t.Fatal("expected false for nonexistent built-in")
	}

	// Verify positive heading extraction and negative non-heading rejection for every built-in language.
	samples := []struct {
		lang       string
		matchLine  string
		wantHead   string
		rejectLine string
	}{
		{"bash", "deploy_app() {", "deploy_app() {", "echo hello"},
		{"cpp", "int Engine::run(int count) const {", "int Engine::run(int count) const {", "    if (count > 0) {"},
		{"cpp", "int wait_for(int ms) {", "int wait_for(int ms) {", "    return wait_for(ms);"},
		{"cpp", "bool check_if(int x) {", "bool check_if(int x) {", "    delete ptr;"},
		{"cpp", "int foo() { // return early", "int foo() { // return early", "    for (int i = 0; i < n; i++) {"},
		{"csharp", "    public async Task<int> FetchAsync(string id) {", "public async Task<int> FetchAsync(string id) {", "        foreach (var x in items) {"},
		{"csharp", "    public void unlock(int id) {", "public void unlock(int id) {", "        lock (guard) {"},
		{"csharp", "    public void prefixed(int x) {", "public void prefixed(int x) {", "        fixed (byte* p = buf) {"},
		{"css", "@MEDIA (min-width: 768px) {", "@MEDIA (min-width: 768px) {", "  color: red;"},
		{"golang", "func (s *Server) Handle(w int) error {", "func (s *Server) Handle(w int) error {", "\treturn nil"},
		{"html", "  <SECTION id=\"intro\">", "<SECTION id=\"intro\">", "  <p>paragraph</p>"},
		{"ini", "  [remote \"origin\"]", "[remote \"origin\"]", "  url = https://example.com"},
		{"ini", "[core] # repository settings", "[core]", "  bare = false"},
		{"ini", "[user]   ", "[user]", "  name = Ada"},
		{"java", "  public static void main(String[] args) {", "public static void main(String[] args) {", "    while (running) {"},
		{"java", "  public Entry entry(int i) {", "public Entry entry(int i) {", "    try (var r = open()) {"},
		{"java", "  public void retry(int n) {", "public void retry(int n) {", "    synchronized (lock) {"},
		{"javascript", "export async function loadUser(id) {", "export async function loadUser(id) {", "  return id + 1;"},
		{"markdown", "## Installation Guide", "## Installation Guide", "Plain body line"},
		{"php", "  public function render(): string {", "public function render(): string {", "    $x = 1;"},
		{"python", "  async def fetch_records(ctx):", "async def fetch_records(ctx):", "    value = 42"},
		{"ruby", "  def compute_total(items)", "def compute_total(items)", "    items.sum"},
		{"rust", "pub async fn handle_request(req: Req) -> Res {", "pub async fn handle_request(req: Req) -> Res {", "    let x = 1;"},
		{"rust", "impl<T> Display for Foo<T> {", "impl<T> Display for Foo<T> {", "    let y = 2;"},
		{"rust", "impl<'a> Reader<'a> {", "impl<'a> Reader<'a> {", "    let z = 3;"},
		{"swift", "  public func encode(to encoder: Encoder) throws {", "public func encode(to encoder: Encoder) throws {", "    var y = 0"},
		{"tex", `\subsection*{Background}`, `\subsection*{Background}`, "Regular text paragraph."},
		{"typescript", "export interface RepositoryOptions {", "export interface RepositoryOptions {", "  readonly path: string;"},
	}

	for _, tc := range samples {
		spec, ok := driver.Builtin(tc.lang)
		if !ok {
			t.Fatalf("missing built-in %q", tc.lang)
		}
		finder, err := content.CompileFuncname(ctx, compiler, spec.Funcname, "C")
		if err != nil {
			t.Fatalf("CompileFuncname(%q): %v", tc.lang, err)
		}
		got, matched, err := finder.FindFuncname(ctx, tc.matchLine+"\n")
		if err != nil || !matched || got != tc.wantHead {
			t.Fatalf("%s match %q = (%q, %v, %v), want (%q, true, nil)", tc.lang, tc.matchLine, got, matched, err, tc.wantHead)
		}
		if rej, matched, err := finder.FindFuncname(ctx, tc.rejectLine+"\n"); err != nil || matched {
			t.Fatalf("%s reject %q = (%q, %v, %v), want matched=false", tc.lang, tc.rejectLine, rej, matched, err)
		}
	}
}
