package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/vmware/govmomi/vim25"
)

const maxParallel = 32

var (
	bold   = lipgloss.NewStyle().Bold(true)
	accent = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	dim    = lipgloss.NewStyle().Faint(true)
	green  = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	yellow = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	red    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
)

type screen int

const (
	scrLoading screen = iota
	scrSource
	scrDest
	scrVMs
	scrStorage
	scrReview
	scrRun
	scrError
)

type (
	clustersMsg  []Cluster
	inventoryMsg struct{ *Inventory }
	errMsg       struct{ error }
	eventMsg     Event
	finishedMsg  struct{}
	tickMsg      struct{}
)

type vmSort int

const (
	sortName vmSort = iota
	sortDiskUsed
	sortDiskSize
	numSorts
)

func (s vmSort) String() string {
	return [...]string{"name", "disk used", "disk size"}[s]
}

type job struct {
	Plan
	Event
	start, end time.Time
}

type model struct {
	ctx      context.Context
	client   *vim25.Client
	parallel int
	w, h     int

	screen   screen
	loading  string
	err      error
	clusters []Cluster
	src, dst Cluster
	dests    []Cluster
	inv      *Inventory
	list     picker
	vmList   picker // kept so going back preserves the selection
	vmSort   vmSort
	hideOff  bool
	picked   []VM
	plans    []Plan
	ds       *Datastore

	runner    *Runner
	jobs      []job
	finished  bool
	stopping  string
	quitArmed bool
	history   []job // earlier batches
}

func newModel(ctx context.Context, c *vim25.Client, parallel int) *model {
	return &model{ctx: ctx, client: c, parallel: parallel, w: 100, h: 30}
}

func (m *model) Init() tea.Cmd { return m.loadClusters() }

func (m *model) loadClusters() tea.Cmd {
	m.screen, m.loading = scrLoading, "Loading clusters..."
	return func() tea.Msg {
		ctx, done := context.WithTimeout(m.ctx, 2*time.Minute)
		defer done()
		cs, err := listClusters(ctx, m.client)
		if err != nil {
			return errMsg{err}
		}
		return clustersMsg(cs)
	}
}

func (m *model) loadInventory() tea.Cmd {
	m.screen, m.loading = scrLoading, fmt.Sprintf("Loading VMs from %s...", m.src.Name)
	src, dst := m.src, m.dst
	return func() tea.Msg {
		ctx, done := context.WithTimeout(m.ctx, 5*time.Minute)
		defer done()
		inv, err := loadInventory(ctx, m.client, src, dst)
		if err != nil {
			return errMsg{err}
		}
		return inventoryMsg{inv}
	}
}

func (m *model) nextEvent() tea.Cmd {
	ch := m.runner.Events
	return func() tea.Msg {
		if e, ok := <-ch; ok {
			return eventMsg(e)
		}
		return finishedMsg{}
	}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case errMsg:
		m.screen, m.err = scrError, msg.error
	case clustersMsg:
		m.clusters = msg
		m.showSource()
	case inventoryMsg:
		m.inv = msg.Inventory
		m.vmList = vmPicker(m.inv)
		m.arrangeVMs()
		m.screen = scrVMs
	case eventMsg:
		j := &m.jobs[msg.Index]
		if j.start.IsZero() && msg.State == Running {
			j.start = time.Now()
		}
		j.Event = Event(msg)
		if msg.State != Running {
			j.end = time.Now()
		}
		return m, m.nextEvent()
	case finishedMsg:
		m.finished, m.quitArmed = true, false
	case tickMsg:
		if m.screen == scrRun && !m.finished {
			return m, tick()
		}
	case tea.KeyMsg:
		return m, m.key(msg)
	}
	return m, nil
}

