package allocate

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"scheduler/pkg/cache"
	"scheduler/pkg/client"
	"scheduler/pkg/framework"
	"scheduler/pkg/plugin"
	"scheduler/pkg/statement"
)

type Action struct {
	cache   cache.Interface
	jobs    client.JobInterface
	filters []framework.FilterPlugin
	scores  []framework.ScorePlugin
}

func New(c cache.Interface, jobs client.JobInterface) *Action {
	return &Action{
		cache:   c,
		jobs:    jobs,
		filters: plugin.DefaultFilters(),
		scores:  plugin.DefaultScores(),
	}
}

func (a *Action) Execute(ctx context.Context, s *framework.Session) *framework.CycleResult {
	base := &framework.CycleResult{
		JobKey:      s.Job.Key,
		JobUID:      s.Job.UID,
		QueueAction: framework.QueueAddBackoff,
	}
	if s.Invalid != nil {
		base.Code = framework.UnschedulableError
		base.Reason = "invalid-job-resources"
		base.Err = s.Invalid
		base.QueueAction = framework.QueueDone
		return base
	}
	best := ""
	bestScore := int64(-1)
	hadError := false
	for name, runner := range s.Runners {
		accepted := true
		for _, p := range a.filters {
			status := p.Filter(ctx, s, runner)
			if status == nil || status.Code == framework.Error {
				hadError = true
				accepted = false
				break
			}
			if status.Code != framework.Success {
				accepted = false
				break
			}
		}
		if !accepted {
			continue
		}
		weighted, total := int64(0), int64(0)
		for _, p := range a.scores {
			score, status := p.Score(ctx, s, runner)
			if status == nil || status.Code != framework.Success {
				hadError = true
				accepted = false
				break
			}
			weighted += score * p.Weight()
			total += p.Weight()
		}
		if !accepted {
			continue
		}
		score := int64(0)
		if total > 0 {
			score = weighted / total
		}
		if score > bestScore || (score == bestScore && name < best) {
			best, bestScore = name, score
		}
	}
	if best == "" {
		base.Code = framework.ResultUnschedulable
		base.Reason = "no-fit-runner"
		if hadError {
			base.Reason = "runner-or-plugin-error"
		}
		return base
	}
	runner := s.Runners[best]
	st, err := statement.New(a.cache, a.jobs, cache.AssumeRequest{
		JobKey:             base.JobKey,
		JobUID:             s.Job.UID,
		RunnerName:         best,
		RunnerUID:          runner.UID,
		RunnerRevision:     runner.Revision,
		Requests:           s.Requests,
		JobResourceVersion: s.Job.ResourceVersion,
	})
	if err != nil {
		base.Code = framework.InternalError
		base.Err = err
		return base
	}
	defer st.Discard()
	err = st.Commit(ctx)
	base.RunnerName = best
	base.Err = err
	switch {
	case err == nil:
		base.Code = framework.Scheduled
		base.Reason = "bound"
		base.QueueAction = framework.QueueDone
	case errors.Is(err, statement.ErrBindOutcomeUnknown):
		base.Code = framework.BindUnknown
		base.Reason = "bind-outcome-unknown"
		base.QueueAction = framework.QueueDone
	case errors.Is(err, statement.ErrJobNoLongerSchedulable):
		base.Code = framework.Conflict
		base.Reason = "job-no-longer-schedulable"
		base.QueueAction = framework.QueueDone
	case errors.Is(err, statement.ErrConflictRetryable) || errors.Is(err, cache.ErrStaleSnapshot):
		base.Code = framework.Conflict
		base.Reason = "conflict"
	case apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) || errors.Is(err, context.Canceled):
		base.Code = framework.InternalError
		base.Reason = "terminal-client-error"
		base.QueueAction = framework.QueueDone
	default:
		base.Code = framework.InternalError
		base.Reason = "bind-error"
	}
	return base
}
