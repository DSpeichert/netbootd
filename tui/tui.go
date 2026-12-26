// Package tui is netbootd's terminal dashboard: status, manifests (with
// their events and logs, live), profiles, DHCP clients no manifest has (and
// attaching them to a profile) and the server's configuration, through the
// HTTP API.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/client"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"gopkg.in/yaml.v2"
)

// Run shows the dashboard for the API c talks to until the user quits.
func Run(c *client.Client) error {
	final, err := tea.NewProgram(New(c), tea.WithAltScreen()).Run()
	// However it ended (q, ctrl+c, SIGTERM), remove the files of edits not
	// saved: manifests can hold secrets.
	if m, ok := final.(Model); ok {
		m.dropEdits()
	}
	return err
}

type tab int

const (
	tabManifests tab = iota
	tabDiscovered
	tabProfiles
	tabConfig
)

var tabNames = []string{"Manifests", "Discovered", "Profiles", "Config"}

// refreshEvery is how often the lists and status are reloaded.
const refreshEvery = 3 * time.Second

// maxEvents is how many events the manifest view keeps.
const maxEvents = 500

// Model is the dashboard's state.
type Model struct {
	c      *client.Client
	ctx    context.Context
	width  int
	height int
	tab    tab

	status     api.Status
	manifests  []manifest.Manifest
	profiles   []manifest.Profile
	discovered []discovery.Client
	loaded     bool
	loadErr    error

	mTable, dTable, pTable table.Model
	config                 viewport.Model

	detail  *detail
	attach  *attachForm
	confirm *confirm

	// loading is set while a load is in flight; reload asks for another
	// when it ends (an action finished meanwhile).
	loading bool
	reload  bool

	// detailGen numbers the manifest views opened, so that what a closed
	// one asked for is dropped when it comes.
	detailGen int

	// saving are the edits being saved (PUT in flight).
	saving map[*edit]bool

	// failedEdit is an edit the server refused, which E opens again.
	failedEdit *edit
	flash      string
	flashErr   bool
}

// detail is the view of one manifest: its effective form and its events
// (or syslog lines), followed by long polls.
type detail struct {
	ctx      context.Context
	id       string
	logs     bool
	yaml     string
	events   []events.Event
	after    string
	gen      int
	cancel   context.CancelFunc
	view     viewport.Model
	follow   bool
	errorMsg string // of the events poll
	yamlErr  string // of the manifest's fetch
	backoff  time.Duration
}

type confirm struct {
	question string
	action   tea.Cmd
}

type edit struct {
	kind string // manifests or profiles
	id   string // "" for a new one
	path string
	orig []byte
}

// New makes the dashboard model.
func New(c *client.Client) Model {
	// Init's load is in flight from the start.
	m := Model{c: c, ctx: context.Background(), loading: true, config: viewport.New(80, 20)}
	m.mTable = newTable([]table.Column{{Title: "ID", Width: 20}, {Title: "HOSTNAME", Width: 20}, {Title: "IPV4", Width: 18},
		{Title: "MAC", Width: 18}, {Title: "PROFILE", Width: 14}, {Title: "BOOT", Width: 9}})
	m.dTable = newTable([]table.Column{{Title: "MAC", Width: 18}, {Title: "LAST SEEN", Width: 12}, {Title: "COUNT", Width: 6},
		{Title: "HOSTNAME", Width: 18}, {Title: "VENDOR CLASS", Width: 28}, {Title: "ARCH", Width: 14}, {Title: "IF", Width: 8}})
	m.pTable = newTable([]table.Column{{Title: "ID", Width: 20}, {Title: "POOL", Width: 32}, {Title: "BOOT FILE", Width: 20},
		{Title: "MOUNTS", Width: 7}, {Title: "DESCRIPTION", Width: 30}})
	return m
}

func newTable(cols []table.Column) table.Model {
	t := table.New(table.WithColumns(cols), table.WithFocused(true), table.WithHeight(10))
	s := table.DefaultStyles()
	s.Header = s.Header.BorderStyle(lipgloss.NormalBorder()).BorderBottom(true).Bold(true)
	s.Selected = s.Selected.Foreground(lipgloss.Color("230")).Background(lipgloss.Color("62")).Bold(false)
	t.SetStyles(s)
	return t
}