func (m *model) key(k tea.KeyMsg) tea.Cmd {
	s := k.String()
	if m.screen == scrRun {
		return m.runKey(k)
	}
	if s == "ctrl+c" {
		return tea.Quit
	}
	switch m.screen {
	case scrError:
		switch s {
		case "r":
			return m.loadClusters()
		case "q", "esc":
			return tea.Quit
		}
	case scrSource, scrDest, scrStorage, scrReview:
		if m.list.key(k) {
			return nil
		}
	case scrVMs:
		if m.vmList.key(k) {
			return nil
		}
	}
	if s == "q" && m.screen != scrLoading {
		return tea.Quit
	}

	switch m.screen {
	case scrSource:
		if i, ok := m.list.current(); ok && s == "enter" {
			m.src = m.clusters[i]
			m.showDest()
		}
	case scrDest:
		if s == "esc" {
			m.showSource()
		} else if i, ok := m.list.current(); ok && s == "enter" {
			m.dst = m.dests[i]
			return m.loadInventory()
		}
	case scrVMs:
		switch s {
		case "esc":
			m.showDest()
		case "r":
			return m.loadInventory()
		case "s":
			m.vmSort = (m.vmSort + 1) % numSorts
			m.arrangeVMs()
		case "p":
			m.hideOff = !m.hideOff
			m.arrangeVMs()
		case "enter":
			m.picked = nil
			for i, v := range m.inv.VMs {
				if m.vmList.sel[i] {
					m.picked = append(m.picked, v)
				}
			}
			if len(m.picked) > 0 {
				m.showStorage()
			}
		}
	case scrStorage:
		if s == "esc" {
			m.screen = scrVMs
		} else if i, ok := m.list.current(); ok && s == "enter" {
			m.ds = nil
			if i > 0 {
				m.ds = &m.inv.Target.Datastores[i-1]
			}
			m.showReview()
		}
	case scrReview:
		switch s {
		case "esc":
			m.showStorage()
		case "+", "=":
			m.parallel = min(m.parallel+1, maxParallel)
		case "-":
			m.parallel = max(m.parallel-1, 1)
		case "y":
			return m.startRun()
		}
	}
	return nil
}

func (m *model) runKey(k tea.KeyMsg) tea.Cmd {
	if m.list.key(k) {
		return nil
	}
	s := k.String()
	if m.finished {
		switch s {
		case "n":
			m.history = append(m.history, m.jobs...)
			m.jobs = nil
			return m.loadInventory()
		case "q", "ctrl+c", "enter":
			return tea.Quit
		}
		return nil
	}
	armed := m.quitArmed
	m.quitArmed = false
	switch s {
	case "s":
		m.runner.Stop()
		if m.stopping == "" {
			m.stopping = "Stopping: no new migrations will start."
		}
	case "x":
		m.runner.Cancel()
		m.stopping = "Cancelling the running migrations."
	case "q", "ctrl+c":
		if armed {
			m.runner.Stop()
			return tea.Quit
		}
		m.quitArmed = true
	}
	return nil
}

func (m *model) startRun() tea.Cmd {
	var ok []Plan
	for _, p := range m.plans {
		if p.Blocked == "" {
			ok = append(ok, p)
		}
	}
	if len(ok) == 0 {
		return nil
	}
	m.jobs = nil
	rows := make([]string, len(ok))
	for i, p := range ok {
		m.jobs = append(m.jobs, job{Plan: p, Event: Event{Index: i}})
		rows[i] = p.VM.Name
	}
	m.list = newPicker(rows, false)
	m.screen, m.finished, m.stopping, m.quitArmed = scrRun, false, "", false
	m.runner = newRunner(m.client, ok)
	m.runner.Start(m.ctx, m.parallel)
	return tea.Batch(m.nextEvent(), tick())
}

func clusterRows(cs []Cluster) []string {
	rows := make([]string, len(cs))
	for i, c := range cs {
		drs := "DRS off"
		if c.DRS {
			drs = "DRS on"
		}
		rows[i] = cell(c.Name, 40) + " " + cell(c.DCName, 25) + " " + drs
	}
	return rows
}

func (m *model) showSource() {
	m.screen = scrSource
	m.list = newPicker(clusterRows(m.clusters), false)
}

func (m *model) showDest() {
	// A VDS belongs to one datacenter, so only clusters there can share it.
	m.dests = nil
	for _, c := range m.clusters {
		if c.DC == m.src.DC && c.Ref != m.src.Ref {
			m.dests = append(m.dests, c)
		}
	}
	m.screen = scrDest
	m.list = newPicker(clusterRows(m.dests), false)
}

const vmHeader = "NAME                                POWER RESOURCE POOL           MEMORY DISK USED DISK SIZE DATASTORE"

