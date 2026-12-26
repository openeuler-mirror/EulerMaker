package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"artifact-manager/pkg/auth"
	"artifact-manager/pkg/fileutil"
	"artifact-manager/pkg/upload"
)

const (
	maxPartHeaders     = 16
	maxHeaderLineSize  = 8 << 10  // 8 KiB
	maxPartHeaderBytes = 32 << 10 // 32 KiB
)

func method(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", 405)
}

func token(r *http.Request) (string, error) {
	v := strings.Fields(r.Header.Get("Authorization"))
	if len(v) != 2 || v[0] != "Bearer" {
		return "", errors.New("missing bearer token")
	}
	return v[1], nil
}

func (s *Server) identity(r *http.Request) (auth.Identity, error) {
	t, e := token(r)
	if e != nil {
		return auth.Identity{}, e
	}
	return s.auth.Authenticate(r.Context(), t)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, r *http.Request, status int, code, msg string, retry bool, d map[string]any) {
	recordFailure(r, code, nil)
	writeJSON(w, status, APIError{
		Code:      code,
		Message:   msg,
		Retryable: retry,
		RequestID: r.Header.Get("X-Request-ID"),
		Details:   d,
	})
}

func decodeJSON(rd io.Reader, max int64, v any) error {
	d := json.NewDecoder(io.LimitReader(rd, max+1))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	if e := d.Decode(&struct{}{}); e != io.EOF {
		return errors.New("trailing json")
	}
	return nil
}

func validHash(v string) bool {
	if len(v) != 64 {
		return false
	}
	_, e := hex.DecodeString(v)
	return e == nil && v == strings.ToLower(v)
}

