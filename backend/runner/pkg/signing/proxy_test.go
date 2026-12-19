package signing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ebs-runner/pkg/gateway"
)

type testTokens struct {
	refreshes atomic.Int32
	err       error
}

func (t *testTokens) Token(context.Context) (string, error) {
	return fmt.Sprintf("token-%d", t.refreshes.Load()), nil
}

func (t *testTokens) RefreshAfterUnauthorized(context.Context, string) (string, error) {
	t.refreshes.Add(1)
	return "fresh", t.err
}

func shortRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "sign-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func startProxy(t *testing.T, manager *Manager, target string) (*Session, *http.Client) {
	t.Helper()
	session, err := manager.Start(context.Background(), shortRoot(t), target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(session.Dir, "sign.sock"))
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return session, &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func signRequest(t *testing.T, client *http.Client, path string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://local"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	req.Header.Set("Authorization", "Bearer forged")
	req.Header.Set("Cookie", "secret")
	req.Header.Set("Forwarded", "host=evil")
	req.Header.Set("Idempotency-Key", "forged")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func readError(t *testing.T, response *http.Response) apiError {
	t.Helper()
	var result apiError
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestProxyStreamsFixedTargetWithoutCredentialsFromContainer(t *testing.T) {
	body := strings.Repeat("payload", 10000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/prefix/artifacts/v1/projects/p/jobs/j/signatures" || r.Method != "POST" {
			t.Errorf("target %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer token-0" || r.Header.Get("X-Request-ID") == "" {
			t.Error("missing proxy identity")
		}
		for _, name := range []string{"Cookie", "Forwarded", "Idempotency-Key"} {
			if r.Header.Get(name) != "" {
				t.Errorf("forwarded %s", name)
			}
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != body {
			t.Errorf("body %d: %v", len(data), err)
		}
		w.Header().Set("Set-Cookie", "private")
		w.Header().Set("X-Content-SHA256", "sum")
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	}))
	defer upstream.Close()
	session, client := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL+"/prefix/artifacts/v1/projects/p/jobs/j/signatures")
	response := signRequest(t, client, "/sign", strings.NewReader(body))
	data, err := io.ReadAll(response.Body)
	if err != nil || string(data) != body || response.Header.Get("Set-Cookie") != "" || response.Header.Get("X-Content-SHA256") != "sum" {
		t.Fatalf("response: %v %v", response.Header, err)
	}
	entries, err := os.ReadDir(session.Dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "sign.sock" {
		t.Fatalf("expected only the signing socket, got %v: %v", entries, err)
	}
	for file, mode := range map[string]os.FileMode{"": 0o755, "sign.sock": 0o666} {
		info, err := os.Stat(filepath.Join(session.Dir, file))
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("mode %s: %v %v", file, info, err)
		}
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(session.Dir); !os.IsNotExist(err) {
		t.Fatalf("session directory remains: %v", err)
	}
}

func TestProxyErrorsAndRefreshNeverReplayBody(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		refreshErr error
		code       string
		retry      bool
	}{
		{"refresh", 401, "private", nil, "SigningTokenRefreshed", true},
		{"refresh denied", 401, "private", gateway.StatusError{Code: 403}, "SigningCredentialsRejected", false},
		{"refresh unavailable", 401, "private", fmt.Errorf("secret diagnostic"), "SigningTokenUnavailable", true},
		{"sign failure", 502, `{"code":"SigningFailed","message":"safe","retryable":false,"secret":"discard"}`, nil, "SigningFailed", false},
		{"disabled", 503, `{"code":"FileSigningDisabled","retryable":false}`, nil, "FileSigningDisabled", false},
		{"busy", 429, `{"code":"SigningBusy","retryable":true}`, nil, "SigningBusy", true},
		{"html", 503, "secret diagnostic", nil, "SigningUpstreamRejected", true},
		{"redirect", 302, "", nil, "SigningRedirectRejected", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Location", "/other")
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			tokens := &testTokens{err: tc.refreshErr}
			_, client := startProxy(t, New(tokens, upstream.Client()), upstream.URL)
			response := signRequest(t, client, "/sign", strings.NewReader("body"))
			failure := readError(t, response)
			if failure.Code != tc.code || failure.Retryable == nil || *failure.Retryable != tc.retry {
				t.Fatalf("failure %+v", failure)
			}
			if calls.Load() != 1 {
				t.Fatalf("body was replayed %d times", calls.Load())
			}
			if (tokens.refreshes.Load() > 0) != (tc.status == 401) {
				t.Fatal("unexpected token refresh")
			}
		})
	}
}

