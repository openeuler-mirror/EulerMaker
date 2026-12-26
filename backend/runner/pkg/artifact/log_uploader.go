package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ebs-runner/pkg/gateway"
)

type LogRemote interface {
	LogStatus(context.Context, string, string) (LogStatus, error)
	AppendLog(context.Context, string, string, int64, string, []byte) (AppendLogResult, error)
	CompleteLog(context.Context, string, string, string, CompleteLogInput) (CompletedLog, error)
}

type JobLogSink interface {
	io.Writer
	Sync() error
	Complete(context.Context) (CompletedLog, error)
	Abort()
}

type JobLogSinkFactory interface {
	Open(gateway.JobResource) (JobLogSink, error)
}

type LogFactory struct {
	Remote          LogRemote
	RootDir         string
	ChunkSize       int64
	FlushInterval   time.Duration
	SpoolLimit      int64
	RetryMaxBackoff time.Duration
}

type logSpoolFile interface {
	io.Writer
	io.ReaderAt
	io.Closer
	Sync() error
}

type artifactLogSink struct {
	remote                         LogRemote
	project, job                   string
	chunkSize, spoolLimit          int64
	flushInterval, retryMaxBackoff time.Duration
	dir                            string

	mu           sync.Mutex
	file         logSpoolFile
	produced     int64
	durable      int64
	nextSequence int64
	closing      bool
	closed       bool
	wake         chan struct{}
	done         chan struct{}
	cancel       context.CancelFunc
	workerErr    error
}

