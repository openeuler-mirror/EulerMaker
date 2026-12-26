package upload

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"artifact-manager/pkg/fileutil"
)

const logDedupeWindow = 1024

type LogSequenceError struct {
	Code         string
	NextSequence int64
}

func (e *LogSequenceError) Error() string { return e.Code }

func (s *Store) LogPaths(p, j string) (string, string, string) {
	dir := filepath.Join(s.root, "artifacts", p, "jobs", j, "logs")
	return filepath.Join(dir, "combined.log"),
		filepath.Join(dir, ".combined.index.jsonl"), filepath.Join(dir, ".combined.json")
}

// loadLog requires the Job lock: interrupted writes may need recovery before use.
func (s *Store) loadLog(p, j string) (*LogStream, error) {
	if _, err := s.recoverJob(p, j); err != nil {
		return nil, err
	}
	l, err := s.readLog(p, j)
	if err != nil {
		return nil, err
	}
	k := logKey(p, j, "combined")
	s.mu.RLock()
	_, interrupted := s.logRecovery[k]
	s.mu.RUnlock()
	if interrupted || l.State == LogFinalizing {
		if err := s.recoverLog(l, nil); err != nil {
			return l, fmt.Errorf("%w: recover Job log: %w", ErrJobRecovery, err)
		}
		s.markLogRecovery(k, false)
	}
	return l, nil
}

// readLog reads metadata without initiating recovery; the caller holds the Job lock.
func (s *Store) readLog(p, j string) (*LogStream, error) {
	for _, part := range []string{p, j} {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\\x00") {
			return nil, errors.New("invalid log location")
		}
	}
	_, _, meta := s.LogPaths(p, j)
	data, err := os.ReadFile(meta)
	if err != nil {
		return nil, err
	}
	var l LogStream
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, err
	}
	if l.Project != p || l.JobName != j || l.Stream != "combined" {
		return nil, errors.New("log identity mismatch")
	}
	return &l, nil
}

