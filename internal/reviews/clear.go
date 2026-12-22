package reviews

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/tomasmik/goi/internal/progress"
	"github.com/tomasmik/goi/internal/sqlvalue"
	"github.com/tomasmik/goi/internal/srs"
	"github.com/tomasmik/goi/internal/usererror"
)

func (s *Store) ClearMode(ctx context.Context) (bool, error) {
	preferences, err := s.reviewPreferences(ctx)
	return preferences.clearMode, err
}

func (s *Store) SetClearMode(ctx context.Context, enabled bool) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin clear mode change: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE user_settings SET clear_mode = ?
		WHERE id = 1 AND clear_mode <> ?`, sqlvalue.BoolInt(enabled), sqlvalue.BoolInt(enabled))
	if err != nil {
		return fmt.Errorf("update clear mode: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("check clear mode change: %w", err)
	} else if changed == 0 {
		return nil
	}
	if err := abandonNormalSessionTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit clear mode change: %w", err)
	}
	return nil
}

func abandonNormalSessionTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE review_sessions SET status = 'abandoned'
		WHERE kind = 'normal' AND status IN ('active', 'paused')`); err != nil {
		return fmt.Errorf("end active review session: %w", err)
	}
	return nil
}

func (s *Store) MoveFailedToLessons(ctx context.Context, sessionID, promptID int64) error {
	return s.resolveFailed(ctx, sessionID, promptID, func(tx *sql.Tx, failed failedItem, now time.Time) error {
		return progress.MoveToLessonsInTx(ctx, tx, failed.vocabularyID, now.Unix())
	})
}

func (s *Store) ResetFailed(ctx context.Context, sessionID, promptID int64) error {
	return s.resolveFailed(ctx, sessionID, promptID, func(tx *sql.Tx, failed failedItem, now time.Time) error {
		dueAt := srs.DueAt(srs.StageNew, now).Unix()
		if _, err := tx.ExecContext(ctx, `
			UPDATE srs_states SET stage = ?, due_at = ? WHERE vocabulary_id = ?`,
			srs.StageNew, dueAt, failed.vocabularyID); err != nil {
			return fmt.Errorf("reset failed word: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE review_results SET stage_after = ?, due_after = ? WHERE session_item_id = ?`,
			srs.StageNew, dueAt, failed.id); err != nil {
			return fmt.Errorf("record reset result: %w", err)
		}
		return nil
	})
}

func (s *Store) resolveFailed(ctx context.Context, sessionID, promptID int64, resolve func(*sql.Tx, failedItem, time.Time) error) error {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin failed word choice: %w", err)
	}
	defer tx.Rollback()
	failed, err := completeFailedItemTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	var awaitingChoice bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM review_prompts rp
			JOIN review_sessions rs ON rs.id = ?
			WHERE rp.id = ? AND rp.session_item_id = ? AND rp.status = 'failed' AND rs.clear_mode = 1
		)`, sessionID, promptID, failed.id).Scan(&awaitingChoice); err != nil {
		return fmt.Errorf("check failed word choice: %w", err)
	}
	if !awaitingChoice {
		return stateError("this word is no longer waiting for a choice")
	}
	if err := resolve(tx, failed, now); err != nil {
		return err
	}
	if err := s.promoteNextTx(ctx, tx, sessionID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit failed word choice: %w", err)
	}
	return nil
}

func (s *Store) SpreadDue(ctx context.Context, days int) (int, error) {
	if days != 7 && days != 14 && days != 30 {
		return 0, usererror.Error("choose 7, 14, or 30 days")
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin spreading reviews: %w", err)
	}
	defer tx.Rollback()
	ids, err := sqlvalue.QueryColumn[int64](ctx, tx, `
		SELECT ss.vocabulary_id
		FROM srs_states ss
		JOIN vocabulary v ON v.id = ss.vocabulary_id
		WHERE v.status = 'active' AND ss.suspended_at IS NULL AND ss.due_at <= ?
		ORDER BY ss.stage, ss.due_at, ss.vocabulary_id`, now.Unix())
	if err != nil {
		return 0, fmt.Errorf("find due reviews to spread: %w", err)
	}
	if err := abandonNormalSessionTx(ctx, tx); err != nil {
		return 0, err
	}
	for index, id := range ids {
		day := index * days / len(ids)
		if day == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, "UPDATE srs_states SET due_at = ? WHERE vocabulary_id = ?", now.AddDate(0, 0, day).Unix(), id); err != nil {
			return 0, fmt.Errorf("spread review: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit spread reviews: %w", err)
	}
	return len(ids), nil
}
