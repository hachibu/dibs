package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// The table has no AGE column: age is the lease used so far, the inverse of LEASE (#29).
func TestListTableHasNoAgeColumn(t *testing.T) {
	es := []lock.Entry{
		{Key: "locks/a", Lock: lock.Lock{
			Owner: "alice", AcquiredAt: time.Now().Add(-10 * time.Second), TTLSeconds: 60,
		}},
		{Key: "locks/b", Lock: lock.Lock{Owner: "bob", AcquiredAt: time.Now()}},
	}

	var b bytes.Buffer
	writeList(&b, es)

	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want a header and 2 rows:\n%s", len(lines), b.String())
	}

	if got := strings.Fields(lines[0]); strings.Join(got, " ") != "KEY OWNER LEASE" {
		t.Fatalf("header = %q, want KEY OWNER LEASE", lines[0])
	}

	if !strings.HasPrefix(lines[1], "locks/a") || !strings.Contains(lines[1], "alice") ||
		!strings.HasSuffix(lines[1], " left") {
		t.Errorf("row 1 = %q, want locks/a, alice and the lease left", lines[1])
	}

	if !strings.HasSuffix(lines[2], "no expiry") {
		t.Errorf("row 2 = %q, want no expiry", lines[2])
	}
}
