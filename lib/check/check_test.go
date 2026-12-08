package check

import (
	"errors"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

func TestSeverityAndOverrideParsingTable(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		sev       Severity
		wantValid bool
		wantOv    Severity
		wantOvOK  bool
	}{
		{SeverityIgnore, true, SeverityIgnore, true},
		{SeverityInfo, true, "", false},
		{SeverityWarning, true, SeverityWarning, true},
		{"warn", false, "", false},
		{SeverityError, true, SeverityError, true},
		{SeverityFatal, true, "", false},
		{"", false, "", false},
		{"WARN", false, "", false},
		{"ERROR", false, "", false},
		{"notice", false, "", false},
		{"error\x00", false, "", false},
	}

	for _, tc := range validCases {
		if got := tc.sev.Valid(); got != tc.wantValid {
			t.Errorf("Severity(%q).Valid() = %v, want %v", tc.sev, got, tc.wantValid)
		}
		gotOv, gotOK := ParseOverrideSeverity(tc.sev)
		if gotOv != tc.wantOv || gotOK != tc.wantOvOK {
			t.Errorf("ParseOverrideSeverity(%q) = (%q, %v), want (%q, %v)", tc.sev, gotOv, gotOK, tc.wantOv, tc.wantOvOK)
		}
	}
}

func TestInvalidOptionsErrorFormattingAndSentinel(t *testing.T) {
	t.Parallel()

	if ErrInvalidOptions.Error() == "" {
		t.Fatal("ErrInvalidOptions.Error() must be non-empty")
	}

	cases := []struct {
		name string
		err  *InvalidOptionsError
		want string
	}{
		{
			name: "check-and-severity",
			err:  &InvalidOptionsError{Check: "badDate", Severity: "bogus"},
			want: `invalid check override "badDate"="bogus"`,
		},
		{
			name: "check-and-detail",
			err:  &InvalidOptionsError{Check: "badDate", Detail: "conflicting default"},
			want: `invalid check "badDate": conflicting default`,
		},
		{
			name: "detail-only",
			err:  &InvalidOptionsError{Detail: "empty check ID"},
			want: "invalid check options: empty check ID",
		},
		{
			name: "fallback",
			err:  &InvalidOptionsError{Check: "badDate"},
			want: `invalid check options ("badDate")`,
		},
	}

	otherSentinel := ErrorKind("check: other")
	var nilOptErr *InvalidOptionsError
	if nilOptErr.Error() != string(ErrInvalidOptions) || errors.Is(nilOptErr, ErrInvalidOptions) {
		t.Fatalf("typed-nil *InvalidOptionsError behavior mismatch: %q", nilOptErr.Error())
	}
	for _, tc := range cases {
		if !errors.Is(tc.err, ErrInvalidOptions) {
			t.Errorf("%s: errors.Is(err, ErrInvalidOptions) = false", tc.name)
		}
		if errors.Is(tc.err, otherSentinel) {
			t.Errorf("%s: matched unrelated ErrorKind", tc.name)
		}
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("%s: Error() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCatalogImmutabilityValidationAndNilSafety(t *testing.T) {
	t.Parallel()

	var nilCat *Catalog
	if nilCat.Len() != 0 {
		t.Fatalf("nil Catalog.Len() = %d, want 0", nilCat.Len())
	}
	if ids := nilCat.IDs(); ids != nil {
		t.Fatalf("nil Catalog.IDs() = %v, want nil", ids)
	}
	if sev, ok := nilCat.DefaultSeverity("any"); ok || sev != "" {
		t.Fatalf("nil Catalog.DefaultSeverity = (%q, %v), want (\"\", false)", sev, ok)
	}

	if _, err := NewCatalog(map[ID]Severity{"": SeverityError}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("NewCatalog(empty ID) = %v, want ErrInvalidOptions", err)
	}
	if _, err := NewCatalog(map[ID]Severity{"badDate": "warn"}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("NewCatalog(non-canonical 'warn') = %v, want ErrInvalidOptions", err)
	}

	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = MustCatalog(map[ID]Severity{"bad": "invalid"})
	}()
	if !didPanic {
		t.Fatal("MustCatalog with invalid severity did not panic")
	}

	src := map[ID]Severity{
		"zeta":  SeverityWarning,
		"alpha": SeverityFatal,
		"mid":   SeverityInfo,
	}
	cat := MustCatalog(src)
	src["alpha"] = SeverityIgnore
	src["added"] = SeverityError

	if cat.Len() != 3 {
		t.Fatalf("cat.Len() = %d, want 3", cat.Len())
	}
	if sev, ok := cat.DefaultSeverity("alpha"); !ok || sev != SeverityFatal {
		t.Fatalf("DefaultSeverity(alpha) = (%q, %v), want (fatal, true)", sev, ok)
	}
	if _, ok := cat.DefaultSeverity("added"); ok {
		t.Fatal("mutating source map leaked into Catalog")
	}

	ids := cat.IDs()
	wantIDs := []ID{"alpha", "mid", "zeta"}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("cat.IDs() = %v, want %v", ids, wantIDs)
	}
	ids[0] = "mutated"
	if !slices.Equal(cat.IDs(), wantIDs) {
		t.Fatal("mutating returned IDs slice mutated Catalog")
	}
}

