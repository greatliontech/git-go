package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type sqlStoreKey struct {
	db     *sql.DB
	repoID string
}

// SQLRefStore implements reference.Store over a SQLite table using binary
// byte-order collation and delegates batch CAS, symbolic-reference, and
// prefix-conflict planning to reference.PlanBatch.
//
// Callers sharing a SQLite *sql.DB across concurrent writers should serialize
// connection access with db.SetMaxOpenConns(1) (or configure busy_timeout /
// immediate write transactions) so SQLite read-to-write transaction upgrades in
// Update do not contend with SQLITE_BUSY.
type SQLRefStore struct {
	db        *sql.DB
	repoID    string
	format    object.Format
	validator reference.Validator
}

// newSQLRefStore initializes the git_refs schema on db (configured by the
// caller, typically with db.SetMaxOpenConns(1) for SQLite) and returns a
// repository-scoped *SQLRefStore.
func newSQLRefStore(ctx context.Context, db *sql.DB, repoID string, format object.Format) (*SQLRefStore, error) {
	// COLLATE BINARY ensures SQLite range scans follow exact byte order,
	// matching Git reference iteration semantics across ASCII punctuation and case.
	const schema = `CREATE TABLE IF NOT EXISTS git_refs (
		repo_id TEXT NOT NULL,
		name    TEXT NOT NULL COLLATE BINARY,
		is_sym  INTEGER NOT NULL,
		target  TEXT NOT NULL,
		PRIMARY KEY (repo_id, name)
	);`
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	return &SQLRefStore{
		db:     db,
		repoID: repoID,
		format: format,
	}, nil
}

func (s *SQLRefStore) Format() object.Format { return s.format }

// StoreIdentity uniquely identifies this logical store by (database handle, repoID)
// so higher-level code can detect when two reference stores alias the same table slice.
func (s *SQLRefStore) StoreIdentity() reference.StoreID {
	return reference.StoreIDFrom(sqlStoreKey{db: s.db, repoID: s.repoID})
}

func (s *SQLRefStore) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:  reference.AtomicWholeStore,
		ScanSnapshot: true,
	}
}

func (s *SQLRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, s.validator); err != nil {
		return reference.Value{}, err
	}
	var isSym bool
	var target string
	err := s.db.QueryRowContext(ctx,
		`SELECT is_sym, target FROM git_refs WHERE repo_id = ? AND name = ?`,
		s.repoID, name.String(),
	).Scan(&isSym, &target)
	if errors.Is(err, sql.ErrNoRows) {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	if err != nil {
		if ctx.Err() != nil {
			return reference.Value{}, ctx.Err()
		}
		return reference.Value{}, &reference.StorageFailureError{Path: name.String(), Op: "lookup", Err: err}
	}
	return decodeSQLValue(s.format, name.String(), isSym, target)
}

func (s *SQLRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if ctx == nil {
		panic("nil context.Context in SQLRefStore.Each")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, is_sym, target FROM git_refs
		 WHERE repo_id = ? AND name >= ?
		 ORDER BY name COLLATE BINARY ASC`,
		s.repoID, prefix,
	)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &reference.StorageFailureError{Path: prefix, Op: "scan", Err: err}
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var rawName, target string
		var isSym bool
		if err := rows.Scan(&rawName, &isSym, &target); err != nil {
			return &reference.StorageFailureError{Path: prefix, Op: "scan-row", Err: err}
		}
		if !strings.HasPrefix(rawName, prefix) {
			break
		}
		validName, nErr := reference.NewName(rawName)
		val, vErr := decodeSQLValue(s.format, rawName, isSym, target)
		if nErr != nil || vErr != nil {
			if err := fn(reference.Ref{Name: rawName, Broken: true}); err != nil {
				return err
			}
			continue
		}
		if !reference.IncludeInScan(s.validator, rawName) {
			continue
		}
		if err := fn(reference.Ref{Name: rawName, ValidName: validName, Value: val}); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &reference.StorageFailureError{Path: prefix, Op: "scan", Err: err}
	}
	return nil
}

func (s *SQLRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if ctx == nil {
		panic("nil context.Context in SQLRefStore.Update")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		if ctx.Err() != nil {
			return reference.BatchResult{}, ctx.Err()
		}
		return reference.BatchResult{}, &reference.StorageFailureError{Op: "begin", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT name, is_sym, target FROM git_refs WHERE repo_id = ?`, s.repoID)
	if err != nil {
		if ctx.Err() != nil {
			return reference.BatchResult{}, ctx.Err()
		}
		return reference.BatchResult{}, &reference.StorageFailureError{Op: "snapshot", Err: err}
	}
	existing := make(map[string]reference.SnapshotEntry)
	for rows.Next() {
		var rawName, target string
		var isSym bool
		if err := rows.Scan(&rawName, &isSym, &target); err != nil {
			_ = rows.Close()
			return reference.BatchResult{}, &reference.StorageFailureError{Op: "snapshot-row", Err: err}
		}
		val, vErr := decodeSQLValue(s.format, rawName, isSym, target)
		existing[rawName] = reference.SnapshotEntry{Value: val, Broken: vErr != nil}
	}
	rErr := rows.Err()
	_ = rows.Close()
	if rErr != nil {
		if ctx.Err() != nil {
			return reference.BatchResult{}, ctx.Err()
		}
		return reference.BatchResult{}, &reference.StorageFailureError{Op: "snapshot", Err: rErr}
	}

	// Delegate CAS expectation checks, symref dereferencing, and directory/file
	// prefix-conflict validation to reference.PlanBatch so custom backends inherit
	// the exact same transaction rules as built-in stores.
	planned, err := reference.PlanBatch(ctx, s.format, s.Properties(), existing, batch, s.validator)
	if err != nil {
		return reference.BatchResult{}, err
	}

	for _, eff := range planned.Effects {
		if eff.Unchanged {
			continue
		}
		if eff.Deleted {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM git_refs WHERE repo_id = ? AND name = ?`,
				s.repoID, eff.Target.String(),
			); err != nil {
				return reference.BatchResult{}, &reference.StorageFailureError{Path: eff.Target.String(), Op: "delete", Err: err}
			}
			continue
		}
		isSym := eff.Value.IsSymbolic()
		target := eff.Value.TargetID().String()
		if isSym {
			target = eff.Value.Target().String()
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO git_refs (repo_id, name, is_sym, target) VALUES (?, ?, ?, ?)
			 ON CONFLICT (repo_id, name) DO UPDATE SET is_sym = excluded.is_sym, target = excluded.target`,
			s.repoID, eff.Target.String(), isSym, target,
		); err != nil {
			return reference.BatchResult{}, &reference.StorageFailureError{Path: eff.Target.String(), Op: "upsert", Err: err}
		}
	}

	if err := tx.Commit(); err != nil {
		return reference.BatchResult{}, &reference.OutcomeUnknownError{Subject: s.repoID, Cause: err}
	}
	return reference.BatchResult{
		Profile:  planned.Profile,
		Outcomes: planned.Outcomes,
		Effects:  planned.Effects,
	}, nil
}

func decodeSQLValue(format object.Format, loc string, isSym bool, raw string) (reference.Value, error) {
	if isSym {
		t, err := reference.NewName(raw)
		if err != nil {
			return reference.Value{}, &reference.CorruptError{Location: loc, Detail: err.Error()}
		}
		return reference.NewSymbolic(t)
	}
	id, err := object.ParseID(format, raw)
	if err != nil {
		return reference.Value{}, &reference.CorruptError{Location: loc, Detail: err.Error()}
	}
	return reference.NewDirect(id)
}
