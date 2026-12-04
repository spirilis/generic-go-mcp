package auth_test

import (
	"path/filepath"
	"testing"

	"github.com/spirilis/generic-go-mcp/auth"
	"github.com/spirilis/generic-go-mcp/auth/storagetest"
)

// BoltStorage is the reference implementation of the contract storagetest checks.
func TestBoltStorageConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) auth.Storage {
		s, err := auth.NewBoltStorage(filepath.Join(t.TempDir(), "auth.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestFileStorageConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) auth.Storage {
		s, err := auth.NewFileStorage(filepath.Join(t.TempDir(), "auth"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}
