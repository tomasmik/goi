package reviews

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tomasmik/goi/internal/examples"
	"github.com/tomasmik/goi/internal/usererror"
)

const (
	maxRejectedMeaningRunes = 200
	maxMeaningsRunes        = 2000
)

type Store struct {
	db           *sql.DB
	exampleStore *examples.Store
	startMu      sync.Mutex
}

type StudyCounts struct {
	RecentLessons  int
	RecentMistakes int
	Current        int
	Leeches        int
}

type LeechItem struct {
	ID                int64
	Expression        string
	Pronunciation     string
	FailuresSinceMark int
	CorrectStreak     int
	Suspended         bool
}

type AnswerOutcome struct {
	Value        MatchResult
	FinalFailure bool
}

type activePrompt struct {
	itemID          int64
	vocabularyID    int64
	contentRevision int64
	promptType      string
	answerMode      string
	attempts        int
	srsApplied      bool
	maxAttempts     int
	rejectedAnswer  string
}

type stateError = usererror.Error

func NewStore(db *sql.DB) *Store {
	return &Store{db: db, exampleStore: examples.NewStore(db)}
}

func (s *Store) CheckAnswer(ctx context.Context, sessionID, promptID int64, answer string) (MatchResult, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Incorrect, fmt.Errorf("begin answer check: %w", err)
	}
	defer tx.Rollback()

	_, result, err := s.evaluateAnswerTx(ctx, tx, sessionID, promptID, answer)
	if err != nil {
		return Incorrect, err
	}
	return result, nil
}

func (s *Store) Answer(ctx context.Context, sessionID, promptID int64, answer string) (AnswerOutcome, error) {
	return s.recordAnswer(ctx, sessionID, promptID, answer, false)
}

func (s *Store) ConfirmAnswer(ctx context.Context, sessionID, promptID int64, answer string) (AnswerOutcome, error) {
	return s.recordAnswer(ctx, sessionID, promptID, answer, true)
}

func (s *Store) recordAnswer(ctx context.Context, sessionID, promptID int64, answer string, requireCorrect bool) (AnswerOutcome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AnswerOutcome{}, fmt.Errorf("begin answer: %w", err)
	}
	defer tx.Rollback()

	prompt, result, err := s.evaluateAnswerTx(ctx, tx, sessionID, promptID, answer)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if requireCorrect && result == Incorrect {
		return AnswerOutcome{}, stateError("answer is no longer correct")
	}
	if prompt.answerMode != reviewModeTyped {
		return AnswerOutcome{}, stateError("this review uses self grading")
	}
	outcome, err := s.recordPromptResultTx(ctx, tx, sessionID, promptID, prompt, result, answer, false)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return AnswerOutcome{}, fmt.Errorf("commit answer: %w", err)
	}
	return outcome, nil
}

func (s *Store) Grade(ctx context.Context, sessionID, promptID int64, correct bool) (AnswerOutcome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AnswerOutcome{}, fmt.Errorf("begin self grade: %w", err)
	}
	defer tx.Rollback()

	prompt, err := s.loadActivePromptTx(ctx, tx, sessionID, promptID)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if prompt.answerMode != reviewModeSelfGrade {
		return AnswerOutcome{}, stateError("this review uses typed answers")
	}
	result := Incorrect
	if correct {
		result = Correct
	}
	outcome, err := s.recordPromptResultTx(ctx, tx, sessionID, promptID, prompt, result, "", !correct)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return AnswerOutcome{}, fmt.Errorf("commit self grade: %w", err)
	}
	return outcome, nil
}

