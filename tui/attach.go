package tui

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/client"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

func urlPathEscape(s string) string { return url.PathEscape(s) }

// The attach form's fields, in order; the profile is chosen with ←/→.
const (
	fieldProfile = iota
	fieldIPv4
	fieldID
	fieldHostname
	fieldCount
)

// attachForm makes a manifest for a discovered client from a profile: the
// address is the profile's next free one unless typed in.
type attachForm struct {
	client    discovery.Client
	profiles  []string
	pools     map[string]bool
	choice    int
	focus     int
	inputs    [fieldCount]textinput.Model // fieldProfile unused
	ipEdited  bool
	nextIP    string
	nextIPErr error
	sending   bool
	err       error
}

func newAttachForm(c discovery.Client, profiles []manifest.Profile) *attachForm {
	a := &attachForm{client: c, pools: map[string]bool{}, focus: fieldProfile}
	for _, p := range profiles {
		a.profiles = append(a.profiles, p.ID)
		a.pools[p.ID] = p.Pool != nil
	}
	placeholders := [fieldCount]string{
		fieldIPv4:     "from the profile's pool",
		fieldID:       "default: the hostname, else mac-…",
		fieldHostname: "default: the client's, else the ID",
	}
	for i := fieldIPv4; i < fieldCount; i++ {
		t := textinput.New()
		t.Prompt = ""
		t.Placeholder = placeholders[i]
		t.CharLimit = 253
		t.Width = 40
		a.inputs[i] = t
	}
	return a
}

func (a *attachForm) profile() string {
	if len(a.profiles) == 0 {
		return ""
	}
	return a.profiles[a.choice]
}

func (a *attachForm) setFocus(f int) {
	a.focus = (f + fieldCount) % fieldCount
	for i := fieldIPv4; i < fieldCount; i++ {
		if i == a.focus {
			a.inputs[i].Focus()
		} else {
			a.inputs[i].Blur()
		}
	}
}

func (m Model) fetchNextIP(profile string) tea.Cmd {
	if profile == "" {
		return nil
	}
	c, ctx := m.c, m.ctx
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ip, err := c.NextIP(ctx, profile)
		return nextIPMsg{profile: profile, ip: ip, err: err}
	}
}

type attachedMsg struct {
	manifest manifest.Manifest
	err      error
}

func (m Model) attachKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	a := m.attach
	if a.sending {
		return m, nil
	}
	switch k.String() {
	case "esc":
		m.attach = nil
		return m, nil
	case "tab", "down":
		a.setFocus(a.focus + 1)
		return m, nil
	case "shift+tab", "up":
		a.setFocus(a.focus - 1)
		return m, nil
	case "enter":
		if a.focus < fieldCount-1 && a.focus != fieldProfile {
			a.setFocus(a.focus + 1)
			return m, nil
		}
		return m, m.submitAttach()
	case "ctrl+s":
		return m, m.submitAttach()
	}
	if a.focus == fieldProfile {
		switch k.String() {
		case "left", "h":
			a.choice = (a.choice + len(a.profiles) - 1) % len(a.profiles)
		case "right", "l", " ":
			a.choice = (a.choice + 1) % len(a.profiles)
		default:
			return m, nil
		}
		a.nextIP, a.nextIPErr = "", nil
		if !a.ipEdited {
			a.inputs[fieldIPv4].SetValue("")
		}
		return m, m.fetchNextIP(a.profile())
	}
	before := a.inputs[a.focus].Value()
	var cmd tea.Cmd
	a.inputs[a.focus], cmd = a.inputs[a.focus].Update(k)
	if a.focus == fieldIPv4 && a.inputs[fieldIPv4].Value() != before {
		a.ipEdited = a.inputs[fieldIPv4].Value() != "" && a.inputs[fieldIPv4].Value() != a.nextIP
	}
	return m, cmd
}

func (m Model) submitAttach() tea.Cmd {
	a := m.attach
	a.sending, a.err = true, nil
	req := api.AttachRequest{
		Profile:  a.profile(),
		IPv4:     strings.TrimSpace(a.inputs[fieldIPv4].Value()),
		ID:       strings.TrimSpace(a.inputs[fieldID].Value()),
		Hostname: strings.TrimSpace(a.inputs[fieldHostname].Value()),
	}
	if req.IPv4 == a.nextIP {
		// The pool's next free address when the form was filled: let the
		// server pick it again, in case it was taken meanwhile.
		req.IPv4 = ""
	}
	c, ctx, mac := m.c, m.ctx, a.client.MAC
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		made, err := c.Attach(ctx, mac, req)
		return attachedMsg{manifest: made, err: err}
	}
}

func (a *attachForm) view() string {
	var b strings.Builder
	c := a.client
	b.WriteString(heading.Render("Attach "+client.Clean(c.MAC)+" to a profile") + "\n")
	var seen []string
	if c.Hostname != "" {
		seen = append(seen, "hostname "+client.Clean(c.Hostname))
	}
	if c.VendorClass != "" {
		seen = append(seen, client.Clean(c.VendorClass))
	}
	if c.Arch != "" {
		seen = append(seen, "arch "+client.Clean(c.Arch))
	}
	if len(seen) > 0 {
		b.WriteString(dim.Render(strings.Join(seen, " · ")) + "\n")
	}
	b.WriteString("\n")

	label := func(i int, s string) string {
		if a.focus == i {
			return activeTab.Render(s)
		}
		return otherTab.Render(s)
	}
	prof := client.Clean(a.profile())
	if !a.pools[a.profile()] {
		prof += dim.Render("  (no pool: type an address)")
	}
	b.WriteString(fmt.Sprintf("%s ‹ %s ›\n", label(fieldProfile, "Profile "), prof))
	ipNote := ""
	switch {
	case a.nextIPErr != nil:
		ipNote = errStyle.Render("  " + client.Clean(a.nextIPErr.Error()))
	case a.nextIP != "" && a.ipEdited:
		ipNote = dim.Render("  pool's next: " + client.Clean(a.nextIP))
	}
	b.WriteString(fmt.Sprintf("%s %s%s\n", label(fieldIPv4, "IPv4    "), a.inputs[fieldIPv4].View(), ipNote))
	b.WriteString(fmt.Sprintf("%s %s\n", label(fieldID, "ID      "), a.inputs[fieldID].View()))
	b.WriteString(fmt.Sprintf("%s %s\n", label(fieldHostname, "Hostname"), a.inputs[fieldHostname].View()))
	b.WriteString("\n")
	switch {
	case a.sending:
		b.WriteString(dim.Render("attaching…"))
	case a.err != nil:
		b.WriteString(errStyle.Render(client.Clean(a.err.Error())))
	}
	return b.String()
}
