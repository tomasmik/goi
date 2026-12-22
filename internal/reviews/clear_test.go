package reviews

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/tomasmik/goi/internal/srs"
)

func startClearSession(t *testing.T, reviewMode string, expressions ...string) (context.Context, *sql.DB, *Store, State) {
	t.Helper()
	ctx, db := openReviewTestDatabase(t)
	if _, err := db.Exec("INSERT INTO user_settings (id, review_mode) VALUES (1, ?)", reviewMode); err != nil {
		t.Fatal(err)
	}
	for _, expression := range expressions {
		insertDueVocabularyWithExpression(t, db, expression)
	}
	if _, err := db.Exec("UPDATE srs_states SET stage = 3"); err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	if err := store.SetClearMode(ctx, true); err != nil {
		t.Fatal(err)
	}
	sessionID, err := store.StartNormal(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, db, store, loadState(t, ctx, store, sessionID)
}

func loadState(t *testing.T, ctx context.Context, store *Store, sessionID int64) State {
	t.Helper()
	state, err := store.State(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func requireStage(t *testing.T, db *sql.DB, vocabularyID int64, want srs.Stage) {
	t.Helper()
	var stage srs.Stage
	if err := db.QueryRow("SELECT stage FROM srs_states WHERE vocabulary_id = ?", vocabularyID).Scan(&stage); err != nil {
		t.Fatal(err)
	}
	if stage != want {
		t.Fatalf("stage = %d, want %d", stage, want)
	}
}

func TestClearModeSuccessAdvancesTwoStagesAndCanBeUndone(t *testing.T) {
	ctx, db, store, state := startClearSession(t, "typed", "食べる")
	completeCurrentItem(t, ctx, store, state.ID)
	requireStage(t, db, state.VocabularyID, srs.StageFive)
	if err := store.Undo(ctx, state.ID); err != nil {
		t.Fatal(err)
	}
	requireStage(t, db, state.VocabularyID, srs.StageThree)
}

func TestClearModeMoveToLessonsDropsTheWordFromTheSession(t *testing.T) {
	ctx, db, store, state := startClearSession(t, "typed", "食べる", "飲む")
	if _, err := store.Answer(ctx, state.ID, state.PromptID, "wrong"); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveFailedToLessons(ctx, state.ID, state.PromptID); err == nil {
		t.Fatal("word was moved before the answer was accepted as incorrect")
	}
	if _, err := store.GiveUp(ctx, state.ID, state.PromptID); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveFailedToLessons(ctx, state.ID, state.PromptID); err != nil {
		t.Fatal(err)
	}

	var status string
	var hasSRS bool
	if err := db.QueryRow(`
		SELECT status, EXISTS (SELECT 1 FROM srs_states WHERE vocabulary_id = v.id)
		FROM vocabulary v WHERE id = ?`, state.VocabularyID).Scan(&status, &hasSRS); err != nil {
		t.Fatal(err)
	}
	if status != "unlearned" || hasSRS {
		t.Fatalf("status = %q, SRS present = %t", status, hasSRS)
	}
	next := loadState(t, ctx, store, state.ID)
	if next.VocabularyID == state.VocabularyID || next.WordsRemaining != 1 || next.RetriesQueued != 0 {
		t.Fatalf("moved word is still queued: %+v", next)
	}
	completeCurrentItem(t, ctx, store, state.ID)
	if final := loadState(t, ctx, store, state.ID); final.Status != "completed" {
		t.Fatalf("session status = %q", final.Status)
	}
}

func TestClearModeResetInAnkiModeCompletesAndCanBeUndone(t *testing.T) {
	ctx, db, store, state := startClearSession(t, "self_grade", "食べる")
	if _, err := store.Grade(ctx, state.ID, state.PromptID, false); err != nil {
		t.Fatal(err)
	}
	if err := store.ResetFailed(ctx, state.ID, state.PromptID); err != nil {
		t.Fatal(err)
	}
	requireStage(t, db, state.VocabularyID, srs.StageNew)
	if final := loadState(t, ctx, store, state.ID); final.Status != "completed" {
		t.Fatalf("session status = %q", final.Status)
	}
	if err := store.Undo(ctx, state.ID); err != nil {
		t.Fatal(err)
	}
	requireStage(t, db, state.VocabularyID, srs.StageThree)
}

func TestFailedWordChoiceRequiresClearModeAndTheFailedPrompt(t *testing.T) {
	ctx, db, store, state := startClearSession(t, "self_grade", "食べる")
	if _, err := store.Grade(ctx, state.ID, state.PromptID, false); err != nil {
		t.Fatal(err)
	}
	if err := store.ResetFailed(ctx, state.ID, state.PromptID+1); err == nil {
		t.Fatal("another prompt resolved the failed word")
	}
	if _, err := db.Exec("UPDATE review_sessions SET clear_mode = 0"); err != nil {
		t.Fatal(err)
	}
	if err := store.ResetFailed(ctx, state.ID, state.PromptID); err == nil {
		t.Fatal("normal review accepted a clear mode choice")
	}
	requireStage(t, db, state.VocabularyID, srs.StageTwo)
}

func TestSwitchingClearModeEndsTheActiveSession(t *testing.T) {
	ctx, _, store, state := startClearSession(t, "typed", "食べる")
	if err := store.SetClearMode(ctx, false); err != nil {
		t.Fatal(err)
	}
	sessionID, err := store.StartNormal(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sessionID == state.ID || loadState(t, ctx, store, sessionID).ClearMode {
		t.Fatal("review resumed in clear mode after it was turned off")
	}
}

func TestSpreadDueDividesReviewsEvenly(t *testing.T) {
	ctx, db := openReviewTestDatabase(t)
	for _, expression := range []string{"一", "二", "三", "四", "五", "六", "七", "八", "九", "十", "百", "千", "万", "円"} {
		insertDueVocabularyWithExpression(t, db, expression)
	}
	if _, err := db.Exec("UPDATE srs_states SET stage = 5 WHERE vocabulary_id = 1"); err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	if count, err := store.SpreadDue(ctx, 7); err != nil || count != 14 {
		t.Fatalf("SpreadDue() = %d, %v", count, err)
	}
	now := time.Now()
	for day := range 7 {
		if due, err := store.DueCount(ctx, now.AddDate(0, 0, day)); err != nil || due != 2*(day+1) {
			t.Fatalf("due by day %d = %d, %v; want %d", day, due, err, 2*(day+1))
		}
	}
	var lastWord int64
	if err := db.QueryRow("SELECT vocabulary_id FROM srs_states ORDER BY due_at DESC, vocabulary_id LIMIT 1").Scan(&lastWord); err != nil {
		t.Fatal(err)
	}
	if lastWord != 1 {
		t.Fatalf("best known word was not scheduled last: got %d", lastWord)
	}
}
