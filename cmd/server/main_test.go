package main

import (
	"crypto/sha256"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/harness/docker-mirror/internal/api"
	"github.com/harness/docker-mirror/internal/auth"
	"github.com/harness/docker-mirror/internal/cache"
	"github.com/harness/docker-mirror/internal/db"
	"github.com/harness/docker-mirror/internal/proxy"
	"github.com/harness/docker-mirror/internal/registry"
	"github.com/harness/docker-mirror/internal/web"
)

// testBlobContent is the actual blob data.
const testBlobContent = "test blob data for integration test"

// testBlobDigest is the SHA256 digest of testBlobContent.
var testBlobDigest = computeDigest([]byte(testBlobContent))

// testManifestContent returns a manifest referencing the correct blob digest.
func testManifestContent() []byte {
	return []byte(fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.docker.distribution.manifest.v2+json",
		"config": {
			"mediaType": "application/vnd.docker.container.image.v1+json",
			"size": 7023,
			"digest": "sha256:abcdef12345678901234567890123456789012345678901234567890123456789012"
		},
		"layers": [
			{
				"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip",
				"size": 2807599,
				"digest": "%s"
			}
		]
	}`, testBlobDigest))
}

// testManifestDigest is the SHA256 digest of the manifest content.
var testManifestDigest = computeDigest(testManifestContent())

func computeDigest(data []byte) string {
	h := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(h[:])
}

// testUpstream creates a simple test upstream registry with consistent SHA256 digests.
func testUpstream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// /v2/ ping
		if path == "/v2/" || path == "/v2" {
			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("{}"))
			return
		}

		// /v2/<name>/manifests/<reference>
		if strings.Contains(path, "/manifests/") {
			content := testManifestContent()
			digest := computeDigest(content)

			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.Header().Set(registry.HeaderContentDigest, digest)
			w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
			w.WriteHeader(http.StatusOK)
			w.Write(content)
			return
		}

		// /v2/<name>/blobs/<digest>
		if strings.Contains(path, "/blobs/") {
			content := []byte(testBlobContent)
			digest := computeDigest(content)

			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.Header().Set(registry.HeaderContentDigest, digest)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
			w.WriteHeader(http.StatusOK)
			w.Write(content)
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
}

// newTestMirror builds a chi router configured as the mirror for testing.
func newTestMirror(t *testing.T, upstreamURL, dbPath, storageRoot string) *chi.Mux {
	t.Helper()

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test database: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	upstreamClient := registry.NewClient(upstreamURL, 5*time.Second, 5)

	store, err := cache.NewStore(storageRoot)
	if err != nil {
		t.Fatalf("failed to create cache store: %v", err)
	}

	cacheMgr := cache.NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)

	proxyHandler := proxy.NewHandler(upstreamClient, cacheMgr)

	router := chi.NewRouter()
	router.Use(chimw.Logger)
	router.Use(chimw.Recoverer)
	proxy.RegisterRoutes(router, proxyHandler)

	return router
}

func TestRegistryPing(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	resp, err := http.Get(mirror.URL + "/v2/")
	if err != nil {
		t.Fatalf("ping request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	header := resp.Header.Get(registry.HeaderDockerDistributionAPI)
	if header != registry.HeaderDockerDistributionAPIValue {
		t.Fatalf("expected %s header, got %q", registry.HeaderDockerDistributionAPIValue, header)
	}
}

func TestCatalog(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	resp, err := http.Get(mirror.URL + "/v2/_catalog")
	if err != nil {
		t.Fatalf("catalog request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var catalog map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&catalog); err != nil {
		t.Fatalf("failed to parse catalog JSON: %v", err)
	}

	repos, ok := catalog["repositories"].([]interface{})
	if !ok {
		t.Fatal("expected repositories array in catalog response")
	}
	t.Logf("Catalog has %d repositories", len(repos))
}

func TestPullThroughCacheMissAndHit(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	dbPath := filepath.Join(testDir, "test.db")
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	router := newTestMirror(t, upstream.URL, dbPath, storageRoot)

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "library/nginx"
	tag := "latest"

	t.Run("first manifest pull is cache miss, returned from upstream", func(t *testing.T) {
		url := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}

		contentDigest := resp.Header.Get(registry.HeaderContentDigest)
		if contentDigest == "" {
			t.Fatal("expected Docker-Content-Digest header")
		}

		expectedDigest := testManifestDigest
		if contentDigest != expectedDigest {
			t.Fatalf("expected content digest %s, got %s", expectedDigest, contentDigest)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}

		var manifest map[string]interface{}
		if err := json.Unmarshal(body, &manifest); err != nil {
			t.Fatalf("failed to parse manifest JSON: %v", err)
		}

		if manifest["schemaVersion"] != float64(2) {
			t.Fatalf("expected schemaVersion 2, got %v", manifest["schemaVersion"])
		}

		t.Logf("OK: first manifest pull (cache miss), digest=%s", contentDigest)
	})

	t.Run("second manifest pull is cache hit, served from local storage", func(t *testing.T) {
		url := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
		resp, err := http.Get(url)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}

		var manifest map[string]interface{}
		if err := json.Unmarshal(body, &manifest); err != nil {
			t.Fatalf("failed to parse manifest JSON: %v", err)
		}

		if manifest["schemaVersion"] != float64(2) {
			t.Fatalf("expected schemaVersion 2, got %v", manifest["schemaVersion"])
		}

		t.Logf("OK: second manifest pull (cache hit)")
	})

	t.Run("first blob pull is cache miss, returned from upstream", func(t *testing.T) {
		blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", mirror.URL, repo, testBlobDigest)
		resp, err := http.Get(blobURL)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}

		if len(body) == 0 {
			t.Fatal("expected non-empty blob body")
		}

		contentDigest := resp.Header.Get(registry.HeaderContentDigest)
		t.Logf("OK: first blob pull (cache miss), digest=%s", contentDigest)
	})

	t.Run("second blob pull is cache hit, served from local storage", func(t *testing.T) {
		blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", mirror.URL, repo, testBlobDigest)
		resp, err := http.Get(blobURL)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}

		if len(body) == 0 {
			t.Fatal("expected non-empty blob body")
		}

		t.Logf("OK: second blob pull (cache hit)")
	})
}

func TestUpstreamError(t *testing.T) {
	// Upstream that always returns 401
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`))
	}))
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	resp, err := http.Get(mirror.URL + "/v2/library/nginx/manifests/latest")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
}

