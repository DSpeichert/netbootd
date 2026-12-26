package syslogd

import (
	"bufio"
	"bytes"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/internal/ratelog"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gopkg.in/mcuadros/go-syslog.v2/format"
)

var defaultAddr = "0.0.0.0:514"

const (
	// maxMessage bounds one syslog message (a UDP datagram can't be larger).
	maxMessage = 64 * 1024
	// DefaultMaxConns bounds concurrent TCP connections, and
	// DefaultMaxConnsPerIP those
	// from one address, so that no peer can hold every file descriptor.
	DefaultMaxConns      = 256
	DefaultMaxConnsPerIP = 8
	// idleTimeout closes a TCP connection that has sent nothing for this
	// long. Long, as a forwarding syslog daemon may lose the first message
	// it writes to a connection the server has closed; the connection caps
	// are what keep idle connections from piling up.
	idleTimeout = time.Hour
)

// Server receives syslog over UDP and TCP. It frames and reads messages itself
// and only uses go-syslog's parsers, behind a recover: go-syslog's own server
// runs them, and its framing, in goroutines where a panic on one malformed
// message (`<1>`, `-2 x`) takes the whole process down, and its TCP side has no
// idle timeout, no connection limit and spins on Accept errors.
type Server struct {
	logger zerolog.Logger
	store  store.Store

	udp []net.PacketConn
	tcp []net.Listener

	mu    sync.Mutex
	conns map[string]int // open TCP connections by peer IP
	total int

	maxTotal, maxPerIP int

	// Events, if set, records messages from known machines.
	Events *events.Journal
	// Metrics, if set, counts what the server does.
	Metrics *metrics.Metrics

	refusedLog ratelog.Limiter

	// for tests
	idleTimeout time.Duration
}

func NewServer(store store.Store) (server *Server, err error) {
	return &Server{
		logger:      log.With().Str("service", "syslog").Logger(),
		store:       store,
		conns:       map[string]int{},
		idleTimeout: idleTimeout,
		maxTotal:    DefaultMaxConns,
		maxPerIP:    DefaultMaxConnsPerIP,
		refusedLog:  ratelog.Limiter{Interval: 10 * time.Second},
	}, nil
}

func (server *Server) ListenUDP(addr string) error {
	if addr == "" {
		addr = defaultAddr
	}
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	server.udp = append(server.udp, conn)
	return nil
}

func (server *Server) ListenTCP(addr string) error {
	if addr == "" {
		addr = defaultAddr
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	server.tcp = append(server.tcp, l)
	return nil
}

// Serve handles messages on every listener until they are closed.
func (server *Server) Serve() error {
	var wg sync.WaitGroup
	for _, c := range server.udp {
		wg.Add(1)
		go func(c net.PacketConn) {
			defer wg.Done()
			server.serveUDP(c)
		}(c)
	}
	for _, l := range server.tcp {
		wg.Add(1)
		go func(l net.Listener) {
			defer wg.Done()
			server.serveTCP(l)
		}(l)
	}
	wg.Wait()
	return nil
}

// Close closes every listener; Serve returns once their loops end.
func (server *Server) Close() error {
	var errs []error
	for _, c := range server.udp {
		errs = append(errs, c.Close())
	}
	for _, l := range server.tcp {
		errs = append(errs, l.Close())
	}
	return errors.Join(errs...)
}

func (server *Server) serveUDP(conn net.PacketConn) {
	buf := make([]byte, maxMessage)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		// Ignore trailing control characters and NULs.
		for n > 0 && buf[n-1] < 32 {
			n--
		}
		if n == 0 {
			continue
		}
		// A datagram is one message; it may still carry an RFC 6587 octet
		// count, or several lines of which the first is the message.
		_, msg, err := splitFrame(buf[:n], true)
		if err != nil || len(msg) == 0 {
			continue
		}
		server.handle(msg, addr.String())
	}
}

