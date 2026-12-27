package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/store"
	"github.com/gorilla/mux"
	"gopkg.in/yaml.v2"
)

const (
	// MaxWait caps the wait parameter of the events and logs endpoints.
	MaxWait = 10 * time.Minute
	// NextAfterHeader carries the value to pass as ?after= to get only newer events.
	NextAfterHeader = "X-Netbootd-Next-After"

	maxReportLength = 1024
)

// selfManifest finds the manifest of the machine calling a /api/self endpoint:
// by source IP, or by ?spoof=<ip> for authorized callers. It writes an error
// response and returns nil when there is none.
func (server *Server) selfManifest(w http.ResponseWriter, r *http.Request, authorization string) (m *manifest.Manifest, spoofed bool) {
	var ipStr string
	if queryFirst(r, "spoof") != "" {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return nil, false
		}
		ipStr = queryFirst(r, "spoof")
		spoofed = true
	} else {
		ipStr, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		http.Error(w, "could not determine host's ip: invalid ip: "+ipStr, http.StatusInternalServerError)
		return nil, false
	}

	m = store.Effective(server.store, server.store.FindByIP(ip))
	if m == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	return m, spoofed
}

func selfEvent(manifestID, typ, message string, r *http.Request, spoofed bool) events.Event {
	fields := map[string]string{}
	if spoofed {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		fields["spoofedBy"] = host
	}
	return events.Event{Manifest: manifestID, Type: typ, Message: message, Fields: fields}
}

// queryEvents answers ?after= (a sequence number, or "now"), ?type=, ?message=, ?limit= and ?wait= for the
// manifest in the URL. types, if given, overrides ?type=. On error it writes
// the response and returns false.
func (server *Server) queryEvents(w http.ResponseWriter, r *http.Request, types []string) ([]events.Event, bool) {
	id := mux.Vars(r)["id"]
	if server.Events == nil || server.store.Find(id) == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return nil, false
	}
	q := r.URL.Query()

	f := events.Filter{Manifest: id, Types: types, Message: q.Get("message")}
	var err error
	if v := q.Get("after"); v == "now" {
		f.After = server.Events.Seq()
	} else if v != "" {
		if f.After, err = strconv.ParseUint(v, 10, 64); err != nil {
			http.Error(w, "after: not a sequence number: "+v, http.StatusBadRequest)
			return nil, false
		}
	}
	if v := q.Get("limit"); v != "" {
		if f.Limit, err = strconv.Atoi(v); err != nil || f.Limit < 0 {
			http.Error(w, "limit: not a non-negative number: "+v, http.StatusBadRequest)
			return nil, false
		}
	}
	if types == nil {
		for _, v := range q["type"] {
			for _, t := range strings.Split(v, ",") {
				if t != "" {
					f.Types = append(f.Types, t)
				}
			}
		}
	}

	var wait time.Duration
	if v := q.Get("wait"); v != "" {
		if wait, err = parseWait(v); err != nil {
			http.Error(w, "wait: "+err.Error(), http.StatusBadRequest)
			return nil, false
		}
	}

	var list []events.Event
	var next uint64
	if wait > 0 {
		// The server's write timeout is shorter than a long poll.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 10*time.Second))
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		defer cancel()
		list, next = server.Events.Wait(ctx, f)
	} else {
		list, next = server.Events.Get(f)
	}
	w.Header().Set(NextAfterHeader, strconv.FormatUint(next, 10))
	return list, true
}

// parseWait accepts a Go duration ("30s", "2m") or a number of seconds, capped at MaxWait.
func parseWait(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		secs, err2 := strconv.ParseFloat(v, 64)
		if err2 != nil || math.IsNaN(secs) {
			return 0, err
		}
		// Clamp before converting: a huge number of seconds overflows Duration.
		d = time.Duration(min(max(secs, 0), MaxWait.Seconds()) * float64(time.Second))
	}
	if d < 0 {
		d = 0
	}
	return min(d, MaxWait), nil
}

// formatLogLine renders a syslog event as "<time> <hostname> <app>: <message>",
// one line per event: control characters are escaped, so a message cannot
// add lines of its own.
func formatLogLine(e events.Event) string {
	var b strings.Builder
	b.WriteString(e.Time.UTC().Format(time.RFC3339))
	if h := e.Fields["hostname"]; h != "" {
		b.WriteString(" " + escapeControl(h))
	}
	if a := e.Fields["app"]; a != "" {
		b.WriteString(" " + escapeControl(a) + ":")
	}
	b.WriteString(" " + escapeControl(strings.TrimRight(e.Message, "\r\n")) + "\n")
	return b.String()
}

func escapeControl(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// writeMarshalled writes v as JSON if the client accepts it, else as YAML.
func writeMarshalled(w http.ResponseWriter, r *http.Request, v any) {
	writeMarshalledStatus(w, r, http.StatusOK, v)
}

func writeMarshalledStatus(w http.ResponseWriter, r *http.Request, status int, v any) {
	var b []byte
	var err error
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		b, err = json.Marshal(v)
	} else {
		w.Header().Set("Content-Type", "text/yaml")
		b, err = yaml.Marshal(v)
	}
	if err != nil {
		http.Error(w, "error marshalling: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
	w.Write(b)
}
