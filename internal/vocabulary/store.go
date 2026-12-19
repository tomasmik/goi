package vocabulary

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tomasmik/goi/internal/examples"
	"github.com/tomasmik/goi/internal/kana"
	"github.com/tomasmik/goi/internal/media"
	"github.com/tomasmik/goi/internal/textnorm"
)

type Store struct {
	db       *sql.DB
	examples *examples.Store
}

type ListItem struct {
	ID             int64
	Expression     string
	Pronunciation  string
	Meaning        string
	Status         string
	StatusLabel    string
	StatusClass    string
	KnownElsewhere bool
	LeechActive    bool
	LeechSuspended bool
	FormerLeech    bool
}

type Item struct {
	ID                  int64
	ContentRevision     int64
	Expression          string
	Pronunciation       string
	Meanings            []string
	Status              string
	StatusLabel         string
	StatusClass         string
	KnownElsewhere      bool
	Notes               string
	SourceLabel         string
	CreatedAt           time.Time
	UpdatedAt           time.Time
	Media               []MediaItem
	Examples            []examples.Example
	CanMarkKnown        bool
	CanToggleSuspension bool
	CanResetProgress    bool
	LeechActive         bool
	LeechSuspended      bool
	FormerLeech         bool
	StageLabel          string
	NextReview          time.Time
	ReviewCount         int
	FirstTryCorrect     int
	PromptCount         int
	ReviewHistory       []ReviewHistoryItem
}

type ReviewHistoryItem struct {
	ReviewedAt time.Time
	Outcome    string
	StageFrom  string
	StageTo    string
}

type MediaItem struct {
	ID          int64
	Kind        string
	SourceName  string
	SourceURL   string
	LicenseName string
	LicenseURL  string
}

type CreateInput struct {
	Expression         string
	Pronunciation      string
	Meanings           []string
	Notes              string
	SourceLabel        string
	AllowDuplicate     bool
	AllowSparse        bool
	ExampleSentence    string
	ExampleTranslation string
	ExampleTarget      string
	Audio              *media.Upload
	Picture            *media.Upload
	RemoveAudio        bool
	RemovePicture      bool
}

type validatedInput struct {
	expression    string
	pronunciation string
	meanings      []string
	notes         string
	sourceLabel   string
	audio         *media.Upload
	picture       *media.Upload
	removeAudio   bool
	removePicture bool
}

type Action string
type ListFilter string
type ListSort string

type lifecycleState struct {
	status         string
	srsID          sql.NullInt64
	suspendedAt    sql.NullInt64
	knownElsewhere bool
	complete       bool
}

const (
	maxExpressionRunes    = 256
	maxPronunciationRunes = 256
	maxMeaningsRunes      = 2000
	maxNotesRunes         = 2000
	maxSourceLabelRunes   = 300
	maximumListPageSize   = 100

	ListFilterAll        ListFilter = ""
	ListFilterLearning   ListFilter = "learning"
	ListFilterNotStarted ListFilter = "not_started"
	ListFilterKnown      ListFilter = "known"
	ListFilterSuspended  ListFilter = "suspended"
	ListFilterArchived   ListFilter = "archived"

	ListSortUpdated    ListSort = ""
	ListSortNewest     ListSort = "newest"
	ListSortExpression ListSort = "expression"

	ActionSuspend      Action = "suspend"
	ActionArchive      Action = "archive"
	ActionReset        Action = "reset"
	ActionDelete       Action = "delete"
	ActionHideLeech    Action = "hide-leech"
	ActionRestoreLeech Action = "restore-leech"
	ActionLearn        Action = "learn"
	ActionMarkKnown    Action = "mark-known"
)

func NewStore(db *sql.DB) *Store {
	return &Store{db: db, examples: examples.NewStore(db)}
}

func (s *Store) Count(ctx context.Context, search string, status ListFilter) (int, error) {
	filter, args := vocabularyListFilter(search, status)
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vocabulary v"+filter, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count vocabulary: %w", err)
	}
	return count, nil
}

