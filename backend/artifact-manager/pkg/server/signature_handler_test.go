package server

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/klog/v2"

	"artifact-manager/pkg/auth"
	"artifact-manager/pkg/diagnostics"
)

type signatureAuthorizer struct {
	testAuthorizer
	checks atomic.Int32
	denyAt int32
}

func (a *signatureAuthorizer) CheckSigningJob(ctx context.Context, token string, who auth.Identity, project, job, uid string) (string, error) {
	n := a.checks.Add(1)
	if a.denyAt == n {
		return "", diagnostics.Wrap("file signing requires a community project",
			&auth.SigningAccessError{Status: http.StatusForbidden, Code: "SigningDenied"})
	}
	if uid != "" && uid != "uid" {
		return "", fmt.Errorf("UID was not retained")
	}
	return "uid", ctx.Err()
}

const signatureSuccess = "[2026-12-02T00:00:00Z INFO  client::client::cmd::add] Successfully signed 1 files failed 0 files"

func TestSignatureRequestLogging(t *testing.T) {
	for _, tc := range []struct {
		name, verbosity, code string
		denyAt                int32
		fail                  bool
	}{
		{"success default", "0", "", 0, false},
		{"success verbose", "2", "", 0, false},
		{"authorization failure", "0", "SigningDenied", 1, false},
		{"backend failure", "0", "SigningFailed", 0, true},
		{"failure verbose", "2", "SigningFailed", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureFailureLogs(t)
			flags := flag.NewFlagSet("signature-logging", flag.ContinueOnError)
			klog.InitFlags(flags)
			if err := flags.Set("v", tc.verbosity); err != nil {
				t.Fatal(err)
			}
			script := "printf signed >> \"$path\"\nprintf '%s\\n' '" + signatureSuccess + "'\n"
			if tc.fail {
				script = "echo secret-backend-output >&2\nexit 1\n"
			}
			_, srv, _ := signatureServer(t, &signatureAuthorizer{denyAt: tc.denyAt}, script, time.Second)
			r := signatureRequest(t, srv.URL, nil, false)
			r.Header.Set("Cookie", "secret-cookie")
			res, err := srv.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
			srv.Close()
			klog.Flush()
			got := output.String()
			if strings.Contains(got, "File signing request started") != (tc.verbosity == "2") {
				t.Fatalf("unexpected start log: %s", got)
			}
			if tc.code != "" {
				if strings.Count(got, "File signing request failed") != 1 || !strings.Contains(got, `code="`+tc.code+`"`) ||
					!strings.Contains(got, `project="project-1"`) || !strings.Contains(got, `job="build"`) {
					t.Fatalf("missing failure context: %s", got)
				}
			} else if strings.Contains(got, "File signing request failed") {
				t.Fatalf("successful request logged as failure: %s", got)
			}
			if tc.code == "SigningDenied" && !strings.Contains(got, `cause="file signing requires a community project"`) {
				t.Fatalf("missing denial reason: %s", got)
			}
			for _, secret := range []string{"runner-token", "secret-cookie", "secret-backend-output", "unsigned-input"} {
				if strings.Contains(got, secret) {
					t.Fatalf("log exposed %s", secret)
				}
			}
		})
	}
}

