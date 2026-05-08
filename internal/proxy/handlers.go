package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/harness/docker-mirror/internal/cache"
	"github.com/harness/docker-mirror/internal/registry"
	"github.com/rs/zerolog/log"
)

// contextKey is used for storing request-scoped values in the context.
type contextKey string

func (c contextKey) String() string {
	return "proxy." + string(c)
}

const (
	ctxKeyName      contextKey = "name"
	ctxKeyDigest    contextKey = "digest"
	ctxKeyReference contextKey = "reference"
	ctxKeyUUID      contextKey = "uuid"
)

// uploadState tracks an in-progress blob upload session.
type uploadState struct {
	UUID       string
	Repository string
	Data       []byte
	StartedAt  time.Time
}

// Handler implements the Docker Registry HTTP API V2 proxy handlers.
type Handler struct {
	upstream *registry.Client
	cacheMgr *cache.Manager

	mu      sync.Mutex
	uploads map[string]*uploadState
}

// NewHandler creates a new proxy handler.
func NewHandler(upstream *registry.Client, cm *cache.Manager) *Handler {
	return &Handler{
		upstream: upstream,
		cacheMgr: cm,
		uploads:  make(map[string]*uploadState),
	}
}

// Ping handles GET /v2/ — API version check.
func (h *Handler) Ping(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.WriteHeader(http.StatusOK)
	jsonResponse(w, http.StatusOK, map[string]string{})
}

// --- Blob Pull Handlers ---

// CheckBlob handles HEAD /v2/{name}/blobs/{digest}.
func (h *Handler) CheckBlob(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	digest := r.Context().Value(ctxKeyDigest).(string)

	log.Debug().Str("name", name).Str("digest", shortDigest(digest)).Msg("check blob")

	if h.cacheMgr.IsCacheHit(name, digest, "blob") {
		size, err := h.cacheMgr.Store().BlobSize(digest)
		if err == nil {
			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.Header().Set(registry.HeaderContentDigest, digest)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
			w.WriteHeader(http.StatusOK)
			log.Info().Str("name", name).Str("digest", shortDigest(digest)).Msg("cache HIT (blob)")
			return
		}
	}

	// Cache miss - check upstream
	upstreamResp, err := h.upstream.HeadBlob(name, digest)
	if err != nil {
		log.Warn().Err(err).Str("name", name).Str("digest", shortDigest(digest)).Msg("cache MISS and upstream error")
		w.WriteHeader(http.StatusNotFound)
		return
	}

	log.Info().Str("name", name).Str("digest", shortDigest(digest)).Msg("cache MISS (blob)")

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderContentDigest, digest)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", upstreamResp.ContentLength))
	w.WriteHeader(upstreamResp.StatusCode)
}

// GetBlob handles GET /v2/{name}/blobs/{digest}.
func (h *Handler) GetBlob(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	digest := r.Context().Value(ctxKeyDigest).(string)

	log.Debug().Str("name", name).Str("digest", shortDigest(digest)).Msg("get blob")

	if h.cacheMgr.IsCacheHit(name, digest, "blob") {
		data, err := h.cacheMgr.Store().ReadBlob(digest)
		if err == nil {
			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.Header().Set(registry.HeaderContentDigest, digest)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			log.Info().Str("name", name).Str("digest", shortDigest(digest)).Msg("cache HIT (blob)")
			return
		}
		h.cacheMgr.RemoveCache(name, digest, "blob")
	}

	log.Info().Str("name", name).Str("digest", shortDigest(digest)).Msg("cache MISS (blob) — fetching from upstream")

	upstreamResp, err := h.upstream.GetBlobReader(name, digest)
	if err != nil {
		log.Error().Err(err).Str("name", name).Str("digest", shortDigest(digest)).Msg("failed to fetch blob from upstream")
		http.Error(w, "failed to fetch blob from upstream", http.StatusNotFound)
		return
	}
	defer upstreamResp.Body.Close()

	data, err := io.ReadAll(upstreamResp.Body)
	if err != nil {
		log.Error().Err(err).Msg("failed to read blob data from upstream")
		http.Error(w, "failed to read blob data", http.StatusInternalServerError)
		return
	}

	if err := h.cacheMgr.Store().WriteBlobFromBytes(digest, data); err != nil {
		log.Error().Err(err).Str("digest", shortDigest(digest)).Msg("failed to cache blob")
	} else {
		h.cacheMgr.RecordCache(name, digest, "blob", int64(len(data)))
	}

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderContentDigest, digest)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

