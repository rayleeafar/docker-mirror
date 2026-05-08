package proxy

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// RegisterRoutes registers the Docker Registry V2 API routes on the given router.
// We use a catch-all for /v2/* and parse paths manually because repository names
// like "library/nginx" contain slashes that chi's URL parameters can't match.
func RegisterRoutes(r chi.Router, h *Handler) {
	// Health endpoint
	r.Get("/api/health", h.Health)

	// Docker Registry V2 API
	r.Get("/v2", h.Ping)
	r.Get("/v2/", h.Ping)

	// All other /v2/ routes go through the catch-all dispatcher
	r.Get("/v2/*", h.dispatchV2)
	r.Head("/v2/*", h.dispatchV2)
	r.Post("/v2/*", h.dispatchV2)
	r.Put("/v2/*", h.dispatchV2)
	r.Patch("/v2/*", h.dispatchV2)
	r.Delete("/v2/*", h.dispatchV2)
}

// withValue sets a context value and returns the new request.
func withValue(r *http.Request, key, value string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), contextKey(key), value))
}

// dispatchV2 parses the /v2/ sub-path and dispatches to the correct handler.
// Path structure: /v2/<rest>
func (h *Handler) dispatchV2(w http.ResponseWriter, r *http.Request) {
	path := chi.URLParam(r, "*")
	if path == "" {
		h.Ping(w, r)
		return
	}

	segments := splitPath(path)

	if len(segments) == 0 {
		h.Ping(w, r)
		return
	}

	// /v2/_catalog
	if len(segments) == 1 && segments[0] == "_catalog" {
		h.Catalog(w, r)
		return
	}

	// Find the type segment (blobs or manifests)
	typeIdx := -1
	for i, seg := range segments {
		if seg == "blobs" || seg == "manifests" {
			typeIdx = i
			break
		}
	}

	if typeIdx < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	// Everything before the type segment is the repository name
	name := strings.Join(segments[:typeIdx], "/")

	switch segments[typeIdx] {
	case "blobs":
		h.dispatchBlobOperation(w, r, name, segments, typeIdx)
	case "manifests":
		h.dispatchManifestOperation(w, r, name, segments, typeIdx)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// dispatchBlobOperation handles blob-related paths.
// Path patterns:
//   - {name}/blobs/uploads/         (POST)
//   - {name}/blobs/uploads/{uuid}   (GET, PATCH, PUT)
//   - {name}/blobs/{digest}         (GET, HEAD, DELETE)
func (h *Handler) dispatchBlobOperation(w http.ResponseWriter, r *http.Request, name string, segments []string, typeIdx int) {
	// Check for uploads sub-path
	if typeIdx+1 < len(segments) && segments[typeIdx+1] == "uploads" {
		// Check if there's a UUID
		if typeIdx+2 < len(segments) {
			// {name}/blobs/uploads/{uuid}
			uid := segments[typeIdx+2]
			r = withValue(r, string(ctxKeyUUID), uid)
			r = withValue(r, string(ctxKeyName), name)

			switch r.Method {
			case http.MethodGet:
				h.GetUploadStatus(w, r)
			case http.MethodPatch:
				h.UploadBlobChunk(w, r)
			case http.MethodPut:
				h.CompleteBlobUpload(w, r)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		// {name}/blobs/uploads/
		if r.Method == http.MethodPost {
			r = withValue(r, string(ctxKeyName), name)
			h.StartBlobUpload(w, r)
			return
		}

		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// {name}/blobs/{digest}
	if typeIdx+1 >= len(segments) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	digest := segments[typeIdx+1]
	r = withValue(r, string(ctxKeyName), name)
	r = withValue(r, string(ctxKeyDigest), digest)

	switch r.Method {
	case http.MethodGet:
		h.GetBlob(w, r)
	case http.MethodHead:
		h.CheckBlob(w, r)
	case http.MethodDelete:
		h.DeleteBlob(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// dispatchManifestOperation handles manifest-related paths.
// Path patterns:
//   - {name}/manifests/{reference}   (GET, HEAD, PUT, DELETE)
func (h *Handler) dispatchManifestOperation(w http.ResponseWriter, r *http.Request, name string, segments []string, typeIdx int) {
	if typeIdx+1 >= len(segments) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	reference := segments[typeIdx+1]
	r = withValue(r, string(ctxKeyName), name)
	r = withValue(r, string(ctxKeyReference), reference)

	switch r.Method {
	case http.MethodGet:
		h.GetManifest(w, r)
	case http.MethodHead:
		h.CheckManifest(w, r)
	case http.MethodPut:
		h.PutManifest(w, r)
	case http.MethodDelete:
		h.DeleteManifest(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// splitPath splits a URL path into non-empty segments.
func splitPath(path string) []string {
	var parts []string
	for _, p := range strings.Split(path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}