func (s *Store) GiveUp(ctx context.Context, sessionID, promptID int64) (AnswerOutcome, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AnswerOutcome{}, fmt.Errorf("begin answer reveal: %w", err)
	}
	defer tx.Rollback()

	prompt, err := s.loadActivePromptTx(ctx, tx, sessionID, promptID)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if prompt.answerMode != reviewModeTyped {
		return AnswerOutcome{}, stateError("this review uses self grading")
	}
	if prompt.attempts == 0 {
		return AnswerOutcome{}, stateError("submit an answer before revealing the result")
	}
	outcome, err := s.recordPromptResultTx(
		ctx, tx, sessionID, promptID, prompt, Incorrect, prompt.rejectedAnswer, true,
	)
	if err != nil {
		return AnswerOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return AnswerOutcome{}, fmt.Errorf("commit answer reveal: %w", err)
	}
	return outcome, nil
}

func (s *Store) recordPromptResultTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, promptID int64,
	prompt activePrompt,
	result MatchResult,
	answer string,
	forceFinalFailure bool,
) (AnswerOutcome, error) {
	attemptNumber := prompt.attempts + 1
	if forceFinalFailure {
		attemptNumber = prompt.maxAttempts
	}
	now := time.Now().UTC()
	rejectedAnswer := ""
	rejectedContentRevision := int64(0)
	if result == Incorrect {
		rejectedAnswer = rejectedMeaningCandidate(prompt.promptType, answer)
		if rejectedAnswer != "" {
			rejectedContentRevision = prompt.contentRevision
		}
	}
	finalFailure := result == Incorrect && attemptNumber >= prompt.maxAttempts
	switch {
	case result != Incorrect:
		if _, err := tx.ExecContext(ctx, `
			UPDATE review_prompts
			SET status = 'passed', attempt_count = ?,
			    last_incorrect_answer = '', last_incorrect_content_revision = 0
			WHERE id = ?`, attemptNumber, promptID); err != nil {
			return AnswerOutcome{}, fmt.Errorf("complete review prompt: %w", err)
		}
		if err := s.continueAfterPassedPromptTx(ctx, tx, sessionID, prompt, now); err != nil {
			return AnswerOutcome{}, err
		}
	case finalFailure:
		if _, err := tx.ExecContext(ctx, `
			UPDATE review_prompts
			SET status = 'failed', attempt_count = ?, last_incorrect_answer = ?,
			    last_incorrect_content_revision = ?
			WHERE id = ?`, attemptNumber, rejectedAnswer, rejectedContentRevision, promptID); err != nil {
			return AnswerOutcome{}, fmt.Errorf("fail review prompt: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE review_session_items SET status = 'failed' WHERE id = ?", prompt.itemID); err != nil {
			return AnswerOutcome{}, fmt.Errorf("fail review item: %w", err)
		}
		if err := s.finishItemTx(ctx, tx, sessionID, prompt.itemID, prompt.vocabularyID, false, prompt.srsApplied, now); err != nil {
			return AnswerOutcome{}, err
		}
	default:
		if _, err := tx.ExecContext(ctx, `
			UPDATE review_prompts
			SET attempt_count = ?, last_incorrect_answer = ?,
			    last_incorrect_content_revision = ?
			WHERE id = ?`, attemptNumber, rejectedAnswer, rejectedContentRevision, promptID); err != nil {
			return AnswerOutcome{}, fmt.Errorf("record retry count: %w", err)
		}
	}
	return AnswerOutcome{Value: result, FinalFailure: finalFailure}, nil
}

func (s *Store) continueAfterPassedPromptTx(ctx context.Context, tx *sql.Tx, sessionID int64, prompt activePrompt, now time.Time) error {
	var promptsRemaining int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM review_prompts
		WHERE session_item_id = ? AND status = 'pending'`, prompt.itemID).Scan(&promptsRemaining); err != nil {
		return fmt.Errorf("count remaining review prompts: %w", err)
	}
	if promptsRemaining == 0 {
		return s.finishItemTx(ctx, tx, sessionID, prompt.itemID, prompt.vocabularyID, true, prompt.srsApplied, now)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE review_session_items SET status = 'pending' WHERE id = ?", prompt.itemID); err != nil {
		return fmt.Errorf("queue unfinished review item: %w", err)
	}
	return s.promoteNextTx(ctx, tx, sessionID, now)
}

func correctableStatus(promptStatus, itemStatus string) bool {
	return (promptStatus == "current" && itemStatus == "current") ||
		(promptStatus == "failed" && itemStatus == "failed")
}

func (s *Store) MarkCorrect(ctx context.Context, sessionID, promptID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin review correction: %w", err)
	}
	defer tx.Rollback()

	prompt, promptStatus, itemStatus, err := loadIncorrectPromptTx(ctx, tx, sessionID, promptID)
	if err != nil {
		return err
	}
	if err := s.acceptIncorrectPromptTx(ctx, tx, sessionID, promptID, prompt, promptStatus, itemStatus, time.Now().UTC()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit review correction: %w", err)
	}
	return nil
}

func loadIncorrectPromptTx(ctx context.Context, tx *sql.Tx, sessionID, promptID int64) (activePrompt, string, string, error) {
	var prompt activePrompt
	var promptStatus, itemStatus string
	var srsApplied int
	err := tx.QueryRowContext(ctx, `
		SELECT rp.session_item_id, rsi.vocabulary_id, v.content_revision, rp.prompt_type,
		       rp.attempt_count, rsi.srs_applied, rs.max_attempts, rs.answer_mode,
		       rp.status, rsi.status
		FROM review_prompts rp
		JOIN review_session_items rsi ON rsi.id = rp.session_item_id
		JOIN review_sessions rs ON rs.id = rsi.session_id
		JOIN vocabulary v ON v.id = rsi.vocabulary_id
		WHERE rs.id = ? AND rp.id = ? AND rs.status = 'active'
		  AND rp.attempt_count > 0`, sessionID, promptID).Scan(
		&prompt.itemID, &prompt.vocabularyID, &prompt.contentRevision, &prompt.promptType,
		&prompt.attempts, &srsApplied, &prompt.maxAttempts, &prompt.answerMode,
		&promptStatus, &itemStatus,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return activePrompt{}, "", "", stateError("this incorrect answer is no longer available")
	}
	if err != nil {
		return activePrompt{}, "", "", fmt.Errorf("load incorrect review prompt: %w", err)
	}
	prompt.srsApplied = srsApplied == 1
	if !correctableStatus(promptStatus, itemStatus) {
		return activePrompt{}, "", "", stateError("this incorrect answer is no longer available")
	}
	return prompt, promptStatus, itemStatus, nil
}

func (s *Store) acceptIncorrectPromptTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, promptID int64,
	prompt activePrompt,
	promptStatus, itemStatus string,
	now time.Time,
) error {
	if promptStatus == "failed" && itemStatus == "failed" {
		if err := s.restoreFailedReviewTx(ctx, tx, sessionID, prompt.itemID); err != nil {
			return err
		}
	} else if promptStatus != "current" || itemStatus != "current" {
		return stateError("this incorrect answer is no longer available")
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE review_prompts
		SET status = 'passed', attempt_count = MAX(attempt_count, 2),
		    last_incorrect_answer = '', last_incorrect_content_revision = 0
		WHERE id = ?`, promptID); err != nil {
		return fmt.Errorf("mark corrected review prompt: %w", err)
	}
	return s.continueAfterPassedPromptTx(ctx, tx, sessionID, prompt, now)
}

