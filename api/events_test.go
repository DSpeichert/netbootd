package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/store"
)

func newEventsServer(t *testing.T, authorization string) (*Server, *events.Journal) {
	t.Helper()
	st, err := store.NewStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(st, authorization, "")
	if err != nil {
		t.Fatal(err)
	}
	srv.Events = events.New(0)
	srv.Events.Exists = func(id string) bool { return st.Find(id) != nil } // as cmd/server.go wires it
	r := httptest.NewRequest("PUT", "/api/manifests/host1", strings.NewReader(testManifestYAML))
	r.Header.Set("Authorization", authorization)
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("PUT manifest: %d %s", w.Code, w.Body.String())
	}
	return srv, srv.Events
}

func getJSON(t *testing.T, srv *Server, target string, header http.Header) ([]events.Event, *httptest.ResponseRecorder) {
	t.Helper()
	r := httptest.NewRequest("GET", target, nil)
	r.Header.Set("Accept", "application/json")
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	var list []events.Event
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatalf("%s: %v: %s", target, err, w.Body.String())
		}
	}
	return list, w
}

func TestEvents_SelfCallsAreRecorded(t *testing.T) {
	srv, _ := newEventsServer(t, "")
	for _, path := range []string{"/api/self/suspend-boot", "/api/self/unsuspend-boot", "/api/self/report?status=installed"} {
		if w := do(t, srv, "POST", path, "", "192.168.1.10:5000"); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	list, w := getJSON(t, srv, "/api/manifests/host1/events", nil)
	if w.Code != http.StatusOK || len(list) != 3 {
		t.Fatalf("got %d %+v", w.Code, list)
	}
	if list[0].Type != events.TypeSuspend || list[1].Type != events.TypeUnsuspend ||
		list[2].Type != events.TypeReport || list[2].Message != "installed" {
		t.Errorf("got %+v", list)
	}
	if w.Header().Get(NextAfterHeader) != "3" {
		t.Errorf("next after = %q", w.Header().Get(NextAfterHeader))
	}

	list, w = getJSON(t, srv, "/api/manifests/host1/events?after=now", nil)
	if len(list) != 0 || w.Header().Get(NextAfterHeader) != "3" {
		t.Errorf("after=now: %+v next %q", list, w.Header().Get(NextAfterHeader))
	}

	list, _ = getJSON(t, srv, "/api/manifests/host1/events?after=1&type=report,suspend", nil)
	if len(list) != 1 || list[0].Seq != 3 {
		t.Errorf("filtered: %+v", list)
	}
}

func TestEvents_ReportValidation(t *testing.T) {
	srv, _ := newEventsServer(t, "")
	if w := do(t, srv, "POST", "/api/self/report", "", "192.168.1.10:5000"); w.Code != http.StatusBadRequest {
		t.Errorf("no status: %d", w.Code)
	}
	if w := do(t, srv, "POST", "/api/self/report?status=x", "", "10.0.0.1:5000"); w.Code != http.StatusNotFound {
		t.Errorf("unknown host: %d", w.Code)
	}
}

func TestEvents_Errors(t *testing.T) {
	srv, _ := newEventsServer(t, "secret")
	if _, w := getJSON(t, srv, "/api/manifests/host1/events", nil); w.Code != http.StatusForbidden {
		t.Errorf("no auth: %d", w.Code)
	}
	auth := http.Header{"Authorization": {"secret"}}
	if _, w := getJSON(t, srv, "/api/manifests/nope/events", auth); w.Code != http.StatusNotFound {
		t.Errorf("unknown manifest: %d", w.Code)
	}
	for _, q := range []string{"after=x", "limit=-1", "wait=soon"} {
		if _, w := getJSON(t, srv, "/api/manifests/host1/events?"+q, auth); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
	// spoofed report needs authorization
	if w := do(t, srv, "POST", "/api/self/report?status=x&spoof=192.168.1.10", "", ""); w.Code != http.StatusForbidden {
		t.Errorf("spoofed report without auth: %d", w.Code)
	}
}

func TestEvents_WaitLongPolls(t *testing.T) {
	srv, j := newEventsServer(t, "")
	_, w := getJSON(t, srv, "/api/manifests/host1/events", nil)
	after := w.Header().Get(NextAfterHeader)

	go func() {
		time.Sleep(50 * time.Millisecond)
		j.Add(events.Event{Manifest: "host1", Type: events.TypeHTTP, Message: "/ignored"})
		j.Add(events.Event{Manifest: "host1", Type: events.TypeReport, Message: "booted"})
	}()
	start := time.Now()
	list, w := getJSON(t, srv, "/api/manifests/host1/events?type=report&wait=5s&after="+after, nil)
	if w.Code != http.StatusOK || len(list) != 1 || list[0].Message != "booted" {
		t.Fatalf("got %d %+v", w.Code, list)
	}
	if d := time.Since(start); d < 40*time.Millisecond || d > 4*time.Second {
		t.Errorf("returned after %v", d)
	}

	start = time.Now()
	list, w = getJSON(t, srv, "/api/manifests/host1/events?type=report&wait=0.1&after="+w.Header().Get(NextAfterHeader), nil)
	if w.Code != http.StatusOK || len(list) != 0 || time.Since(start) < 90*time.Millisecond {
		t.Errorf("timeout: got %d %+v after %v", w.Code, list, time.Since(start))
	}
}

func TestParseWait(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"30s": 30 * time.Second, "1.5": 1500 * time.Millisecond, "-3": 0, "1h": MaxWait,
		"99999999999": MaxWait, "1e300": MaxWait, "+Inf": MaxWait,
	} {
		if got, err := parseWait(in); err != nil || got != want {
			t.Errorf("parseWait(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"NaN", "soon", ""} {
		if _, err := parseWait(in); err == nil {
			t.Errorf("parseWait(%q): no error", in)
		}
	}
}

func TestLogs_Text(t *testing.T) {
	srv, j := newEventsServer(t, "")
	ts := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	j.Add(events.Event{Manifest: "host1", Type: events.TypeSyslog, Time: ts, Message: "hello\n",
		Fields: map[string]string{"hostname": "h1", "app": "kernel"}})
	j.Add(events.Event{Manifest: "host1", Type: events.TypeHTTP, Message: "/not-a-log"})
	j.Add(events.Event{Manifest: "host1", Type: events.TypeSyslog, Time: ts, Message: "bare"})
	j.Add(events.Event{Manifest: "host1", Type: events.TypeSyslog, Time: ts, Message: "two\nlines\x1b[31m\r\n"})

	w := do(t, srv, "GET", "/api/manifests/host1/logs", "", "")
	want := "2026-12-25T12:00:00Z h1 kernel: hello\n2026-12-25T12:00:00Z bare\n2026-12-25T12:00:00Z two\\nlines\\x1b[31m\n"
	if w.Code != http.StatusOK || w.Body.String() != want || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("got %d %q", w.Code, w.Body.String())
	}

	// ?type= cannot widen logs beyond syslog
	list, _ := getJSON(t, srv, "/api/manifests/host1/logs?type=http", nil)
	if len(list) != 3 {
		t.Errorf("json logs: %+v", list)
	}
}

func TestEvents_ForgottenWithManifest(t *testing.T) {
	srv, j := newEventsServer(t, "")
	j.Add(events.Event{Manifest: "host1", Type: events.TypeReport})
	if w := do(t, srv, "DELETE", "/api/manifests/host1", "", ""); w.Code != http.StatusNoContent {
		t.Fatal(w.Code)
	}
	if list, _ := j.Get(events.Filter{Manifest: "host1"}); len(list) != 0 {
		t.Errorf("events kept: %+v", list)
	}
}

func TestEvents_YAMLDefault(t *testing.T) {
	srv, j := newEventsServer(t, "")
	j.Add(events.Event{Manifest: "host1", Type: events.TypeReport, Message: "ok"})
	w := do(t, srv, "GET", "/api/manifests/host1/events", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "type: report") || !strings.Contains(w.Body.String(), "seq: 1") {
		t.Errorf("got %d %q", w.Code, w.Body.String())
	}
}
