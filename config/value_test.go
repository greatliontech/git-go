package config_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBooleanConversion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-boolean",
		"REQ-config-conversion-origin",
	)

	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config", Line: 7}
	key := config.MustParseKey("core.bare")

	boolCases := []struct {
		val       string
		valueless bool
		want      bool
	}{
		{"", true, true},
		{"", false, false},
		{"true", false, true},
		{"TRUE", false, true},
		{"yes", false, true},
		{"YeS", false, true},
		{"on", false, true},
		{"ON", false, true},
		{"false", false, false},
		{"FALSE", false, false},
		{"no", false, false},
		{"nO", false, false},
		{"off", false, false},
		{"OFF", false, false},
		{"0", false, false},
		{"000", false, false},
		{"0x0", false, false},
		{"-0", false, false},
		{"1", false, true},
		{"01", false, true},
		{"-1", false, true},
		{"1k", false, true},
		{"0k", false, false},
		{"2147483647", false, true},
		{"-2147483648", false, true},
	}

	for _, tc := range boolCases {
		entry := config.Entry{Key: key, Value: tc.val, Valueless: tc.valueless, Origin: orig}
		got, err := entry.Bool()
		if err != nil {
			t.Fatalf("Bool(%q, valueless=%v) unexpected error: %v", tc.val, tc.valueless, err)
		}
		if got != tc.want {
			t.Fatalf("Bool(%q, valueless=%v) = %v, want %v", tc.val, tc.valueless, got, tc.want)
		}
	}

	badBoolVals := []string{
		"foobar",
		"1true",
		"2147483648",  // overflows signed 32-bit int
		"-2147483649", // underflows signed 32-bit int
		"4g",          // overflows signed 32-bit int
	}
	for _, bad := range badBoolVals {
		entry := config.Entry{Key: key, Value: bad, Origin: orig}
		_, err := entry.Bool()
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("Bool(%q) err = %v, want ErrInvalidConfig", bad, err)
		}
		var convErr *config.ConversionError
		if !errors.As(err, &convErr) || convErr.Key != key || convErr.Origin != orig || convErr.Value != bad || convErr.Type != "bool" {
			t.Fatalf("Bool(%q) ConversionError = %+v", bad, convErr)
		}
	}
}

