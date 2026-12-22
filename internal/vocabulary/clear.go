package vocabulary

import (
	"context"
	"fmt"
	"time"

	"github.com/tomasmik/goi/internal/media"
	"github.com/tomasmik/goi/internal/progress"
	"github.com/tomasmik/goi/internal/sqlvalue"
	"github.com/tomasmik/goi/internal/srs"
	"github.com/tomasmik/goi/internal/usererror"
)

const notStartedFrom = `
	FROM vocabulary v
	WHERE v.status = 'unlearned' AND v.known_elsewhere_at IS NULL`

const belowStageFrom = `
	FROM vocabulary v
	JOIN srs_states ss ON ss.vocabulary_id = v.id
	WHERE v.status = 'active' AND ss.stage < ?`

const difficultFrom = `
	FROM vocabulary v
	JOIN leech_states ls ON ls.vocabulary_id = v.id
	WHERE ls.active = 1 AND v.status IN ('active', 'suspended')`

func (s *Store) CountNotStarted(ctx context.Context) (int, error) {
	return s.countWords(ctx, notStartedFrom)
}

func (s *Store) CountBelowStage(ctx context.Context, stage srs.Stage) (int, error) {
	return s.countWords(ctx, belowStageFrom, stage)
}

func (s *Store) CountDifficult(ctx context.Context) (int, error) {
	return s.countWords(ctx, difficultFrom)
}

func (s *Store) countWords(ctx context.Context, from string, args ...any) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*)"+from, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count words to clear: %w", err)
	}
	return count, nil
}

func (s *Store) DeleteNotStarted(ctx context.Context) (int, error) {
	return s.applyToAll(ctx, ActionDelete, notStartedFrom)
}

func (s *Store) ClearBelowStage(ctx context.Context, stage srs.Stage, action Action) (int, error) {
	if stage <= srs.StageNew || stage >= srs.StageEvergreen {
		return 0, usererror.Error("choose which reviews to clear")
	}
	return s.applyToAll(ctx, action, belowStageFrom, stage)
}

func (s *Store) ResetDifficult(ctx context.Context) (int, error) {
	return s.applyToAll(ctx, ActionReset, difficultFrom)
}

func (s *Store) applyToAll(ctx context.Context, action Action, from string, args ...any) (int, error) {
	if action != ActionReset && action != ActionDelete {
		return 0, usererror.Error("choose whether to move the words to lessons or delete them")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin clearing words: %w", err)
	}
	defer tx.Rollback()
	ids, err := sqlvalue.QueryColumn[int64](ctx, tx, "SELECT v.id"+from, args...)
	if err != nil {
		return 0, fmt.Errorf("find words to clear: %w", err)
	}
	now := time.Now().UTC().Unix()
	for _, id := range ids {
		if err := abandonActiveStudy(ctx, tx, id, now); err != nil {
			return 0, err
		}
		if action == ActionDelete {
			err = deleteVocabulary(ctx, tx, id, now)
		} else {
			err = progress.MoveToLessonsInTx(ctx, tx, id, now)
		}
		if err != nil {
			return 0, err
		}
	}
	if action == ActionDelete {
		if err := media.CollectUnusedInTx(ctx, tx); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit clearing words: %w", err)
	}
	return len(ids), nil
}