func TestResolvePrecedenceStrictAndExtraLookup(t *testing.T) {
	t.Parallel()

	cat := MustCatalog(map[ID]Severity{
		"cIgnore":  SeverityIgnore,
		"cInfo":    SeverityInfo,
		"cWarning": SeverityWarning,
		"cError":   SeverityError,
		"cFatal":   SeverityFatal,
	})

	extra := func(id ID) (Severity, bool) {
		switch id {
		case "cWarning":
			// Catalog must take precedence over extraLookup on collision.
			return SeverityFatal, true
		case "xWarn":
			return SeverityWarning, true
		case "xFatal":
			return SeverityFatal, true
		case "xBogus":
			return "not-a-severity", true
		default:
			return "", false
		}
	}

	// Deterministic error order: "aUnknown" precedes "zUnknown" regardless of map order.
	for range 32 {
		err := Validate(cat, Policy{
			Overrides: map[ID]Severity{
				"zUnknown": SeverityError,
				"aUnknown": SeverityError,
			},
		}, extra)
		var optErr *InvalidOptionsError
		if !errors.Is(err, ErrInvalidOptions) || !errors.As(err, &optErr) || optErr.Check != "aUnknown" {
			t.Fatalf("Validate multiple invalid IDs = %v (%+v), want Check=aUnknown", err, optErr)
		}
	}

	// Fatal checks (in catalog or extraLookup) cannot be demoted, but fatal->fatal is admitted.
	for _, fatalID := range []ID{"cFatal", "xFatal"} {
		for _, bad := range []Severity{SeverityIgnore, SeverityInfo, SeverityWarning, "warn", SeverityError, "bogus"} {
			if err := Validate(cat, Policy{Overrides: map[ID]Severity{fatalID: bad}}, extra); !errors.Is(err, ErrInvalidOptions) {
				t.Fatalf("demoting %q to %q = %v, want ErrInvalidOptions", fatalID, bad, err)
			}
		}
		res, err := Resolve(cat, Policy{Overrides: map[ID]Severity{fatalID: SeverityFatal}}, extra)
		if err != nil {
			t.Fatalf("idempotent fatal override on %q failed: %v", fatalID, err)
		}
		if def, eff := res.EffectiveSeverity(fatalID); def != SeverityFatal || eff != SeverityFatal {
			t.Fatalf("EffectiveSeverity(%q) = (%q, %v), want (fatal, fatal)", fatalID, def, eff)
		}
	}

	// Non-fatal checks reject "info", "fatal", and invalid strings.
	for _, bad := range []Severity{SeverityInfo, SeverityFatal, "", "warn", "WARN"} {
		if err := Validate(cat, Policy{Overrides: map[ID]Severity{"cWarning": bad}}, extra); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("non-fatal override %q = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// Invalid severity returned by extraLookup is treated as unknown.
	if err := Validate(cat, Policy{Overrides: map[ID]Severity{"xBogus": SeverityError}}, extra); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("xBogus override = %v, want ErrInvalidOptions", err)
	}

	// Empty ID is always rejected even if extraLookup permissively returns ok=true.
	permissiveExtra := func(ID) (Severity, bool) { return SeverityWarning, true }
	if err := Validate(cat, Policy{Overrides: map[ID]Severity{"": SeverityIgnore}}, permissiveExtra); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("empty ID override with permissive extraLookup = %v, want ErrInvalidOptions", err)
	}
	resPerm, err := Resolve(cat, Policy{}, permissiveExtra)
	if err != nil {
		t.Fatalf("Resolve with permissiveExtra: %v", err)
	}
	if def, eff := resPerm.EffectiveSeverity(""); def != "" || eff != "" {
		t.Fatalf("EffectiveSeverity(\"\") = (%q, %q), want (\"\", \"\")", def, eff)
	}

	pol := Policy{
		Strict: true,
		Overrides: map[ID]Severity{
			"cError": SeverityWarning,
			"cInfo":  SeverityIgnore,
		},
	}
	cloned := pol.Clone()
	cloned.Overrides["cError"] = SeverityIgnore
	if pol.Overrides["cError"] != SeverityWarning {
		t.Fatal("Policy.Clone shared Overrides map")
	}

	res, err := Resolve(cat, pol, extra)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	pol.Overrides["cError"] = SeverityIgnore // Mutate caller map after Resolve.

	if !res.Strict() {
		t.Fatal("expected res.Strict() == true")
	}
	if !res.HasOverride("cError") || res.HasOverride("cWarning") {
		t.Fatal("unexpected HasOverride results")
	}
	if ov, ok := res.Override("cError"); !ok || ov != SeverityWarning {
		t.Fatalf("Override(cError) = (%q, %v), want (warning, true)", ov, ok)
	}

	wantEffective := []struct {
		id      ID
		wantDef Severity
		wantEff Severity
	}{
		{"cIgnore", SeverityIgnore, SeverityIgnore},
		{"cInfo", SeverityInfo, SeverityIgnore},
		{"cWarning", SeverityWarning, SeverityError}, // Catalog wins over extraLookup; Strict promotes warning->error.
		{"cError", SeverityError, SeverityWarning},   // Explicit warning override beats Strict.
		{"cFatal", SeverityFatal, SeverityFatal},
		{"xWarn", SeverityWarning, SeverityError}, // extraLookup warning promoted by Strict.
		{"xBogus", "", ""},
		{"unknown", "", ""},
	}
	for _, tc := range wantEffective {
		def, eff := res.EffectiveSeverity(tc.id)
		if def != tc.wantDef || eff != tc.wantEff {
			t.Errorf("EffectiveSeverity(%q) = (%q, %q), want (%q, %q)", tc.id, def, eff, tc.wantDef, tc.wantEff)
		}
	}
}

