// Package tui is the full-screen, animated dashboard.
package tui

import (
	"math"
	"strings"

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

// blend walks t (0..1) along a list of color stops; with no stops it returns no color.
func blend(t float64, stops ...lipgloss.Color) lipgloss.Color {
	t = math.Max(0, math.Min(1, t))

	switch len(stops) {
	case 0:
		return lipgloss.Color("") // no stops: leave the text uncolored
	case 1:
		return stops[0]
	}

	seg := t * float64(len(stops)-1)

	i := int(seg)
	if i >= len(stops)-1 {
		return stops[len(stops)-1]
	}

	return lipgloss.Color(
		toColorful(stops[i]).BlendLab(toColorful(stops[i+1]), seg-float64(i)).Clamped().Hex(),
	)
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

		b.WriteString(
			lipgloss.NewStyle().Bold(true).Foreground(blend(t, stops...)).Render(string(r)),
		)
	}

	return b.String()
}