func vmPicker(inv *Inventory) picker {
	rows := make([]string, len(inv.VMs))
	for i, v := range inv.VMs {
		var ds []string
		for _, d := range v.Datastores {
			ds = append(ds, inv.Names[d])
		}
		power := "off"
		switch v.Power {
		case "poweredOn":
			power = "on"
		case "suspended":
			power = "susp"
		}
		rows[i] = fmt.Sprintf("%s %s %s %8s %9s %9s %s", cell(v.Name, 35), cell(power, 5), cell(v.Pool.String(), 22),
			size(v.MemMB<<20), size(v.DiskBytes), size(v.DiskSize), strings.Join(ds, ", "))
	}
	return newPicker(rows, true)
}

// arrangeVMs applies the sort and the powered-off filter to the VM list.
// Selections are kept, including those of VMs that become hidden.
func (m *model) arrangeVMs() {
	vms := m.inv.VMs // sorted by name
	order := make([]int, 0, len(vms))
	for i, v := range vms {
		if !m.hideOff || v.Power != "poweredOff" {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch m.vmSort {
		case sortDiskUsed:
			return cmp.Compare(vms[b].DiskBytes, vms[a].DiskBytes)
		case sortDiskSize:
			return cmp.Compare(vms[b].DiskSize, vms[a].DiskSize)
		}
		return 0
	})
	m.vmList.order, m.vmList.cur = order, 0
}

func (m *model) showStorage() {
	rows := []string{"Keep current datastores (compute-only vMotion)"}
	for _, d := range m.inv.Target.Datastores {
		rows = append(rows, fmt.Sprintf("Move to %s %8s free", cell(d.Name, 40), size(d.Free)))
	}
	m.screen = scrStorage
	m.list = newPicker(rows, false)
}

func (m *model) showReview() {
	m.plans = buildPlans(m.picked, m.inv, m.ds)
	rows := make([]string, len(m.plans))
	for i, p := range m.plans {
		if p.Blocked != "" {
			rows[i] = red.Render("skip ") + cell(p.VM.Name, 35) + " " + red.Render(p.Blocked)
			continue
		}
		host := "host chosen by DRS"
		if p.Host != nil {
			host = p.Host.Name
		}
		rows[i] = green.Render("move ") + cell(p.VM.Name, 35) + " " + cell(p.Pool.String(), 22) + " " + host
	}
	m.screen = scrReview
	m.list = newPicker(rows, false)
}

func (m *model) View() string {
	var head, foot []string
	route := bold.Render(m.src.Name + " → " + m.dst.Name)
	list, body := &m.list, ""
	switch m.screen {
	case scrLoading:
		return "\n  " + m.loading
	case scrError:
		return "\n" + lipgloss.NewStyle().Width(max(m.w-2, 20)).Render(red.Render("Error: "+m.err.Error())) +
			"\n\n" + dim.Render("r retry • q quit")
	case scrSource:
		head = []string{accent.Render("Source cluster")}
		foot = []string{dim.Render("↑↓ move • / filter • enter choose • q quit")}
	case scrDest:
		head = []string{accent.Render("Destination cluster") + "  from " + bold.Render(m.src.Name)}
		foot = []string{dim.Render("↑↓ move • / filter • enter choose • esc back • q quit")}
	case scrVMs:
		list = &m.vmList
		title := accent.Render("Select VMs") + "  " + route + "  sorted by " + m.vmSort.String()
		if m.hideOff {
			title += ", powered-off hidden"
		}
		head = []string{title, dim.Render("      " + vmHeader)}
		count := fmt.Sprintf("%d of %d selected", len(list.sel), len(m.inv.VMs))
		if n := list.hiddenSel(); n > 0 {
			count += yellow.Render(fmt.Sprintf(" (%d not shown)", n))
		}
		foot = []string{count,
			dim.Render("s sort by name/disk used/disk size • p hide/show powered-off"),
			dim.Render("space select • a all/none shown • / filter • enter next • r reload • esc back • q quit")}
	case scrStorage:
		head = []string{accent.Render("Storage") + "  " + route}
		foot = []string{dim.Render("↑↓ move • / filter • enter choose • esc back • q quit")}
	case scrReview:
		n, need := 0, int64(0)
		for _, p := range m.plans {
			if p.Blocked != "" {
				continue
			}
			n++
			if m.ds != nil && !(len(p.VM.Datastores) == 1 && p.VM.Datastores[0] == m.ds.Ref) {
				need += p.VM.DiskBytes
			}
		}
		storage := "storage stays in place"
		if m.ds != nil {
			storage = "storage to " + m.ds.Name
		}
		head = []string{accent.Render("Review") + "  " + route + "  " + storage}
		if m.ds != nil && need > m.ds.Free {
			foot = append(foot, yellow.Render(fmt.Sprintf("Warning: up to %s to copy, but %s has %s free",
				size(need), m.ds.Name, size(m.ds.Free))))
		}
		foot = append(foot, fmt.Sprintf("%d to migrate, %d skipped, %d at a time", n, len(m.plans)-n, m.parallel),
			dim.Render("y start migration • +/- parallel • esc back • q quit"))
	case scrRun:
		head, foot = m.runChrome(route)
		for i := range m.jobs {
			list.rows[i] = m.jobs[i].row()
		}
	}
	if list.filtering || list.filter != "" {
		head = append(head, "Filter: "+list.filter+map[bool]string{true: "█"}[list.filtering])
	}
	height := max(m.h-len(head)-len(foot)-2, 1)
	body = list.view(height)
	lines := append(append(head, ""), strings.Split(body, "\n")...)
	lines = append(append(lines, ""), foot...)
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], m.w, "…")
	}
	return strings.Join(lines, "\n")
}

