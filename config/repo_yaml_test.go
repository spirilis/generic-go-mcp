package config

import (
	"path/filepath"
	"testing"
)

// The configuration files shipped in the repository hold no key Resolve would refuse.
func TestRepositoryConfigsHaveNoUnknownAuthKeys(t *testing.T) {
	files, _ := filepath.Glob("../*.yaml")
	if len(files) == 0 {
		t.Skip("no configuration files")
	}
	for _, f := range files {
		cfg, err := Load(f)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if cfg.Auth == nil {
			continue
		}
		if keys := cfg.Auth.UnknownKeys(); len(keys) > 0 {
			t.Errorf("%s: unknown auth keys %v", f, keys)
		}
	}
}
