// Package events keeps a bounded, in-memory history of what each manifest's
// machine did: DHCP replies, TFTP and HTTP transfers, syslog messages and API
// calls. The API serves it per manifest, and long-polls it so callers can wait
// for a machine to reach a given step of its boot.
package events

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Event types.
const (
	TypeDHCP      = "dhcp"
	TypeTFTP      = "tftp"
	TypeHTTP      = "http"
	TypeSyslog    = "syslog"
	TypeSuspend   = "suspend"
	TypeUnsuspend = "unsuspend"
	TypeReport    = "report"
	// TypeAttach: a manifest was made for a discovered client.
	TypeAttach = "attach"
)

// DefaultLimit is how many events are kept per manifest when no limit is set.
const DefaultLimit = 1000

// MaxValueBytes caps the size of an event's message and of each field value;
// longer ones are cut, so a client cannot pin much memory with one request.
const MaxValueBytes = 2048

type Event struct {
	// Seq increases by one for every event across all manifests.
	Seq      uint64            `json:"seq" yaml:"seq"`
	Time     time.Time         `json:"time" yaml:"time"`
	Manifest string            `json:"manifest" yaml:"manifest"`
	Type     string            `json:"type" yaml:"type"`
	Message  string            `json:"message" yaml:"message"`
	Fields   map[string]string `json:"fields,omitempty" yaml:"fields,omitempty"`
}

// Filter selects events of one manifest.
type Filter struct {
	Manifest string
	// After returns only events with a greater Seq. A value greater than any
	// Seq handed out (a cursor from before a restart) starts from the oldest
	// event kept.
	After uint64
	// Types, if not empty, returns only events of these types.
	Types []string
	// Message, if not empty, returns only events with exactly this message.
	Message string
	// Limit, if positive, returns at most this many (the oldest that match).
	Limit int
}

func (f Filter) match(e Event) bool {
	return e.Seq > f.After &&
		(len(f.Types) == 0 || slices.Contains(f.Types, e.Type)) &&
		(f.Message == "" || e.Message == f.Message)
}

// Journal is safe for concurrent use. A nil *Journal records nothing.
type Journal struct {
	// Exists, if set, is asked (under the journal's lock) whether a manifest
	// still exists before its event is added. Together with Forget, called
	// after deleting a manifest, no event of a deleted manifest survives.
	Exists func(manifest string) bool

	mu    sync.Mutex
	seq   uint64
	limit int
	byID  map[string]*history
	// waiters holds, per manifest with a Wait in progress, a channel that
	// the next Add for that manifest (or Forget) closes and removes, so a
	// waiter wakes only for its own manifest.
	waiters map[string]chan struct{}
}

// history holds one manifest's events in two lists, each bounded by the
// journal's limit, so that a chatty syslog source cannot push the rarer
// milestones (DHCP, transfers, reports) out of the history.
type history struct {
	lists [2][]Event // [0] everything but syslog, [1] syslog
}

func listFor(typ string) int {
	if typ == TypeSyslog {
		return 1
	}
	return 0
}

// New returns a journal that keeps, per manifest, the last limit syslog
// messages and the last limit other events (DefaultLimit if limit <= 0).
func New(limit int) *Journal {
	if limit <= 0 {
		limit = DefaultLimit
	}
	return &Journal{limit: limit, byID: map[string]*history{}, waiters: map[string]chan struct{}{}}
}

// Add records e, setting its Seq and, if zero, its Time. Events without a
// manifest are dropped.
func (j *Journal) Add(e Event) {
	if j == nil || e.Manifest == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	h := j.byID[e.Manifest]
	// A manifest with a history exists: Forget, called after a delete, drops
	// the history. So the store is only asked once per manifest.
	if h == nil && j.Exists != nil && !j.Exists(e.Manifest) {
		return
	}
	j.seq++
	e.Seq = j.seq
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	// Copy, not just cut: a value sliced from a large string (such as a
	// request line) would otherwise keep all of it in memory.
	e.Message = clean(e.Message)
	if e.Fields != nil {
		fields := make(map[string]string, len(e.Fields))
		for k, v := range e.Fields {
			fields[clean(k)] = clean(v)
		}
		e.Fields = fields
	}
	if h == nil {
		h = &history{}
		j.byID[e.Manifest] = h
	}
	i := listFor(e.Type)
	list := append(h.lists[i], e)
	// Keep up to twice the limit and compact then, so that trimming costs
	// one copy per limit events rather than one per event. Reads only look
	// at the newest limit events.
	if len(list) >= 2*j.limit {
		list = slices.Clone(list[len(list)-j.limit:])
	}
	h.lists[i] = list
	j.wake(e.Manifest)
}

