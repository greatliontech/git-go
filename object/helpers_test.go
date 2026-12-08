package object

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func assertInvalidObject(t *testing.T, err error, wantCheck, wantField, _ string) {
	t.Helper()
	var inv *InvalidObjectError
	if !errors.Is(err, ErrInvalidObject) || !errors.As(err, &inv) {
		t.Fatalf("got %v, want *InvalidObjectError", err)
	}
	if inv.Check != wantCheck || inv.Field != wantField {
		t.Fatalf("InvalidObjectError = %+v, want check=%q field=%q", inv, wantCheck, wantField)
	}
}

func assertMalformedObject(t *testing.T, err error, wantField string, wantOffset uint64) {
	t.Helper()
	var mal *MalformedObjectError
	if !errors.Is(err, ErrMalformedObject) || !errors.As(err, &mal) {
		t.Fatalf("got %v, want *MalformedObjectError", err)
	}
	if mal.Field != wantField || mal.Offset != wantOffset {
		t.Fatalf("MalformedObjectError = %+v, want field=%q offset=%d", mal, wantField, wantOffset)
	}
}

func assertMissingField(t *testing.T, err error, wantField string) {
	t.Helper()
	var mf *MissingFieldError
	if !errors.Is(err, ErrMissingField) || !errors.As(err, &mf) || mf.Field != wantField {
		t.Fatalf("got %v (%+v), want MissingFieldError{Field: %q}", err, mf, wantField)
	}
}

func putRawTestObject(t *testing.T, ctx context.Context, r *mapReader, kind Kind, content string) ID {
	t.Helper()
	id, err := HashObject(ctx, r.format, kind, int64(len(content)), strings.NewReader(content))
	if err != nil {
		t.Fatalf("HashObject: %v", err)
	}
	obj, err := NewLazyObject(id, kind, NewStringContent(content), r)
	if err != nil {
		t.Fatalf("NewLazyObject: %v", err)
	}
	r.objects[id] = obj
	return id
}

func writeRawTreeEntry(buf *bytes.Buffer, mode Mode, name string, id ID) {
	buf.WriteString(mode.OctalText())
	buf.WriteByte(' ')
	buf.WriteString(name)
	buf.WriteByte(0)
	buf.Write(id.RawBytes())
}
