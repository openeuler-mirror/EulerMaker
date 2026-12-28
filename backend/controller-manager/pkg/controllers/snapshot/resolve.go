package snapshot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"sort"
	"sync"
	"time"

	"controller-manager/pkg/clients/gitserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/serviceconfig"
	ebsv1 "ebs-api/ebs/v1"
)

type resolveState string

const (
	stateResolved resolveState = "Resolved"
	stateProgress resolveState = "Progress"
	stateWaiting  resolveState = "Waiting"
	stateDeferred resolveState = "Deferred"
	stateFailed   resolveState = "Failed"
	stateSkipped  resolveState = "Skipped"
	stateFatal    resolveState = "Fatal"
)

type resolveTask struct {
	index  int
	repo   ebsv1.PackageRepo
	status ebsv1.PackageRepoStatus
}

type resolveResult struct {
	index           int
	repo            ebsv1.PackageRepo
	state           resolveState
	status          ebsv1.PackageRepoStatus
	fatal           error
	unexpectedError bool
}

var errResolveBudget = errors.New("snapshot resolve budget exhausted")

func (c *Controller) resolveAll(parent context.Context, snapshot *ebsv1.Snapshot, targets []int) ([]resolveResult, error) {
	started := c.clock.Now()
	defer func() {
		resolveBatches.Inc()
		if elapsed := c.clock.Now().Sub(started); elapsed > 0 {
			resolveDuration.Add(uint64(elapsed))
		}
	}()
	if len(targets) == 0 {
		return nil, nil
	}
	gitClient, err := serviceconfig.NewRound(c.services).GitClient(parent)
	if err != nil {
		return nil, err
	}
	budgetCtx, cancel := context.WithTimeoutCause(parent, c.config.ResolveBudget, errResolveBudget)
	defer cancel()

	// Rotate dispatch only. Each worker owns a distinct result slot in spec order.
	pivot := sort.SearchInts(targets, c.failures.cursor(snapshot.UID))
	results := make([]resolveResult, len(targets))
	var wg sync.WaitGroup
	var dispatchMu sync.Mutex
	dispatched := 0
	for range min(c.config.ResolveWorkers, len(targets)) {
		wg.Go(func() {
			for {
				dispatchMu.Lock()
				if budgetCtx.Err() != nil || dispatched == len(targets) {
					dispatchMu.Unlock()
					return
				}
				slot := (pivot + dispatched) % len(targets)
				dispatched++
				dispatchMu.Unlock()

				index := targets[slot]
				repo := effectiveRepo(snapshot.Spec.PackageRepos[index], snapshot.Spec.DefaultRef)
				task := resolveTask{index: index, repo: repo, status: snapshot.Status.PackageRepoStatuses[repo.Name]}
				results[slot] = c.resolveOne(budgetCtx, gitClient, task, snapshot.CreationTimestamp.Time)
			}
		})
	}
	wg.Wait()
	if dispatched > 0 {
		last := targets[(pivot+dispatched-1)%len(targets)]
		c.failures.setCursor(snapshot.UID, (last+1)%len(snapshot.Spec.PackageRepos))
	}
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	for i := dispatched; i < len(targets); i++ {
		slot := (pivot + i) % len(targets)
		index := targets[slot]
		repo := effectiveRepo(snapshot.Spec.PackageRepos[index], snapshot.Spec.DefaultRef)
		results[slot] = resolveResult{index: index, repo: repo, state: stateDeferred}
	}
	for _, result := range results {
		if result.unexpectedError {
			unexpectedGitErrors.Inc()
		}
		if result.state == stateFatal {
			return nil, result.fatal
		}
		switch result.state {
		case stateResolved:
			resolvedPackages.Inc()
		case stateWaiting:
			waitingPackages.Inc()
		case stateDeferred:
			deferredPackages.Inc()
		case stateFailed:
			failedPackages.Inc()
		}
	}
	return results, nil
}

func (c *Controller) resolveOne(ctx context.Context, gitClient gitserver.GitServerClient, task resolveTask, baseline time.Time) resolveResult {
	if err := ctx.Err(); err != nil {
		return c.requestFailure(ctx, task, "sync", err)
	}
	if task.status.CommitID != "" {
		return c.resolveSources(ctx, gitClient, task, baseline)
	}
	return c.resolveRepository(ctx, gitClient, task, baseline, "")
}

