package lifecycle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	handoffFileName       = "taildock.handoff"
	handoffNonceBytes     = 32
	maxHandoffFileBytes   = 4096
	maxHandoffLineBytes   = 256
	handoffServerDeadline = 5 * time.Second
	handoffClientTimeout  = 5 * time.Second
	maxConcurrentHandoffs = 8
)

type handoffRecord struct {
	Addr  string `json:"addr"`
	Nonce string `json:"nonce"`
}

type handoffServer struct {
	ln     net.Listener
	path   string
	nonce  string
	open   func() error
	openMu sync.Mutex
	sem    chan struct{}
	wg     sync.WaitGroup

	closeOnce sync.Once
	closeErr  error
}

// ServeHandoff binds a private loopback-only rendezvous listener and records
// its IPv4 127.0.0.1 address and random nonce in <dir>/taildock.handoff (0600).
// No dashboard URL or API token is written to disk or sent over the wire; on a
// verified request, the owning process invokes open itself.
func ServeHandoff(dir string, open func() error) (io.Closer, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("handoff directory is required")
	}
	if open == nil {
		return nil, errors.New("handoff open callback is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create handoff directory %s: %w", dir, err)
	}

	nonceBuf := make([]byte, handoffNonceBytes)
	if _, err := rand.Read(nonceBuf); err != nil {
		return nil, fmt.Errorf("generate handoff nonce: %w", err)
	}
	nonce := hex.EncodeToString(nonceBuf)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen handoff: %w", err)
	}

	addr, err := validateLoopbackTCPAddr(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("handoff listener address: %w", err)
	}

	rec := handoffRecord{
		Addr:  addr,
		Nonce: nonce,
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("marshal handoff record: %w", err)
	}
	payload = append(payload, '\n')

	handoffPath := filepath.Join(dir, handoffFileName)
	if err := writeFileAtomicallyPrivate(handoffPath, payload); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("write handoff record: %w", err)
	}

	s := &handoffServer{
		ln:    ln,
		path:  handoffPath,
		nonce: nonce,
		open:  open,
		sem:   make(chan struct{}, maxConcurrentHandoffs),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

func (s *handoffServer) acceptLoop() {
	defer s.wg.Done()
	var backoff time.Duration
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if backoff == 0 {
				backoff = 10 * time.Millisecond
			} else {
				backoff = min(backoff*2, 250*time.Millisecond)
			}
			time.Sleep(backoff)
			continue
		}
		backoff = 0

		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func(c net.Conn) {
				defer func() {
					<-s.sem
					s.wg.Done()
				}()
				s.handleConn(c)
			}(conn)
		default:
			_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			_, _ = io.WriteString(conn, "err busy\n")
			_ = conn.Close()
		}
	}
}

func (s *handoffServer) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(handoffServerDeadline))

	line, err := readBoundedLine(conn, maxHandoffLineBytes)
	if err != nil {
		_, _ = io.WriteString(conn, "err invalid\n")
		return
	}

	candidate, ok := strings.CutPrefix(line, "open ")
	if !ok || subtle.ConstantTimeCompare([]byte(candidate), []byte(s.nonce)) != 1 {
		_, _ = io.WriteString(conn, "err unauthorized\n")
		return
	}

	s.openMu.Lock()
	openErr := s.open()
	s.openMu.Unlock()

	if openErr != nil {
		// Never leak internal details, dashboard URLs, or tokens over the socket.
		_, _ = io.WriteString(conn, "err open failed\n")
		return
	}
	_, _ = io.WriteString(conn, "ok\n")
}