// Messages.

type tickMsg struct{}

type dataMsg struct {
	status     api.Status
	manifests  map[string]manifest.Manifest
	profiles   map[string]manifest.Profile
	discovered []discovery.Client
	err        error
}

type detailMsg struct {
	id   string
	gen  int
	yaml string
	err  error
}

type eventsMsg struct {
	id    string
	gen   int
	list  []events.Event
	after string
	err   error
}

// doneMsg is the result of an action: text to show, or its error.
type doneMsg struct {
	text string
	err  error
	// saved is the edit this saved: its file is removed.
	saved *edit
}

type nextIPMsg struct {
	profile string
	ip      string
	err     error
}

type editorMsg struct {
	edit *edit
	err  error
}

func (m Model) Init() tea.Cmd {
	return tea.Batch(m.load(), tick())
}

// refresh loads now, or once the load in flight has ended. Only tickMsg
// re-arms the tick, so that there is one refresh loop.
func (m *Model) refresh() tea.Cmd {
	if m.loading {
		m.reload = true
		return nil
	}
	m.loading = true
	cmds := []tea.Cmd{m.load()}
	if m.detail != nil {
		cmds = append(cmds, m.fetchDetail(m.detail))
	}
	return tea.Batch(cmds...)
}

func tick() tea.Cmd {
	return tea.Tick(refreshEvery, func(time.Time) tea.Msg { return tickMsg{} })
}

// load fetches the status and the lists.
func (m Model) load() tea.Cmd {
	c, ctx := m.c, m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var d dataMsg
		if d.status, d.err = c.Status(ctx); d.err != nil {
			return d
		}
		if d.manifests, d.err = c.Manifests(ctx); d.err != nil {
			return d
		}
		if d.profiles, d.err = c.Profiles(ctx); d.err != nil {
			return d
		}
		d.discovered, d.err = c.Discovered(ctx)
		return d
	}
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resize()
		return m, nil

	case tickMsg:
		return m, tea.Batch(m.refresh(), tick())

	case dataMsg:
		m.loading = false
		m.setData(msg)
		if m.reload {
			m.reload = false
			return m, m.refresh()
		}
		return m, nil

	case detailMsg:
		if m.detail != nil && m.detail.gen == msg.gen && !errorsIsCanceled(msg.err) {
			if msg.err != nil {
				m.detail.yamlErr = msg.err.Error()
			} else {
				m.detail.yaml, m.detail.yamlErr = msg.yaml, ""
			}
			m.renderDetail()
		}
		return m, nil

	case eventsMsg:
		d := m.detail
		if d == nil || d.gen != msg.gen {
			return m, nil
		}
		if msg.err != nil {
			if errorsIsCanceled(msg.err) {
				return m, nil
			}
			if client.IsNotFound(msg.err) {
				// The manifest was deleted.
				m.closeDetail()
				m.setFlash("manifest "+client.Clean(msg.id)+" no longer exists", nil)
				return m, m.refresh()
			}
			d.errorMsg = msg.err.Error()
			m.renderDetail()
			// Try again later, waiting longer each time.
			d.backoff = min(max(2*d.backoff, 2*time.Second), 30*time.Second)
			gen := d.gen
			return m, tea.Tick(d.backoff, func(time.Time) tea.Msg { return pollAgain{gen: gen} })
		}
		d.errorMsg, d.backoff = "", 0
		d.events = append(d.events, msg.list...)
		if len(d.events) > maxEvents {
			d.events = d.events[len(d.events)-maxEvents:]
		}
		if msg.after != "" {
			d.after = msg.after
		}
		m.renderDetail()
		return m, m.poll(d, 30*time.Second)

	case pollAgain:
		if m.detail != nil && m.detail.gen == msg.gen {
			return m, m.poll(m.detail, 30*time.Second)
		}
		return m, nil

	case nextIPMsg:
		if a := m.attach; a != nil && a.profile() == msg.profile {
			a.nextIP, a.nextIPErr = msg.ip, msg.err
			if !a.ipEdited && msg.err == nil {
				a.inputs[fieldIPv4].SetValue(msg.ip)
			}
		}
		return m, nil

	case doneMsg:
		m.setFlash(msg.text, msg.err)
		if msg.saved != nil {
			if m.failedEdit == msg.saved {
				m.failedEdit = nil
			}
			delete(m.saving, msg.saved)
			os.Remove(msg.saved.path)
		}
		return m, m.refresh()

	case editorMsg:
		return m.editorDone(msg)

	case startEditor:
		return m, m.openEditor(msg.edit)

	case editFailed:
		delete(m.saving, msg.edit)
		m.keepFailed(msg.edit)
		m.setFlash("", fmt.Errorf("%v (E to edit again)", msg.err))
		return m, nil

	case attachedMsg:
		if a := m.attach; a != nil {
			a.sending = false
			if msg.err != nil {
				a.err = msg.err
				return m, nil
			}
			m.attach = nil
			m.setFlash(fmt.Sprintf("%s attached: manifest %s at %s", client.Clean(a.client.MAC), client.Clean(msg.manifest.ID), msg.manifest.IPv4.String()), nil)
			m.tab = tabManifests
		}
		return m, m.refresh()

	case tea.KeyMsg:
		return m.key(msg)
	}
	return m, nil
}