func (s *Store) restoreFailedReviewTx(ctx context.Context, tx *sql.Tx, sessionID, itemID int64) error {
	latest, err := loadUndoResultTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if latest.itemID != itemID || latest.itemStatus != "failed" {
		return stateError("this failed answer is no longer the latest review result")
	}
	if err := validateUndoResultTx(ctx, tx, sessionID, latest); err != nil {
		return err
	}
	if latest.srsApplied {
		if err := restoreUndoSRSStateTx(ctx, tx, latest); err != nil {
			return err
		}
	}
	if err := restoreMistakeVisibilityTx(ctx, tx, latest.vocabularyID, latest.visibilityBefore); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM review_results WHERE id = ?", latest.id); err != nil {
		return fmt.Errorf("remove corrected review result: %w", err)
	}
	if err := s.rebuildLeechStateTx(ctx, tx, latest.vocabularyID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE review_session_items SET status = 'pending' WHERE id = ?", itemID); err != nil {
		return fmt.Errorf("restore corrected review item: %w", err)
	}
	return nil
}

func (s *Store) evaluateAnswerTx(ctx context.Context, tx *sql.Tx, sessionID, promptID int64, answer string) (activePrompt, MatchResult, error) {
	prompt, err := s.loadActivePromptTx(ctx, tx, sessionID, promptID)
	if err != nil {
		return activePrompt{}, Incorrect, err
	}

	accepted, err := s.acceptedAnswers(ctx, tx, prompt.vocabularyID, prompt.promptType)
	if err != nil {
		return activePrompt{}, Incorrect, err
	}
	if prompt.promptType != "pronunciation" {
		return prompt, MatchAnswer(answer, accepted), nil
	}

	result, matchErr := MatchPronunciation(answer, accepted)
	if matchErr != nil {
		return prompt, Incorrect, nil
	}
	return prompt, result, nil
}

