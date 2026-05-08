# Docker Mirror

A Docker registry mirror server with pull-through caching and a web management UI.

## Architecture

- Go-based single binary
- Docker Registry V2 API protocol
- SQLite for metadata (users, cache policies, auth tokens)
- Filesystem storage for blobs and manifests (Docker V2 layout)
- HTMX + html/template for web UI

## Development

```bash
# Build
go build ./cmd/server/

# Run
./server -config config.yaml

# Run with defaults
./server
```

## Directory Layout

```
cmd/server/main.go        - Entry point
internal/config/           - Configuration loading
internal/db/               - Database and migrations
internal/registry/         - Upstream Docker registry client
internal/cache/            - Cache storage and manager
internal/proxy/            - Registry proxy handlers
internal/auth/             - Authentication and JWT
internal/api/              - Admin API endpoints
internal/web/              - Web UI server and templates
```

## Standards

- Standard Go project layout
- chi for HTTP routing
- zerolog for structured logging
- YAML for configuration
- SQLite via modernc.org/sqlite (no CGO)
