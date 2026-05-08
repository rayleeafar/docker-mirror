package cache

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// manifestV2 is used for parsing Docker V2 manifest JSON to find blob references.
type manifestV2 struct {
	Config struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		Digest string `json:"digest"`
	} `json:"layers"`
}

// Manager handles cache TTL policies and coordinates cache operations.
type Manager struct {
	store       *Store
	db          *sql.DB
	defaultTTL  time.Duration
	gcInterval  time.Duration
	mu          sync.RWMutex
	stopCh      chan struct{}
	startTime   time.Time

	// Stats
	hitCount  int64
	missCount int64
}

// NewManager creates a new cache manager.
func NewManager(store *Store, db *sql.DB, defaultTTL, gcInterval time.Duration) *Manager {
	return &Manager{
		store:      store,
		db:         db,
		defaultTTL: defaultTTL,
		gcInterval: gcInterval,
		stopCh:     make(chan struct{}),
		startTime:  time.Now(),
	}
}

// Store returns the underlying cache store.
func (m *Manager) Store() *Store {
	return m.store
}

// StartGC starts the background garbage collection goroutine.
func (m *Manager) StartGC() {
	go m.gcLoop()
}

// RunGC triggers a single garbage collection pass synchronously. Exported for testing.
func (m *Manager) RunGC() {
	m.runGC()
}

// StopGC stops the background garbage collection.
func (m *Manager) StopGC() {
	close(m.stopCh)
}

// IsCacheHit checks if a manifest or blob is in the cache and returns whether it's a hit.
func (m *Manager) IsCacheHit(repository, digest, kind string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Check if the item is in the cache
	if kind == "manifest" {
		if !m.store.ManifestExists(repository, digest) {
			m.missCount++
			return false
		}
	} else {
		if !m.store.BlobExists(digest) {
			m.missCount++
			return false
		}
	}

	// Check TTL
	expired, err := m.isExpired(repository, digest, kind)
	if err != nil || expired {
		m.missCount++
		return false
	}

	// Update last_accessed and hit count
	m.hitCount++
	m.updateLastAccessed(repository, digest, kind)

	return true
}

// RecordCache stores metadata about a cached item in the database.
func (m *Manager) RecordCache(repository, digest, kind string, sizeBytes int64) {
	if m.db == nil {
		return
	}

	_, err := m.db.Exec(`
		INSERT INTO cache_metadata (repository, digest, kind, size_bytes, cached_at, last_accessed)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(repository, digest, kind) DO UPDATE SET
			size_bytes = excluded.size_bytes,
			cached_at = CURRENT_TIMESTAMP,
			last_accessed = CURRENT_TIMESTAMP
	`, repository, digest, kind, sizeBytes)
	if err != nil {
		log.Debug().Err(err).Str("repository", repository).Str("digest", digest).Msg("record cache metadata")
	}
}

// RemoveCache removes cache metadata entries for a given repository.
func (m *Manager) RemoveCache(repository, digest, kind string) {
	if m.db == nil {
		return
	}
	_, _ = m.db.Exec("DELETE FROM cache_metadata WHERE repository=? AND digest=? AND kind=?", repository, digest, kind)
}

// GetCachePolicy returns the TTL for a given repository. Returns default if no override set.
func (m *Manager) GetCachePolicy(repository string) (time.Duration, error) {
	if m.db == nil {
		return m.defaultTTL, nil
	}

	var ttlSeconds int
	err := m.db.QueryRow("SELECT ttl_seconds FROM cache_policies WHERE repository=?", repository).Scan(&ttlSeconds)
	if err == sql.ErrNoRows {
		return m.defaultTTL, nil
	}
	if err != nil {
		return m.defaultTTL, fmt.Errorf("get cache policy: %w", err)
	}

	return time.Duration(ttlSeconds) * time.Second, nil
}

// CachePolicy represents a TTL policy for a repository.
type CachePolicy struct {
	ID         int64  `json:"id"`
	Repository string `json:"repository"`
	TTLSeconds int    `json:"ttl_seconds"`
}

// SetCachePolicy upserts a cache policy for a repository.
func (m *Manager) SetCachePolicy(repository string, ttlSeconds int) error {
	if m.db == nil {
		return fmt.Errorf("database not available")
	}

	_, err := m.db.Exec(`
		INSERT INTO cache_policies (repository, ttl_seconds, created_at, updated_at)
		VALUES (?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(repository) DO UPDATE SET
			ttl_seconds = excluded.ttl_seconds,
			updated_at = CURRENT_TIMESTAMP
	`, repository, ttlSeconds)
	if err != nil {
		return fmt.Errorf("set cache policy: %w", err)
	}

	log.Info().Str("repository", repository).Int("ttl_seconds", ttlSeconds).Msg("cache policy set")
	return nil
}

