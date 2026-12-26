package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
)

func logChunkRequest(sequence int, chunk []byte) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/artifacts/v1/projects/project-1/jobs/log-job/logs/chunks", bytes.NewReader(chunk))
	r.Header.Set("Authorization", "Bearer runner-token")
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("X-Log-Stream", "combined")
	r.Header.Set("X-Log-Sequence", strconv.Itoa(sequence))
	r.Header.Set("X-Content-SHA256", sum(chunk))
	return r
}

func TestAppendLogQuotaAndReplay(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.Upload.MaxLogSize = 3
	s, err := NewHandler(cfg, testAuthorizer{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body, index, meta := s.store.LogPaths("project-1", "log-job")
	for _, tc := range []struct {
		seq    int
		data   string
		status int
		code   string
		next   int
	}{
		{0, "abcd", 413, "LogQuotaExceeded", 0},
		{1, "b", 409, "SequenceGap", 0},
		{0, "abc", 200, "", 1},
		{0, "abc", 200, "", 1},
		{0, "xyz", 409, "SequenceConflict", 1},
		{2, "d", 409, "SequenceGap", 1},
		{1, "d", 413, "LogQuotaExceeded", 1},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, logChunkRequest(tc.seq, []byte(tc.data)))
		if w.Code != tc.status {
			t.Fatalf("seq=%d data=%q: got %d %s, want %d", tc.seq, tc.data, w.Code, w.Body, tc.status)
		}
		if tc.status == http.StatusOK {
			ack := decodeBody[map[string]any](t, w)
			if ack["nextSequence"] != float64(tc.next) || ack["committedBytes"] != float64(3) {
				t.Fatalf("unexpected progress: %v", ack)
			}
			continue
		}
		resp := decodeBody[APIError](t, w)
		if resp.Code != tc.code || resp.Retryable || (tc.status == http.StatusConflict && resp.Details["nextSequence"] != float64(tc.next)) {
			t.Fatalf("seq=%d data=%q: unexpected error %+v", tc.seq, tc.data, resp)
		}
		if tc.next == 0 {
			for _, path := range []string{body, index, meta} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("rejected first chunk left %s: %v", path, err)
				}
			}
		}
	}
	if data, err := os.ReadFile(body); err != nil || string(data) != "abc" {
		t.Fatalf("body after replay and rejected chunks: %q, %v", data, err)
	}
}