// Close stops accepting handoff requests, drains active handlers, and removes
// the rendezvous file if it still belongs to this server.
func (s *handoffServer) Close() error {
	s.closeOnce.Do(func() {
		closeErr := s.ln.Close()
		if errors.Is(closeErr, net.ErrClosed) {
			closeErr = nil
		}
		s.wg.Wait()

		// Remove the rendezvous file only if it still matches our nonce.
		if rec, err := readHandoffRecord(s.path); err == nil &&
			subtle.ConstantTimeCompare([]byte(rec.Nonce), []byte(s.nonce)) == 1 {
			if rmErr := os.Remove(s.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && closeErr == nil {
				closeErr = rmErr
			}
		}
		s.closeErr = closeErr
	})
	return s.closeErr
}

// RequestHandoff reads the private rendezvous file in dir, verifies it points
// strictly to IPv4 127.0.0.1, authenticates with its nonce, and asks the
// running owner to open its own dashboard within a bounded deadline.
func RequestHandoff(ctx context.Context, dir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return errors.New("handoff directory is required")
	}

	reqCtx, cancel := context.WithTimeout(ctx, handoffClientTimeout)
	defer cancel()

	handoffPath := filepath.Join(dir, handoffFileName)
	rec, err := readHandoffRecord(handoffPath)
	if err != nil {
		return fmt.Errorf("read handoff record: %w", err)
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(reqCtx, "tcp4", rec.Addr)
	if err != nil {
		return fmt.Errorf("connect handoff server: %w", err)
	}
	defer conn.Close()

	if deadline, ok := reqCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	// Ensure context cancellation unblocks an in-flight read/write promptly.
	stop := context.AfterFunc(reqCtx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	if _, err := io.WriteString(conn, "open "+rec.Nonce+"\n"); err != nil {
		if ctxErr := reqCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("send handoff request: %w", err)
	}

	reply, err := readBoundedLine(conn, maxHandoffLineBytes)
	if err != nil {
		if ctxErr := reqCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("read handoff response: %w", err)
	}
	if reply != "ok" {
		return fmt.Errorf("handoff rejected: %s", reply)
	}
	return nil
}

func readHandoffRecord(path string) (handoffRecord, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return handoffRecord{}, err
	}
	if !info.Mode().IsRegular() {
		return handoffRecord{}, errors.New("handoff file is not a regular file")
	}

	f, err := os.Open(path)
	if err != nil {
		return handoffRecord{}, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxHandoffFileBytes+1))
	if err != nil {
		return handoffRecord{}, err
	}
	if len(data) > maxHandoffFileBytes {
		return handoffRecord{}, errors.New("handoff file exceeds size limit")
	}

	var rec handoffRecord
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return handoffRecord{}, fmt.Errorf("parse handoff record: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return handoffRecord{}, errors.New("unexpected trailing data in handoff record")
	}

	addr, err := validateLoopbackTCPAddr(rec.Addr)
	if err != nil {
		return handoffRecord{}, err
	}
	if err := validateHandoffNonce(rec.Nonce); err != nil {
		return handoffRecord{}, err
	}
	rec.Addr = addr
	return rec, nil
}

func validateLoopbackTCPAddr(raw string) (string, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid handoff address: %w", err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() || ip != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return "", errors.New("handoff address must be IPv4 127.0.0.1")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return "", errors.New("handoff port must be between 1 and 65535")
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

func validateHandoffNonce(nonce string) error {
	if len(nonce) < 32 || len(nonce) > 128 {
		return errors.New("invalid handoff nonce length")
	}
	for i := 0; i < len(nonce); i++ {
		c := nonce[i]
		if c <= 0x20 || c >= 0x7f {
			return errors.New("invalid handoff nonce characters")
		}
	}
	return nil
}

func readBoundedLine(r io.Reader, limit int64) (string, error) {
	br := bufio.NewReaderSize(io.LimitReader(r, limit+1), int(limit+1))
	line, err := br.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) > 0 && int64(len(line)) <= limit {
			return strings.TrimRight(line, "\r\n"), nil
		}
		return "", err
	}
	if int64(len(line)) > limit {
		return "", errors.New("line exceeds limit")
	}
	return strings.TrimRight(line, "\r\n"), nil
}