func validIdentifier(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for _, c := range v {
		if !(c == '-' || c == '_' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return v != "." && v != ".."
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, p, j string) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Upload.Timeout)
	defer cancel()
	r = r.WithContext(ctx)
	deadline, _ := ctx.Deadline()
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(deadline); errors.Is(err, http.ErrNotSupported) {
		// Non-network handlers may not expose connection deadlines.
		body := r.Body
		stop := context.AfterFunc(ctx, func() { _ = body.Close() })
		defer stop()
	} else if err != nil {
		recordFailure(r, "", err)
		writeErr(w, r, 503, "StorageError", "cannot set upload deadline", true, nil)
		return
	}
	var a *upload.Artifact
	fail := func(status int, code, message string, retryable bool) {
		// The socket can time out before the context timer runs. Multipart
		// parsing may also wrap a read timeout as a malformed request.
		if status < 500 && !time.Now().Before(deadline) {
			status, code, message, retryable = http.StatusRequestTimeout, "UploadTimeout", "upload timed out", true
			if r.ProtoMajor == 1 {
				w.Header().Set("Connection", "close")
			}
		}
		if a != nil {
			if err := s.store.FailUpload(p, j, a, code, message); err != nil {
				recordFailure(r, "", err)
				writeErr(w, r, 503, "StorageError", "cannot persist upload failure", true, nil)
				return
			}
		}
		if code == "TokenExpired" {
			code = "Unauthorized"
		}
		writeErr(w, r, status, code, message, retryable, nil)
	}
	id, e := s.identity(r)
	if e != nil {
		recordFailure(r, "", e)
		fail(401, "Unauthorized", "invalid runner token", false)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > 128 {
		writeErr(w, r, 400, "InvalidIdempotencyKey", "invalid idempotency key", false, nil)
		return
	}
	ct, params, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || ct != "multipart/form-data" || params["boundary"] == "" {
		writeErr(w, r, 400, "InvalidMultipartRequest", "invalid multipart request", false, nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.Upload.MaxFileSize+s.cfg.Upload.MaxMetadataSize+(1<<20))
	mr := multipart.NewReader(r.Body, params["boundary"])
	mp, e := mr.NextPart()
	if e != nil || !s.validPartHeaders(mp) || mp.FormName() != "metadata" || mediaType(mp.Header.Get("Content-Type")) != "application/json" {
		fail(400, "InvalidMultipartRequest", "metadata must be first", false)
		return
	}
	var m upload.UploadMetadata
	e = decodeJSON(mp, s.cfg.Upload.MaxMetadataSize, &m)
	if e != nil || m.FileName == "" || len(m.FileName) > 255 || m.Size < 0 || m.Size > s.cfg.Upload.MaxFileSize || !validHash(m.SHA256) || (m.Category != upload.CategoryArtifact && m.Category != upload.CategoryLog) {
		fail(422, "InvalidArtifactMetadata", "invalid metadata", false)
		return
	}
	fp, e := mr.NextPart()
	if e != nil || !s.validPartHeaders(fp) || fp.FormName() != "file" || mediaType(fp.Header.Get("Content-Type")) != "application/octet-stream" {
		fail(400, "InvalidMultipartRequest", "file must be second", false)
		return
	}
	a, replay, e := s.store.BeginUpload(p, j, key, m, s.cfg.Upload.MaxJobSize)
	if e != nil {
		s.mapErr(w, r, e)
		return
	}
	if replay {
		writeJSON(w, 200, map[string]any{"artifact": a})
		return
	}
	tmp := s.store.TemporaryUploadPath(p, j, a.ID)
	f, e := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		recordFailure(r, "", e)
		fail(503, "StorageError", "storage unavailable", true)
		return
	}
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(f, h), io.LimitReader(fp, m.Size+1))
	if e == nil && n == m.Size {
		if _, err := mr.NextPart(); err != io.EOF {
			e = errors.New("invalid multipart ending")
		}
	}
	if e != nil || n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.SHA256 || !time.Now().Before(deadline) {
		_ = f.Close()
		_ = os.Remove(tmp)
		recordFailure(r, "", e)
		fail(422, "ArtifactChecksumMismatch", "file size or digest mismatch", true)
		return
	}
	// Keep the deadline for any HTTP body draining after the multipart
	// boundary. net/http resets it before reading the next request.
	if e = errors.Join(f.Sync(), f.Close()); e != nil {
		_ = os.Remove(tmp)
		recordFailure(r, "", e)
		fail(503, "StorageError", "storage unavailable", true)
		return
	}
	if time.Now().After(id.ExpiresAt) {
		_ = os.Remove(tmp)
		fail(401, "TokenExpired", "token expired", false)
		return
	}
	if e = s.store.CompleteUpload(p, j, a, tmp); e != nil {
		recordFailure(r, "", e)
		if s.store.DeferUploadRecovery(p, j, a) {
			writeErr(w, r, 503, "StorageError", "storage unavailable", true, nil)
			return
		}
		_ = os.Remove(tmp)
		fail(503, "StorageError", "storage unavailable", true)
		return
	}
	writeJSON(w, 201, map[string]any{"artifact": a})
}

func mediaType(v string) string {
	t, _, _ := mime.ParseMediaType(v)
	return t
}
func (s *Server) validPartHeaders(p *multipart.Part) bool {
	if len(p.Header) > maxPartHeaders {
		return false
	}
	var total int64
	for name, values := range p.Header {
		if len(values) != 1 && strings.EqualFold(name, "Content-Disposition") {
			return false
		}
		for _, value := range values {
			line := int64(len(name) + len(value) + 2)
			total += line
			if line > maxHeaderLineSize || strings.ContainsAny(value, "\x00\r\n") {
				return false
			}
		}
	}
	return total <= maxPartHeaderBytes
}