// refValue is the persisted file selector for an associated source, empty for direct inputs.
func (c *Controller) resolveRepository(ctx context.Context, gitClient gitserver.GitServerClient, task resolveTask, baseline time.Time, refValue string) resolveResult {
	if err := ctx.Err(); err != nil {
		return c.requestFailure(ctx, task, "sync", err)
	}
	repo := task.repo
	if repo.Ref == "" && repo.CommitID == "" && refValue == "" {
		return skippedResult(task.index, repo, ebsv1.PackageRepoValidationFailed, "repository commitID, ref and snapshot defaultRef are empty")
	}
	check, err := gitClient.CheckSynced(ctx, repo.URL, baseline)
	if err != nil {
		return c.requestFailure(ctx, task, "sync", err)
	}
	if err := ctx.Err(); err != nil {
		return c.requestFailure(ctx, task, "sync", err)
	}
	if !check.Synced {
		if err := gitClient.PublishSyncTask(ctx, repo.URL); err != nil {
			return c.requestFailure(ctx, task, "sync", err)
		}
		return resolveResult{index: task.index, repo: repo, state: stateWaiting}
	}
	var commit string
	if refValue != "" {
		commit, err = resolveSourceValue(ctx, gitClient, repo.URL, refValue)
	} else if repo.CommitID != "" {
		commit, err = gitClient.ResolveCommitID(ctx, repo.URL, repo.CommitID)
	} else {
		commit, err = gitClient.ResolveFullRef(ctx, repo.URL, repo.Ref)
	}
	if err != nil {
		result := c.requestFailure(ctx, task, "resolve", err)
		result.status.CloneURL = check.CloneURL
		return result
	}
	return resolveResult{index: task.index, repo: repo, state: stateResolved, status: ebsv1.PackageRepoStatus{CloneURL: check.CloneURL, CommitID: commit}}
}

// Only an interrupted request is deferred; a completed HTTP failure retains its
// classification even if the batch deadline expires at the same time.
func (c *Controller) requestFailure(ctx context.Context, task resolveTask, operation string, err error) resolveResult {
	if ctx.Err() != nil && (errors.Is(err, ctx.Err()) || isTimeout(err)) {
		if errors.Is(context.Cause(ctx), errResolveBudget) {
			return resolveResult{index: task.index, repo: task.repo, state: stateDeferred}
		}
		return resolveResult{index: task.index, repo: task.repo, state: stateFatal, fatal: ctx.Err()}
	}
	return c.gitFailure(task, operation, err)
}

func (c *Controller) gitFailure(task resolveTask, operation string, err error) (out resolveResult) {
	if errors.Is(err, context.Canceled) {
		return resolveResult{index: task.index, repo: task.repo, state: stateFatal, fatal: err}
	}
	kind, classified := gitErrorKind(err)
	defer func() { out.unexpectedError = !classified && !isTimeout(err) }()
	switch kind {
	case gitserver.ErrorValidation:
		return skippedResult(task.index, task.repo, ebsv1.PackageRepoValidationFailed, "git-server rejected repository input")
	case gitserver.ErrorNotFound:
		return skippedResult(task.index, task.repo, ebsv1.PackageRepoResolveFailed, "Git ref or commit was not found")
	case gitserver.ErrorPermanent:
		return resolveResult{
			index: task.index, repo: task.repo, state: stateFatal,
			fatal: controller.NewPermanentError(fmt.Errorf("git-server permanent error: %w", err)),
		}
	default:
		if isTimeout(err) {
			return failedResult(task.index, task.repo, ebsv1.PackageRepoSyncTimeout, operation+" request timed out")
		}
		code := ebsv1.PackageRepoSyncFailed
		if operation == "resolve" {
			code = ebsv1.PackageRepoResolveFailed
		}
		return failedResult(task.index, task.repo, code, operation+" request failed")
	}
}

func isTimeout(err error) bool {
	var networkError net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout())
}

type mergeSummary struct {
	tracker  []trackerChange
	changed  []string
	complete bool
	waiting  bool
	failed   bool
}

