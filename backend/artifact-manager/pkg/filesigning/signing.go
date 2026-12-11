package filesigning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"artifact-manager/pkg/diagnostics"
	"artifact-manager/pkg/signing"
)

const (
	RequestTimeout = 10 * time.Minute
	queueCapacity  = 32
	queueTimeout   = 30 * time.Second
)

var (
	ErrBusy        = errors.New("file signing capacity exhausted")
	ErrStopped     = errors.New("job signing stopped")
	ErrUnavailable = errors.New("file signing service stopping")
	ErrStorage     = errors.New("file signing storage unavailable")
)

type Config struct {
	Enabled bool
	Workers int
	Timeout time.Duration
}

type Manager struct {
	config      Config
	signer      *signing.FileSigner
	root        *os.Root
	lock        *os.File
	mu          sync.Mutex
	active      map[*Request]struct{}
	slots       chan struct{}
	waitTimeout time.Duration
	blocked     map[string]bool
	deleting    map[string]chan struct{}
	dirty       map[string]bool
	cleanupMu   sync.Mutex
	closed      bool
	closeOnce   sync.Once
	closeErr    error
}

type Request struct {
	Context    context.Context
	manager    *Manager
	job        string
	dir        string
	cancel     context.CancelCauseFunc
	done       chan struct{}
	finishOnce sync.Once
	finishErr  error
}

func New(config Config, signer *signing.FileSigner) (*Manager, error) {
	return newManager(config, signer, filepath.Join(os.TempDir(), "ebs-file-signing"))
}

func newManager(config Config, signer *signing.FileSigner, path string) (*Manager, error) {
	if config.Workers <= 0 || config.Timeout <= 0 || signer == nil {
		return nil, diagnostics.NewError("file signing requires a signer, positive worker count and timeout")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, diagnostics.NewError("file signing root must be a private owned directory")
	}
	if err := os.Chmod(path, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	lock, err := root.OpenFile(".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		root.Close()
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		root.Close()
		return nil, diagnostics.Wrap("lock file signing root (another process may still be using it)", err)
	}
	m := &Manager{
		config: config, signer: signer, root: root, lock: lock,
		slots: make(chan struct{}, config.Workers), waitTimeout: queueTimeout,
		active: make(map[*Request]struct{}), blocked: make(map[string]bool),
		deleting: make(map[string]chan struct{}), dirty: make(map[string]bool),
	}
	entries, err := os.ReadDir(path)
	if err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "request-") {
				if err = root.RemoveAll(entry.Name()); err != nil {
					break
				}
			} else if entry.Name() != ".lock" {
				err = diagnostics.NewError("unexpected file in signing root")
				break
			}
		}
	}
	if err != nil {
		lock.Close()
		root.Close()
		return nil, err
	}
	return m, nil
}

