// Package smtptest is an in-process SMTP relay for tests: it listens on a
// loopback port, speaks just enough SMTP for net/smtp, records the messages
// it accepted, and can be told to fail at a chosen step.
package smtptest

import (
	"bufio"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// Quit is what the server does when the client sends QUIT.
type Quit int

const (
	QuitOK      Quit = iota // 221
	Quit421                 // 421 service not available
	QuitDrop                // close the connection without a reply
	QuitNoReply             // read QUIT, then say nothing (client times out)
)

// Server is a fake relay. Set the fields before the first connection.
type Server struct {
	// RejectRcpt answers every RCPT TO with 550.
	RejectRcpt bool
	// RejectData answers the end of data with 554 (message not accepted).
	RejectData bool
	// NoDataReply reads the whole message and then never answers the end of
	// data: the client cannot know whether the relay took it.
	NoDataReply bool
	Quit        Quit

	Addr string

	ln       net.Listener
	mu       sync.Mutex
	accepted [][]byte
	quits    int
	wg       sync.WaitGroup
	conns    map[net.Conn]struct{}
}

// Start listens on 127.0.0.1 and closes everything when the test ends.
func Start(t testing.TB, s *Server) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln, s.Addr, s.conns = ln, ln.Addr().String(), map[net.Conn]struct{}{}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.Close)
	return s
}

func (s *Server) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// Accepted returns the messages the server answered 250 to at end of data.
func (s *Server) Accepted() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.accepted...)
}

// Quits counts the QUIT commands received.
func (s *Server) Quits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quits
}

func (s *Server) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.session(c)
		}()
	}
}

func (s *Server) session(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReader(c)
	say := func(line string) bool {
		_, err := c.Write([]byte(line + "\r\n"))
		return err == nil
	}
	if !say("220 smtptest ready") {
		return
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-smtptest")
			say("250 8BITMIME")
		case strings.HasPrefix(cmd, "HELO"):
			say("250 smtptest")
		case strings.HasPrefix(cmd, "MAIL FROM"):
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO"):
			if s.RejectRcpt {
				say("550 5.1.1 no such user")
			} else {
				say("250 ok")
			}
		case cmd == "DATA":
			say("354 go ahead")
			var msg []byte
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				msg = append(msg, l...)
			}
			switch {
			case s.NoDataReply:
				// Hold the connection open until the client gives up.
				_, _ = r.ReadString('\n')
				return
			case s.RejectData:
				say("554 5.7.1 message rejected")
			default:
				s.mu.Lock()
				s.accepted = append(s.accepted, msg)
				s.mu.Unlock()
				say("250 2.0.0 queued")
			}
		case cmd == "RSET" || cmd == "NOOP":
			say("250 ok")
		case cmd == "QUIT":
			s.mu.Lock()
			s.quits++
			s.mu.Unlock()
			switch s.Quit {
			case Quit421:
				say("421 4.4.2 closing")
				return
			case QuitDrop:
				return
			case QuitNoReply:
				_, _ = r.ReadString('\n')
				return
			default:
				say("221 bye")
				return
			}
		default:
			say("502 not implemented")
		}
	}
}
