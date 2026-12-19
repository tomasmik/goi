package vocabulary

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

type AddKnownResult struct {
	Created             int
	MarkedKnown         int
	AlreadyKnown        int
	SkippedActiveLesson int
}

type knownCandidate struct {
	id             int64
	status         string
	knownElsewhere bool
	hasSRS         bool
	reserved       bool
}

type knownCandidateQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (result AddKnownResult) Added() int {
	return result.Created + result.MarkedKnown
}

const knownVocabularyWhere = `
	WHERE (
	      status IN ('active', 'suspended')
	      OR known_elsewhere_at IS NOT NULL
	      OR EXISTS (SELECT 1 FROM srs_states ss WHERE ss.vocabulary_id = vocabulary.id)
	  )`

const knownCandidateQuery = `
	SELECT v.id, v.status, v.known_elsewhere_at IS NOT NULL,
	       EXISTS (SELECT 1 FROM srs_states ss WHERE ss.vocabulary_id = v.id),
	       EXISTS (
	           SELECT 1
	           FROM lesson_session_items lsi
	           JOIN lesson_sessions ls ON ls.id = lsi.session_id
	           WHERE lsi.vocabulary_id = v.id AND ls.status = 'active'
	       )
	FROM vocabulary v
	WHERE v.normalized_expression = ?
	ORDER BY v.is_duplicate, v.id DESC
	LIMIT 1`

func (s *Store) KnownExpressions(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT expression, normalized_expression
		FROM vocabulary
		`+knownVocabularyWhere+`
		ORDER BY normalized_expression, id`)
	if err != nil {
		return nil, fmt.Errorf("load known vocabulary expressions: %w", err)
	}
	defer rows.Close()

	expressions := make([]string, 0)
	seen := make(map[string]struct{})
	for rows.Next() {
		var expression, normalized string
		if err := rows.Scan(&expression, &normalized); err != nil {
			return nil, fmt.Errorf("scan known vocabulary expression: %w", err)
		}
		if _, exists := seen[normalized]; exists {
			continue
		}
		seen[normalized] = struct{}{}
		expressions = append(expressions, expression)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate known vocabulary expressions: %w", err)
	}
	return expressions, nil
}

func (s *Store) KnownExpressionStatuses(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT normalized_expression,
		       CASE
		           WHEN ls.active = 1 AND vocabulary.status = 'suspended' THEN 'suspended_leech'
		           WHEN ls.active = 1 THEN 'leech'
		           ELSE 'known'
		       END
		FROM vocabulary
		LEFT JOIN leech_states ls ON ls.vocabulary_id = vocabulary.id
		`+knownVocabularyWhere)
	if err != nil {
		return nil, fmt.Errorf("load known vocabulary: %w", err)
	}
	defer rows.Close()

	expressions := make(map[string]string)
	for rows.Next() {
		var expression, status string
		if err := rows.Scan(&expression, &status); err != nil {
			return nil, fmt.Errorf("scan known vocabulary: %w", err)
		}
		if existing := expressions[expression]; coverageStatusPriority(status) > coverageStatusPriority(existing) {
			expressions[expression] = status
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate known vocabulary: %w", err)
	}
	return expressions, nil
}

func coverageStatusPriority(status string) int {
	switch status {
	case "suspended_leech":
		return 3
	case "leech":
		return 2
	case "known":
		return 1
	default:
		return 0
	}
}

func loadKnownCandidate(ctx context.Context, queryer knownCandidateQueryer, normalizedExpression string) (knownCandidate, bool, error) {
	var candidate knownCandidate
	err := queryer.QueryRowContext(ctx, knownCandidateQuery, normalizedExpression).Scan(
		&candidate.id,
		&candidate.status,
		&candidate.knownElsewhere,
		&candidate.hasSRS,
		&candidate.reserved,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return knownCandidate{}, false, nil
	}
	if err != nil {
		return knownCandidate{}, false, err
	}
	return candidate, true, nil
}

