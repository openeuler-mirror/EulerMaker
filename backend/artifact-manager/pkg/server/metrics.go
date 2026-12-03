package server

import (
	"fmt"
	"sync/atomic"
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
}