type pollAgain struct{ gen int }

func errorsIsCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

func (m *Model) setFlash(text string, err error) {
	if err != nil {
		text = err.Error()
	}
	m.flash, m.flashErr = client.Clean(text), err != nil
}

func (m *Model) setData(d dataMsg) {
	if d.err != nil {
		m.loadErr = d.err
		return
	}
	m.loadErr, m.loaded = nil, true
	m.status = d.status

	// The cursors stay on the same items, wherever they move to.
	selManifest, selProfile, selMAC := "", "", ""
	if v := m.selectedManifest(); v != nil {
		selManifest = v.ID
	}
	if p := m.selectedProfile(); p != nil {
		selProfile = p.ID
	}
	if c := m.selectedDiscovered(); c != nil {
		selMAC = c.MAC
	}

	m.manifests = make([]manifest.Manifest, 0, len(d.manifests))
	for _, v := range d.manifests {
		m.manifests = append(m.manifests, v)
	}
	sort.Slice(m.manifests, func(i, j int) bool { return m.manifests[i].ID < m.manifests[j].ID })
	rows := make([]table.Row, len(m.manifests))
	for i, v := range m.manifests {
		macs := make([]string, len(v.MAC))
		for j, mac := range v.MAC {
			macs[j] = mac.String()
		}
		boot := "enabled"
		if v.Suspended {
			boot = "suspended"
		}
		rows[i] = table.Row{client.Clean(v.ID), client.Clean(v.Hostname), v.IPv4.String(), strings.Join(macs, ","), client.Clean(v.Profile), boot}
	}
	setRows(&m.mTable, rows, indexOf(len(m.manifests), func(i int) bool { return m.manifests[i].ID == selManifest }))

	m.profiles = make([]manifest.Profile, 0, len(d.profiles))
	for _, v := range d.profiles {
		m.profiles = append(m.profiles, v)
	}
	sort.Slice(m.profiles, func(i, j int) bool { return m.profiles[i].ID < m.profiles[j].ID })
	rows = make([]table.Row, len(m.profiles))
	for i, p := range m.profiles {
		pool := "-"
		if p.Pool != nil {
			pool = p.Pool.Start.String() + " - " + p.Pool.End.String()
		}
		rows[i] = table.Row{client.Clean(p.ID), pool, client.Clean(p.BootFilename), fmt.Sprint(len(p.Mounts)), client.Clean(p.Description)}
	}
	setRows(&m.pTable, rows, indexOf(len(m.profiles), func(i int) bool { return m.profiles[i].ID == selProfile }))

	m.discovered = d.discovered
	rows = make([]table.Row, len(m.discovered))
	for i, c := range m.discovered {
		rows[i] = table.Row{client.Clean(c.MAC), ago(c.LastSeen), fmt.Sprint(c.Count), client.Clean(c.Hostname),
			client.Clean(c.VendorClass), client.Clean(c.Arch), client.Clean(c.Interface)}
	}
	setRows(&m.dTable, rows, indexOf(len(m.discovered), func(i int) bool { return m.discovered[i].MAC == selMAC }))

	cfg := map[string]interface{}{"version": m.status.Version, "started": m.status.Started, "config": m.status.Config}
	b, _ := yaml.Marshal(cfg)
	m.config.SetContent(cleanLines(string(b)))
}

