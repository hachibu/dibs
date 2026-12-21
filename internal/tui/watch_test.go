package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// The dashboard has no AGE column: age is the lease used so far, the inverse of LEASE (#29).
func TestWatchTableHasNoAgeColumn(t *testing.T) {
	m := watchModel{entries: []lock.Entry{{Key: "locks/a", Lock: lock.Lock{
		Owner: "alice", AcquiredAt: time.Now().Add(-10 * time.Second), TTLSeconds: 60,
	}}}}

	out := m.table()
	if strings.Contains(out, "AGE") {
		t.Errorf("table has an AGE column:\n%s", out)
	}

	for _, h := range []string{"KEY", "OWNER", "LEASE", "STATE", "locks/a", "alice", " left"} {
		if !strings.Contains(out, h) {
			t.Errorf("table lacks %q:\n%s", h, out)
		}
	}

	if strings.Contains(out, "10s") {
		t.Errorf("table still shows the lock's age:\n%s", out)
	}
}