func (s *Store) loadOrNewLog(p, j, runner string) (*LogStream, bool, error) {
	l, err := s.loadLog(p, j)
	if l != nil || !os.IsNotExist(err) {
		return l, false, err
	}
	now := time.Now().UTC()
	return &LogStream{
		SchemaVersion: 1,
		Project:       p,
		JobName:       j,
		RunnerName:    runner,
		Stream:        "combined",
		State:         LogOpen,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, true, nil
}

// Persist the first accepted request's identity before touching the body or index.
func (s *Store) persistNewLog(l *LogStream) error {
	_, _, meta := s.LogPaths(l.Project, l.JobName)
	if err := fileutil.AtomicJSON(meta, l); err != nil {
		return err
	}
	s.markJobRecovered(l.Project, l.JobName)
	return nil
}

func (s *Store) recoverLog(l *LogStream, artifacts map[string]*Artifact) error {
	body, index, meta := s.LogPaths(l.Project, l.JobName)
	if l.State == LogFailed {
		return nil
	}
	if (l.State == LogFinalizing || l.State == LogCompleted) && l.ArtifactID != "" {
		// Update the first-access scan in place so sealing sees the recovered log.
		a := artifacts[l.ArtifactID]
		var err error
		if a == nil {
			a, err = s.readArtifact(l.Project, l.JobName, l.ArtifactID)
		}
		if err == nil {
			err = fileutil.VerifyFile(s.ArtifactPath(a), a.Size, a.SHA256)
		}
		if fileutil.IsVerificationIOError(err) {
			return err
		}
		if err == nil {
			if l.State == LogCompleted {
				return nil
			}
			now := time.Now().UTC()
			a.State, a.UpdatedAt, a.CompletedAt = Completed, now, &now
			l.State, l.UpdatedAt, l.CompletedAt = LogCompleted, now, &now
			if err := s.persistArtifact(l.Project, l.JobName, a); err != nil {
				return err
			}
			return fileutil.AtomicJSON(meta, l)
		}
		if l.State == LogFinalizing {
			if _, err := os.Stat(body); err == nil {
				l.State, l.ArtifactID, l.FinalSize, l.FinalSHA256 = LogOpen, "", nil, ""
				return fileutil.AtomicJSON(meta, l)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		l.State = LogFailed
		l.Failure = &FailureInfo{
			Code:      "Corrupted",
			Message:   "completed log artifact is missing or invalid",
			Retryable: false,
			Time:      time.Now().UTC(),
		}
		return fileutil.AtomicJSON(meta, l)
	}
	data, err := os.ReadFile(index)
	if os.IsNotExist(err) {
		data = nil
	} else if err != nil {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		if cut := strings.LastIndexByte(string(data), '\n'); cut >= 0 {
			data = data[:cut+1]
		} else {
			data = nil
		}
		if err := os.WriteFile(index, data, 0640); err != nil {
			return err
		}
	}
	var offset, next int64
	for _, line := range bytesLines(data) {
		var rec LogChunkRecord
		if json.Unmarshal(line, &rec) != nil || rec.Sequence != next || rec.StartOffset != offset || rec.Size < 0 {
			l.State = LogFailed
			l.Failure = &FailureInfo{Code: "Corrupted", Message: "invalid log index", Retryable: false, Time: time.Now().UTC()}
			return fileutil.AtomicJSON(meta, l)
		}
		next++
		offset += rec.Size
	}
	st, err := os.Stat(body)
	if os.IsNotExist(err) && offset == 0 {
		return nil
	}
	if os.IsNotExist(err) {
		l.State = LogFailed
		l.Failure = &FailureInfo{
			Code:      "Corrupted",
			Message:   "log body is missing",
			Retryable: false,
			Time:      time.Now().UTC(),
		}
		return fileutil.AtomicJSON(meta, l)
	}
	if err != nil {
		return err
	}
	if st.Size() < offset {
		l.State = LogFailed
		l.Failure = &FailureInfo{
			Code:      "Corrupted",
			Message:   "log body is shorter than its index",
			Retryable: false,
			Time:      time.Now().UTC(),
		}
		return fileutil.AtomicJSON(meta, l)
	}
	if l.State == LogOpen && st.Size() > offset {
		if err := os.Truncate(body, offset); err != nil {
			return err
		}
	}
	if l.State == LogOpen && (l.NextSequence != next || l.CommittedBytes != offset) {
		l.NextSequence, l.CommittedBytes, l.UpdatedAt = next, offset, time.Now().UTC()
		return fileutil.AtomicJSON(meta, l)
	}
	return nil
}

func bytesLines(data []byte) [][]byte {
	var lines [][]byte
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		if i > 0 {
			lines = append(lines, data[:i])
		}
		data = data[i+1:]
	}
	return lines
}

func (s *Store) AppendLog(p, j, runner string, seq int64, data []byte, sum string, maxLogSize int64) (*LogStream, error) {
	unlock := s.lockJob(p, j)
	defer unlock()
	l, fresh, err := s.loadOrNewLog(p, j, runner)
	if err != nil {
		return nil, err
	}
	if l.RunnerName != runner {
		return nil, errors.New("JobIdentityConflict")
	}
	if l.State != LogOpen {
		return nil, errors.New("LogAlreadyFinalized")
	}
	body, index, meta := s.LogPaths(p, j)
	if seq > l.NextSequence {
		return nil, &LogSequenceError{Code: "SequenceGap", NextSequence: l.NextSequence}
	}
	if seq < l.NextSequence {
		if seq >= 0 && seq >= l.NextSequence-logDedupeWindow {
			rec, err := findLogRecord(index, seq)
			if err != nil {
				return nil, err
			}
			if rec.Size == int64(len(data)) && rec.SHA256 == sum {
				return l, nil
			}
		}
		return nil, &LogSequenceError{Code: "SequenceConflict", NextSequence: l.NextSequence}
	}
	// A replay consumes no space, even when the stream has reached its limit.
	if l.CommittedBytes > maxLogSize || int64(len(data)) > maxLogSize-l.CommittedBytes {
		return nil, errors.New("LogQuotaExceeded")
	}
	if fresh {
		if err := s.persistNewLog(l); err != nil {
			return nil, err
		}
	}
	// Keep only a recovery marker on failure, never the LogStream metadata.
	k := logKey(p, j, "combined")
	s.markLogRecovery(k, true)
	f, e := os.OpenFile(body, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0640)
	if e != nil {
		return nil, e
	}
	n, e := f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	f.Close()
	if e != nil {
		return nil, e
	}
	rec := LogChunkRecord{Sequence: seq, StartOffset: l.CommittedBytes, Size: int64(n), SHA256: sum}
	ix, e := os.OpenFile(index, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0640)
	if e != nil {
		return nil, e
	}
	e = json.NewEncoder(ix).Encode(rec)
	if e == nil {
		e = ix.Sync()
	}
	ix.Close()
	if e != nil {
		return nil, e
	}
	l.NextSequence++
	l.CommittedBytes += int64(n)
	l.UpdatedAt = time.Now().UTC()
	if e = fileutil.AtomicJSON(meta, l); e != nil {
		return nil, e
	}
	s.markLogRecovery(k, false)
	s.publish(k, LogEvent{Sequence: seq, Data: append([]byte(nil), data...)})
	return l, nil
}

func findLogRecord(path string, seq int64) (LogChunkRecord, error) {
	f, e := os.Open(path)
	if e != nil {
		return LogChunkRecord{}, e
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r LogChunkRecord
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Sequence == seq {
			return r, nil
		}
	}
	if err := sc.Err(); err != nil {
		return LogChunkRecord{}, err
	}
	return LogChunkRecord{}, fmt.Errorf("%w: missing committed log record", ErrJobRecovery)
}

func (s *Store) ReplayLog(p, j string, after int64, limit int) ([]LogEvent, int64, error) {
	unlock := s.lockJob(p, j)
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	l, err := s.loadLog(p, j)
	if err != nil {
		return nil, 0, err
	}
	first := l.NextSequence - int64(limit)
	if first < 0 {
		first = 0
	}
	if after+1 < first {
		return nil, l.NextSequence, errors.New("ReplayWindowExceeded")
	}
	body, index, _ := s.LogPaths(p, j)
	if l.State == LogCompleted && l.ArtifactID != "" {
		a, err := s.readArtifact(p, j, l.ArtifactID)
		if err != nil {
			return nil, l.NextSequence, err
		}
		body = s.ArtifactPath(a)
	}
	bf, err := os.Open(body)
	if err != nil {
		return nil, l.NextSequence, err
	}
	defer bf.Close()
	ix, err := os.Open(index)
	if err != nil {
		return nil, l.NextSequence, err
	}
	defer ix.Close()
	// Open both files under the Job lock, then read only this committed snapshot.
	// Append/rename/unlink cannot change the committed prefix of these open files.
	unlock()
	unlock = nil
	var out []LogEvent
	sc := bufio.NewScanner(ix)
	for remaining := l.NextSequence; remaining > 0 && sc.Scan(); remaining-- {
		var rec LogChunkRecord
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			return nil, l.NextSequence, errors.New("corrupted index")
		}
		if rec.Sequence <= after {
			continue
		}
		data := make([]byte, rec.Size)
		if _, err := bf.ReadAt(data, rec.StartOffset); err != nil {
			return nil, l.NextSequence, err
		}
		out = append(out, LogEvent{Sequence: rec.Sequence, Data: data})
	}
	return out, l.NextSequence, sc.Err()
}

func (s *Store) GetLog(p, j string) (*LogStream, error) {
	unlock := s.lockJob(p, j)
	defer unlock()
	return s.loadLog(p, j)
}

// OpenLog pins the body matching this metadata snapshot before completion can rename it.
// The caller closes the file and reads at most CommittedBytes without holding a Job lock.
func (s *Store) OpenLog(p, j string) (*os.File, *LogStream, error) {
	unlock := s.lockJob(p, j)
	defer unlock()
	l, err := s.loadLog(p, j)
	if err != nil {
		return nil, nil, err
	}
	body, _, _ := s.LogPaths(p, j)
	if l.State == LogCompleted {
		a, err := s.readArtifact(p, j, l.ArtifactID)
		if err != nil {
			return nil, nil, err
		}
		body = s.ArtifactPath(a)
	}
	f, err := os.Open(body)
	return f, l, err
}

func (s *Store) Subscribe(p, j string) (chan LogEvent, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := logKey(p, j, "combined")
	ch := make(chan LogEvent, 64)
	if s.subscribers[k] == nil {
		s.subscribers[k] = map[chan LogEvent]struct{}{}
	}
	s.subscribers[k][ch] = struct{}{}
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, exists := s.subscribers[k][ch]; exists {
			delete(s.subscribers[k], ch)
			close(ch)
		}
		if len(s.subscribers[k]) == 0 {
			delete(s.subscribers, k)
		}
	}
}

