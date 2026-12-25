package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/klog/v2"

	"artifact-manager/pkg/diagnostics"
	"artifact-manager/pkg/server"
)

func TestServerCommandBindsOptions(t *testing.T) {
	state := klog.CaptureState()
	t.Cleanup(state.Restore)
	var got options
	cmd := newCommand(func(opts options) error {
		got = opts
		return nil
	})
	cmd.SetArgs([]string{
		"--listen=:9000", "--gateway-url=https://gateway.example", "--auth-cache-ttl=2h",
		"--max-job-size=1048576", "--log-chunk-size=131072", "--repository-workers=4",
		"--release-work-ttl=48h", "--rpm-signing-workers=3", "--v=4", "--logtostderr=true",
		"--signatrust-config=/private/client.toml", "--file-signing-enabled", "--file-signing-workers=2", "--file-signing-timeout=30s",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !klog.V(4).Enabled() || klog.V(5).Enabled() {
		t.Fatal("logging verbosity was not applied")
	}
	if got.listen != ":9000" || got.config.Gateway.URL != "https://gateway.example" || got.config.Gateway.AuthCacheTTL != 2*time.Hour ||
		got.config.Upload.MaxJobSize != 1048576 || got.config.Upload.LogChunkSize != 131072 ||
		got.config.Repository.Workers != 4 || got.config.Release.WorkTTL != 48*time.Hour || got.config.Signing.Workers != 3 {
		t.Fatalf("unexpected command options: %+v", got)
	}
	if got.config.Upload.MaxFileSize != server.DefaultConfig().Upload.MaxFileSize {
		t.Fatal("default artifact size was not retained")
	}
	if server.DefaultConfig().Signing.Workers != 8 {
		t.Fatal("default signing concurrency must be eight")
	}
	if !got.config.FileSigning.Enabled || got.config.FileSigning.Workers != 2 || got.config.FileSigning.Timeout != 30*time.Second || got.config.Signing.SignatrustConfig != "/private/client.toml" {
		t.Fatal("file signing flags were not bound")
	}
	if server.DefaultConfig().FileSigning.Enabled || server.DefaultConfig().FileSigning.Workers != 8 || server.DefaultConfig().FileSigning.Timeout != 2*time.Minute {
		t.Fatal("unexpected file signing defaults")
	}
	if got.config.Signing.SignatrustKeyName != "openeuler-default-key" {
		t.Fatalf("default Signatrust key name = %q", got.config.Signing.SignatrustKeyName)
	}
}

func TestStartupErrorsRetainSafeDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"validation", []string{"--max-file-size=0"}, "validate startup options: --max-file-size must be greater than 0"},
		{"flag type", []string{"--max-file-size=secret-token"}, "parse command-line flags"},
		{"unknown flag", []string{"--secret-token=secret-token"}, "parse command-line flags"},
		{"positional argument", []string{"secret-token"}, "validate command arguments"},
		{"signing", []string{"--rpm-signing-mode=signatrust"}, "initialize RPM signing: RPM signing requires --release-public-key"},
		{"file signing", []string{"--file-signing-enabled"}, "initialize file signing client: file signing requires --signatrust-config"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := NewServerCommand()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs(append([]string{"--data-dir=" + t.TempDir()}, test.args...))
			err := cmd.Execute()
			got := diagnostics.Cause(err)
			if err == nil || !strings.Contains(got, test.want) || strings.Contains(got+output.String(), "secret-token") {
				t.Fatalf("startup diagnostic = %q, output=%q", got, output.String())
			}
		})
	}
	t.Run("gateway CA", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "secret-token.pem")
		if err := os.WriteFile(path, []byte("secret-token"), 0600); err != nil {
			t.Fatal(err)
		}
		opts := options{config: server.DefaultConfig(), listen: ":8081", shutdownTimeout: time.Second}
		opts.config.Gateway.CA = path
		got := diagnostics.Cause(run(opts))
		if got != "initialize Gateway authentication: --gateway-ca contains no valid PEM certificates" {
			t.Fatalf("startup diagnostic = %q", got)
		}
	})
}

func TestOptionsValidation(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "defaults"},
		{name: "listen", args: []string{"--listen="}, want: "--listen must not be empty"},
		{name: "upload", args: []string{"--max-file-size=0"}, want: "--max-file-size must be greater than 0"},
		{name: "upload timeout", args: []string{"--upload-timeout=0s"}, want: "--upload-timeout must be greater than 0"},
		{name: "repository", args: []string{"--repository-workers=-1"}, want: "--repository-workers must be greater than 0"},
		{name: "release", args: []string{"--release-timeout=0s"}, want: "--release-timeout must be greater than 0"},
		{name: "signing", args: []string{"--rpm-signing-workers=0"}, want: "--rpm-signing-workers must be greater than 0"},
		{name: "file workers", args: []string{"--file-signing-workers=0"}, want: "--file-signing-workers must be greater than 0"},
		{name: "file timeout", args: []string{"--file-signing-timeout=0s"}, want: "--file-signing-timeout must be greater than 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newCommand(func(opts options) error { return opts.validate() })
			cmd.SetArgs(append([]string{}, tt.args...))
			err := cmd.Execute()
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Fatalf("validation error = %v, want %q", err, tt.want)
			}
		})
	}
}
