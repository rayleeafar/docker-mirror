## Goal

Build a Go-based Docker registry mirror server with a web management UI that proxies pull/push to Docker Hub, caches images locally with configurable TTL-based expiration, and supports per-user Docker Hub credential linking for private image access.

## Context

- **Greenfield project**: the workspace at `/home/harness/cyops_data/workspace/docker-mirror` is empty.
- **Key constraint**: Docker Engine requires registry communication over HTTPS. The mirror must support TLS termination or be deployable behind a TLS-terminating reverse proxy.
- **Key constraint**: The Docker Registry HTTP API V2 is the standard. All client tooling (`docker pull`, `docker push`, `docker login`, `docker manifest`) speaks this protocol.
- **Resolved assumptions**:
  - **Auth model**: Mirror has its own user accounts (admin-created). Each user links their own Docker Hub credentials for private image pulls.
  - **Push behavior**: Local-only storage. Pushed images are stored in the mirror but NOT forwarded to Docker Hub. The mirror functions as a discrete registry that also has pull-through caching from upstream.
  - **Upstream**: Docker Hub as default, configurable to other registries via config.
  - **Storage**: Local filesystem for blob/manifest storage; SQLite for metadata (users, TTL policies, auth tokens, cache index).
  - **Web UI tech**: HTMX + Go `html/template` — single binary, no separate frontend build step.
  - **Deployment**: Docker container + standalone binary options, with `Dockerfile` and `docker-compose.yml`.

## Acceptance Criteria

- **AC-1: Docker pull works through the mirror (cache miss proxy, cache hit serve)**
  - `docker pull localhost:5000/library/nginx:latest` succeeds on first pull (proxied from Docker Hub, cached).
  - Second pull (cache hit) serves from local storage without upstream request.
  - Manifests and blobs are stored in the Docker Registry V2 filesystem layout under `/data/mirror/docker/registry/v2/`.
  - Verification: `docker pull`, check logs for "cache HIT" vs "cache MISS", inspect storage directory.

- **AC-2: Docker push works through the mirror (local-only storage)**
  - `docker tag` + `docker push localhost:5000/myuser/myimage:latest` succeeds.
  - Pushed blobs and manifests are stored locally. No upstream forwarding occurs.
  - Subsequent pull of the pushed image serves from local storage.
  - Verification: `docker push`, then `docker pull` from a second client, check local storage for the pushed content.

- **AC-3: Docker login to the mirror authenticates users**
  - `docker login localhost:5000 -u admin -p <password>` succeeds.
  - The mirror issues a Bearer JWT token per the Docker registry auth spec (token scope is `repository:<name>:pull,push`).
  - Unauthenticated pulls from private repos are rejected with 401.
  - Verification: `docker login` succeeds, `docker pull` of private repo with login succeeds, `docker pull` without login returns 401.

- **AC-4: Admin can create/manage mirror users via web UI**
  - Web UI has a user management page (`/admin/users`) showing a list of users.
  - Admin can create new users (username + password), delete users, and list all users.
  - Admin user is bootstrapped from config or first-run setup.
  - Verification: create user via UI, login as that user, delete user, verify they can no longer login.

- **AC-5: Admin can configure per-repository cache TTL via web UI**
  - Web UI has a cache settings page (`/admin/cache`) listing all cached repositories with their current TTL.
  - Admin can set a global default TTL (e.g., 24h) and override per repository.
  - Expired cache entries are not served; the mirror re-pulls from upstream on the next request.
  - Verification: set a TTL of 30s on a repo, wait, pull — verify cache miss (re-fetch from upstream).

- **AC-6: Cache garbage collection removes expired blobs**
  - A background GC goroutine runs on a configurable interval (default: 1h).
  - GC scans all cached repositories, identifies expired manifests, and removes unreferenced blobs.
  - GC progress and reclaimed space are logged.
  - Verification: set short TTL, let GC run, verify disk space is reclaimed for expired blobs that have no remaining references.

- **AC-7: Web UI dashboard shows mirror health and cache statistics**
  - Dashboard (`/admin/`) displays: total cache size, number of cached repositories, number of cached blobs, cache hit/miss ratio, disk usage, uptime, upstream registry status.
  - Verification: navigate to dashboard, verify numbers are populated and match `du -sh` on storage.

