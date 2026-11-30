package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// plainState is everything the Plain tab knows. Nothing of it is saved.
type plainState struct {
	signedOut bool // the last fetch found no working Plain sign-in
	signingIn bool // the browser is open to sign in
	busy      bool // a fetch of the list is running
	at        time.Time
	loaded    bool
	err       string // the last fetch's error, shown on the tab
	threads   []plainThread
	total     int
	workspace plainWorkspace
	// Timelines read so far, by thread ID.
	timelines map[string]*plainTimeline
	// The thread whose timeline fills the tab, if any.
	detail *plainDetail
	// Threads being handed to a new session, by worker name.
	sending map[string]bool
}

type plainTimeline struct {
	msgs    []plainMessage
	err     error
	loading bool
}

type plainDetail struct {
	id string
	// The view scrolls like a TODO task's details: top is the first line
	// shown, and maxTop the last line it can start at, as of the last draw.
	top, maxTop int
}

type plainThreadsMsg struct {
	workspace plainWorkspace
	threads   []plainThread
	total     int
	err       error
}

type plainTimelineMsg struct {
	id   string
	msgs []plainMessage
	err  error
}

type plainLoginMsg struct{ err error }

type plainSentMsg struct {
	name, ref string
	err       error
}

// pollPlain fetches the unassigned threads when it's time, or right away when
// force is set. Signed out it stays quiet, and the tab says how to sign in.
func (m *model) pollPlain(force bool) tea.Cmd {
	p := &m.plain
	// A failed fetch waits as long as a good one, so a network outage
	// doesn't send a request every tick.
	if p.busy || p.signingIn || (!force && (p.signedOut || (!p.at.IsZero() && time.Since(p.at) < plainPollEvery))) {
		return nil
	}
	p.busy = true
	return func() tea.Msg {
		ws, threads, total, err := fetchPlainThreads()
		return plainThreadsMsg{workspace: ws, threads: threads, total: total, err: err}
	}
}

func (m *model) gotPlainThreads(msg plainThreadsMsg) {
	p := &m.plain
	p.busy, p.at = false, time.Now()
	p.signedOut = errors.Is(msg.err, errPlainSignedOut)
	if p.signedOut {
		p.err, p.loaded, p.threads, p.total = "", false, nil, 0
		return
	}
	if msg.err != nil {
		p.err = msg.err.Error()
		return
	}
	p.err, p.loaded = "", true
	m.keepPlainSelection(func() {
		p.threads, p.total = msg.threads, msg.total
		if msg.workspace.ID != "" {
			p.workspace = msg.workspace
		}
	})
	// Forget the timelines of threads that left the list, so a thread that
	// comes back is read fresh.
	for id := range p.timelines {
		if !slices.ContainsFunc(p.threads, func(t plainThread) bool { return t.ID == id }) &&
			(p.detail == nil || p.detail.id != id) {
			delete(p.timelines, id)
		}
	}
}

// keepPlainSelection keeps the cursor on the same thread while fn changes the
// list.
func (m *model) keepPlainSelection(fn func()) {
	var id string
	if t, ok := m.selectedPlain(); ok {
		id = t.ID
	}
	fn()
	if i := slices.IndexFunc(m.plain.threads, func(t plainThread) bool { return t.ID == id }); i >= 0 {
		m.cursors[tabPlain] = i
	}
}

func (m *model) selectedPlain() (plainThread, bool) {
	i := m.cursors[tabPlain]
	if i < 0 || i >= len(m.plain.threads) {
		return plainThread{}, false
	}
	return m.plain.threads[i], true
}

// plainThreadByID finds a listed thread. The open thread stays readable even
// once it leaves the list, from the copy taken when it was opened.
func (m *model) plainThreadByID(id string) (plainThread, bool) {
	i := slices.IndexFunc(m.plain.threads, func(t plainThread) bool { return t.ID == id })
	if i < 0 {
		return plainThread{}, false
	}
	return m.plain.threads[i], true
}

// openPlainDetail shows the selected thread's timeline, reading it from Plain
// the first time.
func (m *model) openPlainDetail() tea.Cmd {
	t, ok := m.selectedPlain()
	if !ok {
		return nil
	}
	m.plain.detail = &plainDetail{id: t.ID}
	return m.loadTimeline(t.ID, false)
}

func (m *model) loadTimeline(id string, force bool) tea.Cmd {
	p := &m.plain
	if p.timelines == nil {
		p.timelines = map[string]*plainTimeline{}
	}
	if tl := p.timelines[id]; tl != nil && (tl.loading || (!force && tl.err == nil)) {
		return nil
	}
	p.timelines[id] = &plainTimeline{loading: true}
	return func() tea.Msg {
		msgs, err := fetchPlainTimeline(id)
		return plainTimelineMsg{id: id, msgs: msgs, err: err}
	}
}

