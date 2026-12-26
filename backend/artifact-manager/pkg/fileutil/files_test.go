package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestVerifyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	const digest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	for _, tc := range []struct {
		name, path string
		size       int64
		sum        string
		want       error
	}{
		{"valid", path, 3, digest, nil},
		{"wrong size", path, 2, digest, ErrContentMismatch},
		{"wrong digest", path, 3, "bad", ErrContentMismatch},
		{"missing", path + ".missing", 3, digest, os.ErrNotExist},
		{"read failed", dir, 3, digest, syscall.EISDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyFile(tc.path, tc.size, tc.sum)
			if !errors.Is(err, tc.want) || IsVerificationIOError(err) != (tc.want == syscall.EISDIR) {
				t.Fatalf("VerifyFile returned %v, want %v", err, tc.want)
			}
		})
	}
	for _, cause := range []error{os.ErrPermission, syscall.EIO, syscall.ESTALE} {
		if !IsVerificationIOError(&os.PathError{Op: "read", Path: path, Err: cause}) {
			t.Errorf("expected storage error for %v", cause)
		}
	}
}
