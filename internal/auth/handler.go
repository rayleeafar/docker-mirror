package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

// ctxKey is used for storing auth values in the request context.
type ctxKey string

const ctxUsername ctxKey = "auth.username"

// ContextWithUsername stores the username in the request context.
func ContextWithUsername(ctx context.Context, username string) context.Context {
	return context.WithValue(ctx, ctxUsername, username)
}

// UsernameFromContext extracts the authenticated username from the context.
func UsernameFromContext(ctx context.Context) string {
	if u, ok := ctx.Value(ctxUsername).(string); ok {
		return u
	}
	return ""
}

// TokenHandler handles Docker registry auth token requests (the realm endpoint).
type TokenHandler struct {
	userStore *UserStore
	tokenSvc  *TokenService
	baseURL   string
}

// NewTokenHandler creates a new token handler.
func NewTokenHandler(userStore *UserStore, tokenSvc *TokenService, baseURL string) *TokenHandler {
	return &TokenHandler{
		userStore: userStore,
		tokenSvc:  tokenSvc,
		baseURL:   baseURL,
	}
}

// HandleToken handles GET /auth/token — the Docker registry auth token endpoint.
// Docker sends: GET /auth/token?account=<username>&service=<service>&scope=<scope>
// With Basic auth header containing the user's credentials.
func (h *TokenHandler) HandleToken(w http.ResponseWriter, r *http.Request) {
	account := r.URL.Query().Get("account")
	service := r.URL.Query().Get("service")
	scope := r.URL.Query().Get("scope")

	username, password, hasBasicAuth := r.BasicAuth()
	if !hasBasicAuth || username == "" {
		username = account
	}

	if username == "" {
		writeAuthError(w, h.realmURL(), service, scope, "no credentials provided")
		return
	}

	user, err := h.userStore.Authenticate(username, password)
	if err != nil {
		log.Warn().Err(err).Str("username", username).Msg("token auth failed")
		writeAuthError(w, h.realmURL(), service, scope, "authentication failed")
		return
	}

	var scopes []TokenScope
	if scope != "" {
		scopes = ParseScope(scope)
	}

	if len(scopes) == 0 {
		// Grant default scope for docker login verification
		scopes = []TokenScope{
			{
				Type:    "repository",
				Name:    "",
				Actions: []string{"pull", "push"},
			},
		}
	}

	// Admin users get full access on any scope
	if user.Role == "admin" {
		for i := range scopes {
			actions := scopes[i].Actions
			hasPullPush := false
			for _, a := range actions {
				if a == "pull" || a == "push" || a == "*" {
					hasPullPush = true
					break
				}
			}
			if !hasPullPush {
				scopes[i].Actions = append(scopes[i].Actions, "pull", "push")
			}
		}
	}

	tokenStr, err := h.tokenSvc.GenerateToken(user.Username, scopes)
	if err != nil {
		log.Error().Err(err).Str("username", username).Msg("failed to generate token")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	log.Debug().Str("username", username).Str("scope", scope).Msg("token issued")

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"token":        tokenStr,
		"access_token": tokenStr,
		"expires_in":   int(h.tokenSvc.expiry.Seconds()),
	})
}

// realmURL returns the token realm URL.
func (h *TokenHandler) realmURL() string {
	if h.baseURL != "" {
		return h.baseURL + "/auth/token"
	}
	return "/auth/token"
}

// Middleware returns an HTTP middleware that validates Bearer tokens
// for protected registry endpoints.
func (h *TokenHandler) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Public endpoints — no auth required
		if path == "/v2/" || path == "/v2" || path == "/api/health" || strings.HasPrefix(path, "/auth/") {
			next.ServeHTTP(w, r)
			return
		}

		authHeader := r.Header.Get("Authorization")

		// No Bearer token — return 401 with auth challenge
		if !strings.HasPrefix(authHeader, "Bearer ") {
			writeAuthChallenge(w, r)
			return
		}

		tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
		claims, err := h.tokenSvc.ValidateToken(tokenStr)
		if err != nil {
			log.Warn().Err(err).Msg("token validation failed")
			writeAuthChallenge(w, r)
			return
		}

		// Store username in context
		ctx := ContextWithUsername(r.Context(), claims.Subject)
		r = r.WithContext(ctx)

			// Credential endpoints are available to any authenticated user
			if strings.HasPrefix(path, "/api/credentials") {
				next.ServeHTTP(w, r)
				return
			}

		// For admin API routes, verify admin role
		if strings.HasPrefix(path, "/api/") {
			users, err := h.userStore.ListUsers()
			if err != nil {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			isAdmin := false
			for _, u := range users {
				if u.Username == claims.Subject && u.Role == "admin" {
					isAdmin = true
					break
				}
			}
			if !isAdmin {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// writeAuthChallenge sends a 401 with the Docker registry auth challenge.
func writeAuthChallenge(w http.ResponseWriter, r *http.Request) {
	scope := extractScopeFromPath(r)

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	realm := fmt.Sprintf("%s://%s/auth/token", scheme, r.Host)

	authHeader := fmt.Sprintf(`Bearer realm="%s",service="docker-mirror"`, realm)
	if scope != "" {
		authHeader += fmt.Sprintf(`,scope="%s"`, scope)
	}

	w.Header().Set("Www-Authenticate", authHeader)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"errors": []map[string]string{
			{"code": "UNAUTHORIZED", "message": "authentication required"},
		},
	})
}

// writeAuthError writes a 401 with auth error details.
func writeAuthError(w http.ResponseWriter, realm, service, scope, message string) {
	authHeader := fmt.Sprintf(`Bearer realm="%s",service="%s"`, realm, service)
	if scope != "" {
		authHeader += fmt.Sprintf(`,scope="%s"`, scope)
	}

	w.Header().Set("Www-Authenticate", authHeader)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"errors": []map[string]string{
			{"code": "UNAUTHORIZED", "message": message},
		},
	})
}

// extractScopeFromPath determines the Docker registry scope from the request path.
func extractScopeFromPath(r *http.Request) string {
	path := r.URL.Path

	if strings.HasPrefix(path, "/v2/") {
		rest := strings.TrimPrefix(path, "/v2/")
		parts := strings.Split(rest, "/")

		if len(parts) >= 3 {
			typeIdx := -1
			for i, p := range parts {
				if p == "blobs" || p == "manifests" {
					typeIdx = i
					break
				}
			}
			if typeIdx > 0 {
				name := strings.Join(parts[:typeIdx], "/")
				action := "pull"
				if r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
					action = "pull,push"
				}
				return fmt.Sprintf("repository:%s:%s", name, action)
			}
		}

		// For /v2/_catalog
		if strings.HasSuffix(path, "_catalog") {
			return "registry:catalog:*"
		}
	}

	return ""
}