// cleanLines cleans each line of s, keeping the line breaks.
func cleanLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = client.Clean(l)
	}
	return strings.Join(lines, "\n")
}

// setRows replaces a table's rows and puts the cursor on row at, if not -1
// (the item it was on), else keeps it in range; on the first row once there
// are rows (an empty table's cursor is -1).
func setRows(t *table.Model, rows []table.Row, at int) {
	t.SetRows(rows)
	switch {
	case len(rows) == 0:
	case at >= 0:
		t.SetCursor(at)
	case t.Cursor() < 0:
		t.SetCursor(0)
	case t.Cursor() >= len(rows):
		t.SetCursor(len(rows) - 1)
	}
}

// indexOf is the first i < n for which match is true, else -1.
func indexOf(n int, match func(int) bool) int {
	for i := 0; i < n; i++ {
		if match(i) {
			return i
		}
	}
	return -1
}

func ago(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	if t.IsZero() || d < 0 {
		return "-"
	}
	return d.String()
}

func (m *Model) resize() {
	h := max(m.height-7, 3)
	for _, t := range []*table.Model{&m.mTable, &m.dTable, &m.pTable} {
		t.SetHeight(h)
		t.SetWidth(m.width)
	}
	m.config.Width, m.config.Height = m.width, h
	if m.detail != nil {
		m.detail.view.Width, m.detail.view.Height = m.width, h
		m.renderDetail()
	}
}

// Keys.

func (m Model) key(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if k.String() == "ctrl+c" {
		return m.quit()
	}
	if m.confirm != nil {
		switch k.String() {
		case "y", "Y":
			action := m.confirm.action
			m.confirm = nil
			return m, action
		default:
			m.confirm = nil
			m.flash = "cancelled"
			m.flashErr = false
		}
		return m, nil
	}
	if m.attach != nil {
		return m.attachKey(k)
	}
	if m.detail != nil {
		return m.detailKey(k)
	}

	switch k.String() {
	case "q":
		return m.quit()
	case "tab", "right", "l":
		m.tab = (m.tab + 1) % tab(len(tabNames))
		return m, nil
	case "shift+tab", "left", "h":
		m.tab = (m.tab + tab(len(tabNames)) - 1) % tab(len(tabNames))
		return m, nil
	case "1", "2", "3", "4":
		m.tab = tab(k.String()[0] - '1')
		return m, nil
	case "r":
		return m, m.refresh()
	case "E":
		if m.failedEdit != nil {
			return m, m.openEditor(m.failedEdit)
		}
	}

	var cmd tea.Cmd
	switch m.tab {
	case tabManifests:
		v := m.selectedManifest()
		switch k.String() {
		case "enter":
			if v != nil {
				return m, m.openDetail(v.ID)
			}
		case "s":
			if v != nil {
				return m, m.setSuspended(v.ID, !v.Suspended)
			}
		case "d":
			if v != nil {
				id := v.ID
				m.confirm = &confirm{fmt.Sprintf("Delete manifest %s? (y/n)", client.Clean(id)),
					m.do("DELETE", "/api/manifests/"+escape(id), "manifest "+client.Clean(id)+" deleted")}
			}
		case "e":
			if v != nil {
				return m, m.editExisting("manifests", v.ID)
			}
		case "n":
			return m, m.editNew("manifests")
		default:
			m.mTable, cmd = m.mTable.Update(k)
		}
	case tabDiscovered:
		c := m.selectedDiscovered()
		switch k.String() {
		case "enter", "a":
			if c != nil {
				if len(m.profiles) == 0 {
					m.setFlash("", fmt.Errorf("no profiles: make one first (Profiles tab, n)"))
					return m, nil
				}
				m.attach = newAttachForm(*c, m.profiles)
				return m, m.fetchNextIP(m.attach.profile())
			}
		case "f":
			if c != nil {
				mac := c.MAC
				m.confirm = &confirm{fmt.Sprintf("Forget %s? (y/n)", client.Clean(mac)),
					m.do("DELETE", "/api/discovered/"+escape(mac), client.Clean(mac)+" forgotten")}
			}
		default:
			m.dTable, cmd = m.dTable.Update(k)
		}
	case tabProfiles:
		p := m.selectedProfile()
		switch k.String() {
		case "d":
			if p != nil {
				id := p.ID
				m.confirm = &confirm{fmt.Sprintf("Delete profile %s? (y/n)", client.Clean(id)),
					m.do("DELETE", "/api/profiles/"+escape(id), "profile "+client.Clean(id)+" deleted")}
			}
		case "e", "enter":
			if p != nil {
				return m, m.editExisting("profiles", p.ID)
			}
		case "n":
			return m, m.editNew("profiles")
		default:
			m.pTable, cmd = m.pTable.Update(k)
		}
	case tabConfig:
		m.config, cmd = m.config.Update(k)
	}
	return m, cmd
}

