package clearing

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tomasmik/goi/internal/reviews"
	"github.com/tomasmik/goi/internal/srs"
	"github.com/tomasmik/goi/internal/vocabulary"
	internalweb "github.com/tomasmik/goi/internal/web"
)

const formLimit = 8 << 10

type Handler struct {
	vocabulary *vocabulary.Store
	reviews    *reviews.Store
	renderer   *internalweb.Renderer
}

type Page struct {
	Title      string
	CSRFToken  string
	Error      string
	Notice     string
	ClearMode  bool
	NotStarted int
	Difficult  int
	Due        int
	Stages     []StageOption
}

type StageOption struct {
	Stage    srs.Stage
	Label    string
	Count    int
	Selected bool
}

func NewHandler(vocabulary *vocabulary.Store, reviews *reviews.Store, renderer *internalweb.Renderer) *Handler {
	return &Handler{vocabulary: vocabulary, reviews: reviews, renderer: renderer}
}

func (h *Handler) Routes(router chi.Router) {
	router.Get("/settings/clear", h.get)
	router.Post("/settings/clear/mode", h.setMode)
	router.Post("/settings/clear/lessons", h.clear("deleted", func(r *http.Request) (int, error) {
		return h.vocabulary.DeleteNotStarted(r.Context())
	}))
	router.Post("/settings/clear/reviews", h.clear("cleared", func(r *http.Request) (int, error) {
		return h.vocabulary.ClearBelowStage(
			r.Context(), srs.Stage(formNumber(r, "stage")), vocabulary.Action(r.PostForm.Get("action")),
		)
	}))
	router.Post("/settings/clear/difficult", h.clear("moved", func(r *http.Request) (int, error) {
		return h.vocabulary.ResetDifficult(r.Context())
	}))
	router.Post("/settings/clear/spread", h.clear("spread", func(r *http.Request) (int, error) {
		return h.reviews.SpreadDue(r.Context(), formNumber(r, "days"))
	}))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusOK, "")
}

func (h *Handler) setMode(w http.ResponseWriter, r *http.Request) {
	if !h.parseForm(w, r) {
		return
	}
	if err := h.reviews.SetClearMode(r.Context(), r.PostForm.Get("enabled") == "1"); err != nil {
		internalweb.InternalError(w, r, "could not change clear mode", err)
		return
	}
	http.Redirect(w, r, "/settings/clear", http.StatusSeeOther)
}

func (h *Handler) clear(result string, apply func(*http.Request) (int, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.parseForm(w, r) {
			return
		}
		if r.PostForm.Get("confirmed") != "1" {
			h.render(w, r, http.StatusUnprocessableEntity, "Confirm the change before continuing.")
			return
		}
		count, err := apply(r)
		if err != nil {
			if message, ok := internalweb.UserErrorMessage(err); ok {
				h.render(w, r, http.StatusUnprocessableEntity, message)
				return
			}
			internalweb.InternalError(w, r, "could not clear words", err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/settings/clear?%s=%d", result, count), http.StatusSeeOther)
	}
}

func (h *Handler) parseForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, formLimit)
	if err := r.ParseForm(); err != nil {
		h.render(w, r, http.StatusBadRequest, "The form is too large or invalid.")
		return false
	}
	return true
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, message string) {
	page, err := h.page(r.Context())
	if err != nil {
		internalweb.InternalError(w, r, "could not load clear settings", err)
		return
	}
	page.CSRFToken = internalweb.CSRFToken(r)
	page.Error = message
	page.Notice = notice(r)
	h.renderer.RenderStatus(w, status, "clear-settings.html", page)
}

func (h *Handler) page(ctx context.Context) (Page, error) {
	page := Page{Title: "Clear", Stages: []StageOption{
		{Stage: srs.StageTwo, Label: "1 day"},
		{Stage: srs.StageThree, Label: "2 days"},
		{Stage: srs.StageFour, Label: "1 week", Selected: true},
		{Stage: srs.StageFive, Label: "2 weeks"},
		{Stage: srs.StageSix, Label: "1 month"},
		{Stage: srs.StageSeven, Label: "4 months"},
	}}
	var err error
	if page.ClearMode, err = h.reviews.ClearMode(ctx); err != nil {
		return Page{}, err
	}
	if page.Due, err = h.reviews.DueCount(ctx, time.Now()); err != nil {
		return Page{}, err
	}
	if page.NotStarted, err = h.vocabulary.CountNotStarted(ctx); err != nil {
		return Page{}, err
	}
	if page.Difficult, err = h.vocabulary.CountDifficult(ctx); err != nil {
		return Page{}, err
	}
	for index := range page.Stages {
		option := &page.Stages[index]
		if option.Count, err = h.vocabulary.CountBelowStage(ctx, option.Stage); err != nil {
			return Page{}, err
		}
	}
	return page, nil
}

func notice(r *http.Request) string {
	for _, result := range []struct{ name, message string }{
		{"deleted", "Words deleted: %d."},
		{"cleared", "Words cleared from reviews: %d."},
		{"moved", "Words moved back to lessons: %d."},
		{"spread", "Reviews spread out: %d."},
	} {
		if count, err := strconv.Atoi(r.URL.Query().Get(result.name)); err == nil {
			return fmt.Sprintf(result.message, count)
		}
	}
	return ""
}

func formNumber(r *http.Request, name string) int {
	value, _ := strconv.Atoi(r.PostForm.Get(name))
	return value
}
