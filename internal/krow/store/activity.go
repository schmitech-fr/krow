package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"krow/internal/krow/model"
	"krow/internal/ulid"
)

// RecordActivity appends one entry to the Activity Stream.
func (s *Store) RecordActivity(ctx context.Context, a model.Activity) error {
	if a.At.IsZero() {
		a.At = s.now()
	}
	a.ID = ulid.New(a.At)
	_, err := s.db.ExecContext(ctx, `INSERT INTO activity (id, at, actor, action, kind, object, path, status)
		VALUES (?,?,?,?,?,?,?,?)`, a.ID, a.At.UnixMilli(), a.Actor, a.Action, a.Kind, a.Object, a.Path, a.Status)
	if err != nil {
		return fmt.Errorf("record activity %s: %w", a.Action, err)
	}
	return nil
}

// PruneActivity deletes the Activity Stream entries recorded before the cutoff and reports how many
// (audit PERF-7: every launch writes a row, and nothing removed one). One statement over the time
// index; the entries are history, so deleting old ones changes nothing a job depends on.
func (s *Store) PruneActivity(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM activity WHERE at < ?`, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("prune activity before %s: %w", before.Format(time.RFC3339), err)
	}
	return res.RowsAffected()
}

// ListActivity returns the stream newest first, a page at a time; the next cursor is the last ID
// returned when the page is full.
func (s *Store) ListActivity(ctx context.Context, q model.ActivityQuery) ([]model.Activity, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var where []string
	var args []any
	if q.Actor != "" {
		where = append(where, "actor = ?")
		args = append(args, q.Actor)
	}
	if q.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, q.Kind)
	}
	if q.Cursor != "" {
		where = append(where, "id < ?")
		args = append(args, q.Cursor)
	}
	sql := `SELECT id, at, actor, action, kind, object, path, status FROM activity`
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, "", fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()
	var out []model.Activity
	for rows.Next() {
		var a model.Activity
		var at int64
		if err := rows.Scan(&a.ID, &at, &a.Actor, &a.Action, &a.Kind, &a.Object, &a.Path, &a.Status); err != nil {
			return nil, "", fmt.Errorf("scan activity: %w", err)
		}
		a.At = time.UnixMilli(at).UTC()
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list activity: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[limit-1].ID
	}
	return out, next, nil
}
