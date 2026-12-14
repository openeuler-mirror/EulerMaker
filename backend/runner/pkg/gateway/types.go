package gateway

import (
	"encoding/json"
	"time"

	"ebs-runner/pkg/memory"
)

type ServiceEndpoints struct {
	ArtifactManagers map[string]ServiceEndpoint `json:"artifactManagers"`
	GitServer        ServiceEndpoint            `json:"gitServer"`
}

type ServiceEndpoint struct {
	RunnerInternalURL string `json:"runnerInternalURL"`
	RunnerExternalURL string `json:"runnerExternalURL"`
}

type TypeMeta struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty"`
}

type ObjectMeta struct {
	DeletionTimestamp *time.Time        `json:"deletionTimestamp,omitempty"`
	Name              string            `json:"name,omitempty"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
}

type ListMeta struct {
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

type RunnerResource struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta   `json:"metadata,omitempty"`
	Spec     RunnerSpec   `json:"spec,omitempty"`
	Status   RunnerStatus `json:"status,omitempty"`
}

type RunnerSpec struct {
	InstanceID    string        `json:"instanceID,omitempty"`
	Type          string        `json:"type,omitempty"`
	Arch          string        `json:"arch,omitempty"`
	Unschedulable bool          `json:"unschedulable,omitempty"`
	Taints        []RunnerTaint `json:"taints,omitempty"`
}

type RunnerTaint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

type RunnerStatus struct {
	// Always send zero so merge patches clear the previous count.
	ActiveJobs  int32             `json:"activeJobs"`
	Phase       string            `json:"phase,omitempty"`
	Conditions  []Condition       `json:"conditions,omitempty"`
	Capacity    map[string]string `json:"capacity,omitempty"`
	Allocatable map[string]string `json:"allocatable,omitempty"`
	Addresses   []RunnerAddress   `json:"addresses,omitempty"`
	Info        RunnerInfo        `json:"info,omitempty"`
	Heartbeat   *time.Time        `json:"heartbeat,omitempty"`
}

type RunnerAddress struct {
	Type    string `json:"type,omitempty"`
	Address string `json:"address,omitempty"`
}

type RunnerInfo struct {
	OS             string `json:"os,omitempty"`
	KernelVersion  string `json:"kernelVersion,omitempty"`
	Arch           string `json:"arch,omitempty"`
	RuntimeVersion string `json:"runtimeVersion,omitempty"`
	AgentVersion   string `json:"agentVersion,omitempty"`
}

type Condition struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	ObservedGeneration int64      `json:"observedGeneration,omitempty"`
	LastTransitionTime *time.Time `json:"lastTransitionTime,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	Message            string     `json:"message,omitempty"`
}

type JobResource struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta `json:"metadata,omitempty"`
	Spec     JobSpec    `json:"spec,omitempty"`
	Status   JobStatus  `json:"status,omitempty"`
}

type JobList struct {
	TypeMeta `json:",inline"`
	Metadata ListMeta      `json:"metadata,omitempty"`
	Items    []JobResource `json:"items"`
}

type JobSpec struct {
	Priority       int64                `json:"priority,omitempty"`
	Runtime        string               `json:"runtime,omitempty"`
	RuntimeSpec    json.RawMessage      `json:"runtimeSpec,omitempty"`
	ScriptRefs     []ScriptRef          `json:"scriptRefs,omitempty"`
	TimeoutSeconds int64                `json:"timeoutSeconds,omitempty"`
	Resources      ResourceRequirements `json:"resources,omitempty"`
	NodeSelector   map[string]string    `json:"nodeSelector,omitempty"`
	Tolerations    []Toleration         `json:"tolerations,omitempty"`
	Payload        string               `json:"payload,omitempty"`
}

type ScriptRef struct {
	Name            string `json:"name"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

type ScriptResource struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta `json:"metadata,omitempty"`
	Spec     ScriptSpec `json:"spec,omitempty"`
}

type ScriptSpec struct {
	Content string `json:"content"`
}

type ResourceRequirements struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type Toleration struct {
	Key      string `json:"key,omitempty"`
	Operator string `json:"operator,omitempty"`
	Value    string `json:"value,omitempty"`
	Effect   string `json:"effect,omitempty"`
}

type JobStatus struct {
	Phase     string     `json:"phase,omitempty"`
	Stage     string     `json:"stage,omitempty"`
	Result    *JobResult `json:"result,omitempty"`
	Runner    string     `json:"runner,omitempty"`
	StartTime *time.Time `json:"startTime,omitempty"`
	EndTime   *time.Time `json:"endTime,omitempty"`
	Message   string     `json:"message,omitempty"`

	ResourceUsage *memory.ResourceUsage `json:"resourceUsage,omitempty"`
}

// JobResult is the script verdict; MissingDeps is only valid for InstallFailed.
type JobResult struct {
	Status      string                `json:"status"`
	MissingDeps map[string]MissingDep `json:"missingDeps,omitempty"`
}

type MissingDep struct {
	NeededBy        string            `json:"neededBy,omitempty"`
	VersionRequests VersionConstraint `json:"versionRequests,omitempty"`
}

type VersionConstraint struct {
	GT string `json:"gt,omitempty"`
	GE string `json:"ge,omitempty"`
	EQ string `json:"eq,omitempty"`
	LE string `json:"le,omitempty"`
	LT string `json:"lt,omitempty"`
}

type WatchEvent struct {
	Type   string      `json:"type"`
	Object JobResource `json:"object"`
}
