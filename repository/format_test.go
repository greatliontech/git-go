package repository_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/repository"
	"pgregory.net/rapid"
)

func TestValidateObjectFormatPair(t *testing.T) {
	t.Parallel()

	if err := repository.ValidateObjectFormatPair(object.SHA1, object.SHA256); err != nil {
		t.Fatalf("ValidateObjectFormatPair(sha1, sha256) = %v, want nil", err)
	}
	if err := repository.ValidateObjectFormatPair(object.SHA256, object.SHA1); err != nil {
		t.Fatalf("ValidateObjectFormatPair(sha256, sha1) = %v, want nil", err)
	}

	for _, tc := range []struct {
		storage object.Format
		compat  object.Format
	}{
		{object.FormatUnset, object.SHA256},
		{object.SHA1, object.FormatUnset},
		{object.SHA1, object.SHA1},
		{object.SHA256, object.SHA256},
		{object.Format(99), object.SHA1},
		{object.SHA1, object.Format(99)},
	} {
		err := repository.ValidateObjectFormatPair(tc.storage, tc.compat)
		if !errors.Is(err, repository.ErrUnsupportedFormat) {
			t.Fatalf("ValidateObjectFormatPair(%v, %v) = %v, want ErrUnsupportedFormat", tc.storage, tc.compat, err)
		}
	}
}

func TestValidateObjectFormatPairRapid(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		a := rapid.SampledFrom([]object.Format{object.FormatUnset, object.SHA1, object.SHA256, object.Format(7)}).Draw(rt, "a")
		b := rapid.SampledFrom([]object.Format{object.FormatUnset, object.SHA1, object.SHA256, object.Format(7)}).Draw(rt, "b")
		err := repository.ValidateObjectFormatPair(a, b)
		wantOK := a.Valid() && b.Valid() && a != b
		if wantOK && err != nil {
			rt.Fatalf("ValidateObjectFormatPair(%v, %v) = %v, want nil", a, b, err)
		}
		if !wantOK && !errors.Is(err, repository.ErrUnsupportedFormat) {
			rt.Fatalf("ValidateObjectFormatPair(%v, %v) = %v, want ErrUnsupportedFormat", a, b, err)
		}
	})
}
