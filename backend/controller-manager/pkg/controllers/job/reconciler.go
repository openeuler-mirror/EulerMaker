package job

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	ebsv1 "ebs-api/ebs/v1"
)

func (c *Controller) sync(ctx context.Context, key string) (controller.ReconcileResult, error) {
	action, identity, _ := strings.Cut(key, "/")
	project, name, err := cache.SplitMetaNamespaceKey(identity)
	if err != nil || project == "" || name == "" {
		return controller.ReconcileResult{}, controller.NewPermanentError(fmt.Errorf("invalid Job key %q", key))
	}
	switch action {
	case actionRunning:
		return c.syncRunning(ctx, identity)
	case actionArchive, actionCleanup:
		return c.syncLifecycle(ctx, action, project, name)
	default:
		return controller.ReconcileResult{}, controller.NewPermanentError(fmt.Errorf("unknown Job action %q", action))
	}
}

func (c *Controller) syncRunning(ctx context.Context, key string) (controller.ReconcileResult, error) {
	now := c.clock.Now()
	obj, exists, err := c.jobs.GetByKey(key)
	if err != nil {
		return controller.ReconcileResult{}, err
	}
	if !exists {
		c.index.remove(key)
		c.clearObservation(key)
		return controller.ReconcileResult{}, nil
	}
	job, ok := obj.(*ebsv1.Job)
	if !ok || job == nil {
		return controller.ReconcileResult{}, fmt.Errorf("unexpected Job cache object %T for %s", obj, key)
	}
	if !processable(job) {
		c.clearObservation(key)
		return controller.ReconcileResult{}, nil
	}

	runnerAvailable, recheck, err := c.runnerAvailableFromCache(job.Status.Runner, now)
	if err != nil {
		return controller.ReconcileResult{}, err
	}
	if runnerAvailable {
		c.clearObservation(key)
		return controller.ReconcileResult{RequeueAfter: recheck}, nil
	}
	observation := c.observation(key, job, now)
	remaining := observation.FirstSeen.Add(c.config.RunnerLostGracePeriod).Sub(now)
	if remaining > 0 {
		return controller.ReconcileResult{RequeueAfter: remaining}, nil
	}
	return c.failLostRunnerJob(ctx, key, job, now)
}

// Eviction prevents new assignments, but does not stop an existing execution.
// Recheck at the heartbeat deadline even when no further Runner events arrive.
func (c *Controller) runnerAvailability(runner *ebsv1.Runner, now time.Time) (bool, time.Duration, error) {
	if runner.Status.Phase != ebsv1.RunnerEvicted {
		return runner.Status.Phase == ebsv1.RunnerOnline, 0, nil
	}
	base, timeout := runner.Status.Heartbeat.Time, c.config.RunnerHeartbeatTimeout
	if runner.Status.Heartbeat.IsZero() {
		base, timeout = runner.CreationTimestamp.Time, c.config.RunnerStartupGracePeriod
	}
	if base.IsZero() {
		return false, 0, fmt.Errorf("evicted Runner %s has neither heartbeat nor creation timestamp", runner.Name)
	}
	remaining := base.Add(timeout).Sub(now)
	if remaining <= 0 {
		return false, 0, nil
	}
	if remaining > timeout {
		remaining = timeout
	}
	return true, remaining, nil
}

func (c *Controller) runnerAvailableFromCache(name string, now time.Time) (bool, time.Duration, error) {
	obj, exists, err := c.runners.GetByKey(name)
	if err != nil || !exists {
		return false, 0, err
	}
	runner, ok := obj.(*ebsv1.Runner)
	if !ok || runner == nil {
		return false, 0, fmt.Errorf("unexpected Runner cache object %T for %s", obj, name)
	}
	return c.runnerAvailability(runner, now)
}

