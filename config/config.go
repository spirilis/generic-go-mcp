package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Config represents the application configuration
type Config struct {
	Server  ServerConfig   `yaml:"server"`
	Auth    *AuthConfig    `yaml:"auth,omitempty"`
	Logging *LoggingConfig `yaml:"logging,omitempty"`
}

// ServerConfig represents server-specific configuration
type ServerConfig struct {
	Mode string      `yaml:"mode"` // "stdio", "http", or "unix"
	HTTP *HTTPConfig `yaml:"http,omitempty"`
	Unix *UnixConfig `yaml:"unix,omitempty"`

	// LegacyCompat enables the optional overlay (see the compat package) that serves MCP
	// protocol revisions 2025-11-25 and earlier alongside this server's native
	// 2026-07-28 support, for the duration of upstream's migration window. Off by
	// default — a legacy-only client cannot connect to this server unless an embedder
	// explicitly opts in here, or via -legacy-compat on the CLI (which overrides this).
	LegacyCompat *LegacyCompatConfig `yaml:"legacy_compat,omitempty"`
}

// LegacyCompatConfig configures the legacy MCP compatibility overlay (compat.Overlay).
type LegacyCompatConfig struct {
	Enabled bool `yaml:"enabled"` // Default: false

	// SessionTTL bounds how long an idle legacy session survives, as a Go duration
	// string (e.g. "30m", "1h"). Empty uses compat.Overlay's 30-minute default.
	SessionTTL string `yaml:"session_ttl,omitempty"`
}

// HTTPConfig represents HTTP server configuration
type HTTPConfig struct {
	Host string `yaml:"host"` // Default: "0.0.0.0"
	Port int    `yaml:"port"` // Default: 8080

	// AllowedOrigins is the Origin allow-list for the Streamable HTTP transport's DNS
	// rebinding protection. If empty, only http(s)://localhost and http(s)://127.0.0.1
	// are allowed. Use ["*"] to allow any origin (e.g. behind a trusted reverse proxy).
	AllowedOrigins []string `yaml:"allowed_origins,omitempty"`
}

// UnixConfig represents UNIX domain socket configuration
type UnixConfig struct {
	SocketPath string `yaml:"socket_path"` // Required
	Name       string `yaml:"name"`        // Required - exposed as /name resource
	FileMode   uint32 `yaml:"file_mode"`   // Optional, default 0660
}

// LoggingConfig represents logging configuration
type LoggingConfig struct {
	Level  string `yaml:"level"`  // "info", "debug", or "trace" (default: "info")
	Format string `yaml:"format"` // "text" or "json" (default: "text")
}

// AuthConfig represents OAuth authentication configuration
type AuthConfig struct {
	Enabled   bool            `yaml:"enabled"`           // Enable/disable auth (default: false)
	Issuer    string          `yaml:"issuer"`            // OAuth issuer URL (e.g., https://mcp.example.com)
	GitHub    GitHubConfig    `yaml:"github"`            // GitHub OAuth provider config
	Storage   StorageConfig   `yaml:"storage"`           // Token/session/client storage config
	Allowlist AllowlistConfig `yaml:"allowlist"`         // Authorization allowlist
	Clients   []StaticClient  `yaml:"clients,omitempty"` // Pre-configured static clients

	// Providers are the identity providers users sign in with (see auth_providers.go). The
	// legacy GitHub block above is the same as a provider named "github"; the two may be
	// combined as long as Providers has no entry of its own named "github".
	Providers []ProviderConfig `yaml:"providers,omitempty"`

	// Access says who is admitted and with which roles. A pointer, because its presence (even
	// empty) is what switches off the legacy rule that an empty allowlist admits everyone.
	Access *AccessConfig `yaml:"access,omitempty"`

	// Registration constrains RFC 7591 dynamic client registration at /register.
	Registration RegistrationConfig `yaml:"registration,omitempty"`

	// unknownKeys are the keys under auth: that Load found but no field reads (see
	// UnknownKeys). Unexported, so YAML never sets it.
	unknownKeys []string
}

// RegistrationConfig constrains which clients may register themselves at /register.
type RegistrationConfig struct {
	// AllowedRedirectHosts, when non-empty, restricts the redirect_uris a self-registering
	// client may declare to these hostnames — compared case-insensitively, with any port and
	// path accepted. Entries are bare hostnames ("claude.ai", "localhost", "::1"), not URLs.
	//
	// Empty leaves registration open. The consent screen shown before a self-registered
	// client first receives an authorization code is then what stops a client registered to
	// an attacker's host from harvesting codes; this list is a second, stricter layer for
	// deployments whose client population is known in advance.
	AllowedRedirectHosts []string `yaml:"allowedRedirectHosts,omitempty"`

	// Enabled turns /register on or off. Unset means on, which MCP connectors such as
	// claude.ai need: they register themselves. Off, /register is not served and the server
	// metadata names no registration_endpoint; clients from auth.clients and the admin API
	// still sign in.
	Enabled *bool `yaml:"enabled,omitempty"`
}

