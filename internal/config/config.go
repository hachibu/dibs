// Package config holds the saved default bucket and who-you-are detection.
package config

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Path is where `init` saves the default bucket and its region.
func Path() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".dibs", "config.json")
}

// LegacyPath is where older versions kept the bucket, as "BUCKET REGION".
func LegacyPath() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "dibs", "bucket")
}

type file struct {
	Bucket string `json:"bucket"`
	Region string `json:"region,omitempty"`
}

// Saved returns the saved default bucket and its region.
func Saved() (string, string) {
	if b, err := os.ReadFile(Path()); err == nil {
		return parseJSON(b)
	}

	b, _ := os.ReadFile(LegacyPath())

	return parseLegacy(string(b))
}

// parseJSON reads the saved config; anything unreadable means no default.
func parseJSON(b []byte) (string, string) {
	var f file
	if json.Unmarshal(b, &f) != nil {
		return "", ""
	}

	return f.Bucket, f.Region
}

// parseLegacy reads the older "BUCKET REGION" format.
func parseLegacy(s string) (string, string) {
	f := strings.Fields(s)
	switch len(f) {
	case 0:
		return "", ""
	case 1:
		return f[0], ""
	default:
		return f[0], f[1]
	}
}

// DefaultBucket is the bucket saved by `dibs init`.
func DefaultBucket() string {
	b, _ := Saved()

	return b
}

// Save records the default bucket and its region.
func Save(name, region string) error {
	err := os.MkdirAll(filepath.Dir(Path()), 0o750)
	if err != nil {
		return err
	}

	b, err := json.MarshalIndent(file{Bucket: name, Region: region}, "", "  ")
	if err != nil {
		return err
	}

	_ = os.Remove(LegacyPath())

	return os.WriteFile(Path(), append(b, '\n'), 0o600)
}

func gitConfig(k string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	//nolint:gosec // k is one of two fixed keys
	out, err := exec.CommandContext(ctx, "git", "config", "--get", k).Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
}

// DefaultOwner is your git identity and this machine's short hostname, as in
// "ray@example.com (laptop)", falling back to user@host. The hostname keeps the
// name unique per machine: lock ownership is checked by name only, so two
// machines sharing one name could renew or release each other's lock after a
// takeover (NoStaleDelete in spec/README.md).
func DefaultOwner() string {
	host, _ := os.Hostname()

	return defaultOwner(gitConfig, os.Getenv("USER"), host)
}

// defaultOwner is DefaultOwner with git, $USER and the hostname passed in.
func defaultOwner(git func(string) string, user, host string) string {
	short, _, _ := strings.Cut(host, ".")

	for _, k := range []string{"user.email", "user.name"} {
		v := git(k)

		switch {
		case v == "":
			continue
		case short == "":
			return v
		default:
			return v + " (" + short + ")"
		}
	}

	return user + "@" + host
}
