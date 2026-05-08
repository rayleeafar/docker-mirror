package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/harness/docker-mirror/internal/auth"
	"github.com/harness/docker-mirror/internal/cache"
	"github.com/rs/zerolog/log"
)

// Server handles the web UI.
type Server struct {
	templates    *template.Template
	tokenURL     string
	cookieSecret []byte
	userStore    *auth.UserStore
	cacheMgr     *cache.Manager
	upstreamURL  string
}

// NewServer creates a new web UI server.
func NewServer(templateDir, tokenURL, cookieSecret string, userStore *auth.UserStore, cacheMgr *cache.Manager, upstreamURL string) (*Server, error) {
	tmpl, err := template.ParseGlob(templateDir + "/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}

	return &Server{
		templates:    tmpl,
		tokenURL:     tokenURL,
		cookieSecret: []byte(cookieSecret),
		userStore:    userStore,
		cacheMgr:     cacheMgr,
		upstreamURL:  upstreamURL,
	}, nil
}

// pageData holds common data for all page templates.
type pageData struct {
	Title      string
	Username   string
	Error      string
	Users      []auth.User
	Policies   []cache.CachePolicy
	DefaultTTL int
	Content    template.HTML

	// Dashboard-specific fields
	CacheSize        int64
	CacheSizeHuman   string
	CacheBlobs       int64
	CacheManifests   int64
	CacheRepos       int64
	CacheHits        int64
	CacheMisses      int64
	HitRatio         float64
	UptimeSeconds    int64
	UptimeHuman      string
	UpstreamOK       bool
	DiskUsageBytes   int64
	DiskUsageHuman   string
	StoragePath      string
}

// LoginPage handles GET /admin/login.
func (s *Server) LoginPage(w http.ResponseWriter, r *http.Request) {
	s.renderPage(w, "login.html", pageData{Title: "Login"})
}

// LoginSubmit handles POST /admin/login.
func (s *Server) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	if username == "" || password == "" {
		s.renderPage(w, "login.html", pageData{Title: "Login", Error: "Username and password required"})
		return
	}

	token, err := s.authenticate(username, password)
	if err != nil {
		log.Warn().Err(err).Str("username", username).Msg("web login failed")
		s.renderPage(w, "login.html", pageData{Title: "Login", Error: "Invalid credentials"})
		return
	}

	s.setSessionCookie(w, username, token)
	http.Redirect(w, r, "/admin/", http.StatusFound)
}

// Logout handles GET /admin/logout.
func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:    "session",
		Value:   "",
		Path:    "/",
		Expires: time.Unix(0, 0),
	})
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

// DashboardPage handles GET /admin/.
func (s *Server) DashboardPage(w http.ResponseWriter, r *http.Request) {
	username := s.getUsername(r)

	stats := s.cacheMgr.GetStats()

	var hitRatio float64
	total := stats.HitCount + stats.MissCount
	if total > 0 {
		hitRatio = float64(stats.HitCount) / float64(total) * 100
	}

	upstreamOK := s.checkUpstream()

	diskUsage := s.diskUsage()

	data := pageData{
		Title:           "Dashboard",
		Username:        username,
		CacheSize:       stats.TotalSize,
		CacheSizeHuman:  humanBytes(stats.TotalSize),
		CacheBlobs:      stats.TotalBlobs,
		CacheManifests:  stats.TotalManifests,
		CacheRepos:      stats.ReposCount,
		CacheHits:       stats.HitCount,
		CacheMisses:     stats.MissCount,
		HitRatio:        hitRatio,
		UptimeSeconds:   stats.UptimeSeconds,
		UptimeHuman:     formatDuration(stats.UptimeSeconds),
		UpstreamOK:      upstreamOK,
		DiskUsageBytes:  diskUsage,
		DiskUsageHuman:  humanBytes(diskUsage),
		StoragePath:     s.cacheMgr.Store().RootPath(),
	}

	s.renderPage(w, "dashboard.html", data)
}

// UsersPage handles GET /admin/users.
func (s *Server) UsersPage(w http.ResponseWriter, r *http.Request) {
	username := s.getUsername(r)
	users, err := s.userStore.ListUsers()
	if err != nil {
		log.Error().Err(err).Msg("list users for page")
	}
	if users == nil {
		users = []auth.User{}
	}
	s.renderPage(w, "users.html", pageData{Title: "Users", Username: username, Users: users})
}

