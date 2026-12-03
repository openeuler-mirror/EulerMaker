package signing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func runClient(t *testing.T, session *Session, input string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return clientCommand(t, ctx, session, input).CombinedOutput()
}

func clientCommand(t *testing.T, ctx context.Context, session *Session, input string) *exec.Cmd {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("Python 3 is required to test the embedded signing client")
	}
	cmd := exec.CommandContext(ctx, python, "-B", "-c", `
import importlib.util, sys
spec = importlib.util.spec_from_file_location("client", sys.argv[1])
client = importlib.util.module_from_spec(spec)
spec.loader.exec_module(client)
client.SOCKET_PATH = sys.argv[2]
client.TOTAL_TIMEOUT = 3
client.ATTEMPT_TIMEOUT = 1
client.time.sleep = lambda _: None
client.random.uniform = lambda *args: 0
sys.argv = [sys.argv[1], "--file", sys.argv[3], "--type", "kernel-module", "--key-name", "test-key"]
sys.exit(client.main())
`, filepath.Join(session.Dir, "client.py"), filepath.Join(session.Dir, "sign.sock"), input)
	return cmd
}

func signingInput(t *testing.T, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "module.ko")
	if err := os.WriteFile(path, body, 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func receiveFile(t *testing.T, r *http.Request, want []byte) {
	t.Helper()
	multi, err := r.MultipartReader()
	if err != nil {
		t.Error(err)
		return
	}
	part, err := multi.NextPart()
	if err != nil {
		t.Error(err)
		return
	}
	var metadata struct {
		Size    int64  `json:"size"`
		SHA256  string `json:"sha256"`
		KeyName string `json:"keyName"`
		Type    string `json:"type"`
	}
	if part.FormName() != "metadata" || json.NewDecoder(part).Decode(&metadata) != nil {
		t.Error("invalid metadata")
		return
	}
	part, err = multi.NextPart()
	if err != nil {
		t.Error(err)
		return
	}
	data, err := io.ReadAll(part)
	sum := sha256.Sum256(want)
	if err != nil || part.FormName() != "file" || !bytes.Equal(data, want) || metadata.Size != int64(len(want)) || metadata.SHA256 != hex.EncodeToString(sum[:]) || metadata.KeyName != "test-key" || metadata.Type != "kernel-module" {
		t.Errorf("invalid signed input size=%d metadata=%+v err=%v", len(data), metadata, err)
	}
	if _, err := multi.NextPart(); err != io.EOF {
		t.Errorf("trailing multipart: %v", err)
	}
}

func signedResponse(w http.ResponseWriter, data []byte) {
	sum := sha256.Sum256(data)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(len(data)))
	w.Header().Set("X-Content-SHA256", hex.EncodeToString(sum[:]))
	w.Header().Set("Content-Disposition", `attachment; filename="../../ignored"`)
	_, _ = w.Write(data)
}

func TestClientSignsAndRetriesOriginalFile(t *testing.T) {
	for _, mode := range []string{"success", "busy", "early401", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			original := bytes.Repeat([]byte("original-input"), 300000)
			result := []byte("signed-result")
			input := signingInput(t, original)
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if mode == "early401" && n == 1 {
					_ = http.NewResponseController(w).EnableFullDuplex()
					w.Header().Set("Connection", "close")
					writeError(w, 401, "Unauthorized", false)
					return
				}
				receiveFile(t, r, original)
				if mode == "busy" && n == 1 {
					writeError(w, 429, "SigningBusy", true)
					return
				}
				if mode == "truncated" && n == 1 {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Length", "100")
					w.Header().Set("X-Content-SHA256", strings.Repeat("a", 64))
					_, _ = w.Write([]byte("short"))
					_ = http.NewResponseController(w).Flush()
					panic(http.ErrAbortHandler)
				}
				signedResponse(w, result)
			}))
			defer upstream.Close()
			session, _ := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL)
			out, err := runClient(t, session, input)
			if err != nil {
				t.Fatalf("client failed: %v: %s", err, out)
			}
			got, err := os.ReadFile(input + ".sig")
			if err != nil || !bytes.Equal(got, result) {
				t.Fatalf("output %q: %v", got, err)
			}
			got, _ = os.ReadFile(input)
			if !bytes.Equal(got, original) {
				t.Fatal("input overwritten")
			}
			info, _ := os.Stat(input + ".sig")
			if info.Mode().Perm() != 0o640 {
				t.Fatalf("mode %v", info.Mode())
			}
			wantCalls := int32(2)
			if mode == "success" {
				wantCalls = 1
			}
			if calls.Load() != wantCalls {
				t.Fatalf("calls %d want %d", calls.Load(), wantCalls)
			}
			files, _ := filepath.Glob(filepath.Join(filepath.Dir(input), ".ebs-sign-*"))
			if len(files) != 0 {
				t.Fatalf("temporary files remain: %v", files)
			}
		})
	}
}

