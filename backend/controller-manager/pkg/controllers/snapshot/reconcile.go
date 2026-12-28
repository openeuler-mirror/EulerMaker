package snapshot

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/source"
	ebsv1 "ebs-api/ebs/v1"
)

var errPackagesRetryable = errors.New("Snapshot contains retryable package failures")

type trackerChange struct {
	repo  string
	count int
}

func (c *Controller) sync(ctx context.Context, key string) (controller.ReconcileResult, error) {
	namespace, name, ok := splitKey(key)
	if !ok {
		return controller.ReconcileResult{}, controller.NewPermanentError(fmt.Errorf("invalid Snapshot key %q", key))
	}
	snapshot, err := c.client.GetSnapshot(ctx, namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			c.failures.clearObject(key)
			return controller.ReconcileResult{}, nil
		}
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	c.failures.observe(key, snapshot.UID)
	if snapshot.DeletionTimestamp != nil || (snapshot.Status.Phase != ebsv1.SnapshotPending && snapshot.Status.Phase != ebsv1.SnapshotProcessing) {
		c.failures.clearUID(snapshot.UID)
		return controller.ReconcileResult{}, nil
	}
	if snapshot.Status.Phase == ebsv1.SnapshotPending {
		updated, err := c.advancePhase(ctx, snapshot)
		if err != nil {
			if apierrors.IsNotFound(err) {
				c.failures.clearUID(snapshot.UID)
				return controller.ReconcileResult{}, nil
			}
			if apierrors.IsConflict(err) {
				conflictRequeues.Inc()
				return controller.ReconcileResult{Requeue: true}, nil
			}
			if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
				authFailures.Inc()
				return controller.ReconcileResult{}, controller.NewPermanentError(err)
			}
			return c.handleWriteError(ctx, err, nil, nil)
		}
		snapshot = updated
	}
	build, err := c.client.GetBuild(ctx, namespace, name)
	if err != nil {
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if build.DeletionTimestamp != nil {
		c.failures.clearUID(snapshot.UID)
		return controller.ReconcileResult{}, nil
	}
	targets, missing := c.pendingTargets(snapshot, build)
	// The spec and existing status entries are read-only throughout the round.
	intent := *snapshot
	intent.Status.Conditions = slices.Clone(snapshot.Status.Conditions)
	if len(snapshot.Spec.PackageRepos) == 0 {
		setCondition(&intent.Status.Conditions, metav1.Condition{Type: "InvalidPackageRepos", Status: metav1.ConditionTrue, Reason: "NoPackageRepos", Message: "Snapshot contains no package repositories"}, c.clock.Now())
	} else {
		removeCondition(&intent.Status.Conditions, "InvalidPackageRepos")
	}
	if len(missing) > 0 {
		setCondition(&intent.Status.Conditions, metav1.Condition{Type: "TargetPackagesNotFound", Status: metav1.ConditionTrue, Reason: "TargetPackagesNotFound", Message: sanitize("target packages not found: " + strings.Join(missing, ", "))}, c.clock.Now())
	} else {
		removeCondition(&intent.Status.Conditions, "TargetPackagesNotFound")
	}
	results, err := c.resolveAll(ctx, snapshot, targets)
	if err != nil {
		return controller.ReconcileResult{}, err
	}
	merged := c.mergeResults(&intent, results)
	if merged.complete {
		intent.Status.Phase = ebsv1.SnapshotActive
	}
	postResult := controller.ReconcileResult{}
	var postErr error
	if intent.Status.Phase != ebsv1.SnapshotActive {
		if merged.waiting {
			postResult.RequeueAfter = c.config.SyncRequeueDelay
		} else if merged.failed {
			postErr = errPackagesRetryable
		} else {
			postResult.Requeue = true
		}
	}
	finish := func() (controller.ReconcileResult, error) {
		c.applyTrackerChanges(snapshot.UID, merged.tracker)
		if intent.Status.Phase == ebsv1.SnapshotActive {
			c.failures.clearUID(snapshot.UID)
		}
		return postResult, postErr
	}
	// As before, initializing a nil status map counts as a write.
	packagesChanged := snapshot.Status.PackageRepoStatuses == nil || len(merged.changed) != 0
	if !packagesChanged && snapshot.Status.Phase == intent.Status.Phase && reflect.DeepEqual(snapshot.Status.Conditions, intent.Status.Conditions) {
		return finish()
	}
	confirmed := func() (controller.ReconcileResult, error) {
		c.recordStatus(snapshot, &intent, merged.changed)
		return finish()
	}
	_, err = c.client.UpdateSnapshotStatus(ctx, &intent)
	if err != nil {
		return c.handleWriteError(ctx, err, &intent, confirmed)
	}
	return confirmed()
}

