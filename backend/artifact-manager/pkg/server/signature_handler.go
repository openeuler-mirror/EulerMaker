package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"k8s.io/klog/v2"

	"artifact-manager/pkg/auth"
	"artifact-manager/pkg/filesigning"
	"artifact-manager/pkg/signing"
)

type signingMetadata struct {
	Type     string `json:"type"`
	KeyName  string `json:"keyName"`
	FileName string `json:"fileName"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

type signatureError struct {
	status int
	code   string
	retry  bool
}

func (e *signatureError) Error() string { return e.code }

func (s *Server) signFile(w http.ResponseWriter, original *http.Request, project, job string) {
	klog.V(2).InfoS("File signing request started", "project", project, "job", job)
	w.Header().Set("Cache-Control", "private, no-store")
	if s.files == nil {
		writeErr(w, original, 503, "FileSigningDisabled", "file signing is disabled", false, nil)
		return
	}
	ctx, cancel := context.WithTimeout(original.Context(), filesigning.RequestTimeout)
	defer cancel()
	r := original.WithContext(ctx)
	body := original.Body
	rc := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	if err := rc.SetReadDeadline(deadline); err != nil {
		s.signatureFailure(w, r, filesigning.ErrStorage)
		return
	}
	if err := rc.SetWriteDeadline(deadline); err != nil {
		s.signatureFailure(w, r, filesigning.ErrStorage)
		return
	}
	interrupt := func(ctx context.Context) func() {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(done)
			_ = rc.SetReadDeadline(time.Now())
			_ = rc.SetWriteDeadline(time.Now())
			_ = body.Close()
		})
		return func() {
			if !stop() {
				<-done
			}
		}
	}
	stop := interrupt(ctx)
	defer func() {
		stop()
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})
	}()
	credential, err := token(r)
	if err != nil {
		s.signatureFailure(w, r, &signatureError{401, "Unauthorized", false})
		return
	}
	identity, err := s.auth.Authenticate(ctx, credential)
	if err != nil {
		if errors.Is(err, auth.ErrGatewayUnavailable) {
			err = &signatureError{503, "SigningDependencyUnavailable", true}
		} else {
			err = &signatureError{401, "Unauthorized", false}
		}
		s.signatureFailure(w, r, err)
		return
	}
	checker := s.auth.(auth.SigningAuthorizer)
	uid, err := checker.CheckSigningJob(ctx, credential, identity, project, job, "")
	if err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, signing.MaxSigningFileSize+s.cfg.Upload.MaxMetadataSize+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		s.signatureFailure(w, r, &signatureError{400, "InvalidMultipartRequest", false})
		return
	}
	metadata, err := s.readSigningMetadata(mr)
	if err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	request, err := s.files.Begin(ctx, project, job)
	if err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	stopRequest := interrupt(request.Context)
	s.fileMetrics.active.Add(1)
	defer func() {
		stopRequest()
		if err := request.Finish(); err != nil {
			s.fileMetrics.cleanupFailures.Add(1)
			klog.ErrorS(nil, "File signing cleanup failed", "project", project, "job", job, "code", "SigningStorageUnavailable")
		}
		s.fileMetrics.active.Add(-1)
	}()
	r = r.WithContext(request.Context)
	started := time.Now()
	outputHash := ""
	defer func() {
		s.fileMetrics.observe(metadata.Type, time.Since(started))
		code := "OK"
		if failure, ok := r.Context().Value(failureKey{}).(*requestFailure); ok && failure.code != "" {
			code = failure.code
		}
		klog.V(2).InfoS("File signing request", "requestID", r.Header.Get("X-Request-ID"), "project", project,
			"job", job, "jobUID", uid, "runner", identity.Name, "type", metadata.Type, "keyName", metadata.KeyName,
			"inputSHA256", metadata.SHA256, "outputSHA256", outputHash, "duration", time.Since(started), "code", code)
	}()
	if err := s.receiveSigningFile(mr, request, metadata); err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	if _, err := checker.CheckSigningJob(r.Context(), credential, identity, project, job, uid); err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	output, size, hash, err := request.Sign(metadata.Type, metadata.KeyName)
	if err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	defer output.Close()
	if _, err := checker.CheckSigningJob(r.Context(), credential, identity, project, job, uid); err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	if err := r.Context().Err(); err != nil {
		s.signatureFailure(w, r, err)
		return
	}
	outputHash = hash
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": metadata.FileName + ".sig"}))
	w.Header().Set("X-Content-SHA256", hash)
	w.WriteHeader(http.StatusOK)
	if _, err := io.CopyN(w, output, size); err != nil {
		s.fileMetrics.failures.Add(1)
		recordFailure(r, "SigningResponseInterrupted", err)
		panic(http.ErrAbortHandler)
	}
	if err := rc.Flush(); err != nil {
		s.fileMetrics.failures.Add(1)
		recordFailure(r, "SigningResponseInterrupted", err)
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) signingPart(mr *multipart.Reader, name, contentType string) (*multipart.Part, error) {
	p, err := mr.NextRawPart()
	if err != nil || !s.validPartHeaders(p) || p.FormName() != name || mediaType(p.Header.Get("Content-Type")) != contentType ||
		len(p.Header.Values("Content-Type")) != 1 || p.Header.Get("Content-Transfer-Encoding") != "" {
		return nil, &signatureError{400, "InvalidMultipartRequest", false}
	}
	return p, nil
}

func (s *Server) readSigningMetadata(mr *multipart.Reader) (signingMetadata, error) {
	var metadata signingMetadata
	p, err := s.signingPart(mr, "metadata", "application/json")
	if err != nil {
		return metadata, err
	}
	data, err := io.ReadAll(io.LimitReader(p, s.cfg.Upload.MaxMetadataSize+1))
	if err != nil || int64(len(data)) > s.cfg.Upload.MaxMetadataSize || decodeJSON(bytes.NewReader(data), s.cfg.Upload.MaxMetadataSize, &metadata) != nil {
		return metadata, &signatureError{422, "InvalidSigningInput", false}
	}
	if metadata.Size > signing.MaxSigningFileSize {
		return metadata, &signatureError{413, "SigningFileTooLarge", false}
	}
	if signing.FileExtension(metadata.Type) == "" || !signing.ValidFileKey(metadata.KeyName) || metadata.Size <= 0 ||
		!validHash(metadata.SHA256) || !validSigningName(metadata.FileName) {
		return metadata, &signatureError{422, "InvalidSigningInput", false}
	}
	return metadata, nil
}

func validSigningName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && !strings.ContainsAny(name, "/\\") &&
		strings.IndexFunc(name, unicode.IsControl) == -1
}

func (s *Server) receiveSigningFile(mr *multipart.Reader, request *filesigning.Request, metadata signingMetadata) error {
	p, err := s.signingPart(mr, "file", "application/octet-stream")
	if err != nil {
		return err
	}
	f, err := request.CreateInput(metadata.Type)
	if err != nil {
		return filesigning.ErrStorage
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hash), io.LimitReader(p, metadata.Size+1))
	closeErr := f.Close()
	if copyErr != nil {
		var pathErr *os.PathError
		if errors.As(copyErr, &pathErr) {
			return filesigning.ErrStorage
		}
		return &signatureError{422, "SigningChecksumMismatch", false}
	}
	if closeErr != nil {
		return filesigning.ErrStorage
	}
	if n > signing.MaxSigningFileSize {
		return &signatureError{413, "SigningFileTooLarge", false}
	}
	if n != metadata.Size || hex.EncodeToString(hash.Sum(nil)) != metadata.SHA256 {
		return &signatureError{422, "SigningChecksumMismatch", false}
	}
	if _, err := mr.NextRawPart(); err != io.EOF {
		return &signatureError{400, "InvalidMultipartRequest", false}
	}
	return nil
}

func (s *Server) signatureFailure(w http.ResponseWriter, r *http.Request, err error) {
	s.fileMetrics.failures.Add(1)
	if errors.Is(err, filesigning.ErrBusy) {
		s.fileMetrics.busy.Add(1)
	}
	result := &signatureError{503, "SigningStorageUnavailable", true}
	var access *auth.SigningAccessError
	var failure *signatureError
	switch {
	case errors.Is(context.Cause(r.Context()), filesigning.ErrUnavailable), errors.Is(err, filesigning.ErrUnavailable):
		result = &signatureError{503, "SigningDependencyUnavailable", true}
	case errors.Is(context.Cause(r.Context()), filesigning.ErrStopped), errors.Is(err, filesigning.ErrStopped):
		result = &signatureError{409, "JobNotSignable", false}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(r.Context().Err(), context.DeadlineExceeded):
		result = &signatureError{504, "SigningTimeout", true}
	case errors.Is(r.Context().Err(), context.Canceled):
		recordFailure(r, "SigningCanceled", context.Canceled)
		return
	case errors.As(err, &access):
		result = &signatureError{access.Status, access.Code, access.Status == 503}
	case errors.As(err, &failure):
		result = failure
	case errors.Is(err, filesigning.ErrBusy):
		result = &signatureError{429, "SigningBusy", true}
	case errors.Is(err, signing.ErrFileSigning):
		result = &signatureError{502, "SigningFailed", false}
	case errors.Is(err, signing.ErrFileOutput):
		result = &signatureError{502, "InvalidSigningOutput", false}
	}
	if result.retry {
		w.Header().Set("Retry-After", "5")
	}
	recordFailure(r, result.code, err)
	writeErr(w, r, result.status, result.code, result.code, result.retry, nil)
}
