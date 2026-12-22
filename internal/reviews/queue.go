package reviews

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/tomasmik/goi/internal/sqlvalue"
	"github.com/tomasmik/goi/internal/srs"
)

type failedItem struct {
	id           int64
	vocabularyID int64
	position     int
}

func completeFailedItemTx(ctx context.Context, tx *sql.Tx, sessionID int64) (failedItem, error) {
	var failed failedItem
	err := tx.QueryRowContext(ctx, `
		SELECT rsi.id, rsi.vocabulary_id, rsi.position
		FROM review_session_items rsi
		JOIN review_sessions rs ON rs.id = rsi.session_id
		WHERE rsi.session_id = ? AND rsi.status = 'failed' AND rs.status = 'active'
		ORDER BY rsi.position DESC
		LIMIT 1`, sessionID).Scan(&failed.id, &failed.vocabularyID, &failed.position)
	if errors.Is(err, sql.ErrNoRows) {
		return failedItem{}, stateError("review session has no failed item ready to continue")
	}
	if err != nil {
		return failedItem{}, fmt.Errorf("load failed review item: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE review_session_items SET status = 'completed' WHERE id = ?", failed.id); err != nil {
		return failedItem{}, fmt.Errorf("complete failed review item: %w", err)
	}
	return failed, nil
}

func (s *Store) Continue(ctx context.Context, sessionID int64) error {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin review continuation: %w", err)
	}
	defer tx.Rollback()
	failed, err := completeFailedItemTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	var maximumPosition int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), -1) FROM review_session_items WHERE session_id = ?`, sessionID).Scan(&maximumPosition); err != nil {
		return fmt.Errorf("find review queue end: %w", err)
	}
	target := max(min(failed.position+5, maximumPosition+1), failed.position+1)
	if err := makeQueueRoomTx(ctx, tx, sessionID, target); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO review_session_items (session_id, vocabulary_id, position, srs_applied, status)
		VALUES (?, ?, ?, 0, 'pending')`, sessionID, failed.vocabularyID, target)
	if err != nil {
		return fmt.Errorf("insert review reinforcement: %w", err)
	}
	reinforcementID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("get reinforcement ID: %w", err)
	}
	if err := cloneReviewPromptsTx(ctx, tx, failed.id, reinforcementID, false); err != nil {
		return err
	}
	if err := s.promoteNextTx(ctx, tx, sessionID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit review continuation: %w", err)
	}
	return nil
}

func cloneReviewPromptsTx(ctx context.Context, tx *sql.Tx, sourceItemID, targetItemID int64, firstCurrent bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT prompt_type, position
		FROM review_prompts
		WHERE session_item_id = ?
		ORDER BY position`, sourceItemID)
	if err != nil {
		return fmt.Errorf("load review prompts to clone: %w", err)
	}
	defer rows.Close()
	type clonedPrompt struct {
		promptType string
		position   int
	}
	prompts := make([]clonedPrompt, 0, 2)
	for rows.Next() {
		var prompt clonedPrompt
		if err := rows.Scan(&prompt.promptType, &prompt.position); err != nil {
			return fmt.Errorf("scan review prompt to clone: %w", err)
		}
		prompts = append(prompts, prompt)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate review prompts to clone: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close review prompts to clone: %w", err)
	}
	if len(prompts) == 0 {
		return errors.New("review item has no prompts to clone")
	}

	sessionID, err := sessionIDForItemTx(ctx, tx, targetItemID)
	if err != nil {
		return err
	}
	target, err := promptQueueInsertionPointTx(ctx, tx, sessionID, firstCurrent)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE review_prompts
		SET queue_position = queue_position + ?
		WHERE session_item_id IN (SELECT id FROM review_session_items WHERE session_id = ?)
		  AND queue_position >= ?`, len(prompts), sessionID, target); err != nil {
		return fmt.Errorf("make room in review card queue: %w", err)
	}
	for index, prompt := range prompts {
		status := "pending"
		if firstCurrent && index == 0 {
			status = "current"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO review_prompts (session_item_id, prompt_type, position, status, queue_position)
			VALUES (?, ?, ?, ?, ?)`, targetItemID, prompt.promptType, prompt.position, status, target+index); err != nil {
			return fmt.Errorf("clone review prompt: %w", err)
		}
	}
	return nil
}

func sessionIDForItemTx(ctx context.Context, tx *sql.Tx, itemID int64) (int64, error) {
	var sessionID int64
	if err := tx.QueryRowContext(ctx, "SELECT session_id FROM review_session_items WHERE id = ?", itemID).Scan(&sessionID); err != nil {
		return 0, fmt.Errorf("load review session for item: %w", err)
	}
	return sessionID, nil
}

func promptQueueInsertionPointTx(ctx context.Context, tx *sql.Tx, sessionID int64, first bool) (int, error) {
	offset := 5
	if first {
		offset = 0
	}
	var target int
	err := tx.QueryRowContext(ctx, `
		SELECT rp.queue_position
		FROM review_prompts rp
		JOIN review_session_items rsi ON rsi.id = rp.session_item_id
		WHERE rsi.session_id = ? AND rsi.status IN ('pending', 'current') AND rp.status IN ('pending', 'current')
		ORDER BY rp.queue_position, rp.id
		LIMIT 1 OFFSET ?`, sessionID, offset).Scan(&target)
	if err == nil {
		return target, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("find review card queue position: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(rp.queue_position) + 1, 0)
		FROM review_prompts rp
		JOIN review_session_items rsi ON rsi.id = rp.session_item_id
		WHERE rsi.session_id = ?`, sessionID).Scan(&target); err != nil {
		return 0, fmt.Errorf("find review card queue end: %w", err)
	}
	return target, nil
}