func (server *Server) serveTCP(l net.Listener) {
	var delay time.Duration
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Out of file descriptors, say: back off as net/http does
			// instead of spinning.
			if delay == 0 {
				delay = 5 * time.Millisecond
			} else if delay *= 2; delay > time.Second {
				delay = time.Second
			}
			server.logger.Warn().Err(err).Dur("retry", delay).Msg("accept failed")
			time.Sleep(delay)
			continue
		}
		delay = 0
		ip := peerIP(conn.RemoteAddr())
		if !server.acquire(ip) {
			conn.Close()
			if ok, more := server.refusedLog.Allow(); ok {
				server.logger.Warn().Str("client", ip).Int("more_refused", more).
					Msg("TCP connection refused: too many open connections")
			}
			continue
		}
		go func() {
			defer server.release(ip)
			server.serveConn(conn)
		}()
	}
}

func (server *Server) acquire(ip string) bool {
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.total >= server.maxTotal || server.conns[ip] >= server.maxPerIP {
		return false
	}
	server.total++
	server.conns[ip]++
	return true
}

func (server *Server) release(ip string) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.total--
	if server.conns[ip]--; server.conns[ip] <= 0 {
		delete(server.conns, ip)
	}
}

func (server *Server) serveConn(conn net.Conn) {
	defer conn.Close()
	client := conn.RemoteAddr().String()
	scanner := bufio.NewScanner(conn)
	// Room for a maxMessage message and its octet count.
	scanner.Buffer(make([]byte, 4096), maxMessage+16)
	scanner.Split(splitFrame)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(server.idleTimeout))
		if !scanner.Scan() {
			// EOF, idle timeout, a bad frame or one over maxMessage: the
			// connection ends.
			return
		}
		if msg := scanner.Bytes(); len(msg) > 0 {
			server.handle(msg, client)
		}
	}
}

var errBadFrame = errors.New("invalid RFC 6587 octet count")

// splitFrame is a bufio.SplitFunc for syslog over a stream: RFC 6587 octet
// counting ("<len> <msg>") when a frame starts with digits and a space, else
// one message per line (non-transparent framing). It rejects a count that is
// not in 1..maxMessage, which go-syslog's splitter turns into a slice panic.
func splitFrame(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if sp := bytes.IndexByte(data, ' '); sp > 0 && isDigits(data[:sp]) {
		if sp > len(strconv.Itoa(maxMessage)) {
			return 0, nil, errBadFrame
		}
		n, err := strconv.Atoi(string(data[:sp]))
		if err != nil || n < 1 || n > maxMessage {
			return 0, nil, errBadFrame
		}
		end := sp + 1 + n
		if len(data) >= end {
			return end, data[sp+1 : end], nil
		}
		if atEOF {
			// A datagram, or a stream's last frame, shorter than its
			// count: take what there is.
			return len(data), data[sp+1:], nil
		}
		return 0, nil, nil // need more
	}
	return bufio.ScanLines(data, atEOF)
}

func isDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(b) > 0
}

var parsers = &format.Automatic{}

// parse runs go-syslog's parser for whichever format line is in. The parsers
// panic on some malformed input ("<1>"); then the line is kept as the message.
func parse(line []byte, client string) (parts format.LogParts) {
	defer func() {
		if r := recover(); r != nil {
			parts = format.LogParts{"content": string(line)}
		}
		if parts == nil {
			parts = format.LogParts{}
		}
		parts["client"] = client
		if h, _ := parts["hostname"].(string); h == "" {
			if host, _, err := net.SplitHostPort(client); err == nil {
				parts["hostname"] = host
			} else {
				parts["hostname"] = client
			}
		}
	}()
	p := parsers.GetParser(line)
	_ = p.Parse() // a partial parse still has what it found
	return p.Dump()
}

func (server *Server) handle(line []byte, client string) {
	server.syslogHandleLog(parse(line, client))
}

func peerIP(addr net.Addr) string {
	s := addr.String()
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	return strings.TrimSpace(s)
}

// SetLimits sets the caps on TCP connections, in total and per client IP
// (values below 1 keep the current ones). Call it before Serve.
func (server *Server) SetLimits(total, perIP int) {
	if total > 0 {
		server.maxTotal = total
	}
	if perIP > 0 {
		server.maxPerIP = perIP
	}
}
