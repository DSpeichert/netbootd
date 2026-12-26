package httpd

import (
	"net"
	"sync"
)

// limits caps open connections, in total and per client IP. A connection over
// a cap is closed as soon as it is accepted (instead of waiting in Accept as
// with netutil.LimitListener, which would let one client hold the queue).
type limits struct {
	total, perIP int
	// refused, if set, is told of a connection closed for being over a cap.
	refused func(ip string)

	mu   sync.Mutex
	open int
	byIP map[string]int
}

func (l *limits) listener(inner net.Listener) net.Listener {
	return &limitListener{Listener: inner, l: l}
}

func (l *limits) acquire(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byIP == nil {
		l.byIP = map[string]int{}
	}
	if (l.total > 0 && l.open >= l.total) || (l.perIP > 0 && l.byIP[ip] >= l.perIP) {
		return false
	}
	l.open++
	l.byIP[ip]++
	return true
}

func (l *limits) release(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open--
	if l.byIP[ip]--; l.byIP[ip] <= 0 {
		delete(l.byIP, ip)
	}
}

type limitListener struct {
	net.Listener
	l *limits
}

func (ll *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := ll.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := c.RemoteAddr().String()
		if host, _, err := net.SplitHostPort(ip); err == nil {
			ip = host
		}
		if !ll.l.acquire(ip) {
			c.Close()
			if ll.l.refused != nil {
				ll.l.refused(ip)
			}
			continue
		}
		return &limitConn{Conn: c, release: func() { ll.l.release(ip) }}, nil
	}
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

// CloseWrite keeps net/http's lingering close (half-close, then drain) after
// an error response.
func (c *limitConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
