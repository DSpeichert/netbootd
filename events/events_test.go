package events

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"
)

func TestGetFiltersAndNext(t *testing.T) {
	j := New(0)
	j.Add(Event{Manifest: "a", Type: TypeDHCP, Message: "OFFER"})
	j.Add(Event{Manifest: "b", Type: TypeDHCP, Message: "OFFER"})
	j.Add(Event{Manifest: "a", Type: TypeHTTP, Message: "/x"})
	j.Add(Event{Manifest: "", Type: TypeHTTP, Message: "dropped"})
	j.Add(Event{Manifest: "a", Type: TypeReport, Message: "booted"})

	list, next := j.Get(Filter{Manifest: "a"})
	if len(list) != 3 || list[0].Seq != 1 || list[1].Seq != 3 || list[2].Seq != 4 || next != 4 {
		t.Fatalf("all of a: got %+v next %d", list, next)
	}
	if list[0].Time.IsZero() {
		t.Error("Time not set")
	}

	list, next = j.Get(Filter{Manifest: "a", After: 1})
	if len(list) != 2 || list[0].Seq != 3 || next != 4 {
		t.Errorf("after 1: got %+v next %d", list, next)
	}

	list, next = j.Get(Filter{Manifest: "a", Limit: 1})
	if len(list) != 1 || list[0].Seq != 1 || next != 1 {
		t.Errorf("limit 1: got %+v next %d", list, next)
	}

	list, _ = j.Get(Filter{Manifest: "a", Types: []string{TypeHTTP, TypeReport}})
	if len(list) != 2 || list[0].Type != TypeHTTP {
		t.Errorf("types: got %+v", list)
	}

	list, _ = j.Get(Filter{Manifest: "a", Message: "booted"})
	if len(list) != 1 || list[0].Type != TypeReport {
		t.Errorf("message: got %+v", list)
	}

	list, next = j.Get(Filter{Manifest: "nobody", After: 2})
	if list == nil || len(list) != 0 || next != 4 {
		t.Errorf("unknown manifest: got %#v next %d, want empty non-nil list and next 4", list, next)
	}
}

func TestLimitKeepsNewest(t *testing.T) {
	j := New(3)
	for i := 0; i < 5; i++ {
		j.Add(Event{Manifest: "a", Type: TypeSyslog})
	}
	list, _ := j.Get(Filter{Manifest: "a"})
	if len(list) != 3 || list[0].Seq != 3 || list[2].Seq != 5 {
		t.Errorf("got %+v", list)
	}
}

func TestForget(t *testing.T) {
	j := New(0)
	j.Add(Event{Manifest: "a"})
	j.Forget("a")
	if list, _ := j.Get(Filter{Manifest: "a"}); len(list) != 0 {
		t.Errorf("got %+v", list)
	}
}

func TestNilJournal(t *testing.T) {
	var j *Journal
	j.Add(Event{Manifest: "a"})
	j.Forget("a")
}

func TestWaitReturnsOnMatch(t *testing.T) {
	j := New(0)
	j.Add(Event{Manifest: "a", Type: TypeDHCP})
	_, start := j.Get(Filter{Manifest: "a"})

	done := make(chan []Event)
	go func() {
		list, _ := j.Wait(context.Background(), Filter{Manifest: "a", After: start, Types: []string{TypeReport}})
		done <- list
	}()

	waitFor(t, func() bool { _, ok := j.waiters["a"]; return ok }, j) // the goroutine got to Wait
	j.Add(Event{Manifest: "b", Type: TypeReport})                     // other manifest: keeps waiting
	j.Add(Event{Manifest: "a", Type: TypeHTTP})                       // other type: keeps waiting
	select {
	case list := <-done:
		t.Fatalf("returned early with %+v", list)
	case <-time.After(20 * time.Millisecond):
	}
	j.Add(Event{Manifest: "a", Type: TypeReport, Message: "booted"})
	select {
	case list := <-done:
		if len(list) != 1 || list[0].Message != "booted" {
			t.Errorf("got %+v", list)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not return")
	}
}

func TestWaitTimesOut(t *testing.T) {
	j := New(0)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	list, next := j.Wait(ctx, Filter{Manifest: "a"})
	if len(list) != 0 || next != 0 {
		t.Errorf("got %+v next %d", list, next)
	}
}

func TestConcurrentAddAndWait(t *testing.T) {
	j := New(10)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var after uint64
			for after < 400 {
				var list []Event
				list, after = j.Wait(context.Background(), Filter{Manifest: "a", After: after})
				_ = list
			}
		}()
	}
	for i := 0; i < 400; i++ {
		j.Add(Event{Manifest: "a"})
	}
	wg.Wait()
}

