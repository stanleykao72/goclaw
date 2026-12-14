package nlmcleanup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// DBPointers implements Pointers against nlm_notebooks (all tenants).
type DBPointers struct{ DB *sql.DB }

// Referenced reports whether any row points at driveDocID. A query error is
// returned, never treated as "not referenced".
func (p DBPointers) Referenced(ctx context.Context, driveDocID string) (bool, error) {
	if driveDocID == "" {
		return false, nil
	}
	// One parameterized lookup per call; $1 is the pgx placeholder and is also
	// bound positionally by the sqlite test driver.
	var one int
	err := p.DB.QueryRowContext(ctx, `SELECT 1 FROM nlm_notebooks WHERE drive_doc_id = $1 LIMIT 1`, driveDocID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check nlm_notebooks pointer: %w", err)
	}
	return true, nil
}

// UserPointerCount returns how many user-kind pointers nlm_notebooks holds
// (all tenants). Only a count is read.
func (p DBPointers) UserPointerCount(ctx context.Context) (int, error) {
	var n int
	if err := p.DB.QueryRowContext(ctx, `SELECT count(*) FROM nlm_notebooks WHERE scope_kind = 'user'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count user pointers: %w", err)
	}
	return n, nil
}

// All returns every referenced drive_doc_id (see LoadExclusions).
func (p DBPointers) All(ctx context.Context) (map[string]struct{}, error) {
	return LoadExclusions(ctx, p.DB)
}

// LoadExclusions returns every drive_doc_id still referenced by nlm_notebooks.
// It SELECTs only that one column (no scope ids, names or notebook ids are
// read), across all tenants, so a doc referenced by any pointer is protected.
// Any query error is returned — callers must never fall back to an empty set.
func LoadExclusions(ctx context.Context, db *sql.DB) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, `SELECT drive_doc_id FROM nlm_notebooks`)
	if err != nil {
		return nil, fmt.Errorf("load nlm_notebooks drive_doc_id: %w", err)
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan drive_doc_id: %w", err)
		}
		if id.Valid && id.String != "" {
			out[id.String] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate drive_doc_id: %w", err)
	}
	return out, nil
}
