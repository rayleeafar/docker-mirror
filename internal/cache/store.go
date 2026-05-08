package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Store handles filesystem storage for Docker Registry V2 data.
type Store struct {
	rootPath string
}

// NewStore creates a new cache store rooted at the given path.
func NewStore(rootPath string) (*Store, error) {
	if err := os.MkdirAll(rootPath, 0755); err != nil {
		return nil, fmt.Errorf("create cache root: %w", err)
	}
	return &Store{rootPath: rootPath}, nil
}

// RootPath returns the root filesystem path for the cache store.
func (s *Store) RootPath() string {
	return s.rootPath
}

// BlobPath returns the filesystem path for a blob identified by its digest.
func (s *Store) BlobPath(digest string) string {
	// Digest format: "sha256:<hex>"
	hash := digestHashPart(digest)
	return filepath.Join(s.rootPath, "blobs", "sha256", hash[:2], hash, "data")
}

// ManifestLinkPath returns the path for a manifest revision link file.
func (s *Store) ManifestLinkPath(repository, digest string) string {
	hash := digestHashPart(digest)
	return filepath.Join(s.rootPath, "repositories", repository, "_manifests", "revisions", "sha256", hash, "link")
}

// ManifestTagLinkPath returns the path for a manifest tag link file.
func (s *Store) ManifestTagLinkPath(repository, tag string) string {
	return filepath.Join(s.rootPath, "repositories", repository, "_manifests", "tags", tag, "current", "link")
}

// ManifestContentPath returns the path where the actual manifest JSON is stored.
func (s *Store) ManifestContentPath(repository, digest string) string {
	hash := digestHashPart(digest)
	return filepath.Join(s.rootPath, "repositories", repository, "_manifests", "revisions", "sha256", hash, "manifest.json")
}

// BlobExists checks if a blob exists in local storage.
func (s *Store) BlobExists(digest string) bool {
	path := s.BlobPath(digest)
	_, err := os.Stat(path)
	return err == nil
}

// ManifestExists checks if a manifest exists in local storage.
func (s *Store) ManifestExists(repository, reference string) bool {
	linkPath := s.ManifestTagLinkPath(repository, reference)
	if _, err := os.Stat(linkPath); err == nil {
		return true
	}
	// Also check by digest directly
	revPath := s.ManifestLinkPath(repository, reference)
	_, err := os.Stat(revPath)
	return err == nil
}

// ReadBlob reads a blob from local storage.
func (s *Store) ReadBlob(digest string) ([]byte, error) {
	path := s.BlobPath(digest)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", digest, err)
	}
	return data, nil
}

// WriteBlob writes a blob to local storage and verifies its digest.
func (s *Store) WriteBlob(digest string, data io.Reader) error {
	path := s.BlobPath(digest)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create blob directory: %w", err)
	}

	tmpPath := path + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create blob temp file: %w", err)
	}

	hash := sha256.New()
	written, err := io.Copy(f, io.TeeReader(data, hash))
	if err != nil {
		f.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write blob data: %w", err)
	}
	f.Close()

	computedDigest := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	if computedDigest != digest {
		os.Remove(tmpPath)
		return fmt.Errorf("digest mismatch: expected %s, got %s", digest, computedDigest)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename blob file: %w", err)
	}

	_ = written // used for debug logging
	return nil
}

// WriteBlobFromBytes writes a blob from a byte slice.
func (s *Store) WriteBlobFromBytes(digest string, data []byte) error {
	path := s.BlobPath(digest)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create blob directory: %w", err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("write blob file: %w", err)
	}
	return nil
}

// ReadManifest reads a manifest from local storage by tag or digest reference.
func (s *Store) ReadManifest(repository, reference string) ([]byte, string, error) {
	// First try to resolve via tag link
	linkPath := s.ManifestTagLinkPath(repository, reference)
	resolvedDigest := reference

	if data, err := os.ReadFile(linkPath); err == nil {
		resolvedDigest = string(data)
	}

	// Now read the manifest content
	contentPath := s.ManifestContentPath(repository, resolvedDigest)
	data, err := os.ReadFile(contentPath)
	if err != nil {
		return nil, "", fmt.Errorf("read manifest %s/%s: %w", repository, reference, err)
	}

	return data, resolvedDigest, nil
}

