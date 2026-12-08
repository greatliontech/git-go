package files_test

import (
	"github.com/greatliontech/git-go/object"
	"strings"
	"testing"
)

func hexID(t testing.TB, format object.Format, ch byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}
