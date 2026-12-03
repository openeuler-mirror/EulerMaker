package server

import (
	"context"
	"net/http"
	"time"
)

func (s *Server) deleteJobData(w http.ResponseWriter, r *http.Request, project, job string) {
	if !validIdentifier(project) || !validIdentifier(job) {
		writeErr(w, r, http.StatusBadRequest, "InvalidRequest", "invalid project or job name", false, nil)
		return
	}
	if r.ContentLength != 0 {
		writeErr(w, r, http.StatusBadRequest, "InvalidRequest", "request body is not allowed", false, nil)
		return
	}
	remove := func() error { return s.store.DeleteJob(project, job) }
	var err error
	if s.files != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		err = s.files.CleanupJob(ctx, project, job, remove)
	} else {
		err = remove()
	}
	if err != nil {
		recordFailure(r, "", err)
		w.Header().Set("Retry-After", "5")
		writeErr(w, r, http.StatusServiceUnavailable, "JobDataCleanupFailed", "failed to delete job data", true, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
