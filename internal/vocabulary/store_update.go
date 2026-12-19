package vocabulary

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/tomasmik/goi/internal/media"
	"github.com/tomasmik/goi/internal/textnorm"
)

func (s *Store) Update(ctx context.Context, id, expectedRevision int64, input CreateInput) error {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin vocabulary update: %w", err)
	}
	defer tx.Rollback()
	var currentRevision int64
	var currentNormalizedExpression string
	var allowSparse bool
	if err := tx.QueryRowContext(ctx, `
		SELECT content_revision, known_elsewhere_at IS NOT NULL, normalized_expression
		FROM vocabulary
		WHERE id = ?`, id).Scan(
		&currentRevision, &allowSparse, &currentNormalizedExpression,
	); err != nil {
		return err
	}
	if expectedRevision <= 0 || currentRevision != expectedRevision {
		return revisionConflictError{}
	}
	validated, err := validateInput(input, allowSparse)
	if err != nil {
		return err
	}
	normalizedExpression := textnorm.Normalize(validated.expression)
	if normalizedExpression != currentNormalizedExpression {
		if err := rejectDuplicate(ctx, tx, normalizedExpression, id); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE vocabulary
		SET expression = ?, normalized_expression = ?,
		    pronunciation = ?, normalized_pronunciation = ?,
		    source_label = ?, notes = ?,
		    updated_at = ?, content_revision = content_revision + 1
		WHERE id = ? AND content_revision = ?`,
		validated.expression, normalizedExpression,
		validated.pronunciation, normalizedPronunciation(validated.pronunciation), validated.sourceLabel,
		validated.notes, now.Unix(), id, expectedRevision)
	if err != nil {
		return fmt.Errorf("update vocabulary: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check vocabulary update: %w", err)
	}
	if affected != 1 {
		return revisionConflictError{}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM meanings WHERE vocabulary_id = ?", id); err != nil {
		return fmt.Errorf("replace meanings: %w", err)
	}
	if err := insertVocabularyText(ctx, tx, id, validated); err != nil {
		return err
	}
	if validated.audio != nil || validated.removeAudio {
		if err := replaceMediaTx(ctx, tx, id, "pronunciation", validated.audio, now); err != nil {
			return err
		}
	}
	if validated.picture != nil || validated.removePicture {
		if err := replaceMediaTx(ctx, tx, id, "picture", validated.picture, now); err != nil {
			return err
		}
	}
	if err := media.CollectUnusedInTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit vocabulary update: %w", err)
	}
	return nil
}

func (s *Store) SetPronunciationAudio(ctx context.Context, id, expectedRevision int64, upload media.Upload) error {
	if id <= 0 || expectedRevision <= 0 || upload.Kind != media.KindAudio {
		return validationError("pronunciation audio is invalid")
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin pronunciation audio update: %w", err)
	}
	defer tx.Rollback()

	var currentRevision int64
	if err := tx.QueryRowContext(ctx, "SELECT content_revision FROM vocabulary WHERE id = ?", id).Scan(&currentRevision); err != nil {
		return err
	}
	if currentRevision != expectedRevision {
		return revisionConflictError{}
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE vocabulary
		SET updated_at = ?, content_revision = content_revision + 1
		WHERE id = ? AND content_revision = ?`, now.Unix(), id, expectedRevision)
	if err != nil {
		return fmt.Errorf("update vocabulary pronunciation revision: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		if err != nil {
			return fmt.Errorf("check pronunciation audio update: %w", err)
		}
		return revisionConflictError{}
	}
	if err := replaceMediaTx(ctx, tx, id, "pronunciation", &upload, now); err != nil {
		return err
	}
	if err := media.CollectUnusedInTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pronunciation audio update: %w", err)
	}
	return nil
}

func replaceMediaTx(ctx context.Context, tx *sql.Tx, id int64, purpose string, upload *media.Upload, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM vocabulary_media WHERE vocabulary_id = ? AND purpose = ?", id, purpose); err != nil {
		return fmt.Errorf("remove %s: %w", purpose, err)
	}
	return saveMediaTx(ctx, tx, id, purpose, upload, now)
}

func saveMediaTx(ctx context.Context, tx *sql.Tx, id int64, purpose string, upload *media.Upload, now time.Time) error {
	if upload == nil {
		return nil
	}
	mediaID, err := media.SaveInTx(ctx, tx, *upload, now)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO vocabulary_media (vocabulary_id, purpose, media_id) VALUES (?, ?, ?)", id, purpose, mediaID); err != nil {
		return fmt.Errorf("save %s: %w", purpose, err)
	}
	return nil
}

func rejectDuplicate(ctx context.Context, tx *sql.Tx, normalizedExpression string, excludeID int64) error {
	var existingID int64
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM vocabulary
		WHERE normalized_expression = ? AND id <> ?
		ORDER BY is_duplicate, id LIMIT 1`, normalizedExpression, excludeID).Scan(&existingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check duplicate expression: %w", err)
	}
	return duplicateError{id: existingID}
}
