package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"artifact-manager/pkg/upload"
)

type uploadReadFunc func([]byte) (int, error)

func (read uploadReadFunc) Read(p []byte) (int, error) { return read(p) }

func TestUploadFailurePersistenceError(t *testing.T) {
	h, cfg := testHandler(t)
	data := []byte("test rpm content")
	req := uploadRequest(t, data, "key")
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	// Interrupt the stream after admission and prevent writing Failed.
	dir := filepath.Join(cfg.DataDir, "artifacts", "project-1", "jobs", "build", ".artifacts")
	req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body[:bytes.Index(body, data)]), uploadReadFunc(func([]byte) (int, error) {
		if err := os.Rename(dir, dir+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, nil, 0600); err != nil {
			t.Fatal(err)
		}
		return 0, io.ErrUnexpectedEOF
	})))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	result := decodeBody[APIError](t, w)
	if w.Code != http.StatusServiceUnavailable || result.Code != "StorageError" || !result.Retryable || bytes.Contains(w.Body.Bytes(), []byte(cfg.DataDir)) {
		t.Fatalf("persistence failure: %d %s", w.Code, w.Body.String())
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".saved", dir); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, uploadRequest(t, data, "key"))
	if w.Code != http.StatusCreated {
		t.Fatalf("retry after storage recovery: %d %s", w.Code, w.Body.String())
	}
}

func TestUploadReadDeadline(t *testing.T) {
	for _, stage := range []string{"metadata", "file header", "file", "closing boundary"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultConfig()
			cfg.DataDir = t.TempDir()
			cfg.Upload.Timeout = 200 * time.Millisecond
			h, err := NewHandler(cfg, testAuthorizer{})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			srv := httptest.NewServer(h)
			defer srv.Close()
			conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			data := []byte("test rpm content")
			req := uploadRequest(t, data, "key")
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			cut := bytes.Index(body, []byte(`"sha256"`))
			switch stage {
			case "file header":
				cut = bytes.Index(body, []byte("application/octet-stream"))
			case "file":
				cut = bytes.Index(body, data) + 5
			case "closing boundary":
				cut = len(body) - 4
			}
			// Send a valid prefix and keep the socket open without finishing the request.
			if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nContent-Length: %d\r\n", req.URL.Path, len(body)); err != nil {
				t.Fatal(err)
			}
			if err := req.Header.Write(conn); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "\r\n%s", body[:cut]); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var result APIError
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusRequestTimeout || result.Code != "UploadTimeout" || !result.Retryable {
				t.Fatalf("timeout response: %s %+v", resp.Status, result)
			}
			jobDir := filepath.Join(cfg.DataDir, "artifacts", "project-1", "jobs", "build")
			files, err := filepath.Glob(filepath.Join(jobDir, ".uploads", "*.tmp"))
			if err != nil || len(files) != 0 {
				t.Fatalf("temporary files: %v, err=%v", files, err)
			}
			items, err := filepath.Glob(filepath.Join(jobDir, ".artifacts", "*.json"))
			if err != nil {
				t.Fatal(err)
			}
			if stage == "file" || stage == "closing boundary" {
				if len(items) != 1 {
					t.Fatalf("expected one upload record: %v", items)
				}
				raw, err := os.ReadFile(items[0])
				if err != nil {
					t.Fatal(err)
				}
				var item upload.Artifact
				if err := json.Unmarshal(raw, &item); err != nil || item.State != upload.Failed || item.Failure == nil || item.Failure.Code != "UploadTimeout" {
					t.Fatalf("failed upload: %s, err=%v", raw, err)
				}
			} else if len(items) != 0 {
				t.Fatalf("upload admitted before file header: %+v", items)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, uploadRequest(t, data, "key"))
			if w.Code != http.StatusCreated {
				t.Fatalf("retry: %d %s", w.Code, w.Body.String())
			}
		})
	}
}
