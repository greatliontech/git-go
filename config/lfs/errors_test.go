package lfs_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfglfs "github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestErrorsNilGuardsAndRedaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-outcomes",
		"REQ-lfs-transfer-error-data",
		"REQ-lfs-transfer-redaction",
	)

	var nilErr *cfglfs.InvalidConfigError
	if nilErr.Kind() != "" || nilErr.Error() != "<nil>" || nilErr.GoString() != "<nil>" || nilErr.Is(cfglfs.ErrInvalidConfig) || nilErr.Unwrap() != nil {
		t.Fatalf("nil InvalidConfigError guard mismatch")
	}
	if cfglfs.ErrorKind("").Error() == "" {
		t.Fatalf("empty ErrorKind.Error() must be non-empty")
	}

	errVal := &cfglfs.InvalidConfigError{
		Key:    "lfs.sshtransfer",
		Value:  "https://alice:topsecret@example.com/repo",
		Reason: "Authorization: Bearer secret-token-99",
		Cause:  errors.New("https://bob:pw123@example.com/path"),
	}
	if errVal.Kind() != cfglfs.ErrInvalidConfig || !errors.Is(errVal, cfglfs.ErrInvalidConfig) || !errors.Is(errVal, config.ErrInvalidConfig) {
		t.Fatalf("InvalidConfigError.Kind/Is failed")
	}
	rendered := errVal.Error() + " | " + fmt.Sprintf("%#v", errVal) + " | " + errVal.Unwrap().Error()
	for _, secret := range []string{"topsecret", "secret-token-99", "pw123"} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("InvalidConfigError leaked secret %q in %q", secret, rendered)
		}
	}
}
