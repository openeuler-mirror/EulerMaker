package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFileSigningMetrics(t *testing.T) {
	h, _ := testHandler(t)
	s := h.(*Server)
	s.fileMetrics.active.Add(1)
	s.fileMetrics.busy.Add(2)
	s.fileMetrics.failures.Add(3)
	s.fileMetrics.cleanupFailures.Add(4)
	s.fileMetrics.observe("kernel-module", time.Second)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, expected := range []string{
		"ebs_file_signing_active 1\n", "ebs_file_signing_busy_total 2\n", "ebs_file_signing_failures_total 3\n",
		"ebs_file_signing_cleanup_failures_total 4\n", "ebs_file_signing_duration_seconds_sum{type=\"kernel-module\"} 1\n",
		"ebs_file_signing_duration_seconds_count{type=\"kernel-module\"} 1\n",
	} {
		if !strings.Contains(w.Body.String(), expected) {
			t.Fatalf("missing metric %q: %s", expected, w.Body)
		}
	}
}

func TestStorageMetrics(t *testing.T) {
	var body strings.Builder
	writeStorageMetrics(&body, syscall.Statfs_t{
		Bsize:  4096,
		Blocks: 1 << 32,
		Bfree:  128,
		Bavail: 3,
		Files:  1000,
		Ffree:  0,
	})
	for name, value := range map[string]string{
		"ebs_artifact_storage_collect_success": "1",
		"ebs_artifact_storage_capacity_bytes":  "17592186044416",
		"ebs_artifact_storage_available_bytes": "12288",
		"ebs_artifact_storage_inodes":          "1000",
		"ebs_artifact_storage_inodes_free":     "0",
	} {
		if !strings.Contains(body.String(), "# TYPE "+name+" gauge\n"+name+" "+value+"\n") {
			t.Errorf("expected gauge %s = %s, got:\n%s", name, value, body.String())
		}
	}
}

func TestStorageMetricsCollectionRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s := &Server{cfg: Config{DataDir: dir}}
	router := s.newRouter()
	get := func(path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}

	body := get("/metrics")
	if !strings.Contains(body, "ebs_file_signing_active 0\n") ||
		!strings.Contains(body, "# TYPE ebs_artifact_storage_collect_success gauge\nebs_artifact_storage_collect_success 0\n") ||
		strings.Contains(body, dir) {
		t.Fatalf("unexpected response when storage is unavailable:\n%s", body)
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "ebs_artifact_storage_") && line != "ebs_artifact_storage_collect_success 0" {
			t.Errorf("unexpected storage sample: %s", line)
		}
	}
	get("/healthz")
	get("/readyz")

	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	body = get("/metrics")
	if !strings.Contains(body, "ebs_artifact_storage_collect_success 1\n") ||
		!strings.Contains(body, "ebs_artifact_storage_available_bytes ") ||
		!strings.Contains(body, "ebs_artifact_storage_inodes_free ") {
		t.Fatalf("missing storage metrics after recovery:\n%s", body)
	}
}
