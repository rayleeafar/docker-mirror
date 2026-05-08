package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/harness/docker-mirror/internal/auth"
	"github.com/harness/docker-mirror/internal/cache"
	"github.com/rs/zerolog/log"
)

// AdminHandler handles admin API endpoints.
type AdminHandler struct {
	userStore   *auth.UserStore
	cacheMgr    *cache.Manager
}

// NewAdminHandler creates a new AdminHandler.
func NewAdminHandler(userStore *auth.UserStore, cacheMgr *cache.Manager) *AdminHandler {
	return &AdminHandler{
		userStore: userStore,
		cacheMgr: cacheMgr,
	}
}

// --- User Management ---

type createUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// ListUsers handles GET /api/users.
func (h *AdminHandler) ListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := h.userStore.ListUsers()
	if err != nil {
		log.Error().Err(err).Msg("list users")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list users"})
		return
	}

	if users == nil {
		users = []auth.User{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"users": users,
	})
}

// CreateUser handles POST /api/users.
func (h *AdminHandler) CreateUser(w http.ResponseWriter, r *http.Request) {
	var req createUserRequest
	if err := parseJSONorForm(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username is required"})
		return
	}
	if req.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "password is required"})
		return
	}

	user, err := h.userStore.CreateUser(req.Username, req.Password, "user")
	if err != nil {
		log.Error().Err(err).Str("username", req.Username).Msg("create user failed")
		writeJSON(w, http.StatusConflict, map[string]string{"error": "username already exists"})
		return
	}

	log.Info().Str("username", user.Username).Int64("id", user.ID).Msg("user created via API")

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"user": user,
	})
}

// DeleteUser handles DELETE /api/users/{id}.
func (h *AdminHandler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user id"})
		return
	}

	if err := h.userStore.DeleteUser(id); err != nil {
		log.Error().Err(err).Int64("id", id).Msg("delete user failed")
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	log.Info().Int64("id", id).Msg("user deleted via API")

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// --- Cache Policy Management ---

type setPolicyRequest struct {
	Repository string `json:"repository"`
	TTLSeconds int    `json:"ttl_seconds"`
}

// ListCachePolicies handles GET /api/cache/policies.
func (h *AdminHandler) ListCachePolicies(w http.ResponseWriter, r *http.Request) {
	policies, err := h.cacheMgr.ListCachePolicies()
	if err != nil {
		log.Error().Err(err).Msg("list cache policies")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list cache policies"})
		return
	}

	if policies == nil {
		policies = []cache.CachePolicy{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"policies":      policies,
		"default_ttl":   int(h.cacheMgr.DefaultTTL().Seconds()),
	})
}

// SetCachePolicy handles PUT /api/cache/policies.
func (h *AdminHandler) SetCachePolicy(w http.ResponseWriter, r *http.Request) {
	var req setPolicyRequest
	if err := parsePolicyForm(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	req.Repository = strings.TrimSpace(req.Repository)
	if req.Repository == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository is required"})
		return
	}
	if req.TTLSeconds < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ttl_seconds must be >= 0"})
		return
	}

	if err := h.cacheMgr.SetCachePolicy(req.Repository, req.TTLSeconds); err != nil {
		log.Error().Err(err).Str("repository", req.Repository).Msg("set cache policy failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to set cache policy"})
		return
	}

	log.Info().Str("repository", req.Repository).Int("ttl_seconds", req.TTLSeconds).Msg("cache policy set via API")

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// DeleteCachePolicy handles DELETE /api/cache/policies/{repository}.
func (h *AdminHandler) DeleteCachePolicy(w http.ResponseWriter, r *http.Request) {
	repository := chi.URLParam(r, "repository")

	if err := h.cacheMgr.DeleteCachePolicy(repository); err != nil {
		log.Error().Err(err).Str("repository", repository).Msg("delete cache policy failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete cache policy"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// parseJSONorForm parses the request body as JSON or form data into the target struct.
// Fields are tagged with "json" for JSON parsing and looked up by field name for form data.
func parseJSONorForm(r *http.Request, req *createUserRequest) error {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		return json.NewDecoder(r.Body).Decode(req)
	}
	// Form data
	if err := r.ParseForm(); err != nil {
		return err
	}
	req.Username = r.FormValue("username")
	req.Password = r.FormValue("password")
	return nil
}

// parsePolicyForm parses a setPolicyRequest from either JSON or form data.
func parsePolicyForm(r *http.Request, req *setPolicyRequest) error {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		return json.NewDecoder(r.Body).Decode(req)
	}
	// Form data
	if err := r.ParseForm(); err != nil {
		return err
	}
	req.Repository = r.FormValue("repository")
	ttlStr := r.FormValue("ttl_seconds")
	if ttlStr != "" {
		ttl, err := strconv.Atoi(ttlStr)
		if err != nil {
			return fmt.Errorf("invalid ttl_seconds: %w", err)
		}
		req.TTLSeconds = ttl
	}
	return nil
}

// TriggerGC handles POST /api/cache/gc — triggers a manual garbage collection pass.
func (h *AdminHandler) TriggerGC(w http.ResponseWriter, r *http.Request) {
	log.Info().Msg("manual GC triggered via API")
	h.cacheMgr.RunGC()
	writeJSON(w, http.StatusOK, map[string]string{"status": "gc completed"})
}


// --- Credential Management (per-user, any authenticated user) ---

type setCredentialRequest struct {
	HubUsername string `json:"hub_username"`
	HubToken    string `json:"hub_token"`
}

// SetCredential handles PUT /api/credentials — saves Docker Hub credentials for the authenticated user.
func (h *AdminHandler) SetCredential(w http.ResponseWriter, r *http.Request) {
	username := auth.UsernameFromContext(r.Context())
	if username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
		return
	}

	user, err := h.userStore.GetUserByUsername(username)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	var req setCredentialRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	if req.HubUsername == "" || req.HubToken == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hub_username and hub_token are required"})
		return
	}

	if err := h.userStore.SetCredential(user.ID, req.HubUsername, req.HubToken); err != nil {
		log.Error().Err(err).Str("username", username).Msg("set credential failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save credentials"})
		return
	}

	log.Info().Str("username", username).Str("hub_username", req.HubUsername).Msg("Docker Hub credentials saved via API")

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// GetCredential handles GET /api/credentials — returns whether credentials are configured (without token).
func (h *AdminHandler) GetCredential(w http.ResponseWriter, r *http.Request) {
	username := auth.UsernameFromContext(r.Context())
	if username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
		return
	}

	user, err := h.userStore.GetUserByUsername(username)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	cred, err := h.userStore.GetCredentialInfo(user.ID)
	if err != nil {
		log.Error().Err(err).Str("username", username).Msg("get credential failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get credentials"})
		return
	}

	if cred == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"has_credentials": false,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"has_credentials": true,
		"hub_username":    cred.HubUsername,
	})
}