func genSeverity() *rapid.Generator[Severity] {
	return rapid.SampledFrom([]Severity{
		SeverityIgnore,
		SeverityInfo,
		SeverityWarning,
		SeverityError,
		SeverityFatal,
	})
}

func genCheckID() *rapid.Generator[ID] {
	return rapid.Map(rapid.StringMatching(`[a-z][a-zA-Z0-9]{0,11}`), func(s string) ID {
		return ID(s)
	})
}

func genCatalogMap() *rapid.Generator[map[ID]Severity] {
	return rapid.MapOf(genCheckID(), genSeverity())
}

func TestRapidMergeCatalogsAlgebraicProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		m1 := genCatalogMap().Draw(t, "m1")
		m2 := genCatalogMap().Draw(t, "m2")
		m3 := genCatalogMap().Draw(t, "m3")

		c1 := MustCatalog(m1)
		c2 := MustCatalog(m2)
		c3 := MustCatalog(m3)

		// Identity with nil and idempotence with self.
		idemp, err := MergeCatalogs(nil, c1, nil, c1)
		if err != nil {
			t.Fatalf("MergeCatalogs(nil, c1, nil, c1) failed: %v", err)
		}
		if !slices.Equal(idemp.IDs(), c1.IDs()) {
			t.Fatalf("idempotent IDs = %v, want %v", idemp.IDs(), c1.IDs())
		}

		// Check whether m1 and m2 conflict, and find smallest conflicting ID.
		var minConflict ID
		for id, s1 := range m1 {
			if s2, ok := m2[id]; ok && s1 != s2 {
				if minConflict == "" || id < minConflict {
					minConflict = id
				}
			}
		}

		ab, errAB := MergeCatalogs(c1, c2)
		ba, errBA := MergeCatalogs(c2, c1)
		if minConflict != "" {
			var optAB, optBA *InvalidOptionsError
			if !errors.As(errAB, &optAB) || !errors.As(errBA, &optBA) {
				t.Fatalf("expected InvalidOptionsError on conflict %q, got %v / %v", minConflict, errAB, errBA)
			}
			if optAB.Check != minConflict || optBA.Check != minConflict {
				t.Fatalf("conflict Check = (%q, %q), want smallest conflicting ID %q", optAB.Check, optBA.Check, minConflict)
			}
			return
		}

		if errAB != nil || errBA != nil {
			t.Fatalf("unexpected merge error: errAB=%v errBA=%v", errAB, errBA)
		}
		if !slices.Equal(ab.IDs(), ba.IDs()) {
			t.Fatalf("commutativity IDs mismatch: %v vs %v", ab.IDs(), ba.IDs())
		}
		for _, id := range ab.IDs() {
			sAB, _ := ab.DefaultSeverity(id)
			sBA, _ := ba.DefaultSeverity(id)
			if sAB != sBA {
				t.Fatalf("commutativity severity mismatch on %q: %q vs %q", id, sAB, sBA)
			}
		}

		// Associativity when (c1, c2, c3) are pairwise compatible.
		compatibleAll := true
		for id, s := range m3 {
			if s12, ok := ab.DefaultSeverity(id); ok && s12 != s {
				compatibleAll = false
				break
			}
		}
		if compatibleAll {
			bc, errBC := MergeCatalogs(c2, c3)
			if errBC != nil {
				t.Fatalf("MergeCatalogs(c2, c3): %v", errBC)
			}
			leftAssoc, errL := MergeCatalogs(ab, c3)
			rightAssoc, errR := MergeCatalogs(c1, bc)
			if errL != nil || errR != nil {
				t.Fatalf("associative merge errors: %v / %v", errL, errR)
			}
			if !slices.Equal(leftAssoc.IDs(), rightAssoc.IDs()) {
				t.Fatalf("associativity IDs mismatch: %v vs %v", leftAssoc.IDs(), rightAssoc.IDs())
			}
		}
	})
}