// DeleteBlob handles DELETE /v2/{name}/blobs/{digest}.
func (h *Handler) DeleteBlob(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	digest := r.Context().Value(ctxKeyDigest).(string)

	log.Debug().Str("name", name).Str("digest", shortDigest(digest)).Msg("delete blob")

	if err := h.cacheMgr.Store().DeleteBlob(digest); err != nil {
		log.Error().Err(err).Str("digest", shortDigest(digest)).Msg("failed to delete blob")
		jsonError(w, http.StatusInternalServerError, "BLOB_UNKNOWN", "failed to delete blob")
		return
	}
	h.cacheMgr.RemoveCache(name, digest, "blob")

	w.WriteHeader(http.StatusAccepted)
}

// --- Blob Upload Handlers ---

// StartBlobUpload handles POST /v2/{name}/blobs/uploads/ — initiates a blob upload.
func (h *Handler) StartBlobUpload(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)

	uid := uuid.New().String()

	h.mu.Lock()
	h.uploads[uid] = &uploadState{
		UUID:       uid,
		Repository: name,
		Data:       nil,
		StartedAt:  time.Now(),
	}
	h.mu.Unlock()

	location := fmt.Sprintf("/v2/%s/blobs/uploads/%s", name, uid)

	log.Debug().Str("name", name).Str("uuid", uid).Msg("started blob upload")

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderLocation, location)
	w.Header().Set(registry.HeaderRange, "0-0")
	w.Header().Set(registry.HeaderUploadUUID, uid)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusAccepted)
}

// UploadBlobChunk handles PATCH /v2/{name}/blobs/uploads/{uuid} — appends data to an upload.
func (h *Handler) UploadBlobChunk(w http.ResponseWriter, r *http.Request) {
	uid := r.Context().Value(ctxKeyUUID).(string)

	h.mu.Lock()
	us, ok := h.uploads[uid]
	if !ok {
		h.mu.Unlock()
		log.Warn().Str("uuid", uid).Msg("upload not found for PATCH")
		jsonError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown")
		return
	}
	h.mu.Unlock()

	data, err := io.ReadAll(r.Body)
	if err != nil {
		log.Error().Err(err).Str("uuid", uid).Msg("failed to read upload chunk")
		jsonError(w, http.StatusInternalServerError, "BLOB_UPLOAD_INVALID", "failed to read chunk")
		return
	}

	h.mu.Lock()
	us.Data = append(us.Data, data...)
	offset := int64(len(us.Data))
	h.mu.Unlock()

	location := fmt.Sprintf("/v2/%s/blobs/uploads/%s", us.Repository, uid)

	log.Debug().Str("uuid", uid).Int("chunk_size", len(data)).Int64("total", offset).Msg("upload chunk received")

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderLocation, location)
	w.Header().Set(registry.HeaderRange, fmt.Sprintf("0-%d", offset))
	w.Header().Set(registry.HeaderUploadUUID, uid)
	w.WriteHeader(http.StatusAccepted)
}

// CompleteBlobUpload handles PUT /v2/{name}/blobs/uploads/{uuid}?digest=<digest> — finalizes upload.
func (h *Handler) CompleteBlobUpload(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	uid := r.Context().Value(ctxKeyUUID).(string)
	digest := r.URL.Query().Get("digest")

	if digest == "" {
		log.Warn().Str("uuid", uid).Msg("upload completion missing digest query param")
		jsonError(w, http.StatusBadRequest, "DIGEST_INVALID", "digest parameter required")
		return
	}

	h.mu.Lock()
	us, ok := h.uploads[uid]
	if !ok {
		h.mu.Unlock()
		log.Warn().Str("uuid", uid).Msg("upload not found for PUT completion")
		jsonError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown")
		return
	}
	// Remove from in-progress tracking
	delete(h.uploads, uid)
	h.mu.Unlock()

	// Read any remaining body data (for monolithic uploads where POST was empty)
	remaining, err := io.ReadAll(r.Body)
	if err != nil {
		log.Error().Err(err).Str("uuid", uid).Msg("failed to read remaining upload body")
		jsonError(w, http.StatusInternalServerError, "BLOB_UPLOAD_INVALID", "failed to read body")
		return
	}

	// Combine previously uploaded data (from PATCH) with any remaining (from PUT body)
	allData := append(us.Data, remaining...)

	// Verify digest
	hash := sha256.Sum256(allData)
	computedDigest := "sha256:" + hex.EncodeToString(hash[:])
	if computedDigest != digest {
		log.Error().Str("expected", digest).Str("computed", computedDigest).Msg("digest mismatch on blob upload")
		jsonError(w, http.StatusBadRequest, "DIGEST_INVALID", fmt.Sprintf("digest mismatch: expected %s, computed %s", digest, computedDigest))
		return
	}

	// Store blob locally (no upstream forwarding)
	if err := h.cacheMgr.Store().WriteBlobFromBytes(digest, allData); err != nil {
		log.Error().Err(err).Str("digest", shortDigest(digest)).Msg("failed to store uploaded blob")
		jsonError(w, http.StatusInternalServerError, "BLOB_UPLOAD_INVALID", "failed to store blob")
		return
	}
	h.cacheMgr.RecordCache(name, digest, "blob", int64(len(allData)))

	location := fmt.Sprintf("/v2/%s/blobs/%s", name, digest)

	log.Info().Str("name", name).Str("digest", shortDigest(digest)).Int("size", len(allData)).Msg("blob upload complete (local storage)")

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderLocation, location)
	w.Header().Set(registry.HeaderContentDigest, digest)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// GetUploadStatus handles GET /v2/{name}/blobs/uploads/{uuid}.
