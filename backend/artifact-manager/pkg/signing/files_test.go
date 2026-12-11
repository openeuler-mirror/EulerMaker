package signing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"artifact-manager/pkg/diagnostics"
)

func TestFileSignerStartupDiagnostics(t *testing.T) {
	signer := fileSignerFixture(t, "exit 0")
	for _, test := range []struct {
		name, config, want string
	}{
		{"syntax", "password = 'secret-token", "load --signatrust-config: invalid Signatrust TOML"},
		{"server", "password = 'secret-token'", "load --signatrust-config: Signatrust server configuration is required"},
		{"workers", "[server]\npassword = 'secret-token'", "load --signatrust-config: Signatrust worker_threads, buffer_size and max_concurrency must be positive integers"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(signer.configPath, []byte(test.config), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := NewFileSigner(signer.configPath)
			if got := diagnostics.Cause(err); got != test.want || strings.Contains(got, "secret-token") {
				t.Fatalf("file signing startup diagnostic = %q", got)
			}
		})
	}
	t.Setenv("PATH", t.TempDir())
	_, err := NewFileSigner(signer.configPath)
	if got := diagnostics.Cause(err); got != "find Signatrust client executable: executable not found" {
		t.Fatalf("missing client diagnostic = %q", got)
	}
}

const successfulFileSummary = "[2026-12-02T00:00:00Z INFO  client::client::cmd::add] Successfully signed 1 files failed 0 files"

func fileSignerFixture(t *testing.T, script string) *FileSigner {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "client"), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "client.toml")
	if err := os.WriteFile(config, []byte("worker_threads = 1\nbuffer_size = 1024\nmax_concurrency = 1\nworking_dir = '/original'\n[server]\nhost = 'https://signing.example'\nca_cert = 'certs/ca.pem'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	s, err := NewFileSigner(config)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFileSignerParametersAndPrivateConfig(t *testing.T) {
	for _, kind := range []string{"efi", "kernel-module", "ima-digestlist"} {
		t.Run(kind, func(t *testing.T) {
			fileType, signType := "kernel-module", "cms"
			if kind == "efi" {
				fileType, signType = "efi-image", "authenticode"
			}
			s := fileSignerFixture(t, `test "$1" = --config
test "$3" = add
test "$4" = --key-name
test "$5" = custom-key
test "$6" = --key-type
test "$7" = x509
test "$8" = --file-type
test "$9" = `+fileType+`
shift 9
test "$1" = --sign-type
test "$2" = `+signType+`
test "$RUST_LOG" = info
test "$RUST_LOG_STYLE" = never
printf signed >> "$3"
printf '%s\n' '`+successfulFileSummary+`'
`)
			work := t.TempDir()
			config, err := s.configuration(work)
			if err != nil {
				t.Fatal(err)
			}
			var parsed map[string]any
			if err := toml.Unmarshal(config, &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed["working_dir"] != work || parsed["server"].(map[string]any)["ca_cert"] != filepath.Join(s.workingDir, "certs/ca.pem") {
				t.Fatalf("wrong projected config: %v", parsed)
			}
			path := filepath.Join(work, "payload"+FileExtension(kind))
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.SignFile(context.Background(), path, kind, "custom-key", nil); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(path)
			if string(data) != "originalsigned" {
				t.Fatalf("output=%q", data)
			}
			if _, err := os.Stat(filepath.Join(work, "client.toml")); !os.IsNotExist(err) {
				t.Fatal("private config retained")
			}
			source, _ := os.ReadFile(s.configPath)
			if !strings.Contains(string(source), "working_dir = '/original'") {
				t.Fatal("shared configuration was changed")
			}
		})
	}
}

func TestFileSigningSummary(t *testing.T) {
	for _, test := range []struct {
		name, output string
		success      bool
	}{
		{"valid", successfulFileSummary + "\n", true},
		{"missing", "", false},
		{"wrong target", strings.Replace(successfulFileSummary, "client::cmd::add", "worker", 1), false},
		{"different client version", strings.Replace(successfulFileSummary, "INFO  client::", "INFO  signatrust_client::", 1), false},
		{"untrusted substring", "error says: " + successfulFileSummary, false},
		{"failed", strings.Replace(successfulFileSummary, "1 files failed 0", "0 files failed 1", 1), false},
		{"duplicate", successfulFileSummary + "\n" + successfulFileSummary, false},
		{"overflow", successfulFileSummary + "\n" + strings.Repeat("x", maxClientOutput), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := &boundedClientOutput{}
			n, _ := output.Write([]byte(test.output))
			if n != len(test.output) || output.Len() > maxClientOutput || output.success() != test.success {
				t.Fatalf("unexpected summary result, bytes=%d", output.Len())
			}
		})
	}
}

func TestFileSignerFailuresAndTimeout(t *testing.T) {
	for _, test := range []struct {
		name, script string
		expected     error
		timeout      time.Duration
	}{
		{"nonzero", "echo secret-token >&2\nexit 1\n", ErrFileSigning, time.Second},
		{"false success", "exit 0\n", ErrFileSigning, time.Second},
		{"failed summary with zero exit", "printf '%s\\n' '" + strings.Replace(successfulFileSummary, "1 files failed 0", "0 files failed 1", 1) + "'\nexit 0\n", ErrFileSigning, time.Second},
		{"timeout", "/bin/sleep 10\n", context.DeadlineExceeded, 30 * time.Millisecond},
		{"bad output", "for path do :; done\nrm \"$path\"\nln -s /etc/passwd \"$path\"\nprintf '%s\\n' '" + successfulFileSummary + "'\n", ErrFileOutput, time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := fileSignerFixture(t, test.script)
			work := t.TempDir()
			path := filepath.Join(work, "payload.ko")
			if err := os.WriteFile(path, []byte("input"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), test.timeout)
			defer cancel()
			start := time.Now()
			err := s.SignFile(ctx, path, "kernel-module", "key", nil)
			if !errors.Is(err, test.expected) || strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("error=%v want %v", err, test.expected)
			}
			if time.Since(start) > 2*time.Second {
				t.Fatal("canceled command did not exit promptly")
			}
			if _, err := os.Stat(filepath.Join(work, "client.toml")); !os.IsNotExist(err) {
				t.Fatal("private config retained")
			}
		})
	}
}

func TestSigningInputKeyAndWorkspace(t *testing.T) {
	for _, key := range []string{"", "-option", "key/child", "key\nsecret", strings.Repeat("a", 129)} {
		if ValidFileKey(key) {
			t.Fatalf("accepted key %q", key)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "payload.ko")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxSigningFileSize + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if !errors.Is(checkFileWork(dir), ErrFileOutput) {
		t.Fatal("oversize output accepted")
	}
	if err := os.WriteFile(path, []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(dir, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(checkFileWork(dir), ErrFileOutput) {
		t.Fatal("hard link accepted")
	}
}
