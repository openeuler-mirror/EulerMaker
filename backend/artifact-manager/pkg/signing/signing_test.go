package signing

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"artifact-manager/pkg/diagnostics"
)

func TestSigningStartupCommandDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, gpg, rpmkeys, want string
	}{
		{"read key", "echo secret-token >&2; exit 7", "exit 0", "read RPM signing public key with gpg: command exited with code 7"},
		{"import key", "printf 'pub::::::::::\\nfpr:::::::::0123456789012345678901234567890123456789:\\n'", "echo secret-token >&2; exit 9", "import RPM signing public key with rpmkeys: command exited with code 9"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, script := range map[string]string{"client": "exit 0", "gpg": test.gpg, "rpmkeys": test.rpmkeys} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			path := filepath.Join(dir, "secret-token")
			if err := os.WriteFile(path, []byte("secret-token"), 0600); err != nil {
				t.Fatal(err)
			}
			s, err := New(Config{
				Mode: Signatrust, PublicKey: path, SignatrustConfig: path,
				SignatrustKeyName: "secret-token", Timeout: time.Second,
			})
			if s != nil {
				s.Close()
			}
			if got := diagnostics.Cause(err); got != test.want || strings.Contains(got, "secret-token") {
				t.Fatalf("signing startup diagnostic = %q", got)
			}
		})
	}
}

func TestDisabledSignerDoesNotSign(t *testing.T) {
	signer, err := New(Config{Mode: Disabled})
	if err != nil {
		t.Fatal(err)
	}
	if signer.Fingerprint() != "" {
		t.Fatalf("disabled fingerprint = %q", signer.Fingerprint())
	}
	if err := signer.Sign(context.Background(), "unused.rpm"); err == nil {
		t.Fatal("disabled signer accepted a package")
	}
}

func TestSigningConfigurationRequiresKey(t *testing.T) {
	for _, mode := range []string{LocalGPG, Signatrust} {
		if _, err := New(Config{Mode: mode}); err == nil {
			t.Fatalf("%s accepted missing key", mode)
		}
	}
}

func TestPublicKeyFingerprintRejectsMalformedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "public.asc")
	if err := os.WriteFile(path, []byte("not a PGP key"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := PublicKeyFingerprint(path); err == nil {
		t.Fatal("malformed key was accepted")
	}
}

func TestSignatureOutputRequiresSignatureLine(t *testing.T) {
	good := []byte("package.rpm:\n    Header V4 RSA/SHA256 Signature, key ID abcdef01: OK\n    Payload SHA256 digest: OK\n")
	if !signatureOK.Match(good) {
		t.Fatal("valid signature line was rejected")
	}
	misleadingName := []byte("Signature-OK.rpm:\n    Header SHA256 digest: OK\n    Payload SHA256 digest: OK\n")
	if signatureOK.Match(misleadingName) {
		t.Fatal("unsigned RPM filename was treated as a signature")
	}
}
