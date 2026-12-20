package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Config stores the settings hermesgate resolves at startup. Flags override
// values loaded from the file; see the precedence logic in main.
type Config struct {
	Listen       string `json:"listen,omitempty"`
	HermesBinary string `json:"hermesBinary,omitempty"`
	Provider     string `json:"provider,omitempty"`
	ModelListCmd string `json:"modelListCmd,omitempty"`
	Token        string `json:"token,omitempty"`
	Dir          string `json:"dir,omitempty"`
	Pick         string `json:"pick,omitempty"`
}

func defaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".hermesgate", "config.json")
}

func loadConfig(path string) (*Config, error) {
	if path == "" {
		path = defaultConfigPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return &cfg, nil
}

func writeConfig(path string, cfg Config) error {
	if path == "" {
		path = defaultConfigPath()
	}
	if path == "" {
		return fmt.Errorf("could not resolve the home directory for the config path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}
