package config

import (
	"fmt"
	"os"
	"path/filepath"
)

func Load(explicitPath string) (*Config, string, error) {
	_ = explicitPath
	cfg := DefaultConfig()
	if err := mergeGeneralConfig(&cfg); err != nil {
		return nil, "", fmt.Errorf("load db general config: %w", err)
	}
	if err := mergeSiteCatalog(&cfg); err != nil {
		return nil, "", fmt.Errorf("load db site catalog: %w", err)
	}
	return &cfg, SiteCatalogPath(), nil
}

func FindConfigPath(explicitPath string) (string, error) {
	if explicitPath != "" {
		if _, err := os.Stat(explicitPath); err != nil {
			return "", err
		}
		return explicitPath, nil
	}

	path := filepath.Clean(DefaultConfigFilename)
	if _, err := os.Stat(path); err != nil {
		return "", err
	}

	return path, nil
}
