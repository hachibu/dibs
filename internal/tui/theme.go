// Package tui is the full-screen, animated dashboard.
package tui

import (
	"math"
	"strings"

	"github.com/charmbracelet/harmonica"
	"github.com/charmbracelet/lipgloss"
	"github.com/lucasb-eyer/go-colorful"
)

// The palette adapts to light and dark terminals.
var dark = lipgloss.HasDarkBackground()

func pick(light, darkc string) lipgloss.Color {
	if dark {
		return lipgloss.Color(darkc)
	}

	return lipgloss.Color(light)
}

var (
	purple = pick("#6D28D9", "#A78BFA")
	pink   = pick("#BE185D", "#F472B6")
	cyan   = pick("#0E7490", "#22D3EE")
	green  = pick("#15803D", "#4ADE80")
	red    = pick("#B91C1C", "#F87171")
	amber  = pick("#B45309", "#FBBF24")
	dim    = pick("#6B7280", "#9CA3AF")

	dimmed = lipgloss.NewStyle().Foreground(dim)
)

func toColorful(c lipgloss.Color) colorful.Color {
	cc, err := colorful.Hex(string(c))
	if err != nil {
		return colorful.Color{}
	}

	return cc
}

// blend walks t (0..1) along a list of color stops.
func blend(t float64, stops ...lipgloss.Color) lipgloss.Color {
	t = math.Max(0, math.Min(1, t))

	if len(stops) == 1 {
		return stops[0]
	}

	seg := t * float64(len(stops)-1)

	i := int(seg)
	if i >= len(stops)-1 {
		return stops[len(stops)-1]
	}

	return lipgloss.Color(toColorful(stops[i]).BlendLab(toColorful(stops[i+1]), seg-float64(i)).Clamped().Hex())
}

// gradientText colors each rune along the stops; phase slides the gradient (animation).
func gradientText(s string, phase float64, stops ...lipgloss.Color) string {
	rs := []rune(s)

	var b strings.Builder

	for i, r := range rs {
		t := math.Mod(float64(i)/math.Max(float64(len(rs)-1), 1)+phase, 2)
		if t > 1 {
			t = 2 - t // ping-pong so the gradient never jumps
		}

		b.WriteString(lipgloss.NewStyle().Bold(true).Foreground(blend(t, stops...)).Render(string(r)))
	}

	return b.String()
}

// lowLease is the fraction of a lease below which the bar starts to pulse.
const lowLease = 0.2

// leaseBar draws a smooth (eighth-block) bar that shifts red -> amber -> green with frac.
func leaseBar(frac float64, width int, tick int, pulse bool) string {
	frac = math.Max(0, math.Min(1, frac))
	eighths := int(math.Round(frac * float64(width) * 8))
	full, part := eighths/8, eighths%8
	bar := strings.Repeat("█", full)

	cells := full
	if part > 0 && full < width {
		bar += string([]rune("▏▎▍▌▋▊▉")[part-1])
		cells++
	}

	col := blend(frac, red, amber, green)
	if pulse && frac < lowLease {
		col = blend(0.5+0.5*math.Sin(float64(tick)*0.45), red, redHot) // breathe when nearly out
	}

	return lipgloss.NewStyle().Foreground(col).Render(bar) + dimmed.Render(strings.Repeat("░", width-cells))
}

// smooth eases a displayed value toward a target with a spring, so bars glide.
type smooth struct {
	pos, vel float64
	init     bool
}

var barSpring = harmonica.NewSpring(harmonica.FPS(10), 7, 0.9)

func (s *smooth) step(target float64) {
	if !s.init {
		s.pos, s.init = target, true
		return
	}

	s.pos, s.vel = barSpring.Update(s.pos, s.vel, target)
}
