package bisect_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestLogParseRoundTripAndInspection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-log", "REQ-bisect-outcomes")
	ctx := context.Background()

	env := newLinearBisectEnv(t, ctx, object.SHA1, 5)
	if _, err := pbisect.Log(ctx, env.target); !errors.Is(err, pbisect.ErrPrecondition) {
		t.Fatalf("expected ErrPrecondition when not bisecting, got %v", err)
	}

	sOpts := pbisect.DefaultStartOptions()
	sOpts.BadID = env.commits[4].ID()
	sOpts.GoodIDs = []object.ID{env.commits[0].ID()}
	sOpts.Pathspecs = []string{"val.txt"}
	if _, err := pbisect.Start(ctx, env.target, sOpts); err != nil {
		t.Fatalf("Start: %v", err)
	}

	logRes, err := pbisect.Log(ctx, env.target)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	if len(logRes.Raw) == 0 || len(logRes.Records) != 3 {
		t.Fatalf("Log = (%d bytes, %d records), want 2 initial + 1 start", len(logRes.Raw), len(logRes.Records))
	}
	if logRes.Records[0].Kind != revbisect.LogKindInitialCommit ||
		logRes.Records[1].Kind != revbisect.LogKindInitialCommit ||
		logRes.Records[2].Kind != revbisect.LogKindStart {
		t.Fatalf("unexpected initial record order: %+v", logRes.Records)
	}
	reformatted := revbisect.FormatLog(logRes.Records)
	if !bytes.Equal(reformatted, logRes.Raw) {
		t.Fatalf("FormatLog(ParseLog(raw)) mismatch:\ngot:\n%s\nwant:\n%s", reformatted, logRes.Raw)
	}
}

func TestFormatAndParseLogRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-log")

	rapid.Check(t, func(rt *rapid.T) {
		id1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
		id2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
		argWithQuote := rapid.StringMatching(`[a-z0-9 !'_/-]{1,16}`).Draw(rt, "arg")
		subj := rapid.StringMatching(`[a-zA-Z0-9]{1,12}`).Draw(rt, "subj")

		recs := []revbisect.LogRecord{
			{Kind: revbisect.LogKindInitialCommit, Term: "bad", CommitID: id2, Subject: subj},
			{Kind: revbisect.LogKindStart, Args: []string{"--no-checkout", "--", argWithQuote}},
			{Kind: revbisect.LogKindWaiting, Term: "bad", GoodTerm: "good", MissingGood: true},
			{Kind: revbisect.LogKindClassify, Term: "good", CommitID: id1, Operand: id1.String(), Subject: subj},
			{Kind: revbisect.LogKindFirstBad, Term: "bad", CommitID: id2, Subject: subj},
		}
		wire := revbisect.FormatLog(recs)
		decoded, err := pbisect.ParseLog(object.SHA1, wire)
		if err != nil {
			rt.Fatalf("ParseLog failed: %v\nwire:\n%s", err, wire)
		}
		if len(decoded) != len(recs) || !slices.Equal(decoded[1].Args, recs[1].Args) {
			rt.Fatalf("decoded = %+v, want %+v", decoded, recs)
		}
		if !bytes.Equal(revbisect.FormatLog(decoded), wire) {
			rt.Fatalf("wire round-trip mismatch")
		}
	})
}
