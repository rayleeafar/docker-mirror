package auth

import (
	"database/sql"
	"fmt"

	"github.com/rs/zerolog/log"
	"golang.org/x/crypto/bcrypt"
)

// UserStore handles user CRUD operations and credential management against SQLite.
type UserStore struct {
	db          *sql.DB
	credSecret string
}

// User represents a mirror user.
type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

// NewUserStore creates a new UserStore.
func NewUserStore(db *sql.DB, credSecret string) *UserStore {
	return &UserStore{db: db, credSecret: credSecret}
}

// CreateUser creates a new user with the given username and password.
func (s *UserStore) CreateUser(username, password, role string) (*User, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	result, err := s.db.Exec(
		"INSERT INTO users (username, password_hash, role) VALUES (?, ?, ?)",
		username, string(hash), role,
	)
	if err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}

	id, _ := result.LastInsertId()

	log.Info().Str("username", username).Str("role", role).Msg("user created")

	return &User{ID: id, Username: username, Role: role}, nil
}

// Authenticate verifies a username and password against the database.
// Returns the user if valid, or an error if invalid.
func (s *UserStore) Authenticate(username, password string) (*User, error) {
	var user User
	var hash string

	err := s.db.QueryRow(
		"SELECT id, username, password_hash, role FROM users WHERE username = ?",
		username,
	).Scan(&user.ID, &user.Username, &hash, &user.Role)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("invalid credentials")
	}
	if err != nil {
		return nil, fmt.Errorf("query user: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		return nil, fmt.Errorf("invalid credentials")
	}

	return &user, nil
}

// GetUser retrieves a user by ID.
func (s *UserStore) GetUser(id int64) (*User, error) {
	var user User
	err := s.db.QueryRow(
		"SELECT id, username, role FROM users WHERE id = ?", id,
	).Scan(&user.ID, &user.Username, &user.Role)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("user not found")
	}
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}

	return &user, nil
}

// GetUserByUsername retrieves a user by username.
func (s *UserStore) GetUserByUsername(username string) (*User, error) {
	var user User
	err := s.db.QueryRow(
		"SELECT id, username, role FROM users WHERE username = ?", username,
	).Scan(&user.ID, &user.Username, &user.Role)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("user not found")
	}
	if err != nil {
		return nil, fmt.Errorf("get user by username: %w", err)
	}

	return &user, nil
}

// ListUsers returns all users.
func (s *UserStore) ListUsers() ([]User, error) {
	rows, err := s.db.Query("SELECT id, username, role FROM users ORDER BY username")
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Role); err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		users = append(users, u)
	}

	return users, nil
}

// DeleteUser removes a user by ID.
func (s *UserStore) DeleteUser(id int64) error {
	result, err := s.db.Exec("DELETE FROM users WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("user not found")
	}
	log.Info().Int64("user_id", id).Msg("user deleted")
	return nil
}

// BootstrapAdmin creates the admin user if it doesn't exist.
func (s *UserStore) BootstrapAdmin(username, password string) error {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM users WHERE role = 'admin'").Scan(&count)
	if err != nil {
		return fmt.Errorf("check admin: %w", err)
	}

	if count > 0 {
		return nil // admin already exists
	}

	_, err = s.CreateUser(username, password, "admin")
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}

	log.Info().Str("username", username).Msg("admin user bootstrapped")
	return nil
}


// Credential represents a stored Docker Hub credential entry.
type Credential struct {
	UserID      int64  `json:"user_id"`
	HubUsername string `json:"hub_username"`
	HasToken    bool   `json:"has_token"`
}

// SetCredential stores encrypted Docker Hub credentials for a user.
func (s *UserStore) SetCredential(userID int64, hubUsername, hubToken string) error {
	encrypted, err := EncryptCredentials(hubToken, s.credSecret)
	if err != nil {
		return fmt.Errorf("encrypt credential: %w", err)
	}

	_, err = s.db.Exec(`
		INSERT INTO credentials (user_id, registry_host, username, encrypted_password)
		VALUES (?, 'registry-1.docker.io', ?, ?)
		ON CONFLICT(user_id, registry_host) DO UPDATE SET
			username = excluded.username,
			encrypted_password = excluded.encrypted_password,
			created_at = CURRENT_TIMESTAMP
	`, userID, hubUsername, encrypted)
	if err != nil {
		return fmt.Errorf("set credential: %w", err)
	}

	log.Info().Int64("user_id", userID).Str("hub_username", hubUsername).Msg("Docker Hub credentials saved")
	return nil
}

// GetCredential retrieves decrypted Docker Hub credentials for a user.
// Returns the hub username, decrypted token, and whether credentials exist.
func (s *UserStore) GetCredential(userID int64) (string, string, bool, error) {
	var hubUsername, encrypted string
	err := s.db.QueryRow(
		"SELECT username, encrypted_password FROM credentials WHERE user_id=? AND registry_host='registry-1.docker.io'",
		userID,
	).Scan(&hubUsername, &encrypted)

	if err == sql.ErrNoRows {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("get credential: %w", err)
	}

	decrypted, err := DecryptCredentials(encrypted, s.credSecret)
	if err != nil {
		return "", "", false, fmt.Errorf("decrypt credential: %w", err)
	}

	return hubUsername, decrypted, true, nil
}

// GetCredentialInfo returns metadata about stored credentials (without decrypting the token).
func (s *UserStore) GetCredentialInfo(userID int64) (*Credential, error) {
	var hubUsername string
	err := s.db.QueryRow(
		"SELECT username FROM credentials WHERE user_id=? AND registry_host='registry-1.docker.io'",
		userID,
	).Scan(&hubUsername)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get credential info: %w", err)
	}

	return &Credential{UserID: userID, HubUsername: hubUsername, HasToken: true}, nil
}

// DeleteCredential removes stored Docker Hub credentials for a user.
func (s *UserStore) DeleteCredential(userID int64) error {
	result, err := s.db.Exec(
		"DELETE FROM credentials WHERE user_id=? AND registry_host='registry-1.docker.io'",
		userID,
	)
	if err != nil {
		return fmt.Errorf("delete credential: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return fmt.Errorf("no credentials found for user")
	}
	log.Info().Int64("user_id", userID).Msg("Docker Hub credentials deleted")
	return nil
}
