package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveAndSaved(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	if err := Save("my-bucket", "eu-west-1"); err != nil {
		t.Fatal(err)
	}

	if b, r := Saved(); b != "my-bucket" || r != "eu-west-1" {
		t.Fatalf("got %q %q", b, r)
	}
}

func TestSavedReadsLegacyFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	if err := os.MkdirAll(filepath.Dir(LegacyPath()), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(LegacyPath(), []byte("old-bucket us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if b, r := Saved(); b != "old-bucket" || r != "us-east-1" {
		t.Fatalf("got %q %q", b, r)
	}

	// Saving migrates: the new file wins and the old one is gone.
	if err := Save("new-bucket", "us-west-2"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(LegacyPath()); !os.IsNotExist(err) {
		t.Fatalf("legacy file should be removed, err=%v", err)
	}

	if b, _ := Saved(); b != "new-bucket" {
		t.Fatalf("got %q", b)
	}
}