func (m *model) runChrome(route string) (head, foot []string) {
	n := map[State]int{}
	for _, j := range m.jobs {
		n[j.State]++
	}
	title := "Migrating"
	if m.finished {
		title = "Finished"
	}
	head = []string{accent.Render(title) + "  " + route,
		fmt.Sprintf("%d running, %d queued, %d done, %d failed, %d skipped, %d unknown",
			n[Running], n[Queued], n[Done], n[Failed], n[Skipped], n[Unknown])}
	if i, ok := m.list.current(); ok && m.jobs[i].Err != nil {
		wrapped := ansi.Wrap(m.jobs[i].VM.Name+": "+strings.Join(strings.Fields(m.jobs[i].Err.Error()), " "), max(m.w, 20), "")
		for _, l := range strings.Split(wrapped, "\n")[:min(8, strings.Count(wrapped, "\n")+1)] {
			foot = append(foot, red.Render(l))
		}
	}
	switch {
	case m.finished:
		return head, append(foot, dim.Render("↑↓ see errors • n new batch • q quit"))
	case m.quitArmed:
		foot = append(foot, yellow.Render("Press q again to leave. Running migrations continue in vCenter; queued ones won't start."))
	case m.stopping != "":
		foot = append(foot, yellow.Render(m.stopping))
	}
	return head, append(foot, dim.Render("s stop after running ones • x cancel running ones too • q quit"))
}

func (j job) row() string {
	status := cell(j.State.String(), 8)
	switch j.State {
	case Done:
		status = green.Render(status)
	case Failed:
		status = red.Render(status)
	case Unknown, Skipped:
		status = yellow.Render(status)
	}
	pct := j.Pct
	if j.State == Done {
		pct = 100
	}
	const w = 20
	fill := min(max(pct, 0), 100) * w / 100
	row := status + " " + cell(j.VM.Name, 35) + " " + strings.Repeat("█", fill) + dim.Render(strings.Repeat("░", w-fill)) +
		fmt.Sprintf(" %3d%%", pct)
	if !j.start.IsZero() {
		end := j.end
		if end.IsZero() {
			end = time.Now()
		}
		row += " " + end.Sub(j.start).Round(time.Second).String()
	}
	return row
}

// report prints the outcome after the TUI closes and returns the exit code.
func (m *model) report(w io.Writer, logPath string) int {
	code := 0
	all := slices.Concat(m.history, m.jobs)
	for _, j := range all {
		line := fmt.Sprintf("%-8s %s", j.State, j.VM.Name)
		if j.Err != nil {
			line += ": " + j.Err.Error()
		}
		if j.State == Running {
			line += " (continues in vCenter)"
		}
		fmt.Fprintln(w, line)
		if j.State != Done {
			code = 1
		}
	}
	if len(all) > 0 {
		fmt.Fprintln(w, "Log:", logPath)
	}
	return code
}

