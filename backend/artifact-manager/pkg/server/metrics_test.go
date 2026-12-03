package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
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
