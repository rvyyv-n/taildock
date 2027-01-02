package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/rvyyv-n/taildock/internal/config"
	"github.com/rvyyv-n/taildock/internal/manager"
)

const (
	// MaxRequestBodyBytes bounds all JSON API request payloads.
	MaxRequestBodyBytes = 64 * 1024

	// DefaultShutdownTimeout bounds graceful control server shutdown.
	DefaultShutdownTimeout = 3 * time.Second

	tokenRandomBytes = 32

	apiCSP    = "default-src 'none'; frame-ancestors 'none'"
	staticCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'"
)

// Options configures the hardened localhost control API server.
type Options struct {
	Manager         *manager.Manager
	ListenAddr      string // exact bound "127.0.0.1:<port>" (nonzero port)
	Token           string // optional; crypto-random per-session token generated if empty
	StaticFS        fs.FS  // optional static asset FS (used in Pass 6)
	ShutdownTimeout time.Duration
}

// Server serves the hardened localhost control API and optional static UI assets.
type Server struct {
	mgr             *manager.Manager
	listenAddr      string
	expectedHost    string
	expectedOrigin  string
	token           string
	staticFS        fs.FS
	shutdownTimeout time.Duration
	httpSrv         *http.Server
}

type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// GenerateToken returns a cryptographically random URL-safe per-session token
// with 256 bits of entropy.
func GenerateToken() (string, error) {
	buf := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// NewServer constructs a hardened control API Server bound to an exact IPv4
// 127.0.0.1:<port> address.
func NewServer(opts Options) (*Server, error) {
	if opts.Manager == nil {
		return nil, errors.New("api server requires a non-nil manager")
	}

	host, portStr, err := net.SplitHostPort(strings.TrimSpace(opts.ListenAddr))
	if err != nil {
		return nil, fmt.Errorf("invalid api listen address %q: %w", opts.ListenAddr, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() || ip != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return nil, fmt.Errorf("api listen address %q must use IPv4 127.0.0.1", opts.ListenAddr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("api listen address %q must specify a resolved nonzero port", opts.ListenAddr)
	}

	token := opts.Token
	if token == "" {
		token, err = GenerateToken()
		if err != nil {
			return nil, err
		}
	}

	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}

	expectedHost := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	s := &Server{
		mgr:             opts.Manager,
		listenAddr:      expectedHost,
		expectedHost:    expectedHost,
		expectedOrigin:  "http://" + expectedHost,
		token:           token,
		staticFS:        opts.StaticFS,
		shutdownTimeout: shutdownTimeout,
	}

	s.httpSrv = &http.Server{
		Addr:              expectedHost,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}

	return s, nil
}

// Token returns the per-session bearer token.
func (s *Server) Token() string { return s.token }

// ListenAddr returns the exact 127.0.0.1:<port> address the server expects.
func (s *Server) ListenAddr() string { return s.listenAddr }

// DashboardURL returns the localhost URL delivering the session token strictly
// via the URL fragment so it is never sent in HTTP requests or Referer headers.
func (s *Server) DashboardURL() string {
	return fmt.Sprintf("http://%s/#token=%s", s.expectedHost, s.token)
}

// Serve serves HTTP requests on an already-bound IPv4 127.0.0.1 listener.
func (s *Server) Serve(ln net.Listener) error {
	if err := config.VerifyIPv4LoopbackBind(ln, "-ui", s.listenAddr); err != nil {
		return err
	}
	return s.httpSrv.Serve(ln)
}

// Shutdown gracefully stops the control API HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), s.shutdownTimeout)
		defer cancel()
	}
	if err := s.httpSrv.Shutdown(ctx); err != nil {
		_ = s.httpSrv.Close()
		return err
	}
	return nil
}