// Begin reserves capacity before reading file bytes. Disk operations never hold the activity lock.
func (m *Manager) Begin(ctx context.Context, project, job string) (_ *Request, err error) {
	m.cleanupMu.Lock()
	cleanupErr := m.cleanPending()
	m.cleanupMu.Unlock()
	if cleanupErr != nil {
		return nil, cleanupErr
	}
	ctx, cancel := context.WithCancelCause(ctx)
	r := &Request{Context: ctx, manager: m, job: project + "/" + job, cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	switch {
	case m.closed:
		err = ErrUnavailable
	case m.blocked[r.job]:
		err = ErrStopped
	case len(m.dirty) > 0:
		err = ErrStorage
	case len(m.active) >= m.config.Workers+queueCapacity:
		err = ErrBusy
	default:
		m.active[r] = struct{}{}
	}
	m.mu.Unlock()
	if err != nil {
		cancel(err)
		return nil, err
	}
	// Track queued requests as well, so Job deletion and shutdown cancel and drain them.
	acquired := false
	defer func() {
		if err != nil {
			cancel(err)
			m.mu.Lock()
			delete(m.active, r)
			close(r.done)
			m.mu.Unlock()
			if acquired {
				<-m.slots
			}
		}
	}()
	wait, stop := context.WithTimeout(ctx, m.waitTimeout)
	defer stop()
	select {
	case m.slots <- struct{}{}:
		acquired = true
	case <-wait.Done():
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, ErrBusy
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	// A previous request may have failed cleanup while this request was waiting.
	m.mu.Lock()
	dirty := len(m.dirty) > 0
	m.mu.Unlock()
	if dirty {
		return nil, ErrStorage
	}
	path, err := os.MkdirTemp(m.root.Name(), "request-")
	if err != nil {
		return nil, ErrStorage
	}
	r.dir = filepath.Base(path)
	return r, nil
}

func (r *Request) CreateInput(kind string) (*os.File, error) {
	ext := signing.FileExtension(kind)
	if ext == "" {
		return nil, signing.ErrFileSigning
	}
	return r.manager.root.OpenFile(filepath.Join(r.dir, "payload"+ext), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

// Sign returns the already-checked open output; callers close it before Finish.
func (r *Request) Sign(kind, key string) (*os.File, int64, string, error) {
	ctx, cancel := context.WithTimeout(r.Context, r.manager.config.Timeout)
	defer cancel()
	name := filepath.Join(r.dir, "payload"+signing.FileExtension(kind))
	path := filepath.Join(r.manager.root.Name(), name)
	if err := r.manager.signer.SignFile(ctx, path, kind, key, r.manager.lock); err != nil {
		return nil, 0, "", err
	}
	f, err := r.manager.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, "", signing.ErrFileOutput
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, "", ErrStorage
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > signing.MaxSigningFileSize || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, 0, "", signing.ErrFileOutput
	}
	if err := f.Chmod(0600); err != nil {
		return nil, 0, "", ErrStorage
	}
	hash := sha256.New()
	n, err := io.Copy(hash, &contextReader{ctx: ctx, reader: io.LimitReader(f, signing.MaxSigningFileSize+1)})
	if ctx.Err() != nil {
		return nil, 0, "", ctx.Err()
	}
	if err != nil {
		return nil, 0, "", ErrStorage
	}
	if n != st.Size() {
		return nil, 0, "", signing.ErrFileOutput
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, 0, "", ErrStorage
	}
	ok = true
	return f, n, hex.EncodeToString(hash.Sum(nil)), nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func (r *Request) Finish() error {
	r.finishOnce.Do(func() {
		r.cancel(context.Canceled)
		m := r.manager
		r.finishErr = m.root.RemoveAll(r.dir)
		m.mu.Lock()
		if r.finishErr != nil {
			m.dirty[r.dir] = true
		}
		delete(m.active, r)
		close(r.done)
		m.mu.Unlock()
		<-m.slots
	})
	return r.finishErr
}

// cleanPending is called with cleanupMu held; only retired request directories are retried.
func (m *Manager) cleanPending() error {
	m.mu.Lock()
	dirs := make([]string, 0, len(m.dirty))
	for dir := range m.dirty {
		dirs = append(dirs, dir)
	}
	m.mu.Unlock()
	for _, dir := range dirs {
		if err := m.root.RemoveAll(dir); err != nil {
			return ErrStorage
		}
		m.mu.Lock()
		delete(m.dirty, dir)
		m.mu.Unlock()
	}
	return nil
}

// CleanupJob fences new requests through the caller's Job data deletion, retaining the fence on failure.
func (m *Manager) CleanupJob(ctx context.Context, project, job string, remove func() error) error {
	key := project + "/" + job
	for {
		m.mu.Lock()
		if pending := m.deleting[key]; pending != nil {
			m.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		m.blocked[key] = true
		m.deleting[key] = make(chan struct{})
		var active []*Request
		for r := range m.active {
			if r.job == key {
				active = append(active, r)
				r.cancel(ErrStopped)
			}
		}
		m.mu.Unlock()
		return m.finishJobCleanup(ctx, key, active, remove)
	}
}

func (m *Manager) finishJobCleanup(ctx context.Context, key string, active []*Request, remove func() error) (err error) {
	defer func() {
		m.mu.Lock()
		if err == nil {
			delete(m.blocked, key)
		}
		close(m.deleting[key])
		delete(m.deleting, key)
		m.mu.Unlock()
	}()
	for _, r := range active {
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.cleanupMu.Lock()
	err = m.cleanPending()
	m.cleanupMu.Unlock()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return remove()
}

// Stop cancels active I/O and processes without waiting for the HTTP server's grace period.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for r := range m.active {
		r.cancel(ErrUnavailable)
	}
}

func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.Stop()
		m.mu.Lock()
		var active []*Request
		for r := range m.active {
			active = append(active, r)
		}
		m.mu.Unlock()
		for _, r := range active {
			<-r.done
		}
		m.cleanupMu.Lock()
		defer m.cleanupMu.Unlock()
		m.closeErr = m.cleanPending()
		// Closing, rather than unlocking, retains the flock if an inherited descriptor is still alive.
		m.lock.Close()
		m.root.Close()
	})
	if m.closeErr != nil {
		return fmt.Errorf("file signing cleanup: %w", m.closeErr)
	}
	return nil
}
