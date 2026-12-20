package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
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

func FuzzParseLegacy(f *testing.F) {
	f.Add("old-bucket us-east-1\n")
	f.Add("")
	f.Add("   \t\n")
	f.Add("only-bucket")
	f.Add("a b c d")
	f.Add("a\u00a0b\u2003c\x85d")

	f.Fuzz(func(t *testing.T, s string) {
		b, r := parseLegacy(s)

		for _, v := range []string{b, r} {
			if strings.IndexFunc(v, unicode.IsSpace) >= 0 {
				t.Fatalf("whitespace in %q from %q", v, s)
			}
		}

		if b == "" && r != "" {
			t.Fatalf("region %q without a bucket from %q", r, s)
		}
	})
}

func FuzzParseJSON(f *testing.F) {
	f.Add([]byte(`{"bucket":"b","region":"eu-west-1"}`))
	f.Add([]byte(``))
	f.Add([]byte(`{"bucket":`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`{"bucket":5}`))
	f.Add([]byte(`null`))

	f.Fuzz(func(t *testing.T, b []byte) {
		bucket, region := parseJSON(b)

		var want file
		if json.Unmarshal(b, &want) == nil && (bucket != want.Bucket || region != want.Region) {
			t.Fatalf("got %q %q for %q", bucket, region, b)
		}
	})
}
