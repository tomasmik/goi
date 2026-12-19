package mining

import (
	"context"
	"errors"
	"testing"

	"github.com/tomasmik/goi/internal/dictionary/jmdict"
)

type fakeDictionaryLookup struct {
	matches    map[string]jmdict.Match
	match      jmdict.Match
	err        error
	calls      int
	expression string
	reading    string
}

func (f *fakeDictionaryLookup) Lookup(_ context.Context, expression, reading string) (jmdict.Match, error) {
	f.calls++
	f.expression = expression
	f.reading = reading
	if f.matches != nil {
		return f.matches[expression], f.err
	}
	return f.match, f.err
}

func TestLookupEnrichmentConvertsLiveDictionaryCandidates(t *testing.T) {
	lookup := &fakeDictionaryLookup{match: jmdict.Match{
		State: jmdict.MatchReady,
		Candidates: []jmdict.Candidate{{
			EntrySequence: 123,
			Written:       "開ける",
			Reading:       "あける",
			Priority:      1,
			Senses: []jmdict.Sense{{
				Number:        1,
				PartsOfSpeech: []string{"Ichidan verb"},
				Glosses:       []jmdict.Gloss{{Text: "to open", Language: "eng"}},
			}},
		}},
	}}

	result := lookupEnrichment(context.Background(), lookup, Capture{Expression: "開ける"})

	if lookup.expression != "開ける" || lookup.reading != "" {
		t.Fatalf("lookup arguments = %q, %q", lookup.expression, lookup.reading)
	}
	if result.State != EnrichmentReady || len(result.Candidates) != 1 {
		t.Fatalf("enrichment = %#v", result)
	}
	candidate := result.Candidates[0]
	if candidate.EntrySequence != 123 || candidate.Reading != "あける" || candidateMeanings(candidate)[0] != "to open" {
		t.Fatalf("candidate = %#v", candidate)
	}
}

func TestLookupEnrichmentKeepsManualEntryAvailableOnFailure(t *testing.T) {
	result := lookupEnrichment(context.Background(), &fakeDictionaryLookup{err: errors.New("offline")}, Capture{Expression: "猫"})
	if result.State != EnrichmentFailed || len(result.Candidates) != 0 {
		t.Fatalf("enrichment = %#v", result)
	}
}

func TestCandidateAcceptanceUsesStableIdentity(t *testing.T) {
	enrichment := Enrichment{Candidates: []jmdict.Candidate{
		{Written: "開く", Reading: "あく", Senses: []jmdict.Sense{{Glosses: []jmdict.Gloss{{Text: "to open", Language: "eng"}}}}},
		{Written: "空く", Reading: "あく", Senses: []jmdict.Sense{{Glosses: []jmdict.Gloss{{Text: "to become empty", Language: "eng"}}}}},
	}}
	candidate, err := candidateAcceptanceFor(enrichment, candidateID(enrichment.Candidates[1]), "")
	if err != nil {
		t.Fatal(err)
	}
	if candidate.written != "空く" || candidate.reading != "あく" || len(candidate.meanings) != 1 || candidate.meanings[0] != "to become empty" {
		t.Fatalf("candidate = %#v", candidate)
	}
	if _, err := candidateAcceptanceFor(enrichment, "unknown", ""); !errors.Is(err, ErrStaleEnrichment) {
		t.Fatalf("stale candidate error = %v", err)
	}
}

func TestCandidateExpressionDefaultsUsuallyKanaWordsToKana(t *testing.T) {
	usuallyKana := jmdict.Candidate{Written: "丁度", Reading: "ちょうど", Senses: []jmdict.Sense{{UsuallyKana: true}}}
	usuallyKanji := jmdict.Candidate{Written: "猫", Reading: "ねこ", Senses: []jmdict.Sense{{}}}
	kanaSpelling := jmdict.Candidate{Written: "キレイ", Reading: "きれい", Senses: []jmdict.Sense{{UsuallyKana: true}}}
	for _, test := range []struct {
		candidate jmdict.Candidate
		writeAs   string
		want      string
	}{
		{usuallyKana, "", "ちょうど"},
		{usuallyKana, writeAsWritten, "丁度"},
		{usuallyKanji, "", "猫"},
		{usuallyKanji, writeAsKana, "ねこ"},
		{kanaSpelling, writeAsKana, "キレイ"},
	} {
		if got := candidateExpression(test.candidate, test.writeAs); got != test.want {
			t.Errorf("candidateExpression(%s, %q) = %s, want %s", test.candidate.Written, test.writeAs, got, test.want)
		}
	}
}

func TestSelectedCandidateIDPrecedence(t *testing.T) {
	first := jmdict.Candidate{EntrySequence: 1, Written: "生", Reading: "なま"}
	second := jmdict.Candidate{EntrySequence: 2, Written: "生", Reading: "せい"}
	candidates := []jmdict.Candidate{first, second}
	suggested := int64(2)
	capture := Capture{SuggestedEntrySequence: &suggested}

	if id, stale := selectedCandidateID(candidates, Capture{}, detailForm{}); id != candidateID(first) || stale {
		t.Fatalf("default = %q, %t, want first candidate", id, stale)
	}
	if id, _ := selectedCandidateID(candidates, capture, detailForm{}); id != candidateID(second) {
		t.Fatalf("suggested = %q, want second candidate", id)
	}
	submitted := detailForm{submitted: true, candidateID: candidateID(first)}
	if id, stale := selectedCandidateID(candidates, capture, submitted); id != candidateID(first) || stale {
		t.Fatalf("submitted = %q, %t, want first candidate", id, stale)
	}
	gone := detailForm{submitted: true, candidateID: "gone"}
	if id, stale := selectedCandidateID(candidates, capture, gone); id != candidateID(second) || !stale {
		t.Fatalf("stale submission = %q, %t, want suggested candidate and stale", id, stale)
	}
}
