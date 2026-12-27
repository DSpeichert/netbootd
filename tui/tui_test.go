package tui

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/client"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/store"
	tea "github.com/charmbracelet/bubbletea"
)

const workers = "id: workers\npool:\n  start: 10.0.0.100/24\n  end: 10.0.0.110\nbootFilename: boot.ipxe\n"

func serve(t *testing.T) (*client.Client, *api.Server, store.Store) {
	t.Helper()
	st, err := store.NewStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := api.NewServer(st, "Bearer t", "/srv")
	if err != nil {
		t.Fatal(err)
	}
	srv.Events = events.New(0)
	srv.Events.Exists = func(id string) bool { return st.Find(id) != nil }
	srv.Discovered = discovery.New(0)
	srv.Version = "v-test"
	srv.Config = func() map[string]interface{} {
		return map[string]interface{}{"api": map[string]interface{}{"authorization": "(set)", "port": 8081}}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { l.Close() })
	c, err := client.New("http://"+l.Addr().String(), "Bearer t", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Do(t.Context(), "PUT", "/api/profiles/workers", "json", []byte(workers), "text/yaml"); err != nil {
		t.Fatal(err)
	}
	return c, srv, st
}

// step feeds msg to the model, then runs the commands it returns, feeding
// their messages back, as the program would. A command still running after
// a moment (a tick, a long poll waiting) is dropped.
func step(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	next, cmd := m.Update(msg)
	m = next.(Model)
	return run(t, m, cmd)
}

func run(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(300 * time.Millisecond):
		return m
	}
	switch msg := msg.(type) {
	case nil:
		return m
	case tea.BatchMsg:
		for _, c := range msg {
			m = run(t, m, c)
		}
		return m
	case tea.QuitMsg:
		return m
	}
	return step(t, m, msg)
}