// WriteManifest stores a manifest and updates tag/digest links.
func (s *Store) WriteManifest(repository, reference, digest string, data []byte, contentType string) error {
	hash := digestHashPart(digest)

	// Write manifest content
	contentPath := s.ManifestContentPath(repository, digest)
	if err := os.MkdirAll(filepath.Dir(contentPath), 0755); err != nil {
		return fmt.Errorf("create manifest directory: %w", err)
	}
	if err := os.WriteFile(contentPath, data, 0644); err != nil {
		return fmt.Errorf("write manifest content: %w", err)
	}

	// Write revision link
	revDir := filepath.Join(s.rootPath, "repositories", repository, "_manifests", "revisions", "sha256", hash)
	if err := os.MkdirAll(revDir, 0755); err != nil {
		return fmt.Errorf("create revision directory: %w", err)
	}
	linkPath := filepath.Join(revDir, "link")
	if err := os.WriteFile(linkPath, []byte(digest), 0644); err != nil {
		return fmt.Errorf("write revision link: %w", err)
	}

	// Write tag link (if reference is a tag, not a digest)
	if !isDigest(reference) {
		tagDir := filepath.Join(s.rootPath, "repositories", repository, "_manifests", "tags", reference, "current")
		if err := os.MkdirAll(tagDir, 0755); err != nil {
			return fmt.Errorf("create tag directory: %w", err)
		}
		tagLinkPath := filepath.Join(tagDir, "link")
		if err := os.WriteFile(tagLinkPath, []byte(digest+"\n"), 0644); err != nil {
			return fmt.Errorf("write tag link: %w", err)
		}
	}

	_ = contentType
	return nil
}

// BlobSize returns the size of a cached blob in bytes.
func (s *Store) BlobSize(digest string) (int64, error) {
	path := s.BlobPath(digest)
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// ListRepositories lists all repositories that have cached data.
func (s *Store) ListRepositories() ([]string, error) {
	reposDir := filepath.Join(s.rootPath, "repositories")
	entries, err := os.ReadDir(reposDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}

	var repos []string
	for _, e := range entries {
		if e.IsDir() {
			repos = append(repos, e.Name())
		}
	}
	return repos, nil
}

// DeleteBlob removes a blob from local storage.
func (s *Store) DeleteBlob(digest string) error {
	path := s.BlobPath(digest)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete blob %s: %w", digest, err)
	}
	return nil
}

// DeleteManifest removes a manifest's revision files from local storage.
func (s *Store) DeleteManifest(repository, digest string) error {
	hash := digestHashPart(digest)

	// Remove revision link
	linkPath := filepath.Join(s.rootPath, "repositories", repository, "_manifests", "revisions", "sha256", hash, "link")
	os.Remove(linkPath)

	// Remove manifest content
	contentPath := filepath.Join(s.rootPath, "repositories", repository, "_manifests", "revisions", "sha256", hash, "manifest.json")
	os.Remove(contentPath)

	// Try to remove empty parent directories (best effort)
	os.Remove(filepath.Dir(linkPath))
	os.Remove(filepath.Dir(filepath.Dir(linkPath)))
	os.Remove(filepath.Dir(filepath.Dir(filepath.Dir(linkPath))))

	return nil
}

// digestHashPart extracts the hex hash portion from a digest string like "sha256:abc123...".
func digestHashPart(digest string) string {
	for i := len(digest) - 1; i >= 0; i-- {
		if digest[i] == ':' {
			return digest[i+1:]
		}
	}
	return digest
}

// isDigest checks if a reference is a digest (contains ":") vs a tag.
func isDigest(ref string) bool {
	for i := 0; i < len(ref); i++ {
		if ref[i] == ':' {
			return true
		}
	}
	return false
}

// IsDigest returns true if the reference looks like a content digest (contains ":").
func IsDigest(ref string) bool {
	return isDigest(ref)
}
