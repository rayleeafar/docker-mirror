package api

import (
	"github.com/go-chi/chi/v5"
)

// RegisterRoutes registers admin API routes on the given router.
func RegisterRoutes(r chi.Router, h *AdminHandler) {
	// User management
	r.Get("/api/users", h.ListUsers)
	r.Post("/api/users", h.CreateUser)
	r.Delete("/api/users/{id}", h.DeleteUser)

	// Cache policy management
	r.Get("/api/cache/policies", h.ListCachePolicies)
	r.Put("/api/cache/policies", h.SetCachePolicy)
	r.Delete("/api/cache/policies/{repository}", h.DeleteCachePolicy)

	// GC trigger
	r.Post("/api/cache/gc", h.TriggerGC)
	// Credential management (per-user, any authenticated user)
	r.Get("/api/credentials", h.GetCredential)
	r.Put("/api/credentials", h.SetCredential)
	r.Delete("/api/credentials", h.DeleteCredential)
}