func TestProxyRejectsInvalidRequestsAndTLS(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted TLS reached handler") }))
	defer upstream.Close()
	session, client := startProxy(t, New(&testTokens{}, http.DefaultClient), upstream.URL)
	for _, tc := range []struct {
		method, path, content string
		length                int64
		status                int
	}{
		{"POST", "/other", "", 0, 404}, {"POST", "/sign?job=other", "", 0, 404},
		{"GET", "/sign", "", 0, 405}, {"POST", "/sign", "text/plain", 0, 400},
		{"POST", "/sign", "multipart/form-data; boundary=a", maxRequestSize + 1, 413},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Content-Type", tc.content)
		req.ContentLength = tc.length
		w := httptest.NewRecorder()
		session.serve(w, req)
		if w.Code != tc.status {
			t.Fatalf("%s: got %d", tc.path, w.Code)
		}
	}
	response := signRequest(t, client, "/sign", bytes.NewReader([]byte("input")))
	failure := readError(t, response)
	if failure.Code != "SigningTLSInvalid" || *failure.Retryable {
		t.Fatalf("TLS error %+v", failure)
	}
}

func TestProxyConcurrentForwardingAndCancellation(t *testing.T) {
	for _, action := range []string{"client cancel", "session close"} {
		t.Run(action, func(t *testing.T) {
			// Exceed both former Runner limits while all upstream requests remain in flight.
			const requests = 140
			entered := make(chan struct{}, requests)
			exited := make(chan struct{}, requests)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				entered <- struct{}{}
				<-r.Context().Done()
				exited <- struct{}{}
			}))
			defer upstream.Close()
			manager := New(&testTokens{}, upstream.Client())
			session, client := startProxy(t, manager, upstream.URL)
			// Close sessions before the upstream even if a test assertion fails.
			defer session.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{}, requests)
			for range requests {
				go func() {
					defer func() { done <- struct{}{} }()
					req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://local/sign", strings.NewReader("input"))
					req.Header.Set("Content-Type", "multipart/form-data; boundary=a")
					resp, err := client.Do(req)
					if err == nil {
						resp.Body.Close()
					}
				}()
			}
			for range requests {
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("request was locally rejected or queued")
				}
			}
			if action == "client cancel" {
				cancel()
			} else {
				closed := make(chan error, 1)
				go func() { closed <- session.Close() }()
				select {
				case err := <-closed:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("close blocked")
				}
			}
			for range requests {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("local request survived close")
				}
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
					t.Fatal("upstream request survived close")
				}
			}
		})
	}
}

func TestSigningCleanupDoesNotFollowSymlinks(t *testing.T) {
	root := shortRoot(t)
	parent, err := prepareRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(parent, "job-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(parent, "job-old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(parent, "job-old")); !os.IsNotExist(err) {
		t.Fatal("old session not removed")
	}
	linkedRoot := shortRoot(t)
	if err := os.Symlink(outside, filepath.Join(linkedRoot, "signing")); err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(linkedRoot); err == nil {
		t.Fatal("accepted symlink root")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestProxyBoundsChunkedRequest(t *testing.T) {
	var received atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Store(n)
	}))
	defer upstream.Close()
	_, client := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL)
	client.Timeout = 30 * time.Second
	response := signRequest(t, client, "/sign", io.LimitReader(zeroReader{}, maxRequestSize+1))
	if response.StatusCode != 413 {
		t.Fatalf("oversized chunked request: %d", response.StatusCode)
	}
	if received.Load() > maxRequestSize {
		t.Fatalf("forwarded %d bytes", received.Load())
	}
}

func TestProxyStopsBlockedTransfers(t *testing.T) {
	for _, stage := range []string{"upload", "download"} {
		t.Run(stage, func(t *testing.T) {
			entered := make(chan struct{})
			exited := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(exited)
				if stage == "upload" {
					_, _ = io.CopyN(io.Discard, r.Body, 1)
					close(entered)
					_, _ = io.Copy(io.Discard, r.Body)
				} else {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Length", fmt.Sprint(32<<20))
					w.WriteHeader(200)
					_ = http.NewResponseController(w).Flush()
					close(entered)
					_, _ = io.CopyN(w, zeroReader{}, 32<<20)
				}
			}))
			defer upstream.Close()
			session, _ := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL)
			conn, err := net.Dial("unix", filepath.Join(session.Dir, "sign.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			length := 1
			if stage == "upload" {
				length = 1000000
			}
			_, err = fmt.Fprintf(conn, "POST /sign HTTP/1.1\r\nHost: local\r\nContent-Type: multipart/form-data; boundary=x\r\nContent-Length: %d\r\n\r\nx", length)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("transfer not started")
			}
			closed := make(chan error, 1)
			go func() { closed <- session.Close() }()
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocked transfer survived close")
			}
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Fatal("upstream transfer survived close")
			}
		})
	}
}

func TestProxyRejectsLargeLengthBeforeReceivingBody(t *testing.T) {
	session, _ := startProxy(t, New(&testTokens{}, http.DefaultClient), "http://unused.test/signatures")
	conn, err := net.Dial("unix", filepath.Join(session.Dir, "sign.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = fmt.Fprintf(conn, "POST /sign HTTP/1.1\r\nHost: local\r\nContent-Type: multipart/form-data; boundary=x\r\nContent-Length: %d\r\n\r\n", maxRequestSize+1)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 413 {
		t.Fatalf("status %d", response.StatusCode)
	}
}