func TestLimitAcrossCompaction(t *testing.T) {
	j := New(3)
	for i := 1; i <= 20; i++ {
		j.Add(Event{Manifest: "a", Type: TypeSyslog})
		list, _ := j.Get(Filter{Manifest: "a"})
		want := min(i, 3)
		if len(list) != want || list[len(list)-1].Seq != uint64(i) || list[0].Seq != uint64(i-want+1) {
			t.Fatalf("after %d adds: got %+v", i, list)
		}
	}
}

func TestStaleCursorStartsOver(t *testing.T) {
	j := New(0) // e.g. a fresh process after a restart
	j.Add(Event{Manifest: "a", Type: TypeReport})
	list, next := j.Get(Filter{Manifest: "a", After: 5000})
	if len(list) != 1 || next != 1 {
		t.Errorf("got %+v next %d", list, next)
	}
	list, _ = j.Wait(context.Background(), Filter{Manifest: "a", After: 5000})
	if len(list) != 1 {
		t.Errorf("Wait: got %+v", list)
	}
}

func TestValuesTruncated(t *testing.T) {
	j := New(0)
	long := strings.Repeat("é", MaxValueBytes) // 2 bytes each
	j.Add(Event{Manifest: "a", Message: long, Fields: map[string]string{"k": long}})
	list, _ := j.Get(Filter{Manifest: "a"})
	m, v := list[0].Message, list[0].Fields["k"]
	if len(m) != MaxValueBytes || !utf8.ValidString(m) || v != m {
		t.Errorf("got message of %d bytes, valid %v", len(m), utf8.ValidString(m))
	}
}

func TestExistsCheckedOnAdd(t *testing.T) {
	j := New(0)
	alive := map[string]bool{"a": true}
	j.Exists = func(id string) bool { return alive[id] }
	j.Add(Event{Manifest: "a"})
	j.Add(Event{Manifest: "gone"})
	if list, _ := j.Get(Filter{Manifest: "gone"}); len(list) != 0 {
		t.Errorf("event for a missing manifest kept: %+v", list)
	}
	if list, next := j.Get(Filter{Manifest: "a"}); len(list) != 1 || next != 1 {
		t.Errorf("got %+v next %d; dropped events must not use a seq", list, next)
	}
}

func TestValuesCopied(t *testing.T) {
	// A short value sliced from a large string must not keep it alive.
	big := strings.Repeat("x", 1<<20)
	j := New(0)
	j.Add(Event{Manifest: "a", Message: big[:10], Fields: map[string]string{"path": big[:20]}})
	list, _ := j.Get(Filter{Manifest: "a"})
	if unsafe.StringData(list[0].Message) == unsafe.StringData(big) ||
		unsafe.StringData(list[0].Fields["path"]) == unsafe.StringData(big) {
		t.Error("stored values share memory with the caller's string")
	}
}

func TestValuesMadeValidUTF8(t *testing.T) {
	j := New(0)
	j.Add(Event{Manifest: "a", Message: "caf\xe9 ok"})
	j.Add(Event{Manifest: "a", Message: strings.Repeat("\x80", 3000)})
	j.Add(Event{Manifest: "a", Message: strings.Repeat("a", MaxValueBytes-1) + "€"}) // 3-byte char across the cut
	list, _ := j.Get(Filter{Manifest: "a"})
	if list[0].Message != "caf\uFFFD ok" {
		t.Errorf("latin-1: %q", list[0].Message)
	}
	if list[1].Message != "\uFFFD" {
		t.Errorf("invalid run: %q", list[1].Message)
	}
	if m := list[2].Message; m != strings.Repeat("a", MaxValueBytes-1) {
		t.Errorf("split character: got %d bytes, suffix %q", len(m), m[len(m)-4:])
	}
}

