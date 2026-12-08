package loose

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
)

func TestInvalidOptionsError(t *testing.T) {
	t.Parallel()
	var dst bytes.Buffer
	err := EncodeStream(context.Background(), &dst, object.KindBlob, 1, strings.NewReader("a"), -99)
	if !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("EncodeStream(level=-99) = %v, want ErrInvalidOptions", err)
	}
	var optErr *InvalidOptionsError
	if !errors.As(err, &optErr) || optErr.Field != "compression" || optErr.Value != "-99" || optErr.Error() == "" {
		t.Fatalf("unexpected InvalidOptionsError: %+v (%v)", optErr, err)
	}
}