// RegistrationEnabled reports whether /register is served (Enabled unset or true).
func (r RegistrationConfig) RegistrationEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// GitHubConfig represents GitHub OAuth provider configuration
type GitHubConfig struct {
	ClientID         string `yaml:"clientId"`                   // GitHub OAuth App Client ID
	ClientSecret     string `yaml:"clientSecret"`               // GitHub OAuth App Client Secret
	ClientIDFile     string `yaml:"clientIdFile,omitempty"`     // Path to mounted secret file
	ClientSecretFile string `yaml:"clientSecretFile,omitempty"` // Path to mounted secret file
}

// StorageConfig says where tokens, clients, users and consents are kept.
type StorageConfig struct {
	// Type selects the store: "bolt" (the default, also when empty) is one bbolt file owned by
	// a single process; "file" is a directory of small files that several replicas can share
	// on a read-write-many volume.
	Type   string `yaml:"type,omitempty"`
	DBPath string `yaml:"dbPath"`        // Type bolt: path to the file (e.g., "/var/lib/go-mcp/oauth.db")
	Dir    string `yaml:"dir,omitempty"` // Type file: the directory (e.g., "/var/lib/go-mcp/oauth")
}

// AllowlistConfig defines who is authorized to use the MCP server
type AllowlistConfig struct {
	Users []string  `yaml:"users,omitempty"` // GitHub usernames
	Orgs  []string  `yaml:"orgs,omitempty"`  // GitHub organization names
	Teams []OrgTeam `yaml:"teams,omitempty"` // GitHub org/team pairs
}

// OrgTeam represents an organization and team pair
type OrgTeam struct {
	Org  string `yaml:"org"`
	Team string `yaml:"team"` // Team slug, not display name
}

// StaticClient represents a pre-configured OAuth client
type StaticClient struct {
	ClientID     string   `yaml:"clientId"`
	ClientSecret string   `yaml:"clientSecret"`
	Name         string   `yaml:"name"`
	RedirectURIs []string `yaml:"redirectUris"`
	Scopes       []string `yaml:"scopes,omitempty"`
}

// Load reads configuration from a YAML file
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	return LoadFromBytes(data)
}

// LoadFromBytes parses configuration from a YAML byte slice
func LoadFromBytes(data []byte) (*Config, error) {
	var cfg Config
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}
	if doc.Kind != 0 { // an empty document leaves the defaults
		if err := doc.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("failed to parse config: %w", err)
		}
		markEmptyAccess(&doc, &cfg)
		recordUnknownAuthKeys(&doc, &cfg)
	}

	// Apply defaults
	if cfg.Server.Mode == "" {
		cfg.Server.Mode = "stdio"
	}

	// Apply HTTP defaults
	if cfg.Server.Mode == "http" {
		if cfg.Server.HTTP == nil {
			cfg.Server.HTTP = &HTTPConfig{}
		}
		if cfg.Server.HTTP.Host == "" {
			cfg.Server.HTTP.Host = "0.0.0.0"
		}
		if cfg.Server.HTTP.Port == 0 {
			cfg.Server.HTTP.Port = 8080
		}
	}

	// Validate and apply UNIX defaults
	if cfg.Server.Mode == "unix" {
		if cfg.Server.Unix == nil {
			return nil, fmt.Errorf("unix configuration required when mode is 'unix'")
		}
		if cfg.Server.Unix.SocketPath == "" {
			return nil, fmt.Errorf("socket_path is required for unix mode")
		}
		if cfg.Server.Unix.Name == "" {
			return nil, fmt.Errorf("name is required for unix mode")
		}
		if cfg.Server.Unix.FileMode == 0 {
			cfg.Server.Unix.FileMode = 0660
		}
	}

	// Apply logging defaults
	if cfg.Logging == nil {
		cfg.Logging = &LoggingConfig{}
	}
	if cfg.Logging.Level == "" {
		cfg.Logging.Level = "info"
	}
	if cfg.Logging.Format == "" {
		cfg.Logging.Format = "text"
	}

	return &cfg, nil
}

// LoadFromString parses configuration from a YAML string
func LoadFromString(yamlContent string) (*Config, error) {
	return LoadFromBytes([]byte(yamlContent))
}

// NewDefaultConfig creates a Config with all defaults applied
func NewDefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Mode: "stdio",
		},
		Logging: &LoggingConfig{
			Level:  "info",
			Format: "text",
		},
	}
}
