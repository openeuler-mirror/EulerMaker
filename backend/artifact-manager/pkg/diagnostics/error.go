package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"k8s.io/klog/v2"
)

type safeError struct {
	message string
	cause   error
}

func (e *safeError) Error() string {
	if cause := Cause(e.cause); cause != "" {
		return e.message + ": " + cause
	}
	return e.message
}

func (e *safeError) Unwrap() error { return e.cause }

// NewError marks a code-controlled diagnostic as safe to log. Never pass request,
// configuration values, file contents or external error text as the message.
func NewError(message string) error {
	return &safeError{message: message}
}

// Wrap adds a code-controlled operation description while redacting the cause.
// It preserves the error chain for errors.Is/As; message follows NewError's rules.
func Wrap(message string, err error) error {
	if err == nil {
		return nil
	}
	return &safeError{message: message, cause: err}
}

// LogError preserves the caller's location and omits cause when no safe detail is available.
func LogError(err error, message string, fields ...any) {
	if cause := Cause(err); cause != "" {
		fields = append(fields, "cause", cause)
	}
	klog.ErrorSDepth(1, nil, message, fields...)
}

// Cause reports system failures without copying URLs, filenames, command output or arbitrary error text.
func Cause(err error) string {
	if err == nil {
		return ""
	}
	var safe *safeError
	if errors.As(err, &safe) {
		return safe.Error()
	}
	if errors.Is(err, context.Canceled) {
		return "context canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context deadline exceeded"
	}
	var path *os.PathError
	if errors.As(err, &path) {
		operation := "filesystem " + Code(path.Op)
		if cause := Cause(path.Err); cause != "" {
			return operation + ": " + cause
		}
		return operation
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("command exited with code %d", exit.ExitCode())
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "executable not found"
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return "invalid JSON syntax"
	}
	var valueType *json.UnmarshalTypeError
	if errors.As(err, &valueType) {
		return "invalid JSON field type"
	}
	for _, known := range []error{io.EOF, io.ErrUnexpectedEOF, os.ErrNotExist, os.ErrPermission, os.ErrDeadlineExceeded} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	// Unknown errors can contain upstream responses or uploaded content.
	return ""
}

// Code accepts protocol error identifiers, not free-form messages.
func Code(value string) string {
	if value == "" || len(value) > 80 {
		return "UnknownError"
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return "UnknownError"
		}
	}
	return value
}
