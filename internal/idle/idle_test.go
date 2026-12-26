package idle

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

type blocking struct{ ctx context.Context }

func (b blocking) Read(p []byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestReaderCancelsBlockedRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewReader(blocking{ctx}, 50*time.Millisecond, cancel)
	defer r.Stop()
	done := make(chan error)
	go func() { _, err := r.Read(make([]byte, 1)); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked read returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked read not cancelled")
	}
}

func TestReaderTimeBetweenReadsNotCounted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewReader(strings.NewReader("abc"), 50*time.Millisecond, cancel)
	defer r.Stop()
	b := make([]byte, 1)
	for i := 0; i < 3; i++ {
		if _, err := r.Read(b); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond) // the consumer is slow
	}
	if ctx.Err() != nil {
		t.Fatal("cancelled while no Read was blocked")
	}
	if _, err := r.Read(b); err != io.EOF {
		t.Fatal(err)
	}
}
