package mining

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/tomasmik/goi/internal/dictionary/jmdict"
)

type EnrichmentView struct {
	State          EnrichmentState
	Heading        string
	Message        string
	Candidates     []CandidateView
	StaleCandidate bool
}

type CandidateView struct {
	ID                 string
	Revision           int64
	Written            string
	Pronunciation      string
	Meanings           string
	MeaningList        []string
	MeaningSummary     string
	Notes              string
	AllowSparse        bool
	ExampleSentence    string
	ExampleTranslation string
	ExampleTarget      string
	PartsOfSpeech      string
	GlobalRank         string
	NovelRank          string
	GlobalRankLabel    string
	NovelRankLabel     string
	UsuallyKana        bool
	WriteAs            []WriteAsOption
	Selected           bool
}

// WriteAsOption is one form a card can be saved under; candidates without a
// separate kana form have a single unnamed option.
type WriteAsOption struct {
	Value                string
	Expression           string
	Checked              bool
	ExistingVocabularyID int64
}

func newEnrichmentView(enrichment Enrichment, capture Capture, form detailForm) EnrichmentView {
	view := EnrichmentView{State: enrichment.State}
	switch enrichment.State {
	case EnrichmentReady:
		view.Heading = "Add to vocabulary"
		view.Message = "Check the reading and meaning."
	case EnrichmentAmbiguous:
		view.Heading = "Which entry fits this sentence?"
		view.Message = "Choose the reading and meaning that match the captured sentence."
	case EnrichmentNoMatch:
		view.Heading = "No match found"
		view.Message = "Edit the word or enter the reading and meaning below."
	default:
		view.State = EnrichmentFailed
		view.Heading = "Dictionary unavailable"
		view.Message = "Enter the reading and meaning below."
	}
	var selectedID string
	selectedID, view.StaleCandidate = selectedCandidateID(enrichment.Candidates, capture, form)
	for _, candidate := range enrichment.Candidates {
		view.Candidates = append(view.Candidates, newCandidateView(candidate, capture, form, selectedID))
	}
	return view
}

// selectedCandidateID prefers the candidate the user submitted, then the one
// the extension suggested, then the first. stale reports a submitted
// candidate that is no longer offered.
func selectedCandidateID(candidates []jmdict.Candidate, capture Capture, form detailForm) (id string, stale bool) {
	if len(candidates) == 0 {
		return "", form.submitted && form.candidateID != ""
	}
	if form.submitted && form.candidateID != "" {
		if slices.ContainsFunc(candidates, func(candidate jmdict.Candidate) bool { return candidateID(candidate) == form.candidateID }) {
			return form.candidateID, false
		}
		stale = true
	}
	if capture.SuggestedEntrySequence != nil {
		for _, candidate := range candidates {
			if candidate.EntrySequence == *capture.SuggestedEntrySequence {
				return candidateID(candidate), stale
			}
		}
	}
	return candidateID(candidates[0]), stale
}

func newCandidateView(candidate jmdict.Candidate, capture Capture, form detailForm, selectedID string) CandidateView {
	id := candidateID(candidate)
	meanings := candidateMeanings(candidate)
	view := CandidateView{
		ID:              id,
		Revision:        capture.Revision,
		Written:         cmp.Or(candidate.Written, capture.Expression),
		Pronunciation:   candidate.Reading,
		Meanings:        strings.Join(meanings, "\n"),
		MeaningList:     meanings,
		MeaningSummary:  summarizeMeanings(meanings),
		PartsOfSpeech:   strings.Join(candidatePartsOfSpeech(candidate), " · "),
		ExampleSentence: capture.ContextText,
		ExampleTarget:   capture.RawText,
		UsuallyKana:     usuallyKana(candidate),
		Selected:        id == selectedID,
	}
	view.GlobalRank, view.GlobalRankLabel = frequencyBadge("Global", candidate.GlobalRank)
	view.NovelRank, view.NovelRankLabel = frequencyBadge("Novel", candidate.NovelRank)
	if strings.TrimSpace(view.ExampleTarget) == "" {
		view.ExampleTarget = capture.Expression
	}
	submitted := form.submitted && form.candidateID == id
	writeAs := ""
	if submitted {
		writeAs = form.writeAs
	}
	if offersKana(candidate) {
		useKana := candidateExpression(candidate, writeAs) == candidate.Reading
		view.WriteAs = []WriteAsOption{
			{Value: writeAsWritten, Expression: candidate.Written, Checked: !useKana},
			{Value: writeAsKana, Expression: candidate.Reading, Checked: useKana},
		}
	} else {
		view.WriteAs = []WriteAsOption{{Expression: view.Written, Checked: true}}
	}
	if submitted {
		view.Revision = form.revision
		view.Pronunciation = form.pronunciation
		view.Meanings = form.meanings
		view.MeaningList = splitMeanings(form.meanings)
		view.MeaningSummary = summarizeMeanings(view.MeaningList)
		view.Notes = form.notes
		view.ExampleSentence = form.exampleSentence
		view.ExampleTranslation = form.exampleTranslation
		view.ExampleTarget = form.exampleTarget
	}
	return view
}

func frequencyBadge(corpus string, rank *int) (string, string) {
	if rank == nil {
		return "—", "Jiten " + corpus + ": no rank available"
	}
	return fmt.Sprintf("%03d", *rank), fmt.Sprintf("Jiten %s rank %d; lower means more frequent", corpus, *rank)
}

func summarizeMeanings(meanings []string) string {
	const visibleMeanings = 3
	if len(meanings) <= visibleMeanings {
		return strings.Join(meanings, " · ")
	}
	return strings.Join(meanings[:visibleMeanings], " · ") + " · …"
}

func splitMeanings(value string) []string {
	var meanings []string
	for _, meaning := range strings.Split(value, "\n") {
		meanings = appendUnique(meanings, meaning)
	}
	return meanings
}

func candidateMeanings(candidate jmdict.Candidate) []string {
	var values []string
	for _, sense := range candidate.Senses {
		for _, gloss := range sense.Glosses {
			if gloss.Language == "" || gloss.Language == "eng" {
				values = appendUnique(values, gloss.Text)
			}
		}
	}
	return values
}

func candidatePartsOfSpeech(candidate jmdict.Candidate) []string {
	var values []string
	for _, sense := range candidate.Senses {
		for _, value := range sense.PartsOfSpeech {
			values = appendUnique(values, value)
		}
	}
	return values
}

func appendUnique(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}
