package cli

import (
	"testing"

	"github.com/hachibu/dibs/internal/lock"
)

func TestSlotOf(t *testing.T) {
	base := lock.NewStore(nil, "b", "boards/riscv", "")
	sem := lock.NewSemaphore(base, 3)

	n, ok := slotOf(base, sem.Slot(2), Options{Slots: 3})
	if !ok || n != 2 {
		t.Fatalf("got %d %v, want 2 true", n, ok)
	}

	if _, ok := slotOf(base, base, Options{}); ok {
		t.Fatal("a plain lock has no slot")
	}

	if _, ok := slotOf(base, sem.Slot(1), Options{Slots: 3, Rate: true}); ok {
		t.Fatal("a rate limit permit has no slot")
	}
}
