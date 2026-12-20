package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/lipgloss/table"
	"github.com/charmbracelet/x/ansi"

	"github.com/hachibu/dibs/internal/lock"
)

// First data row of the table, in screen rows (the dashboard runs full-screen, so clicks map to rows).
const watchRowTop = 6

// Locks taken from the dashboard get this lease.
const watchTTL = 5 * time.Minute

type watchKeys struct{ up, down, open, acquire, release, renew, refresh, help, quit key.Binding }

func newWatchKeys() watchKeys {
	return watchKeys{
		up:      key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
		down:    key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
		open:    key.NewBinding(key.WithKeys("enter", " "), key.WithHelp("enter", "output")),
		acquire: key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "acquire")),
		release: key.NewBinding(key.WithKeys("r", "d"), key.WithHelp("r", "release")),
		renew:   key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "renew lease")),
		refresh: key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "refresh now")),
		help:    key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "more")),
		quit:    key.NewBinding(key.WithKeys("q", "esc", "ctrl+c"), key.WithHelp("q", "quit")),
	}
}

func (k watchKeys) ShortHelp() []key.Binding {
	return []key.Binding{k.up, k.down, k.open, k.acquire, k.release, k.renew, k.help, k.quit}
}

func (k watchKeys) FullHelp() [][]key.Binding {
	return [][]key.Binding{{k.up, k.down, k.open}, {k.acquire, k.release, k.renew}, {k.refresh, k.help, k.quit}}
}

type (
	watchTickMsg struct{}
	entriesMsg   struct {
		entries []lock.Entry
		err     error
	}
	outputMsg struct {
		key, text string
		err       error
	}
	actionMsg struct {
		text     string
		err      error
		kind     string // animation to play: lock | unlock | pick | rattle
		confetti bool
	}
)

// notice is an error that is only ever shown to the user.
type notice string

func (n notice) Error() string { return string(n) }

func ctx30() (context.Context, context.CancelFunc) { //nolint:gosec // the caller owns the cancel func
	return context.WithTimeout(context.Background(), 30*time.Second)
}

// Watch runs the full-screen dashboard until the user quits.
func Watch(st lock.Store, prefix, owner string, noAnim bool) error {
	_, err := tea.NewProgram(newWatchModel(st, prefix, owner, noAnim), tea.WithAltScreen(), tea.WithMouseCellMotion()).Run()
	return err
}

func watchTick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return watchTickMsg{} })
}

//nolint:recvcheck // bubbletea models are values; only a few helpers mutate a local copy
type watchModel struct {
	st            lock.Store
	prefix, owner string
	noAnim        bool
	entries       []lock.Entry
	cursor        int
	owners        map[string]string    // last seen owner per key, to spot handoffs
	flashes       map[string]time.Time // when each row last changed hands
	open          string               // key whose shared output is expanded below the table
	output        string
	outErr        error
	outFetching   bool
	bars          map[string]*smooth
	sp            spinner.Model
	tick          int
	width, height int
	flash         string
	flashErr      bool
	flashAt       time.Time
	confirm       string // key awaiting a release confirmation
	input         textinput.Model
	inputting     bool
	anim          *animState
	caption       string
	captionErr    bool
	fetching      bool
	lastFetch     time.Time
	loaded        bool
	err           error
	keys          watchKeys
	help          help.Model
}

func newWatchModel(st lock.Store, prefix, owner string, noAnim bool) watchModel {
	sp := spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(lipgloss.NewStyle().Foreground(purple)))
	in := textinput.New()
	in.Prompt = " acquire › "
	in.PromptStyle = lipgloss.NewStyle().Foreground(pink).Bold(true)
	in.CharLimit = 120
	in.Width = 40

	return watchModel{
		st: st, prefix: prefix, owner: owner, noAnim: noAnim,
		bars: map[string]*smooth{}, owners: map[string]string{}, flashes: map[string]time.Time{},
		sp: sp, input: in, keys: newWatchKeys(), help: help.New(),
	}
}

func (m watchModel) Init() tea.Cmd { return tea.Batch(m.sp.Tick, watchTick()) }

func (m watchModel) bar(k string) *smooth {
	if s := m.bars[k]; s != nil {
		return s
	}

	s := &smooth{}
	m.bars[k] = s

	return s
}