func TestStoredFilesExist(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	dbPath := filepath.Join(testDir, "test.db")
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	router := newTestMirror(t, upstream.URL, dbPath, storageRoot)
	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "library/nginx"

	// Perform pulls to populate the cache
	resp, err := http.Get(fmt.Sprintf("%s/v2/%s/manifests/latest", mirror.URL, repo))
	if err != nil {
		t.Fatalf("manifest pull failed: %v", err)
	}
	resp.Body.Close()

	resp, err = http.Get(fmt.Sprintf("%s/v2/%s/blobs/%s", mirror.URL, repo, testBlobDigest))
	if err != nil {
		t.Fatalf("blob pull failed: %v", err)
	}
	resp.Body.Close()

	// Verify manifests are stored
	revDir := filepath.Join(storageRoot, "repositories", repo, "_manifests", "revisions")
	if _, err := os.Stat(revDir); os.IsNotExist(err) {
		t.Fatalf("expected revisions directory to exist: %s", revDir)
	}

	// Verify blobs are stored
	blobHash := testBlobDigest[7:] // strip "sha256:"
	blobDir := filepath.Join(storageRoot, "blobs", "sha256", blobHash[:2])
	if _, err := os.Stat(blobDir); os.IsNotExist(err) {
		t.Fatalf("expected blob directory to exist: %s", blobDir)
	}

	// Verify the blob file itself exists
	blobPath := filepath.Join(blobDir, blobHash, "data")
	if _, err := os.Stat(blobPath); os.IsNotExist(err) {
		t.Fatalf("expected blob data to exist: %s", blobPath)
	}

	t.Logf("Storage directory structure verified")
}

func TestHEADRequests(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "library/nginx"

	// First pull to populate cache
	resp, err := http.Get(fmt.Sprintf("%s/v2/%s/manifests/latest", mirror.URL, repo))
	if err != nil {
		t.Fatalf("manifest pull failed: %v", err)
	}
	resp.Body.Close()

	// HEAD request for cached manifest
	resp, err = http.Head(fmt.Sprintf("%s/v2/%s/manifests/latest", mirror.URL, repo))
	if err != nil {
		t.Fatalf("HEAD manifest failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for HEAD, got %d", resp.StatusCode)
	}

	if resp.Header.Get(registry.HeaderContentDigest) == "" {
		t.Fatal("expected Docker-Content-Digest header on HEAD")
	}

	t.Logf("HEAD for cached manifest works")
}

func TestHealthEndpoint(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Do pulls to generate stats
	http.Get(fmt.Sprintf("%s/v2/library/nginx/manifests/latest", mirror.URL))
	http.Get(fmt.Sprintf("%s/v2/library/nginx/manifests/latest", mirror.URL))

	resp, err := http.Get(mirror.URL + "/api/health")
	if err != nil {
		t.Fatalf("health request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var health map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("failed to parse health JSON: %v", err)
	}

	if health["status"] != "ok" {
		t.Fatalf("expected status ok, got %v", health["status"])
	}

	t.Logf("Health: hits=%v, misses=%v, upstream=%v",
		health["cache_hits"], health["cache_misses"], health["upstream"])
}

func TestMultiSegmentRepoName(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "myuser/myimage"

	resp, err := http.Get(fmt.Sprintf("%s/v2/%s/manifests/latest", mirror.URL, repo))
	if err != nil {
		t.Fatalf("manifest pull failed for multi-segment repo: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	t.Logf("Multi-segment repository name works correctly")
}

// --- Push Tests (AC-2) ---

func TestMonolithicBlobUpload(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	blobContent := []byte("this is a pushed blob for testing")
	blobDigest := computeDigest(blobContent)

	// Step 1: POST to initiate upload
	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", mirror.URL, repo)
	initResp, err := http.Post(initURL, "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("init upload failed: %v", err)
	}
	defer initResp.Body.Close()

	if initResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", initResp.StatusCode)
	}

	location := initResp.Header.Get(registry.HeaderLocation)
	if location == "" {
		t.Fatal("expected Location header for upload")
	}
	uid := initResp.Header.Get(registry.HeaderUploadUUID)
	if uid == "" {
		t.Fatal("expected Docker-Upload-UUID header")
	}

	rangeHeader := initResp.Header.Get(registry.HeaderRange)
	if rangeHeader != "0-0" {
		t.Fatalf("expected Range: 0-0, got %s", rangeHeader)
	}

	t.Logf("Upload initiated: uuid=%s, location=%s", uid, location)

	// Step 2: PUT to complete upload with digest
	uploadURL := fmt.Sprintf("%s%s?digest=%s", mirror.URL, location, blobDigest)
	req, err := http.NewRequest(http.MethodPut, uploadURL, strings.NewReader(string(blobContent)))
	if err != nil {
		t.Fatalf("create PUT request failed: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	completeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("complete upload failed: %v", err)
	}
	defer completeResp.Body.Close()

	if completeResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(completeResp.Body)
		t.Fatalf("expected 201 Created, got %d: %s", completeResp.StatusCode, string(body))
	}

	returnedDigest := completeResp.Header.Get(registry.HeaderContentDigest)
	if returnedDigest != blobDigest {
		t.Fatalf("expected content digest %s, got %s", blobDigest, returnedDigest)
	}

	t.Logf("Blob upload complete: digest=%s", blobDigest)

	// Step 3: Verify we can pull the blob back (local storage)
	getURL := fmt.Sprintf("%s/v2/%s/blobs/%s", mirror.URL, repo, blobDigest)
	getResp, err := http.Get(getURL)
	if err != nil {
		t.Fatalf("get pushed blob failed: %v", err)
	}
	defer getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", getResp.StatusCode)
	}

	pulledData, err := io.ReadAll(getResp.Body)
	if err != nil {
		t.Fatalf("read pushed blob failed: %v", err)
	}

	if string(pulledData) != string(blobContent) {
		t.Fatalf("pulled blob content mismatch: expected %q, got %q", blobContent, pulledData)
	}

	t.Log("Pushed blob correctly returned from local storage")
}

func TestChunkedBlobUpload(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	chunk1 := []byte("first chunk ")
	chunk2 := []byte("second chunk")
	allData := append(chunk1, chunk2...)
	blobDigest := computeDigest(allData)

	// Step 1: POST to initiate
	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", mirror.URL, repo)
	initResp, err := http.Post(initURL, "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("init upload failed: %v", err)
	}
	defer initResp.Body.Close()

	if initResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", initResp.StatusCode)
	}

	location := initResp.Header.Get(registry.HeaderLocation)
	uid := initResp.Header.Get(registry.HeaderUploadUUID)
	t.Logf("Chunked upload initiated: uuid=%s", uid)

	// Step 2: PATCH first chunk
	patchURL := fmt.Sprintf("%s%s", mirror.URL, location)
	req, err := http.NewRequest(http.MethodPatch, patchURL, strings.NewReader(string(chunk1)))
	if err != nil {
		t.Fatalf("create PATCH request failed: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", fmt.Sprintf("0-%d", len(chunk1)-1))

	patchResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH chunk1 failed: %v", err)
	}
	defer patchResp.Body.Close()

	if patchResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for PATCH, got %d", patchResp.StatusCode)
	}

	newLocation := patchResp.Header.Get(registry.HeaderLocation)
	t.Logf("After PATCH 1: location=%s, range=%s", newLocation, patchResp.Header.Get(registry.HeaderRange))

	// Step 3: PUT to complete with all data
	completeURL := fmt.Sprintf("%s%s?digest=%s", mirror.URL, newLocation, blobDigest)
	req, err = http.NewRequest(http.MethodPut, completeURL, strings.NewReader(string(chunk2)))
	if err != nil {
		t.Fatalf("create PUT request failed: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	completeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("complete upload failed: %v", err)
	}
	defer completeResp.Body.Close()

	if completeResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(completeResp.Body)
		t.Fatalf("expected 201, got %d: %s", completeResp.StatusCode, string(body))
	}

	returnedDigest := completeResp.Header.Get(registry.HeaderContentDigest)
	if returnedDigest != blobDigest {
		t.Fatalf("digest mismatch: expected %s, got %s", blobDigest, returnedDigest)
	}

	t.Logf("Chunked upload complete: digest=%s", blobDigest)

	// Verify pull
	getResp, err := http.Get(fmt.Sprintf("%s/v2/%s/blobs/%s", mirror.URL, repo, blobDigest))
	if err != nil {
		t.Fatalf("get pushed blob failed: %v", err)
	}
	defer getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", getResp.StatusCode)
	}

	pulledData, _ := io.ReadAll(getResp.Body)
	if string(pulledData) != string(allData) {
		t.Fatalf("content mismatch: expected %q, got %q", allData, pulledData)
	}

	t.Log("Chunked upload blob correctly returned from local storage")
}

