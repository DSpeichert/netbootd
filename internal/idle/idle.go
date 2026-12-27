// Package idle bounds how long a read from an upstream may block.
package idle

import (
	"context"
	"io"
	"time"
)

// Reader calls cancel (ending the upstream request) when one Read blocks for
// longer than its timeout. Only time spent inside Read counts: an upstream
// that is slow but keeps sending, or a consumer that takes its time between
// reads (a TFTP client's ACKs), is not cut off.
type Reader struct {
	r     io.Reader
	d     time.Duration
	timer *time.Timer
}

// NewReader wraps r; call Stop when done with it.
func NewReader(r io.Reader, d time.Duration, cancel context.CancelFunc) *Reader {
	t := time.AfterFunc(d, cancel)
	t.Stop()
	return &Reader{r: r, d: d, timer: t}
}

func (r *Reader) Read(p []byte) (int, error) {
	r.timer.Reset(r.d)
	n, err := r.r.Read(p)
	r.timer.Stop()
	return n, err
}

// Stop disarms the timer.
func (r *Reader) Stop() { r.timer.Stop() }

// ReadCloser is a Reader over an io.ReadCloser.
type ReadCloser struct {
	*Reader
	c io.Closer
}

// NewReadCloser wraps rc like NewReader; Close stops the timer and closes rc.
func NewReadCloser(rc io.ReadCloser, d time.Duration, cancel context.CancelFunc) ReadCloser {
	return ReadCloser{NewReader(rc, d, cancel), rc}
}

func (r ReadCloser) Close() error {
	r.Stop()
	return r.c.Close()
}