func (s *Store) markLogRecovery(key string, interrupted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if interrupted {
		s.logRecovery[key] = struct{}{}
	} else {
		delete(s.logRecovery, key)
	}
}

func (s *Store) publish(k string, e LogEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subscribers[k] {
		select {
		case ch <- e:
		default:
			delete(s.subscribers[k], ch)
			close(ch)
		}
	}
	if len(s.subscribers[k]) == 0 {
		delete(s.subscribers, k)
	}
}

func (s *Store) CompleteLog(p, j, runner string, r CompleteLogRequest) (*Artifact, error) {
	unlock := s.lockJob(p, j)
	defer unlock()
	k := logKey(p, j, "combined")
	l, fresh, err := s.loadOrNewLog(p, j, runner)
	if err != nil {
		return nil, err
	}
	if l.State == LogCompleted {
		if r.Stream != "combined" || l.NextSequence != r.LastSequence+1 || l.FinalSize == nil || *l.FinalSize != r.Size || l.FinalSHA256 != r.SHA256 {
			return nil, errors.New("LogCompletionConflict")
		}
		return s.readArtifact(p, j, l.ArtifactID)
	}
	if l.State != LogOpen {
		return nil, errors.New("LogAlreadyFinalized")
	}
	manifest, err := s.readManifest(p, j)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if manifest != nil {
		return nil, errors.New("ManifestAlreadyCompleted")
	}
	seal, err := s.readSeal(p, j)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if seal != nil {
		return nil, &SealError{"ManifestSealing", 409, false}
	}
	if r.Stream != "combined" || l.NextSequence != r.LastSequence+1 || l.CommittedBytes != r.Size {
		return nil, errors.New("log mismatch")
	}
	if fresh {
		if err := s.persistNewLog(l); err != nil {
			return nil, err
		}
	}
	body, _, meta := s.LogPaths(p, j)
	e := fileutil.VerifyFile(body, r.Size, r.SHA256)
	if os.IsNotExist(e) && r.Size == 0 {
		if e = os.MkdirAll(filepath.Dir(body), 0750); e == nil {
			e = os.WriteFile(body, nil, 0640)
		}
		if e == nil {
			e = fileutil.VerifyFile(body, r.Size, r.SHA256)
		}
	}
	if errors.Is(e, fileutil.ErrContentMismatch) {
		return nil, errors.New("log digest mismatch")
	}
	if e != nil {
		return nil, e
	}
	artifacts, err := s.readJobArtifacts(p, j)
	if err != nil {
		return nil, err
	}
	for _, existing := range artifacts {
		if existing.RelativePath == "logs/container.log" && existing.State == Completed {
			return nil, errors.New("ArtifactPathConflict")
		}
	}
	now := time.Now().UTC()
	id := fileutil.NewID("art")
	a := &Artifact{
		SchemaVersion: 1,
		ID:            id,
		Category:      CategoryLog,
		FileName:      "container.log",
		RelativePath:  "logs/container.log",
		ContentType:   "text/plain",
		Size:          r.Size,
		SHA256:        r.SHA256,
		StorageKey:    filepath.ToSlash(filepath.Join("artifacts", p, "jobs", j, "logs/container.log")),
		State:         Pending,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	final := s.ArtifactPath(a)
	if e = os.MkdirAll(filepath.Dir(final), 0750); e != nil {
		return nil, e
	}
	s.markLogRecovery(k, true)
	l.State, l.ArtifactID, l.FinalSize, l.FinalSHA256, l.UpdatedAt = LogFinalizing, id, &r.Size, r.SHA256, now
	if e = s.persistArtifact(p, j, a); e != nil {
		return nil, e
	}
	if e = fileutil.AtomicJSON(meta, l); e != nil {
		return nil, e
	}
	if e = os.Rename(body, final); e != nil {
		return nil, e
	}
	a.State, a.CompletedAt = Completed, &now
	if e = s.persistArtifact(p, j, a); e != nil {
		return nil, e
	}
	l.State = LogCompleted
	l.ArtifactID = id
	l.FinalSize = &r.Size
	l.FinalSHA256 = r.SHA256
	l.CompletedAt = &now
	l.UpdatedAt = now
	if e = fileutil.AtomicJSON(meta, l); e != nil {
		return nil, e
	}
	s.markLogRecovery(k, false)
	s.publish(k, LogEvent{Complete: a})
	return a, nil
}