func TestClientRejectsNonRetryableAndCorruptResponses(t *testing.T) {
	for _, mode := range []string{"502false", "503false", "checksum", "headers", "403", "second401", "input-changed"} {
		t.Run(mode, func(t *testing.T) {
			input := signingInput(t, []byte("original"))
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				receiveFile(t, r, []byte("original"))
				switch mode {
				case "502false":
					writeError(w, 502, "SigningFailed", false)
				case "503false":
					writeError(w, 503, "FileSigningDisabled", false)
				case "403":
					writeError(w, 403, "SigningDenied", false)
				case "second401":
					writeError(w, 401, "Unauthorized", false)
				case "checksum":
					w.Header().Set("X-Content-SHA256", strings.Repeat("a", 64))
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Length", "6")
					_, _ = w.Write([]byte("signed"))
				case "headers":
					_, _ = w.Write([]byte("invalid"))
				case "input-changed":
					if err := os.WriteFile(input, []byte("changed!"), 0o640); err != nil {
						t.Error(err)
					}
					signedResponse(w, []byte("signed"))
				}
			}))
			defer upstream.Close()
			session, _ := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL)
			output, err := runClient(t, session, input)
			if err == nil {
				t.Fatalf("accepted invalid result: %s", output)
			}
			want := int32(1)
			if mode == "second401" {
				want = 2
			}
			if calls.Load() != want {
				t.Fatalf("calls %d, want %d: %s", calls.Load(), want, output)
			}
			if _, err := os.Stat(input + ".sig"); !os.IsNotExist(err) {
				t.Fatal("failed signing produced output")
			}
			files, _ := filepath.Glob(filepath.Join(filepath.Dir(input), ".ebs-sign-*"))
			if len(files) != 0 {
				t.Fatalf("temporary files remain: %v", files)
			}
		})
	}
}

func TestClientRejectsInvalidLocalInput(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("invalid input uploaded") }))
	defer upstream.Close()
	session, _ := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL)
	root := t.TempDir()
	empty := filepath.Join(root, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(root, "large")
	largeFile, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := largeFile.Truncate((512 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	_ = largeFile.Close()
	locked := signingInput(t, []byte("locked"))
	lock, err := os.Open(locked)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{root, empty, link, fifo, large, locked, filepath.Join(root, "missing")} {
		if out, err := runClient(t, session, input); err == nil {
			t.Fatalf("accepted %s: %s", input, out)
		}
	}
}

func TestClientCancellationCleansPartialOutput(t *testing.T) {
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receiveFile(t, r, []byte("original"))
		w.Header().Set("Content-Length", "100000")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-SHA256", strings.Repeat("a", 64))
		_, _ = w.Write(bytes.Repeat([]byte("a"), 8192))
		_ = http.NewResponseController(w).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	session, _ := startProxy(t, New(&testTokens{}, upstream.Client()), upstream.URL)
	defer session.Close()
	input := signingInput(t, []byte("original"))
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := clientCommand(t, ctx, session, input)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("signing did not start")
	}
	// Wait until the client is receiving into its temporary file, not just parsing headers.
	for {
		files, _ := filepath.Glob(filepath.Join(filepath.Dir(input), ".ebs-sign-*"))
		if len(files) > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no temporary output")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || !strings.Contains(output.String(), "cancelled") {
		t.Fatalf("cancellation: %v %s", err, output.String())
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(input), ".ebs-sign-*"))
	if len(files) != 0 {
		t.Fatalf("partial output remains: %v", files)
	}
	if _, err := os.Stat(input + ".sig"); !os.IsNotExist(err) {
		t.Fatal("cancelled operation produced signature")
	}
}