func TestIntegerConversion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-integer",
		"REQ-config-conversion-origin",
	)

	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config", Line: 12}
	key := config.MustParseKey("pack.windowmemory")

	int64Cases := []struct {
		val  string
		want int64
	}{
		{"0", 0},
		{"-0", 0},
		{"+0", 0},
		{"1", 1},
		{"+42", 42},
		{"-1", -1},
		{"010", 8},
		{"-010", -8},
		{"0x10", 16},
		{"0Xff", 255},
		{"-0x10", -16},
		{"1k", 1024},
		{"1K", 1024},
		{"5m", 5 * 1024 * 1024},
		{"2M", 2 * 1024 * 1024},
		{"121g", 121 * 1024 * 1024 * 1024},
		{"-2g", -2 * 1024 * 1024 * 1024},
		{"0x2k", 2048},
		{"010k", 8192},
		{strconv.FormatInt(math.MaxInt64, 10), math.MaxInt64},
		{strconv.FormatInt(math.MinInt64, 10), math.MinInt64},
	}

	for _, tc := range int64Cases {
		entry := config.Entry{Key: key, Value: tc.val, Origin: orig}
		got, err := entry.Int64()
		if err != nil {
			t.Fatalf("Int64(%q) unexpected error: %v", tc.val, err)
		}
		if got != tc.want {
			t.Fatalf("Int64(%q) = %d, want %d", tc.val, got, tc.want)
		}
	}

	// Int32 and Int methods.
	e32 := config.Entry{Key: key, Value: "1024", Origin: orig}
	if v32, err := e32.Int32(); err != nil || v32 != 1024 {
		t.Fatalf("Int32(1024) = (%d, %v)", v32, err)
	}
	if vInt, err := e32.Int(); err != nil || vInt != 1024 {
		t.Fatalf("Int(1024) = (%d, %v)", vInt, err)
	}
	if u64, err := e32.Uint64(); err != nil || u64 != 1024 {
		t.Fatalf("Uint64(1024) = (%d, %v)", u64, err)
	}
	if u32, err := e32.Uint32(); err != nil || u32 != 1024 {
		t.Fatalf("Uint32(1024) = (%d, %v)", u32, err)
	}
	if u, err := e32.Uint(); err != nil || u != 1024 {
		t.Fatalf("Uint(1024) = (%d, %v)", u, err)
	}

	// Valueless entry rejected for Int64 / Uint64 / StringValue.
	valuelessEntry := config.Entry{Key: key, Valueless: true, Origin: orig}
	for _, fn := range []func() error{
		func() error { _, err := valuelessEntry.Int64(); return err },
		func() error { _, err := valuelessEntry.Uint64(); return err },
		func() error { _, err := valuelessEntry.StringValue(); return err },
	} {
		err := fn()
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("valueless conversion err = %v, want ErrInvalidConfig", err)
		}
	}

	badIntCases := []struct {
		val     string
		bitSize int
	}{
		{"", 64},
		{"+", 64},
		{"-", 64},
		{"k", 64},
		{"-k", 64},
		{"0x", 64},
		{"0xk", 64},
		{"08", 64}, // invalid octal digit
		{"0b10", 64},
		{"0o10", 64},
		{"1_000", 64},
		{"1auto", 64},
		{"1kk", 64},
		{"1t", 64},
		{" 1", 64},
		{"1 ", 64},
		{"9223372036854775808", 64},  // MaxInt64 + 1
		{"-9223372036854775809", 64}, // MinInt64 - 1
		{"9000000000g", 64},          // factor multiply overflow
		{"2147483648", 32},           // MaxInt32 + 1
		{"-2147483649", 32},          // MinInt32 - 1
		{"2g", 32},                   // 2 GiB overflows signed 32-bit
	}
	for _, tc := range badIntCases {
		entry := config.Entry{Key: key, Value: tc.val, Origin: orig}
		_, err := entry.Signed(tc.bitSize)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("Signed(%q, %d) err = %v, want ErrInvalidConfig", tc.val, tc.bitSize, err)
		}
		var convErr *config.ConversionError
		if !errors.As(err, &convErr) || convErr.Key != key || convErr.Origin != orig {
			t.Fatalf("Signed(%q, %d) ConversionError = %+v", tc.val, tc.bitSize, convErr)
		}
	}

	// Unsigned rejects negative numbers and overflow.
	for _, badU := range []string{"-1", "-0", "", "4g"} {
		entry := config.Entry{Key: key, Value: badU, Origin: orig}
		if _, err := entry.Uint32(); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("Uint32(%q) = %v, want ErrInvalidConfig", badU, err)
		}
	}
}

