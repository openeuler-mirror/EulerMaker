package signing

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"

	"artifact-manager/pkg/diagnostics"
)

const MaxSigningFileSize int64 = 512 << 20 // 512 MiB per input/output.
const maxClientOutput = 256 << 10
const maxClientConfig = 64 << 10

var (
	ErrFileSigning = errors.New("file signing failed")
	ErrFileOutput  = errors.New("invalid signing output")
	keyNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	signingSummary = regexp.MustCompile(`^\[[^\]\r\n]* INFO +client::client::cmd::add\] Successfully signed ([0-9]+) files failed ([0-9]+) files$`)
)

// FileSigner adapts the pinned Signatrust client; RPM signing and verification remain independent.
type FileSigner struct {
	configPath string
	command    string
	workingDir string
}

func ValidFileKey(name string) bool { return keyNamePattern.MatchString(name) }

func FileExtension(kind string) string {
	switch kind {
	case "efi":
		return ".efi"
	case "kernel-module", "ima-digestlist":
		return ".ko"
	default:
		return ""
	}
}

func NewFileSigner(configPath string) (*FileSigner, error) {
	if configPath == "" {
		return nil, diagnostics.NewError("file signing requires --signatrust-config")
	}
	path, err := filepath.Abs(configPath)
	if err != nil {
		return nil, err
	}
	command, err := exec.LookPath("client")
	if err != nil {
		return nil, diagnostics.Wrap("find Signatrust client executable", err)
	}
	command, err = filepath.Abs(command)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	s := &FileSigner{configPath: path, command: command, workingDir: cwd}
	if _, err := s.configuration(cwd); err != nil {
		return nil, diagnostics.Wrap("load --signatrust-config", err)
	}
	return s, nil
}

func (s *FileSigner) configuration(work string) ([]byte, error) {
	f, err := os.Open(s.configPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxClientConfig {
		return nil, diagnostics.NewError("Signatrust configuration must be a regular file no larger than 64 KiB")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxClientConfig+1))
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if len(b) > maxClientConfig || toml.Unmarshal(b, &config) != nil {
		return nil, diagnostics.NewError("invalid Signatrust TOML")
	}
	server, ok := config["server"].(map[string]any)
	if !ok {
		return nil, diagnostics.NewError("Signatrust server configuration is required")
	}
	for _, key := range []string{"worker_threads", "buffer_size", "max_concurrency"} {
		if value, ok := config[key].(int64); !ok || value <= 0 {
			return nil, diagnostics.NewError("Signatrust worker_threads, buffer_size and max_concurrency must be positive integers")
		}
	}
	for _, key := range []string{"tls_cert", "tls_key", "ca_cert", "ca_file"} {
		if path, ok := server[key].(string); ok && path != "" && !filepath.IsAbs(path) {
			server[key] = filepath.Join(s.workingDir, path)
		}
	}
	config["working_dir"] = work
	b, err = toml.Marshal(config)
	if err != nil || len(b) > maxClientConfig {
		return nil, diagnostics.NewError("invalid Signatrust configuration size")
	}
	return b, nil
}

// SignFile changes only the request's temporary payload. lock keeps its root owned even if the parent dies.
func (s *FileSigner) SignFile(ctx context.Context, path, kind, key string, lock *os.File) error {
	if FileExtension(kind) == "" || !ValidFileKey(key) {
		return ErrFileSigning
	}
	dir := filepath.Dir(path)
	config, err := s.configuration(dir)
	if err != nil {
		return err
	}
	configPath := filepath.Join(dir, "client.toml")
	f, err := os.OpenFile(configPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(configPath)
	_, err = f.Write(config)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	fileType, signType := "kernel-module", "cms"
	if kind == "efi" {
		fileType, signType = "efi-image", "authenticode"
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	command := exec.CommandContext(ctx, s.command, "--config", configPath, "add", "--key-name", key, "--key-type", "x509", "--file-type", fileType, "--sign-type", signType, path)
	command.Dir = dir
	command.Env = append(restrictedEnv(""), "RUST_LOG=info", "RUST_LOG_STYLE=never")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if lock != nil {
		command.ExtraFiles = []*os.File{lock}
	}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	command.WaitDelay = time.Second
	output := &boundedClientOutput{}
	command.Stdout, command.Stderr = output, output
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := checkFileWork(dir); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	// Linux parent-death signals track the creating thread, not just the process.
	runtime.LockOSThread()
	err = command.Run()
	if command.Process != nil {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	runtime.UnlockOSThread()
	cause := context.Cause(ctx)
	cancel(nil)
	<-done
	if cause != nil {
		return cause
	}
	if err != nil || !output.success() {
		return ErrFileSigning
	}
	return checkFileWork(dir)
}

type boundedClientOutput struct {
	bytes.Buffer
	overflow bool
}

func (b *boundedClientOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := maxClientOutput - b.Len()
	if n > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func (b *boundedClientOutput) success() bool {
	if b.overflow {
		return false
	}
	count, success := 0, false
	for _, line := range strings.Split(b.String(), "\n") {
		match := signingSummary.FindStringSubmatch(strings.TrimSpace(line))
		if match != nil {
			count++
			success = match[1] == "1" && match[2] == "0"
		}
	}
	return count == 1 && success
}

func checkFileWork(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var size int64
	for _, entry := range entries {
		st, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
			return ErrFileOutput
		}
		if entry.Name() == "client.toml" {
			if st.Size() > maxClientConfig {
				return ErrFileOutput
			}
			continue
		}
		if st.Size() > MaxSigningFileSize {
			return ErrFileOutput
		}
		size += st.Size()
	}
	if size > 2*MaxSigningFileSize {
		return ErrFileOutput
	}
	return nil
}
