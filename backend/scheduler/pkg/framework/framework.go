package framework

import (
	"context"

	"k8s.io/apimachinery/pkg/types"

	ebsv1 "ebs-api/ebs/v1"
)

type JobSnapshot struct {
	Key             string
	UID             types.UID
	ResourceVersion string
	Runtime         ebsv1.ExecutionType
	NodeSelector    map[string]string
	Tolerations     []ebsv1.Toleration
}

type RunnerSnapshot struct {
	UID             types.UID
	Labels          map[string]string
	Spec            ebsv1.RunnerSpec
	Phase           ebsv1.RunnerPhase
	Allocatable     Resource
	Available       Resource
	RunningJobCount int64
	AssumedJobCount int64
	Revision        uint64
	Invalid         error
}

type Snapshot struct {
	Job      JobSnapshot
	Requests Resource
	Runners  map[string]*RunnerSnapshot
	Invalid  error
}

type Session struct {
	Snapshot
	TolerationError error
}

type StatusCode string

const (
	Success       StatusCode = "Success"
	Unschedulable StatusCode = "Unschedulable"
	Error         StatusCode = "Error"
)

type Status struct {
	Code   StatusCode
	Plugin string
	Reason string
	Err    error
}

func SuccessStatus(plugin string) *Status { return &Status{Code: Success, Plugin: plugin} }

type FilterPlugin interface {
	Name() string
	Filter(context.Context, *Session, *RunnerSnapshot) *Status
}

type ScorePlugin interface {
	Name() string
	Score(context.Context, *Session, *RunnerSnapshot) (int64, *Status)
	Weight() int64
}

type QueueAction string

const (
	QueueDone       QueueAction = "Done"
	QueueAddBackoff QueueAction = "AddBackoff"
)

type ResultCode string

const (
	Scheduled           ResultCode = "Scheduled"
	ResultUnschedulable ResultCode = "Unschedulable"
	UnschedulableError  ResultCode = "UnschedulableError"
	Conflict            ResultCode = "Conflict"
	InternalError       ResultCode = "InternalError"
	BindUnknown         ResultCode = "BindUnknown"
)

type CycleResult struct {
	Code        ResultCode
	JobKey      string
	JobUID      types.UID
	RunnerName  string
	Reason      string
	Err         error
	QueueAction QueueAction
}
