package filter_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/rules/filter"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCollapseAndExpandIdent(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-content-filter-ident-inbound",
		"REQ-content-filter-ident-id",
		"REQ-content-filter-ident-outbound",
		"REQ-content-filter-ident-eligible",
		"REQ-content-filter-ident-scan",
	)

	// Invalid or null blob IDs are rejected on ExpandIdent.
	if _, err := filter.ExpandIdent([]byte("$Id$"), object.ID{}); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("unset ID ExpandIdent = %v, want ErrInvalidOptions", err)
	}
	nullSHA1, err := object.SHA1.NullID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := filter.ExpandIdent([]byte("$Id$"), nullSHA1); !errors.Is(err, filter.ErrInvalidOptions) {
		t.Fatalf("null ID ExpandIdent = %v, want ErrInvalidOptions", err)
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		blobID := mustComputeBlobID(t, format, []byte("header\n$Id$\nfooter\n"))
		hexID := blobID.String()
		if len(hexID) != format.HexSize() {
			t.Fatalf("format %s hex len = %d, want %d", format, len(hexID), format.HexSize())
		}
		expandedToken := "$Id: " + hexID + " $"

		inboundCases := []struct {
			name string
			in   string
			want string
		}{
			{"bare Id unchanged", "$Id$", "$Id$"},
			{"zero-width colon marker collapses", "$Id:$", "$Id$"},
			{"arbitrary payload width collapses", "$Id: anything with spaces and tabs \t\r here $", "$Id$"},
			{"unclosed colon marker unchanged", "$Id: unclosed without dollar", "$Id: unclosed without dollar"},
			{"multiline marker resumes after opening dollar and collapses next marker", "$Id: line1\n$Id: valid$", "$Id: line1\n$Id$"},
			{"nested opening dollars", "$$Id: payload$$", "$$Id$$"},
			{"closing dollar consumed (adjacent Id: not rescanned as marker)", "$Id: first$Id: second$", "$Id$Id: second$"},
			{"case-sensitive Id spelling", "$id: lower$ $ID: upper$", "$id: lower$ $ID: upper$"},
		}
		for _, tc := range inboundCases {
			got := string(filter.CollapseIdent([]byte(tc.in)))
			if got != tc.want {
				t.Fatalf("[%s] CollapseIdent(%s): got %q, want %q", format, tc.name, got, tc.want)
			}
		}

		outboundCases := []struct {
			name string
			in   string
			want string
		}{
			{"bare Id expands", "$Id$", expandedToken},
			{"empty colon payload expands", "$Id:$", expandedToken},
			{"single space payload expands", "$Id: $", expandedToken},
			{"two space payload expands", "$Id:  $", expandedToken},
			{"three space payload rejected (interior space)", "$Id:   $", "$Id:   $"},
			{"no-space payload expands", "$Id:abc$", expandedToken},
			{"canonical space-padded payload expands", "$Id: abc $", expandedToken},
			{"tabs and CR inside payload expand", "$Id: a\t\rb $", expandedToken},
			{"interior space foreign VCS marker unchanged", "$Id: a b $", "$Id: a b $"},
			{"interior space without leading space unchanged", "$Id:a b$", "$Id:a b$"},
			{"double trailing space unchanged", "$Id: abc  $", "$Id: abc  $"},
			{"multiline marker resumes after opening dollar", "$Id: broken\n$Id$", "$Id: broken\n" + expandedToken},
			{"nested opening dollar before marker", "$$Id$", "$" + expandedToken},
			{"closing dollar consumed without rescanning replacement", "$Id$Id$", expandedToken + "Id$"},
			{"unclosed colon marker at EOF unchanged", "prefix $Id: unclosed", "prefix $Id: unclosed"},
			{"case-sensitive Id", "$id$ $ID: abc $", "$id$ $ID: abc $"},
		}
		for _, tc := range outboundCases {
			got, err := filter.ExpandIdent([]byte(tc.in), blobID)
			if err != nil {
				t.Fatalf("[%s] ExpandIdent(%s): %v", format, tc.name, err)
			}
			if string(got) != tc.want {
				t.Fatalf("[%s] ExpandIdent(%s): got %q, want %q", format, tc.name, got, tc.want)
			}
		}

		// CollapseIdent(ExpandIdent(CollapseIdent(x))) == CollapseIdent(x) idempotence!
		composite := "$Id$\n$Id: a b $\n$Id: abc  $\n$$Id: xyz$$\n$Id: multi\n$Id: ok$\n"
		collapsedOnce := filter.CollapseIdent([]byte(composite))
		expanded, err := filter.ExpandIdent(collapsedOnce, blobID)
		if err != nil {
			t.Fatal(err)
		}
		collapsedTwice := filter.CollapseIdent(expanded)
		if !bytes.Equal(collapsedOnce, collapsedTwice) {
			t.Fatalf("[%s] Collapse(Expand(Collapse(x))) mismatch:\nfirst:  %q\nsecond: %q", format, collapsedOnce, collapsedTwice)
		}
	}
}

func TestIdentIdempotenceRapid(t *testing.T) {
	t.Parallel()
	sha1ID := mustComputeBlobID(t, object.SHA1, []byte("seed"))
	sha256ID := mustComputeBlobID(t, object.SHA256, []byte("seed"))

	rapid.Check(t, func(rt *rapid.T) {
		tokens := rapid.SliceOfN(
			rapid.SampledFrom([]string{
				"$", "Id", ":", " ", "  ", "\t", "\r", "\n", "abc", "$Id$", "$Id:$",
				"$Id: abc $", "$Id: a b $", "$Id: abc  $", "$id: x$", "$$Id: y$",
			}),
			0,
			24,
		).Draw(rt, "tokens")
		input := []byte(strings.Join(tokens, " "))
		blobID := sha1ID
		if rapid.Bool().Draw(rt, "sha256") {
			blobID = sha256ID
		}

		c1 := filter.CollapseIdent(input)
		c2 := filter.CollapseIdent(c1)
		if !bytes.Equal(c1, c2) {
			rt.Fatalf("CollapseIdent not idempotent on non-abutting %q: c1=%q c2=%q", input, c1, c2)
		}

		exp1, err := filter.ExpandIdent(c1, blobID)
		if err != nil {
			rt.Fatalf("ExpandIdent: %v", err)
		}
		exp2, err := filter.ExpandIdent(exp1, blobID)
		if err != nil {
			rt.Fatalf("ExpandIdent second pass: %v", err)
		}
		if !bytes.Equal(exp1, exp2) {
			rt.Fatalf("ExpandIdent not idempotent: exp1=%q exp2=%q", exp1, exp2)
		}

		cAfterExp := filter.CollapseIdent(exp1)
		if !bytes.Equal(c1, cAfterExp) {
			rt.Fatalf("CollapseIdent(ExpandIdent(c1)) != c1: c1=%q got=%q", c1, cAfterExp)
		}
	})
}