// srsChange holds the review_results columns that undo needs to restore the
// SRS state. Fields stay nil when the review did not apply SRS.
type srsChange struct {
	stageBefore, stageAfter, dueBefore, dueAfter, lastReviewedBefore any
}

func applySRSTx(ctx context.Context, tx *sql.Tx, sessionID, vocabularyID int64, success bool, now time.Time) (srsChange, error) {
	var stage, sixMonthReviewEnabled int
	var clearMode bool
	var due, lastReviewed sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT ss.stage, ss.due_at, ss.last_reviewed_at,
		       COALESCE(us.six_month_review_enabled, 0), rs.clear_mode
		FROM srs_states ss
		JOIN review_sessions rs ON rs.id = ?
		LEFT JOIN user_settings us ON us.id = 1
		WHERE ss.vocabulary_id = ?`, sessionID, vocabularyID).Scan(&stage, &due, &lastReviewed, &sixMonthReviewEnabled, &clearMode); err != nil {
		return srsChange{}, fmt.Errorf("load SRS state: %w", err)
	}
	var dueTime time.Time
	if due.Valid {
		dueTime = time.Unix(due.Int64, 0)
	}
	nextStage, nextDue := srs.NextReview(srs.Stage(stage), success, sixMonthReviewEnabled == 1, dueTime, now)
	if clearMode && success {
		nextStage, nextDue = srs.NextClearReview(srs.Stage(stage), sixMonthReviewEnabled == 1, dueTime, now)
	}
	change := srsChange{
		stageBefore:        stage,
		stageAfter:         nextStage,
		dueBefore:          sqlvalue.Int64Arg(due),
		lastReviewedBefore: sqlvalue.Int64Arg(lastReviewed),
	}
	if !nextDue.IsZero() {
		change.dueAfter = nextDue.Unix()
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE srs_states SET stage = ?, due_at = ?, last_reviewed_at = ? WHERE vocabulary_id = ?`, nextStage, change.dueAfter, now.Unix(), vocabularyID); err != nil {
		return srsChange{}, fmt.Errorf("update SRS state: %w", err)
	}
	return change, nil
}

