package config

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Config represents the application configuration
type Config struct {
	Database struct {
		Driver   string `json:"driver"`
		Host     string `json:"host"`
		Port     int    `json:"port"`
		User     string `json:"user"`
		Password string `json:"password"`
		DBName   string `json:"dbname"`
		SSLMode  string `json:"sslmode"`
	} `json:"database"`
	ExtensionPath  string `json:"extensionPath"`
	CookieStoreLoc string `json:"cookieStoreLocation"`
	Address        string `json:"address"`
	Port           string `json:"port"`
	GRPCPort       string `json:"gRPCPort"`
	BTDataDir      string `json:"btDataDir"`
	// Transport selects how the servers listen: "tcp" binds the classic
	// host:port pair, "unix" binds Unix domain sockets at
	// <UDSAddress>.grpc/.http (the app-private dir walls them off with DAC
	// + SELinux), "abstract" (the default on Android/Linux) binds Linux
	// abstract-namespace sockets ("@<base>-grpc"/"-http") and the file
	// sockets. Every non-TCP transport ALSO keeps the TCP listener on
	// Port/GRPCPort as a fallback, so a UDS that fails to open or connect never leaves the app
	// without a backend.
	Transport string `json:"transport"`
	// UDSAddress is the Unix-socket endpoint base when Transport is not tcp:
	// filesystem sockets bind <UDSAddress>.grpc and <UDSAddress>.http; the
	// abstract sockets use the base NAME of UDSAddress. Empty derives
	// "miru.sock" next to the config.
	UDSAddress string `json:"udsAddress"`
	// TransportPriority tells the FRONTEND which endpoint to try first while
	// both are up: "uds" (default) or "tcp". The backend itself always binds
	// BOTH (the UDS endpoints and the TCP pair), so this is purely the
	// client's connect order — a failed first attempt falls back to the
	// other transport without a config change.
	TransportPriority string `json:"transportPriority"`
}

// Transport mode values for the Transport field.
const (
	TransportTCP      = "tcp"
	TransportUnix     = "unix"
	TransportAbstract = "abstract"
)

// TransportPriority values for the TransportPriority field.
const (
	TransportPriorityUDS = "uds"
	TransportPriorityTCP = "tcp"
)

var (
	// Global is the global configuration instance
	Global Config
)

// Load loads configuration from a file
func Load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	err = json.Unmarshal(data, &Global)
	if err != nil {
		return err
	}

	// Apply defaults for empty/nil values
	applyConfigDefaults(&Global)

	// Ensure extension path is absolute
	if !filepath.IsAbs(Global.ExtensionPath) {
		Global.ExtensionPath, err = filepath.Abs(Global.ExtensionPath)
		if err != nil {
			return err
		}
	}
	if !filepath.IsAbs(Global.BTDataDir) {
		base := filepath.Dir(Global.ExtensionPath)
		Global.BTDataDir = filepath.Join(base, "bt-data")
	}
	return nil
}

// applyConfigDefaults applies default values to nil/empty fields
func applyConfigDefaults(cfg *Config) {
	// Database defaults
	if cfg.Database.Driver == "" {
		cfg.Database.Driver = "sqlite3"
	}
	if cfg.Database.Host == "" {
		cfg.Database.Host = "localhost"
	}
	if cfg.Database.Port == 0 {
		cfg.Database.Port = 5432
	}
	if cfg.Database.User == "" {
		cfg.Database.User = "miru"
	}
	if cfg.Database.DBName == "" {
		cfg.Database.DBName = "miru"
	}
	if cfg.Database.SSLMode == "" {
		cfg.Database.SSLMode = "disable"
	}

	// Top-level defaults
	if cfg.ExtensionPath == "" {
		cfg.ExtensionPath = "./extensions"
	}
	if cfg.Address == "" {
		cfg.Address = "127.0.0.1"
	}
	if cfg.Port == "" {
		cfg.Port = "3000"
	}
	if cfg.GRPCPort == "" {
		cfg.GRPCPort = "3001"
	}
	// Transport stays EMPTY when absent: on UDS-capable platforms the empty
	// value means "bind the UDS endpoints (the client's default priority
	// target) plus the TCP fallback", resolved in pkg/grpc. Forcing "tcp"
	// here would defeat that default and pin legacy configs to TCP forever.
	if cfg.TransportPriority == "" {
		cfg.TransportPriority = TransportPriorityUDS
	}
}

// Save saves the current configuration to a file
func Save(path string) error {
	data, err := json.MarshalIndent(Global, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0644)
}

// GetDefaultConfig returns a default configuration
func GetDefaultConfig() Config {
	cfg := Config{}
	cfg.Database.Driver = "sqlite3"
	cfg.Database.Host = "localhost"
	cfg.Database.Port = 5432
	cfg.Database.User = "miru"
	cfg.Database.DBName = "miru"
	cfg.Database.SSLMode = "disable"
	cfg.ExtensionPath = "./extensions"
	cfg.Address = "127.0.0.1"
	cfg.Port = "3000"
	cfg.GRPCPort = "3001"
	// Transport deliberately stays empty: pkg/grpc resolves empty to the UDS
	// shape on Linux/Android and TCP elsewhere.
	cfg.TransportPriority = TransportPriorityUDS
	return cfg
}