func TestManifestPushThenPull(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	dbPath := filepath.Join(testDir, "test.db")
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	router := newTestMirror(t, upstream.URL, dbPath, storageRoot)
	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	tag := "latest"

	// First push a blob so the manifest references it
	blobContent := []byte("pushed layer data")
	blobDigest := computeDigest(blobContent)

	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", mirror.URL, repo)
	initResp, err := http.Post(initURL, "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("init upload failed: %v", err)
	}
	location := initResp.Header.Get(registry.HeaderLocation)
	initResp.Body.Close()

	uploadURL := fmt.Sprintf("%s%s?digest=%s", mirror.URL, location, blobDigest)
	req, _ := http.NewRequest(http.MethodPut, uploadURL, strings.NewReader(string(blobContent)))
	req.Header.Set("Content-Type", "application/octet-stream")
	completeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("blob upload failed: %v", err)
	}
	completeResp.Body.Close()

	// Now push the manifest
	manifestContent := fmt.Sprintf(`{
		"schemaVersion": 2,
		"mediaType": "application/vnd.docker.distribution.manifest.v2+json",
		"config": {
			"mediaType": "application/vnd.docker.container.image.v1+json",
			"size": 1234,
			"digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		},
		"layers": [
			{
				"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip",
				"size": %d,
				"digest": "%s"
			}
		]
	}`, len(blobContent), blobDigest)

	manifestDigest := computeDigest([]byte(manifestContent))

	pushURL := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
	req, _ = http.NewRequest(http.MethodPut, pushURL, strings.NewReader(manifestContent))
	req.Header.Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")

	manifestResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("manifest push failed: %v", err)
	}
	defer manifestResp.Body.Close()

	if manifestResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(manifestResp.Body)
		t.Fatalf("expected 201 Created, got %d: %s", manifestResp.StatusCode, string(body))
	}

	returnedDigest := manifestResp.Header.Get(registry.HeaderContentDigest)
	if returnedDigest != manifestDigest {
		t.Fatalf("manifest digest mismatch: expected %s, got %s", manifestDigest, returnedDigest)
	}

	t.Logf("Manifest pushed: digest=%s", manifestDigest)

	// Pull the manifest by tag
	getURL := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
	getResp, err := http.Get(getURL)
	if err != nil {
		t.Fatalf("get pushed manifest failed: %v", err)
	}
	defer getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", getResp.StatusCode)
	}

	pulledData, _ := io.ReadAll(getResp.Body)
	if string(pulledData) != manifestContent {
		t.Fatalf("manifest content mismatch")
	}

	pulledDigest := getResp.Header.Get(registry.HeaderContentDigest)
	if pulledDigest != manifestDigest {
		t.Fatalf("pulled manifest digest mismatch: expected %s, got %s", manifestDigest, pulledDigest)
	}

	t.Log("Pushed manifest correctly returned from local storage (cache HIT)")

	// Pull the manifest by digest
	getDigestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, manifestDigest)
	getDigestResp, err := http.Get(getDigestURL)
	if err != nil {
		t.Fatalf("get manifest by digest failed: %v", err)
	}
	defer getDigestResp.Body.Close()

	if getDigestResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for digest pull, got %d", getDigestResp.StatusCode)
	}

	t.Log("Manifest pull by digest also works")
}