func (h *Handler) GetUploadStatus(w http.ResponseWriter, r *http.Request) {
	uid := r.Context().Value(ctxKeyUUID).(string)

	h.mu.Lock()
	us, ok := h.uploads[uid]
	h.mu.Unlock()

	if !ok {
		log.Warn().Str("uuid", uid).Msg("upload not found for status check")
		jsonError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown")
		return
	}

	location := fmt.Sprintf("/v2/%s/blobs/uploads/%s", us.Repository, uid)
	offset := int64(len(us.Data))

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderLocation, location)
	w.Header().Set(registry.HeaderRange, fmt.Sprintf("0-%d", offset))
	w.Header().Set(registry.HeaderUploadUUID, uid)
	w.WriteHeader(http.StatusNoContent)
}

// --- Manifest Handlers ---

// resolveManifestTag attempts to resolve a tag reference to its content digest
// from the local cache. Returns the digest if found, or the original reference.
func (h *Handler) resolveManifestTag(name, reference string) (string, bool) {
	if cache.IsDigest(reference) {
		return reference, false
	}
	linkPath := h.cacheMgr.Store().ManifestTagLinkPath(name, reference)
	data, err := os.ReadFile(linkPath)
	if err != nil {
		return reference, false
	}
	digest := strings.TrimSpace(string(data))
	if digest == "" {
		return reference, false
	}
	return digest, true
}

// CheckManifest handles HEAD /v2/{name}/manifests/{reference}.
func (h *Handler) CheckManifest(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	reference := r.Context().Value(ctxKeyReference).(string)

	log.Debug().Str("name", name).Str("reference", reference).Msg("check manifest")

	resolvedDigest, hasLocal := h.resolveManifestTag(name, reference)
	cacheKey := resolvedDigest

	if hasLocal && h.cacheMgr.IsCacheHit(name, cacheKey, "manifest") {
		data, _, err := h.cacheMgr.Store().ReadManifest(name, resolvedDigest)
		if err == nil {
			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.Header().Set(registry.HeaderContentDigest, resolvedDigest)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.Header().Set("Content-Type", detectManifestMediaType(data))
			w.WriteHeader(http.StatusOK)
			log.Info().Str("name", name).Str("reference", reference).Msg("cache HIT (manifest)")
			return
		}
	}

	upstreamResp, err := h.upstream.HeadManifest(name, reference)
	if err != nil {
		log.Warn().Err(err).Str("name", name).Str("reference", reference).Msg("cache MISS and upstream error")
		w.WriteHeader(http.StatusNotFound)
		return
	}

	log.Info().Str("name", name).Str("reference", reference).Msg("cache MISS (manifest)")

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderContentDigest, upstreamResp.ContentDigest)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", upstreamResp.ContentLength))
	w.Header().Set("Content-Type", upstreamResp.ContentType)
	w.WriteHeader(upstreamResp.StatusCode)
}