func (c *Controller) mergeResults(snapshot *ebsv1.Snapshot, results []resolveResult) mergeSummary {
	previous := snapshot.Status.PackageRepoStatuses
	if previous == nil {
		snapshot.Status.PackageRepoStatuses = make(map[string]ebsv1.PackageRepoStatus)
	}
	var accepted map[string]string
	merged := mergeSummary{complete: true, tracker: make([]trackerChange, 0, len(results))}
	for _, result := range results {
		if result.state == stateDeferred {
			merged.waiting = true
			merged.complete = false
			continue
		}
		name := result.repo.Name
		change := trackerChange{repo: name}
		remove := false
		switch result.state {
		case stateResolved, stateProgress:
			// Only a commit-bearing result needs the full, pre-merge conflict index.
			if accepted == nil {
				accepted = pinnedCommits(snapshot.Spec, previous)
			}
			identity := repoIdentity(result.repo)
			if commit, ok := accepted[identity]; ok && commit != result.status.CommitID {
				cloneURL := result.status.CloneURL
				result = skippedResult(result.index, result.repo, ebsv1.PackageRepoCommitConflict, "repository ref resolved to conflicting commits")
				result.status.CloneURL = cloneURL
			} else {
				accepted[identity] = result.status.CommitID
			}
		case stateWaiting:
			merged.waiting = true
			remove = result.status.CommitID == ""
		case stateFailed:
			next := c.failures.count(snapshot.UID, name) + 1
			if next >= c.config.FailureLimit {
				message := "temporary git-server failures exhausted retry budget"
				for key, source := range result.status.Sources {
					if source.Error != nil && source.Error.Retryable {
						message = "source " + key + ": " + message
						source.Error = &ebsv1.PackageRepoError{Code: ebsv1.PackageRepoRetryExhausted, Message: message}
						result.status.Sources[key] = source
					}
				}
				result.status.Error = &ebsv1.PackageRepoError{Code: ebsv1.PackageRepoRetryExhausted, Message: message, Retryable: false}
			} else {
				merged.failed = true
				change.count = next
			}
		}
		merged.tracker = append(merged.tracker, change)
		if !repoComplete(result.status) {
			merged.complete = false
		}
		old, exists := previous[name]
		if remove {
			if old.Error == nil || !old.Error.Retryable {
				continue
			}
		} else if exists && reflect.DeepEqual(old, result.status) {
			continue
		}
		if len(merged.changed) == 0 && previous != nil {
			snapshot.Status.PackageRepoStatuses = maps.Clone(previous)
		}
		merged.changed = append(merged.changed, name)
		if remove {
			delete(snapshot.Status.PackageRepoStatuses, name)
		} else {
			snapshot.Status.PackageRepoStatuses[name] = result.status
		}
	}
	return merged
}

func pinnedCommits(spec ebsv1.SnapshotSpec, statuses map[string]ebsv1.PackageRepoStatus) map[string]string {
	accepted := make(map[string]string, len(statuses))
	if len(statuses) == 0 {
		return accepted
	}
	for _, repo := range spec.PackageRepos {
		if status := statuses[repo.Name]; status.CommitID != "" {
			accepted[repoIdentity(effectiveRepo(repo, spec.DefaultRef))] = status.CommitID
		}
	}
	return accepted
}

func skippedResult(index int, repo ebsv1.PackageRepo, code ebsv1.PackageRepoErrorCode, message string) resolveResult {
	return resolveResult{index: index, repo: repo, state: stateSkipped, status: ebsv1.PackageRepoStatus{Error: &ebsv1.PackageRepoError{Code: code, Message: sanitize(message), Retryable: false}}}
}

func failedResult(index int, repo ebsv1.PackageRepo, code ebsv1.PackageRepoErrorCode, message string) resolveResult {
	return resolveResult{index: index, repo: repo, state: stateFailed, status: ebsv1.PackageRepoStatus{Error: &ebsv1.PackageRepoError{Code: code, Message: sanitize(message), Retryable: true}}}
}

func repoIdentity(repo ebsv1.PackageRepo) string {
	key, err := gitserver.RepositoryKey(repo.URL)
	if err != nil {
		key = "invalid:" + repo.URL
	}
	return key + "\x00" + repo.Ref + "\x00" + repo.CommitID
}

// effectiveRepo resolves the frozen Snapshot default without changing spec inputs.
func effectiveRepo(repo ebsv1.PackageRepo, defaultRef string) ebsv1.PackageRepo {
	if repo.Ref == "" {
		repo.Ref = defaultRef
	}
	return repo
}

func gitErrorKind(err error) (gitserver.ErrorKind, bool) {
	var target *gitserver.Error
	if errors.As(err, &target) {
		return target.Kind, true
	}
	return gitserver.ErrorTemporary, false
}
