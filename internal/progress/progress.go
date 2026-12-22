package progress

import (
	"context"
	"database/sql"
	"fmt"
)

func MoveToLessonsInTx(ctx context.Context, tx *sql.Tx, vocabularyID, now int64) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE vocabulary
		SET status = 'unlearned', lesson_completed_at = NULL, updated_at = ?
		WHERE id = ?`, now, vocabularyID); err != nil {
		return fmt.Errorf("reset vocabulary status: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM srs_states WHERE vocabulary_id = ?", vocabularyID); err != nil {
		return fmt.Errorf("reset SRS state: %w", err)
	}
	return ResetLeechInTx(ctx, tx, vocabularyID, now)
}

func ResetLeechInTx(ctx context.Context, tx *sql.Tx, vocabularyID, now int64) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE leech_states
		SET failures_toward_leech = 0,
		    active = 0,
		    marked_at = NULL,
		    failures_since_mark = 0,
		    correct_streak = 0,
		    auto_suspended_at = NULL,
		    cleared_at = CASE WHEN ever_leech = 1 THEN ? ELSE cleared_at END,
		    reset_after_result_id = COALESCE((
		        SELECT MAX(rr.id)
		        FROM review_results rr
		        JOIN review_session_items rsi ON rsi.id = rr.session_item_id
		        WHERE rsi.vocabulary_id = ?
		    ), 0)
		WHERE vocabulary_id = ?`, now, vocabularyID, vocabularyID)
	if err != nil {
		return fmt.Errorf("reset leech state: %w", err)
	}
	return nil
}