- **AC-8: User can link their Docker Hub credentials for private image access**
  - Web UI has a settings page where users can enter their Docker Hub username + password or token.
  - Linked credentials are stored encrypted (AES-256-GCM) in SQLite, linked per user.
  - When the mirror needs to pull a private image, it uses the requesting user's linked Docker Hub credentials.
  - Verification: link Docker Hub token via UI, pull a private image the user has access to, verify it succeeds. Remove credentials, verify the same pull returns 401/403 from upstream.

## Implementation Notes

### Technical architecture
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

### Dependencies (Go modules)
- `github.com/go-chi/chi/v5` — HTTP router (lightweight, stdlib `net/http` compatible)
- `modernc.org/sqlite` — pure-Go SQLite (no CGO)
- `github.com/golang-jwt/jwt/v5` — JWT for registry auth tokens
- `github.com/google/uuid` — UUID for blob upload sessions
- `github.com/rs/zerolog` — structured logging
- `gopkg.in/yaml.v3` — config file parsing

### Registry API V2 endpoints to implement
| Method | Path | Purpose |
|--------|------|---------|
| GET | `/v2/` | API version check |
| GET | `/v2/<name>/blobs/<digest>` | Blob download (pull) |
| HEAD | `/v2/<name>/blobs/<digest>` | Blob existence check |
| DELETE | `/v2/<name>/blobs/<digest>` | Blob deletion |
| GET | `/v2/<name>/manifests/<reference>` | Manifest download (pull) |
| HEAD | `/v2/<name>/manifests/<reference>` | Manifest existence check |
| PUT | `/v2/<name>/manifests/<reference>` | Manifest upload (push) |
| DELETE | `/v2/<name>/manifests/<reference>` | Manifest deletion |
| POST | `/v2/<name>/blobs/uploads/` | Initiate blob upload |
| PATCH | `/v2/<name>/blobs/uploads/<uuid>` | Upload blob chunk |
| PUT | `/v2/<name>/blobs/uploads/<uuid>` | Complete blob upload |
| GET | `/v2/<name>/blobs/uploads/<uuid>` | Upload status |
| GET | `/v2/_catalog` | Repository list |

### Auth token flow
1. Client requests a protected endpoint → server returns `401 Www-Authenticate: Bearer realm="...",service="...",scope="..."`
2. Client presents credentials (`docker login`) → server validates against local user DB and returns a signed JWT with scoped access
3. Client uses Bearer token for subsequent requests
4. The mirror validates the JWT on each request against the required scope
5. For private images requiring upstream auth, the mirror uses the requesting user's linked Docker Hub credentials from the encrypted store

### Cache storage layout
```filesystem
/data/mirror/
├── docker/registry/v2/
│   ├── blobs/sha256/<first-two-hex>/<full-hash>/data          # blob content
│   └── repositories/<namespace>/_manifests/
│       ├── revisions/sha256/<full-hash>/link                   # points to manifest content
│       └── tags/<tag>/current/link                              # points to revision digest
├── docker.db                                                   # SQLite database
└── config.yaml                                                 # server config
```

### SQLite schema
- **users**: `id INTEGER PK`, `username TEXT UNIQUE`, `password_hash TEXT`, `role TEXT DEFAULT 'user'`, `created_at DATETIME`
- **credentials**: `id INTEGER PK`, `user_id INTEGER FK`, `registry_host TEXT DEFAULT 'registry-1.docker.io'`, `username TEXT`, `encrypted_password TEXT`, `created_at DATETIME` (one entry per user per registry)
- **cache_policies**: `id INTEGER PK`, `repository TEXT UNIQUE`, `ttl_seconds INTEGER`, `created_at DATETIME`, `updated_at DATETIME`
- **cache_metadata**: `id INTEGER PK`, `repository TEXT`, `digest TEXT`, `kind TEXT CHECK(kind IN ('blob','manifest'))`, `size_bytes INTEGER`, `cached_at DATETIME`, `last_accessed DATETIME`

### Implementation batches

**Batch 1 — Foundation**: `cmd/server/main.go`, `internal/config/config.go`, `internal/db/db.go`, `internal/db/migrations.go`, `go.mod`, `config.yaml`
- Initialize Go module
- Load config from YAML/env
- Initialize SQLite with schema migrations
- Start HTTP server with TLS support
- Health check endpoint at `/api/health`
- Verification: `go build ./...`, `curl http://localhost:8080/api/health`

