package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/harness/docker-mirror/internal/db"
)

func TestGCRemovesExpiredBlobs(t *testing.T) {
	testDir := t.TempDir()
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	database, err := db.Open(filepath.Join(testDir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	store, err := NewStore(storageRoot)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}

	mgr := NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)

	repo := "library/nginx"
	blobDigest := "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	manifestDigest := "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff"

	// Simulate caching a manifest and blob
	store.WriteManifest(repo, "latest", manifestDigest, []byte(`{"config":{"digest":"`+blobDigest+`"},"layers":[{"digest":"`+blobDigest+`"}]}`), "application/json")
	store.WriteBlobFromBytes(blobDigest, []byte("test blob data"))

	// Record them in metadata with a past cached_at (simulate expiry)
	_, err = database.DB.Exec(
		"INSERT INTO cache_metadata (repository, digest, kind, size_bytes, cached_at) VALUES (?, ?, 'manifest', 100, datetime('now', '-2 hours'))",
		repo, manifestDigest,
	)
	if err != nil {
		t.Fatalf("insert manifest metadata: %v", err)
	}

	_, err = database.DB.Exec(
		"INSERT INTO cache_metadata (repository, digest, kind, size_bytes, cached_at) VALUES (?, ?, 'blob', 50, datetime('now', '-2 hours'))",
		repo, blobDigest,
	)
	if err != nil {
		t.Fatalf("insert blob metadata: %v", err)
	}

	// Set a short TTL policy (1 second) to expire the entries
	mgr.SetCachePolicy(repo, 1)

	// Wait for TTL to expire
	time.Sleep(1200 * time.Millisecond)

	// Run GC
	mgr.RunGC()

	// Verify manifest revision and content files are removed
	if _, _, err := store.ReadManifest(repo, manifestDigest); err == nil {
		t.Fatal("expired manifest should be removed after GC")
	}

	// Verify blob is removed
	if store.BlobExists(blobDigest) {
		t.Fatal("expired blob should be removed after GC")
	}

	// Verify cache_metadata entries are cleaned up
	var count int
	err = database.DB.QueryRow("SELECT COUNT(*) FROM cache_metadata WHERE repository=?", repo).Scan(&count)
	if err != nil {
		t.Fatalf("count metadata: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 metadata entries after GC, got %d", count)
	}

	t.Log("GC correctly removed expired manifests and orphan blobs")
}

func TestGCLeavesNonExpiredEntries(t *testing.T) {
	testDir := t.TempDir()
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	database, err := db.Open(filepath.Join(testDir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	store, err := NewStore(storageRoot)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}

	mgr := NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)

	repo := "library/busybox"
	blobDigest := "sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	manifestDigest := "sha256:ccccddddccccddddccccddddccccddddccccddddccccddddccccddddccccdddd"

	// Store fresh data (not expired)
	store.WriteManifest(repo, "latest", manifestDigest, []byte(`{"config":{"digest":"`+blobDigest+`"},"layers":[{"digest":"`+blobDigest+`"}]}`), "application/json")
	store.WriteBlobFromBytes(blobDigest, []byte("fresh blob"))

	// Record with current timestamp (not expired)
	_, err = database.DB.Exec(
		"INSERT INTO cache_metadata (repository, digest, kind, size_bytes, cached_at) VALUES (?, ?, 'manifest', 100, CURRENT_TIMESTAMP)",
		repo, manifestDigest,
	)
	if err != nil {
		t.Fatalf("insert manifest metadata: %v", err)
	}
	_, err = database.DB.Exec(
		"INSERT INTO cache_metadata (repository, digest, kind, size_bytes, cached_at) VALUES (?, ?, 'blob', 50, CURRENT_TIMESTAMP)",
		repo, blobDigest,
	)
	if err != nil {
		t.Fatalf("insert blob metadata: %v", err)
	}

	// Default TTL is 24h, so fresh entries should not be expired
	mgr.RunGC()

	// Verify fresh entries still exist
	if !store.ManifestExists(repo, manifestDigest) {
		t.Fatal("fresh manifest should still exist after GC")
	}
	if !store.BlobExists(blobDigest) {
		t.Fatal("fresh blob should still exist after GC")
	}

	// Verify metadata still exists
	var count int
	database.DB.QueryRow("SELECT COUNT(*) FROM cache_metadata WHERE repository=?", repo).Scan(&count)
	if count != 2 {
		t.Fatalf("expected 2 metadata entries, got %d", count)
	}

	t.Log("GC correctly preserved non-expired entries")
}

func TestGCHandlesDefaultTTL(t *testing.T) {
	testDir := t.TempDir()
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	database, err := db.Open(filepath.Join(testDir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	store, err := NewStore(storageRoot)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}

	// Use a very short default TTL (1 second)
	mgr := NewManager(store, database.DB, 1*time.Second, 1*time.Hour)

	repo := "library/nginx"
	blobDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	store.WriteBlobFromBytes(blobDigest, []byte("short-ttl blob"))

	_, err = database.DB.Exec(
		"INSERT INTO cache_metadata (repository, digest, kind, size_bytes, cached_at) VALUES (?, ?, 'blob', 50, datetime('now', '-2 hours'))",
		repo, blobDigest,
	)
	if err != nil {
		t.Fatalf("insert blob metadata: %v", err)
	}

	// No explicit policy — uses default TTL of 1s
	mgr.RunGC()

	// Blob cached 2 hours ago with 1s default TTL should be expired
	if store.BlobExists(blobDigest) {
		t.Fatal("blob cached 2h ago with 1s TTL should be removed by GC")
	}

	t.Log("GC correctly uses default TTL for repos without explicit policy")
}

// Ensure test file compiles
func init() {
	_ = os.ModeDir
}