// ListCachePolicies returns all configured cache policies.
func (m *Manager) ListCachePolicies() ([]CachePolicy, error) {
	if m.db == nil {
		return nil, nil
	}

	rows, err := m.db.Query("SELECT id, repository, ttl_seconds FROM cache_policies ORDER BY repository")
	if err != nil {
		return nil, fmt.Errorf("list cache policies: %w", err)
	}
	defer rows.Close()

	var policies []CachePolicy
	for rows.Next() {
		var p CachePolicy
		if err := rows.Scan(&p.ID, &p.Repository, &p.TTLSeconds); err != nil {
			return nil, fmt.Errorf("scan cache policy: %w", err)
		}
		policies = append(policies, p)
	}

	return policies, nil
}

// DeleteCachePolicy removes a cache policy for a repository, resetting to default.
func (m *Manager) DeleteCachePolicy(repository string) error {
	if m.db == nil {
		return nil
	}
	_, err := m.db.Exec("DELETE FROM cache_policies WHERE repository=?", repository)
	if err != nil {
		return fmt.Errorf("delete cache policy: %w", err)
	}
	return nil
}

// DefaultTTL returns the global default TTL duration.
func (m *Manager) DefaultTTL() time.Duration {
	return m.defaultTTL
}

// Stats holds cache statistics.
type Stats struct {
	TotalSize      int64
	TotalBlobs     int64
	TotalManifests int64
	HitCount       int64
	MissCount      int64
	UptimeSeconds  int64
	ReposCount     int64
}

// GetStats returns current cache statistics.
func (m *Manager) GetStats() Stats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	s := Stats{
		HitCount:      m.hitCount,
		MissCount:     m.missCount,
		UptimeSeconds: int64(time.Since(m.startTime).Seconds()),
	}

	if m.db != nil {
		_ = m.db.QueryRow("SELECT COUNT(*), COALESCE(SUM(size_bytes), 0) FROM cache_metadata WHERE kind='blob'").Scan(&s.TotalBlobs, &s.TotalSize)
		_ = m.db.QueryRow("SELECT COUNT(*) FROM cache_metadata WHERE kind='manifest'").Scan(&s.TotalManifests)
		_ = m.db.QueryRow("SELECT COUNT(DISTINCT repository) FROM cache_metadata").Scan(&s.ReposCount)
	}

	return s
}

// isExpired checks if a cached item has exceeded its TTL.
func (m *Manager) isExpired(repository, digest, kind string) (bool, error) {
	if m.db == nil {
		return false, nil
	}

	ttl, err := m.GetCachePolicy(repository)
	if err != nil {
		return false, err
	}

	var cachedAt time.Time
	err = m.db.QueryRow(
		"SELECT cached_at FROM cache_metadata WHERE repository=? AND digest=? AND kind=?",
		repository, digest, kind,
	).Scan(&cachedAt)

	if err == sql.ErrNoRows {
		// No metadata record, check by file existence
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return time.Since(cachedAt) > ttl, nil
}

// updateLastAccessed updates the last_accessed timestamp for a cached item.
func (m *Manager) updateLastAccessed(repository, digest, kind string) {
	if m.db == nil {
		return
	}
	_, _ = m.db.Exec(
		"UPDATE cache_metadata SET last_accessed=CURRENT_TIMESTAMP WHERE repository=? AND digest=? AND kind=?",
		repository, digest, kind,
	)
}

// gcLoop runs garbage collection on a configurable interval.
func (m *Manager) gcLoop() {
	ticker := time.NewTicker(m.gcInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.runGC()
		case <-m.stopCh:
			return
		}
	}
}

// runGC performs a single garbage collection pass.
func (m *Manager) runGC() {
	log.Info().Msg("starting garbage collection pass")

	if m.db == nil {
		return
	}

	// Get all distinct repositories that have cached data
	repos, err := m.allCachedRepos()
	if err != nil {
		log.Error().Err(err).Msg("gc: query repositories")
		return
	}

	if len(repos) == 0 {
		log.Info().Msg("garbage collection complete — no cached data")
		return
	}

	var totalReclaimed int64

	// Phase 1: Remove expired manifests for each repo
	var expiredManifestDigests []string
	for _, repo := range repos {
		ttl, err := m.GetCachePolicy(repo)
		if err != nil {
			log.Error().Err(err).Str("repository", repo).Msg("gc: get cache policy")
			continue
		}

		digests, reclaimed := m.removeExpiredManifests(repo, ttl)
		expiredManifestDigests = append(expiredManifestDigests, digests...)
		totalReclaimed += reclaimed
	}

	// Phase 2: Remove orphan blobs — blobs no longer referenced by any manifest
	orphanReclaimed := m.removeOrphanBlobs(expiredManifestDigests)
	totalReclaimed += orphanReclaimed

	log.Info().Int64("reclaimed_bytes", totalReclaimed).Msg("garbage collection complete")
}

