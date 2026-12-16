package nlmcleanup

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Read-only inspection of the docs nlm_notebooks points at: where each lives,
// whether it still exists or sits in the trash. GET only; no Drive write
// method is reachable from this file (Inspector has a single read method).

// FileInfo is Drive metadata for one file or folder.
type FileInfo struct {
	ID       string
	Name     string
	MimeType string
	Created  time.Time
	Modified time.Time
	Trashed  bool
	Parents  []string
}

// Inspector is the read-only Drive surface used by InspectPointers.
type Inspector interface {
	GetInfo(ctx context.Context, id string) (FileInfo, error)
}

// GetInfo fetches metadata (including parents) with one GET.
func (c *DriveClient) GetInfo(ctx context.Context, fileID string) (FileInfo, error) {
	u := driveFilesURL + "/" + url.PathEscape(fileID) + "?" + url.Values{"fields": {"id,name,mimeType,createdTime,modifiedTime,trashed,parents"}}.Encode()
	b, err := c.do(ctx, http.MethodGet, u, nil, "")
	if err != nil {
		return FileInfo{}, err
	}
	var f struct {
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		MimeType     string   `json:"mimeType"`
		CreatedTime  string   `json:"createdTime"`
		ModifiedTime string   `json:"modifiedTime"`
		Trashed      bool     `json:"trashed"`
		Parents      []string `json:"parents"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return FileInfo{}, fmt.Errorf("decode file info: %w", err)
	}
	created, _ := time.Parse(time.RFC3339, f.CreatedTime)
	modified, _ := time.Parse(time.RFC3339, f.ModifiedTime)
	return FileInfo{ID: f.ID, Name: f.Name, MimeType: f.MimeType, Created: created, Modified: modified, Trashed: f.Trashed, Parents: f.Parents}, nil
}

type limitedInspector struct {
	ins  Inspector
	wait func(context.Context) error
}

func (l limitedInspector) GetInfo(ctx context.Context, id string) (FileInfo, error) {
	if err := l.wait(ctx); err != nil {
		return FileInfo{}, err
	}
	return l.ins.GetInfo(ctx, id)
}

// RateLimitedInspector spaces GetInfo calls 1/rps apart.
func RateLimitedInspector(ins Inspector, rps float64) Inspector {
	return limitedInspector{ins: ins, wait: newLimiter(rps)}
}

// PointerRow is one nlm_notebooks row, reduced to what inspection needs.
type PointerRow struct {
	Kind     string
	ScopeID8 string
	DocID    string
}

// ListPointerRows reads scope_kind, the first 8 characters of scope_id and
// drive_doc_id from nlm_notebooks (no names, notebook ids or full scope ids).
func ListPointerRows(ctx context.Context, db *sql.DB) ([]PointerRow, error) {
	rows, err := db.QueryContext(ctx, `SELECT scope_kind, substr(scope_id, 1, 8), drive_doc_id FROM nlm_notebooks ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("list nlm_notebooks pointers: %w", err)
	}
	defer rows.Close()
	var out []PointerRow
	for rows.Next() {
		var r PointerRow
		if err := rows.Scan(&r.Kind, &r.ScopeID8, &r.DocID); err != nil {
			return nil, fmt.Errorf("scan pointer row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pointer rows: %w", err)
	}
	return out, nil
}

// Inspection statuses.
const (
	StatusOK       = "ok"
	StatusTrashed  = "trashed"
	StatusNotFound = "not_found"
	StatusFailed   = "error"
)

// InspectResult is one pointer's finding. DocID6 is the only part of the doc
// id kept; names are reduced to a shape.
type InspectResult struct {
	Kind           string
	ScopeID8       string
	DocID6         string
	Status         string
	NameShape      string
	ParentPath     string // folder names, e.g. "tenant/group"; ids are not kept
	InListedFolder bool
	Created        time.Time
	Modified       time.Time
}

var nameShapeRe = regexp.MustCompile(`^(user|group|agent|shared)(?:-([0-9A-Za-z]{8})(-.*)?)?$`)

// NameShape reduces a doc title to its pattern, never the display name.
func NameShape(name string) string {
	m := nameShapeRe.FindStringSubmatch(name)
	if m == nil {
		return "other"
	}
	switch {
	case m[2] == "":
		return m[1]
	case m[3] != "":
		return m[1] + "-<id8>-…"
	default:
		return m[1] + "-<id8>"
	}
}

func id6(id string) string {
	if len(id) > 6 {
		return id[:6]
	}
	return id
}

// InspectPointers looks each pointer's doc up (read-only). listedFolderID is
// the folder the cleanup listing covers, to say whether the doc is inside it.
func InspectPointers(ctx context.Context, ins Inspector, rows []PointerRow, listedFolderID string) []InspectResult {
	out := make([]InspectResult, 0, len(rows))
	for _, r := range rows {
		res := InspectResult{Kind: r.Kind, ScopeID8: r.ScopeID8, DocID6: id6(r.DocID)}
		fi, err := ins.GetInfo(ctx, r.DocID)
		switch {
		case IsNotFound(err):
			res.Status = StatusNotFound
			out = append(out, res)
			continue
		case err != nil:
			res.Status = StatusFailed
			out = append(out, res)
			continue
		}
		res.Status = StatusOK
		if fi.Trashed {
			res.Status = StatusTrashed
		}
		res.NameShape = NameShape(fi.Name)
		res.Created, res.Modified = fi.Created, fi.Modified
		for _, p := range fi.Parents {
			if p == listedFolderID {
				res.InListedFolder = true
			}
		}
		if len(fi.Parents) > 0 {
			res.ParentPath = folderPath(ctx, ins, fi.Parents[0], listedFolderID)
		}
		out = append(out, res)
	}
	return out
}

// folderPath names the parent folder, plus its own parent when the parent is
// not the listed folder ("grandparent/parent").
func folderPath(ctx context.Context, ins Inspector, parentID, listedFolderID string) string {
	p, err := ins.GetInfo(ctx, parentID)
	if err != nil {
		return "?"
	}
	if parentID == listedFolderID || len(p.Parents) == 0 {
		return p.Name
	}
	g, err := ins.GetInfo(ctx, p.Parents[0])
	if err != nil {
		return "?/" + p.Name
	}
	return g.Name + "/" + p.Name
}

// FormatInspect renders the findings (no full ids, no display names).
func FormatInspect(res []InspectResult) string {
	var b strings.Builder
	b.WriteString("kind | scope id8 | doc id6 | status | in listed user folder | parent folder | title shape | created | modified\n")
	counts := map[string]int{}
	for _, r := range res {
		counts[r.Status]++
		fmt.Fprintf(&b, "%s | %s | %s | %s | %v | %s | %s | %s | %s\n", r.Kind, r.ScopeID8, r.DocID6, r.Status, r.InListedFolder, r.ParentPath, r.NameShape, fmtTS(r.Created), fmtTS(r.Modified))
	}
	fmt.Fprintf(&b, "total %d | ok %d | trashed %d | not_found %d | error %d\n", len(res), counts[StatusOK], counts[StatusTrashed], counts[StatusNotFound], counts[StatusFailed])
	return b.String()
}

func fmtTS(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02T15:04Z")
}
