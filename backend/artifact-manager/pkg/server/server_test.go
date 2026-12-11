package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"artifact-manager/pkg/diagnostics"
	"artifact-manager/pkg/upload"
)

func TestInitializationErrorStages(t *testing.T) {
	for _, test := range []struct {
		name, path, content, want string
	}{
		{"upload", "artifacts", "secret-token", "initialize upload storage: filesystem mkdir:"},
		{"repository JSON", "repositories/project/arch/history/build/.records/id.json", "secret-token", "initialize process repositories: load repository records: read repository metadata state: decode repository metadata: invalid JSON syntax"},
		{"repository scope", "repositories/project/arch/history/build/.records/id.json", `{}`, "repository metadata identity, state or scope is invalid"},
		{"release JSON", "repositories/project/arch/releases/.records/build.json", "secret-token", "initialize releases: read release metadata: decode release metadata: invalid JSON syntax"},
		{"release scope", "repositories/project/arch/releases/.records/build.json", `{}`, "initialize releases: read release metadata: release metadata identity or scope is invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := DefaultConfig()
			c.DataDir = filepath.Join(t.TempDir(), "secret-token")
			path := filepath.Join(c.DataDir, test.path)
			if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
				t.Fatal(err)
			}
			s, err := NewHandler(c, testAuthorizer{})
			if s != nil {
				s.Close()
			}
			got := diagnostics.Cause(err)
			if err == nil || !strings.Contains(got, test.want) || strings.Contains(got, "secret-token") {
				t.Fatalf("startup diagnostic = %q, want %q", got, test.want)
			}
		})
	}
}

func TestLazyJobRecoveryFailureDoesNotBlockReadiness(t *testing.T) {
	c := DefaultConfig()
	c.DataDir = t.TempDir()
	meta := filepath.Join(c.DataDir, "artifacts/project-1/jobs/build/.artifacts/broken.json")
	if err := os.MkdirAll(filepath.Dir(meta), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta, []byte("invalid-sensitive-metadata"), 0640); err != nil {
		t.Fatal(err)
	}
	s, err := NewHandler(c, testAuthorizer{})
	if err != nil {
		t.Fatalf("unaccessed Job blocked startup: %v", err)
	}
	defer s.Close()
	response := httptest.NewRecorder()
	s.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("readiness: %d", response.Code)
	}
	base := "/artifacts/v1/projects/project-1/jobs/build"
	for _, test := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/logs/status", ""},
		{http.MethodGet, "/logs/content", ""},
		{http.MethodGet, "/logs/stream", ""},
		{http.MethodGet, "/logs/stream?afterSequence=-1", ""},
		{http.MethodGet, "/manifest", ""},
		{http.MethodGet, "/artifacts", ""},
		{http.MethodGet, "/artifacts/broken/content", ""},
		{http.MethodPost, "/manifest/complete", `{"files":[]}`},
		{http.MethodPost, "/logs/complete", `{"stream":"combined","lastSequence":-1,"size":0,"sha256":"` + sum(nil) + `"}`},
		{http.MethodPost, "/logs/chunks", "log"},
		{http.MethodPost, "/artifacts", ""},
	} {
		t.Run(test.method+test.path, func(t *testing.T) {
			r := httptest.NewRequest(test.method, base+test.path, strings.NewReader(test.body))
			r.Header.Set("Authorization", "Bearer runner-token")
			r.Header.Set("Content-Type", "application/json")
			if test.path == "/logs/chunks" {
				r.Header.Set("Content-Type", "application/octet-stream")
				r.Header.Set("X-Log-Stream", "combined")
				r.Header.Set("X-Log-Sequence", "0")
				r.Header.Set("X-Content-SHA256", sum([]byte(test.body)))
			}
			if test.method == http.MethodPost && test.path == "/artifacts" {
				r = uploadRequest(t, []byte("rpm"), "key")
			}
			response := httptest.NewRecorder()
			s.ServeHTTP(response, r)
			if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "5" ||
				!strings.Contains(response.Body.String(), `"code":"StorageError"`) ||
				!strings.Contains(response.Body.String(), `"retryable":true`) ||
				strings.Contains(response.Body.String(), c.DataDir) || strings.Contains(response.Body.String(), "sensitive") {
				t.Fatalf("recovery error hidden or leaked: %d %s", response.Code, response.Body.String())
			}
		})
	}
	response = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, strings.Replace(base, "/build", "/other", 1)+"/logs/status", nil)
	r.Header.Set("Authorization", "Bearer runner-token")
	s.ServeHTTP(response, r)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"nextSequence":0`) {
		t.Fatalf("missing Job status changed: %d %s", response.Code, response.Body.String())
	}
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	s.ServeHTTP(response, uploadRequest(t, []byte("rpm"), "key"))
	if response.Code != http.StatusCreated {
		t.Fatalf("repaired Job did not recover: %d %s", response.Code, response.Body.String())
	}
	if got := decodeBody[struct{ Artifact upload.Artifact }](t, response).Artifact; got.State != upload.Completed {
		t.Fatalf("upload after recovery: %+v", got)
	}
}

func TestTemporaryCleanupDoesNotBlockReadiness(t *testing.T) {
	s, _ := newRepositoryTestServer(t, badManifestMaterializer{})
	started := make(chan struct{})
	s.startTemporaryCleanup(func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	t.Cleanup(s.Close)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background cleanup did not start")
	}
	response := httptest.NewRecorder()
	s.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("readiness during cleanup: %d", response.Code)
	}
	s.Close()
	select {
	case <-s.cleanupDone:
	default:
		t.Fatal("Close returned before cleanup exited")
	}
}

func TestTemporaryCleanupFailureIsLogged(t *testing.T) {
	logs := captureFailureLogs(t)
	s, _ := newRepositoryTestServer(t, badManifestMaterializer{})
	s.startTemporaryCleanup(func(context.Context) error {
		return errors.New("sensitive-storage-details")
	})
	t.Cleanup(s.Close)
	<-s.cleanupDone
	if got := logs.String(); !strings.Contains(got, `operation="cleanup-temporary"`) ||
		strings.Contains(got, "sensitive-storage-details") {
		t.Fatalf("cleanup failure log: %s", got)
	}
	response := httptest.NewRecorder()
	s.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("readiness after cleanup failure: %d", response.Code)
	}
}

func TestNewHandlerCleansExpiredTemporaryUploads(t *testing.T) {
	c := DefaultConfig()
	c.DataDir = t.TempDir()
	tmp := filepath.Join(c.DataDir, "artifacts/project/jobs/job/.uploads/orphan.tmp")
	if err := os.MkdirAll(filepath.Dir(tmp), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("data"), 0640); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * c.Upload.TemporaryUploadTTL)
	if err := os.Chtimes(tmp, old, old); err != nil {
		t.Fatal(err)
	}
	s, err := NewHandler(c, testAuthorizer{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	select {
	case <-s.cleanupDone:
	case <-time.After(5 * time.Second):
		t.Fatal("background cleanup did not finish")
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("expired temporary upload remains: %v", err)
	}
}