func TestPathConversion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-path",
		"REQ-config-path-missing-input",
		"REQ-config-path-optional",
		"REQ-config-conversion-origin",
	)

	ctx := context.Background()
	orig := config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/alice/.gitconfig", Line: 4}
	key := config.MustParseKey("core.excludesfile")

	existing := map[string]bool{
		"/home/alice/.gitignore": true,
		"/opt/git/etc/gitconfig": true,
	}
	ioFailPath := "/home/alice/corrupt"
	cancelFailPath := "/home/alice/canceled"
	deadlineFailPath := "/home/alice/deadline"

	pctx := config.PathContext{
		Home:   opt.Of("/home/alice"),
		Prefix: opt.Of("/opt/git"),
		UserHome: func(u string) (string, bool) {
			if u == "bob" {
				return "/Users/bob", true
			}
			return "", false
		},
		PathExists: func(callCtx context.Context, p string) (bool, error) {
			if err := callCtx.Err(); err != nil {
				return false, err
			}
			switch p {
			case ioFailPath:
				return false, fmt.Errorf("permission denied")
			case cancelFailPath:
				return false, fmt.Errorf("stat canceled: %w", context.Canceled)
			case deadlineFailPath:
				return false, fmt.Errorf("stat timed out: %w", context.DeadlineExceeded)
			default:
				return existing[p], nil
			}
		},
	}

	successCases := []struct {
		val         string
		wantPath    string
		wantPresent bool
	}{
		{"~/.gitignore", "/home/alice/.gitignore", true},
		{"~/", "/home/alice/", true},
		{"~", "/home/alice", true},
		{"~bob/.gitconfig", "/Users/bob/.gitconfig", true},
		{"~bob", "/Users/bob", true},
		{"%(prefix)/etc/gitconfig", "/opt/git/etc/gitconfig", true},
		{"/dev/null", "/dev/null", true},
		{"relative/path", "relative/path", true},
		{"foo~", "foo~", true},
		{":(optional)~/.gitignore", "/home/alice/.gitignore", true},
		{":(optional)~/missing-file", "", false},
	}

	for _, tc := range successCases {
		entry := config.Entry{Key: key, Value: tc.val, Origin: orig}
		gotPath, gotPresent, err := entry.Path(ctx, pctx)
		if err != nil {
			t.Fatalf("Path(%q) unexpected error: %v", tc.val, err)
		}
		if gotPath != tc.wantPath || gotPresent != tc.wantPresent {
			t.Fatalf("Path(%q) = (%q, %v), want (%q, %v)",
				tc.val, gotPath, gotPresent, tc.wantPath, tc.wantPresent)
		}
	}

	// Nil context panics on Entry.Path.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil context in Entry.Path to panic")
			}
		}()
		var nilCtx context.Context
		_, _, _ = (config.Entry{Key: key, Value: "/dev/null", Origin: orig}).Path(nilCtx, pctx)
	}()

	// Pre-cancelled context returns context.Canceled directly without probing PathExists.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, present, err := (config.Entry{Key: key, Value: ":(optional)~/.gitignore", Origin: orig}).Path(cancCtx, pctx); present || !errors.Is(err, context.Canceled) || errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("Path(pre-cancelled) = (present=%v, err=%v), want (false, context.Canceled)", present, err)
	}

	// PathExists returning context.Canceled or context.DeadlineExceeded propagates directly without wrapping in *StorageFailureError.
	if _, present, err := (config.Entry{Key: key, Value: ":(optional)~/canceled", Origin: orig}).Path(ctx, pctx); present || !errors.Is(err, context.Canceled) || errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("Path(PathExists context.Canceled) = (present=%v, err=%v), want (false, context.Canceled)", present, err)
	}
	if _, present, err := (config.Entry{Key: key, Value: ":(optional)~/deadline", Origin: orig}).Path(ctx, pctx); present || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("Path(PathExists context.DeadlineExceeded) = (present=%v, err=%v), want (false, context.DeadlineExceeded)", present, err)
	}

	// Valueless entry fails with ErrInvalidConfig.
	if _, _, err := (config.Entry{Key: key, Valueless: true, Origin: orig}).Path(ctx, pctx); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Path(valueless) = %v, want ErrInvalidConfig", err)
	}

	// Missing home, user home, prefix, or PathExists fails with ErrInvalidConfig (REQ-config-path-missing-input).
	emptyCtx := config.PathContext{}
	for _, val := range []string{"~/file", "~bob/file", "%(prefix)/etc/gitconfig", ":(optional)/dev/null"} {
		_, _, err := (config.Entry{Key: key, Value: val, Origin: orig}).Path(ctx, emptyCtx)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("Path(%q) with empty PathContext = %v, want ErrInvalidConfig", val, err)
		}
		var convErr *config.ConversionError
		if !errors.As(err, &convErr) || convErr.Key != key || convErr.Origin != orig {
			t.Fatalf("Path(%q) ConversionError = %+v", val, convErr)
		}
	}

	// Unknown user fails with ErrInvalidConfig.
	if _, _, err := (config.Entry{Key: key, Value: "~unknown/file", Origin: orig}).Path(ctx, pctx); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Path(~unknown/file) = %v, want ErrInvalidConfig", err)
	}

	// Storage failure on :(optional) PathExists probe returns ErrStorageFailure (REQ-config-path-optional).
	_, _, err := (config.Entry{Key: key, Value: ":(optional)~/corrupt", Origin: orig}).Path(ctx, pctx)
	if !errors.Is(err, config.ErrStorageFailure) {
		t.Fatalf("Path(:(optional)~/corrupt) = %v, want ErrStorageFailure", err)
	}
}

func TestIntegerScalingRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		n := rapid.Int64Range(-1000000, 1000000).Draw(t, "n")
		unitIdx := rapid.IntRange(0, 3).Draw(t, "unitIdx")
		units := []string{"", "k", "m", "g"}
		factors := []int64{1, 1024, 1024 * 1024, 1024 * 1024 * 1024}

		raw := strconv.FormatInt(n, 10) + units[unitIdx]
		got, err := config.ParseSigned(raw, 64)
		if err != nil {
			t.Fatalf("ParseSigned(%q) unexpected error: %v", raw, err)
		}
		want := n * factors[unitIdx]
		if got != want {
			t.Fatalf("ParseSigned(%q) = %d, want %d", raw, got, want)
		}
	})
}