func (m *model) gotPlainTimeline(msg plainTimelineMsg) {
	if m.plain.timelines == nil {
		m.plain.timelines = map[string]*plainTimeline{}
	}
	m.plain.timelines[msg.id] = &plainTimeline{msgs: msg.msgs, err: msg.err}
}

func (m *model) updatePlainDetail(msg tea.KeyMsg) tea.Cmd {
	d := m.plain.detail
	t, listed := m.plainThreadByID(d.id)
	switch msg.String() {
	case "ctrl+c":
		return tea.Quit
	case "esc", "q", "backspace":
		m.plain.detail = nil
	case "j", "down":
		d.top = min(d.top+1, d.maxTop)
	case "k", "up":
		d.top = max(d.top-1, 0)
	case "g", "home":
		d.top = 0
	case "G", "end":
		d.top = d.maxTop
	case "r":
		return m.loadTimeline(d.id, true)
	case "o":
		m.openPlainInBrowser(d.id)
	case "s":
		if listed {
			return m.sendPlain(t)
		}
		m.setError("That thread is no longer unassigned in Todo")
	}
	return nil
}

func (m *model) updatePlainList(msg tea.KeyMsg) (tea.Cmd, bool) {
	t, ok := m.selectedPlain()
	switch msg.String() {
	case "enter", " ", "i":
		return m.openPlainDetail(), true
	case "s":
		if ok {
			return m.sendPlain(t), true
		}
		return nil, true
	case "o":
		if ok {
			m.openPlainInBrowser(t.ID)
		}
		return nil, true
	case "L":
		return m.signInPlain(), true
	}
	return nil, false
}

// signInPlain opens the browser to sign in to Plain, for when the tab is
// signed out or shows the wrong workspace.
func (m *model) signInPlain() tea.Cmd {
	if m.plain.signingIn {
		return nil
	}
	m.plain.signingIn = true
	m.note("Sign in to Plain in the browser, and pick the workspace this tab should show")
	return func() tea.Msg {
		return plainLoginMsg{err: plainLoginFn(context.Background(), openBrowser)}
	}
}

// plainLoginFn signs in. A variable so tests don't open a browser.
var plainLoginFn = plainLogin

func (m *model) gotPlainLogin(msg plainLoginMsg) tea.Cmd {
	m.plain.signingIn = false
	if msg.err != nil {
		m.setError(msg.err.Error())
		return nil
	}
	m.note("Signed in to Plain")
	m.plain.signedOut = false
	return m.pollPlain(true)
}

func (m *model) openPlainInBrowser(id string) {
	url := plainThreadURL(m.plain.workspace.ID, id)
	if url == "" {
		m.setError("Plain's workspace isn't known yet, so there's no link")
		return
	}
	_ = exec.Command("open", url).Start()
}

// plainWorker returns the worker on the thread, if one is listed.
func (m *model) plainWorker(t plainThread) (Worker, bool) {
	name := plainWorkerName(t)
	i := slices.IndexFunc(m.workers, func(w Worker) bool { return w.Name == name })
	if i < 0 {
		return Worker{}, false
	}
	return m.workers[i], true
}

// sendPlain hands the thread to a new Claude session in the
// support-investigations folder, in a Rex tab of its own, and lists it on the
// Workers tab. A thread that already has a session focuses it instead.
func (m *model) sendPlain(t plainThread) tea.Cmd {
	name := plainWorkerName(t)
	if w, ok := m.plainWorker(t); ok && !w.Done {
		m.note(fmt.Sprintf("%s is already being investigated in the tab %s", cmp.Or(t.Ref, t.ID), name))
		session := m.st.Session
		return func() tea.Msg {
			return cmdErrMsg{what: "focusing " + name, err: focusPane(session, w.Block)}
		}
	}
	if m.plain.sending[name] {
		return nil
	}
	dir := investigationsDir()
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		m.setError(fmt.Sprintf("No support-investigations folder at %s. Set REX_SIDEKICK_INVESTIGATIONS_DIR to its path.", dir))
		return nil
	}
	if m.plain.sending == nil {
		m.plain.sending = map[string]bool{}
	}
	m.plain.sending[name] = true
	st, ref := m.st, cmp.Or(t.Ref, t.ID)
	prompt := investigationPrompt(t, plainThreadURL(m.plain.workspace.ID, t.ID))
	task := oneLine(ref + ": " + t.Title)
	return func() tea.Msg {
		window, block, err := launchInvestigation(st.Session, dir, name, prompt)
		if err == nil {
			now := time.Now()
			err = st.AddWorker(Worker{Name: name, Window: window, Block: block, Task: task,
				AddedAt: now, UpdatedAt: now})
		}
		return plainSentMsg{name: name, ref: ref, err: err}
	}
}