func (c *Controller) failLostRunnerJob(ctx context.Context, key string, cached *ebsv1.Job, now time.Time) (controller.ReconcileResult, error) {
	latest, err := c.client.GetJob(ctx, cached.Namespace, cached.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			c.clearObservation(key)
			return controller.ReconcileResult{}, nil
		}
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if latest.UID != cached.UID || !processable(latest) || latest.Status.Runner != cached.Status.Runner {
		c.clearObservation(key)
		return controller.ReconcileResult{}, nil
	}
	if available, recheck, err := c.runnerAvailableFromCache(latest.Status.Runner, now); err != nil {
		return controller.ReconcileResult{}, err
	} else if available {
		c.clearObservation(key)
		return controller.ReconcileResult{RequeueAfter: recheck}, nil
	}
	authoritative, err := c.client.GetRunner(ctx, latest.Status.Runner)
	if err != nil && !apierrors.IsNotFound(err) {
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if err == nil {
		available, recheck, healthErr := c.runnerAvailability(authoritative, now)
		if healthErr != nil {
			return controller.ReconcileResult{}, healthErr
		}
		if available {
			c.clearObservation(key)
			log.Printf("controller=%s key=%s uid=%s runner=%s reason=RunnerRecovered", Name, key, latest.UID, latest.Status.Runner)
			return controller.ReconcileResult{RequeueAfter: recheck}, nil
		}
	}

	request := latest.DeepCopy()
	request.Status.Phase = ebsv1.JobFailed
	request.Status.EndTime = metav1.NewTime(now.UTC())
	request.Status.Message = fmt.Sprintf("runner %s is unavailable after %s grace period", latest.Status.Runner, c.config.RunnerLostGracePeriod)
	_, err = c.client.UpdateJobStatus(ctx, request)
	if err == nil {
		c.clearObservation(key)
		runnerLostFailures.Inc()
		log.Printf("controller=%s key=%s uid=%s runner=%s phase=%s resourceVersion=%s reason=RunnerLost", Name, key, latest.UID, latest.Status.Runner, latest.Status.Phase, latest.ResourceVersion)
		return controller.ReconcileResult{}, nil
	}
	return c.handleStatusWriteError(ctx, key, latest, err)
}

func (c *Controller) handleStatusWriteError(ctx context.Context, key string, request *ebsv1.Job, err error) (controller.ReconcileResult, error) {
	var writeErr *clientpkg.WriteError
	if !errors.As(err, &writeErr) || writeErr.Outcome == clientpkg.WriteUnknown {
		statusUpdateUnknown.Inc()
		return c.confirmUnknownStatus(ctx, key, request, err)
	}
	if writeErr.Outcome == clientpkg.WriteNotSent {
		if temporaryNotSent(writeErr.Err) {
			return controller.ReconcileResult{}, err
		}
		return controller.ReconcileResult{}, controller.NewPermanentError(err)
	}
	switch writeErr.StatusCode {
	case http.StatusNotFound:
		c.clearObservation(key)
		return controller.ReconcileResult{}, nil
	case http.StatusConflict, http.StatusPreconditionFailed:
		statusUpdateConflicts.Inc()
		return controller.ReconcileResult{Requeue: true}, nil
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return controller.ReconcileResult{}, err
	case http.StatusUnauthorized, http.StatusForbidden:
		return controller.ReconcileResult{}, controller.NewPermanentError(err)
	default:
		if writeErr.StatusCode >= 500 {
			return controller.ReconcileResult{}, err
		}
		return controller.ReconcileResult{}, controller.NewPermanentError(err)
	}
}

func (c *Controller) confirmUnknownStatus(ctx context.Context, key string, request *ebsv1.Job, original error) (controller.ReconcileResult, error) {
	if ctx.Err() != nil {
		return controller.ReconcileResult{}, ctx.Err()
	}
	latest, err := c.client.GetJob(ctx, request.Namespace, request.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			c.clearObservation(key)
			return controller.ReconcileResult{}, nil
		}
		log.Printf("controller=%s key=%s reason=StatusWriteUnknown writeError=%v confirmError=%v", Name, key, original, err)
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if latest.UID != request.UID || !processable(latest) || latest.Status.Runner != request.Status.Runner {
		c.clearObservation(key)
		return controller.ReconcileResult{}, nil
	}
	return controller.ReconcileResult{Requeue: true}, nil
}

func classifyReadError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return err
	}
	code := int(status.Status().Code)
	if code == http.StatusUnauthorized || code == http.StatusForbidden || (code >= 300 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests) {
		return controller.NewPermanentError(err)
	}
	return err
}

func temporaryNotSent(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary())
}
