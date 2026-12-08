package transport_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestFetchHeadFormatSanitizeOrderAndRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-fetch-head",
		"REQ-remote-fetch-head-format",
	)

	// 1. URL secret removal, query/fragment/helper/network-path redaction, trailing slashes, >5 byte `.git` rule, and `\n` escaping.
	cases := []struct {
		in   string
		want string
	}{
		{"", "foreign"},
		{"https://alice:s3cr3t@example.com/team/repo.git///", "https://example.com/team/repo"},
		{"https://alice:p@ss@example.com/repo.git", "https://example.com/repo"},
		{"https://example.com/repo.git?token=s3cr3t#fragsecret", "https://example.com/repo.git?token=REDACTED"},
		{"helper::https://user:s3cr3t@example.com/repo.git/", "helper::https://example.com/repo"},
		{"//user:s3cr3t@example.com/repo.git/", "//example.com/repo"},
		{"https://example.com?a=b@c", "https://example.com?a=REDACTED"},
		{"git@example.com:org/repo.git/", "example.com:org/repo"},
		{"/.git", "/.git"}, // len == 5 -> do NOT strip `.git`!
		{"a/.git", "a/"},   // len == 6 > 5 -> strip `.git`!
		{"/tmp/line1\nline2.git", `/tmp/line1\nline2`},
		{"/local/user@dir/repo.git", "/local/user@dir/repo"}, // local path with `@` is not SSH!
		{`C:\new\repo.git`, `C:\new\repo`},                   // Windows path preserved without corrupting `\n`
	}
	for _, tc := range cases {
		if got := transport.SanitizeFetchHeadURL(tc.in); got != tc.want {
			t.Fatalf("SanitizeFetchHeadURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 2. Merge rows ordered ahead of not-for-merge rows with stable order inside each group.
	id1 := testSHA1ID(0x11)
	id2 := testSHA1ID(0x22)
	id3 := testSHA1ID(0x33)
	id4 := testSHA1ID(0x44)
	id5 := testSHA1ID(0x55)
	id6 := testSHA1ID(0x66)

	records := []transport.FetchHeadRecord{
		{ID: id1, ForMerge: false, SourceName: "refs/tags/v1.0", RemoteURL: "https://u:pw@example.com/r.git"},
		{ID: id2, ForMerge: true, SourceName: "refs/heads/main", RemoteURL: "https://u:pw@example.com/r.git/"},
		{ID: id3, ForMerge: false, SourceName: "refs/remotes/origin/dev", RemoteURL: "https://example.com/r.git"},
		{ID: id4, ForMerge: true, SourceName: "HEAD", RemoteURL: `C:\new\repo.git`},
		{ID: id5, ForMerge: false, SourceName: "refs/notes/commits", RemoteURL: "https://example.com/r\nx.git"},
		{ID: id6, ForMerge: false, SourceName: "refs/heads/q", RemoteURL: "https://example.com/r?token=pw#frag"},
	}

	wire, err := transport.FormatFetchHead(records)
	if err != nil {
		t.Fatalf("FormatFetchHead: %v", err)
	}
	if bytes.Contains(wire, []byte("pw")) || bytes.Contains(wire, []byte("frag")) {
		t.Fatalf("FormatFetchHead leaked URL secret: %s", wire)
	}

	lines := strings.Split(strings.TrimSuffix(string(wire), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 FETCH_HEAD lines, got %d: %q", len(lines), wire)
	}
	if lines[0] != id2.String()+"\t\tbranch 'main' of https://example.com/r" {
		t.Fatalf("line 0 = %q", lines[0])
	}
	if lines[1] != id4.String()+"\t\t"+`C:\new\repo` {
		t.Fatalf("line 1 = %q", lines[1])
	}
	if lines[2] != id1.String()+"\tnot-for-merge\ttag 'v1.0' of https://example.com/r" {
		t.Fatalf("line 2 = %q", lines[2])
	}
	if lines[3] != id3.String()+"\tnot-for-merge\tremote-tracking branch 'origin/dev' of https://example.com/r" {
		t.Fatalf("line 3 = %q", lines[3])
	}
	if lines[4] != id5.String()+"\tnot-for-merge\t'refs/notes/commits' of https://example.com/r\\nx" {
		t.Fatalf("line 4 = %q", lines[4])
	}

	parsed, err := transport.ParseFetchHead(object.SHA1, wire)
	if err != nil || len(parsed) != 6 || !parsed[0].ForMerge || !parsed[1].ForMerge || parsed[2].ForMerge {
		t.Fatalf("ParseFetchHead = (%+v, %v)", parsed, err)
	}
	if parsed[1].RemoteURL != `C:\new\repo` {
		t.Fatalf("ParseFetchHead Windows path corrupted: got %q, want %q", parsed[1].RemoteURL, `C:\new\repo`)
	}
	if parsed[4].RemoteURL != `https://example.com/r\nx` {
		t.Fatalf("ParseFetchHead rendered LF URL = %q", parsed[4].RemoteURL)
	}

	// Error paths: mixed hash formats, null ID, malformed lines.
	if _, err := transport.FormatFetchHead([]transport.FetchHeadRecord{
		{ID: id1, SourceName: "HEAD", RemoteURL: "x"},
		{ID: testSHA256ID(0x11), SourceName: "HEAD", RemoteURL: "x"},
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("expected ErrFormatMismatch on mixed FETCH_HEAD formats, got %v", err)
	}
	nullSHA1, _ := object.SHA1.NullID()
	if _, err := transport.FormatFetchHead([]transport.FetchHeadRecord{{ID: nullSHA1}}); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("expected ErrInvalidClientRequest on null ID, got %v", err)
	}
	if _, err := transport.ParseFetchHead(object.SHA1, []byte("unterminated")); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on unterminated line, got %v", err)
	}

	// Rapid property: FormatFetchHead -> ParseFetchHead -> FormatFetchHead is idempotent across SHA-1 & SHA-256!
	rapid.Check(t, func(rt *rapid.T) {
		useSHA256 := rapid.Bool().Draw(rt, "sha256")
		fmtVal := object.SHA1
		if useSHA256 {
			fmtVal = object.SHA256
		}
		n := rapid.IntRange(0, 8).Draw(rt, "n")
		var in []transport.FetchHeadRecord
		for i := range n {
			b := byte(rapid.IntRange(1, 250).Draw(rt, "idByte")) + byte(i)
			if b == 0 {
				b = 1
			}
			id := testSHA1ID(b)
			if useSHA256 {
				id = testSHA256ID(b)
			}
			src := rapid.SampledFrom([]string{
				"HEAD",
				"refs/heads/main",
				"refs/heads/feat/sub",
				"refs/tags/v1.2.3",
				"refs/remotes/origin/main",
				"refs/notes/commits",
			}).Draw(rt, "src")
			u := rapid.SampledFrom([]string{
				"https://example.com/repo",
				"https://user:pw@example.com/org/repo.git/",
				"https://example.com/repo.git?token=secret#frag",
				`C:\new\repo.git`,
				"/srv/git/project\n2",
			}).Draw(rt, "url")
			in = append(in, transport.FetchHeadRecord{
				ID:         id,
				ForMerge:   rapid.Bool().Draw(rt, "merge"),
				SourceName: src,
				RemoteURL:  u,
			})
		}
		outBytes, err := transport.FormatFetchHead(in)
		if err != nil {
			rt.Fatalf("FormatFetchHead: %v", err)
		}
		got, err := transport.ParseFetchHead(fmtVal, outBytes)
		if err != nil {
			rt.Fatalf("ParseFetchHead: %v", err)
		}
		if len(got) != len(in) {
			rt.Fatalf("len(got)=%d want %d", len(got), len(in))
		}
		reformatted, err := transport.FormatFetchHead(got)
		if err != nil {
			rt.Fatalf("FormatFetchHead(got): %v", err)
		}
		if !bytes.Equal(reformatted, outBytes) {
			rt.Fatalf("FormatFetchHead not idempotent after ParseFetchHead:\ngot:  %q\nwant: %q", reformatted, outBytes)
		}
		seenNotMerge := false
		for _, g := range got {
			if !g.ForMerge {
				seenNotMerge = true
			} else if seenNotMerge {
				rt.Fatalf("ForMerge row appeared after not-for-merge row: %+v", got)
			}
		}
	})
}