func (m watchModel) fetch() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctx30()
		defer cancel()

		e, err := m.st.List(ctx, m.prefix)

		return entriesMsg{e, err}
	}
}

func (m watchModel) fetchOutput(k string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctx30()
		defer cancel()

		t, err := m.st.At(k).GetOutput(ctx)

		return outputMsg{k, t, err}
	}
}

func (m watchModel) act(f func(ctx context.Context) actionMsg) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := ctx30()
		defer cancel()

		return f(ctx)
	}
}

func (m watchModel) selected() (lock.Entry, bool) {
	if m.cursor < 0 || m.cursor >= len(m.entries) {
		return lock.Entry{}, false
	}

	return m.entries[m.cursor], true
}

func (m watchModel) find(k string) (lock.Entry, bool) {
	for _, e := range m.entries {
		if e.Key == k {
			return e, true
		}
	}

	return lock.Entry{}, false
}

func (m watchModel) mine(e lock.Entry) bool { return strings.HasPrefix(e.Lock.Owner, m.owner) }

func (m *watchModel) setFlash(s string, isErr bool) {
	m.flash, m.flashErr, m.flashAt = s, isErr, time.Now()
}

func (m *watchModel) move(d int) {
	if len(m.entries) > 0 {
		m.cursor = clampInt(m.cursor+d, 0, len(m.entries)-1)
	}
}

func (m watchModel) acquireCmd(k string) tea.Cmd {
	return m.act(func(ctx context.Context) actionMsg {
		l := lock.Lock{Owner: m.owner, AcquiredAt: time.Now().UTC(), TTLSeconds: int(watchTTL.Seconds())}
		prev, err := m.st.At(k).TryAcquire(ctx, l)

		var he *lock.HeldError
		switch {
		case err == nil:
			text := fmt.Sprintf("acquired %s (lease %s)", k, lock.Dur(watchTTL))
			if prev != nil {
				text += ", took over expired lock from " + prev.Owner
			}

			return actionMsg{text: text, kind: kindLock, confetti: true}
		case errors.As(err, &he):
			return actionMsg{err: notice(fmt.Sprintf("%s is held by %s", k, he.Holder.Owner)), kind: kindRattle}
		case errors.Is(err, lock.ErrRace):
			return actionMsg{err: notice("the lock changed while acquiring, try again")}
		}

		return actionMsg{err: err}
	})
}

func (m watchModel) releaseCmd(k string) tea.Cmd {
	kind := kindUnlock
	if e, ok := m.find(k); ok && !m.mine(e) {
		kind = kindPick // not your lock: pick it
	}

	return m.act(func(ctx context.Context) actionMsg {
		if _, err := m.st.At(k).Release(ctx, "", true); err != nil {
			return actionMsg{err: err}
		}

		return actionMsg{text: "released " + k, kind: kind}
	})
}

func (m watchModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.help.Width = msg.Width

		return m, nil

	case spinner.TickMsg:
		var c tea.Cmd

		m.sp, c = m.sp.Update(msg)

		return m, c

	case animTickMsg:
		if m.anim == nil {
			return m, nil
		}

		if m.anim.step(); m.anim.done() {
			m.anim = nil
			return m, nil
		}

		return m, animTick()

	case watchTickMsg:
		return m.onTick(msg)
	case outputMsg:
		m.outFetching = false
		if msg.key == m.open {
			m.output, m.outErr = msg.text, msg.err
		}

		return m, nil

	case entriesMsg:
		return m.onEntries(msg)
	case actionMsg:
		return m.onAction(msg)
	case tea.MouseMsg:
		return m.onMouse(msg)
	case tea.KeyMsg:
		return m.onKey(msg)
	}

	if m.inputting { // cursor blink etc.
		var c tea.Cmd

		m.input, c = m.input.Update(msg)

		return m, c
	}

	return m, nil
}

func (m watchModel) header() string {
	spin := " "
	if m.fetching {
		spin = m.sp.View()
	}

	return "🔒 " + gradientText("dibs watch", float64(m.tick)*0.02, purple, pink, cyan) + " " +
		dimmed.Render(fmt.Sprintf("s3://%s/%s · you are %s", m.st.Bucket(), m.prefix, m.owner)) + " " + spin
}