// The items under the cursors (requests use their IDs as the server has
// them, not as shown), or nil.
func (m Model) selectedManifest() *manifest.Manifest {
	if i := m.mTable.Cursor(); i >= 0 && i < len(m.manifests) {
		return &m.manifests[i]
	}
	return nil
}

func (m Model) selectedProfile() *manifest.Profile {
	if i := m.pTable.Cursor(); i >= 0 && i < len(m.profiles) {
		return &m.profiles[i]
	}
	return nil
}

func (m Model) selectedDiscovered() *discovery.Client {
	if i := m.dTable.Cursor(); i >= 0 && i < len(m.discovered) {
		return &m.discovered[i]
	}
	return nil
}

func (m Model) manifest(id string) *manifest.Manifest {
	for i := range m.manifests {
		if m.manifests[i].ID == id {
			return &m.manifests[i]
		}
	}
	return nil
}

func escape(s string) string {
	return urlPathEscape(s)
}

// do sends a request with no body and reports text on success.
func (m Model) do(method, path, text string) tea.Cmd {
	c, ctx := m.c, m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, _, err := c.Do(ctx, method, path, "json", nil, "")
		return doneMsg{text: text, err: err}
	}
}

func (m Model) setSuspended(id string, suspend bool) tea.Cmd {
	c, ctx := m.c, m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := c.SetSuspended(ctx, id, suspend)
		text := "boot of " + id + " unsuspended"
		if suspend {
			text = "boot of " + id + " suspended"
		}
		return doneMsg{text: text, err: err}
	}
}

// Manifest view.

func (m *Model) openDetail(id string) tea.Cmd {
	return m.openDetailOf(id, false)
}

func (m *Model) openDetailOf(id string, logs bool) tea.Cmd {
	m.closeDetail()
	ctx, cancel := context.WithCancel(m.ctx)
	m.detailGen++
	gen := m.detailGen
	d := &detail{ctx: ctx, id: id, logs: logs, gen: gen, cancel: cancel, follow: true, view: viewport.New(m.width, max(m.height-7, 3))}
	m.detail = d
	m.renderDetail()
	return tea.Batch(m.fetchDetail(d), m.poll(d, 0))
}

// fetchDetail gets d's manifest in its effective form (again: refresh does
// it, so that it follows edits and suspends).
func (m Model) fetchDetail(d *detail) tea.Cmd {
	c, ctx, id, gen := m.c, d.ctx, d.id, d.gen
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		b, _, err := c.Do(ctx, "GET", "/api/manifests/"+escape(id)+"?effective=true", "yaml", nil, "")
		return detailMsg{id: id, gen: gen, yaml: string(b), err: err}
	}
}

