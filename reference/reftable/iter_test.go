package reftable

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"hash/crc32"
	"strings"
	"testing"
)

func TestTableRoundTripAndMultiLevelIndexes(t *testing.T) {
	ctx := context.Background()

	// 1. Empty tables (header + footer only) for SHA-1 and SHA-256 (REQ-reftable-section-order).
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		emptyBytes, err := WriteTable(format, 5, 5, nil, nil, WriterOptions{})
		if err != nil {
			t.Fatalf("WriteTable empty(%s): %v", format, err)
		}
		tr, err := OpenTable(bytes.NewReader(emptyBytes), int64(len(emptyBytes)), format)
		if err != nil {
			t.Fatalf("OpenTable empty(%s): %v", format, err)
		}
		if !tr.Meta().IsEmpty() || tr.Meta().MinUpdateIndex != 5 || tr.Meta().MaxUpdateIndex != 5 {
			t.Fatalf("unexpected empty meta: %+v", tr.Meta())
		}
		if err := tr.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections empty: %v", err)
		}
	}

	// 2. Version 2 table carrying "sha1" hash ID must be accepted for SHA-1 format (REQ-reftable-versions-read).
	v2sha1 := make([]byte, HeaderSizeV2+FooterSizeV2)
	copy(v2sha1[0:4], "REFT")
	v2sha1[4] = 2
	binary.BigEndian.PutUint64(v2sha1[8:16], 1)
	binary.BigEndian.PutUint64(v2sha1[16:24], 1)
	copy(v2sha1[24:28], "sha1")
	copy(v2sha1[28:56], v2sha1[0:28])
	crc := crc32.ChecksumIEEE(v2sha1[28 : 28+FooterSizeV2-4])
	binary.BigEndian.PutUint32(v2sha1[len(v2sha1)-4:], crc)
	trV2SHA1, err := OpenTable(bytes.NewReader(v2sha1), int64(len(v2sha1)), object.SHA1)
	if err != nil || trV2SHA1.Meta().Version != 2 {
		t.Fatalf("OpenTable v2+sha1 = (%v, %v)", trV2SHA1, err)
	}

	// 3. Multi-level (>= 2 levels) 'r', 'o', and 'g' index trees + unaligned & zero-WriteObjectIndex modes.
	const numBranches = 500
	refs := make([]RefRecord, 0, numBranches+2)
	logs := make([]LogRecord, 0, numBranches)

	refs = append(refs, RefRecord{
		Name:        "HEAD",
		UpdateIndex: 1,
		Type:        RefTypeSymbolic,
		Target:      "refs/heads/b-0000",
	})
	for i := 0; i < numBranches; i++ {
		h := fmt.Sprintf("%040x", i+1)
		id := mustID(t, object.SHA1, h)
		name := fmt.Sprintf("refs/heads/b-%04d", i)
		rec := RefRecord{
			Name:        name,
			UpdateIndex: uint64(1 + (i % 10)),
			Type:        RefTypeDirect,
			ID:          id,
		}
		if i%50 == 0 {
			rec.Type = RefTypePeeled
			rec.PeeledID = mustID(t, object.SHA1, fmt.Sprintf("%040x", 10_000+i))
		}
		refs = append(refs, rec)
		logs = append(logs, LogRecord{
			Name:        name,
			UpdateIndex: uint64(1 + (i % 10)),
			Type:        LogTypeEntry,
			Entry: reflog.Entry{
				OldID:     mustNullID(t, object.SHA1),
				NewID:     id,
				Committer: testIdent(1_700_000_000+int64(i), 60),
				Message:   fmt.Sprintf("create branch %04d", i),
			},
		})
	}
	refs = append(refs, RefRecord{
		Name:        "refs/tags/deleted",
		UpdateIndex: 10,
		Type:        RefTypeDelete,
	})

	modes := []struct {
		name string
		opts WriterOptions
	}{
		{name: "aligned-multilevel", opts: WriterOptions{BlockSize: 200, RestartInterval: 2, WriteObjectIndex: true}},
		{name: "unaligned-indexed", opts: WriterOptions{Unaligned: true, RestartInterval: 3, WriteObjectIndex: true}},
		{name: "no-obj-index", opts: WriterOptions{BlockSize: 240}},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			data, err := WriteTable(object.SHA1, 1, 10, refs, logs, m.opts)
			if err != nil {
				t.Fatalf("WriteTable: %v", err)
			}
			tr, err := OpenTable(bytes.NewReader(data), int64(len(data)), object.SHA1)
			if err != nil {
				t.Fatalf("OpenTable: %v", err)
			}
			if err := tr.ValidateAllSections(ctx); err != nil {
				t.Fatalf("ValidateAllSections: %v", err)
			}
			if m.name == "aligned-multilevel" {
				meta := tr.Meta()
				if meta.RefIndexOffset == 0 || meta.ObjIndexOffset == 0 || meta.LogIndexOffset == 0 {
					t.Fatalf("expected ref, obj, and log indexes: %+v", meta)
				}
			}
			if m.name == "no-obj-index" && tr.Meta().HasObjs {
				t.Fatalf("expected zero WriteObjectIndex to omit 'o' section: %+v", tr.Meta())
			}

			// Verify exact lookups for all branches and boundary misses.
			for _, miss := range []string{"AAA", "refs/heads/b-0000a", "refs/zzz"} {
				if _, ok, err := tr.LookupRefRecord(ctx, miss); err != nil || ok {
					t.Fatalf("LookupRefRecord(%q) = (%v, %v), want miss", miss, ok, err)
				}
			}
			for i := 0; i < numBranches; i++ {
				name := fmt.Sprintf("refs/heads/b-%04d", i)
				rec, ok, err := tr.LookupRefRecord(ctx, name)
				if err != nil || !ok || rec.Name != name {
					t.Fatalf("LookupRefRecord(%q) = (%+v, %v, %v)", name, rec, ok, err)
				}
			}

			// Prefix scan hitting mid-tree leaf blocks.
			var pfxNames []string
			if err := tr.EachRefRecord(ctx, "refs/heads/b-025", func(r RefRecord) error {
				pfxNames = append(pfxNames, r.Name)
				return nil
			}); err != nil {
				t.Fatalf("EachRefRecord prefix: %v", err)
			}
			if len(pfxNames) != 10 {
				t.Fatalf("prefix count = %d, want 10", len(pfxNames))
			}

			// RefsForObject for both direct and peeled IDs.
			targetDirect := mustID(t, object.SHA1, fmt.Sprintf("%040x", 251))
			gotObj, err := tr.RefsForObject(ctx, targetDirect)
			if err != nil || len(gotObj) != 1 || gotObj[0].Name != "refs/heads/b-0250" {
				t.Fatalf("RefsForObject direct = (%v, %v)", gotObj, err)
			}
			targetPeeled := mustID(t, object.SHA1, fmt.Sprintf("%040x", 10_250))
			gotPeeled, err := tr.RefsForObject(ctx, targetPeeled)
			if err != nil || len(gotPeeled) != 1 || gotPeeled[0].Name != "refs/heads/b-0250" {
				t.Fatalf("RefsForObject peeled = (%v, %v)", gotPeeled, err)
			}

			// Exact & prefix log lookups across multi-level 'g' index.
			var exactLogs []LogRecord
			if err := tr.EachLogRecord(ctx, "refs/heads/b-0499", true, func(l LogRecord) error {
				exactLogs = append(exactLogs, l)
				return nil
			}); err != nil || len(exactLogs) != 1 || exactLogs[0].Entry.Message != "create branch 0499" {
				t.Fatalf("EachLogRecord exact = (%v, %v)", exactLogs, err)
			}
		})
	}

	// 4. Count-0 object index fallback (REQ-reftable-obj-zero) when position list exceeds small BlockSize.
	sharedID := mustID(t, object.SHA1, strings.Repeat("7", 40))
	var manyRefs []RefRecord
	for i := 0; i < 220; i++ {
		manyRefs = append(manyRefs, RefRecord{
			Name:        fmt.Sprintf("refs/heads/shared-%04d", i),
			UpdateIndex: 1,
			Type:        RefTypeDirect,
			ID:          sharedID,
		})
	}
	zeroObjData, err := WriteTable(object.SHA1, 1, 1, manyRefs, nil, WriterOptions{
		BlockSize:        140,
		RestartInterval:  2,
		WriteObjectIndex: true,
	})
	if err != nil {
		t.Fatalf("WriteTable count-0 obj fallback: %v", err)
	}
	trZero, err := OpenTable(bytes.NewReader(zeroObjData), int64(len(zeroObjData)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable count-0: %v", err)
	}
	if err := trZero.ValidateAllSections(ctx); err != nil {
		t.Fatalf("ValidateAllSections count-0: %v", err)
	}
	matches, err := trZero.RefsForObject(ctx, sharedID)
	if err != nil || len(matches) != 220 {
		t.Fatalf("RefsForObject count-0 = %d (%v), want 220", len(matches), err)
	}

	// 5. Incompressible log record widening header BlockSize (REQ-reftable-log-read-window, REQ-reftable-log-message).
	var pseudoRand strings.Builder
	state := uint32(0x9e3779b9)
	for i := 0; i < 6000; i++ {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		pseudoRand.WriteByte(byte('!' + (state % 90)))
	}
	longMsg := pseudoRand.String()
	for _, unaligned := range []bool{false, true} {
		opts := WriterOptions{Unaligned: unaligned}
		if !unaligned {
			opts.BlockSize = 256
		}
		logOnlyBytes, err := WriteTable(object.SHA1, 1, 2, nil, []LogRecord{
			{
				Name:        "HEAD",
				UpdateIndex: 2,
				Type:        LogTypeEntry,
				Entry: reflog.Entry{
					OldID:     mustNullID(t, object.SHA1),
					NewID:     sharedID,
					Committer: testIdent(1_700_000_001, 0),
					Message:   longMsg,
				},
			},
			{
				Name:        "HEAD",
				UpdateIndex: 1,
				Type:        LogTypeDelete,
			},
		}, opts)
		if err != nil {
			t.Fatalf("WriteTable log-only(unaligned=%v): %v", unaligned, err)
		}
		trLog, err := OpenTable(bytes.NewReader(logOnlyBytes), int64(len(logOnlyBytes)), object.SHA1)
		if err != nil {
			t.Fatalf("OpenTable log-only: %v", err)
		}
		if err := trLog.ValidateAllSections(ctx); err != nil {
			t.Fatalf("ValidateAllSections log-only: %v", err)
		}
		srLog, err := NewStackReader(object.SHA1, []StackTable{{Name: "1-2-3.ref", Reader: trLog}})
		if err != nil {
			t.Fatalf("NewStackReader log-only: %v", err)
		}
		gotHist, err := srLog.History(ctx, reference.MustNewName("HEAD"))
		if err != nil || len(gotHist) != 1 || gotHist[0].Message != longMsg {
			t.Fatalf("History longMsg round-trip failed (len=%d, err=%v)", len(gotHist), err)
		}
	}
}