func classifyKnownCandidate(result *AddKnownResult, candidate knownCandidate, found bool) error {
	if !found {
		result.Created++
		return nil
	}
	switch candidate.status {
	case "active", "suspended":
		result.AlreadyKnown++
	case "unlearned":
		if candidate.knownElsewhere {
			result.AlreadyKnown++
		} else if candidate.reserved {
			result.SkippedActiveLesson++
		} else if candidate.hasSRS {
			return fmt.Errorf("unlearned vocabulary %d unexpectedly has an SRS state", candidate.id)
		} else {
			result.MarkedKnown++
		}
	case "archived":
		if candidate.knownElsewhere || candidate.hasSRS {
			result.AlreadyKnown++
		} else {
			result.MarkedKnown++
		}
	default:
		return fmt.Errorf("cannot mark vocabulary %d with status %q as known", candidate.id, candidate.status)
	}
	return nil
}

func (s *Store) PreviewKnown(ctx context.Context, value string) (AddKnownResult, error) {
	expressions, err := parseKnownExpressions(value)
	if err != nil {
		return AddKnownResult{}, err
	}
	var result AddKnownResult
	for _, expression := range expressions {
		candidate, found, err := loadKnownCandidate(ctx, s.db, textnorm.Normalize(expression))
		if err != nil {
			return AddKnownResult{}, fmt.Errorf("load known vocabulary %q: %w", expression, err)
		}
		if err := classifyKnownCandidate(&result, candidate, found); err != nil {
			return AddKnownResult{}, err
		}
	}
	return result, nil
}

func (s *Store) AddKnown(ctx context.Context, value string) (AddKnownResult, error) {
	expressions, err := parseKnownExpressions(value)
	if err != nil {
		return AddKnownResult{}, err
	}
	return s.AddKnownExpressions(ctx, expressions)
}

func (s *Store) AddKnownExpressions(ctx context.Context, values []string) (AddKnownResult, error) {
	expressions, err := cleanKnownExpressions(values)
	if err != nil {
		return AddKnownResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AddKnownResult{}, fmt.Errorf("begin known vocabulary transaction: %w", err)
	}
	defer tx.Rollback()

	now := time.Now().UTC().Unix()
	var result AddKnownResult
	for _, expression := range expressions {
		normalizedExpression := textnorm.Normalize(expression)
		candidate, found, err := loadKnownCandidate(ctx, tx, normalizedExpression)
		if err != nil {
			return AddKnownResult{}, fmt.Errorf("load known vocabulary %q: %w", expression, err)
		}
		markedBefore := result.MarkedKnown
		if err := classifyKnownCandidate(&result, candidate, found); err != nil {
			return AddKnownResult{}, err
		}
		switch {
		case !found:
			_, err = tx.ExecContext(ctx, `
				INSERT INTO vocabulary (
					expression, normalized_expression, status, known_elsewhere_at, created_at, updated_at
				)
				VALUES (?, ?, 'unlearned', ?, ?, ?)`,
				expression, normalizedExpression, now, now, now)
		case result.MarkedKnown > markedBefore:
			err = markKnownElsewhereTx(ctx, tx, candidate.id, candidate.status, now)
		}
		if err != nil {
			return AddKnownResult{}, fmt.Errorf("mark %q as known: %w", expression, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return AddKnownResult{}, fmt.Errorf("commit known vocabulary: %w", err)
	}
	return result, nil
}

func cleanKnownExpressions(values []string) ([]string, error) {
	expressions := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		expression, err := cleanInputText(value, maxExpressionRunes, "word", false)
		if err != nil {
			return nil, err
		}
		normalizedExpression := textnorm.Normalize(expression)
		if normalizedExpression == "" {
			continue
		}
		if _, exists := seen[normalizedExpression]; exists {
			continue
		}
		seen[normalizedExpression] = struct{}{}
		expressions = append(expressions, expression)
	}
	if len(expressions) == 0 {
		return nil, validationError("enter at least one word")
	}
	return expressions, nil
}

func parseKnownExpressions(value string) ([]string, error) {
	if !utf8.ValidString(value) {
		return nil, validationError("known words must be valid UTF-8")
	}
	parts := strings.FieldsFunc(value, func(character rune) bool {
		return unicode.IsSpace(character) || strings.ContainsRune(",、;；，", character)
	})
	return cleanKnownExpressions(parts)
}