func (m *model) gotPlainSent(msg plainSentMsg) {
	delete(m.plain.sending, msg.name)
	if msg.err != nil {
		m.setError("sending " + msg.ref + " to support-investigations: " + msg.err.Error())
		return
	}
	m.reloadWorkers()
	m.note(fmt.Sprintf("Started investigating %s in the Rex tab %s", msg.ref, msg.name))
}

// plainHints are the footer's keys for the Plain tab.
func (m *model) plainHints() []string {
	if m.plain.detail != nil {
		return []string{"esc back", "s investigate", "o open in Plain", "r reload"}
	}
	if m.plain.signingIn {
		return []string{"waiting for the browser…"}
	}
	if m.plain.signedOut {
		return []string{"L sign in"}
	}
	if _, ok := m.selectedPlain(); ok {
		return []string{"enter read", "s investigate", "o open in Plain", "r refresh", "L switch workspace"}
	}
	return []string{"r refresh", "L switch workspace"}
}

// plainEmpty is what the Plain tab says when it lists nothing.
func (m *model) plainEmpty() string {
	p := m.plain
	switch {
	case p.signingIn:
		return "Waiting for you to sign in to Plain in the browser…"
	case p.signedOut:
		return "Not signed in to Plain. Press L to sign in through the Plain MCP in the browser, and pick the workspace to show (or run `rex-sidekick plain login`)."
	case p.err != "" && !p.loaded:
		return "Couldn't reach Plain: " + p.err + " (r retries)"
	case !p.loaded:
		return "Looking for unassigned threads in Plain…"
	}
	if p.workspace.Name != "" {
		return "No unassigned threads in Todo in " + p.workspace.Name + "."
	}
	return "No unassigned threads in Todo."
}

var priorityNames = []string{"urgent", "high", "normal", "low"}

func priorityBadge(p int) string {
	if p < 0 || p >= len(priorityNames) {
		return sDim.Render(fmt.Sprintf("p%d", p))
	}
	switch p {
	case 0:
		return sBlocked.Render(priorityNames[p])
	case 1:
		return sQuestion.Render(priorityNames[p])
	}
	return sDim.Render(priorityNames[p])
}

// plainBlocks draws the Plain tab: one box of unassigned threads.
func (m *model) plainBlocks(cur, w int) []string {
	p := m.plain
	inner := max(10, w-4)
	blocks := make([]string, len(p.threads))
	for i, t := range p.threads {
		block := m.renderPlainThread(t, i == cur, inner)
		last := i+1 == len(p.threads)
		if last {
			block = strings.TrimSuffix(block, "\n")
		}
		block = boxSides(block, w)
		if i == 0 {
			title := fmt.Sprintf("Unassigned in Todo (%d)", p.total)
			if p.total > len(p.threads) {
				title = fmt.Sprintf("Unassigned in Todo (%d of %d)", len(p.threads), p.total)
			}
			if p.workspace.Name != "" {
				// The workspace comes from the sign-in, so show which.
				title = p.workspace.Name + " · " + title
			}
			block = boxTop(title, w) + "\n" + block
		}
		if last {
			block += boxBottom(w) + "\n"
			if p.err != "" {
				for _, l := range wrapWords("Last refresh failed: "+p.err, w-2) {
					block += lipgloss.NewStyle().Foreground(colClosed).Render(" "+l) + "\n"
				}
			}
		}
		blocks[i] = block
	}
	return blocks
}

// renderPlainThread draws one thread, wrapped to w columns, followed by a
// blank line: its ref, priority and age, its subject, the customer, and the
// start of their first message.
func (m *model) renderPlainThread(t plainThread, selected bool, w int) string {
	bar, titleStyle := "  ", lipgloss.NewStyle()
	if selected {
		bar, titleStyle = sSel.Render("▌ "), titleStyle.Bold(true)
	}
	const indent = "    "
	inner := max(10, w-len(indent))

	head := []string{sTopic.Render(cmp.Or(t.Ref, t.ID)), priorityBadge(t.Priority)}
	if !t.CreatedAt.IsZero() {
		head = append(head, sDim.Render(ago(t.CreatedAt)))
	}
	name := plainWorkerName(t)
	if m.plain.sending[name] {
		head = append(head, sQuestion.Render("starting…"))
	} else if wk, ok := m.plainWorker(t); ok && !wk.Done {
		head = append(head, sAdd.Render("investigating"))
	}
	var lines []string
	for i, l := range wrapItems(head, sDim.Render(" · "), inner) {
		lead := indent
		if i == 0 {
			lead = bar + sQuestion.Render("✉") + " "
		}
		lines = append(lines, lead+l)
	}
	for _, l := range wrapWords(cmp.Or(t.Title, "(no subject)"), inner) {
		lines = append(lines, indent+titleStyle.Render(l))
	}
	var who []string
	for _, s := range []string{t.Customer, t.Company, t.Tier} {
		if s != "" && !slices.Contains(who, s) {
			who = append(who, s)
		}
	}
	who = append(who, t.Labels...)
	if len(who) > 0 {
		for _, l := range wrapWords(strings.Join(who, " · "), inner) {
			lines = append(lines, indent+sDim.Render(l))
		}
	}
	if pv := oneLine(t.Preview); pv != "" {
		pl := wrapWords(pv, inner)
		if len(pl) > 2 {
			pl = pl[:2]
			pl[1] = truncate(pl[1]+" …", inner+1)
		}
		for _, l := range pl {
			lines = append(lines, indent+l)
		}
	}
	return strings.Join(lines, "\n") + "\n\n"
}