// UsersListFragment handles GET /admin/users/list — returns an HTML fragment for HTMX.
func (s *Server) UsersListFragment(w http.ResponseWriter, r *http.Request) {
	users, err := s.userStore.ListUsers()
	if err != nil {
		log.Error().Err(err).Msg("list users for fragment")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.renderPage(w, "users_list.html", pageData{Users: users})
}

// CachePage handles GET /admin/cache.
func (s *Server) CachePage(w http.ResponseWriter, r *http.Request) {
	username := s.getUsername(r)
	policies, _ := s.cacheMgr.ListCachePolicies()
	if policies == nil {
		policies = []cache.CachePolicy{}
	}
	s.renderPage(w, "cache.html", pageData{
		Title:      "Cache Settings",
		Username:   username,
		Policies:   policies,
		DefaultTTL: int(s.cacheMgr.DefaultTTL().Seconds()),
	})
}

// CachePoliciesListFragment handles GET /admin/cache/policies/list — returns an HTML fragment for HTMX.
func (s *Server) CachePoliciesListFragment(w http.ResponseWriter, r *http.Request) {
	username := s.getUsername(r)
	policies, err := s.cacheMgr.ListCachePolicies()
	if err != nil {
		log.Error().Err(err).Msg("list cache policies for fragment")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if policies == nil {
		policies = []cache.CachePolicy{}
	}
	s.renderPage(w, "cache_policies.html", pageData{
		Username:   username,
		Policies:   policies,
		DefaultTTL: int(s.cacheMgr.DefaultTTL().Seconds()),
	})
}

func (s *Server) authenticate(username, password string) (string, error) {
	req, err := http.NewRequest("GET", s.tokenURL, nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(username, password)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("authentication failed: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", err
	}

	return result.Token, nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, username, token string) {
	data := fmt.Sprintf("%s|%s", username, token)
	mac := hmac.New(sha256.New, s.cookieSecret)
	mac.Write([]byte(data))
	sig := hex.EncodeToString(mac.Sum(nil))
	cookieValue := fmt.Sprintf("%s|%s", data, sig)

	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    cookieValue,
		Path:     "/admin",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   86400,
	})
}

func (s *Server) AuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("session")
		if err != nil || cookie.Value == "" {
			http.Redirect(w, r, "/admin/login", http.StatusFound)
			return
		}

		parts := strings.Split(cookie.Value, "|")
		if len(parts) < 3 {
			http.Redirect(w, r, "/admin/login", http.StatusFound)
			return
		}

		data := strings.Join(parts[:len(parts)-1], "|")
		sig := parts[len(parts)-1]

		mac := hmac.New(sha256.New, s.cookieSecret)
		mac.Write([]byte(data))
		expectedSig := hex.EncodeToString(mac.Sum(nil))

		if !hmac.Equal([]byte(sig), []byte(expectedSig)) {
			http.Redirect(w, r, "/admin/login", http.StatusFound)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) getUsername(r *http.Request) string {
	cookie, err := r.Cookie("session")
	if err != nil {
		return ""
	}
	parts := strings.Split(cookie.Value, "|")
	if len(parts) < 3 {
		return ""
	}
	return parts[0]
}

func (s *Server) renderPage(w http.ResponseWriter, tmpl string, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// Step 1: Render the page content template into a buffer
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, tmpl, data); err != nil {
		log.Error().Err(err).Str("template", tmpl).Msg("failed to render content template")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Step 2: Wrap the rendered content in the layout
	data.Content = template.HTML(buf.String())
	if err := s.templates.ExecuteTemplate(w, "layout.html", data); err != nil {
		log.Error().Err(err).Msg("failed to render layout")
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// checkUpstream performs a lightweight check of the upstream registry.
func (s *Server) checkUpstream() bool {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(s.upstreamURL + "/v2/")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// diskUsage calculates the total size of the cached data on disk.
func (s *Server) diskUsage() int64 {
	root := s.cacheMgr.Store().RootPath()
	var total int64
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// humanBytes formats bytes as a human-readable string.
func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// formatDuration formats seconds as a human-readable duration string.
func formatDuration(seconds int64) string {
	d := time.Duration(seconds) * time.Second
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60

	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, mins)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%ds", seconds)
}