func (s *Store) finishItemTx(ctx context.Context, tx *sql.Tx, sessionID, itemID, vocabularyID int64, success, applySRS bool, now time.Time) error {
	var change srsChange
	if applySRS {
		var err error
		if change, err = applySRSTx(ctx, tx, sessionID, vocabularyID, success, now); err != nil {
			return err
		}
	}
	status := "failure"
	if success {
		status = "success"
		if _, err := tx.ExecContext(ctx, "UPDATE review_session_items SET status = 'completed' WHERE id = ?", itemID); err != nil {
			return fmt.Errorf("complete successful review item: %w", err)
		}
	}
	var promptCount, firstAttemptCorrect int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN status = 'passed' AND attempt_count = 1 THEN 1 ELSE 0 END), 0)
		FROM review_prompts
		WHERE session_item_id = ? AND status IN ('passed', 'failed')`, itemID).Scan(&promptCount, &firstAttemptCorrect); err != nil {
		return fmt.Errorf("calculate first-attempt result: %w", err)
	}
	var mistakeVisibilityExistedBefore, mistakeHiddenBefore, mistakeLeechHiddenBefore any
	if applySRS && !success {
		visibility, err := loadMistakeVisibilityTx(ctx, tx, vocabularyID)
		if err != nil {
			return err
		}
		mistakeVisibilityExistedBefore = sqlvalue.BoolInt(visibility.exists)
		mistakeHiddenBefore = sqlvalue.Int64Arg(visibility.hiddenAt)
		mistakeLeechHiddenBefore = sqlvalue.Int64Arg(visibility.leechHiddenAt)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO review_results (
			session_item_id, outcome,
			stage_before, stage_after, due_before, due_after, last_reviewed_before,
			created_at, srs_applied, first_attempt_correct_count, prompt_count,
			mistake_visibility_existed_before, mistake_hidden_before,
			mistake_leech_hidden_before
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		itemID, status,
		change.stageBefore, change.stageAfter, change.dueBefore, change.dueAfter, change.lastReviewedBefore,
		now.Unix(), sqlvalue.BoolInt(applySRS), firstAttemptCorrect, promptCount,
		mistakeVisibilityExistedBefore, mistakeHiddenBefore, mistakeLeechHiddenBefore,
	); err != nil {
		return fmt.Errorf("insert review result: %w", err)
	}
	stageBefore, _ := change.stageBefore.(int)
	leech := leechResult{success: success, srsApplied: applySRS, at: now.Unix(), stageBefore: stageBefore}
	if err := updateLeechAfterResultTx(ctx, tx, vocabularyID, leech); err != nil {
		return err
	}
	if applySRS && !success {
		if _, err := tx.ExecContext(ctx, `
			UPDATE mistake_visibility
			SET hidden_at = NULL, leech_hidden_at = NULL
			WHERE vocabulary_id = ?`, vocabularyID); err != nil {
			return fmt.Errorf("restore mistake visibility: %w", err)
		}
	}
	if success {
		return s.promoteNextTx(ctx, tx, sessionID, now)
	}
	return nil
}

type mistakeVisibilityState struct {
	exists        bool
	hiddenAt      sql.NullInt64
	leechHiddenAt sql.NullInt64
}

func loadMistakeVisibilityTx(ctx context.Context, tx *sql.Tx, vocabularyID int64) (mistakeVisibilityState, error) {
	var visibility mistakeVisibilityState
	err := tx.QueryRowContext(ctx, `
		SELECT hidden_at, leech_hidden_at
		FROM mistake_visibility
		WHERE vocabulary_id = ?`, vocabularyID).Scan(
		&visibility.hiddenAt, &visibility.leechHiddenAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return visibility, nil
	}
	if err != nil {
		return mistakeVisibilityState{}, fmt.Errorf("load mistake visibility: %w", err)
	}
	visibility.exists = true
	return visibility, nil
}

func (s *Store) promoteNextTx(ctx context.Context, tx *sql.Tx, sessionID int64, now time.Time) error {
	var itemID, promptID int64
	if err := tx.QueryRowContext(ctx, `
		SELECT rsi.id, rp.id
		FROM review_prompts rp
		JOIN review_session_items rsi ON rsi.id = rp.session_item_id
		WHERE rsi.session_id = ? AND rsi.status = 'pending' AND rp.status = 'pending'
		ORDER BY rp.queue_position, rp.id
		LIMIT 1`, sessionID).Scan(&itemID, &promptID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if _, updateErr := tx.ExecContext(ctx, `UPDATE review_sessions SET status = 'completed', completed_at = ? WHERE id = ?`, now.Unix(), sessionID); updateErr != nil {
				return fmt.Errorf("complete review session: %w", updateErr)
			}
			return completeLessonReviewTx(ctx, tx, sessionID)
		}
		return fmt.Errorf("find next review item: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE review_session_items SET status = 'current' WHERE id = ?", itemID); err != nil {
		return fmt.Errorf("promote review item: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE review_prompts SET status = 'current' WHERE id = ?", promptID); err != nil {
		return fmt.Errorf("promote first prompt: %w", err)
	}
	return nil
}