func signatureServer(t *testing.T, a *signatureAuthorizer, script string, timeout time.Duration) (*Server, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "client"), []byte("#!/bin/sh\nset -eu\nfor path do :; done\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "client.toml")
	if err := os.WriteFile(config, []byte("worker_threads=1\nbuffer_size=1024\nmax_concurrency=1\n[server]\nhost='signing.example'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	c.DataDir = t.TempDir()
	c.Signing.SignatrustConfig = config
	c.FileSigning.Enabled, c.FileSigning.Workers, c.FileSigning.Timeout = true, 1, timeout
	h, err := NewHandler(c, a)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { h.StopFileSigning(); srv.Close(); h.Close() })
	return h, srv, filepath.Join(dir, "ebs-file-signing")
}

func signatureRequest(t *testing.T, endpoint string, change func(*signingMetadata), extra bool) *http.Request {
	t.Helper()
	data := []byte("unsigned-input")
	metadata := signingMetadata{Type: "kernel-module", KeyName: "custom-key", FileName: "file.ko", Size: int64(len(data)), SHA256: sum(data)}
	if change != nil {
		change(&metadata)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="metadata"`}, "Content-Type": {"application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(part).Encode(metadata)
	part, err = mw.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="ignored"`}, "Content-Type": {"application/octet-stream"}})
	if err != nil {
		t.Fatal(err)
	}
	part.Write(data)
	if extra {
		mw.WriteField("extra", "unexpected")
	}
	mw.Close()
	r, err := http.NewRequest(http.MethodPost, endpoint+"/artifacts/v1/projects/project-1/jobs/build/signatures", &body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer runner-token")
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func assertSigningClean(t *testing.T, root string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := os.ReadDir(root)
		if err == nil && len(entries) == 1 && entries[0].Name() == ".lock" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("temporary requests retained: %v, %v", entries, err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSignatureResponseAndReauthorization(t *testing.T) {
	for _, denyAt := range []int32{0, 1, 2, 3} {
		t.Run(fmt.Sprint(denyAt), func(t *testing.T) {
			a := &signatureAuthorizer{denyAt: denyAt}
			_, srv, root := signatureServer(t, a, "printf signed >> \"$path\"\nprintf '%s\\n' '"+signatureSuccess+"'\n", time.Second)
			r := signatureRequest(t, srv.URL, nil, false)
			r.Header.Set("Range", "bytes=1-2")
			r.Header.Set("If-None-Match", "*")
			res, err := srv.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if denyAt != 0 {
				var result APIError
				if res.StatusCode != http.StatusForbidden || json.Unmarshal(data, &result) != nil ||
					result.Code != "SigningDenied" || result.Message != "SigningDenied" || result.Retryable ||
					result.Details != nil || bytes.Contains(data, []byte("community project")) || bytes.Contains(data, []byte("unsigned-input")) {
					t.Fatalf("unauthorized output: %d %s", res.StatusCode, data)
				}
			} else {
				if res.StatusCode != 200 || string(data) != "unsigned-inputsigned" || res.Header.Get("X-Content-SHA256") != sum(data) || res.ContentLength != int64(len(data)) {
					t.Fatalf("response: %d %s %v", res.StatusCode, data, res.Header)
				}
				if res.Header.Get("Cache-Control") != "private, no-store" || !strings.Contains(res.Header.Get("Content-Disposition"), "file.ko.sig") {
					t.Fatal("missing private binary response headers")
				}
				if a.checks.Load() != 3 {
					t.Fatal("missing authorization rechecks")
				}
			}
			assertSigningClean(t, root)
		})
	}
}

func TestSignatureInputValidation(t *testing.T) {
	_, srv, root := signatureServer(t, &signatureAuthorizer{}, "exit 99\n", time.Second)
	for _, test := range []struct {
		name   string
		change func(*signingMetadata)
		extra  bool
		code   string
	}{
		{"key missing", func(m *signingMetadata) { m.KeyName = "" }, false, "InvalidSigningInput"},
		{"key option", func(m *signingMetadata) { m.KeyName = "--option" }, false, "InvalidSigningInput"},
		{"type", func(m *signingMetadata) { m.Type = "rpm" }, false, "InvalidSigningInput"},
		{"traversal", func(m *signingMetadata) { m.FileName = "../file" }, false, "InvalidSigningInput"},
		{"header injection", func(m *signingMetadata) { m.FileName = "file\r\nBad: header" }, false, "InvalidSigningInput"},
		{"empty", func(m *signingMetadata) { m.Size = 0 }, false, "InvalidSigningInput"},
		{"oversize", func(m *signingMetadata) { m.Size = (512 << 20) + 1 }, false, "SigningFileTooLarge"},
		{"size", func(m *signingMetadata) { m.Size-- }, false, "SigningChecksumMismatch"},
		{"hash", func(m *signingMetadata) { m.SHA256 = strings.Repeat("0", 64) }, false, "SigningChecksumMismatch"},
		{"extra part", nil, true, "InvalidMultipartRequest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			res, err := srv.Client().Do(signatureRequest(t, srv.URL, test.change, test.extra))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var result APIError
			if err := json.NewDecoder(res.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			if result.Code != test.code || result.Retryable {
				t.Fatalf("result=%+v", result)
			}
			assertSigningClean(t, root)
		})
	}
}

func TestSignatureBackendFailures(t *testing.T) {
	for _, test := range []struct {
		name, script, code string
		status             int
		retry              bool
	}{
		{"failure", "echo secret-credential >&2\nexit 1\n", "SigningFailed", 502, false},
		{"missing summary", "exit 0\n", "SigningFailed", 502, false},
		{"empty output", ": > \"$path\"\nprintf '%s\\n' '" + signatureSuccess + "'\n", "InvalidSigningOutput", 502, false},
		{"missing output", "rm \"$path\"\nprintf '%s\\n' '" + signatureSuccess + "'\n", "InvalidSigningOutput", 502, false},
		{"timeout", "sleep 10\n", "SigningTimeout", 504, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, srv, root := signatureServer(t, &signatureAuthorizer{}, test.script, 50*time.Millisecond)
			res, err := srv.Client().Do(signatureRequest(t, srv.URL, nil, false))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			data, _ := io.ReadAll(res.Body)
			var result APIError
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != test.status || result.Code != test.code || result.Retryable != test.retry || strings.Contains(string(data), "secret-credential") {
				t.Fatalf("response=%d %s", res.StatusCode, data)
			}
			assertSigningClean(t, root)
		})
	}
}

func TestDeleteJobCancelsSigningUpload(t *testing.T) {
	_, srv, root := signatureServer(t, &signatureAuthorizer{}, "exit 99\n", time.Second)
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	metadata := signingMetadata{Type: "kernel-module", KeyName: "key", FileName: "file.ko", Size: 100, SHA256: strings.Repeat("0", 64)}
	encoded, _ := json.Marshal(metadata)
	body := "--boundary\r\nContent-Disposition: form-data; name=\"metadata\"\r\nContent-Type: application/json\r\n\r\n" + string(encoded) + "\r\n--boundary\r\nContent-Disposition: form-data; name=\"file\"\r\nContent-Type: application/octet-stream\r\n\r\nx"
	fmt.Fprintf(conn, "POST /artifacts/v1/projects/project-1/jobs/build/signatures HTTP/1.1\r\nHost: example\r\nAuthorization: Bearer runner-token\r\nContent-Type: multipart/form-data; boundary=boundary\r\nContent-Length: 10000\r\n\r\n%s", body)
	deadline := time.Now().Add(2 * time.Second)
	for {
		paths, _ := filepath.Glob(filepath.Join(root, "request-*", "payload.ko"))
		if len(paths) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upload did not start")
		}
		time.Sleep(time.Millisecond)
	}
	waiting := make(chan *http.Response, 1)
	waitRequest := signatureRequest(t, srv.URL, nil, false)
	go func() {
		res, _ := srv.Client().Do(waitRequest)
		waiting <- res
	}()
	select {
	case res := <-waiting:
		if res != nil {
			res.Body.Close()
		}
		t.Fatal("capacity contention must wait")
	case <-time.After(30 * time.Millisecond):
	}
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/internal/v1/projects/project-1/jobs/build", nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 204 {
		data, _ := io.ReadAll(res.Body)
		t.Fatalf("delete=%d %s", res.StatusCode, data)
	}
	assertSigningClean(t, root)
	select {
	case res := <-waiting:
		if res == nil {
			t.Fatal("queued request lost response")
		}
		defer res.Body.Close()
		if res.StatusCode != 409 {
			t.Fatalf("queued deletion returned %d", res.StatusCode)
		}
	case <-time.After(time.Second):
		t.Fatal("queued request survived deletion")
	}
}

