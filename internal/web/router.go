package web

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"swedishCards/internal/mcpserver"
)

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// Health check — always 200, no auth (used by Fly checks).
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// MCP endpoint for AI agents. It has its own token, and unlike the web UI
	// it is not served at all when no token is configured.
	if s.cfg.MCPToken != "" {
		r.With(bearerAuth(s.cfg.MCPToken)).Handle("/mcp", mcpserver.Handler(s.store))
	}

	// Everything below this point requires basic auth when BASIC_USER/
	// BASIC_PASS are set (no-op otherwise, so local dev is unchanged).
	// Routes live in a Group so the middleware applies only to them.
	r.Group(func(r chi.Router) {
		r.Use(basicAuth(s.cfg.BasicUser, s.cfg.BasicPass))

		r.Get("/", s.handleHome)
		r.Get("/import", s.handleImportGet)
		r.Post("/import", s.handleImportPost)
		r.Get("/answers", s.handleAnswersGet)
		r.Post("/answers", s.handleAnswersPost)
		r.Get("/cards", s.handleCardsList)

		r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(StaticFS()))))

		r.Get("/review", s.handleReview)
		r.Post("/review/{id}", s.handleReviewPost)
		r.Post("/review/{id}/delete", s.handleReviewDelete)

		r.Get("/stats", s.handleStats)

		r.Get("/settings", s.handleSettingsGet)
		r.Post("/settings", s.handleSettingsPost)
		r.Post("/settings/extend", s.handleSettingsExtend)

		r.Get("/cards/{id}/edit", s.handleCardEditGet)
		r.Post("/cards/{id}/edit", s.handleCardEditPost)
		r.Post("/cards/{id}/delete", s.handleCardDelete)
		r.Post("/cards/{id}/improve", s.handleImprove)
		r.Post("/cards/{id}/improve/accept", s.handleImproveAccept)
		r.Post("/cards/bulk-delete", s.handleCardsBulkDelete)

		r.Post("/entries/{id}/typo-accept", s.handleTypoAccept)
		r.Post("/entries/{id}/typo-dismiss", s.handleTypoDismiss)

		r.Post("/admin/enrich-pending", s.handleAdminEnrichPending)
	})

	return r
}
