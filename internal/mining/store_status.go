package mining

import (
	"context"
	"fmt"
	"time"

	"github.com/tomasmik/goi/internal/media"
	"github.com/tomasmik/goi/internal/sqlvalue"
)

func (s *Store) BulkTransition(ctx context.Context, ids []int64, from, to Status) error {
	unique, err := validatedCaptureIDs(ids)
	if err != nil {
		return err
	}
	if !validStatus(from) || !validStatus(to) {
		return validationError("bulk capture action is invalid")
	}
	args := []any{to, from}
	for _, id := range unique {
		args = append(args, id)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE mining_captures
		SET status = ?, revision = revision + 1, vocabulary_id = NULL
		WHERE status = ? AND id IN (`+sqlvalue.Placeholders(len(unique))+")", args...)
	if err != nil {
		return fmt.Errorf("update selected captures: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check selected captures: %w", err)
	}
	if affected != int64(len(unique)) {
		return validationError("some selected captures changed; reload and try again")
	}
	return nil
}

func validatedCaptureIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, validationError("select at least one capture")
	}
	if len(ids) > maximumCapturePageSize {
		return nil, validationError("select at most 100 captures")
	}
	seen := make(map[int64]struct{}, len(ids))
	unique := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, validationError("capture selection is invalid")
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique, nil
}

func (s *Store) Discard(ctx context.Context, id, expectedRevision int64) error {
	return s.transition(ctx, id, expectedRevision, StatusPending, StatusDiscarded)
}

func (s *Store) Restore(ctx context.Context, id, expectedRevision int64) error {
	return s.transition(ctx, id, expectedRevision, StatusDiscarded, StatusPending)
}

func (s *Store) Delete(ctx context.Context, id, expectedRevision int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin mining capture deletion: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO mining_capture_tombstones (capture_nonce, deleted_at)
		SELECT capture_nonce, ?
		FROM mining_captures
		WHERE id = ? AND revision = ?`, time.Now().UTC().Unix(), id, expectedRevision)
	if err != nil {
		return fmt.Errorf("remember deleted mining capture: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deleted mining capture receipt: %w", err)
	}
	if affected != 1 {
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM mining_captures WHERE id = ?`, id).Scan(&revision); err != nil {
			return err
		}
		return ErrRevisionConflict
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mining_captures WHERE id = ? AND revision = ?`, id, expectedRevision); err != nil {
		return fmt.Errorf("delete mining capture: %w", err)
	}
	if err := media.CollectUnusedInTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mining capture deletion: %w", err)
	}
	return nil
}

func (s *Store) transition(ctx context.Context, id, expectedRevision int64, from, to Status) error {
	query := `
		UPDATE mining_captures
		SET status = ?, revision = revision + 1, vocabulary_id = NULL
		WHERE id = ? AND status = ? AND revision = ?`
	result, err := s.db.ExecContext(ctx, query, to, id, from, expectedRevision)
	if err != nil {
		return fmt.Errorf("transition mining capture to %s: %w", to, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check mining transition to %s: %w", to, err)
	}
	if affected == 1 {
		return nil
	}
	var revision int64
	var status Status
	if err := s.db.QueryRowContext(ctx, `SELECT revision, status FROM mining_captures WHERE id = ?`, id).Scan(&revision, &status); err != nil {
		return err
	}
	if revision != expectedRevision {
		return ErrRevisionConflict
	}
	return ErrInvalidTransition
}
