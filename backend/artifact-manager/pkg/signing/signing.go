package signing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"artifact-manager/pkg/diagnostics"
)

const (
	Disabled   = "disabled"
	LocalGPG   = "local-gpg"
	Signatrust = "signatrust"
)

var ErrVerification = errors.New("RPM signature verification failed")

var signatureOK = regexp.MustCompile(`(?im)^\s*(?:Header\s+)?V[34]\s+[^\n:]*Signature[^\n:]*:\s*OK\s*$`)

type Config struct {
	Mode              string
	PublicKey         string
	GPGHome           string
	SignatrustConfig  string
	SignatrustKeyName string
	Timeout           time.Duration
	Workers           int
}

type Signer struct {
	config      Config
	fingerprint string
	dbPath      string
}

func New(config Config) (*Signer, error) {
	if config.Mode == "" {
		config.Mode = Disabled
	}
	s := &Signer{config: config}
	if config.Mode == Disabled {
		return s, nil
	}
	if config.Timeout <= 0 || config.PublicKey == "" {
		return nil, diagnostics.NewError("RPM signing requires --release-public-key and a positive --rpm-signing-timeout")
	}
	switch config.Mode {
	case LocalGPG:
		if config.GPGHome == "" {
			return nil, diagnostics.NewError("local RPM signing requires --rpm-signing-gpg-home")
		}
		if err := checkDirectory(config.GPGHome); err != nil {
			return nil, diagnostics.Wrap("check --rpm-signing-gpg-home", err)
		}
		if _, err := exec.LookPath("rpmsign"); err != nil {
			return nil, diagnostics.Wrap("find rpmsign executable", err)
		}
	case Signatrust:
		if config.SignatrustConfig == "" || config.SignatrustKeyName == "" {
			return nil, diagnostics.NewError("Signatrust requires --signatrust-config and --rpm-signing-signatrust-key-name")
		}
		if err := checkRegularFile(config.SignatrustConfig); err != nil {
			return nil, diagnostics.Wrap("check --signatrust-config", err)
		}
		if _, err := exec.LookPath("client"); err != nil {
			return nil, diagnostics.Wrap("find Signatrust client executable", err)
		}
	default:
		return nil, diagnostics.NewError("--rpm-signing-mode must be disabled, local-gpg or signatrust")
	}
	if _, err := exec.LookPath("rpmkeys"); err != nil {
		return nil, diagnostics.Wrap("find rpmkeys executable", err)
	}
	fingerprint, err := PublicKeyFingerprint(config.PublicKey)
	if err != nil {
		return nil, err
	}
	dbPath, err := os.MkdirTemp("", "artifact-rpm-keyring-")
	if err != nil {
		return nil, diagnostics.Wrap("create temporary RPM keyring", err)
	}
	s.dbPath = dbPath
	command := exec.Command("rpmkeys", "--dbpath", dbPath, "--import", config.PublicKey)
	command.Env = restrictedEnv("")
	if err := command.Run(); err != nil {
		_ = s.Close()
		return nil, diagnostics.Wrap("import RPM signing public key with rpmkeys", err)
	}
	s.fingerprint = fingerprint
	return s, nil
}

func (s *Signer) Fingerprint() string { return s.fingerprint }

func (s *Signer) Close() error {
	if s == nil || s.dbPath == "" {
		return nil
	}
	return os.RemoveAll(s.dbPath)
}

func (s *Signer) Sign(ctx context.Context, path string) error {
	if s == nil || s.config.Mode == Disabled {
		return errors.New("RPM signing is disabled")
	}
	ctx, cancel := context.WithTimeout(ctx, s.config.Timeout)
	defer cancel()
	var command *exec.Cmd
	switch s.config.Mode {
	case LocalGPG:
		command = exec.CommandContext(ctx, "rpmsign", "-D", "_gpg_name "+s.fingerprint, "--resign", path)
		command.Env = restrictedEnv(s.config.GPGHome)
	case Signatrust:
		command = exec.CommandContext(ctx, "client", "--config", s.config.SignatrustConfig, "add", "--key-name", s.config.SignatrustKeyName, "--file-type", "rpm", "--key-type", "pgp", path)
		command.Env = restrictedEnv("")
	}
	if err := command.Run(); err != nil {
		return fmt.Errorf("RPM signing command failed: %w", err)
	}
	return s.Verify(ctx, path)
}

func (s *Signer) Verify(ctx context.Context, path string) error {
	if s == nil || s.fingerprint == "" {
		return errors.New("RPM signing verifier is unavailable")
	}
	command := exec.CommandContext(ctx, "rpmkeys", "--dbpath", s.dbPath, "--checksig", "--verbose", path)
	command.Env = restrictedEnv("")
	output, err := command.CombinedOutput()
	if err != nil || !signatureOK.Match(output) || strings.Contains(string(output), "NOKEY") || strings.Contains(string(output), "NOT OK") {
		return ErrVerification
	}
	return nil
}

func PublicKeyFingerprint(path string) (string, error) {
	if err := checkRegularFile(path); err != nil {
		return "", diagnostics.Wrap("check --release-public-key", err)
	}
	if _, err := exec.LookPath("gpg"); err != nil {
		return "", diagnostics.Wrap("find gpg executable", err)
	}
	home, err := os.MkdirTemp("", "artifact-gpg-key-read-")
	if err != nil {
		return "", diagnostics.Wrap("create temporary GPG home", err)
	}
	defer os.RemoveAll(home)
	command := exec.Command("gpg", "--batch", "--no-options", "--homedir", home, "--with-colons", "--show-keys", path)
	command.Env = restrictedEnv("")
	output, err := command.Output()
	if err != nil {
		return "", diagnostics.Wrap("read RPM signing public key with gpg", err)
	}
	var fingerprint string
	wantFingerprint := false
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 10 {
			continue
		}
		switch fields[0] {
		case "pub":
			if fingerprint != "" {
				return "", diagnostics.NewError("RPM signing public key contains multiple keys")
			}
			wantFingerprint = true
		case "fpr":
			if wantFingerprint {
				fingerprint = strings.ToLower(fields[9])
				wantFingerprint = false
			}
		}
	}
	if len(fingerprint) < 40 {
		return "", diagnostics.NewError("RPM signing public key has no full fingerprint")
	}
	return fingerprint, nil
}

func checkDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return diagnostics.NewError("not a directory")
	}
	return nil
}

func checkRegularFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return diagnostics.NewError("not a regular file")
	}
	return nil
}

func restrictedEnv(gpgHome string) []string {
	env := []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "LC_ALL=C"}
	if gpgHome != "" {
		env = append(env, "GNUPGHOME="+filepath.Clean(gpgHome))
	}
	return env
}