// renderPlainDetail draws the open thread's timeline in h lines, oldest
// message first.
func (m *model) renderPlainDetail(h, w int) string {
	d := m.plain.detail
	inner := max(10, w-2)
	t, listed := m.plainThreadByID(d.id)
	var lines []string
	add := func(style lipgloss.Style, s string) {
		for _, l := range wrapWords(s, inner) {
			lines = append(lines, " "+style.Render(l))
		}
	}
	if listed {
		head := cmp.Or(t.Ref, t.ID) + " · " + priorityNames[min(max(t.Priority, 0), len(priorityNames)-1)]
		if wk, ok := m.plainWorker(t); ok && !wk.Done {
			head += " · investigating in " + wk.Name
		}
		add(sTopic, head)
		add(lipgloss.NewStyle().Bold(true), cmp.Or(t.Title, "(no subject)"))
		var who []string
		for _, s := range []string{t.Customer, t.Email, t.Company, t.Tier} {
			if s != "" {
				who = append(who, s)
			}
		}
		if len(who) > 0 {
			add(sDim, strings.Join(who, " · "))
		}
	} else {
		add(sTopic, d.id)
		add(sDim, "No longer unassigned in Todo.")
	}
	if url := plainThreadURL(m.plain.workspace.ID, d.id); url != "" {
		lines = append(lines, " "+link(url, sDim.Underline(true).Render(truncate("open in Plain", inner))))
	}
	lines = append(lines, "")

	tl := m.plain.timelines[d.id]
	switch {
	case tl == nil || tl.loading:
		add(sDim, "Reading the thread…")
	case tl.err != nil:
		add(lipgloss.NewStyle().Foreground(colClosed), "Couldn't read the thread: "+tl.err.Error()+" (r retries)")
	case len(tl.msgs) == 0:
		add(sDim, "No messages.")
	}
	if tl != nil && !tl.loading {
		for i, msg := range tl.msgs {
			if i > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, plainMessageLines(msg, inner)...)
		}
	}

	d.maxTop = max(0, len(lines)-h)
	d.top = min(d.top, d.maxTop)
	shown := lines[d.top:]
	if len(shown) > h {
		shown = shown[:h]
		below := len(lines) - d.top - h + 1
		shown[h-1] = " " + sDim.Render(fmt.Sprintf("↓ %d more %s (j)", below, plural(below, "line", "lines")))
	}
	return strings.Join(shown, "\n") + "\n"
}

// plainMessageLines draws one message: a rule naming who wrote it, what kind
// it is and when, then its text with its own line breaks.
func plainMessageLines(msg plainMessage, w int) []string {
	whoStyle := lipgloss.NewStyle().Foreground(colOpen).Bold(true)
	if !msg.Customer {
		whoStyle = lipgloss.NewStyle().Foreground(colMerged).Bold(true)
	}
	if msg.Kind == "note" {
		whoStyle = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	}
	meta := msg.Kind
	if !msg.At.IsZero() {
		meta += " · " + ago(msg.At)
	}
	headW := lipgloss.Width(msg.Who) + 1 + lipgloss.Width(meta)
	head := " " + whoStyle.Render(truncate(msg.Who, w)) + " " + sDim.Render(meta)
	if headW > w {
		head = " " + whoStyle.Render(truncate(msg.Who, w))
	}
	lines := []string{head}
	if msg.Subject != "" {
		for _, l := range wrapWords("Subject: "+msg.Subject, w) {
			lines = append(lines, " "+sDim.Render(l))
		}
	}
	blank := false
	for _, para := range strings.Split(msg.Text, "\n") {
		if strings.TrimSpace(para) == "" {
			// Runs of blank lines show as one.
			if !blank {
				lines = append(lines, "")
			}
			blank = true
			continue
		}
		blank = false
		for _, l := range wrapWords(para, w) {
			lines = append(lines, " "+l)
		}
	}
	return lines
}