func TestRapidResolvePolicyInvariants(t *testing.T) {
	t.Parallel()

	overrideTokenGen := rapid.SampledFrom([]Severity{
		SeverityIgnore,
		SeverityInfo,
		SeverityWarning,
		"warn",
		SeverityError,
		SeverityFatal,
		"bogus",
	})

	rapid.Check(t, func(t *rapid.T) {
		catMap := genCatalogMap().Draw(t, "catalog")
		cat := MustCatalog(catMap)
		strict := rapid.Bool().Draw(t, "strict")
		overrides := rapid.MapOf(genCheckID(), overrideTokenGen).Draw(t, "overrides")

		var minInvalid ID
		for id, raw := range overrides {
			def, ok := catMap[id]
			invalid := false
			if !ok {
				invalid = true
			} else if def == SeverityFatal {
				invalid = raw != SeverityFatal
			} else {
				_, okOv := ParseOverrideSeverity(raw)
				invalid = !okOv
			}
			if invalid && (minInvalid == "" || id < minInvalid) {
				minInvalid = id
			}
		}

		res, err := Resolve(cat, Policy{Strict: strict, Overrides: overrides}, nil)
		if minInvalid != "" {
			var optErr *InvalidOptionsError
			if !errors.Is(err, ErrInvalidOptions) || !errors.As(err, &optErr) {
				t.Fatalf("expected InvalidOptionsError for %q, got %v", minInvalid, err)
			}
			if optErr.Check != minInvalid {
				t.Fatalf("InvalidOptionsError.Check = %q, want lexicographically first %q", optErr.Check, minInvalid)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected Resolve error: %v", err)
		}

		for id, wantDef := range catMap {
			gotDef, gotEff := res.EffectiveSeverity(id)
			if gotDef != wantDef {
				t.Fatalf("default severity(%q) = %q, want %q", id, gotDef, wantDef)
			}
			if wantDef == SeverityFatal && gotEff != SeverityFatal {
				t.Fatalf("fatal check %q effective severity = %q, must remain fatal", id, gotEff)
			}
			if rawOv, hasOv := overrides[id]; hasOv {
				if wantDef == SeverityFatal {
					if gotEff != SeverityFatal {
						t.Fatalf("fatal override(%q) = %q", id, gotEff)
					}
				} else {
					norm, _ := ParseOverrideSeverity(rawOv)
					if gotEff != norm {
						t.Fatalf("override(%q) = %q, want %q", id, gotEff, norm)
					}
				}
			} else if strict && wantDef == SeverityWarning {
				if gotEff != SeverityError {
					t.Fatalf("strict unoverridden warning %q = %q, want error", id, gotEff)
				}
			} else if gotEff != wantDef {
				t.Fatalf("unoverridden check %q = %q, want %q", id, gotEff, wantDef)
			}
		}
	})
}
