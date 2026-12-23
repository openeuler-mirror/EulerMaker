package job

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/source"
	ebsv1 "ebs-api/ebs/v1"
)

const (
	historyScanInterval = 24 * time.Hour
	historyPageSize     = 500
)

// archiveHistory starts migration; the lifecycle loop finishes it without issuing a delete intent.
func (c *Controller) archiveHistory(ctx context.Context, job *ebsv1.Job) error {
	_, err := c.client.ArchiveJob(ctx, job.Namespace, job.Name, clientpkg.DeletePreconditions{
		UID: job.UID, ResourceVersion: job.ResourceVersion,
	})
	if err != nil {
		// An accepted request leaves a deleting Job for the lifecycle poller, including after a lost response.
		result := "unknown"
		var write *clientpkg.WriteError
		if errors.As(err, &write) && write.Outcome != clientpkg.WriteUnknown {
			result = "error"
			if write.Outcome == clientpkg.WriteRejected && (write.StatusCode == 409 || write.StatusCode == 412) {
				result = "conflict"
			}
		}
		historyArchive[result].Inc()
		return err
	}
	historyArchive["confirmed"].Inc()
	log.Printf("controller=%s key=%s/%s action=archive uid=%s resourceVersion=%s reason=HistoryJobArchived",
		Name, job.Namespace, job.Name, job.UID, job.ResourceVersion)
	return nil
}

func (c *Controller) historyAction(job *ebsv1.Job, now time.Time, oldJob bool) (string, error) {
	if !c.config.HistoryGCEnabled || !job.Status.Phase.IsTerminal() || job.DeletionTimestamp != nil {
		return "", nil
	}
	if job.Status.EndTime.IsZero() {
		historyMissingEndTime.Inc()
		log.Printf("controller=%s key=%s/%s uid=%s reason=HistoryMissingEndTime", Name, job.Namespace, job.Name, job.UID)
		return "", nil
	}
	end := job.Status.EndTime.Time
	if value, present := job.Labels[ebsv1.JobRetentionPeriodLabel]; present {
		period, err := ebsv1.ParseJobRetentionPeriod(value)
		if err != nil {
			return "", fmt.Errorf("invalid Job retention label: %w", err)
		}
		if !now.Before(end.Add(period)) {
			return "delete", nil
		}
	}
	// The global deadline only applies to the source Job, never to its archive.
	if !oldJob && !now.Before(end.Add(c.config.HistoryRetention)) {
		return c.config.HistoryAction, nil
	}
	return "", nil
}

// reconcileHistory only registers intent; lifecycle polling resumes accepted requests, including unknown writes.
func (c *Controller) reconcileHistory(ctx context.Context, cached *ebsv1.Job, now time.Time, oldJob bool) error {
	action, err := c.historyAction(cached, now, oldJob)
	if err != nil || action == "" {
		return err
	}
	latest, err := c.client.GetHistoryJob(ctx, cached.Namespace, cached.Name, oldJob)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if latest.UID != cached.UID {
		return nil
	}
	action, err = c.historyAction(latest, now, oldJob)
	if err != nil || action == "" {
		return err
	}
	if oldJob {
		state, err := c.client.GetArchiveState(ctx, latest.Namespace, latest.Name)
		if err != nil {
			return err
		}
		if state.UID != string(latest.UID) {
			return fmt.Errorf("OldJob archive UID mismatch")
		}
		if state.Phase != "Transferred" {
			return nil
		}
	}
	if err := c.checkHistoryParents(ctx, latest); err != nil {
		return err
	}
	if action == "archive" {
		if err := c.archiveHistory(ctx, latest); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("action=archive: %w", err)
		}
		return nil
	}
	if oldJob {
		err = c.client.DeleteOldJob(ctx, latest)
	} else {
		err = c.client.DeleteJob(ctx, latest.Namespace, latest.Name, clientpkg.DeletePreconditions{
			UID: latest.UID, ResourceVersion: latest.ResourceVersion,
		})
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		var write *clientpkg.WriteError
		if !errors.As(err, &write) || write.Outcome == clientpkg.WriteUnknown {
			historyDeleteUnknown.Inc()
		}
		return fmt.Errorf("action=delete: %w", err)
	}
	historyDeletionRequested.Inc()
	log.Printf("controller=%s key=%s/%s oldJob=%t uid=%s resourceVersion=%s reason=HistoryJobDeletionRequested",
		Name, latest.Namespace, latest.Name, oldJob, latest.UID, latest.ResourceVersion)
	return nil
}

