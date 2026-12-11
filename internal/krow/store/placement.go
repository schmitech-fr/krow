package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"krow/internal/krow/model"
)

// insertPlacement writes model.PlacementSpec into its three child tables (migration 0037).
//
// Called from insertChildren inside the definition's transaction: Update deletes the row and inserts
// it again, the cascade empties these tables, and this fills them from the new spec.
func insertPlacement(ctx context.Context, tx *sql.Tx, d model.Definition) error {
	p := d.Spec.Placement
	for i, l := range p.NodeSelector {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_node_selector (definition_id, key, ordinal, value) VALUES (?,?,?,?)`,
			d.UID, l.Key, i, l.Value); err != nil {
			return fmt.Errorf("insert node selector %s of %s/%s: %w", l.Key, d.Namespace, d.Name, err)
		}
	}
	for i, t := range p.Tolerations {
		var seconds any
		if t.TolerationSeconds != nil {
			seconds = *t.TolerationSeconds
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_toleration
			 (definition_id, ordinal, key, operator, value, effect, toleration_seconds)
			 VALUES (?,?,?,?,?,?,?)`,
			d.UID, i, t.Key, t.Operator, t.Value, t.Effect, seconds); err != nil {
			return fmt.Errorf("insert toleration %d of %s/%s: %w", i, d.Namespace, d.Name, err)
		}
	}
	for i, r := range p.NodeAffinity {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO definition_node_affinity (definition_id, ordinal, key, operator, "values")
			 VALUES (?,?,?,?,?)`,
			d.UID, i, r.Key, r.Operator, strings.Join(r.Values, "\n")); err != nil {
			return fmt.Errorf("insert node affinity %d of %s/%s: %w", i, d.Namespace, d.Name, err)
		}
	}
	return nil
}

// loadPlacement reads it back. Lists stay nil when a table holds no row, so a spec with no placement
// reads back exactly as it was written and hashes the same.
func (s *Store) loadPlacement(ctx context.Context, d *model.Definition) error {
	if _, err := s.queryRows(ctx,
		`SELECT key, value FROM definition_node_selector WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var l model.NodeLabel
			if err := rows.Scan(&l.Key, &l.Value); err != nil {
				return err
			}
			d.Spec.Placement.NodeSelector = append(d.Spec.Placement.NodeSelector, l)
			return nil
		}); err != nil {
		return fmt.Errorf("load node selector of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT key, operator, value, effect, toleration_seconds
		 FROM definition_toleration WHERE definition_id = ? ORDER BY ordinal`, d.UID,
		func(rows *sql.Rows) error {
			var t model.Toleration
			var seconds sql.NullInt64
			if err := rows.Scan(&t.Key, &t.Operator, &t.Value, &t.Effect, &seconds); err != nil {
				return err
			}
			if seconds.Valid {
				t.TolerationSeconds = new(seconds.Int64)
			}
			d.Spec.Placement.Tolerations = append(d.Spec.Placement.Tolerations, t)
			return nil
		}); err != nil {
		return fmt.Errorf("load tolerations of definition %s: %w", d.UID, err)
	}

	if _, err := s.queryRows(ctx,
		`SELECT key, operator, "values" FROM definition_node_affinity WHERE definition_id = ? ORDER BY ordinal`,
		d.UID,
		func(rows *sql.Rows) error {
			var r model.NodeSelectorRequirement
			var values string
			if err := rows.Scan(&r.Key, &r.Operator, &values); err != nil {
				return err
			}
			// Exists and DoesNotExist carry no value: nil, as written, not [""].
			if values != "" {
				r.Values = strings.Split(values, "\n")
			}
			d.Spec.Placement.NodeAffinity = append(d.Spec.Placement.NodeAffinity, r)
			return nil
		}); err != nil {
		return fmt.Errorf("load node affinity of definition %s: %w", d.UID, err)
	}
	return nil
}
