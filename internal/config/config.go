package config

import (
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// Config holds all configuration for the docker mirror server.
type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Storage  StorageConfig  `yaml:"storage"`
	Database DatabaseConfig `yaml:"database"`
	Upstream UpstreamConfig `yaml:"upstream"`
	Cache    CacheConfig    `yaml:"cache"`
	Auth     AuthConfig     `yaml:"auth"`
	Admin    AdminConfig    `yaml:"admin"`
	Log      LogConfig      `yaml:"log"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Host    string `yaml:"host"`
	Port    int    `yaml:"port"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// StorageConfig holds storage paths.
type StorageConfig struct {
	Root          string `yaml:"root"`
	RegistryRoot  string `yaml:"registry_root"`
}

// DatabaseConfig holds SQLite database settings.
type DatabaseConfig struct {
	Path string `yaml:"path"`
}

// UpstreamConfig holds upstream registry connection settings.
type UpstreamConfig struct {
	URL              string `yaml:"url"`
	TimeoutSeconds   int    `yaml:"timeout_seconds"`
	MaxIdleConns     int    `yaml:"max_idle_conns"`
}

// CacheConfig holds caching and GC settings.
type CacheConfig struct {
	DefaultTTLSeconds    int `yaml:"default_ttl_seconds"`
	GCIntervalSeconds    int `yaml:"gc_interval_seconds"`
}

// AuthConfig holds authentication and JWT settings.
type AuthConfig struct {
	JWTSecret          string `yaml:"jwt_secret"`
	TokenExpirySeconds int    `yaml:"token_expiry_seconds"`
	CredentialSecret   string `yaml:"credential_secret"`
}

// AdminConfig holds the bootstrap admin credentials.
type AdminConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// LogConfig holds logging settings.
type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Host: "0.0.0.0",
			Port: 8080,
		},
		Storage: StorageConfig{
			Root:         "/data/mirror",
			RegistryRoot: "/data/mirror/docker/registry/v2",
		},
		Database: DatabaseConfig{
			Path: "/data/mirror/docker.db",
		},
		Upstream: UpstreamConfig{
			URL:            "https://registry-1.docker.io",
			TimeoutSeconds: 30,
			MaxIdleConns:   10,
		},
		Cache: CacheConfig{
			DefaultTTLSeconds: 86400,
			GCIntervalSeconds: 3600,
		},
		Auth: AuthConfig{
			JWTSecret:          "change-me-to-a-random-secret",
			TokenExpirySeconds: 3600,
		},
		Admin: AdminConfig{
			Username: "admin",
			Password: "admin123",
		},
		Log: LogConfig{
			Level:  "debug",
			Format: "console",
		},
	}
}

// LoadConfig loads configuration from a YAML file, overlaying environment variables.
func LoadConfig(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}

	applyEnvOverrides(cfg)

	return cfg, nil
}

// applyEnvOverrides applies environment variable overrides to config.
func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("MIRROR_HOST"); v != "" {
		cfg.Server.Host = v
	}
	if v := os.Getenv("MIRROR_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = p
		}
	}
	if v := os.Getenv("MIRROR_STORAGE_ROOT"); v != "" {
		cfg.Storage.Root = v
		cfg.Storage.RegistryRoot = v + "/docker/registry/v2"
	}
	if v := os.Getenv("MIRROR_DB_PATH"); v != "" {
		cfg.Database.Path = v
	}
	if v := os.Getenv("MIRROR_UPSTREAM_URL"); v != "" {
		cfg.Upstream.URL = v
	}
	if v := os.Getenv("MIRROR_JWT_SECRET"); v != "" {
		cfg.Auth.JWTSecret = v
	}
	if v := os.Getenv("MIRROR_ADMIN_PASSWORD"); v != "" {
		cfg.Admin.Password = v
	}
	if v := os.Getenv("MIRROR_LOG_LEVEL"); v != "" {
		cfg.Log.Level = v
	}
}

// Addr returns the listen address string.
func (s *ServerConfig) Addr() string {
	return s.Host + ":" + strconv.Itoa(s.Port)
}

// Timeout returns the upstream timeout as time.Duration.
func (u *UpstreamConfig) Timeout() time.Duration {
	return time.Duration(u.TimeoutSeconds) * time.Second
}

// DefaultTTL returns the default cache TTL as time.Duration.
func (c *CacheConfig) DefaultTTL() time.Duration {
	return time.Duration(c.DefaultTTLSeconds) * time.Second
}

// GCInterval returns the GC interval as time.Duration.
func (c *CacheConfig) GCInterval() time.Duration {
	return time.Duration(c.GCIntervalSeconds) * time.Second
}

// TokenExpiry returns the JWT token expiry as time.Duration.
func (a *AuthConfig) TokenExpiry() time.Duration {
	return time.Duration(a.TokenExpirySeconds) * time.Second
}
