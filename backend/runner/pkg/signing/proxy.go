package signing

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ebs-runner/pkg/gateway"
)

const (
	ContainerDir   = "/run/ebs-signing"
	maxRequestSize = 512<<20 + 64<<10 + 1<<20 // File, metadata and multipart framing.
	requestTimeout = 11 * time.Minute
)

//go:embed client.py
var clientScript []byte

// Manager shares credentials and transport across independently bound Job proxies.
type Manager struct {
	tokens gateway.TokenSource
	http   *http.Client
}

type Session struct {
	Dir      string
	manager  *Manager
	target   string
	cancel   context.CancelFunc
	server   *http.Server
	served   chan struct{}
	once     sync.Once
	mu       sync.Mutex
	closing  bool
	active   sync.WaitGroup
	closeErr error
}

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable *bool  `json:"retryable,omitempty"`
}

func New(tokens gateway.TokenSource, client *http.Client) *Manager {
	var transport http.RoundTripper = http.DefaultTransport
	if client != nil && client.Transport != nil {
		transport = client.Transport
	}
	// Preserve the Artifact Manager TLS policy without changing the upload transport.
	if configured, ok := transport.(*http.Transport); ok {
		cloned := configured.Clone()
		cloned.ResponseHeaderTimeout = requestTimeout
		transport = cloned
	}
	return &Manager{
		tokens: tokens,
		http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (m *Manager) Start(ctx context.Context, root, target string) (*Session, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid signing target")
	}
	if m.tokens == nil {
		return nil, fmt.Errorf("signing token source is required")
	}
	parent, err := prepareRoot(root)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "job-")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.Chmod(dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "client.py"), clientScript, 0o555); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "sign.sock"))
	if err != nil {
		return nil, fmt.Errorf("listen on signing socket: %w", err)
	}
	if err := os.Chmod(filepath.Join(dir, "sign.sock"), 0o666); err != nil {
		_ = listener.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Session{
		Dir:     dir,
		manager: m,
		target:  target,
		cancel:  cancel,
		served:  make(chan struct{}),
	}
	s.server = &http.Server{
		Handler:           http.HandlerFunc(s.serve),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() { defer close(s.served); _ = s.server.Serve(listener) }()
	go func() { <-ctx.Done(); _ = s.Close() }()
	ok = true
	return s, nil
}

func (s *Session) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		s.cancel()
		_ = s.server.Close()
		<-s.served
		s.active.Wait()
		s.closeErr = os.RemoveAll(s.Dir)
	})
	return s.closeErr
}

// Cleanup runs only after recovery has stopped all old managed containers.
func Cleanup(root string) error {
	parent, err := prepareRoot(root)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "job-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func prepareRoot(root string) (string, error) {
	parent := filepath.Join(root, "signing")
	if !filepath.IsAbs(parent) {
		return "", fmt.Errorf("signing root must be absolute")
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(parent)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("signing root must be a directory, not a symlink")
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		return "", err
	}
	return parent, nil
}

func (s *Session) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		writeError(w, 409, "JobNotSignable", false)
		return
	}
	s.active.Add(1)
	s.mu.Unlock()
	defer s.active.Done()
	control := http.NewResponseController(w)
	_ = control.EnableFullDuplex()
	w.Header().Set("Connection", "close")
	// Each connection carries one attempt; deadlines never leak into a subsequent request.
	_ = control.SetReadDeadline(time.Now().Add(requestTimeout))
	_ = control.SetWriteDeadline(time.Now().Add(requestTimeout))
	if r.URL.Path != "/sign" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeError(w, 404, "SigningRouteNotFound", false)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, 405, "SigningMethodNotAllowed", false)
		return
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "multipart/form-data" || params["boundary"] == "" {
		writeError(w, 400, "InvalidMultipartRequest", false)
		return
	}
	if r.ContentLength > maxRequestSize {
		writeError(w, 413, "SigningFileTooLarge", false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	if ctx.Err() != nil {
		writeError(w, 409, "JobNotSignable", false)
		return
	}
	deadline, _ := ctx.Deadline()
	_ = control.SetReadDeadline(deadline)
	_ = control.SetWriteDeadline(deadline)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		_ = control.SetReadDeadline(time.Now())
		_ = control.SetWriteDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	body := http.MaxBytesReader(w, r.Body, maxRequestSize)
	token, err := s.manager.tokens.Token(ctx)
	if err != nil {
		tokenError(w, err)
		return
	}
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, s.target, body)
	if err != nil {
		writeError(w, 502, "SigningProxyUnavailable", false)
		return
	}
	upstream.ContentLength = r.ContentLength
	upstream.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	upstream.Header.Set("Authorization", "Bearer "+token)
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		writeError(w, 503, "SigningProxyUnavailable", true)
		return
	}
	upstream.Header.Set("X-Request-ID", hex.EncodeToString(id[:]))
	resp, err := s.manager.http.Do(upstream)
	if err != nil {
		var sizeErr *http.MaxBytesError
		var certErr *tls.CertificateVerificationError
		switch {
		case errors.As(err, &sizeErr):
			writeError(w, 413, "SigningFileTooLarge", false)
		case errors.As(err, &certErr):
			writeError(w, 502, "SigningTLSInvalid", false)
		case ctx.Err() != nil:
			writeError(w, 504, "SigningProxyTimeout", true)
		default:
			writeError(w, 502, "SigningProxyUnavailable", true)
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 {
		_ = resp.Body.Close()
		if _, err := s.manager.tokens.RefreshAfterUnauthorized(ctx, token); err != nil {
			tokenError(w, err)
			return
		}
		writeError(w, 401, "SigningTokenRefreshed", true)
		return
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		writeError(w, 502, "SigningRedirectRejected", false)
		return
	}
	if resp.StatusCode != http.StatusOK {
		data, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
		var failure apiError
		if err == nil && len(data) <= 64<<10 && json.Unmarshal(data, &failure) == nil &&
			failure.Code != "" && failure.Retryable != nil {
			w.Header().Set("Content-Type", "application/json")
			if retry := resp.Header.Get("Retry-After"); retry != "" {
				w.Header().Set("Retry-After", retry)
			}
			w.WriteHeader(resp.StatusCode)
			_ = json.NewEncoder(w).Encode(failure)
		} else {
			retryable := resp.StatusCode == 429 || resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504
			writeError(w, resp.StatusCode, "SigningUpstreamRejected", retryable)
		}
		return
	}
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Disposition", "X-Content-SHA256", "Cache-Control"} {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func tokenError(w http.ResponseWriter, err error) {
	var status gateway.StatusError
	if errors.As(err, &status) && (status.Code == 400 || status.Code == 401 || status.Code == 403) {
		writeError(w, 401, "SigningCredentialsRejected", false)
		return
	}
	writeError(w, 503, "SigningTokenUnavailable", true)
}

func writeError(w http.ResponseWriter, status int, code string, retry bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiError{Code: code, Message: code, Retryable: &retry})
}
