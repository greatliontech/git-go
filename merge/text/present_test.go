package text_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestMarkerEOLMatrix(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-merge-content-marker-eol")

	cases := []struct {
		name        string
		base        []string
		ours        []string
		theirs      []string
		oursStart   int
		theirsStart int
		want        string
	}{
		{
			name: "all_empty_defaults_to_lf",
			want: "\n",
		},
		{
			name:   "single_incomplete_all_sides_defaults_to_lf",
			base:   []string{"b"},
			ours:   []string{"o"},
			theirs: []string{"t"},
			want:   "\n",
		},
		{
			name:   "ours_lf_stops_immediately_even_if_theirs_and_base_crlf",
			base:   []string{"b\r\n"},
			ours:   []string{"o\n"},
			theirs: []string{"t\r\n"},
			want:   "\n",
		},
		{
			name:   "ours_crlf_theirs_lf_stops_at_lf_even_if_base_crlf",
			base:   []string{"b\r\n"},
			ours:   []string{"o\r\n"},
			theirs: []string{"t\n"},
			want:   "\n",
		},
		{
			name:   "ours_crlf_theirs_crlf_base_lf_yields_lf",
			base:   []string{"b\n"},
			ours:   []string{"o\r\n"},
			theirs: []string{"t\r\n"},
			want:   "\n",
		},
		{
			name:   "ours_crlf_theirs_crlf_base_crlf_yields_crlf",
			base:   []string{"b\r\n"},
			ours:   []string{"o\r\n"},
			theirs: []string{"t\r\n"},
			want:   "\r\n",
		},
		{
			// Empty base is indeterminate; every determinate side (ours & theirs) uses CRLF.
			name:   "ours_crlf_theirs_crlf_empty_base_yields_crlf",
			base:   nil,
			ours:   []string{"o\r\n"},
			theirs: []string{"t\r\n"},
			want:   "\r\n",
		},
		{
			name:   "ours_crlf_theirs_empty_base_empty_yields_crlf",
			base:   nil,
			ours:   []string{"o\r\n"},
			theirs: nil,
			want:   "\r\n",
		},
		{
			name:   "ours_empty_theirs_crlf_base_empty_yields_crlf",
			base:   nil,
			ours:   nil,
			theirs: []string{"t\r\n"},
			want:   "\r\n",
		},
		{
			name:   "ours_crlf_theirs_lf_empty_base_yields_lf",
			base:   nil,
			ours:   []string{"o\r\n"},
			theirs: []string{"t\n"},
			want:   "\n",
		},
		{
			name:   "ours_empty_theirs_empty_base_crlf_yields_crlf",
			base:   []string{"b\r\n"},
			ours:   nil,
			theirs: nil,
			want:   "\r\n",
		},
		{
			name:        "synthetic_lf_less_predecessor_is_indeterminate",
			base:        []string{"b\r\n"},
			ours:        []string{"no_lf_0", "no_lf_1"},
			theirs:      []string{"t\r\n"},
			oursStart:   2,
			theirsStart: 0,
			want:        "\r\n",
		},
		{
			// oursStart=2 probes index 1 ("tail_no_lf"), which lacks LF and must fall
			// back to its predecessor at index 0 ("hdr\r\n"); empty base & theirs ensure
			// ours' predecessor fallback alone determines "\r\n".
			name:        "incomplete_final_line_uses_predecessor_crlf",
			base:        nil,
			ours:        []string{"hdr\r\n", "tail_no_lf"},
			theirs:      nil,
			oursStart:   2,
			theirsStart: 0,
			want:        "\r\n",
		},
		{
			// oursStart=2 probes index 1 ("tail_no_lf"), falling back to LF predecessor
			// at index 0 ("hdr\n"), which must override CRLF in base and theirs.
			name:        "incomplete_final_line_uses_predecessor_lf",
			base:        []string{"b\r\n"},
			ours:        []string{"hdr\n", "tail_no_lf"},
			theirs:      []string{"t\r\n"},
			oursStart:   2,
			theirsStart: 0,
			want:        "\n",
		},
		{
			name:        "min_int_start_does_not_underflow",
			base:        []string{"b\r\n"},
			ours:        []string{"first_lf\n", "second_crlf\r\n"},
			theirs:      []string{"t\r\n"},
			oursStart:   math.MinInt,
			theirsStart: math.MinInt,
			want:        "\n",
		},
		{
			name:        "preceding_line_selected_when_start_positive",
			base:        []string{"b\r\n"},
			ours:        []string{"line0_lf\n", "line1_crlf\r\n"},
			theirs:      []string{"line0_crlf\r\n", "line1_crlf\r\n"},
			oursStart:   1,
			theirsStart: 1,
			want:        "\n",
		},
	}

	for _, tc := range cases {
		got := text.MarkerEOL(rawLines(tc.base...), rawLines(tc.ours...), rawLines(tc.theirs...), tc.oursStart, tc.theirsStart)
		if got != tc.want {
			t.Fatalf("%s: MarkerEOL = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDefaultPresenterMarkersLabelsAndFinalNewline(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-presenter",
		"REQ-merge-content-markers",
		"REQ-merge-content-base-marker",
		"REQ-merge-content-final-newline",
	)

	ctx := context.Background()

	var nilPres text.PresenterFunc
	if _, err := nilPres.PresentConflict(ctx, text.PresentRequest{Path: "a.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil PresenterFunc err = %v, want ErrInvalidMergeOptions", err)
	}

	pres := text.DefaultPresenter()
	if _, err := pres.PresentConflict(ctx, text.PresentRequest{Style: text.ConflictStyle(9), MarkerSize: 7}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("invalid style err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := pres.PresentConflict(ctx, text.PresentRequest{Style: text.StyleMerge, MarkerSize: 0}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("zero marker size err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := pres.PresentConflict(ctx, text.PresentRequest{
		Style:      text.StyleMerge,
		MarkerSize: 7,
		Region:     text.Region{Kind: text.RegionConflict, Ours: lines.Range{Start: 0, Count: 3}},
	}); !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("out-of-bounds PresentConflict err = %v, want ErrInvalidSeamAnswer", err)
	}

	// Incomplete conflict portions get terminated before the next marker; empty labels suppress space;
	// non-empty labels (including multi-line labels) add single space and split into valid diff lines.
	out, err := pres.PresentConflict(ctx, text.PresentRequest{
		Path:        "no_nl.txt",
		RegionIndex: 0,
		Region: text.Region{
			Kind:   text.RegionConflict,
			Base:   lines.Range{Start: 0, Count: 1},
			Ours:   lines.Range{Start: 0, Count: 1},
			Theirs: lines.Range{Start: 0, Count: 1},
		},
		BaseLines:   rawLines("base_no_lf"),
		OursLines:   rawLines("ours_no_lf"),
		TheirsLines: rawLines("theirs_no_lf"),
		Style:       text.StyleDiff3,
		MarkerSize:  5,
		BaseLabel:   "",
		OursLabel:   "HEAD\nextra",
		TheirsLabel: "topic",
	})
	if err != nil {
		t.Fatalf("PresentConflict failed: %v", err)
	}
	want := "<<<<< HEAD\nextra\nours_no_lf\n|||||\nbase_no_lf\n=====\ntheirs_no_lf\n>>>>> topic\n"
	if joinLines(out) != want {
		t.Fatalf("PresentConflict =\n%q\nwant:\n%q", joinLines(out), want)
	}
	// Every emitted line must end with LF (valid seam lines).
	for i, l := range out {
		if !l.HasFinalLF() {
			t.Fatalf("out[%d] = %q lacks final LF", i, l.Raw)
		}
	}

	// Bytes outside rendered conflicts retain missing final LF and emit no "\ No newline" notice.
	opts := text.DefaultOptions()
	res, err := text.Merge(ctx, opts, text.Request{
		Base:   []byte("conflict\nkeep_tail_no_lf"),
		Ours:   []byte("OURS\nkeep_tail_no_lf"),
		Theirs: []byte("THEIRS\nkeep_tail_no_lf"),
		Path:   "tail.txt",
	})
	if err != nil {
		t.Fatalf("Merge failed: %v", err)
	}
	wantFull := "<<<<<<<\nOURS\n=======\nTHEIRS\n>>>>>>>\nkeep_tail_no_lf"
	if string(res.Content) != wantFull {
		t.Fatalf("Merge content = %q, want %q", res.Content, wantFull)
	}
}

func TestSeamLineValidationInResolverAndPresenter(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-merge-content-line-answer")

	ctx := context.Background()

	badAnswers := []struct {
		name     string
		base     string
		ours     string
		theirs   string
		ans      []lines.Line
		wantRule string
		wantLine int
	}{
		{
			name:     "empty_line_value",
			base:     "b\n",
			ours:     "o\n",
			theirs:   "t\n",
			ans:      []lines.Line{{Raw: ""}},
			wantRule: "empty_line",
			wantLine: 0,
		},
		{
			name:     "bytes_after_first_lf",
			base:     "b\n",
			ours:     "o\n",
			theirs:   "t\n",
			ans:      []lines.Line{{Raw: "ok\n"}, {Raw: "two\nlines\n"}},
			wantRule: "bytes_after_lf",
			wantLine: 1,
		},
		{
			name:     "incomplete_interior_line",
			base:     "b\n",
			ours:     "o\n",
			theirs:   "t\n",
			ans:      []lines.Line{{Raw: "no_lf"}, {Raw: "later\n"}},
			wantRule: "incomplete_interior_line",
			wantLine: 0,
		},
		{
			name:     "incomplete_final_line_followed_by_trailing_file_output",
			base:     "b\ntrail\n",
			ours:     "o\ntrail\n",
			theirs:   "t\ntrail\n",
			ans:      []lines.Line{{Raw: "settled_without_lf"}},
			wantRule: "incomplete_line_before_trailing_output",
			wantLine: 0,
		},
	}

	for _, tc := range badAnswers {
		t.Run("resolver_"+tc.name, func(t *testing.T) {
			t.Parallel()
			opts := text.DefaultOptions()
			opts.Resolver = text.ResolverFunc(func(_ context.Context, _ text.ResolveRequest) (text.Resolution, error) {
				return text.Resolution{Settled: true, Lines: tc.ans}, nil
			})
			_, err := text.Merge(ctx, opts, text.Request{
				Base:   []byte(tc.base),
				Ours:   []byte(tc.ours),
				Theirs: []byte(tc.theirs),
				Path:   "bad_seam.txt",
			})
			if !errors.Is(err, text.ErrInvalidSeamAnswer) {
				t.Fatalf("err = %v, want ErrInvalidSeamAnswer", err)
			}
			var seamErr *text.InvalidSeamAnswerError
			if !errors.As(err, &seamErr) ||
				seamErr.Role != text.SeamResolver ||
				!seamErr.HasRegion ||
				!seamErr.HasLineIndex ||
				seamErr.LineIndex != tc.wantLine ||
				seamErr.Rule != tc.wantRule {
				t.Fatalf("InvalidSeamAnswerError = %+v, want role=resolver line=%d rule=%q", seamErr, tc.wantLine, tc.wantRule)
			}
		})

		t.Run("presenter_"+tc.name, func(t *testing.T) {
			t.Parallel()
			opts := text.DefaultOptions()
			opts.Presenter = text.PresenterFunc(func(_ context.Context, _ text.PresentRequest) ([]lines.Line, error) {
				return tc.ans, nil
			})
			_, err := text.Merge(ctx, opts, text.Request{
				Base:   []byte(tc.base),
				Ours:   []byte(tc.ours),
				Theirs: []byte(tc.theirs),
				Path:   "bad_seam.txt",
			})
			if !errors.Is(err, text.ErrInvalidSeamAnswer) {
				t.Fatalf("err = %v, want ErrInvalidSeamAnswer", err)
			}
			var seamErr *text.InvalidSeamAnswerError
			if !errors.As(err, &seamErr) ||
				seamErr.Role != text.SeamPresenter ||
				!seamErr.HasRegion ||
				!seamErr.HasLineIndex ||
				seamErr.LineIndex != tc.wantLine ||
				seamErr.Rule != tc.wantRule {
				t.Fatalf("InvalidSeamAnswerError = %+v, want role=presenter line=%d rule=%q", seamErr, tc.wantLine, tc.wantRule)
			}
		})
	}
}