func (c *Controller) advancePhase(ctx context.Context, snapshot *ebsv1.Snapshot) (*ebsv1.Snapshot, error) {
	request := *snapshot
	request.Status.Phase = ebsv1.SnapshotProcessing
	updated, err := c.client.UpdateSnapshotStatus(ctx, &request)
	if err == nil {
		c.recordStatus(snapshot, updated, nil)
		return updated, nil
	}
	var writeErr *clientpkg.WriteError
	if !errors.As(err, &writeErr) {
		return nil, err
	}
	if writeErr.Outcome == clientpkg.WriteRejected && writeErr.StatusCode == 404 {
		c.failures.clearUID(request.UID)
	}
	if writeErr.Outcome != clientpkg.WriteUnknown {
		return nil, err
	}
	unknownWrites.Inc()
	latest, getErr := c.client.GetSnapshot(ctx, request.Namespace, request.Name)
	if getErr != nil {
		return nil, classifyReadError(getErr)
	}
	if latest.UID != request.UID {
		return nil, apierrors.NewNotFound(source.SnapshotsGVR.GroupResource(), request.Name)
	}
	if statusEquivalent(latest.Status, request.Status) {
		c.recordStatus(snapshot, latest, nil)
		return latest, nil
	}
	return nil, apierrors.NewConflict(source.SnapshotsGVR.GroupResource(), request.Name, err)
}

func (c *Controller) handleWriteError(ctx context.Context, err error, intent *ebsv1.Snapshot, confirmed func() (controller.ReconcileResult, error)) (controller.ReconcileResult, error) {
	if ctx.Err() != nil {
		return controller.ReconcileResult{}, ctx.Err()
	}
	var writeErr *clientpkg.WriteError
	if !errors.As(err, &writeErr) {
		return controller.ReconcileResult{}, err
	}
	if writeErr.Outcome == clientpkg.WriteUnknown && intent != nil {
		unknownWrites.Inc()
		latest, getErr := c.client.GetSnapshot(ctx, intent.Namespace, intent.Name)
		if apierrors.IsNotFound(getErr) {
			c.failures.clearUID(intent.UID)
			return controller.ReconcileResult{}, nil
		}
		if getErr != nil {
			return controller.ReconcileResult{}, classifyReadError(getErr)
		}
		if latest.UID != intent.UID {
			c.failures.clearUID(intent.UID)
			return controller.ReconcileResult{}, nil
		}
		if statusEquivalent(latest.Status, intent.Status) {
			return confirmed()
		}
		return controller.ReconcileResult{Requeue: true}, nil
	}
	if writeErr.Outcome == clientpkg.WriteRejected {
		switch writeErr.StatusCode {
		case 404:
			if intent != nil {
				c.failures.clearUID(intent.UID)
			}
			return controller.ReconcileResult{}, nil
		case 409, 412:
			conflictRequeues.Inc()
			return controller.ReconcileResult{Requeue: true}, nil
		case 408, 429:
			return controller.ReconcileResult{}, err
		}
		if writeErr.StatusCode < 500 || writeErr.StatusCode >= 600 {
			if writeErr.StatusCode == 401 || writeErr.StatusCode == 403 {
				authFailures.Inc()
			}
			return controller.ReconcileResult{}, controller.NewPermanentError(err)
		}
	}
	if writeErr.Outcome == clientpkg.WriteNotSent {
		var networkError net.Error
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError) {
			return controller.ReconcileResult{}, err
		}
		return controller.ReconcileResult{}, controller.NewPermanentError(err)
	}
	return controller.ReconcileResult{}, err
}