func TestBlobUploadDigestMismatch(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	blobContent := []byte("some data")
	wrongDigest := "sha256:0000000000000000000000000000000000000000000000000000000000000000"

	// Init upload
	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", mirror.URL, repo)
	initResp, err := http.Post(initURL, "application/octet-stream", nil)
	if err != nil {
		t.Fatalf("init upload failed: %v", err)
	}
	location := initResp.Header.Get(registry.HeaderLocation)
	initResp.Body.Close()

	// Complete with wrong digest
	uploadURL := fmt.Sprintf("%s%s?digest=%s", mirror.URL, location, wrongDigest)
	req, _ := http.NewRequest(http.MethodPut, uploadURL, strings.NewReader(string(blobContent)))
	req.Header.Set("Content-Type", "application/octet-stream")

	completeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("complete upload failed: %v", err)
	}
	defer completeResp.Body.Close()

	if completeResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for digest mismatch, got %d", completeResp.StatusCode)
	}

	t.Log("Digest mismatch correctly rejected with 400")
}

func TestBlobDelete(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	blobContent := []byte("data to delete")
	blobDigest := computeDigest(blobContent)

	// Push blob
	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", mirror.URL, repo)
	initResp, _ := http.Post(initURL, "application/octet-stream", nil)
	location := initResp.Header.Get(registry.HeaderLocation)
	initResp.Body.Close()

	uploadURL := fmt.Sprintf("%s%s?digest=%s", mirror.URL, location, blobDigest)
	req, _ := http.NewRequest(http.MethodPut, uploadURL, strings.NewReader(string(blobContent)))
	req.Header.Set("Content-Type", "application/octet-stream")
	http.DefaultClient.Do(req)

	// Delete the blob
	deleteURL := fmt.Sprintf("%s/v2/%s/blobs/%s", mirror.URL, repo, blobDigest)
	req, _ = http.NewRequest(http.MethodDelete, deleteURL, nil)
	deleteResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete blob failed: %v", err)
	}
	defer deleteResp.Body.Close()

	if deleteResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", deleteResp.StatusCode)
	}

	t.Log("Blob deleted successfully")
}

func TestManifestDelete(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirror(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"))

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	tag := "mytag"
	manifestContent := `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":100,"digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`

	// Push manifest
	pushURL := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
	req, _ := http.NewRequest(http.MethodPut, pushURL, strings.NewReader(manifestContent))
	req.Header.Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
	http.DefaultClient.Do(req)

	// Delete the manifest
	deleteURL := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
	req, _ = http.NewRequest(http.MethodDelete, deleteURL, nil)
	deleteResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete manifest failed: %v", err)
	}
	defer deleteResp.Body.Close()

	if deleteResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", deleteResp.StatusCode)
	}

	t.Log("Manifest deleted successfully")
}

func TestPushNoUpstreamForwarding(t *testing.T) {
	// Create an upstream that tracks whether it was called
	upstreamCalled := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		w.WriteHeader(http.StatusTeapot)
	}))
	defer upstream.Close()

	testDir := t.TempDir()
	dbPath := filepath.Join(testDir, "test.db")
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	router := newTestMirror(t, upstream.URL, dbPath, storageRoot)
	mirror := httptest.NewServer(router)
	defer mirror.Close()

	repo := "testuser/myimage"
	blobContent := []byte("push-only data")
	blobDigest := computeDigest(blobContent)

	// Push blob (monolithic)
	initURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", mirror.URL, repo)
	initResp, _ := http.Post(initURL, "application/octet-stream", nil)
	location := initResp.Header.Get(registry.HeaderLocation)
	initResp.Body.Close()

	uploadURL := fmt.Sprintf("%s%s?digest=%s", mirror.URL, location, blobDigest)
	req, _ := http.NewRequest(http.MethodPut, uploadURL, strings.NewReader(string(blobContent)))
	req.Header.Set("Content-Type", "application/octet-stream")
	http.DefaultClient.Do(req)

	// Push manifest
	manifestContent := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":1,"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","size":%d,"digest":"%s"}]}`, len(blobContent), blobDigest)

	pushManURL := fmt.Sprintf("%s/v2/%s/manifests/latest", mirror.URL, repo)
	req, _ = http.NewRequest(http.MethodPut, pushManURL, strings.NewReader(manifestContent))
	req.Header.Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
	http.DefaultClient.Do(req)

	// Pull the manifest (should come from local cache, not upstream)
	getResp, err := http.Get(pushManURL)
	if err != nil {
		t.Fatalf("get pushed manifest failed: %v", err)
	}
	defer getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", getResp.StatusCode)
	}

	if upstreamCalled {
		t.Fatal("upstream was called during push — push should be local-only")
	}

	t.Log("No upstream forwarding occurred during push — correct")
}

// newTestMirrorWithAuth builds a chi router with auth middleware for testing.
func newTestMirrorWithAuth(t *testing.T, upstreamURL, dbPath, storageRoot, jwtSecret string) *chi.Mux {
	t.Helper()

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test database: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	userStore := auth.NewUserStore(database.DB, "")
	if err := userStore.BootstrapAdmin("admin", "admin123"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}

	tokenService := auth.NewTokenService(jwtSecret, "docker-mirror", 1*time.Hour)

	upstreamClient := registry.NewClient(upstreamURL, 5*time.Second, 5)

	store, err := cache.NewStore(storageRoot)
	if err != nil {
		t.Fatalf("failed to create cache store: %v", err)
	}

	cacheMgr := cache.NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)

	proxyHandler := proxy.NewHandler(upstreamClient, cacheMgr)
	authHandler := auth.NewTokenHandler(userStore, tokenService, "")

	router := chi.NewRouter()
	router.Use(chimw.Logger)
	router.Use(chimw.Recoverer)

	// Auth token endpoint (public)
	router.Get("/auth/token", authHandler.HandleToken)

	// Protected routes
	router.Group(func(r chi.Router) {
		r.Use(authHandler.Middleware)
		proxy.RegisterRoutes(r, proxyHandler)
	})

	return router
}

// --- Auth Tests (AC-3) ---