// poll asks for d's events after its cursor, waiting up to wait for one.
func (m Model) poll(d *detail, wait time.Duration) tea.Cmd {
	c, id, gen, after, logs, ctx := m.c, d.id, d.gen, d.after, d.logs, d.ctx
	return func() tea.Msg {
		// All the server keeps at first (its limit would keep the oldest);
		// the view keeps the latest maxEvents.
		q := client.EventQuery{After: after, Wait: wait}
		get := c.Events
		if logs {
			get = c.Logs
		}
		list, next, err := get(ctx, id, q)
		return eventsMsg{id: id, gen: gen, list: list, after: next, err: err}
	}
}

func (m *Model) closeDetail() {
	if m.detail != nil && m.detail.cancel != nil {
		m.detail.cancel()
	}
	m.detail = nil
}

// quit ends the program, removing the files of edits not saved (manifests
// can hold secrets).
func (m Model) quit() (tea.Model, tea.Cmd) {
	m.closeDetail()
	m.dropEdits()
	return m, tea.Quit
}

// dropEdits removes the files of the refused edit kept and of those being
// saved, if any.
func (m *Model) dropEdits() {
	if m.failedEdit != nil {
		m.dropEdit(m.failedEdit)
	}
	for e := range m.saving {
		os.Remove(e.path)
	}
	m.saving = nil
}

func (m Model) detailKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	d := m.detail
	switch k.String() {
	case "E":
		if m.failedEdit != nil {
			return m, m.openEditor(m.failedEdit)
		}
		return m, nil
	case "esc", "q", "backspace":
		m.closeDetail()
		return m, nil
	case "L":
		// Switch between events and syslog lines: start over.
		return m, m.openDetailOf(d.id, !d.logs)
	case "s":
		if v := m.manifest(d.id); v != nil {
			return m, m.setSuspended(d.id, !v.Suspended)
		}
	case "e":
		return m, m.editExisting("manifests", d.id)
	case "f":
		d.follow = !d.follow
		m.renderDetail()
		return m, nil
	}
	var cmd tea.Cmd
	offset := d.view.YOffset
	d.view, cmd = d.view.Update(k)
	// Scrolled (with any key): up stops following, back to the bottom follows.
	if d.view.YOffset != offset {
		d.follow = d.view.AtBottom()
	}
	return m, cmd
}

func (m *Model) renderDetail() {
	d := m.detail
	if d == nil {
		return
	}
	var b strings.Builder
	b.WriteString(heading.Render("Manifest (effective)") + "\n")
	if d.yamlErr != "" {
		b.WriteString(errStyle.Render(client.Clean(d.yamlErr)) + "\n")
	}
	if d.yaml != "" {
		b.WriteString(cleanLines(strings.TrimRight(d.yaml, "\n")) + "\n")
	}
	title := "Events"
	if d.logs {
		title = "Syslog"
	}
	b.WriteString("\n" + heading.Render(title) + "\n")
	if d.errorMsg != "" {
		b.WriteString(errStyle.Render(client.Clean(d.errorMsg)) + "\n")
	}
	if len(d.events) == 0 {
		b.WriteString(dim.Render("(none yet)") + "\n")
	}
	for _, e := range d.events {
		b.WriteString(formatEvent(e, d.logs) + "\n")
	}
	d.view.SetContent(b.String())
	if d.follow {
		d.view.GotoBottom()
	}
}

func formatEvent(e events.Event, logs bool) string {
	t := e.Time.Local().Format("15:04:05")
	if logs {
		return dim.Render(t) + " " + client.Clean(e.Message)
	}
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var f strings.Builder
	for _, k := range keys {
		f.WriteString(" " + client.Clean(k) + "=" + client.Clean(e.Fields[k]))
	}
	return dim.Render(t) + " " + typeStyle.Render(fmt.Sprintf("%-9s", client.Clean(e.Type))) + " " + client.Clean(e.Message) + dim.Render(f.String())
}

// Editing manifests and profiles in $EDITOR.

func (m Model) editExisting(kind, id string) tea.Cmd {
	c, ctx := m.c, m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		b, _, err := c.Do(ctx, "GET", "/api/"+kind+"/"+escape(id), "yaml", nil, "")
		if err != nil {
			return doneMsg{err: err}
		}
		e, err := newEdit(kind, id, b)
		if err != nil {
			return doneMsg{err: err}
		}
		return startEditor{e}
	}
}

