package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestCause(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"disk full", &os.PathError{Op: "write", Path: "secret-body", Err: syscall.ENOSPC}, "filesystem write: no space left on device"},
		{"unknown filesystem cause", &os.PathError{Op: "open", Path: "private", Err: errors.New("secret-token")}, "filesystem open"},
		{"permission", fmt.Errorf("secret-body: %w", syscall.EACCES), "permission denied"},
		{"timeout", &url.Error{Op: "Get", URL: "https://secret-token@example", Err: context.DeadlineExceeded}, "context deadline exceeded"},
		{"missing executable", &exec.Error{Name: "secret-body", Err: exec.ErrNotFound}, "executable not found"},
		{"unknown", errors.New("secret-token secret-body"), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Cause(test.err); got != test.want {
				t.Fatalf("cause = %q, want %q", got, test.want)
			}
		})
	}
	cmd := exec.Command("sh", "-c", "echo secret-body >&2; exit 7")
	if got := Cause(cmd.Run()); got != "command exited with code 7" {
		t.Fatalf("command cause = %q", got)
	}
}

func TestSafeErrorContextAndRedaction(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"configuration", NewError("file signing requires --signatrust-config"), "file signing requires --signatrust-config"},
		{"nested", Wrap("initialize file signing", NewError("invalid Signatrust TOML")), "initialize file signing: invalid Signatrust TOML"},
		{"untrusted wrapper", fmt.Errorf("secret-token: %w", NewError("invalid metadata")), "invalid metadata"},
		{"unknown cause", Wrap("load configuration", errors.New("secret-token")), "load configuration"},
		{"path", Wrap("read --gateway-ca", &os.PathError{Op: "open", Path: "secret-token", Err: syscall.EACCES}), "read --gateway-ca: filesystem open: permission denied"},
		{"timeout", Wrap("initialize service", &url.Error{URL: "https://secret-token@example", Err: context.DeadlineExceeded}), "initialize service: context deadline exceeded"},
		{"JSON field", Wrap("load metadata", &json.UnmarshalTypeError{Value: "secret-token", Field: "secret-token"}), "load metadata: invalid JSON field type"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Cause(test.err); got != test.want || strings.Contains(got, "secret-token") {
				t.Fatalf("diagnostic = %q, want %q", got, test.want)
			}
		})
	}
	var syntax any
	err := json.Unmarshal([]byte(`{"secret-token":invalid}`), &syntax)
	if got := Cause(Wrap("load metadata", err)); got != "load metadata: invalid JSON syntax" {
		t.Fatal(got)
	}
	cause := &os.PathError{Op: "open", Path: "secret-token", Err: os.ErrPermission}
	err = Wrap("load configuration", cause)
	var path *os.PathError
	if !errors.Is(err, os.ErrPermission) || !errors.As(err, &path) || path != cause {
		t.Fatal("safe wrapping lost the underlying error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatal("safe error text leaked the underlying path")
	}
	if Wrap("optional operation", nil) != nil {
		t.Fatal("nil cause became an error")
	}
	cmd := exec.Command("sh", "-c", "echo secret-token >&2; exit 9")
	err = cmd.Run()
	if got := Cause(Wrap("import RPM public key", err)); got != "import RPM public key: command exited with code 9" {
		t.Fatal(got)
	}
}

func TestCode(t *testing.T) {
	if got := Code("SigningBackendUnavailable"); got != "SigningBackendUnavailable" {
		t.Fatal(got)
	}
	for _, value := range []string{"", "Bearer secret-token", "bad\nmessage", strings.Repeat("x", 81)} {
		if got := Code(value); got != "UnknownError" {
			t.Fatalf("unsafe code = %q", got)
		}
	}
}