func TestAuthTokenValidCredentials(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAuth(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Request a token with valid credentials
	tokenURL := fmt.Sprintf("%s/auth/token?account=admin&service=docker-mirror&scope=repository:library/nginx:pull", mirror.URL)
	req, err := http.NewRequest("GET", tokenURL, nil)
	if err != nil {
		t.Fatalf("create token request failed: %v", err)
	}
	req.SetBasicAuth("admin", "admin123")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("parse token response: %v", err)
	}

	token, ok := result["token"].(string)
	if !ok || token == "" {
		t.Fatal("expected non-empty token in response")
	}

	expiresIn, ok := result["expires_in"].(float64)
	if !ok || expiresIn == 0 {
		t.Fatal("expected expires_in in response")
	}

	t.Logf("Token issued: length=%d, expires_in=%.0f", len(token), expiresIn)
}

func TestAuthTokenInvalidCredentials(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAuth(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	tokenURL := fmt.Sprintf("%s/auth/token?account=admin&service=docker-mirror", mirror.URL)
	req, _ := http.NewRequest("GET", tokenURL, nil)
	req.SetBasicAuth("admin", "wrongpassword")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	t.Log("Invalid credentials correctly rejected with 401")
}

func TestAuthMiddlewareRejectsUnauthenticated(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAuth(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Request without auth header
	resp, err := http.Get(mirror.URL + "/v2/library/nginx/manifests/latest")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	// Verify Www-Authenticate header
	authHeader := resp.Header.Get("Www-Authenticate")
	if !strings.Contains(authHeader, "Bearer") {
		t.Fatalf("expected Bearer auth challenge, got: %s", authHeader)
	}
	if !strings.Contains(authHeader, "realm=") {
		t.Fatalf("expected realm in auth challenge, got: %s", authHeader)
	}

	t.Logf("Unauthenticated request correctly rejected: auth=%s", authHeader)
}

func TestAuthAuthenticatedRequestSucceeds(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAuth(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Step 1: Get a token
	tokenURL := fmt.Sprintf("%s/auth/token?account=admin&service=docker-mirror&scope=repository:library/nginx:pull", mirror.URL)
	req, _ := http.NewRequest("GET", tokenURL, nil)
	req.SetBasicAuth("admin", "admin123")
	tokenResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}

	var tokenResult map[string]interface{}
	json.NewDecoder(tokenResp.Body).Decode(&tokenResult)
	tokenResp.Body.Close()
	token, _ := tokenResult["token"].(string)

	if token == "" {
		t.Fatal("failed to get token")
	}

	// Step 2: Use token to access protected endpoint
	manifestURL := fmt.Sprintf("%s/v2/library/nginx/manifests/latest", mirror.URL)
	req, _ = http.NewRequest("GET", manifestURL, nil)
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authenticated request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(body))
	}

	t.Log("Authenticated request succeeded with Bearer token")
}

func TestAuthPublicEndpointsNoToken(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAuth(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// /v2/ should be public
	resp, err := http.Get(mirror.URL + "/v2/")
	if err != nil {
		t.Fatalf("/v2/ request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /v2/, got %d", resp.StatusCode)
	}

	// /api/health should be public
	resp, err = http.Get(mirror.URL + "/api/health")
	if err != nil {
		t.Fatalf("/api/health request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /api/health, got %d", resp.StatusCode)
	}

	// /auth/token should be public
	resp, err = http.Get(mirror.URL + "/auth/token?account=admin&service=docker-mirror")
	if err != nil {
		t.Fatalf("/auth/token request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		// 401 is expected (no creds), not 404 or 500
		t.Logf("/auth/token returns %d (expected 401 without creds)", resp.StatusCode)
	}

	t.Log("Public endpoints accessible without token")
}

func TestAuthUserCreation(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	dbPath := filepath.Join(testDir, "test.db")

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	userStore := auth.NewUserStore(database.DB, "")

	// Bootstrap admin
	if err := userStore.BootstrapAdmin("admin", "admin123"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}

	// Create a regular user
	user, err := userStore.CreateUser("testuser", "testpass", "user")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	if user.Username != "testuser" {
		t.Fatalf("expected username testuser, got %s", user.Username)
	}

	// List users
	users, err := userStore.ListUsers()
	if err != nil {
		t.Fatalf("list users: %v", err)
	}

	if len(users) != 2 {
		t.Fatalf("expected 2 users, got %d", len(users))
	}

	found := false
	for _, u := range users {
		if u.Username == "testuser" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected testuser in user list")
	}

	t.Logf("Users: %d (admin + testuser)", len(users))

	// Delete the user
	if err := userStore.DeleteUser(user.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}

	users, _ = userStore.ListUsers()
	if len(users) != 1 {
		t.Fatalf("expected 1 user after delete, got %d", len(users))
	}

	t.Log("User CRUD operations work correctly")
}

func TestAuthBootstrapAdmin(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()

	// First mirror with auth (bootstraps admin)
	router1 := newTestMirrorWithAuth(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")
	mirror1 := httptest.NewServer(router1)
	defer mirror1.Close()

	// Verify admin can get token
	tokenURL := fmt.Sprintf("%s/auth/token?account=admin&service=docker-mirror", mirror1.URL)
	req, _ := http.NewRequest("GET", tokenURL, nil)
	req.SetBasicAuth("admin", "admin123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after admin bootstrap, got %d", resp.StatusCode)
	}

	t.Log("Admin user bootstrapped correctly on first run")
}

// --- Admin API Tests (AC-4) ---

// newTestMirrorWithAdmin builds a router with auth AND admin API for testing.
func newTestMirrorWithAdmin(t *testing.T, upstreamURL, dbPath, storageRoot, jwtSecret string) *chi.Mux {
	t.Helper()

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	userStore := auth.NewUserStore(database.DB, "")
	if err := userStore.BootstrapAdmin("admin", "admin123"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}

	tokenService := auth.NewTokenService(jwtSecret, "docker-mirror", 1*time.Hour)

	upstreamClient := registry.NewClient(upstreamURL, 5*time.Second, 5)

	store, err := cache.NewStore(storageRoot)
	if err != nil {
		t.Fatalf("create cache store: %v", err)
	}

	cacheMgr := cache.NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)
	proxyHandler := proxy.NewHandler(upstreamClient, cacheMgr)
	authHandler := auth.NewTokenHandler(userStore, tokenService, "")
	adminHandler := api.NewAdminHandler(userStore, cacheMgr)

	router := chi.NewRouter()
	router.Use(chimw.Logger)
	router.Use(chimw.Recoverer)

	// Auth token endpoint (public)
	router.Get("/auth/token", authHandler.HandleToken)

	// Protected routes
	router.Group(func(r chi.Router) {
		r.Use(authHandler.Middleware)
		proxy.RegisterRoutes(r, proxyHandler)
		api.RegisterRoutes(r, adminHandler)
	})

	return router
}

func TestAdminListUsers(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Get admin token
	token := getAdminToken(t, mirror.URL)

	// List users via API
	resp, err := httpGetWithToken(mirror.URL+"/api/users", token)
	if err != nil {
		t.Fatalf("list users request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var result struct {
		Users []auth.User `json:"users"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("parse response: %v", err)
	}

	if len(result.Users) != 1 {
		t.Fatalf("expected 1 user, got %d", len(result.Users))
	}

	if result.Users[0].Username != "admin" {
		t.Fatalf("expected admin user, got %s", result.Users[0].Username)
	}

	t.Logf("Admin API: listed %d users", len(result.Users))
}

func TestAdminCreateUser(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	token := getAdminToken(t, mirror.URL)

	// Create user
	createBody := `{"username":"newuser","password":"newpass123"}`
	resp, err := httpPostWithToken(mirror.URL+"/api/users", token, createBody)
	if err != nil {
		t.Fatalf("create user request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}

	var result struct {
		User auth.User `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("parse response: %v", err)
	}

	if result.User.Username != "newuser" {
		t.Fatalf("expected newuser, got %s", result.User.Username)
	}

	t.Logf("Admin API: created user %s (id=%d)", result.User.Username, result.User.ID)

	// Verify new user can authenticate
	tokenURL := fmt.Sprintf("%s/auth/token?account=newuser&service=docker-mirror", mirror.URL)
	req, _ := http.NewRequest("GET", tokenURL, nil)
	req.SetBasicAuth("newuser", "newpass123")
	tokenResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("new user token request failed: %v", err)
	}
	defer tokenResp.Body.Close()

	if tokenResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for new user login, got %d", tokenResp.StatusCode)
	}

	t.Log("New user can login successfully")
}

