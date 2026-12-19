package mining

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tomasmik/goi/internal/examples"
	"github.com/tomasmik/goi/internal/vocabulary"
)

func (s *Store) Accept(ctx context.Context, id, expectedRevision int64, input vocabulary.CreateInput) (int64, error) {
	return s.acceptWithMedia(ctx, id, expectedRevision, input, cardMediaChanges{})
}

func (s *Store) acceptWithMedia(ctx context.Context, id, expectedRevision int64, input vocabulary.CreateInput, changes cardMediaChanges) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin mining acceptance: %w", err)
	}
	defer tx.Rollback()
	state, err := loadTransitionState(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if err := requirePendingRevision(state, expectedRevision); err != nil {
		return 0, err
	}
	if err := applyCardMediaInTx(ctx, tx, id, state, changes); err != nil {
		return 0, err
	}
	vocabularyID, err := s.acceptInTx(ctx, tx, id, expectedRevision, state, input)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit mining acceptance: %w", err)
	}
	return vocabularyID, nil
}

func (s *Store) acceptInTx(ctx context.Context, tx *sql.Tx, id, expectedRevision int64, state transitionState, input vocabulary.CreateInput) (int64, error) {
	example := minedExampleDetails{
		Sentence:      input.ExampleSentence,
		Translation:   input.ExampleTranslation,
		TargetSurface: input.ExampleTarget,
	}
	input.ExampleSentence = ""
	input.ExampleTranslation = ""
	input.ExampleTarget = ""
	input.Expression = state.expression
	input.SourceLabel = miningSourceLabel(state.sourceTitle, state.sourceURL)

	vocabularyID, err := s.vocabulary.CreateInTx(ctx, tx, input)
	if err != nil {
		return 0, err
	}
	if err := s.attachInTx(ctx, tx, id, expectedRevision, vocabularyID, state, example); err != nil {
		return 0, err
	}
	return vocabularyID, nil
}

type minedExampleDetails struct {
	Sentence      string
	Translation   string
	TargetSurface string
}

func (s *Store) attachInTx(ctx context.Context, tx *sql.Tx, id, expectedRevision, vocabularyID int64, state transitionState, example minedExampleDetails) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE mining_captures
		SET status = 'accepted', vocabulary_id = ?, revision = revision + 1
		WHERE id = ? AND status = 'pending' AND revision = ?`,
		vocabularyID, id, expectedRevision)
	if err != nil {
		return fmt.Errorf("resolve accepted mining capture: %w", err)
	}
	if err := requireOneRow(result, "resolve accepted mining capture"); err != nil {
		return err
	}
	if err := s.vocabulary.QueueMinedForLessonInTx(ctx, tx, vocabularyID, time.Now()); err != nil {
		return fmt.Errorf("queue known mined vocabulary for lessons: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO vocabulary_media (vocabulary_id, purpose, media_id)
		SELECT ?, 'pronunciation', media_id
		FROM mining_capture_media
		WHERE capture_id = ? AND purpose = 'pronunciation' AND position = 0
		ON CONFLICT (vocabulary_id, purpose) DO NOTHING`, vocabularyID, id); err != nil {
		return fmt.Errorf("attach mined pronunciation audio: %w", err)
	}
	sentence := strings.TrimSpace(example.Sentence)
	if sentence == "" {
		sentence = state.contextText
	}
	if strings.TrimSpace(sentence) == "" {
		return nil
	}
	targetSurface := strings.TrimSpace(example.TargetSurface)
	if targetSurface == "" {
		targetSurface = state.rawText
	}
	if strings.TrimSpace(targetSurface) == "" {
		targetSurface = state.expression
	}
	_, err = s.examples.CreateInTx(ctx, tx, vocabularyID, examples.Input{
		MiningCaptureID:  &id,
		Origin:           examples.OriginMined,
		Sentence:         sentence,
		Translation:      example.Translation,
		TargetSurface:    targetSurface,
		SourceTitle:      state.sourceTitle,
		SourceURL:        state.sourceURL,
		SourcePositionMS: state.sourcePositionMS,
	})
	if err != nil {
		return fmt.Errorf("create example from mining capture: %w", err)
	}
	return nil
}

func (s *Store) attachWithExample(ctx context.Context, id, expectedRevision, vocabularyID int64, example minedExampleDetails, changes cardMediaChanges) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin mining attachment: %w", err)
	}
	defer tx.Rollback()
	state, err := loadTransitionState(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := requirePendingRevision(state, expectedRevision); err != nil {
		return err
	}
	var normalizedExpression string
	if err := tx.QueryRowContext(ctx, `
		SELECT normalized_expression FROM vocabulary WHERE id = ?`, vocabularyID).Scan(&normalizedExpression); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("matching vocabulary item was not found")
		}
		return fmt.Errorf("load vocabulary for mining attachment: %w", err)
	}
	if normalizedExpression != state.normalizedExpression {
		return validationError("vocabulary expression does not match the capture")
	}
	if err := applyCardMediaInTx(ctx, tx, id, state, changes); err != nil {
		return err
	}
	if err := s.attachInTx(ctx, tx, id, expectedRevision, vocabularyID, state, example); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mining attachment: %w", err)
	}
	return nil
}