// allCachedRepos returns all distinct repositories that have cache metadata entries.
func (m *Manager) allCachedRepos() ([]string, error) {
	if m.db == nil {
		return nil, nil
	}
	rows, err := m.db.Query("SELECT DISTINCT repository FROM cache_metadata")
	if err != nil {
		return nil, fmt.Errorf("query repos: %w", err)
	}
	defer rows.Close()

	var repos []string
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err == nil {
			repos = append(repos, repo)
		}
	}
	return repos, nil
}

// removeExpiredManifests removes manifests past their TTL and returns the
// list of removed manifest digests and total bytes reclaimed.
func (m *Manager) removeExpiredManifests(repository string, ttl time.Duration) ([]string, int64) {
	cutoff := time.Now().Add(-ttl)

	rows, err := m.db.Query(
		"SELECT digest, size_bytes FROM cache_metadata WHERE repository=? AND kind='manifest' AND cached_at < ?",
		repository, cutoff,
	)
	if err != nil {
		log.Error().Err(err).Str("repository", repository).Msg("gc: query expired manifests")
		return nil, 0
	}

	// Collect all expired manifests first, then close rows before deleting
	// to avoid SQLite concurrent access issues (single connection pool).
	type expiredEntry struct {
		digest string
		size   int64
	}
	var entries []expiredEntry
	for rows.Next() {
		var e expiredEntry
		if err := rows.Scan(&e.digest, &e.size); err != nil {
			continue
		}
		entries = append(entries, e)
	}
	rows.Close()

	var digests []string
	var total int64
	for _, e := range entries {
		// Remove manifest files from filesystem
		m.store.DeleteManifest(repository, e.digest)

		// Remove metadata
		m.RemoveCache(repository, e.digest, "manifest")

		digests = append(digests, e.digest)
		total += e.size
		log.Debug().Str("repository", repository).Str("digest", e.digest[:20]).Int64("size", e.size).Msg("gc: removed expired manifest")
	}
	return digests, total
}

// removeOrphanBlobs removes blobs that are no longer referenced by any valid manifest.
func (m *Manager) removeOrphanBlobs(expiredManifestDigests []string) int64 {
	if m.db == nil {
		return 0
	}

	// Get all blob digests from metadata
	rows, err := m.db.Query("SELECT digest, repository, size_bytes FROM cache_metadata WHERE kind='blob'")
	if err != nil {
		log.Error().Err(err).Msg("gc: query blobs")
		return 0
	}
	defer rows.Close()

	type blobEntry struct {
		digest     string
		repository string
		size       int64
	}

	var allBlobs []blobEntry
	for rows.Next() {
		var b blobEntry
		if err := rows.Scan(&b.digest, &b.repository, &b.size); err == nil {
			allBlobs = append(allBlobs, b)
		}
	}
	rows.Close()

	if len(allBlobs) == 0 {
		return 0
	}

	// Build a set of all blob digests to check
	blobSet := make(map[string]*blobEntry)
	for _, b := range allBlobs {
		blobSet[b.digest] = &blobEntry{digest: b.digest, repository: b.repository, size: b.size}
	}

	// Get all remaining (non-expired) manifests
	manifestRows, err := m.db.Query("SELECT repository, digest FROM cache_metadata WHERE kind='manifest'")
	if err != nil {
		log.Error().Err(err).Msg("gc: query manifests for blob refs")
		return 0
	}
	defer manifestRows.Close()

	type manifestRef struct {
		repository string
		digest     string
	}
	var manifests []manifestRef
	for manifestRows.Next() {
		var m manifestRef
		if err := manifestRows.Scan(&m.repository, &m.digest); err == nil {
			manifests = append(manifests, m)
		}
	}
	manifestRows.Close()

	// Parse each valid manifest and mark its referenced blobs
	referencedBlobs := make(map[string]bool)
	for _, mf := range manifests {
		data, _, err := m.store.ReadManifest(mf.repository, mf.digest)
		if err != nil {
			continue
		}

		var v2 manifestV2
		if err := json.Unmarshal(data, &v2); err != nil {
			continue
		}

		if v2.Config.Digest != "" {
			referencedBlobs[v2.Config.Digest] = true
		}
		for _, layer := range v2.Layers {
			if layer.Digest != "" {
				referencedBlobs[layer.Digest] = true
			}
		}
	}

	// Remove blobs that are NOT referenced by any manifest
	var total int64
	for digest, entry := range blobSet {
		if referencedBlobs[digest] {
			continue
		}

		// Blob is orphaned — remove it
		if err := m.store.DeleteBlob(digest); err == nil {
			// Remove all metadata entries for this blob across all repos
			_, _ = m.db.Exec("DELETE FROM cache_metadata WHERE kind='blob' AND digest=?", digest)
			total += entry.size
			log.Debug().Str("digest", digest[:20]).Int64("size", entry.size).Msg("gc: removed orphan blob")
		}
	}

	return total
}

// Ensure we use fmt
var _ = fmt.Sprintf