// DeleteCredential handles DELETE /api/credentials — removes Docker Hub credentials.
func (h *AdminHandler) DeleteCredential(w http.ResponseWriter, r *http.Request) {
	username := auth.UsernameFromContext(r.Context())
	if username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
		return
	}

	user, err := h.userStore.GetUserByUsername(username)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	if err := h.userStore.DeleteCredential(user.ID); err != nil {
		log.Error().Err(err).Str("username", username).Msg("delete credential failed")
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no credentials found"})
		return
	}

	log.Info().Str("username", username).Msg("Docker Hub credentials deleted via API")

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}


// --- Credential Management (per-user, any authenticated user) ---

type setCredentialRequest struct {
	HubUsername string `json:"hub_username"`
	HubToken    string `json:"hub_token"`
}

// SetCredential handles PUT /api/credentials — saves Docker Hub credentials for the authenticated user.
func (h *AdminHandler) SetCredential(w http.ResponseWriter, r *http.Request) {
	username := auth.UsernameFromContext(r.Context())
	if username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
		return
	}

	user, err := h.userStore.GetUserByUsername(username)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	var req setCredentialRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	if req.HubUsername == "" || req.HubToken == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hub_username and hub_token are required"})
		return
	}

	if err := h.userStore.SetCredential(user.ID, req.HubUsername, req.HubToken); err != nil {
		log.Error().Err(err).Str("username", username).Msg("set credential failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save credentials"})
		return
	}

	log.Info().Str("username", username).Str("hub_username", req.HubUsername).Msg("Docker Hub credentials saved via API")

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// GetCredential handles GET /api/credentials — returns whether credentials are configured (without token).
func (h *AdminHandler) GetCredential(w http.ResponseWriter, r *http.Request) {
	username := auth.UsernameFromContext(r.Context())
	if username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
		return
	}

	user, err := h.userStore.GetUserByUsername(username)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	cred, err := h.userStore.GetCredentialInfo(user.ID)
	if err != nil {
		log.Error().Err(err).Str("username", username).Msg("get credential failed")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get credentials"})
		return
	}

	if cred == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"has_credentials": false,
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"has_credentials": true,
		"hub_username":    cred.HubUsername,
	})
}

// DeleteCredential handles DELETE /api/credentials — removes Docker Hub credentials.
func (h *AdminHandler) DeleteCredential(w http.ResponseWriter, r *http.Request) {
	username := auth.UsernameFromContext(r.Context())
	if username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
		return
	}

	user, err := h.userStore.GetUserByUsername(username)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	if err := h.userStore.DeleteCredential(user.ID); err != nil {
		log.Error().Err(err).Str("username", username).Msg("delete credential failed")
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no credentials found"})
		return
	}

	log.Info().Str("username", username).Msg("Docker Hub credentials deleted via API")

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
