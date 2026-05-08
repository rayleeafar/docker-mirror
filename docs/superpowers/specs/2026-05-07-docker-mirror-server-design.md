# Docker Mirror Server — Design Spec

## Overview

A complete Docker registry mirror/proxy server written in Go. It implements the Docker Registry HTTP API V2 as a pull-through cache with write-through push support, per-user authentication, configurable per-repository cache TTL, and an HTMX-based web management UI.

## Architecture

```
┌─────────────┐     ┌───────────────────────────────────┐     ┌────────────┐
│ Docker Client│────▶│         Docker Mirror Server       │────▶│ Docker Hub │
└─────────────┘     │                                   │     └────────────┘
                    │  ┌──────────┐  ┌────────┐  ┌───┐  │
                    │  │ Registry │  │ Cache  │  │Auth│  │
                    │  │  Proxy   │  │Manager │  │Mod │  │
                    │  └──────────┘  └────────┘  └───┘  │
                    │  ┌──────────────────────────┐      │
                    │  │    Web UI  + Admin API    │      │
                    │  └──────────────────────────┘      │
                    └───────────────────────────────────┘
```

### Core components

**Registry Proxy** — Implements all Docker Registry HTTP API V2 endpoints. On pull: checks local cache first (respecting TTL), proxies to upstream on miss, caches the response, serves. On push: stores locally and optionally proxies to upstream (write-through).

**Cache Manager** — Orchestrates blob/manifest storage on the local filesystem using the standard Docker Registry V2 layout. Evaluates TTL policies on every cache lookup. Runs periodic garbage collection to reclaim space from expired, unreferenced blobs.

**Auth Module** — Handles two auth domains: (1) Docker registry Bearer token auth (401 challenge → JWT grant flow per Docker registry auth spec), (2) Web UI session auth. Manages mirror user accounts and per-user encrypted Docker Hub credentials for private image pulls.

**Admin API** — REST API for web UI consumption: user CRUD, cache policy management, system statistics.

**Web UI** — HTMX + Go `html/template` management dashboard: cache overview, repository browser, cache TTL settings, user management, Docker Hub credential linking.

### Storage layout

```filesystem
/data/mirror/
├── docker/registry/v2/
│   ├── blobs/sha256/<first-two-hex>/<full-hash>/data   # blob content addressed by digest
│   └── repositories/<namespace>/_manifests/
│       ├── revisions/sha256/<full-hash>/link            # manifest content addressed by digest
│       └── tags/<tag>/current/link                       # tag → revision pointer
├── docker.db                                            # SQLite: users, credentials, policies, metadata
└── config.yaml                                          # server configuration
```

### Data flow — pull

1. Docker client sends `GET /v2/<name>/manifests/<tag>`
2. Mirror checks JWT auth (if repository is private or user auth required)
3. Mirror checks local cache: does the manifest exist and is it within its TTL?
4. Cache hit → return manifest from local storage immediately
5. Cache miss → proxy request to Docker Hub, store response locally, return to client
6. Docker client parses manifest, requests blobs via `GET /v2/<name>/blobs/<digest>`
7. Same cache-or-proxy logic applies per blob

### Data flow — push

1. Docker client sends `POST /v2/<name>/blobs/uploads/` to start blob upload
2. Mirror accepts the upload session, stores chunks as they arrive via `PATCH`
3. Client completes upload via `PUT /v2/<name>/blobs/uploads/<uuid>` with digest
4. Mirror verifies digest, stores blob locally, forwards blob to Docker Hub
5. Client pushes manifest via `PUT /v2/<name>/manifests/<tag>`
6. Mirror stores manifest locally, forwards manifest to Docker Hub

### Auth token flow

1. Docker client requests a protected endpoint
2. Mirror returns `401 Www-Authenticate: Bearer realm="...",service="docker-mirror",scope="repository:<name>:pull,push"`
3. Client re-sends with `Authorization: Basic <base64(user:password)>`
4. Mirror validates credentials against SQLite users table, issues signed JWT
5. Client uses Bearer token for subsequent requests within the token's expiry window
6. Mirror validates JWT scope on each proxied registry request

### SQLite schema

- `users` — id, username, password_hash (bcrypt), role (admin/user), created_at, updated_at
- `credentials` — id, user_id (FK), registry_host, username, encrypted_password_or_token, created_at, updated_at
- `cache_policies` — id, repository_name (glob or exact), ttl_seconds, created_at, updated_at
- `cache_blobs` — id, repository, digest, size_bytes, cached_at, expires_at
- `cache_manifests` — id, repository, tag, digest, size_bytes, cached_at, expires_at
- `auth_tokens` — id, jti, user_id, expires_at (for token revocation)

## Key design decisions

1. **HTMX over SPA** — Single binary with no separate frontend build step. Simplifies deployment dramatically.
2. **Filesystem blob storage using Registry V2 layout** — Compatible with existing Docker registry tooling; straightforward to inspect and debug.
3. **SQLite for metadata** — No external database dependency. Pure-Go driver (`modernc.org/sqlite`) avoids CGO requirements.
4. **chi router** — Lightweight, stdlib-compatible, well-maintained. No framework overhead.
5. **Per-user Docker Hub credentials** — Each mirror user stores their own upstream credentials encrypted at rest. Most flexible for multi-tenant scenarios.
6. **Write-through push** — Ensures the mirror remains consistent with Docker Hub while also caching locally for fast subsequent pulls.

## Out of scope

- Multi-region or distributed cache federation
- S3/GCS/Azure Blob storage backends (filesystem-only)
- Webhook notifications on push
- OCI artifact types beyond container images
- Image vulnerability scanning
- Built-in rate limiting per user
- LDAP/OIDC integration
- Horizontal scaling
- Prometheus metrics

## Dependencies

| Module | Purpose |
|--------|---------|
| `go-chi/chi/v5` | HTTP router |
| `modernc.org/sqlite` | SQLite driver (pure Go, no CGO) |
| `golang-jwt/jwt/v5` | JWT for Docker registry auth |
| `google/uuid` | UUID for upload sessions |
| `rs/zerolog` | Structured logging |
| `golang.org/x/crypto` | bcrypt for password hashing |