**Batch 2 — Registry Proxy (pull)**: `internal/registry/client.go`, `internal/registry/types.go`, `internal/cache/store.go`, `internal/cache/manager.go`, `internal/proxy/handlers.go`, `internal/proxy/routes.go`
- Upstream registry HTTP client with Docker Hub default
- Pull-through proxy: GET/HEAD for blobs and manifests
- Cache-on-read: store blobs and manifests on cache miss
- Serve-from-cache: check local storage before proxying
- Verification: `docker pull localhost:5000/library/nginx:alpine`, check logs and storage

**Batch 3 — Registry Proxy (push)**: extend `internal/proxy/handlers.go` with POST/PATCH/PUT for blob uploads and PUT/DELETE for manifests
- Monolithic blob upload flow (Docker's default mode)
- Digest verification on upload completion
- Local-only storage (no upstream forwarding)
- Verification: `docker tag nginx:alpine localhost:5000/testuser/nginx:test && docker push localhost:5000/testuser/nginx:test`

**Batch 4 — Auth Module**: `internal/auth/auth.go`, `internal/auth/users.go`, `internal/auth/tokens.go`, `internal/auth/docker_auth.go`, `internal/auth/middleware.go`
- User CRUD operations against SQLite (bcrypt password hashing)
- JWT signing and validation with configurable secret key
- Bearer auth middleware for registry API
- 401 challenge response per Docker registry auth spec
- Encrypted Docker Hub credential storage (AES-256-GCM)
- Verification: `docker login localhost:5000 -u admin -p <pass>`, then pull private image

**Batch 5 — Cache Management**: `internal/cache/policy.go`, extend `internal/cache/manager.go`
- TTL evaluation on cache lookup
- Global default TTL from config (default: 24h)
- Per-repository TTL overrides from `cache_policies` table
- Background GC goroutine scanning for expired manifests and orphaned blobs
- Verification: set 30s TTL, wait, pull — verify re-fetch

**Batch 6 — Admin API**: `internal/api/admin.go`, `internal/api/routes.go`
- `GET /api/users` — list users
- `POST /api/users` — create user
- `DELETE /api/users/:id` — delete user
- `GET /api/cache/policies` — list cache policies
- `PUT /api/cache/policies` — set per-repo TTL
- `GET /api/stats` — mirror statistics
- Admin-only access (validated by JWT + role check)
- Verification: `curl -H "Authorization: Bearer <token>" http://localhost:8080/api/users`

**Batch 7 — Web UI**: `internal/web/server.go`, `internal/web/templates/` (dashboard.html, users.html, cache.html, settings.html, login.html, layout.html), `internal/web/static/css/style.css`
- Login page for mirror auth
- Dashboard page with cache stats, disk usage, hit/miss ratio, uptime
- User management page (list, create, delete)
- Cache settings page (browse repos, set TTL)
- User settings page (link Docker Hub credentials)
- HTMX for dynamic updates (table sort, inline form submission)
- Verification: navigate to `http://localhost:8080/admin/` in browser

**Batch 8 — Deployment**: `Dockerfile` (multi-stage), `docker-compose.yml`, `Makefile`
- Multi-stage Docker build (golang:alpine build → distroless runtime)
- Volume mount for `/data/mirror` (persistent storage)
- Environment variable overrides for config values
- `make build`, `make run`, `make docker-build` targets
- Verification: `docker-compose up`, `docker pull localhost:5000/library/nginx:alpine`

### Key verification commands
```bash
# Build
go build ./cmd/server/

# Pull test (cache miss then hit)
docker pull localhost:5000/library/nginx:alpine
docker pull localhost:5000/library/nginx:alpine

# Push test
docker tag nginx:alpine localhost:5000/testuser/nginx:test
docker push localhost:5000/testuser/nginx:test

# Login + private pull
docker login localhost:5000 -u admin -p password123
docker pull localhost:5000/privateorg/privateimage:latest

# Cache TTL
curl -X PUT http://localhost:8080/api/cache/policies \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <admin-token>" \
  -d '{"repository":"library/nginx","ttl_seconds":30}'

# Health check
curl http://localhost:8080/api/health
```

## Out of Scope

- Multi-region or distributed cache federation
- S3/GCS/Azure Blob storage backends (filesystem-only)
- Webhook notifications on push
- OCI artifact types beyond container images
- Image vulnerability scanning
- Rate limiting per user
- LDAP/OIDC integration for auth (local users only)
- Horizontal scaling / shared-nothing architecture (single-node only)
- Prometheus metrics (basic health endpoint included)
- Push to upstream / write-through forwarding (local-only push)
- Image manifest list (multi-arch) specific handling beyond standard Docker V2