package credential_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestStoreCodecFormatLookupStoreAndErase(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-store-format",
		"REQ-credential-store-get",
		"REQ-credential-store-store",
		"REQ-credential-store-erase",
		"REQ-credential-redact",
	)

	// Explicit port `h:8443` MUST be encoded `h%3a8443` with lowercase hex (`REQ-credential-store-format`),
	// and StoreEntry / StoreQuery formatting must redact passwords!
	se := credential.StoreEntry{
		Protocol: "https",
		Host:     "h:8443",
		Path:     "org/my repo.git",
		Username: "alice@corp",
		Password: "p:w/1-secret",
	}
	sq := credential.StoreQuery{
		Protocol: "https",
		Host:     "h:8443",
		Password: "p:w/1-secret",
	}
	if strings.Contains(fmt.Sprintf("%+v | %#v | %+v | %#v", se, se, sq, sq), "p:w/1-secret") {
		t.Fatalf("StoreEntry/StoreQuery leaked Password in formatting")
	}

	line, err := credential.FormatStoreLine(se)
	if err != nil {
		t.Fatal(err)
	}
	const wantLine = "https://alice%40corp:p%3aw%2f1-secret@h%3a8443/org/my%20repo.git\n"
	if string(line) != wantLine {
		t.Fatalf("FormatStoreLine = %q, want %q", line, wantLine)
	}

	// Non-credential lines survive rewrites verbatim, and a second stored entry precedes the first!
	initial := []byte("# comment line\nnot-a-valid-url\nhttps://u1:p1@h%3a8443\n")
	afterStore, wrote, err := credential.StoreInBytes(initial, credential.StoreEntry{
		Protocol: "https",
		Host:     "h:8443",
		Username: "u2",
		Password: "p2",
	})
	if err != nil || !wrote {
		t.Fatalf("StoreInBytes = (%v, %v)", wrote, err)
	}
	wantAfterStore := "https://u2:p2@h%3a8443\n# comment line\nnot-a-valid-url\nhttps://u1:p1@h%3a8443\n"
	if string(afterStore) != wantAfterStore {
		t.Fatalf("afterStore =\n%s\nwant:\n%s", afterStore, wantAfterStore)
	}

	// Lookup answers the first matching line (`u2` precedes `u1`), and honors non-empty Password predicate!
	got, ok := credential.LookupStoreBytes(afterStore, credential.StoreQuery{
		Protocol: "https",
		Host:     "h:8443",
	})
	if !ok || got.Username != "u2" || got.Password != "p2" {
		t.Fatalf("LookupStoreBytes = (%+v, %v), want u2/p2", got, ok)
	}
	if _, ok := credential.LookupStoreBytes(afterStore, credential.StoreQuery{
		Protocol: "https",
		Host:     "h:8443",
		Username: "u2",
		Password: "wrong",
	}); ok {
		t.Fatalf("LookupStoreBytes matched despite non-matching Password predicate")
	}

	// Erase with a non-matching password removes nothing; blank query removes nothing!
	unchanged, changed := credential.EraseFromBytes(afterStore, credential.StoreQuery{
		Protocol: "https",
		Host:     "h:8443",
		Username: "u2",
		Password: "wrong-password",
	})
	if changed || string(unchanged) != wantAfterStore {
		t.Fatalf("EraseFromBytes with wrong password altered data")
	}
	if _, blankChanged := credential.EraseFromBytes(afterStore, credential.StoreQuery{}); blankChanged {
		t.Fatalf("blank EraseFromBytes must remove nothing")
	}

	// Matching erase removes u2 while keeping comments, malformed lines, and u1!
	afterErase, changed := credential.EraseFromBytes(afterStore, credential.StoreQuery{
		Protocol: "https",
		Host:     "h:8443",
		Username: "u2",
		Password: "p2",
	})
	if !changed || string(afterErase) != string(initial) {
		t.Fatalf("afterErase =\n%s\nwant:\n%s", afterErase, initial)
	}

	// Property test: round-trip arbitrary ASCII/UTF-8 usernames, passwords, hosts, and paths!
	rapid.Check(t, func(rt *rapid.T) {
		proto := rapid.SampledFrom([]string{"https", "http", "ftp"}).Draw(rt, "proto")
		host := rapid.StringMatching(`[a-z0-9.-]{1,10}(:[0-9]{2,5})?`).Draw(rt, "host")
		user := rapid.StringMatching(`[a-zA-Z0-9:@/%!~._-]{1,12}`).Draw(rt, "user")
		pass := rapid.StringMatching(`[a-zA-Z0-9:@/%!~?#._-]{1,12}`).Draw(rt, "pass")
		path := rapid.SampledFrom([]string{"", "a/b", "org/repo with spaces.git"}).Draw(rt, "path")

		entry := credential.StoreEntry{
			Protocol: proto,
			Host:     host,
			Path:     path,
			Username: user,
			Password: pass,
		}
		encoded, err := credential.FormatStoreLine(entry)
		if err != nil {
			rt.Fatal(err)
		}
		decoded, ok := credential.LookupStoreBytes(encoded, credential.StoreQuery{
			Protocol: proto,
			Host:     host,
			Path:     path,
		})
		if !ok || decoded != entry {
			rt.Fatalf("round-trip mismatch: got (%+v, %v), want %+v (line=%q)", decoded, ok, entry, encoded)
		}
	})
}
