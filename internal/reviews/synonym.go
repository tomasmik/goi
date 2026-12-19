package reviews

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tomasmik/goi/internal/textnorm"
)

type rejectedMeaningPrompt struct {
	itemID                  int64
	vocabularyID            int64
	currentContentRevision  int64
	rejectedContentRevision int64
	promptType              string
	promptStatus            string
	itemStatus              string
	recordedAnswer          string
	attempts                int
	srsApplied              bool
}

func (s *Store) AddEditedSynonym(ctx context.Context, sessionID, promptID int64, rejectedAnswer, submittedAnswer string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin synonym update: %w", err)
	}
	defer tx.Rollback()

	prompt, err := loadRejectedMeaningPromptTx(ctx, tx, sessionID, promptID)
	if err != nil {
		return "", err
	}
	synonym, err := prompt.validate(rejectedAnswer, submittedAnswer)
	if err != nil {
		return "", err
	}
	accepted, err := s.acceptedAnswers(ctx, tx, prompt.vocabularyID, prompt.promptType)
	if err != nil {
		return "", err
	}
	if MatchAnswer(synonym, accepted) != Incorrect {
		return "", stateError("this answer is already accepted")
	}
	now := time.Now().UTC()
	if err := addSynonymMeaningTx(ctx, tx, prompt.vocabularyID, prompt.rejectedContentRevision, synonym, now); err != nil {
		return "", err
	}
	active := activePrompt{
		itemID:       prompt.itemID,
		vocabularyID: prompt.vocabularyID,
		promptType:   prompt.promptType,
		attempts:     prompt.attempts,
		srsApplied:   prompt.srsApplied,
	}
	if err := s.acceptIncorrectPromptTx(ctx, tx, sessionID, promptID, active, prompt.promptStatus, prompt.itemStatus, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit synonym update: %w", err)
	}
	return synonym, nil
}

func loadRejectedMeaningPromptTx(ctx context.Context, tx *sql.Tx, sessionID, promptID int64) (rejectedMeaningPrompt, error) {
	var prompt rejectedMeaningPrompt
	var srsApplied int
	err := tx.QueryRowContext(ctx, `
		SELECT rp.session_item_id, rsi.vocabulary_id, v.content_revision, rp.prompt_type, rp.status, rsi.status,
		       rp.attempt_count, rp.last_incorrect_answer, rp.last_incorrect_content_revision,
		       rsi.srs_applied
		FROM review_prompts rp
		JOIN review_session_items rsi ON rsi.id = rp.session_item_id
		JOIN review_sessions rs ON rs.id = rsi.session_id
		JOIN vocabulary v ON v.id = rsi.vocabulary_id
		WHERE rs.id = ? AND rp.id = ? AND rs.status = 'active'`,
		sessionID, promptID,
	).Scan(
		&prompt.itemID, &prompt.vocabularyID, &prompt.currentContentRevision, &prompt.promptType,
		&prompt.promptStatus, &prompt.itemStatus, &prompt.attempts, &prompt.recordedAnswer,
		&prompt.rejectedContentRevision, &srsApplied,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return rejectedMeaningPrompt{}, stateError("review prompt is no longer available")
	}
	if err != nil {
		return rejectedMeaningPrompt{}, fmt.Errorf("load review prompt for synonym: %w", err)
	}
	prompt.srsApplied = srsApplied == 1
	return prompt, nil
}

func (prompt rejectedMeaningPrompt) validate(rejectedAnswer, submittedAnswer string) (string, error) {
	if prompt.promptType != "meaning" {
		return "", stateError("only rejected meaning answers can be added as synonyms")
	}
	if prompt.attempts == 0 || prompt.recordedAnswer == "" || prompt.rejectedContentRevision <= 0 {
		return "", stateError("this prompt has no rejected answer to add")
	}
	if !correctableStatus(prompt.promptStatus, prompt.itemStatus) {
		return "", stateError("review prompt is no longer available")
	}
	if prompt.recordedAnswer != rejectedAnswer {
		return "", stateError("the rejected answer has changed; return to the review and try again")
	}
	if submittedAnswer == "" || cleanRejectedMeaning(submittedAnswer) != submittedAnswer {
		return "", stateError("the submitted rejected answer is invalid")
	}
	if prompt.currentContentRevision != prompt.rejectedContentRevision {
		return "", stateError("this word changed after the answer was rejected")
	}
	return submittedAnswer, nil
}

func addSynonymMeaningTx(ctx context.Context, tx *sql.Tx, vocabularyID, contentRevision int64, meaning string, now time.Time) error {
	var meaningCount, meaningRunes int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(length(text)), 0)
		FROM meanings
		WHERE vocabulary_id = ?`, vocabularyID).Scan(&meaningCount, &meaningRunes); err != nil {
		return fmt.Errorf("measure vocabulary meanings: %w", err)
	}
	if meaningRunes+meaningCount+utf8.RuneCountInString(meaning) > maxMeaningsRunes {
		return stateError("this word has too much meaning text to add another synonym")
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO meanings (vocabulary_id, position, text, normalized_text)
		VALUES (
			?,
			(SELECT COALESCE(MAX(position), -1) + 1 FROM meanings WHERE vocabulary_id = ?),
			?,
			?
		)`, vocabularyID, vocabularyID, meaning, textnorm.Normalize(meaning)); err != nil {
		return fmt.Errorf("insert review synonym: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE vocabulary
		SET updated_at = ?, content_revision = content_revision + 1
		WHERE id = ? AND content_revision = ?`,
		now.Unix(), vocabularyID, contentRevision)
	if err != nil {
		return fmt.Errorf("update vocabulary after synonym: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check vocabulary after synonym: %w", err)
	}
	if affected != 1 {
		return stateError("this word changed after the answer was rejected")
	}
	return nil
}

func rejectedMeaningCandidate(promptType, answer string) string {
	if promptType != "meaning" {
		return ""
	}
	return cleanRejectedMeaning(answer)
}

func cleanRejectedMeaning(value string) string {
	if !utf8.ValidString(value) {
		return ""
	}
	value = strings.TrimSpace(value)
	if value == "" || utf8.RuneCountInString(value) > maxRejectedMeaningRunes {
		return ""
	}
	hasWordCharacter := false
	for _, character := range value {
		if unicode.IsControl(character) {
			return ""
		}
		if unicode.IsLetter(character) || unicode.IsNumber(character) {
			hasWordCharacter = true
		}
	}
	if !hasWordCharacter {
		return ""
	}
	return strings.Join(strings.Fields(value), " ")
}
