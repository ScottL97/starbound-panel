package celestial

import (
	"bufio"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"
)

// Session is a long-lived query connection to the game server. One connection is
// kept open and reused for every system query, so the server does not see a
// constant stream of client connects/disconnects (which it announces in chat).
type Session struct {
	host string
	port int
	name string

	mu         sync.Mutex
	writeMu    sync.Mutex
	conn       net.Conn
	pending    map[[3]int32]chan []Body
	connecting bool
	closed     bool
	ready      chan struct{}
	lastErr    error
}

// NewSession creates a session. Nothing connects until the first Query.
func NewSession(host string, port int, name string) *Session {
	if name == "" {
		name = "PanelQuery"
	}
	return &Session{
		host:    host,
		port:    port,
		name:    name,
		pending: map[[3]int32]chan []Body{},
	}
}

// Close stops the session and its connection.
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	conn := s.conn
	s.conn = nil
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	s.failAll()
}

func (s *Session) failAll() {
	s.mu.Lock()
	pending := s.pending
	s.pending = map[[3]int32]chan []Body{}
	s.mu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- nil:
		default:
		}
	}
}

// Query asks for one system's bodies, retrying once on a dropped connection.
func (s *Session) Query(system [3]int32, timeout time.Duration) ([]Body, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		bodies, err := s.queryOnce(system, timeout)
		if err == nil {
			return bodies, nil
		}
		lastErr = err
		s.drop()
	}
	return nil, lastErr
}

func (s *Session) queryOnce(system [3]int32, timeout time.Duration) ([]Body, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}

	ch := make(chan []Body, 1)
	s.mu.Lock()
	if s.conn == nil {
		s.mu.Unlock()
		return nil, errors.New("not connected")
	}
	s.pending[system] = ch
	s.mu.Unlock()

	if err := s.send(packetCelestialRequest, requestPayload(system)); err != nil {
		s.mu.Lock()
		delete(s.pending, system)
		s.mu.Unlock()
		s.drop()
		return nil, err
	}

	select {
	case bodies := <-ch:
		if bodies == nil {
			return nil, errors.New("query failed")
		}
		return bodies, nil
	case <-time.After(timeout):
		s.mu.Lock()
		delete(s.pending, system)
		s.mu.Unlock()
		return nil, errors.New("query timed out")
	}
}

func (s *Session) ensure() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("closed")
	}
	if s.conn != nil {
		s.mu.Unlock()
		return nil
	}
	if s.connecting {
		s.mu.Unlock()
		for i := 0; i < 100; i++ {
			time.Sleep(100 * time.Millisecond)
			s.mu.Lock()
			ok := s.conn != nil || s.closed
			s.mu.Unlock()
			if ok {
				return nil
			}
		}
		return errors.New("connect timed out")
	}
	s.connecting = true
	s.mu.Unlock()

	err := s.connect()

	s.mu.Lock()
	s.connecting = false
	s.mu.Unlock()
	return err
}

func (s *Session) send(ptype byte, payload []byte) error {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	// A single writer keeps frame boundaries intact.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := conn.Write(frameBytes(ptype, payload))
	return err
}

// LastError exposes why the connection dropped, for diagnostics.
func (s *Session) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func (s *Session) drop() {
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	s.failAll()
}

func (s *Session) connect() error {
	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	br := bufio.NewReaderSize(conn, 64*1024)

	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()

	ready := make(chan struct{})
	s.mu.Lock()
	s.ready = ready
	s.mu.Unlock()

	if err := s.send(packetProtocolRequest, u32(protocolVersion)); err != nil {
		s.drop()
		return err
	}
	go s.readLoop(conn, br, ready)
	go s.keepalive(conn)

	// Wait until the server has accepted the login, so the first query is not
	// sent before the session exists.
	select {
	case <-ready:
		return nil
	case <-time.After(15 * time.Second):
		s.drop()
		return errors.New("handshake timed out")
	}
}

func (s *Session) readLoop(conn net.Conn, br *bufio.Reader, ready chan struct{}) {
	for {
		ptype, payload, err := readFrame(br)
		if err != nil {
			s.mu.Lock()
			current := s.conn == conn
			if current {
				s.lastErr = err
			}
			s.mu.Unlock()
			if current {
				s.drop()
			}
			return
		}
		switch ptype {
		case packetProtocolResponse:
			_ = s.send(packetClientConnect, connectPayload(s.name))
		case packetHandshakeChallenge:
			_ = s.send(packetHandshakeResponse, bytesPayload(nil))
		case packetConnectSuccess:
			select {
			case <-ready:
			default:
				close(ready)
			}
		case packetWorldStart:
			_ = s.send(packetWorldStartAck, []byte{0})
		case packetCelestialResponse:
			coord, body, ok := splitResponse(payload)
			if !ok {
				continue
			}
			s.mu.Lock()
			ch := s.pending[coord]
			delete(s.pending, coord)
			s.mu.Unlock()
			if ch != nil {
				ch <- ParseSystem(body)
			}
		}
	}
}

// keepalive sends a StepUpdate every 10s so the server does not time the client
// out while it sits idle between queries.
func (s *Session) keepalive(conn net.Conn) {
	start := time.Now()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for range t.C {
		s.mu.Lock()
		alive := s.conn == conn
		s.mu.Unlock()
		if !alive {
			return
		}
		ticks := uint64(time.Since(start).Seconds() * 60)
		_ = s.send(packetStepUpdate, vlq(ticks))
	}
}