func TestSyslogDoesNotEvictOtherEvents(t *testing.T) {
	j := New(3)
	j.Add(Event{Manifest: "a", Type: TypeDHCP})
	j.Add(Event{Manifest: "a", Type: TypeReport, Message: "installed"})
	for i := 0; i < 10; i++ {
		j.Add(Event{Manifest: "a", Type: TypeSyslog})
	}
	j.Add(Event{Manifest: "a", Type: TypeHTTP})
	list, next := j.Get(Filter{Manifest: "a"})
	var types []string
	for _, e := range list {
		types = append(types, e.Type)
	}
	want := []string{TypeDHCP, TypeReport, TypeSyslog, TypeSyslog, TypeSyslog, TypeHTTP}
	if !slices.Equal(types, want) || next != 13 {
		t.Errorf("got %v next %d, want %v", types, next, want)
	}
	for i := 1; i < len(list); i++ {
		if list[i].Seq <= list[i-1].Seq {
			t.Fatalf("not in seq order: %+v", list)
		}
	}
}

func TestExistsAskedOncePerManifest(t *testing.T) {
	j := New(0)
	calls := 0
	j.Exists = func(string) bool { calls++; return true }
	for i := 0; i < 5; i++ {
		j.Add(Event{Manifest: "a"})
	}
	j.Forget("a") // as after a delete: the next event must ask again
	j.Add(Event{Manifest: "a"})
	if calls != 2 {
		t.Errorf("Exists called %d times, want 2", calls)
	}
}

func TestWaitIgnoresOtherManifests(t *testing.T) {
	j := New(0)
	j.Add(Event{Manifest: "a"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan []Event, 1)
	go func() {
		list, _ := j.Wait(ctx, Filter{Manifest: "a", After: 1})
		done <- list
	}()
	waitFor(t, func() bool { _, ok := j.waiters["a"]; return ok }, j) // the goroutine got to Wait
	for i := 0; i < 1000; i++ {
		j.Add(Event{Manifest: "b"})
	}
	j.mu.Lock()
	_, waiting := j.waiters["a"]
	_, other := j.waiters["b"]
	j.mu.Unlock()
	if !waiting || other {
		t.Errorf("waiters: a=%v b=%v", waiting, other)
	}
	j.Add(Event{Manifest: "a", Message: "mine"})
	select {
	case list := <-done:
		if len(list) != 1 || list[0].Message != "mine" {
			t.Errorf("got %+v", list)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not return")
	}
}

func BenchmarkGetNothingNew(b *testing.B) {
	j := New(0)
	for i := 0; i < 4000; i++ {
		typ := TypeHTTP
		if i%2 == 0 {
			typ = TypeSyslog
		}
		j.Add(Event{Manifest: "a", Type: typ})
	}
	after := j.Seq()
	b.ReportAllocs()
	for b.Loop() {
		j.Get(Filter{Manifest: "a", After: after})
	}
}

func TestWaitStaleCursorEqualToNewSeq(t *testing.T) {
	j := New(0)                                 // restarted: seq is small again
	j.Add(Event{Manifest: "a", Type: TypeHTTP}) // seq 1
	done := make(chan []Event, 1)
	go func() {
		list, _ := j.Wait(context.Background(), Filter{Manifest: "a", After: 3, Types: []string{TypeReport}})
		done <- list
	}()
	waitFor(t, func() bool { _, ok := j.waiters["a"]; return ok }, j)   // the goroutine got to Wait
	j.Add(Event{Manifest: "b"})                                         // seq 2
	j.Add(Event{Manifest: "a", Type: TypeReport, Message: "installed"}) // seq 3, equal to the stale cursor
	select {
	case list := <-done:
		if len(list) != 1 || list[0].Message != "installed" {
			t.Errorf("got %+v", list)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait missed the event")
	}
}

func TestWaitEndsWhenForgotten(t *testing.T) {
	j := New(0)
	j.Add(Event{Manifest: "a"})
	done := make(chan []Event, 1)
	go func() {
		list, _ := j.Wait(context.Background(), Filter{Manifest: "a", After: 1})
		done <- list
	}()
	waitFor(t, func() bool { _, ok := j.waiters["a"]; return ok }, j) // the goroutine got to Wait
	j.Forget("a")
	select {
	case list := <-done:
		if len(list) != 0 {
			t.Errorf("got %+v", list)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not end on Forget")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.waiters) != 0 {
		t.Errorf("waiters left: %v", j.waiters)
	}
}

// waitFor polls cond, under j's lock, until it holds or a second passed.
func waitFor(t *testing.T, cond func() bool, j *Journal) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		j.mu.Lock()
		ok := cond()
		j.mu.Unlock()
		if ok {
			return
		}
	}
	t.Fatal("condition not met within a second")
}
