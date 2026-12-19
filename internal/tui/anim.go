package tui

import (
	"math"
	"math/rand"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/harmonica"
	"github.com/charmbracelet/lipgloss"
)

const (
	animFPS = 25
	maxLift = 3  // rows a lock can hop
	lockX   = 3  // left margin inside the canvas (room to shake)
	lockH   = 8  // rows in a padlock
	canvasW = 19 // 13 columns of lock + shake room
	pickW   = 26
	// timeline of the lockpick animation.
	pickDone = 26
)

// Animation kinds.
const (
	kindLock   = "lock"
	kindUnlock = "unlock"
	kindRattle = "rattle"
	kindPick   = "pick"
)

type animTickMsg struct{}

func animTick() tea.Cmd {
	return tea.Tick(time.Second/animFPS, func(time.Time) tea.Msg { return animTickMsg{} })
}

// --- the padlock ---

var padlockBody = []string{
	" .---------. ",
	" |    O    | ",
	" |    |    | ",
	" '---------' ",
}

const (
	blank = "             "
	arc   = "   .-----.   "
	legs  = "   |     |   "
	right = "         |   "
	click = " * |     | * "
)

func padlock(shackle ...string) []string { return append(shackle, padlockBody...) }

var (
	lockClosed = padlock(blank, arc, legs, legs)
	lockClick  = padlock(blank, arc, click, legs)
	lockRaised = padlock(arc, legs, legs, blank)
	lockOpen   = padlock(arc, legs, right, right)
)

// --- a tiny cell canvas, so we can shift, lift and sprinkle things ---

type cell struct {
	r rune
	c lipgloss.Color
}

type canvas struct {
	w, h  int
	cells [][]cell
}

func newCanvas(w, h int) *canvas {
	c := &canvas{w: w, h: h, cells: make([][]cell, h)}
	for i := range c.cells {
		c.cells[i] = make([]cell, w)
	}

	return c
}

func (c *canvas) put(x, y int, r rune, col lipgloss.Color, overwrite bool) {
	if x < 0 || y < 0 || x >= c.w || y >= c.h {
		return
	}

	if overwrite || c.cells[y][x].r == 0 {
		c.cells[y][x] = cell{r, col}
	}
}

func (c *canvas) text(x, y int, s string, col lipgloss.Color) {
	for i, r := range []rune(s) {
		if r != ' ' {
			c.put(x+i, y, r, col, true)
		}
	}
}

func (c *canvas) String() string {
	lines := make([]string, c.h)
	for y, row := range c.cells {
		var b strings.Builder

		for _, ce := range row {
			if ce.r == 0 {
				b.WriteByte(' ')
				continue
			}

			b.WriteString(lipgloss.NewStyle().Bold(true).Foreground(ce.c).Render(string(ce.r)))
		}

		lines[y] = b.String()
	}

	return strings.Join(lines, "\n")
}

// staticLock draws a still padlock (no hop room): used beside result boxes.
func staticLock(rows []string, col lipgloss.Color, shift int) string {
	c := newCanvas(canvasW, lockH)
	for i, r := range rows {
		c.text(lockX+shift, i, r, col)
	}

	return c.String()
}

// --- the animation ---

type particle struct {
	x, y, vx, vy float64
	r            rune
	c            lipgloss.Color
}

type animState struct {
	kind     string // lock | unlock | rattle | pick
	tick     int
	total    int
	h, hv    float64 // hop (rows above the floor); |h| gives a bouncing ball
	x, xv    float64 // horizontal shake
	sp       harmonica.Spring
	confetti bool
	parts    []particle
	rng      *rand.Rand
}

