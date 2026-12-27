package syslogd

import (
	"fmt"
	"net"

	"github.com/DSpeichert/netbootd/events"
	"gopkg.in/mcuadros/go-syslog.v2/format"
)

func (server *Server) syslogHandleLog(logParts format.LogParts) {
	event := server.logger.Info()
	var msg string
	for key, value := range logParts {
		if m, ok := isMsg(key, value); ok {
			msg = m
			continue
		}
		event = event.Interface("syslog."+key, value)
	}
	if msg == "" {
		msg = "UNKNOWN"
	}

	// Attribute the message to the manifest of the machine that sent it.
	m := server.manifestFor(logParts)
	server.Metrics.Syslog(m != "")
	if m != "" {
		event = event.Str("manifest", m)
		server.Events.Add(events.Event{
			Manifest: m,
			Type:     events.TypeSyslog,
			Message:  msg,
			Fields:   syslogFields(logParts),
		})
	}
	event.Msg(msg)
}

func (server *Server) manifestFor(logParts format.LogParts) string {
	client, _ := logParts["client"].(string)
	host, _, err := net.SplitHostPort(client)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return ""
	}
	if m := server.store.FindByIP(ip); m != nil {
		return m.ID
	}
	return ""
}

// syslogFields keeps the parts useful for reading a machine's log, under the
// same names for RFC 3164 and RFC 5424 messages.
func syslogFields(logParts format.LogParts) map[string]string {
	fields := map[string]string{}
	set := func(name string, keys ...string) {
		for _, k := range keys {
			if v, ok := logParts[k]; ok && v != nil && fmt.Sprint(v) != "" && fmt.Sprint(v) != "-" {
				fields[name] = fmt.Sprint(v)
				return
			}
		}
	}
	set("hostname", "hostname")
	set("app", "app_name", "tag")
	set("severity", "severity")
	set("facility", "facility")
	return fields
}

func isMsg(key string, value any) (m string, ok bool) {
	if key != "content" && key != "message" {
		return "", false
	}
	m, ok = value.(string)
	if !ok {
		return "", false
	}
	return m, true
}
