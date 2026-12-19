package reviews

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tomasmik/goi/internal/sqlvalue"
	"github.com/tomasmik/goi/internal/statistics"
	"github.com/tomasmik/goi/internal/usererror"
)

const maximumStudySelectionSize = 100

const recentLessonsFrom = `
	FROM vocabulary
	WHERE status = 'active' AND lesson_completed_at >= ?`

const currentWordsFrom = `
	FROM srs_states ss
	JOIN vocabulary v ON v.id = ss.vocabulary_id
	WHERE v.status = 'active' AND ss.stage <= 1`

const leechesFrom = `
	FROM leech_states ls
	JOIN vocabulary v ON v.id = ls.vocabulary_id
	WHERE ls.active = 1 AND v.status IN ('active', 'suspended')`

func (s *Store) StudyCounts(ctx context.Context) (StudyCounts, error) {
	now := time.Now().UTC()
	lessonsSince, err := s.recentLessonsSince(ctx, now)
	if err != nil {
		return StudyCounts{}, err
	}
	var counts StudyCounts
	queries := []struct {
		name        string
		destination *int
		statement   string
		arguments   []any
	}{
		{"recent lessons", &counts.RecentLessons, "SELECT COUNT(*)" + recentLessonsFrom, []any{lessonsSince}},
		{"recent mistakes", &counts.RecentMistakes, "SELECT COUNT(DISTINCT rsi.vocabulary_id)" + statistics.RecentMistakesFrom, []any{statistics.RecentMistakesSince(now)}},
		{"current words", &counts.Current, "SELECT COUNT(*)" + currentWordsFrom, nil},
		{"leeches", &counts.Leeches, "SELECT COUNT(*)" + leechesFrom, nil},
	}
	for _, query := range queries {
		if err := s.db.QueryRowContext(ctx, query.statement, query.arguments...).Scan(query.destination); err != nil {
			return StudyCounts{}, fmt.Errorf("count %s: %w", query.name, err)
		}
	}
	return counts, nil
}

func (s *Store) recentLessonsSince(ctx context.Context, now time.Time) (int64, error) {
	windowHours := 12
	if err := s.db.QueryRowContext(ctx, "SELECT lesson_window_hours FROM user_settings WHERE id = 1").Scan(&windowHours); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("load study window: %w", err)
	}
	return now.Add(-time.Duration(windowHours) * time.Hour).Unix(), nil
}

func (s *Store) LeechCount(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*)"+leechesFrom).Scan(&count); err != nil {
		return 0, fmt.Errorf("count leeches: %w", err)
	}
	return count, nil
}

func (s *Store) Leeches(ctx context.Context) ([]LeechItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT v.id, v.expression, v.pronunciation, ls.failures_since_mark,
		       ls.correct_streak, v.status = 'suspended'`+leechesFrom+`
		ORDER BY v.status = 'suspended' DESC, ls.failures_since_mark DESC, v.expression`)
	if err != nil {
		return nil, fmt.Errorf("load leeches: %w", err)
	}
	defer rows.Close()
	leeches := make([]LeechItem, 0)
	for rows.Next() {
		var item LeechItem
		if err := rows.Scan(&item.ID, &item.Expression, &item.Pronunciation, &item.FailuresSinceMark, &item.CorrectStreak, &item.Suspended); err != nil {
			return nil, fmt.Errorf("scan leech: %w", err)
		}
		leeches = append(leeches, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate leeches: %w", err)
	}
	return leeches, nil
}

func (s *Store) studyIDs(ctx context.Context, source string, selected []int64, limit int) ([]int64, error) {
	now := time.Now().UTC()
	var query string
	var args []any
	switch source {
	case "recent-lessons":
		since, err := s.recentLessonsSince(ctx, now)
		if err != nil {
			return nil, err
		}
		query = "SELECT id" + recentLessonsFrom + " ORDER BY lesson_completed_at DESC, id DESC LIMIT ?"
		args = []any{since, limit}
	case "recent-mistakes":
		query = "SELECT rsi.vocabulary_id" + statistics.RecentMistakesFrom + `
			GROUP BY rsi.vocabulary_id
			ORDER BY MAX(rr.created_at) DESC
			LIMIT ?`
		args = []any{statistics.RecentMistakesSince(now), limit}
	case "current":
		query = "SELECT ss.vocabulary_id" + currentWordsFrom + " ORDER BY ss.stage, ss.due_at LIMIT ?"
		args = []any{limit}
	case "leeches":
		query = "SELECT ls.vocabulary_id" + leechesFrom + `
			ORDER BY v.status = 'suspended' DESC, ls.failures_since_mark DESC, ls.vocabulary_id
			LIMIT ?`
		args = []any{limit}
	case "selected":
		ids, err := selectedStudyIDs(selected)
		if err != nil {
			return nil, err
		}
		query = `
			SELECT v.id
			FROM vocabulary v
			LEFT JOIN leech_states ls ON ls.vocabulary_id = v.id
			WHERE (v.status = 'active' OR (v.status = 'suspended' AND ls.active = 1))
			  AND v.id IN (` + sqlvalue.Placeholders(len(ids)) + `)
			ORDER BY v.id LIMIT ?`
		for _, id := range ids {
			args = append(args, id)
		}
		args = append(args, limit)
	default:
		return nil, fmt.Errorf("unsupported study source %q", source)
	}
	ids, err := sqlvalue.QueryColumn[int64](ctx, s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("find %s study words: %w", source, err)
	}
	return ids, nil
}

func selectedStudyIDs(selected []int64) ([]int64, error) {
	if len(selected) > maximumStudySelectionSize {
		return nil, usererror.Errorf("select at most %d words", maximumStudySelectionSize)
	}
	ids := slices.DeleteFunc(slices.Clone(selected), func(id int64) bool { return id <= 0 })
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return nil, stateError("select at least one word")
	}
	return ids, nil
}
