package vocabulary

import (
	"database/sql"
	"testing"

	"github.com/tomasmik/goi/internal/srs"
)

func insertAtStage(t *testing.T, db *sql.DB, stage srs.Stage) int64 {
	t.Helper()
	id := insertVocabulary(t, db, "active")
	if _, err := db.Exec("INSERT INTO srs_states (vocabulary_id, stage, due_at) VALUES (?, ?, 1)", id, stage); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDeleteNotStartedKeepsLearnedAndKnownWords(t *testing.T) {
	ctx, db := openTestDatabase(t)
	unlearned := insertVocabulary(t, db, "unlearned")
	known := insertVocabulary(t, db, "unlearned")
	if _, err := db.Exec("UPDATE vocabulary SET known_elsewhere_at = 1 WHERE id = ?", known); err != nil {
		t.Fatal(err)
	}
	learned := insertAtStage(t, db, srs.StageNew)

	if count, err := NewStore(db).DeleteNotStarted(ctx); err != nil || count != 1 {
		t.Fatalf("DeleteNotStarted() = %d, %v", count, err)
	}
	assertVocabularyDeleted(t, db, unlearned)
	assertVocabularyState(t, db, known, "unlearned", false, false)
	assertVocabularyState(t, db, learned, "active", true, false)
}

func TestClearBelowStage(t *testing.T) {
	for _, action := range []Action{ActionReset, ActionDelete} {
		t.Run(string(action), func(t *testing.T) {
			ctx, db := openTestDatabase(t)
			below := insertAtStage(t, db, srs.StageThree)
			atStage := insertAtStage(t, db, srs.StageFour)
			suspended := insertAtStage(t, db, srs.StageNew)
			store := NewStore(db)
			if err := store.ApplyAction(ctx, suspended, ActionSuspend); err != nil {
				t.Fatal(err)
			}

			if count, err := store.ClearBelowStage(ctx, srs.StageFour, action); err != nil || count != 1 {
				t.Fatalf("ClearBelowStage() = %d, %v", count, err)
			}
			if action == ActionDelete {
				assertVocabularyDeleted(t, db, below)
			} else {
				assertVocabularyState(t, db, below, "unlearned", false, false)
			}
			assertVocabularyState(t, db, atStage, "active", true, false)
			assertVocabularyState(t, db, suspended, "suspended", true, true)
		})
	}
}

func TestResetDifficultMovesOnlyActiveLeeches(t *testing.T) {
	ctx, db := openTestDatabase(t)
	difficult := insertAtStage(t, db, srs.StageFour)
	recovered := insertAtStage(t, db, srs.StageFour)
	if _, err := db.Exec(`
		INSERT INTO leech_states (vocabulary_id, active, ever_leech, marked_at)
		VALUES (?, 1, 1, 1), (?, 0, 1, NULL)`, difficult, recovered); err != nil {
		t.Fatal(err)
	}
	store := NewStore(db)
	if count, err := store.ResetDifficult(ctx); err != nil || count != 1 {
		t.Fatalf("ResetDifficult() = %d, %v", count, err)
	}
	assertVocabularyState(t, db, difficult, "unlearned", false, false)
	assertVocabularyState(t, db, recovered, "active", true, false)
	if count, err := store.CountDifficult(ctx); err != nil || count != 0 {
		t.Fatalf("CountDifficult() = %d, %v", count, err)
	}
}