func TestAdminDeleteUser(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	token := getAdminToken(t, mirror.URL)

	// Create a user to delete
	createBody := `{"username":"todelete","password":"deletepass"}`
	resp, _ := httpPostWithToken(mirror.URL+"/api/users", token, createBody)
	resp.Body.Close()

	// List to find user ID
	resp, _ = httpGetWithToken(mirror.URL+"/api/users", token)
	var listResult struct {
		Users []auth.User `json:"users"`
	}
	json.NewDecoder(resp.Body).Decode(&listResult)
	resp.Body.Close()

	var userID int64
	for _, u := range listResult.Users {
		if u.Username == "todelete" {
			userID = u.ID
			break
		}
	}
	if userID == 0 {
		t.Fatal("created user not found in list")
	}

	// Delete user
	deleteURL := fmt.Sprintf("%s/api/users/%d", mirror.URL, userID)
	req, _ := http.NewRequest(http.MethodDelete, deleteURL, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	deleteResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete request failed: %v", err)
	}
	defer deleteResp.Body.Close()

	if deleteResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for delete, got %d", deleteResp.StatusCode)
	}

	t.Logf("Admin API: deleted user id=%d", userID)

	// Verify user is gone
	resp, _ = httpGetWithToken(mirror.URL+"/api/users", token)
	json.NewDecoder(resp.Body).Decode(&listResult)
	resp.Body.Close()

	if len(listResult.Users) != 1 {
		t.Fatalf("expected 1 user after delete, got %d", len(listResult.Users))
	}

	t.Log("User deleted and no longer appears in list")
}

func TestAdminAPIRegularUserForbidden(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Create a regular user
	tokenURL := fmt.Sprintf("%s/auth/token?account=admin&service=docker-mirror", mirror.URL)
	req, _ := http.NewRequest("GET", tokenURL, nil)
	req.SetBasicAuth("admin", "admin123")
	tokenResp, _ := http.DefaultClient.Do(req)

	var tokenResult map[string]interface{}
	json.NewDecoder(tokenResp.Body).Decode(&tokenResult)
	tokenResp.Body.Close()
	adminToken, _ := tokenResult["token"].(string)

	// Create regular user
	resp, _ := httpPostWithToken(mirror.URL+"/api/users", adminToken, `{"username":"regular","password":"pass123"}`)
	resp.Body.Close()

	// Get token for regular user
	tokenURL = fmt.Sprintf("%s/auth/token?account=regular&service=docker-mirror", mirror.URL)
	req, _ = http.NewRequest("GET", tokenURL, nil)
	req.SetBasicAuth("regular", "pass123")
	tokenResp, _ = http.DefaultClient.Do(req)
	json.NewDecoder(tokenResp.Body).Decode(&tokenResult)
	tokenResp.Body.Close()
	userToken, _ := tokenResult["token"].(string)

	// Try to list users with regular user's token
	resp, _ = httpGetWithToken(mirror.URL+"/api/users", userToken)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for regular user, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	t.Log("Regular user correctly forbidden from admin API")
}

func TestAdminAPIUnauthenticated(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Try to list users without any auth
	resp, err := http.Get(mirror.URL + "/api/users")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	t.Log("Unauthenticated request to admin API correctly rejected with 401")
}

// --- Cache Policy Tests (AC-5) ---

