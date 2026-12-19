package captureapi

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tomasmik/goi/internal/dictionary/jmdict"
	internalweb "github.com/tomasmik/goi/internal/web"
)

const (
	dictionaryQueryRuneLimit = 200
	dictionaryCandidateLimit = 5
	dictionaryMeaningLimit   = 8
)

type dictionaryCandidate struct {
	EntrySequence int64             `json:"entry_sequence"`
	Written       string            `json:"written"`
	Reading       string            `json:"reading"`
	GlobalRank    *int              `json:"global_rank"`
	NovelRank     *int              `json:"novel_rank"`
	Meanings      []string          `json:"meanings"`
	Senses        []dictionarySense `json:"senses"`
}

type dictionarySense struct {
	PartsOfSpeech []string `json:"parts_of_speech"`
	Meanings      []string `json:"meanings"`
}

type dictionaryResponse struct {
	Query      string                `json:"query"`
	State      jmdict.MatchState     `json:"state"`
	Candidates []dictionaryCandidate `json:"candidates"`
}

func (h *Handler) lookupDictionary(w http.ResponseWriter, r *http.Request) {
	if !h.authorize(w, r) {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("expression"))
	if query == "" || !utf8.ValidString(query) || utf8.RuneCountInString(query) > dictionaryQueryRuneLimit {
		writeAPIError(w, http.StatusUnprocessableEntity, "invalid_expression", "expression must contain 1 to 200 characters")
		return
	}
	match, err := h.dictionary.Lookup(r.Context(), query, "")
	if err != nil {
		if errors.Is(err, jmdict.ErrUnavailable) {
			writeAPIError(w, http.StatusServiceUnavailable, "dictionary_unavailable", "dictionary is unavailable")
			return
		}
		internalweb.LogError(r, "could not look up extension dictionary entry", err)
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "could not look up word")
		return
	}
	writeJSON(w, http.StatusOK, dictionaryResult(query, match))
}

func dictionaryResult(query string, match jmdict.Match) dictionaryResponse {
	result := dictionaryResponse{Query: query, State: match.State, Candidates: []dictionaryCandidate{}}
	for _, candidate := range match.Candidates {
		if len(result.Candidates) >= dictionaryCandidateLimit {
			break
		}
		meanings, senses := dictionarySenses(candidate.Senses)
		if len(meanings) == 0 {
			continue
		}
		result.Candidates = append(result.Candidates, dictionaryCandidate{
			EntrySequence: candidate.EntrySequence,
			Written:       candidate.Written,
			Reading:       candidate.Reading,
			GlobalRank:    candidate.GlobalRank,
			NovelRank:     candidate.NovelRank,
			Meanings:      meanings,
			Senses:        senses,
		})
	}
	if len(result.Candidates) == 0 {
		result.State = jmdict.MatchNone
	} else if len(result.Candidates) == 1 {
		result.State = jmdict.MatchReady
	} else {
		result.State = jmdict.MatchAmbiguous
	}
	return result
}

func dictionarySenses(senses []jmdict.Sense) ([]string, []dictionarySense) {
	var meanings []string
	var details []dictionarySense
	count := 0
	for _, sense := range senses {
		var senseMeanings []string
		for _, gloss := range sense.Glosses {
			meaning := strings.TrimSpace(gloss.Text)
			if count == dictionaryMeaningLimit || meaning == "" || (gloss.Language != "" && gloss.Language != "eng") || slices.Contains(senseMeanings, meaning) {
				continue
			}
			count++
			senseMeanings = append(senseMeanings, meaning)
			if !slices.Contains(meanings, meaning) {
				meanings = append(meanings, meaning)
			}
		}
		if len(senseMeanings) > 0 {
			details = append(details, dictionarySense{PartsOfSpeech: append([]string{}, sense.PartsOfSpeech...), Meanings: senseMeanings})
		}
	}
	return meanings, details
}
