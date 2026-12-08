package reftable

import (
	"bytes"
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"strings"
	"testing"
)

func TestFirstRecordNonZeroPrefixRejected(t *testing.T) {
	ctx := context.Background()
	validID := mustID(t, object.SHA1, strings.Repeat("a", 40))

	tblBytes, err := WriteTable(object.SHA1, 1, 1, []RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: RefTypeDirect, ID: validID},
	}, nil, WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable: %v", err)
	}
	corruptBytes := bytes.Clone(tblBytes)
	corruptBytes[28] = 0x05 // nonzero prefixLen at first record of block 0 while header/footer CRC stay intact
	trCorrupt, err := OpenTable(bytes.NewReader(corruptBytes), int64(len(corruptBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable corrupt body: %v", err)
	}
	if err := trCorrupt.ValidateAllSections(ctx); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("ValidateAllSections nonzero first prefix = %v, want ErrCorrupt", err)
	}
	if _, _, err := trCorrupt.LookupRefRecord(ctx, "HEAD"); !errors.Is(err, reference.ErrCorrupt) {
		t.Fatalf("LookupRefRecord nonzero first prefix = %v, want ErrCorrupt", err)
	}
}