func classifyReadError(err error) error {
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		authFailures.Inc()
		return controller.NewPermanentError(err)
	}
	return err
}

func splitKey(key string) (string, string, bool) {
	parts := strings.Split(key, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (c *Controller) pendingTargets(snapshot *ebsv1.Snapshot, build *ebsv1.Build) ([]int, []string) {
	var wanted map[string]struct{}
	if build.Spec.BuildType == ebsv1.BuildTypeSingle {
		wanted = make(map[string]struct{}, len(build.Spec.Packages))
		for _, seed := range build.Spec.Packages {
			wanted[ebsv1.SpecResultRepo(seed)] = struct{}{}
		}
	}
	var targets []int
	for i, repo := range snapshot.Spec.PackageRepos {
		if wanted != nil {
			if _, ok := wanted[repo.Name]; !ok {
				continue
			}
			delete(wanted, repo.Name)
		}
		if repoComplete(snapshot.Status.PackageRepoStatuses[repo.Name]) {
			c.failures.set(snapshot.UID, repo.Name, 0)
			continue
		}
		targets = append(targets, i)
	}
	var missing []string
	for name := range wanted {
		missing = append(missing, name)
	}
	sort.Strings(missing)
	return targets, missing
}

func repoComplete(status ebsv1.PackageRepoStatus) bool {
	return status.SourcesReady() || status.Error != nil && !status.Error.Retryable
}

func (c *Controller) applyTrackerChanges(uid types.UID, changes []trackerChange) {
	for _, change := range changes {
		c.failures.set(uid, change.repo, change.count)
	}
}

func sanitize(value string) string {
	value = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	if utf8.RuneCountInString(value) <= 200 {
		return value
	}
	runes := []rune(value)
	return string(runes[:200])
}

func setCondition(conditions *[]metav1.Condition, desired metav1.Condition, now time.Time) {
	for i := range *conditions {
		if (*conditions)[i].Type == desired.Type {
			if (*conditions)[i].Status != desired.Status {
				desired.LastTransitionTime = metav1.NewTime(now)
			} else {
				desired.LastTransitionTime = (*conditions)[i].LastTransitionTime
			}
			(*conditions)[i] = desired
			return
		}
	}
	desired.LastTransitionTime = metav1.NewTime(now)
	*conditions = append(*conditions, desired)
}

func removeCondition(conditions *[]metav1.Condition, conditionType string) {
	result := (*conditions)[:0]
	for _, condition := range *conditions {
		if condition.Type != conditionType {
			result = append(result, condition)
		}
	}
	*conditions = result
}

func statusEquivalent(a, b ebsv1.SnapshotStatus) bool {
	if a.Phase != b.Phase || !reflect.DeepEqual(normalizeStatuses(a.PackageRepoStatuses), normalizeStatuses(b.PackageRepoStatuses)) {
		return false
	}
	return reflect.DeepEqual(normalizeConditions(a.Conditions), normalizeConditions(b.Conditions))
}

func normalizeStatuses(value map[string]ebsv1.PackageRepoStatus) map[string]ebsv1.PackageRepoStatus {
	if len(value) == 0 {
		return map[string]ebsv1.PackageRepoStatus{}
	}
	return value
}

type comparableCondition struct{ Type, Status, Reason, Message string }

func normalizeConditions(value []metav1.Condition) []comparableCondition {
	result := make([]comparableCondition, 0, len(value))
	for _, item := range value {
		result = append(result, comparableCondition{item.Type, string(item.Status), item.Reason, item.Message})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Type < result[j].Type })
	return result
}