// Get returns the events that match f, oldest first, and the value to pass as
// Filter.After next time to get only newer events.
func (j *Journal) Get(f Filter) (list []Event, next uint64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.get(f)
}

func (j *Journal) wake(manifest string) {
	if ch, ok := j.waiters[manifest]; ok {
		close(ch)
		delete(j.waiters, manifest)
	}
}

func (j *Journal) get(f Filter) ([]Event, uint64) {
	if f.After > j.seq {
		f.After = 0
	}
	list := []Event{}
	for _, e := range j.kept(f.Manifest, f.After) {
		if f.match(e) {
			list = append(list, e)
			if f.Limit > 0 && len(list) == f.Limit {
				// Truncated: continue right after the last one returned.
				return list, e.Seq
			}
		}
	}
	// Nothing that matches is missing from list, so callers can skip ahead
	// to the newest event of any manifest.
	return list, j.seq
}

// kept returns the events with a Seq greater than after among the newest
// limit events of each of the manifest's lists, merged in Seq order.
func (j *Journal) kept(manifest string, after uint64) []Event {
	h := j.byID[manifest]
	if h == nil {
		return nil
	}
	a, b := j.newer(h.lists[0], after), j.newer(h.lists[1], after)
	if len(a) == 0 {
		return b
	} else if len(b) == 0 {
		return a
	}
	merged := make([]Event, 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		if a[0].Seq < b[0].Seq {
			merged, a = append(merged, a[0]), a[1:]
		} else {
			merged, b = append(merged, b[0]), b[1:]
		}
	}
	return append(append(merged, a...), b...)
}

// newer returns the part of list (sorted by Seq) within the newest limit
// events and with a Seq greater than after.
func (j *Journal) newer(list []Event, after uint64) []Event {
	if len(list) > j.limit {
		list = list[len(list)-j.limit:]
	}
	i, _ := slices.BinarySearchFunc(list, after, func(e Event, after uint64) int {
		return cmp.Compare(e.Seq, after+1)
	})
	return list[i:]
}

// Wait is Get, but when nothing matches yet it blocks until something does,
// ctx is done or the manifest is forgotten; in the last two cases it returns
// an empty list.
func (j *Journal) Wait(ctx context.Context, f Filter) (list []Event, next uint64) {
	j.mu.Lock()
	for {
		list, next = j.get(f)
		if len(list) > 0 {
			j.mu.Unlock()
			return list, next
		}
		// Everything up to next was checked. This also turns a stale cursor
		// into a current one once, instead of re-judging it at every wake-up.
		f.After = next
		notify, ok := j.waiters[f.Manifest]
		if !ok {
			notify = make(chan struct{})
			j.waiters[f.Manifest] = notify
		}
		j.mu.Unlock()
		select {
		case <-notify:
		case <-ctx.Done():
			return list, next
		}
		j.mu.Lock()
		// Add creates the history before it wakes waiters, so being woken
		// without one means Forget: the manifest is gone, stop waiting.
		if j.byID[f.Manifest] == nil {
			j.mu.Unlock()
			return []Event{}, next
		}
	}
}

// clean makes a stored copy of s: valid UTF-8 (each run of invalid bytes
// becomes U+FFFD, so YAML, JSON and text output agree), cut to at most
// MaxValueBytes without splitting a character, and not sharing memory with s,
// which may be a slice of something much larger such as a request line.
func clean(s string) string {
	if len(s) > MaxValueBytes {
		s = s[:runeCut(s, MaxValueBytes)] // before repairing, to keep that cheap
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) > MaxValueBytes {
		s = s[:runeCut(s, MaxValueBytes)]
	}
	return strings.Clone(s)
}

// runeCut returns n, or up to utf8.UTFMax-1 less so that s[:n] does not end
// inside a character (invalid bytes are never backed over further).
func runeCut(s string, n int) int {
	for i := 0; i < utf8.UTFMax-1 && n > 0 && !utf8.RuneStart(s[n]); i++ {
		n--
	}
	return n
}

// Seq returns the sequence number of the newest event of any manifest.
func (j *Journal) Seq() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.seq
}

// Forget drops the history of a manifest.
func (j *Journal) Forget(manifest string) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.byID, manifest)
	j.wake(manifest)
}
