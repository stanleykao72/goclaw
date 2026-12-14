package nlmcleanup

import (
	"context"
	"database/sql"
	"fmt"
)

// DBPointers implements Pointers against nlm_notebooks (all tenants).
type DBPointers struct{ DB *sql.DB }

// Referenced reports whether any row points at driveDocID. A query error is
// returned, never treated as "not referenced".
func (p DBPointers) Referenced(ctx context.Context, driveDocID string) (bool, error) {
	// nlm_notebooks holds one row per scope (hundreds), so re-reading the single
	// column is cheap and keeps the SQL driver-neutral (no placeholder syntax).
	all, err := p.All(ctx)
	if err != nil {
		return false, err
	}
	_, ok := all[driveDocID]
	return ok, nil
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