type startEditor struct{ edit *edit }

func (m Model) editNew(kind string) tea.Cmd {
	tmpl := "# A new profile; see the README for every key.\nid: new-profile\ndescription: \"\"\n" +
		"# pool:\n#   start: 10.0.0.100/24\n#   end: 10.0.0.199\n"
	if kind == "manifests" {
		profile := ""
		if len(m.profiles) > 0 {
			profile = m.profiles[0].ID
		}
		tmpl = "# A new manifest; see the README for every key.\nid: new-machine\nhostname: new-machine\n" +
			"ipv4: 10.0.0.10/24\nmac:\n  - 00:00:00:00:00:00\nprofile: " + profile + "\n"
	}
	return func() tea.Msg {
		e, err := newEdit(kind, "", []byte(tmpl))
		if err != nil {
			return doneMsg{err: err}
		}
		return startEditor{e}
	}
}

func newEdit(kind, id string, content []byte) (*edit, error) {
	f, err := os.CreateTemp("", "netbootd-*.yml")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Write(content); err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	return &edit{kind: kind, id: id, path: f.Name(), orig: content}, nil
}

func (m Model) openEditor(e *edit) tea.Cmd {
	editor := os.Getenv("VISUAL")
	if strings.TrimSpace(editor) == "" {
		editor = os.Getenv("EDITOR")
	}
	args := strings.Fields(editor)
	if len(args) == 0 {
		args = []string{"vi"}
	}
	cmd := exec.Command(args[0], append(args[1:], e.path)...)
	return tea.ExecProcess(cmd, func(err error) tea.Msg { return editorMsg{edit: e, err: err} })
}

// keepFailed keeps e, an edit not saved, for E to open again; the one it
// replaces is removed.
func (m *Model) keepFailed(e *edit) {
	if m.failedEdit != nil && m.failedEdit != e {
		os.Remove(m.failedEdit.path)
	}
	m.failedEdit = e
}

// dropEdit removes e's file; if it was the one kept, it is no more.
func (m *Model) dropEdit(e *edit) {
	os.Remove(e.path)
	if m.failedEdit == e {
		m.failedEdit = nil
	}
}

// exists reports whether a manifest or profile (kind) of that ID is listed.
func (m Model) exists(kind, id string) bool {
	if kind == "manifests" {
		return m.manifest(id) != nil
	}
	for _, p := range m.profiles {
		if p.ID == id {
			return true
		}
	}
	return false
}

func (m Model) editorDone(msg editorMsg) (tea.Model, tea.Cmd) {
	e := msg.edit
	if msg.err != nil {
		m.keepFailed(e)
		m.setFlash("", fmt.Errorf("editor: %w (E to edit again)", msg.err))
		return m, nil
	}
	body, err := os.ReadFile(e.path)
	if err != nil {
		m.dropEdit(e)
		m.setFlash("", err)
		return m, nil
	}
	if string(body) == string(e.orig) {
		// Quit without saving, or saved as it was: nothing to do, not even
		// for a new one (the template would replace one of its ID).
		m.dropEdit(e)
		if e.id == "" {
			m.setFlash("cancelled", nil)
		} else {
			m.setFlash("unchanged", nil)
		}
		return m, nil
	}
	id, err := client.DocumentID(body, false)
	if err != nil {
		m.keepFailed(e)
		m.setFlash("", fmt.Errorf("%v (E to edit again)", err))
		return m, nil
	}
	switch {
	case e.id != "" && id != e.id:
		m.keepFailed(e)
		m.setFlash("", fmt.Errorf("the id changed from %s to %s: to rename, make a new one and delete the old (E to edit again)",
			client.Clean(e.id), client.Clean(id)))
		return m, nil
	case e.id == "" && m.exists(e.kind, id):
		// A PUT would replace it.
		m.keepFailed(e)
		m.setFlash("", fmt.Errorf("%s %s exists: edit it instead, or choose another id (E to edit again)",
			strings.TrimSuffix(e.kind, "s"), client.Clean(id)))
		return m, nil
	}
	c, ctx := m.c, m.ctx
	kind := strings.TrimSuffix(e.kind, "s")
	if m.saving == nil {
		m.saving = map[*edit]bool{}
	}
	m.saving[e] = true
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, _, err := c.Do(ctx, "PUT", "/api/"+e.kind+"/"+escape(id), "json", body, "text/yaml")
		if err != nil {
			return editFailed{e, err}
		}
		return doneMsg{text: kind + " " + client.Clean(id) + " saved", saved: e}
	}
}