// Handler returns the hardened http.Handler enforcing exact Host/Origin checks,
// per-session Bearer authentication, strict methods, bounded JSON, and security
// headers across all routes.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setBaseSecurityHeaders(w)

		// Guard 1: Exact Host including port on ALL routes (DNS-rebinding defense).
		if r.Host != s.expectedHost {
			w.Header().Set("Content-Security-Policy", apiCSP)
			writeError(w, http.StatusForbidden, "forbidden_host", "forbidden host")
			return
		}

		// Guard 2: Reject any foreign, null, or duplicate Origin on ALL routes (CSRF defense).
		origins := r.Header.Values("Origin")
		if len(origins) > 1 {
			w.Header().Set("Content-Security-Policy", apiCSP)
			writeError(w, http.StatusForbidden, "forbidden_origin", "ambiguous origin")
			return
		}
		if len(origins) == 1 && origins[0] != s.expectedOrigin {
			w.Header().Set("Content-Security-Policy", apiCSP)
			writeError(w, http.StatusForbidden, "forbidden_origin", "forbidden origin")
			return
		}

		// PAC readers cannot authenticate. Only the active, credential-free
		// script is public, never the API or the dashboard URL.
		if r.URL.EscapedPath() == "/proxy.pac" && r.URL.RawQuery == "" {
			w.Header().Set("Content-Security-Policy", apiCSP)
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				writeMethodNotAllowed(w, "GET, HEAD")
				return
			}
			script := s.mgr.PACScript()
			if script == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
			w.Header().Set("Content-Length", strconv.Itoa(len(script)))
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, script)
			}
			return
		}
		rawPath := r.URL.Path
		cleanPath := path.Clean(rawPath)
		isAPI := rawPath == "/api" || strings.HasPrefix(rawPath, "/api/") ||
			cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/")

		if isAPI {
			w.Header().Set("Content-Security-Policy", apiCSP)
			if !s.checkBearerAuth(r) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="taildock"`)
				writeError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
				return
			}
			// Reject non-canonical API paths (e.g. //api/v1/status or /x/../api/v1/status).
			if rawPath != cleanPath {
				writeError(w, http.StatusNotFound, "not_found", "not found")
				return
			}
			s.serveAPI(w, r, cleanPath)
			return
		}

		w.Header().Set("Content-Security-Policy", staticCSP)
		s.serveStatic(w, r)
	})
}

func (s *Server) checkBearerAuth(r *http.Request) bool {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(vals[0], prefix) {
		return false
	}
	candidate := vals[0][len(prefix):]
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request, cleanPath string) {
	switch cleanPath {
	case "/api/v1/status":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleStatus(w, r)

	case "/api/v1/peers":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handlePeers(w, r)

	case "/api/v1/peers/ping":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handlePing(w, r)

	case "/api/v1/pac":
		if r.Method != http.MethodPut {
			writeMethodNotAllowed(w, http.MethodPut)
			return
		}
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeJSONBody(w, r, &req, false) {
			return
		}
		if req.Enabled == nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "enabled is required")
			return
		}
		if err := s.mgr.SetPAC(*req.Enabled); err != nil {
			writeManagerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, req)

	case "/api/v1/exit-node":
		if r.Method != http.MethodPut {
			writeMethodNotAllowed(w, http.MethodPut)
			return
		}
		s.handleSetExitNode(w, r)

	case "/api/v1/tunnels":
		switch r.Method {
		case http.MethodGet:
			s.handleListTunnels(w, r)
		case http.MethodPost:
			s.handleCreateTunnel(w, r)
		default:
			writeMethodNotAllowed(w, http.MethodGet+", "+http.MethodPost)
		}

	case "/api/v1/events":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleEvents(w, r)

	case "/api/v1/profiles":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleListProfiles(w, r)

	case "/api/v1/profiles/save":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleSaveProfile(w, r)

	default:
		if strings.HasPrefix(cleanPath, "/api/v1/tunnels/") {
			s.routeTunnelItem(w, r, strings.TrimPrefix(cleanPath, "/api/v1/tunnels/"))
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "not found")
	}
}

func (s *Server) routeTunnelItem(w http.ResponseWriter, r *http.Request, tail string) {
	parts := strings.Split(tail, "/")
	if len(parts) == 1 && parts[0] != "" {
		id := parts[0]
		switch r.Method {
		case http.MethodGet:
			s.handleGetTunnel(w, id)
		case http.MethodPut:
			s.handleUpdateTunnel(w, r, id)
		case http.MethodDelete:
			s.handleDeleteTunnel(w, id)
		default:
			writeMethodNotAllowed(w, http.MethodGet+", "+http.MethodPut+", "+http.MethodDelete)
		}
		return
	}

	if len(parts) == 2 && parts[0] != "" {
		id, action := parts[0], parts[1]
		switch action {
		case "start":
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleStartTunnel(w, r, id)
			return
		case "stop":
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleStopTunnel(w, r, id)
			return
		}
	}

	writeError(w, http.StatusNotFound, "not_found", "not found")
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	snap := s.mgr.Status(r.Context())
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	peers, err := s.mgr.Peers(r.Context())
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Peers []manager.PeerSnapshot `json:"peers"`
	}{Peers: peers})
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	var req manager.PingRequest
	if !decodeJSONBody(w, r, &req, false) {
		return
	}
	res, err := s.mgr.Ping(r.Context(), req)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSetExitNode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Target string `json:"target"`
	}
	if !decodeJSONBody(w, r, &req, false) {
		return
	}
	res, err := s.mgr.SetExitNode(r.Context(), req.Target)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListTunnels(w http.ResponseWriter, _ *http.Request) {
	tunnels := s.mgr.ListRules()
	if tunnels == nil {
		tunnels = []manager.RuleSnapshot{}
	}
	writeJSON(w, http.StatusOK, struct {
		Tunnels []manager.RuleSnapshot `json:"tunnels"`
	}{Tunnels: tunnels})
}

func (s *Server) handleGetTunnel(w http.ResponseWriter, id string) {
	rule, err := s.mgr.GetRule(id)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleCreateTunnel(w http.ResponseWriter, r *http.Request) {
	var spec manager.RuleSpec
	if !decodeJSONBody(w, r, &spec, false) {
		return
	}
	rule, err := s.mgr.AddRule(spec)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rule)
}

func (s *Server) handleUpdateTunnel(w http.ResponseWriter, r *http.Request, id string) {
	var spec manager.RuleSpec
	if !decodeJSONBody(w, r, &spec, false) {
		return
	}
	rule, err := s.mgr.UpdateRule(id, spec)
	if err != nil {
		if errors.Is(err, manager.ErrRestoreFailed) {
			writeJSON(w, http.StatusInternalServerError, struct {
				Error  string               `json:"error"`
				Code   string               `json:"code"`
				Tunnel manager.RuleSnapshot `json:"tunnel"`
			}{
				Error:  err.Error(),
				Code:   "restore_failed",
				Tunnel: rule,
			})
			return
		}
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleDeleteTunnel(w http.ResponseWriter, id string) {
	if err := s.mgr.DeleteRule(id); err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Deleted bool   `json:"deleted"`
		ID      string `json:"id"`
	}{Deleted: true, ID: id})
}

func (s *Server) handleStartTunnel(w http.ResponseWriter, r *http.Request, id string) {
	if !rejectUnexpectedBody(w, r) {
		return
	}
	rule, err := s.mgr.StartRule(id)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleStopTunnel(w http.ResponseWriter, r *http.Request, id string) {
	if !rejectUnexpectedBody(w, r) {
		return
	}
	rule, err := s.mgr.StopRule(id)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter manager.EventFilter

	if afterStr := strings.TrimSpace(q.Get("after")); afterStr != "" {
		v, err := strconv.ParseUint(afterStr, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid 'after' query parameter")
			return
		}
		filter.After = v
	}
	if limitStr := strings.TrimSpace(q.Get("limit")); limitStr != "" {
		v, err := strconv.Atoi(limitStr)
		if err != nil || v <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid 'limit' query parameter")
			return
		}
		filter.Limit = v
	}
	filter.TunnelID = strings.TrimSpace(q.Get("tunnel_id"))
	filter.Level = strings.TrimSpace(q.Get("level"))
	if filter.Level != "" {
		switch strings.ToLower(filter.Level) {
		case "info", "warn", "error":
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid 'level' query parameter (expected info, warn, or error)")
			return
		}
	}

	writeJSON(w, http.StatusOK, s.mgr.Events(filter))
}

func (s *Server) handleListProfiles(w http.ResponseWriter, _ *http.Request) {
	res, err := s.mgr.ListProfiles()
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSaveProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Profile string `json:"profile"`
	}
	if !decodeJSONBody(w, r, &req, true) {
		return
	}
	res, err := s.mgr.SaveProfile(req.Profile)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusMethodNotAllowed)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, "method not allowed\n")
		}
		return
	}

	if strings.Contains(r.URL.Path, "..") || strings.Contains(r.URL.Path, `\`) {
		http.NotFound(w, r)
		return
	}

	if s.staticFS == nil {
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, "taildock control API is running (dashboard UI not bundled in this build)\n")
			}
			return
		}
		http.NotFound(w, r)
		return
	}

	rel := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	f, err := s.staticFS.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "failed to read asset", http.StatusInternalServerError)
		return
	}
	if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeContent(w, r, info.Name(), time.Time{}, bytes.NewReader(data))
}

func setBaseSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	data, _ := json.Marshal(apiError{Error: msg, Code: code})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func writeManagerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, manager.ErrNotReady):
		writeError(w, http.StatusServiceUnavailable, "not_ready", err.Error())
	case errors.Is(err, manager.ErrShuttingDown):
		writeError(w, http.StatusServiceUnavailable, "shutting_down", err.Error())
	case errors.Is(err, manager.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, manager.ErrValidation):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, manager.ErrProfileSaveDisabled):
		writeError(w, http.StatusBadRequest, "profile_save_disabled", err.Error())
	case errors.Is(err, manager.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timed out"):
		writeError(w, http.StatusGatewayTimeout, "timeout", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) bool {
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is required")
		return false
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return false
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return true
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is required")
		return false
	}

	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "invalid_request", "Content-Type must be application/json")
			return false
		}
	} else {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request", "Content-Type must be application/json")
		return false
	}

	if trimmed[0] != '{' {
		writeError(w, http.StatusBadRequest, "invalid_request", "expected JSON object")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", sanitizeJSONDecodeError(err))
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "unexpected trailing JSON data")
		return false
	}
	return true
}

func rejectUnexpectedBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil {
		return true
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return false
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "endpoint does not accept a request body")
		return false
	}
	return true
}

func sanitizeJSONDecodeError(err error) string {
	if err == nil {
		return "invalid JSON payload"
	}
	msg := err.Error()
	if strings.HasPrefix(msg, "json: unknown field ") {
		return msg
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return fmt.Sprintf("invalid type for field %q", typeErr.Field)
	}
	return "invalid JSON payload"
}