func (m watchModel) View() string {
	var b strings.Builder
	b.WriteString("\n " + m.header() + "\n\n")

	if m.anim != nil { // the padlock gets the whole screen for a moment
		w := m.width
		if w < 40 {
			w = 80
		}

		pad := max((w-canvasW)/2, 0)

		c := green
		if m.captionErr {
			c = red
		}

		b.WriteString(lipgloss.NewStyle().MarginLeft(pad).Render(m.anim.render()) + "\n\n")
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Foreground(c).Bold(true).Render(m.caption) + "\n")

		return b.String()
	}

	m.writeContent(&b)
	b.WriteString("\n")
	m.writeStatus(&b)

	b.WriteString(" " + m.help.View(m.keys) + "\n")

	return b.String()
}

func (m watchModel) table() string {
	rows := make([][]string, len(m.entries))
	for i, e := range m.entries {
		l := &m.entries[i].Lock

		marker := " "
		if i == m.cursor {
			marker = lipgloss.NewStyle().Foreground(pink).Bold(true).Render("▶")
		}

		if !m.noAnim && flashLevel(m.flashes[e.Key], flashFor) > 0 {
			marker = lipgloss.NewStyle().Foreground(flashHi).Bold(true).Render("✦")
		}

		lease := dimmed.Render("no expiry")
		state := lipgloss.NewStyle().Foreground(amber).Render("● held")

		if l.TTLSeconds > 0 {
			label := lock.Dur(l.Remaining()) + " left"
			if l.Expired() {
				label = "expired " + lock.Dur(l.Remaining()) + " ago"
				state = lipgloss.NewStyle().Foreground(red).Render("● expired")
			}

			frac := lock.LeaseFrac(l)
			if b := m.bar(e.Key); b.init {
				frac = b.pos // eased value once it has started moving
			}

			lease = leaseBar(frac, 16, m.tick, !m.noAnim && !l.Expired()) + " " + label
		}

		owner := l.Owner
		if m.mine(e) {
			owner += dimmed.Render("  ★ you")
		}

		rows[i] = []string{marker, e.Key, owner, lock.Dur(l.Age()), lease, state}
	}

	return lipgloss.NewStyle().MarginLeft(1).Render(table.New().
		Border(lipgloss.RoundedBorder()).BorderStyle(lipgloss.NewStyle().Foreground(purple)).
		Headers("", "KEY", "OWNER", "AGE", "LEASE", "STATE").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			st := lipgloss.NewStyle().Padding(0, 1)

			switch {
			case row == table.HeaderRow:
				return st.Bold(true).Foreground(purple)
			case m.flashing(row):
				return st.Bold(true).Foreground(blend(flashLevel(m.flashes[m.entries[row].Key], flashFor), rowText, flashHi))
			case row == m.cursor && col == 1:
				return st.Bold(true).Foreground(pink)
			case row == m.cursor:
				return st.Bold(true)
			}

			return st
		}).Render())
}

// outputPanel shows the tail of what the selected lock's holder is printing.
func (m watchModel) outputPanel() string {
	w := m.width
	if w < 40 {
		w = 80
	}

	inner := w - 8

	rows := 8
	if m.height > 0 { // table, header and footer take len+10 rows; the box adds a title and a border
		rows = clampInt(m.height-len(m.entries)-14, 3, 40)
	}

	var lines []string

	switch {
	case m.outErr != nil:
		lines = []string{lipgloss.NewStyle().Foreground(red).Render("✗ " + m.outErr.Error())}
	case m.output == "":
		lines = []string{dimmed.Render("no output shared. The holder needs to use: dibs run --share -- COMMAND")}
	default:
		text := ansi.Strip(strings.ReplaceAll(m.output, "\r\n", "\n"))
		for ln := range strings.SplitSeq(strings.TrimRight(text, "\n"), "\n") {
			if i := strings.LastIndex(ln, "\r"); i >= 0 {
				ln = ln[i+1:] // progress bars redraw the same line
			}

			lines = append(lines, ansi.Truncate(ln, inner, "…"))
		}

		if len(lines) > rows { // keep the command line, then the newest output
			lines = append([]string{lines[0], dimmed.Render("…")}, lines[len(lines)-rows+2:]...)
		}
	}

	title := lipgloss.NewStyle().Bold(true).Foreground(pink).Render(m.open) + dimmed.Render("  live output · enter closes")

	return lipgloss.NewStyle().MarginLeft(1).Border(lipgloss.RoundedBorder()).BorderForeground(purple).
		Padding(0, 1).Width(w - 4).Render(title + "\n" + strings.Join(lines, "\n"))
}