func newAnim(kind string, confetti bool) *animState {
	rng := rand.New(rand.NewSource(time.Now().UnixNano())) //nolint:gosec // confetti, not security
	a := &animState{kind: kind, confetti: confetti, rng: rng}

	switch kind {
	case kindLock:
		a.sp, a.h, a.total = harmonica.NewSpring(harmonica.FPS(animFPS), 9, 0.2), 3, 26 // dropped from 3 rows up
	case kindUnlock:
		a.sp, a.total = harmonica.NewSpring(harmonica.FPS(animFPS), 9, 0.2), 26
	case kindRattle:
		a.sp, a.x, a.total = harmonica.NewSpring(harmonica.FPS(animFPS), 16, 0.12), 3, 22
	case kindPick:
		a.sp, a.total = harmonica.NewSpring(harmonica.FPS(animFPS), 9, 0.2), 38
	}

	if confetti && a.total < 32 {
		a.total = 32
	}

	return a
}

func (a *animState) clickTick() int { return 10 }

func (a *animState) step() {
	a.tick++
	switch a.kind {
	case kindUnlock:
		if a.tick == 4 {
			a.h, a.hv = 0, 25 // pop up as it opens
		}
	case kindPick:
		if a.tick == pickDone {
			a.h, a.hv = 0, 18
		}
	}

	if a.kind == kindRattle {
		a.x, a.xv = a.sp.Update(a.x, a.xv, 0)
	} else {
		a.h, a.hv = a.sp.Update(a.h, a.hv, 0)
	}

	if a.confetti && a.tick == a.clickTick() {
		palette := []lipgloss.Color{purple, pink, cyan, green, amber}
		for range 30 {
			a.parts = append(a.parts, particle{
				x: lockX + 6, y: float64(maxLift) + 1,
				vx: (a.rng.Float64() - 0.5) * 3.4, vy: -(0.4 + a.rng.Float64()*1.8),
				r: []rune("*+✦·•o")[a.rng.Intn(6)], c: palette[a.rng.Intn(len(palette))],
			})
		}
	}

	for i := range a.parts {
		p := &a.parts[i]
		p.x += p.vx
		p.y += p.vy
		p.vy += 0.16
	}
}

func (a *animState) done() bool { return a.tick >= a.total }

func (a *animState) shape() ([]string, lipgloss.Color) {
	t := a.tick
	switch a.kind {
	case kindLock:
		switch {
		case t < 4:
			return lockOpen, amber
		case t < 7:
			return lockRaised, amber
		case t < a.clickTick():
			return lockClosed, amber
		}

		return lockClick, green
	case kindUnlock:
		switch {
		case t < 4:
			return lockClick, green
		case t < 7:
			return lockClosed, amber
		case t < 10:
			return lockRaised, amber
		}

		return lockOpen, green
	case kindPick:
		switch {
		case t < pickDone:
			return lockClosed, amber
		case t < pickDone+3:
			return lockRaised, amber
		}

		return lockOpen, green
	}

	return lockClosed, red // rattle
}

func clampInt(v, lo, hi int) int {
	return int(math.Max(float64(lo), math.Min(float64(hi), float64(v))))
}

func (a *animState) render() string {
	rows, col := a.shape()
	lift := clampInt(int(math.Round(math.Abs(a.h))), 0, maxLift)
	shift := clampInt(int(math.Round(a.x)), -3, 3)

	w, ox := canvasW, lockX
	if a.kind == kindPick {
		w, ox = pickW, lockX+7
	}

	c := newCanvas(w, lockH+maxLift)

	oy := maxLift - lift
	for i, r := range rows {
		c.text(ox+shift, oy+i, r, col)
	}

	if a.kind == kindPick && a.tick < pickDone { // the pick slides in, then jiggles at the keyhole
		tip := int(math.Min(float64(ox+5), float64(ox-4+a.tick*2)))
		y := oy + 5 + (a.tick/2)%2
		c.text(tip-6, y, "====---", pink)
	}

	for _, p := range a.parts {
		c.put(int(math.Round(p.x)), int(math.Round(p.y)), p.r, p.c, false)
	}

	return c.String()
}
