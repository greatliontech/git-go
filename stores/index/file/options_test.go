package idxfile

import (
	"errors"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOptionsValidate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-index-file-inputs",
		"REQ-index-file-config-version",
		"REQ-index-file-error-kinds",
	)

	defaults := DefaultOptions()
	if defaults.FileName != "index" ||
		!defaults.WriteCacheTree ||
		defaults.MaxSplitPercent != DefaultMaxSplitPercent ||
		defaults.StatOptions.CheckStat != index.CheckStatFull {
		t.Fatalf("unexpected DefaultOptions: %+v", defaults)
	}
	if err := defaults.Validate(); err != nil {
		t.Fatalf("expected DefaultOptions() to validate directly, got %v", err)
	}

	// Plain zero-value Options keeps literal MaxSplitPercent == 0 even when SplitIndex == true.
	zeroSplit := Options{SplitIndex: true}
	if zeroSplit.MaxSplitPercent != 0 {
		t.Fatalf("zeroSplit.MaxSplitPercent = %d, want 0", zeroSplit.MaxSplitPercent)
	}
	if err := zeroSplit.Validate(); err != nil {
		t.Fatalf("expected zeroSplit to validate, got %v", err)
	}

	valid := Options{
		FileName:        "custom.index",
		Version:         4,
		SplitIndex:      true,
		MaxSplitPercent: 100,
		WaitBound:       10 * time.Millisecond,
		StatOptions:     index.DefaultStatOptions(),
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid options, got %v", err)
	}

	invalidCases := []struct {
		name      string
		opts      Options
		wantField string
	}{
		{
			name:      "unsupported Version 1",
			opts:      Options{Version: 1},
			wantField: "Version",
		},
		{
			name:      "unsupported Version 5",
			opts:      Options{Version: 5},
			wantField: "Version",
		},
		{
			name:      "negative WaitBound",
			opts:      Options{WaitBound: -time.Second},
			wantField: "WaitBound",
		},
		{
			name:      "negative MaxSplitPercent",
			opts:      Options{MaxSplitPercent: -1},
			wantField: "MaxSplitPercent",
		},
		{
			name:      "MaxSplitPercent > 100",
			opts:      Options{MaxSplitPercent: 101},
			wantField: "MaxSplitPercent",
		},
		{
			name: "invalid CheckStatMode",
			opts: Options{
				StatOptions: index.StatOptions{CheckStat: index.CheckStatMode(99)},
			},
			wantField: "CheckStat",
		},
		{
			name:      "FileName dot",
			opts:      Options{FileName: "."},
			wantField: "FileName",
		},
		{
			name:      "FileName dotdot",
			opts:      Options{FileName: ".."},
			wantField: "FileName",
		},
		{
			name:      "FileName slash",
			opts:      Options{FileName: "sub/index"},
			wantField: "FileName",
		},
		{
			name:      "FileName backslash",
			opts:      Options{FileName: "sub\\index"},
			wantField: "FileName",
		},
		{
			name:      "FileName NUL",
			opts:      Options{FileName: "index\x00bad"},
			wantField: "FileName",
		},
		{
			name:      "FileName .lock suffix",
			opts:      Options{FileName: "index.lock"},
			wantField: "FileName",
		},
	}
	for _, tc := range invalidCases {
		err := tc.opts.Validate()
		if !errors.Is(err, index.ErrInvalidOption) {
			t.Fatalf("%s: expected ErrInvalidOption, got %v", tc.name, err)
		}
		var invErr *index.InvalidOptionError
		if !errors.As(err, &invErr) || invErr.Field != tc.wantField {
			t.Fatalf("%s: InvalidOptionError = %+v, want Field=%q", tc.name, invErr, tc.wantField)
		}
	}
}

func TestOptionsValidatePropertyRapid(t *testing.T) {
	t.Parallel()

	memTree := filetree.NewMem(filetree.MemOptions{})

	rapid.Check(t, func(t *rapid.T) {
		hasSharedTree := rapid.Bool().Draw(t, "hasSharedTree")
		fileName := rapid.SampledFrom([]string{"", "index", "alt.idx", ".", "..", "a/b", "a\\b", "a\x00b", "index.lock"}).Draw(t, "fileName")
		version := rapid.SampledFrom([]uint32{0, 1, 2, 3, 4, 5}).Draw(t, "version")
		waitNs := rapid.Int64Range(-1000, 10000).Draw(t, "waitNs")
		maxPct := rapid.IntRange(-10, 120).Draw(t, "maxPct")
		checkStat := index.CheckStatMode(rapid.Uint8Range(0, 4).Draw(t, "checkStat"))

		var sharedTree filetree.Tree
		if hasSharedTree {
			sharedTree = memTree
		}
		opts := Options{
			SharedTree:      sharedTree,
			FileName:        fileName,
			Version:         version,
			WaitBound:       time.Duration(waitNs),
			MaxSplitPercent: maxPct,
			StatOptions:     index.StatOptions{CheckStat: checkStat},
		}

		validFileName := fileName == "" || fileName == "index" || fileName == "alt.idx"
		wantValid := validFileName &&
			(version == 0 || (version >= 2 && version <= 4)) &&
			waitNs >= 0 &&
			maxPct >= 0 && maxPct <= 100 &&
			(checkStat == 0 || checkStat == index.CheckStatFull || checkStat == index.CheckStatMinimal)

		err := opts.Validate()
		if wantValid && err != nil {
			t.Fatalf("expected valid options for %+v, got %v", opts, err)
		}
		if !wantValid && !errors.Is(err, index.ErrInvalidOption) {
			t.Fatalf("expected ErrInvalidOption for %+v, got %v", opts, err)
		}
	})
}