// Do not move a Job still needed for result collection or remove inputs of a repository operation.
func (c *Controller) checkHistoryParents(ctx context.Context, job *ebsv1.Job) error {
	name := job.Labels[ebsv1.JobBuildNameLabel]
	if name == "" {
		return fmt.Errorf("missing parent Build label")
	}
	build, err := c.client.GetHistoryBuild(ctx, job.Namespace, name)
	if err != nil {
		return fmt.Errorf("read Build %s: %w", name, err)
	}
	if build.DeletionTimestamp != nil || !build.Status.Phase.IsTerminal() || !build.Spec.BuildType.IsValid() {
		return fmt.Errorf("Build %s deleting, unfinished or invalid", name)
	}
	info, err := c.client.GetHistoryBuildInfo(ctx, job.Namespace, name)
	if err != nil {
		return fmt.Errorf("read BuildInfo %s: %w", name, err)
	}
	if info.DeletionTimestamp != nil || !info.Status.Phase.IsTerminal() {
		return fmt.Errorf("BuildInfo %s deleting or unfinished", name)
	}
	if build.Spec.BuildType == ebsv1.BuildTypeSingle {
		return nil
	}
	repo, err := c.client.GetHistoryRpmRepo(ctx, job.Namespace, name)
	if err != nil {
		return fmt.Errorf("read RpmRepo %s: %w", name, err)
	}
	release, repository := repo.Status.Release, repo.Status.Repository
	if repo.DeletionTimestamp != nil || release == nil || release.Transition != nil || (repository != nil && repository.Transition != nil) {
		return fmt.Errorf("RpmRepo %s deleting or not drained", name)
	}
	switch release.Phase {
	case ebsv1.RpmRepoReleaseReady, ebsv1.RpmRepoReleaseFailed, ebsv1.RpmRepoReleaseSkipped:
		return nil
	default:
		return fmt.Errorf("RpmRepo %s release unfinished", name)
	}
}

// Run keeps history scanning separate from the live Job queue and waits for both on shutdown.
func (c *Controller) Run(ctx context.Context, workers int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		if c.config.HistoryGCEnabled {
			c.historyLoop(ctx)
		}
	}()
	go func() { defer loops.Done(); c.lifecycleLoop(ctx) }()
	err := c.BaseController.Run(ctx, workers)
	cancel()
	loops.Wait()
	return err
}

func (c *Controller) historyLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := c.scanHistory(ctx); err != nil && ctx.Err() == nil {
			log.Printf("controller=%s reason=HistoryScanFailed error=%v", Name, err)
		}
		timer := c.clock.NewTimer(historyScanInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
}

// scanHistory processes one page at a time without retaining historical Jobs or delayed queue entries.
func (c *Controller) scanHistory(ctx context.Context) error {
	if !c.config.HistoryGCEnabled {
		return nil
	}
	historyGCScans.Inc()
	now := c.clock.Now()
	var failures []error
	for _, query := range []struct {
		phase  ebsv1.JobPhase
		oldJob bool
	}{
		{phase: ebsv1.JobSucceeded},
		{phase: ebsv1.JobFailed},
		{phase: ebsv1.JobAborted},
		{oldJob: true},
	} {
		err := c.scanHistoryPhase(ctx, now, query.phase, query.oldJob)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("list history oldJob=%t phase=%s: %w", query.oldJob, query.phase, err))
		}
	}
	return errors.Join(failures...)
}

func (c *Controller) scanHistoryPhase(ctx context.Context, now time.Time, phase ebsv1.JobPhase, oldJob bool) error {
	token := ""
	seen := make(map[string]bool)
	resuming := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if token != "" {
			seen[token] = true
		}
		var page source.ListPage
		var err error
		if oldJob {
			page, err = c.client.ListOldJobHistoryPage(ctx, token, historyPageSize)
		} else {
			page, err = c.client.ListHistoryPage(ctx, phase, token, historyPageSize)
		}
		if err != nil {
			// A new snapshot is safe here because reconcileHistory rechecks each candidate before writing.
			if token == "" || resuming {
				return err
			}
			var status apierrors.APIStatus
			if !errors.As(err, &status) || (!apierrors.IsResourceExpired(err) && !apierrors.IsGone(err)) {
				return err
			}
			next := status.Status().Continue
			if next == "" || seen[next] {
				return err
			}
			token, resuming = next, true
			continue
		}
		resuming = false
		if seen[page.Continue] {
			return errors.New("historical Job list returned a repeated continue token")
		}
		for _, obj := range page.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			job, ok := obj.(*ebsv1.Job)
			if !ok || job == nil || job.Namespace == "" || job.Name == "" || job.UID == "" || job.ResourceVersion == "" {
				return fmt.Errorf("unexpected historical Job response: %T", obj)
			}
			if err := c.reconcileHistory(ctx, job, now, oldJob); err != nil {
				// The next daily scan rechecks current state; never retain or replay a stale delete request.
				log.Printf("controller=%s key=%s/%s oldJob=%t uid=%s reason=HistoryJobDeferred error=%v",
					Name, job.Namespace, job.Name, oldJob, job.UID, err)
			}
		}
		if page.Continue == "" {
			return nil
		}
		token = page.Continue
	}
}
