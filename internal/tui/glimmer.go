package tui

import (
	"math"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// Glimmer: a bright band sweeps diagonally across the padlock every few seconds,
// and a few sparkles twinkle around it. Driven by the dashboard's 100ms tick.
const (
	glimmerCycle = 60 // ticks between sweeps (6s)
	glimmerSweep = 16 // ticks a sweep takes (1.6s)
	glimmerWidth = 5.0
)

var (
	glint   = pick("#4C1D95", "#FFFFFF") // the highlight the metal blends toward
	redHot  = pick("#450A0A", "#FECACA") // the other end of a low-lease pulse
	flashHi = cyan                       // what a row blinks to when its owner changes
	rowText = pick("#111827", "#E5E7EB") // what the row fades back to
)

// sparkle spots around the lock: x, y, phase offset, and the glyph used at full brightness.
var sparkles = []struct {
	x, y  int
	phase float64
	r     rune
}{
	{1, 1, 0.0, '✦'}, {17, 2, 2.1, '+'}, {2, 6, 4.0, '·'}, {16, 7, 1.3, '✦'}, {9, 0, 3.2, '·'},
}

// glimmerLock draws the padlock in base, with a moving highlight and twinkling sparkles.
func glimmerLock(rows []string, base lipgloss.Color, tick int) string {
	c := newCanvas(canvasW, lockH)
	center := math.Inf(-1) // off-screen between sweeps

	if phase := tick % glimmerCycle; phase < glimmerSweep {
		span := float64(canvasW+2*lockH) + 2*glimmerWidth
		center = -glimmerWidth + span*float64(phase)/float64(glimmerSweep)
	}

	for y, row := range rows {
		for i, r := range []rune(row) {
			if r == ' ' {
				continue
			}

			x := lockX + i
			shine := math.Max(0, 1-math.Abs(float64(x+2*y)-center)/glimmerWidth)
			c.put(x, y, r, blend(shine, base, glint), true)
		}
	}

	for _, s := range sparkles {
		v := math.Sin(float64(tick)*0.35 + s.phase)

		switch {
		case v > 0.85:
			c.put(s.x, s.y, s.r, blend(0.5, cyan, pink), false)
		case v > 0.6:
			c.put(s.x, s.y, '·', dim, false)
		}
	}

	return c.String()
}

// flashLevel is 1 right after a change and eases to 0 over d.
func flashLevel(since time.Time, d time.Duration) float64 {
	if since.IsZero() {
		return 0
	}

	f := 1 - float64(time.Since(since))/float64(d)
	if f <= 0 {
		return 0
	}

	return f * f // fast fade
}
