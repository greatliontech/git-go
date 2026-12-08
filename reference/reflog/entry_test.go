package reflog_test

import (
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"testing"
)

func TestValidateEntryAndEffectiveSymrefMessage(t *testing.T) {
	t.Parallel()
	idA := mustID(t, object.SHA1, 'a')
	idB := mustID(t, object.SHA1, 'b')
	name := reference.MustNewName("refs/heads/main")
	ident := object.Identity{
		Name:  "Tester",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
	e := reflog.Entry{OldID: idA, NewID: idB, Committer: ident, Message: "commit: init"}
	if err := reflog.ValidateEntry(object.SHA1, name, e, 4096); err != nil {
		t.Fatalf("ValidateEntry(valid): %v", err)
	}
	bad := e
	bad.Message = "bad\nmessage"
	if err := reflog.ValidateEntry(object.SHA1, name, bad, 4096); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("ValidateEntry(newline) = %v, want ErrInvalidHistoryEntry", err)
	}
	in := reflog.Input{Committer: ident, Message: "msg"}
	if msg, overridden := reflog.EffectiveSymrefMessage(in); msg != "msg" || overridden {
		t.Fatalf("EffectiveSymrefMessage(default) = (%q, %v), want (\"msg\", false)", msg, overridden)
	}
	inOverride := reflog.Input{Committer: ident, Message: "msg", SymrefMessage: opt.Of("sym")}
	if msg, overridden := reflog.EffectiveSymrefMessage(inOverride); msg != "sym" || !overridden {
		t.Fatalf("EffectiveSymrefMessage(override) = (%q, %v), want (\"sym\", true)", msg, overridden)
	}
}