// GetManifest handles GET /v2/{name}/manifests/{reference}.
func (h *Handler) GetManifest(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	reference := r.Context().Value(ctxKeyReference).(string)

	log.Debug().Str("name", name).Str("reference", reference).Msg("get manifest")

	resolvedDigest, hasLocal := h.resolveManifestTag(name, reference)
	cacheKey := resolvedDigest

	if hasLocal && h.cacheMgr.IsCacheHit(name, cacheKey, "manifest") {
		data, _, err := h.cacheMgr.Store().ReadManifest(name, resolvedDigest)
		if err == nil {
			w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
			w.Header().Set(registry.HeaderContentDigest, resolvedDigest)
			w.Header().Set("Content-Type", detectManifestMediaType(data))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			log.Info().Str("name", name).Str("reference", reference).Msg("cache HIT (manifest)")
			return
		}
		h.cacheMgr.RemoveCache(name, resolvedDigest, "manifest")
	}

	log.Info().Str("name", name).Str("reference", reference).Msg("cache MISS (manifest) — fetching from upstream")

	upstreamResp, err := h.upstream.GetManifest(name, reference)
	if err != nil {
		log.Error().Err(err).Str("name", name).Str("reference", reference).Msg("failed to fetch manifest from upstream")
		http.Error(w, "failed to fetch manifest from upstream", http.StatusNotFound)
		return
	}

	if upstreamResp.StatusCode != http.StatusOK {
		w.WriteHeader(upstreamResp.StatusCode)
		w.Write(upstreamResp.Body)
		return
	}

	digest := upstreamResp.ContentDigest
	data := upstreamResp.Body

	if err := h.cacheMgr.Store().WriteManifest(name, reference, digest, data, upstreamResp.ContentType); err != nil {
		log.Error().Err(err).Str("name", name).Str("reference", reference).Msg("failed to cache manifest")
	} else {
		h.cacheMgr.RecordCache(name, digest, "manifest", int64(len(data)))
	}

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderContentDigest, digest)
	w.Header().Set("Content-Type", upstreamResp.ContentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

// PutManifest handles PUT /v2/{name}/manifests/{reference} — push a manifest.
func (h *Handler) PutManifest(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	reference := r.Context().Value(ctxKeyReference).(string)

	data, err := io.ReadAll(r.Body)
	if err != nil {
		log.Error().Err(err).Str("name", name).Msg("failed to read manifest body on push")
		jsonError(w, http.StatusInternalServerError, "MANIFEST_INVALID", "failed to read manifest body")
		return
	}

	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = registry.MediaTypeManifestV2
	}

	// Compute digest from manifest content
	hash := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(hash[:])

	// Store locally (no upstream forwarding)
	if err := h.cacheMgr.Store().WriteManifest(name, reference, digest, data, contentType); err != nil {
		log.Error().Err(err).Str("name", name).Str("reference", reference).Msg("failed to store pushed manifest")
		jsonError(w, http.StatusInternalServerError, "MANIFEST_INVALID", "failed to store manifest")
		return
	}
	h.cacheMgr.RecordCache(name, digest, "manifest", int64(len(data)))

	location := fmt.Sprintf("/v2/%s/manifests/%s", name, digest)

	log.Info().Str("name", name).Str("reference", reference).Str("digest", shortDigest(digest)).Msg("manifest push complete (local storage)")

	w.Header().Set(registry.HeaderDockerDistributionAPI, registry.HeaderDockerDistributionAPIValue)
	w.Header().Set(registry.HeaderLocation, location)
	w.Header().Set(registry.HeaderContentDigest, digest)
	w.WriteHeader(http.StatusCreated)
}

// DeleteManifest handles DELETE /v2/{name}/manifests/{reference}.
func (h *Handler) DeleteManifest(w http.ResponseWriter, r *http.Request) {
	name := r.Context().Value(ctxKeyName).(string)
	reference := r.Context().Value(ctxKeyReference).(string)

	digest, hasLocal := h.resolveManifestTag(name, reference)

	if hasLocal {
		h.cacheMgr.RemoveCache(name, digest, "manifest")

		// Remove tag link
		tagLinkPath := h.cacheMgr.Store().ManifestTagLinkPath(name, reference)
		os.Remove(tagLinkPath)

		log.Info().Str("name", name).Str("reference", reference).Msg("manifest deleted")
	} else {
		log.Warn().Str("name", name).Str("reference", reference).Msg("manifest not found for deletion")
	}

	w.WriteHeader(http.StatusAccepted)
}

// --- Catalog and Health ---

// Catalog handles GET /v2/_catalog.
func (h *Handler) Catalog(w http.ResponseWriter, r *http.Request) {
	localRepos, err := h.cacheMgr.Store().ListRepositories()
	if err != nil {
		log.Error().Err(err).Msg("list repositories")
	}

	repos := localRepos
	if repos == nil {
		repos = []string{}
	}

	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"repositories": repos,
	})
}

// Health handles GET /api/health.
func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	upstreamOK := true
	if err := h.upstream.Ping(); err != nil {
		upstreamOK = false
	}

	stats := h.cacheMgr.GetStats()

	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"status":         "ok",
		"upstream":       upstreamOK,
		"cache_hits":     stats.HitCount,
		"cache_misses":   stats.MissCount,
		"uptime_seconds": stats.UptimeSeconds,
	})
}

// --- Helpers ---

// jsonResponse writes a JSON response.
func jsonResponse(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

// jsonError writes a JSON error response in Docker Registry V2 format.
func jsonError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"errors": []map[string]string{
			{"code": code, "message": message},
		},
	})
}

// detectManifestMediaType attempts to detect the manifest media type from content.
func detectManifestMediaType(data []byte) string {
	var mediaType struct {
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal(data, &mediaType); err != nil {
		return registry.MediaTypeManifestV2
	}
	if mediaType.MediaType != "" {
		return mediaType.MediaType
	}
	return registry.MediaTypeManifestV2
}

// shortDigest returns the first 20 characters of a digest for logging.
func shortDigest(digest string) string {
	if len(digest) > 20 {
		return digest[:20]
	}
	return digest
}

// Ensure at least sha256 import is used
var _ = sha256.BlockSize