func (s *Store) loadActivePromptTx(ctx context.Context, tx *sql.Tx, sessionID, promptID int64) (activePrompt, error) {
	var prompt activePrompt
	var promptStatus, itemStatus string
	var srsApplied int
	err := tx.QueryRowContext(ctx, `
		SELECT rp.session_item_id, rsi.vocabulary_id, v.content_revision,
		       rp.prompt_type, rp.status, rp.attempt_count, rp.last_incorrect_answer, rsi.status,
		       rsi.srs_applied, rs.max_attempts, rs.answer_mode
		FROM review_prompts rp
		JOIN review_session_items rsi ON rsi.id = rp.session_item_id
		JOIN review_sessions rs ON rs.id = rsi.session_id
		JOIN vocabulary v ON v.id = rsi.vocabulary_id
		WHERE rs.id = ? AND rp.id = ? AND rs.status = 'active'`, sessionID, promptID).Scan(
		&prompt.itemID, &prompt.vocabularyID, &prompt.contentRevision, &prompt.promptType,
		&promptStatus, &prompt.attempts, &prompt.rejectedAnswer, &itemStatus, &srsApplied, &prompt.maxAttempts, &prompt.answerMode)
	if errors.Is(err, sql.ErrNoRows) {
		return activePrompt{}, stateError("prompt is no longer active")
	}
	if err != nil {
		return activePrompt{}, fmt.Errorf("load active prompt: %w", err)
	}
	if promptStatus != "current" || itemStatus != "current" {
		return activePrompt{}, stateError("prompt is no longer active")
	}
	prompt.srsApplied = srsApplied == 1
	return prompt, nil
}

func (s *Store) acceptedAnswers(ctx context.Context, tx *sql.Tx, vocabularyID int64, promptType string) ([]string, error) {
	switch promptType {
	case "meaning":
		rows, err := tx.QueryContext(ctx, "SELECT normalized_text FROM meanings WHERE vocabulary_id = ?", vocabularyID)
		if err != nil {
			return nil, fmt.Errorf("load accepted answers: %w", err)
		}
		defer rows.Close()
		answers := make([]string, 0)
		for rows.Next() {
			var answer string
			if err := rows.Scan(&answer); err != nil {
				return nil, fmt.Errorf("scan accepted answer: %w", err)
			}
			answers = append(answers, answer)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate accepted answers: %w", err)
		}
		return answers, nil
	case "pronunciation":
		var answer string
		if err := tx.QueryRowContext(ctx, "SELECT normalized_pronunciation FROM vocabulary WHERE id = ?", vocabularyID).Scan(&answer); err != nil {
			return nil, fmt.Errorf("load accepted answer: %w", err)
		}
		return []string{answer}, nil
	default:
		return nil, fmt.Errorf("unsupported prompt type %q", promptType)
	}
}