func (m watchModel) onTick(_ watchTickMsg) (tea.Model, tea.Cmd) {
	m.tick++
	for i := range m.entries {
		m.bar(m.entries[i].Key).step(lock.LeaseFrac(&m.entries[i].Lock))
	}

	cmds := []tea.Cmd{watchTick()}

	if !m.fetching && time.Since(m.lastFetch) > time.Second {
		m.fetching, m.lastFetch = true, time.Now()

		cmds = append(cmds, m.fetch())
		if m.open != "" && !m.outFetching {
			m.outFetching = true
			cmds = append(cmds, m.fetchOutput(m.open))
		}
	}

	if m.flash != "" && time.Since(m.flashAt) > 5*time.Second {
		m.flash = ""
	}

	return m, tea.Batch(cmds...)
}

func (m watchModel) onEntries(msg entriesMsg) (tea.Model, tea.Cmd) {
	first := !m.loaded
	m.fetching, m.loaded, m.err = false, true, msg.err

	if msg.err != nil {
		return m, nil
	}

	sel, _ := m.selected()
	m.entries = msg.entries
	m.noteHandoffs(first)

	m.cursor = clampInt(m.cursor, 0, max(len(m.entries)-1, 0))
	if _, ok := m.find(m.open); !ok {
		m.open, m.output = "", "" // the lock was released: close its panel
	}

	for i, e := range m.entries { // keep the cursor on the same lock when the list shifts
		if sel.Key != "" && e.Key == sel.Key {
			m.cursor = i
		}
	}

	return m, nil
}

func (m watchModel) onAction(msg actionMsg) (tea.Model, tea.Cmd) {
	m.lastFetch = time.Time{} // refresh right away

	text, isErr := "✓ "+msg.text, false
	if msg.err != nil {
		text, isErr = "✗ "+msg.err.Error(), true
	}

	m.setFlash(text, isErr)

	if msg.kind != "" && !m.noAnim {
		m.anim, m.caption, m.captionErr = newAnim(msg.kind, msg.confetti), text, isErr
		return m, animTick()
	}

	return m, nil
}

func (m watchModel) onMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.anim != nil || m.inputting {
		return m, nil
	}

	switch {
	case msg.Button == tea.MouseButtonWheelUp:
		m.move(-1)
	case msg.Button == tea.MouseButtonWheelDown:
		m.move(1)
	case msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft:
		if row := msg.Y - watchRowTop; row >= 0 && row < len(m.entries) {
			m.cursor = row
		}
	}

	return m, nil
}

func (m watchModel) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.anim != nil { // any key skips the animation (q still quits)
		if key.Matches(msg, m.keys.quit) {
			return m, tea.Quit
		}

		m.anim = nil

		return m, nil
	}

	if m.inputting {
		return m.inputKey(msg)
	}

	if m.confirm != "" {
		return m.confirmKey(msg)
	}

	return m.normalKey(msg)
}

func (m watchModel) inputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.inputting = false
		return m, nil
	case "enter":
		k := strings.TrimSpace(m.input.Value())

		m.inputting = false
		if k == "" || k == m.prefix {
			return m, nil
		}

		return m, m.acquireCmd(k)
	}

	var c tea.Cmd

	m.input, c = m.input.Update(msg)

	return m, c
}

func (m watchModel) confirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	k := m.confirm

	m.confirm = ""
	if s := msg.String(); s == "y" || s == "Y" {
		return m, m.releaseCmd(k)
	}

	m.setFlash("cancelled", false)

	return m, nil
}

func (m watchModel) normalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, m.keys.quit):
		return m, tea.Quit
	case key.Matches(msg, m.keys.up):
		m.move(-1)
	case key.Matches(msg, m.keys.down):
		m.move(1)
	case key.Matches(msg, m.keys.open):
		return m.toggleOutput()
	case key.Matches(msg, m.keys.refresh):
		m.lastFetch = time.Time{}
	case key.Matches(msg, m.keys.help):
		m.help.ShowAll = !m.help.ShowAll
	case key.Matches(msg, m.keys.acquire):
		m.inputting = true
		m.input.SetValue(m.prefix)
		m.input.CursorEnd()

		return m, m.input.Focus()
	case key.Matches(msg, m.keys.release):
		if e, ok := m.selected(); ok {
			m.confirm = e.Key
		}
	case key.Matches(msg, m.keys.renew):
		return m.renewSelected()
	}

	return m, nil
}