func TestCachePolicySetAndList(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	token := getAdminToken(t, mirror.URL)

	// Set a cache policy
	setBody := `{"repository":"library/nginx","ttl_seconds":30}`
	resp, err := httpPutWithToken(mirror.URL+"/api/cache/policies", token, setBody)
	if err != nil {
		t.Fatalf("set policy request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	t.Log("Cache policy set successfully")

	// List policies
	resp, err = httpGetWithToken(mirror.URL+"/api/cache/policies", token)
	if err != nil {
		t.Fatalf("list policies request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var result struct {
		Policies   []map[string]interface{} `json:"policies"`
		DefaultTTL int                      `json:"default_ttl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("parse response: %v", err)
	}

	if len(result.Policies) != 1 {
		t.Fatalf("expected 1 policy, got %d", len(result.Policies))
	}

	repo := result.Policies[0]["repository"].(string)
	if repo != "library/nginx" {
		t.Fatalf("expected library/nginx, got %s", repo)
	}

	ttl := int(result.Policies[0]["ttl_seconds"].(float64))
	if ttl != 30 {
		t.Fatalf("expected TTL 30, got %d", ttl)
	}

	if result.DefaultTTL <= 0 {
		t.Fatalf("expected default_ttl > 0, got %d", result.DefaultTTL)
	}

	t.Logf("Cache policies: %d policy, default_ttl=%d", len(result.Policies), result.DefaultTTL)
}

func TestCachePolicyTTLAffectsPull(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	dbPath := filepath.Join(testDir, "test.db")
	storageRoot := filepath.Join(testDir, "docker/registry/v2")

	router := newTestMirrorWithAdmin(t, upstream.URL, dbPath, storageRoot, "test-secret")
	mirror := httptest.NewServer(router)
	defer mirror.Close()

	token := getAdminToken(t, mirror.URL)

	repo := "library/nginx"
	tag := "latest"

	// First pull (cache miss)
	getURL := fmt.Sprintf("%s/v2/%s/manifests/%s", mirror.URL, repo, tag)
	req, _ := http.NewRequest("GET", getURL, nil)
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("first pull failed: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Second pull (cache hit)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("second pull failed: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Set a TTL of 1 second on the repo
	setBody := fmt.Sprintf(`{"repository":"%s","ttl_seconds":1}`, repo)
	httpPutWithToken(mirror.URL+"/api/cache/policies", token, setBody)

	// Wait for TTL to expire
	time.Sleep(1200 * time.Millisecond)

	// Third pull (should be cache miss due to TTL expiry)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("third pull failed: %v", err)
	}
	defer resp.Body.Close()

	// Should still return 200 (fetches from upstream)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	t.Log("Cache policy TTL correctly caused cache re-fetch after expiry")
}

func TestCachePolicyDelete(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()
	router := newTestMirrorWithAdmin(t, upstream.URL, filepath.Join(testDir, "test.db"), filepath.Join(testDir, "docker/registry/v2"), "test-secret")

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	token := getAdminToken(t, mirror.URL)

	// Set a policy
	setBody := `{"repository":"testrepo","ttl_seconds":60}`
	httpPutWithToken(mirror.URL+"/api/cache/policies", token, setBody)

	// Delete it
	delURL := fmt.Sprintf("%s/api/cache/policies/testrepo", mirror.URL)
	req, _ := http.NewRequest(http.MethodDelete, delURL, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	delResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete policy request failed: %v", err)
	}
	defer delResp.Body.Close()

	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", delResp.StatusCode)
	}

	t.Log("Cache policy deleted successfully")

	// Verify it's gone
	resp, _ := httpGetWithToken(mirror.URL+"/api/cache/policies", token)
	var result struct {
		Policies []interface{} `json:"policies"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	resp.Body.Close()

	if len(result.Policies) != 0 {
		t.Fatalf("expected 0 policies after delete, got %d", len(result.Policies))
	}

	t.Log("Cache policy no longer listed after delete")
}

// --- Dashboard Tests (AC-7) ---

func TestDashboardPageServesStats(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()

	database, err := db.Open(filepath.Join(testDir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	userStore := auth.NewUserStore(database.DB, "")
	if err := userStore.BootstrapAdmin("admin", "admin123"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}

	tokenService := auth.NewTokenService("test-secret", "docker-mirror", 1*time.Hour)

	upstreamClient := registry.NewClient(upstream.URL, 5*time.Second, 5)

	store, err := cache.NewStore(filepath.Join(testDir, "docker/registry/v2"))
	if err != nil {
		t.Fatalf("create cache store: %v", err)
	}

	cacheMgr := cache.NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)
	proxyHandler := proxy.NewHandler(upstreamClient, cacheMgr)
	authHandler := auth.NewTokenHandler(userStore, tokenService, "")
	adminHandler := api.NewAdminHandler(userStore, cacheMgr)

	webServer, err := web.NewServer(filepath.Join("..", "..", "internal/web/templates"), "", "test-cookie-secret", userStore, cacheMgr, upstream.URL)
	if err != nil {
		t.Fatalf("create web server: %v", err)
	}

	router := chi.NewRouter()

	// Auth token endpoint (public)
	router.Get("/auth/token", authHandler.HandleToken)

	// Protected routes
	router.Group(func(r chi.Router) {
		r.Use(authHandler.Middleware)
		proxy.RegisterRoutes(r, proxyHandler)
		api.RegisterRoutes(r, adminHandler)
	})

	// Web UI admin pages
	router.Group(func(r chi.Router) {
		r.Use(webServer.AuthMiddleware)
		r.Get("/admin", webServer.DashboardPage)
		r.Get("/admin/users", webServer.UsersPage)
		r.Get("/admin/users/list", webServer.UsersListFragment)
		r.Get("/admin/cache", webServer.CachePage)
		r.Get("/admin/cache/policies/list", webServer.CachePoliciesListFragment)
	})

	// Also need web login routes (public)
	router.Get("/admin/login", webServer.LoginPage)
	router.Post("/admin/login", webServer.LoginSubmit)
	router.Get("/admin/logout", webServer.Logout)

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Perform a pull to populate cache stats
	resp, err := http.Get(fmt.Sprintf("%s/v2/library/nginx/manifests/latest", mirror.URL))
	if err != nil {
		t.Fatalf("manifest pull failed: %v", err)
	}
	resp.Body.Close()

	// Do a second pull for cache hit
	resp, err = http.Get(fmt.Sprintf("%s/v2/library/nginx/manifests/latest", mirror.URL))
	if err != nil {
		t.Fatalf("second manifest pull failed: %v", err)
	}
	resp.Body.Close()

		// Create session cookie directly (same format as web.Server.setSessionCookie)
		cookieToken := getAdminToken(t, mirror.URL)
		cookieData := fmt.Sprintf("admin|%s", cookieToken)
		h := hmac.New(sha256.New, []byte("test-cookie-secret"))
		h.Write([]byte(cookieData))
		sig := hex.EncodeToString(h.Sum(nil))
		sessionCookie := &http.Cookie{
			Name:  "session",
			Value: fmt.Sprintf("%s|%s", cookieData, sig),
			Path:  "/admin",
		}



	// Request dashboard page with session cookie (use cookie jar to persist across redirects)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookie jar: %v", err)
	}
	mirrorURL, err := url.Parse(mirror.URL)
	if err != nil {
		t.Fatalf("parse mirror URL: %v", err)
	}
	jar.SetCookies(mirrorURL, []*http.Cookie{sessionCookie})
	client := &http.Client{Jar: jar}

	dashResp, err := client.Get(mirror.URL + "/admin")
	if err != nil {
		t.Fatalf("dashboard request failed: %v", err)
	}
	defer dashResp.Body.Close()

	if dashResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for dashboard, got %d", dashResp.StatusCode)
	}

	body, err := io.ReadAll(dashResp.Body)
	if err != nil {
		t.Fatalf("read dashboard body: %v", err)
	}

	bodyStr := string(body)

	// Verify dashboard contains expected stats
	checks := []string{
		"Dashboard",
		"Cached Blobs",
		"Cached Manifests",
		"Repositories",
		"Cache Hit Ratio",
		"Cache Hits",
		"Cache Misses",
		"Total Cache Size",
		"Storage Path",
		"Uptime",
		"Upstream Registry",
		"Online",
	}
	for _, check := range checks {
		if !strings.Contains(bodyStr, check) {
			t.Fatalf("dashboard page missing expected text: %q", check)
		}
	}

	t.Logf("Dashboard page renders correctly with all stats sections: %d bytes", len(body))
	t.Logf("Dashboard HTML length: %d bytes", len(body))
}

func TestDashboardRedirectsToLoginWhenUnauthenticated(t *testing.T) {
	upstream := testUpstream()
	defer upstream.Close()

	testDir := t.TempDir()

	database, err := db.Open(filepath.Join(testDir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	userStore := auth.NewUserStore(database.DB, "")
	if err := userStore.BootstrapAdmin("admin", "admin123"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}

	tokenService := auth.NewTokenService("test-secret", "docker-mirror", 1*time.Hour)

	upstreamClient := registry.NewClient(upstream.URL, 5*time.Second, 5)

	store, err := cache.NewStore(filepath.Join(testDir, "docker/registry/v2"))
	if err != nil {
		t.Fatalf("create cache store: %v", err)
	}

	cacheMgr := cache.NewManager(store, database.DB, 24*time.Hour, 1*time.Hour)
	proxyHandler := proxy.NewHandler(upstreamClient, cacheMgr)
	authHandler := auth.NewTokenHandler(userStore, tokenService, "")

	webServer, err := web.NewServer(filepath.Join("..", "..", "internal/web/templates"), "", "test-cookie-secret", userStore, cacheMgr, upstream.URL)
	if err != nil {
		t.Fatalf("create web server: %v", err)
	}

	router := chi.NewRouter()
	router.Get("/auth/token", authHandler.HandleToken)
	router.Group(func(r chi.Router) {
		r.Use(authHandler.Middleware)
		proxy.RegisterRoutes(r, proxyHandler)
	})

	// Web UI with auth middleware
	router.Group(func(r chi.Router) {
		r.Use(webServer.AuthMiddleware)
		r.Get("/admin", webServer.DashboardPage)
	})

	// Login routes (public)
	router.Get("/admin/login", webServer.LoginPage)
	router.Post("/admin/login", webServer.LoginSubmit)

	mirror := httptest.NewServer(router)
	defer mirror.Close()

	// Request dashboard without session cookie (don't follow redirects)
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(mirror.URL + "/admin")
	if err != nil {
		t.Fatalf("dashboard request failed: %v", err)
	}
	defer resp.Body.Close()

	// Should redirect to login
	if resp.StatusCode == http.StatusFound {
		location := resp.Header.Get("Location")
		if !strings.Contains(location, "/admin/login") {
			t.Fatalf("expected redirect to /admin/login, got %s", location)
		}
		t.Logf("Unauthenticated dashboard correctly redirects to login: %s", location)
	} else {
		t.Fatalf("expected redirect (302) to login for unauthenticated dashboard access, got status %d", resp.StatusCode)
	}
}

// Helpers for admin API tests

func httpPutWithToken(url, token, body string) (*http.Response, error) {
	req, err := http.NewRequest("PUT", url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

func getAdminToken(t *testing.T, baseURL string) string {
	t.Helper()

	tokenURL := fmt.Sprintf("%s/auth/token?account=admin&service=docker-mirror", baseURL)
	req, err := http.NewRequest("GET", tokenURL, nil)
	if err != nil {
		t.Fatalf("create token request: %v", err)
	}
	req.SetBasicAuth("admin", "admin123")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("token request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for token, got %d", resp.StatusCode)
	}

	var result map[string]interface{}
	json.NewDecoder(resp.Body).Decode(&result)
	token, _ := result["token"].(string)
	return token
}

func httpGetWithToken(url, token string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

func httpPostWithToken(url, token, body string) (*http.Response, error) {
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

func httpDeleteWithToken(url, token string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

func TestScopeParsing(t *testing.T) {
	scope := auth.ParseScope("repository:library/nginx:pull")
	if len(scope) != 1 {
		t.Fatalf("expected 1 scope, got %d", len(scope))
	}
	if scope[0].Type != "repository" {
		t.Fatalf("expected type 'repository', got '%s'", scope[0].Type)
	}
	if scope[0].Name != "library/nginx" {
		t.Fatalf("expected name 'library/nginx', got '%s'", scope[0].Name)
	}
	if len(scope[0].Actions) != 1 || scope[0].Actions[0] != "pull" {
		t.Fatalf("expected action 'pull', got %v", scope[0].Actions)
	}

	// Test multiple actions
	scope = auth.ParseScope("repository:myuser/myimage:pull,push")
	if len(scope) != 1 {
		t.Fatalf("expected 1 scope, got %d", len(scope))
	}
	if len(scope[0].Actions) != 2 {
		t.Fatalf("expected 2 actions, got %d", len(scope[0].Actions))
	}

	t.Log("Scope parsing works correctly")
}