func TestSigningDisabledAndInitialization(t *testing.T) {
	h, _ := testHandler(t)
	r := signatureRequest(t, "http://example", nil, false)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var result APIError
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != 503 || result.Code != "FileSigningDisabled" || result.Retryable {
		t.Fatalf("disabled: %s", w.Body)
	}
	c := DefaultConfig()
	c.DataDir = t.TempDir()
	c.FileSigning.Enabled = true
	if server, err := NewHandler(c, testAuthorizer{}); err == nil {
		server.Close()
		t.Fatal("enabled signing without live authorization")
	}
}

func TestSignatureDisconnectAndJobDeletionStopProcess(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprint(deleting), func(t *testing.T) {
			_, srv, root := signatureServer(t, &signatureAuthorizer{}, "sleep 10\n", time.Minute)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				res, err := srv.Client().Do(signatureRequest(t, srv.URL, nil, false).WithContext(ctx))
				if err == nil {
					res.Body.Close()
				}
			}()
			deadline := time.Now().Add(2 * time.Second)
			for {
				configs, _ := filepath.Glob(filepath.Join(root, "request-*", "client.toml"))
				if len(configs) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("signing did not start")
				}
				time.Sleep(time.Millisecond)
			}
			if deleting {
				req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/internal/v1/projects/project-1/jobs/build", nil)
				res, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				if res.StatusCode != 204 {
					t.Fatalf("delete returned %d", res.StatusCode)
				}
			} else {
				cancel()
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("signing did not stop")
			}
			assertSigningClean(t, root)
		})
	}
}
