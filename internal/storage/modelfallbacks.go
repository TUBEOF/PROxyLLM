package storage

import (
	"context"
	"fmt"
)

// ModelFallback is one source model's ordered fallback list: the models a
// request for Source may be retried on, in the operator's order.
type ModelFallback struct {
	Source  string
	Targets []string
}

// PutModelFallbacks atomically replaces source's ordered target list. An
// empty (or nil) list deletes the source's rows — explicitly no fallbacks,
// never "keep the previous list".
func (s *Store) PutModelFallbacks(ctx context.Context, source string, targets []string) error {
	if source == "" {
		return fmt.Errorf("storage: model fallback list without source: %w", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM model_fallbacks WHERE source_model_id = $1`, source); err != nil {
		return err
	}
	for i, target := range targets {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO model_fallbacks (source_model_id, position, target_model_id)
			VALUES ($1, $2, $3)`, source, i, target); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetModelFallbacks loads source's ordered target list. A source with no
// saved list reads as empty, not as an error.
func (s *Store) GetModelFallbacks(ctx context.Context, source string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT target_model_id FROM model_fallbacks
		WHERE source_model_id = $1 ORDER BY position ASC`, source)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return nil, err
		}
		out = append(out, target)
	}
	return out, rows.Err()
}

// ListModelFallbacks returns every saved list, ordered by source and by the
// operator's target order (the console's read).
func (s *Store) ListModelFallbacks(ctx context.Context) ([]ModelFallback, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT source_model_id, target_model_id FROM model_fallbacks
		ORDER BY source_model_id ASC, position ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ModelFallback
	for rows.Next() {
		var source, target string
		if err := rows.Scan(&source, &target); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Source != source {
			out = append(out, ModelFallback{Source: source})
		}
		out[len(out)-1].Targets = append(out[len(out)-1].Targets, target)
	}
	return out, rows.Err()
}