func (f *LogFactory) Open(job gateway.JobResource) (JobLogSink, error) {
	if f.Remote == nil {
		return nil, fmt.Errorf("artifact log remote is required")
	}
	if !ValidLocalPathSegment(job.Metadata.Name) {
		return nil, fmt.Errorf("invalid job name for log spool")
	}
	project := job.Metadata.Namespace
	if project == "" {
		project = "default"
	}
	dir := filepath.Join(f.RootDir, "logs", filepath.Clean(project), filepath.Clean(job.Metadata.Name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log spool: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(dir, "combined.log"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log spool: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return nil, fmt.Errorf("sync log spool: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &artifactLogSink{remote: f.Remote, project: project, job: job.Metadata.Name,
		chunkSize: f.ChunkSize, spoolLimit: f.SpoolLimit, flushInterval: f.FlushInterval,
		retryMaxBackoff: f.RetryMaxBackoff, dir: dir, file: file, produced: info.Size(), durable: info.Size(),
		wake: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel}
	if s.chunkSize <= 0 {
		s.chunkSize = 256 << 10
	}
	if s.spoolLimit <= 0 {
		s.spoolLimit = 4 << 30
	}
	if s.flushInterval <= 0 {
		s.flushInterval = 500 * time.Millisecond
	}
	if s.retryMaxBackoff <= 0 {
		s.retryMaxBackoff = 30 * time.Second
	}
	go s.run(ctx, info.Size())
	return s, nil
}

func (s *artifactLogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.closing || s.closed {
		s.mu.Unlock()
		return 0, errors.New("log sink is closed")
	}
	if s.produced+int64(len(p)) > s.spoolLimit {
		s.mu.Unlock()
		return 0, fmt.Errorf("log spool limit %d exceeded", s.spoolLimit)
	}
	n, err := s.file.Write(p)
	s.produced += int64(n)
	s.mu.Unlock()
	if err == nil {
		s.signal()
	}
	return n, err
}

// Sync makes the collected body durable without waiting for the remote service.
func (s *artifactLogSink) Sync() error { return s.syncSpool() }

// syncSpool captures the durable boundary under the same lock as Write.
func (s *artifactLogSink) syncSpool() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.durable == s.produced {
		return nil
	}
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("sync log spool: %w", err)
	}
	s.durable = s.produced
	return nil
}

func (s *artifactLogSink) Complete(ctx context.Context) (CompletedLog, error) {
	s.mu.Lock()
	if !s.closing {
		s.closing = true
		s.signal()
	}
	s.mu.Unlock()
	select {
	case <-s.done:
	case <-ctx.Done():
		s.Abort()
		return CompletedLog{}, ctx.Err()
	}
	if s.workerErr != nil {
		return CompletedLog{}, s.workerErr
	}

	sum, size, err := hashFile(filepath.Join(s.dir, "combined.log"))
	if err != nil {
		return CompletedLog{}, err
	}
	last := s.nextSequence - 1
	key := s.job + "-log-complete"
	result, err := s.completeWithRetry(ctx, key, CompleteLogInput{Stream: "combined", LastSequence: last, Size: size, SHA256: sum})
	if err != nil {
		return CompletedLog{}, err
	}
	if result.State != "Completed" || result.ArtifactID == "" || result.Size != size || result.SHA256 != sum {
		return CompletedLog{}, errors.New("completed log receipt does not match local spool")
	}
	s.closeSpool()
	return result, nil
}

func (s *artifactLogSink) Abort() {
	s.cancel()
	<-s.done
	s.closeSpool()
}

func (s *artifactLogSink) run(ctx context.Context, initialSize int64) {
	defer close(s.done)
	status, err := s.statusWithRetry(ctx)
	if err != nil {
		s.setWorkerErr(fmt.Errorf("query log status: %w", err))
		return
	}
	if status.State != "Open" && status.State != "Completed" {
		s.setWorkerErr(fmt.Errorf("cannot resume log in state %q", status.State))
		return
	}
	// Bytes collected after Open cannot replace a missing prefix from the previous run.
	if status.CommittedBytes < 0 || status.CommittedBytes > initialSize || status.NextSequence < 0 ||
		status.NextSequence > status.CommittedBytes || (status.NextSequence == 0 && status.CommittedBytes != 0) {
		s.setWorkerErr(fmt.Errorf("invalid remote log progress: sequence %d, offset %d, local spool %d", status.NextSequence, status.CommittedBytes, initialSize))
		return
	}
	s.nextSequence = status.NextSequence
	if status.State == "Completed" {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		sum, size, err := hashFile(filepath.Join(s.dir, "combined.log"))
		if err != nil || status.FinalSize == nil || *status.FinalSize != size || status.FinalSHA256 != sum || status.CommittedBytes != size {
			s.setWorkerErr(errors.New("completed remote log does not match local spool"))
		}
		return
	}
	offset := status.CommittedBytes

	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()
	for {
		flushPartial := false
		select {
		case <-ctx.Done():
			s.setWorkerErr(ctx.Err())
			return
		case <-ticker.C:
			flushPartial = true
		case <-s.wake:
		}
		for {
			s.mu.Lock()
			available := s.produced - offset
			closing := s.closing
			s.mu.Unlock()
			if available == 0 {
				if closing {
					return
				}
				break
			}
			if available < s.chunkSize && !closing && !flushPartial {
				break
			}
			size := available
			if size > s.chunkSize {
				size = s.chunkSize
			}
			data := make([]byte, size)
			if _, err := s.file.ReadAt(data, offset); err != nil {
				s.setWorkerErr(fmt.Errorf("read log spool: %w", err))
				return
			}
			h := sha256.Sum256(data)
			sum := hex.EncodeToString(h[:])
			if err := s.syncSpool(); err != nil {
				s.setWorkerErr(err)
				return
			}
			if err := s.appendWithRetry(ctx, s.nextSequence, offset+size, sum, data); err != nil {
				s.setWorkerErr(err)
				return
			}
			offset += size
			s.nextSequence++
		}
	}
}

func (s *artifactLogSink) appendWithRetry(ctx context.Context, seq, end int64, sum string, data []byte) error {
	backoff := 200 * time.Millisecond
	for {
		ack, err := s.remote.AppendLog(ctx, s.project, s.job, seq, sum, data)
		if err == nil {
			if ack.AcceptedSequence == seq && ack.NextSequence == seq+1 && ack.CommittedBytes == end {
				return nil
			}
			status, err := s.statusWithRetry(ctx)
			if err != nil {
				return fmt.Errorf("confirm log progress: %w", err)
			}
			if status.State != "Open" || status.NextSequence != seq+1 || status.CommittedBytes != end {
				return fmt.Errorf("unconfirmed log chunk %d at offset %d", seq, end)
			}
			return nil
		}
		if !retryableArtifactError(err) {
			return err
		}
		if err := waitForRetry(ctx, retryDelay(err, backoff)); err != nil {
			return err
		}
		backoff = nextBackoff(backoff, s.retryMaxBackoff)
	}
}

func (s *artifactLogSink) statusWithRetry(ctx context.Context) (LogStatus, error) {
	backoff := 200 * time.Millisecond
	for {
		status, err := s.remote.LogStatus(ctx, s.project, s.job)
		if err == nil {
			return status, nil
		}
		if !retryableArtifactError(err) {
			return LogStatus{}, err
		}
		if err := waitForRetry(ctx, retryDelay(err, backoff)); err != nil {
			return LogStatus{}, err
		}
		backoff = nextBackoff(backoff, s.retryMaxBackoff)
	}
}

func (s *artifactLogSink) completeWithRetry(ctx context.Context, key string, input CompleteLogInput) (CompletedLog, error) {
	backoff := 200 * time.Millisecond
	for {
		result, err := s.remote.CompleteLog(ctx, s.project, s.job, key, input)
		if err == nil {
			return result, nil
		}
		if !retryableArtifactError(err) {
			return CompletedLog{}, err
		}
		if err := waitForRetry(ctx, retryDelay(err, backoff)); err != nil {
			return CompletedLog{}, err
		}
		backoff = nextBackoff(backoff, s.retryMaxBackoff)
	}
}

func retryableArtifactError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	var apiErr APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable || apiErr.StatusCode >= 500 || apiErr.StatusCode == 429 ||
			(apiErr.StatusCode == 409 && apiErr.Code == "UploadInProgress")
	}
	var gatewayErr gateway.StatusError
	if errors.As(err, &gatewayErr) {
		return gatewayErr.Code == 429 || gatewayErr.Code >= 500
	}
	// url.Error also implements net.Error for permanent URL/TLS failures.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return retryableArtifactError(urlErr.Err)
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func retryDelay(err error, fallback time.Duration) time.Duration {
	var apiErr APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > fallback {
		return apiErr.RetryAfter
	}
	var gatewayErr gateway.StatusError
	if errors.As(err, &gatewayErr) && gatewayErr.RetryAfter > fallback {
		return gatewayErr.RetryAfter
	}
	return fallback
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func nextBackoff(current, maximum time.Duration) time.Duration {
	current *= 2
	if current > maximum {
		return maximum
	}
	return current
}

func (s *artifactLogSink) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *artifactLogSink) setWorkerErr(err error) {
	s.mu.Lock()
	if s.workerErr == nil {
		s.workerErr = err
	}
	s.mu.Unlock()
}

func (s *artifactLogSink) closeSpool() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	_ = s.file.Close()
}

func writeAtomicFile(final string, data []byte) error {
	temporary := final + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temporary, final)
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}