func (s *Server) mapErr(w http.ResponseWriter, r *http.Request, e error) {
	recordFailure(r, "", e)
	if errors.Is(e, upload.ErrJobRecovery) {
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, http.StatusServiceUnavailable, "StorageError", "job recovery failed", true, nil)
		return
	}
	var sequence *upload.LogSequenceError
	if errors.As(e, &sequence) {
		writeErr(w, r, http.StatusConflict, sequence.Code, sequence.Code, false, map[string]any{"nextSequence": sequence.NextSequence})
		return
	}
	var seal *upload.SealError
	if errors.As(e, &seal) {
		if seal.Retryable {
			w.Header().Set("Retry-After", "5")
		}
		writeErr(w, r, seal.Status, seal.Code, seal.Code, seal.Retryable, nil)
		return
	}
	var pathErr *os.PathError
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(e, &pathErr) || errors.As(e, &syntaxErr) || errors.As(e, &typeErr) || errors.Is(e, upload.ErrInvalidManifest) {
		writeErr(w, r, http.StatusInternalServerError, "StorageError", "artifact storage operation failed", true, nil)
		return
	}
	code := e.Error()
	status := 422
	if code == "JobQuotaExceeded" || code == "LogQuotaExceeded" {
		status = 413
	}
	if code == "IdempotencyConflict" || code == "ArtifactPathConflict" || code == "UploadInProgress" || code == "LogAlreadyFinalized" || code == "ManifestAlreadyCompleted" || strings.Contains(strings.ToLower(code), "conflict") {
		status = 409
	}
	writeErr(w, r, status, code, code, status >= 500, nil)
}

func (s *Server) completeManifest(w http.ResponseWriter, r *http.Request, p, j string) {
	id, e := s.identity(r)
	if e != nil {
		recordFailure(r, "", e)
		writeErr(w, r, 401, "Unauthorized", "invalid runner token", false, nil)
		return
	}
	var in upload.CompleteManifestRequest
	if decodeJSON(r.Body, 1<<20, &in) != nil {
		writeErr(w, r, 400, "InvalidRequest", "invalid request", false, nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Upload.Timeout)
	defer cancel()
	m, e := s.store.CompleteManifest(ctx, p, j, id.Name, in)
	if e != nil {
		s.mapErr(w, r, e)
		return
	}
	writeJSON(w, 200, map[string]any{
		"state": m.State, "artifactCount": len(m.Files), "digest": m.Digest,
		"uploadDigest": m.UploadDigest, "signingFingerprint": m.SigningFingerprint,
	})
}

func (s *Server) getManifest(w http.ResponseWriter, r *http.Request, p, j string) {
	m, err := s.store.GetManifest(p, j)
	if os.IsNotExist(err) {
		writeErr(w, r, 404, "NotFound", "manifest not found", false, nil)
		return
	}
	if err != nil {
		s.mapErr(w, r, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, p, j string) {
	cat := upload.Category(r.URL.Query().Get("category"))
	items, err := s.store.ListArtifacts(p, j, cat)
	if err != nil {
		if errors.Is(err, upload.ErrJobRecovery) {
			s.mapErr(w, r, err)
			return
		}
		recordFailure(r, "", err)
		writeErr(w, r, http.StatusInternalServerError, "StorageError", "read artifact metadata failed", true, nil)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) download(w http.ResponseWriter, r *http.Request, project, job, id string) {
	a, err := s.store.GetJobArtifact(project, job, id)
	if err != nil && !os.IsNotExist(err) {
		s.mapErr(w, r, err)
		return
	}
	if err != nil || a.State != upload.Completed {
		writeErr(w, r, 404, "NotFound", "artifact not found", false, nil)
		return
	}
	if strings.HasPrefix(a.StorageKey, filepath.ToSlash(filepath.Join("artifacts", project, "jobs", job, ".signed"))+"/") {
		if err := fileutil.VerifyFile(s.store.ArtifactPath(a), a.Size, a.SHA256); err != nil {
			recordFailure(r, "", err)
			writeErr(w, r, 503, "StorageError", "sealed artifact content unavailable", true, nil)
			return
		}
	}
	f, e := os.Open(s.store.ArtifactPath(a))
	if e != nil {
		writeErr(w, r, 404, "NotFound", "artifact content not found", false, nil)
		return
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Size() != a.Size {
		recordFailure(r, "", e)
		writeErr(w, r, 503, "StorageError", "artifact content unavailable", true, nil)
		return
	}
	w.Header().Set("ETag", `"`+a.SHA256+`"`)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", a.FileName))
	w.Header().Set("Content-Type", a.ContentType)
	http.ServeContent(w, r, a.FileName, st.ModTime(), f)
}