func key(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "ctrl+u":
		return tea.KeyMsg{Type: tea.KeyCtrlU}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func start(t *testing.T, c *client.Client) Model {
	m := New(c)
	m = step(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	return run(t, m, m.Init())
}

func TestAttachFromPool(t *testing.T) {
	c, srv, st := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:01", Hostname: "node1", VendorClass: "PXEClient"})
	m := start(t, c)
	if v := m.View(); !strings.Contains(v, "v-test") || !strings.Contains(v, "1 discovered") {
		t.Fatalf("header: %s", v)
	}
	m = step(t, m, key("2"))
	if !strings.Contains(m.View(), "aa:bb:cc:dd:ee:01") {
		t.Fatalf("discovered tab: %s", m.View())
	}
	m = step(t, m, key("a"))
	if m.attach == nil || m.attach.inputs[fieldIPv4].Value() != "10.0.0.100/24" {
		t.Fatalf("attach form without the pool's next address: %+v", m.attach)
	}
	m = step(t, m, key("enter"))
	if m.attach != nil {
		t.Fatalf("form still open: %v", m.attach.err)
	}
	made := st.Find("node1")
	if made == nil || made.IPv4.String() != "10.0.0.100/24" || made.Profile != "workers" {
		t.Fatalf("manifest: %+v", made)
	}
	if !strings.Contains(m.View(), "attached") || m.tab != tabManifests {
		t.Errorf("after attach: %s", m.View())
	}
}

func TestAttachTypedAddress(t *testing.T) {
	c, srv, st := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:02"})
	m := start(t, c)
	m = step(t, m, key("2"))
	m = step(t, m, key("a"))
	m = step(t, m, key("tab"))    // IPv4
	m = step(t, m, key("ctrl+u")) // clear the suggestion
	m = step(t, m, key("10.0.0.107"))
	m = step(t, m, key("tab")) // ID
	m = step(t, m, key("box2"))
	m = step(t, m, tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.attach != nil {
		t.Fatalf("form still open: %v", m.attach.err)
	}
	if made := st.Find("box2"); made == nil || made.IPv4.String() != "10.0.0.107/24" {
		t.Fatalf("manifest: %+v", made)
	}
}

func TestAttachErrorKeepsForm(t *testing.T) {
	c, srv, _ := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:03"})
	m := start(t, c)
	m = step(t, m, key("2"))
	m = step(t, m, key("a"))
	m = step(t, m, key("tab"))
	m = step(t, m, key("ctrl+u"))
	m = step(t, m, key("192.168.9.9")) // outside the pool's network
	m = step(t, m, tea.KeyMsg{Type: tea.KeyCtrlS})
	if m.attach == nil || m.attach.err == nil {
		t.Fatalf("no error shown")
	}
	if !strings.Contains(m.View(), "Attach aa:bb:cc:dd:ee:03") {
		t.Errorf("view: %s", m.View())
	}
	m = step(t, m, key("esc"))
	if m.attach != nil {
		t.Error("esc did not close the form")
	}
}

func TestManifestViewSuspendAndEvents(t *testing.T) {
	c, srv, st := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:04", Hostname: "m4"})
	if _, err := c.Attach(t.Context(), "aa:bb:cc:dd:ee:04", api.AttachRequest{Profile: "workers"}); err != nil {
		t.Fatal(err)
	}
	m := start(t, c)
	m = step(t, m, key("s"))
	if !st.Find("m4").Suspended {
		t.Fatal("s did not suspend")
	}
	if !strings.Contains(m.View(), "suspended") {
		t.Errorf("table: %s", m.View())
	}
	m = step(t, m, key("enter"))
	if m.detail == nil {
		t.Fatal("no manifest view")
	}
	v := m.View()
	// The effective manifest (with the profile's boot file) and the events so far.
	if !strings.Contains(v, "boot.ipxe") || !strings.Contains(v, "attach") || !strings.Contains(v, "boot suspended") {
		t.Errorf("manifest view: %s", v)
	}
	// A new event, as a long poll would bring it.
	srv.Events.Add(events.Event{Manifest: "m4", Type: events.TypeSyslog, Message: "hello \x1b]0;pwned\x07 \u202eevil"})
	m = run(t, m, m.poll(m.detail, 0))
	v = m.View()
	if !strings.Contains(v, "hello ]0;pwned") || strings.Contains(v, "\x1b]0;") || strings.Contains(v, "\u202e") {
		t.Errorf("event not shown, or not cleaned: %q", v)
	}
	m = step(t, m, key("L"))
	if !m.detail.logs || !strings.Contains(m.View(), "Syslog") {
		t.Errorf("L did not switch to syslog")
	}
	m = step(t, m, key("esc"))
	if m.detail != nil {
		t.Error("esc did not close the view")
	}
}

func TestDeleteNeedsConfirmation(t *testing.T) {
	c, srv, st := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:05", Hostname: "m5"})
	c.Attach(t.Context(), "aa:bb:cc:dd:ee:05", api.AttachRequest{Profile: "workers"})
	m := start(t, c)
	m = step(t, m, key("d"))
	m = step(t, m, key("n"))
	if st.Find("m5") == nil {
		t.Fatal("deleted without a yes")
	}
	m = step(t, m, key("d"))
	m = step(t, m, key("y"))
	if st.Find("m5") != nil {
		t.Fatal("not deleted")
	}
}

func TestConfigTab(t *testing.T) {
	c, _, _ := serve(t)
	m := start(t, c)
	m = step(t, m, key("4"))
	v := m.View()
	if !strings.Contains(v, "(set)") || !strings.Contains(v, "Read only") {
		t.Errorf("config tab: %s", v)
	}
}

func TestEditorSaves(t *testing.T) {
	c, _, st := serve(t)
	m := start(t, c)
	e, err := newEdit("profiles", "workers", []byte(workers))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(e.path, []byte(strings.Replace(workers, "boot.ipxe", "other.ipxe", 1)), 0o600)
	m = step(t, m, editorMsg{edit: e})
	if p := st.FindProfile("workers"); p == nil || p.BootFilename != "other.ipxe" {
		t.Fatalf("not saved: %+v %s", p, m.flash)
	}
	if _, err := os.Stat(e.path); !os.IsNotExist(err) {
		t.Error("temporary file left")
	}

	// A refused edit is kept, to be opened again.
	e, _ = newEdit("profiles", "workers", []byte(workers))
	os.WriteFile(e.path, []byte("id: workers\npool:\n  start: nonsense\n"), 0o600)
	m = step(t, m, editorMsg{edit: e})
	if m.failedEdit != e || !m.flashErr {
		t.Errorf("refused edit not kept: %q", m.flash)
	}
	os.Remove(e.path)

	// Changing the id is refused before sending.
	e, _ = newEdit("profiles", "workers", []byte(workers))
	os.WriteFile(e.path, []byte("id: renamed\n"), 0o600)
	m = step(t, m, editorMsg{edit: e})
	if st.FindProfile("renamed") != nil || !strings.Contains(m.flash, "id changed") {
		t.Errorf("rename: %q", m.flash)
	}
	os.Remove(e.path)
}

func TestOneRefreshLoop(t *testing.T) {
	c, _, _ := serve(t)
	m := start(t, c)
	// An action finishing while a load is in flight asks for one more load
	// after it, and no load re-arms the tick: only tickMsg does.
	m.loading = true
	next, cmd := m.Update(doneMsg{text: "x"})
	m = next.(Model)
	if !m.reload || cmd != nil {
		t.Fatalf("doneMsg while loading: reload %v, cmd %v", m.reload, cmd != nil)
	}
	next, cmd = m.Update(dataMsg{})
	m = next.(Model)
	if m.reload || !m.loading || cmd == nil {
		t.Fatalf("the deferred load did not start: %+v", m.loading)
	}
	next, cmd = m.Update(dataMsg{})
	m = next.(Model)
	if cmd != nil || m.loading {
		t.Fatalf("a load re-armed something: %v", cmd != nil)
	}
}

func TestCursorFollowsItems(t *testing.T) {
	c, srv, _ := serve(t)
	m := start(t, c)
	m = step(t, m, key("2"))
	if m.selectedDiscovered() != nil {
		t.Fatal("selection in an empty list")
	}
	// A list that was empty gets its first row selected.
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:10"})
	m = step(t, m, tickMsg{})
	if d := m.selectedDiscovered(); d == nil || d.MAC != "aa:bb:cc:dd:ee:10" {
		t.Fatalf("first client not selected: %+v", d)
	}
	m = step(t, m, key("a"))
	if m.attach == nil {
		t.Fatal("a did nothing")
	}
	m = step(t, m, key("esc"))

	// The cursor stays on the manifest it was on when another sorts before it.
	for _, mac := range []string{"aa:bb:cc:dd:ee:11", "aa:bb:cc:dd:ee:12"} {
		srv.Discovered.Seen(discovery.Client{MAC: mac})
	}
	c.Attach(t.Context(), "aa:bb:cc:dd:ee:11", api.AttachRequest{Profile: "workers", ID: "m-c"})
	m = step(t, m, key("1"))
	m = step(t, m, tickMsg{})
	c.Attach(t.Context(), "aa:bb:cc:dd:ee:12", api.AttachRequest{Profile: "workers", ID: "m-a"})
	m = step(t, m, tickMsg{})
	if v := m.selectedManifest(); v == nil || v.ID != "m-c" {
		t.Fatalf("cursor moved to %+v", v)
	}
}

func TestEditorNewAndFixed(t *testing.T) {
	c, _, st := serve(t)
	m := start(t, c)
	tmpl := []byte("id: new-profile\n")
	// A new one left as the template is cancelled, not stored.
	e, _ := newEdit("profiles", "", tmpl)
	m = step(t, m, editorMsg{edit: e})
	if st.FindProfile("new-profile") != nil || m.flash != "cancelled" {
		t.Fatalf("template stored: %q", m.flash)
	}
	if _, err := os.Stat(e.path); !os.IsNotExist(err) {
		t.Error("file left")
	}
	// A new one with the ID of one that exists is refused: a PUT would replace it.
	e, _ = newEdit("profiles", "", tmpl)
	os.WriteFile(e.path, []byte("id: workers\ndescription: other\n"), 0o600)
	m = step(t, m, editorMsg{edit: e})
	if p := st.FindProfile("workers"); p.Description == "other" || m.failedEdit != e {
		t.Fatalf("existing profile replaced: %q", m.flash)
	}
	// Fixed and saved: no longer kept, file removed.
	os.WriteFile(e.path, []byte("id: fresh\ndescription: other\n"), 0o600)
	m = step(t, m, editorMsg{edit: e})
	if st.FindProfile("fresh") == nil || m.failedEdit != nil || strings.Contains(m.footer(), "E reopen") {
		t.Fatalf("after the fixed save: %q, kept %v", m.flash, m.failedEdit != nil)
	}
	if _, err := os.Stat(e.path); !os.IsNotExist(err) {
		t.Error("file left")
	}
	// A refused edit's file goes when it is replaced, and on quit.
	e1, _ := newEdit("profiles", "workers", []byte(workers))
	os.WriteFile(e1.path, []byte("id: renamed\n"), 0o600)
	m = step(t, m, editorMsg{edit: e1})
	e2, _ := newEdit("profiles", "workers", []byte(workers))
	os.WriteFile(e2.path, []byte("id: renamed2\n"), 0o600)
	m = step(t, m, editorMsg{edit: e2})
	if _, err := os.Stat(e1.path); !os.IsNotExist(err) || m.failedEdit != e2 {
		t.Error("replaced refused edit's file left")
	}
	m = step(t, m, key("q"))
	if _, err := os.Stat(e2.path); !os.IsNotExist(err) {
		t.Error("refused edit's file left after quit")
	}
}

func TestDeletedManifestClosesView(t *testing.T) {
	c, srv, st := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:20", Hostname: "gone"})
	c.Attach(t.Context(), "aa:bb:cc:dd:ee:20", api.AttachRequest{Profile: "workers"})
	m := start(t, c)
	m = step(t, m, key("enter"))
	if m.detail == nil {
		t.Fatal("no view")
	}
	// Suspended elsewhere: the effective YAML follows on refresh.
	st.SetSuspended("gone", true)
	m = step(t, m, tickMsg{})
	if !strings.Contains(m.detail.yaml, "suspended: true") {
		t.Errorf("YAML not refreshed: %s", m.detail.yaml)
	}
	c.Do(t.Context(), "DELETE", "/api/manifests/gone", "json", nil, "")
	m = run(t, m, m.poll(m.detail, 0))
	if m.detail != nil || !strings.Contains(m.flash, "no longer exists") {
		t.Errorf("view still open after delete: %q", m.flash)
	}
}

func TestFlashCleanedAndQuitDuringSave(t *testing.T) {
	c, _, _ := serve(t)
	m := start(t, c)
	m.setFlash("boot of a\x1b]0;x\x07\u202eb suspended", nil)
	if strings.ContainsAny(m.flash, "\x1b\x07\u202e") {
		t.Errorf("flash not cleaned: %q", m.flash)
	}
	// Quit while two edits are being saved: both files go too.
	var edits []*edit
	for _, id := range []string{"workers", "other"} {
		doc := strings.Replace(workers, "id: workers", "id: "+id, 1)
		e, _ := newEdit("profiles", id, []byte(doc))
		os.WriteFile(e.path, []byte(strings.Replace(doc, "boot.ipxe", "x.ipxe", 1)), 0o600)
		next, _ := m.Update(editorMsg{edit: e}) // the PUT command is not run
		m = next.(Model)
		edits = append(edits, e)
	}
	if len(m.saving) != 2 {
		t.Fatalf("saving %d edits, want 2", len(m.saving))
	}
	m = step(t, m, key("q"))
	for _, e := range edits {
		if _, err := os.Stat(e.path); !os.IsNotExist(err) {
			t.Errorf("file of an edit being saved left after quit: %s", e.path)
		}
	}
}

func TestDetailFollowAndErrors(t *testing.T) {
	c, srv, _ := serve(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:30", Hostname: "m30"})
	c.Attach(t.Context(), "aa:bb:cc:dd:ee:30", api.AttachRequest{Profile: "workers"})
	m := start(t, c)
	m = step(t, m, key("enter"))
	m = step(t, m, key("f"))
	m = step(t, m, key("x")) // not a scroll key
	if m.detail.follow {
		t.Error("f undone by a key that does not scroll")
	}
	gen := m.detail.gen
	m = step(t, m, detailMsg{gen: gen, err: errors.New("unexpected EOF")})
	m = step(t, m, detailMsg{gen: gen, yaml: "id: m30\n"})
	if m.detail.yamlErr != "" || strings.Contains(m.View(), "unexpected EOF") {
		t.Errorf("fetch error left after a good fetch: %q", m.detail.yamlErr)
	}
}