func (s *Store) ListPage(ctx context.Context, search string, status ListFilter, sort ListSort, limit, offset int) ([]ListItem, error) {
	if limit <= 0 || limit > maximumListPageSize {
		return nil, fmt.Errorf("vocabulary page size must be between 1 and %d", maximumListPageSize)
	}
	if offset < 0 {
		return nil, errors.New("vocabulary page offset must not be negative")
	}
	filter, args := vocabularyListFilter(search, status)
	query := `
		SELECT v.id, v.expression, v.pronunciation,
		       COALESCE((SELECT m.text FROM meanings m WHERE m.vocabulary_id = v.id AND m.position = 0), ''),
		       v.status, v.known_elsewhere_at IS NOT NULL,
		       COALESCE(ls.active, 0),
		       COALESCE(ls.active = 1 AND v.status = 'suspended', 0),
		       COALESCE(ls.ever_leech = 1 AND ls.active = 0, 0)
		FROM vocabulary v
		LEFT JOIN leech_states ls ON ls.vocabulary_id = v.id` + filter + " ORDER BY " + vocabularyListOrder(sort) + " LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list vocabulary: %w", err)
	}
	defer rows.Close()

	items := make([]ListItem, 0)
	for rows.Next() {
		var item ListItem
		if err := rows.Scan(
			&item.ID, &item.Expression, &item.Pronunciation, &item.Meaning, &item.Status, &item.KnownElsewhere,
			&item.LeechActive, &item.LeechSuspended, &item.FormerLeech,
		); err != nil {
			return nil, fmt.Errorf("scan vocabulary list: %w", err)
		}
		item.StatusLabel, item.StatusClass = displayStatus(item.Status, item.KnownElsewhere)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vocabulary list: %w", err)
	}
	return items, nil
}

func normalizeListFilter(value string) ListFilter {
	filter := ListFilter(value)
	switch filter {
	case ListFilterLearning, ListFilterNotStarted, ListFilterKnown, ListFilterSuspended, ListFilterArchived:
		return filter
	default:
		return ListFilterAll
	}
}

func normalizeListSort(value string) ListSort {
	sort := ListSort(value)
	switch sort {
	case ListSortNewest, ListSortExpression:
		return sort
	default:
		return ListSortUpdated
	}
}

func vocabularyListOrder(sort ListSort) string {
	switch normalizeListSort(string(sort)) {
	case ListSortNewest:
		return "v.created_at DESC, v.id DESC"
	case ListSortExpression:
		return "v.normalized_expression ASC, v.id ASC"
	default:
		return "v.updated_at DESC, v.id DESC"
	}
}

func vocabularyListFilter(search string, status ListFilter) (string, []any) {
	search = escapeLike(textnorm.Normalize(search))
	conditions := make([]string, 0, 2)
	args := make([]any, 0, 3)
	switch normalizeListFilter(string(status)) {
	case ListFilterLearning:
		conditions = append(conditions, "v.status = 'active'")
	case ListFilterNotStarted:
		conditions = append(conditions, "v.status = 'unlearned' AND v.known_elsewhere_at IS NULL")
	case ListFilterKnown:
		conditions = append(conditions, "v.known_elsewhere_at IS NOT NULL")
	case ListFilterSuspended:
		conditions = append(conditions, "v.status = 'suspended'")
	case ListFilterArchived:
		conditions = append(conditions, "v.status = 'archived'")
	}
	if search != "" {
		conditions = append(conditions, `(v.normalized_expression LIKE '%' || ? || '%' ESCAPE '\'
			OR v.normalized_pronunciation LIKE '%' || ? || '%' ESCAPE '\'
			OR EXISTS (
			SELECT 1 FROM meanings m WHERE m.vocabulary_id = v.id AND m.normalized_text LIKE '%' || ? || '%' ESCAPE '\'
		))`)
		args = append(args, search, kana.ToHiragana(search), search)
	}
	if len(conditions) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func displayStatus(status string, knownElsewhere bool) (string, string) {
	if status == "unlearned" && knownElsewhere {
		return "Known elsewhere", "known"
	}
	switch status {
	case "active":
		return "Studying", status
	case "unlearned":
		return "Not started", status
	case "suspended":
		return "Suspended", status
	case "archived":
		return "Archived", status
	}
	return status, status
}

func escapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}