// picker is a scrolling, filterable list with optional multi-select.
type picker struct {
	rows      []string
	order     []int // rows to list, in display order
	multi     bool
	sel       map[int]bool
	filter    string
	filtering bool
	cur, off  int // positions in shown()
	page      int
}

func newPicker(rows []string, multi bool) picker {
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	return picker{rows: rows, order: order, multi: multi, sel: map[int]bool{}, page: 10}
}

func (p *picker) shown() []int {
	var out []int
	f := strings.ToLower(p.filter)
	for _, i := range p.order {
		if f == "" || strings.Contains(strings.ToLower(ansi.Strip(p.rows[i])), f) {
			out = append(out, i)
		}
	}
	return out
}

// hiddenSel counts the selected rows that are not shown.
func (p *picker) hiddenSel() int {
	n := len(p.sel)
	for _, i := range p.shown() {
		if p.sel[i] {
			n--
		}
	}
	return n
}

func (p *picker) current() (int, bool) {
	s := p.shown()
	if p.cur < len(s) {
		return s[p.cur], true
	}
	return 0, false
}

// key handles list navigation and reports whether it used the key.
func (p *picker) key(k tea.KeyMsg) bool {
	if p.filtering {
		switch k.Type {
		case tea.KeyEnter:
			p.filtering = false
			return true
		case tea.KeyEsc:
			p.filtering, p.filter = false, ""
			p.cur = 0
			return true
		case tea.KeyBackspace:
			if r := []rune(p.filter); len(r) > 0 {
				p.filter = string(r[:len(r)-1])
			}
			p.cur = 0
			return true
		case tea.KeyRunes, tea.KeySpace:
			p.filter += string(k.Runes)
			p.cur = 0
			return true
		}
	}
	shown := p.shown()
	switch k.String() {
	case "up", "k":
		p.cur--
	case "down", "j":
		p.cur++
	case "pgup":
		p.cur -= p.page
	case "pgdown":
		p.cur += p.page
	case "home", "g":
		p.cur = 0
	case "end", "G":
		p.cur = len(shown) - 1
	case "/":
		p.filtering = true
	case "esc":
		if p.filter == "" {
			return false
		}
		p.filter, p.cur = "", 0
		return true
	case " ":
		if i, ok := p.current(); p.multi && ok {
			p.toggle(i, !p.sel[i])
			p.cur++
		}
	case "a":
		if !p.multi {
			return false
		}
		all := true
		for _, i := range shown {
			all = all && p.sel[i]
		}
		for _, i := range shown {
			p.toggle(i, !all)
		}
	default:
		return false
	}
	p.cur = max(min(p.cur, len(shown)-1), 0)
	return true
}

func (p *picker) toggle(i int, on bool) {
	if on {
		p.sel[i] = true
	} else {
		delete(p.sel, i)
	}
}

func (p *picker) view(height int) string {
	shown := p.shown()
	p.page = height
	if len(shown) == 0 {
		return dim.Render("  Nothing to show")
	}
	p.off = min(p.off, p.cur)
	p.off = max(p.off, p.cur-height+1, 0)
	p.off = min(p.off, max(len(shown)-height, 0))
	var out []string
	for n := p.off; n < min(p.off+height, len(shown)); n++ {
		i := shown[n]
		line := "  "
		if n == p.cur {
			line = accent.Render("> ")
		}
		if p.multi {
			if p.sel[i] {
				line += green.Render("[x] ")
			} else {
				line += "[ ] "
			}
		}
		row := p.rows[i]
		if n == p.cur {
			row = bold.Render(row)
		}
		out = append(out, line+row)
	}
	return strings.Join(out, "\n")
}

// cell pads or truncates s to exactly w columns.
func cell(s string, w int) string {
	s = ansi.Truncate(s, w, "…")
	return s + strings.Repeat(" ", max(w-ansi.StringWidth(s), 0))
}

func size(b int64) string {
	switch {
	case b >= 1<<40:
		return fmt.Sprintf("%.1f TB", float64(b)/(1<<40))
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%d MB", b>>20)
}