type editFailed struct {
	edit *edit
	err  error
}

// View.

var (
	heading   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	dim       = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	errStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	okStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("78"))
	typeStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("180"))
	activeTab = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("230")).Background(lipgloss.Color("62")).Padding(0, 1)
	otherTab  = lipgloss.NewStyle().Foreground(lipgloss.Color("250")).Padding(0, 1)
)

func (m Model) View() string {
	var b strings.Builder
	b.WriteString(m.header() + "\n")
	var tabs []string
	for i, n := range tabNames {
		s := otherTab
		if tab(i) == m.tab && m.detail == nil {
			s = activeTab
		}
		tabs = append(tabs, s.Render(fmt.Sprintf("%d %s", i+1, n)))
	}
	b.WriteString(strings.Join(tabs, " ") + "\n\n")

	switch {
	case m.attach != nil:
		b.WriteString(m.attach.view())
	case m.detail != nil:
		title := "Manifest " + client.Clean(m.detail.id)
		if v := m.manifest(m.detail.id); v != nil && v.Suspended {
			title += errStyle.Render("  boot suspended")
		}
		b.WriteString(heading.Render(title) + "\n")
		b.WriteString(m.detail.view.View())
	case !m.loaded && m.loadErr == nil:
		b.WriteString("loading…")
	default:
		switch m.tab {
		case tabManifests:
			b.WriteString(m.mTable.View())
		case tabDiscovered:
			if len(m.discovered) == 0 {
				b.WriteString(dim.Render("No DHCP clients without a manifest seen."))
			} else {
				b.WriteString(m.dTable.View())
			}
		case tabProfiles:
			b.WriteString(m.pTable.View())
		case tabConfig:
			b.WriteString(dim.Render("Read only: change netbootd.yml or the flags on the server and restart it.") + "\n")
			b.WriteString(m.config.View())
		}
	}
	b.WriteString("\n" + m.footer())
	return b.String()
}

func (m Model) header() string {
	s := m.status
	h := heading.Render("netbootd") + " " + client.Clean(s.Version) + dim.Render(" · "+client.Clean(m.c.BaseURL))
	if m.loaded {
		h += fmt.Sprintf(dim.Render(" · ")+"%d manifests (%d suspended) · %d profiles · %d discovered", s.Manifests, s.Suspended, s.Profiles, s.Discovered)
		if !s.Started.IsZero() {
			h += dim.Render(" · up " + time.Since(s.Started).Round(time.Second).String())
		}
	}
	if m.loadErr != nil {
		h += "  " + errStyle.Render(client.Clean(m.loadErr.Error()))
	}
	return h
}

func (m Model) footer() string {
	var keys string
	switch {
	case m.confirm != nil:
		return errStyle.Render(client.Clean(m.confirm.question))
	case m.attach != nil:
		keys = "tab/↑↓ field · ←→ profile · enter attach · esc cancel"
	case m.detail != nil:
		keys = "esc back · L events/syslog · s suspend/unsuspend · e edit · f follow · ↑↓ scroll"
	default:
		switch m.tab {
		case tabManifests:
			keys = "enter events · s suspend/unsuspend · e edit · n new · d delete"
		case tabDiscovered:
			keys = "a/enter attach to a profile · f forget"
		case tabProfiles:
			keys = "e edit · n new · d delete"
		case tabConfig:
			keys = "↑↓ scroll"
		}
		keys += " · tab/1-4 switch · r refresh · q quit"
	}
	if m.failedEdit != nil && m.attach == nil {
		keys += " · E reopen the refused edit"
	}
	f := dim.Render(keys)
	if m.flash != "" {
		st := okStyle
		if m.flashErr {
			st = errStyle
		}
		f = st.Render(m.flash) + "\n" + f
	}
	return f
}
