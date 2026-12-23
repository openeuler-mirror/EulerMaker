package server

import (
	"fmt"
	"io"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

type signingMetrics struct {
	active          atomic.Int64
	busy            atomic.Uint64
	failures        atomic.Uint64
	cleanupFailures atomic.Uint64
	counts          [3]atomic.Uint64
	nanoseconds     [3]atomic.Uint64
}

func (m *signingMetrics) observe(kind string, elapsed time.Duration) {
	index := 0
	switch kind {
	case "kernel-module":
		index = 1
	case "ima-digestlist":
		index = 2
	}
	m.counts[index].Add(1)
	m.nanoseconds[index].Add(uint64(elapsed))
}

func (s *Server) metrics(c *gin.Context) {
	c.Header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	m := &s.fileMetrics
	fmt.Fprintln(c.Writer, "# TYPE ebs_file_signing_active gauge")
	fmt.Fprintf(c.Writer, "ebs_file_signing_active %d\n", m.active.Load())
	fmt.Fprintln(c.Writer, "# TYPE ebs_file_signing_busy_total counter")
	fmt.Fprintf(c.Writer, "ebs_file_signing_busy_total %d\n", m.busy.Load())
	fmt.Fprintln(c.Writer, "# TYPE ebs_file_signing_failures_total counter")
	fmt.Fprintf(c.Writer, "ebs_file_signing_failures_total %d\n", m.failures.Load())
	fmt.Fprintln(c.Writer, "# TYPE ebs_file_signing_cleanup_failures_total counter")
	fmt.Fprintf(c.Writer, "ebs_file_signing_cleanup_failures_total %d\n", m.cleanupFailures.Load())
	fmt.Fprintln(c.Writer, "# TYPE ebs_file_signing_duration_seconds summary")
	for i, kind := range []string{"efi", "kernel-module", "ima-digestlist"} {
		fmt.Fprintf(c.Writer, "ebs_file_signing_duration_seconds_count{type=%q} %d\n", kind, m.counts[i].Load())
		fmt.Fprintf(c.Writer, "ebs_file_signing_duration_seconds_sum{type=%q} %g\n", kind, float64(m.nanoseconds[i].Load())/float64(time.Second))
	}

	var stat syscall.Statfs_t
	if err := syscall.Statfs(s.cfg.DataDir, &stat); err != nil {
		writeGauge(c.Writer, "ebs_artifact_storage_collect_success", 0)
		return
	}
	writeStorageMetrics(c.Writer, stat)
}

func writeStorageMetrics(w io.Writer, stat syscall.Statfs_t) {
	blockSize := uint64(stat.Bsize)
	writeGauge(w, "ebs_artifact_storage_collect_success", 1)
	writeGauge(w, "ebs_artifact_storage_capacity_bytes", stat.Blocks*blockSize)
	writeGauge(w, "ebs_artifact_storage_available_bytes", stat.Bavail*blockSize)
	writeGauge(w, "ebs_artifact_storage_inodes", stat.Files)
	writeGauge(w, "ebs_artifact_storage_inodes_free", stat.Ffree)
}

func writeGauge(w io.Writer, name string, value uint64) {
	fmt.Fprintf(w, "# TYPE %s gauge\n%s %d\n", name, name, value)
}