// toggleOutput opens the selected lock's shared output, or closes it if already open.
func (m watchModel) toggleOutput() (tea.Model, tea.Cmd) {
	e, ok := m.selected()
	if !ok {
		return m, nil
	}

	if m.open == e.Key {
		m.open, m.output = "", ""

		return m, nil
	}

	m.open, m.output, m.outErr, m.outFetching = e.Key, "", nil, true

	return m, m.fetchOutput(e.Key)
}

// renewSelected renews the selected lock if it is yours.
func (m watchModel) renewSelected() (tea.Model, tea.Cmd) {
	e, ok := m.selected()
	switch {
	case !ok:
		return m, nil
	case !m.mine(e):
		m.setFlash("✗ that lock belongs to "+e.Lock.Owner+", you can only renew your own", true)

		return m, nil
	}

	return m, m.act(func(ctx context.Context) actionMsg {
		l, err := m.st.At(e.Key).Renew(ctx, e.Lock.Owner, 0, false)
		if err != nil {
			return actionMsg{err: err}
		}

		return actionMsg{text: fmt.Sprintf("renewed %s (lease %s)", e.Key, lock.Dur(l.TTL()))}
	})
}

// writeContent draws the table (with its output panel), or the empty/loading/error state.
func (m watchModel) writeContent(b *strings.Builder) {
	switch {
	case m.err != nil:
		b.WriteString(" " + lipgloss.NewStyle().Foreground(red).Render("✗ "+m.err.Error()) + "\n")
	case !m.loaded:
		b.WriteString(" " + m.sp.View() + " loading…\n")
	case len(m.entries) == 0:
		art := staticLock(lockClosed, dim, 0)
		if !m.noAnim {
			art = glimmerLock(lockClosed, dim, m.tick)
		}

		msg := lipgloss.NewStyle().Foreground(green).Bold(true).Render("○ No locks") + "\n" +
			dimmed.Render(strings.Repeat("z ", 3)+" everything is unlocked.") + "\n\n" +
			dimmed.Render("press a to acquire one")
		b.WriteString(lipgloss.NewStyle().MarginLeft(1).Render(lipgloss.JoinHorizontal(lipgloss.Center, art, "  ", msg)) + "\n")
	default:
		b.WriteString(m.table() + "\n")

		if m.open != "" {
			b.WriteString(m.outputPanel() + "\n")
		}
	}
}

// writeStatus draws the prompt, confirmation or flash line under the table.
func (m watchModel) writeStatus(b *strings.Builder) {
	switch {
	case m.inputting:
		b.WriteString(m.input.View() + dimmed.Render(fmt.Sprintf("   enter to acquire (lease %s) · esc cancels", lock.Dur(watchTTL))) + "\n")
	case m.confirm != "":
		who := ""
		if e, ok := m.find(m.confirm); ok {
			who = e.Lock.Owner
			if !m.mine(e) {
				who += " — not you!"
			}
		}

		ask := fmt.Sprintf("Release %s (held by %s)? ", m.confirm, who)
		b.WriteString(" " + lipgloss.NewStyle().Bold(true).Foreground(amber).Render(ask) + dimmed.Render("[y/N]") + "\n")
	case m.flash != "":
		c := green
		if m.flashErr {
			c = red
		}

		b.WriteString(" " + lipgloss.NewStyle().Foreground(c).Render(m.flash) + "\n")
	default:
		b.WriteString("\n")
	}
}

// flashFor is how long a row stays lit after it changes hands.
const flashFor = 1200 * time.Millisecond

// noteHandoffs lights up rows whose owner changed since the last refresh. The first load stays calm.
func (m watchModel) noteHandoffs(first bool) {
	for _, e := range m.entries {
		prev, seen := m.owners[e.Key]
		if !first && (!seen || prev != e.Lock.Owner) {
			m.flashes[e.Key] = time.Now()
		}

		m.owners[e.Key] = e.Lock.Owner
	}
}

func (m watchModel) flashing(row int) bool {
	if m.noAnim || row < 0 || row >= len(m.entries) {
		return false
	}

	return flashLevel(m.flashes[m.entries[row].Key], flashFor) > 0
}
