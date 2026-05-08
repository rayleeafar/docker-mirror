package db

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

// DB wraps the SQLite database connection.
type DB struct {
	*sql.DB
}

// Open opens the SQLite database and runs migrations.
func Open(path string) (*DB, error) {
	// Use URI-style connection for WAL mode
	dsn := fmt.Sprintf("file:%s?cache=shared&mode=rwc", path)
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	sqldb.SetMaxOpenConns(1)

	db := &DB{sqldb}

	if err := db.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return db, nil
}

// migrate runs database schema migrations.
func (db *DB) migrate() error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		return err
	}

	var currentVersion int
	err = db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&currentVersion)
	if err != nil {
		return fmt.Errorf("get current migration version: %w", err)
	}

	for i := currentVersion + 1; i <= len(migrations); i++ {
		m := migrations[i-1]
		if err := m.run(db); err != nil {
			return fmt.Errorf("migration %d: %w", i, err)
		}
		if _, err := db.Exec("INSERT INTO schema_migrations (version) VALUES (?)", i); err != nil {
			return fmt.Errorf("record migration %d: %w", i, err)
		}
	}

	return nil
}

// migration represents a single database migration.
type migration struct {
	name string
	sql  string
}

func (m migration) run(db *DB) error {
	_, err := db.Exec(m.sql)
	return err
}

// migrations is the ordered list of database migrations.
var migrations = []migration{
	{
		name: "create initial tables",
		sql: `
			CREATE TABLE IF NOT EXISTS users (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				username TEXT NOT NULL UNIQUE,
				password_hash TEXT NOT NULL,
				role TEXT NOT NULL DEFAULT 'user',
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP
			);

			CREATE TABLE IF NOT EXISTS credentials (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				user_id INTEGER NOT NULL,
				registry_host TEXT NOT NULL DEFAULT 'registry-1.docker.io',
				username TEXT NOT NULL,
				encrypted_password TEXT NOT NULL,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
				UNIQUE(user_id, registry_host)
			);

			CREATE TABLE IF NOT EXISTS cache_policies (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				repository TEXT NOT NULL UNIQUE,
				ttl_seconds INTEGER NOT NULL,
				created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
			);

			CREATE TABLE IF NOT EXISTS cache_metadata (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				repository TEXT NOT NULL,
				digest TEXT NOT NULL,
				kind TEXT NOT NULL CHECK(kind IN ('blob', 'manifest')),
				size_bytes INTEGER NOT NULL DEFAULT 0,
				cached_at DATETIME DEFAULT CURRENT_TIMESTAMP,
				last_accessed DATETIME DEFAULT CURRENT_TIMESTAMP,
				UNIQUE(repository, digest, kind)
			);

			CREATE INDEX IF NOT EXISTS idx_cache_metadata_repository ON cache_metadata(repository);
			CREATE INDEX IF NOT EXISTS idx_cache_metadata_kind ON cache_metadata(kind);
			CREATE INDEX IF NOT EXISTS idx_cache_metadata_last_accessed ON cache_metadata(last_accessed);
		`,
	},
}
