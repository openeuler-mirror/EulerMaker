package validation

import (
	"encoding/json"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func sourcePlanPayload(t *testing.T) string {
	t.Helper()
	source := ebsv1.SourcePlanSource{
		Name: "main", OriginURL: "https://example.com/pkg.git",
		CloneURL: "git-server:///git/example.com/pkg.git", CommitID: strings.Repeat("a", 40),
	}
	body, err := json.Marshal(map[string]interface{}{
		"origin_url": source.OriginURL, "clone_url": source.CloneURL, "commit_id": source.CommitID,
		"source_plan": ebsv1.SourcePlan{Version: 1, Sources: []ebsv1.SourcePlanSource{source}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestJobSourcePlanValidation(t *testing.T) {
	valid := sourcePlanPayload(t)
	for _, tc := range []struct {
		name, payload string
		invalid       bool
	}{
		{"no payload", "", false},
		{"other contract", "custom payload", false},
		{"other JSON contract", `{"command":"true","custom":1}`, false},
		{"plan", valid, false},
		{"unknown version", strings.Replace(valid, `"version":1`, `"version":2`, 1), true},
		{"null plan", `{"source_plan":null}`, true},
		{"scalar plan", `{"source_plan":1}`, true},
		{"array plan", `{"source_plan":[]}`, true},
		{"incomplete JSON", valid[:len(valid)-1], true},
		{"trailing JSON", valid + `{}`, true},
		{"missing flag", strings.Replace(valid, `"manifest_present":false,`, "", 1), true},
		{"null flag", strings.Replace(valid, `"manifest_present":false`, `"manifest_present":null`, 1), true},
		{"string flag", strings.Replace(valid, `"manifest_present":false`, `"manifest_present":"false"`, 1), true},
		{"unknown field", strings.Replace(valid, `"version":1`, `"version":1,"ref":"refs/heads/main"`, 1), true},
		{"source ref", strings.Replace(valid, `"name":"main"`, `"name":"main","ref":"refs/heads/main"`, 1), true},
		{"duplicate field", strings.Replace(valid, `"version":1`, `"version":1,"version":1`, 1), true},
		{"duplicate plan", strings.Replace(valid, `"source_plan":`, `"source_plan":null,"source_plan":`, 1), true},
		{"case variant", strings.Replace(valid, `"source_plan":`, `"Source_Plan":`, 1), true},
		{"wrong commit", strings.Replace(valid, strings.Repeat("a", 40), strings.Repeat("b", 40), 1), true},
		{"wrong origin", strings.Replace(valid, "https://example.com/pkg.git", "https://example.com/other.git", 1), true},
		{"wrong clone", strings.Replace(valid, "git-server:///git/example.com/pkg.git", "git-server:///git/example.com/other.git", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := validJob()
			job.Spec.Payload = tc.payload
			for _, errs := range []field.ErrorList{ValidateJob(job), ValidateJobUpdate(job, job.DeepCopy())} {
				if (len(errs) != 0) != tc.invalid {
					t.Fatalf("errors = %v, want invalid=%t", errs, tc.invalid)
				}
			}
		})
	}
}

func TestJobSourcePlanImmutable(t *testing.T) {
	old := validJob()
	old.Spec.Payload = sourcePlanPayload(t)
	for _, tc := range []struct {
		name, payload string
		forbidden     bool
	}{
		{"unchanged", old.Spec.Payload, false},
		{"whitespace", " \n" + old.Spec.Payload, false},
		{"unrelated field", strings.Replace(old.Spec.Payload, `{`, `{"custom":true,`, 1), false},
		{"remove", `{}`, true},
		{"replace payload", "custom payload", true},
		{"change commit", strings.ReplaceAll(old.Spec.Payload, strings.Repeat("a", 40), strings.Repeat("b", 40)), true},
		{"change presence", strings.Replace(old.Spec.Payload, `"manifest_present":false`, `"manifest_present":true`, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := old.DeepCopy()
			job.Spec.Payload = tc.payload
			errs := ValidateJobUpdate(job, old)
			if (len(errs) != 0) != tc.forbidden || len(errs) > 0 && errs[0].Type != field.ErrorTypeForbidden {
				t.Fatalf("errors = %v, want forbidden=%t", errs, tc.forbidden)
			}
		})
	}
	if errs := ValidateJobUpdate(old, validJob()); len(errs) != 1 || errs[0].Type != field.ErrorTypeForbidden {
		t.Fatalf("adding a plan after creation: %v", errs)
	}
}

func TestJobRetentionPeriod(t *testing.T) {
	job := validJob()
	job.Labels = map[string]string{ebsv1.JobRetentionPeriodLabel: "30d"}
	assertErrorList(t, ValidateJob(job), 0, nil)
	assertErrorList(t, ValidateJobUpdate(job.DeepCopy(), job), 0, nil)
	changed := job.DeepCopy()
	changed.Labels[ebsv1.JobRetentionPeriodLabel] = "12h"
	assertErrorList(t, ValidateJob(changed), 0, nil)
	for _, errs := range []field.ErrorList{ValidateJobUpdate(job, validJob()), ValidateJobUpdate(validJob(), job), ValidateJobUpdate(changed, job)} {
		assertErrorList(t, errs, 1, map[string]field.ErrorType{"metadata.labels[ebs.io/job-retention-period]": field.ErrorTypeForbidden})
	}
	for _, value := range []string{"", "0d", "0h", "106752d"} {
		changed.Labels[ebsv1.JobRetentionPeriodLabel] = value
		assertErrorList(t, ValidateJob(changed), 1, map[string]field.ErrorType{"metadata.labels[ebs.io/job-retention-period]": field.ErrorTypeInvalid})
	}
	job.Annotations = map[string]string{ebsv1.JobRetentionPeriodLabel: "30d"}
	for _, errs := range []field.ErrorList{ValidateJob(job), ValidateJobUpdate(job, job.DeepCopy())} {
		assertErrorList(t, errs, 1, map[string]field.ErrorType{"metadata.annotations[ebs.io/job-retention-period]": field.ErrorTypeForbidden})
	}
}

func TestValidateJob(t *testing.T) {
	errs := ValidateJob(validJob())
	assertErrorList(t, errs, 0, nil)
}

func TestValidateJobResources(t *testing.T) {
	job := validJob()
	job.Spec.Resources = ebsv1.ResourceRequirements{
		Requests: map[string]string{"cpu": "500m", "memory": "2Gi"},
		Limits:   map[string]string{"cpu": "1", "memory": "1Gi"},
	}
	if errs := ValidateJob(job); len(errs) != 1 || errs[0].Field != "spec.resources.limits.memory" {
		t.Fatalf("expected memory limit error: %v", errs)
	}
	delete(job.Spec.Resources.Limits, "memory")
	if errs := ValidateJob(job); len(errs) != 0 {
		t.Fatal(errs)
	}
}

func TestValidateJobRuntimePrivileges(t *testing.T) {
	for _, tt := range []struct {
		name, raw string
		forbidden bool
		invalid   bool
	}{
		{name: "omitted"},
		{name: "null", raw: `null`},
		{name: "normal build", raw: `{"image":"build:test","networkMode":"host"}`},
		{name: "explicit false", raw: `{"privileged":false}`},
		{name: "explicit null", raw: `{"privileged":null}`},
		{name: "privileged", raw: `{"privileged":true}`, forbidden: true},
		{name: "mixed case", raw: `{"PrIvIlEgEd":true}`, forbidden: true},
		{name: "escaped name", raw: `{"\u0070rivileged":true}`, forbidden: true},
		{name: "duplicate enabling", raw: `{"privileged":false,"privileged":true}`, forbidden: true},
		{name: "case variant enabling", raw: `{"privileged":false,"Privileged":true}`, forbidden: true},
		{name: "null retains true", raw: `{"privileged":true,"privileged":null}`, forbidden: true},
		{name: "duplicate disabling", raw: `{"privileged":true,"privileged":false}`},
		{name: "string boolean", raw: `{"privileged":"true"}`, invalid: true},
		{name: "number boolean", raw: `{"privileged":1}`, invalid: true},
		{name: "array", raw: `[]`, invalid: true},
		{name: "malformed JSON", raw: `{"privileged":`, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job := validJob()
			if tt.raw != "" {
				job.Spec.RuntimeSpec.Raw = []byte(tt.raw)
			}
			want := map[string]field.ErrorType{}
			if tt.forbidden {
				want["spec.runtimeSpec.privileged"] = field.ErrorTypeForbidden
			}
			if tt.invalid {
				want["spec.runtimeSpec"] = field.ErrorTypeInvalid
			}
			assertErrorList(t, ValidateJob(job), len(want), want)
			assertErrorList(t, ValidateJobUpdate(job, validJob()), len(want), want)
		})
	}
}

func TestValidateJobRuntimePrivilegesFromDecodedObject(t *testing.T) {
	job := validJob()
	job.Spec.RuntimeSpec = runtime.RawExtension{Object: &unstructured.Unstructured{
		Object: map[string]interface{}{"privileged": true},
	}}
	assertErrorList(t, ValidateJob(job), 1, map[string]field.ErrorType{
		"spec.runtimeSpec.privileged": field.ErrorTypeForbidden,
	})
}

func TestValidateJobExecutionType(t *testing.T) {
	for _, value := range append(ebsv1.ExecutionTypeValues(), "") {
		job := validJob()
		job.Spec.Runtime = ebsv1.ExecutionType(value)
		if errs := ValidateJob(job); len(errs) != 0 {
			t.Fatalf("runtime %q: %v", value, errs)
		}
	}
}

func TestValidateJobTolerationEnums(t *testing.T) {
	for _, operator := range append(ebsv1.TolerationOperatorValues(), "") {
		for _, effect := range append(ebsv1.TaintEffectValues(), "") {
			job := validJob()
			job.Spec.Tolerations = []ebsv1.Toleration{{
				Key: "dedicated", Operator: ebsv1.TolerationOperator(operator), Effect: ebsv1.TaintEffect(effect),
			}}
			if errs := ValidateJob(job); len(errs) != 0 {
				t.Fatalf("operator=%q effect=%q: %v", operator, effect, errs)
			}
		}
	}
}

func TestValidateJobScriptRef(t *testing.T) {
	job := validJob()
	if errs := ValidateJob(job); len(errs) != 0 {
		t.Fatalf("empty scriptRefs rejected: %v", errs)
	}
	job.Spec.ScriptRefs = []ebsv1.ScriptRef{{Name: "rpmbuild", UID: "61304b92-72cf-4a41-8bf7-8e0a9d14f6a5", ResourceVersion: "v1:1:1"}}
	if errs := ValidateJob(job); len(errs) != 0 {
		t.Fatalf("valid scriptRef rejected: %v", errs)
	}
	old := job.DeepCopy()
	job.Spec.ScriptRefs[0].ResourceVersion = "v1:1:2"
	if len(ValidateJobUpdate(job, old)) == 0 {
		t.Fatal("scriptRef mutation accepted")
	}
	job.Spec.ScriptRefs = []ebsv1.ScriptRef{{Name: "../bad"}}
	if len(ValidateJob(job)) < 3 {
		t.Fatalf("incomplete scriptRef accepted: %v", ValidateJob(job))
	}
	job.Spec.ScriptRefs = []ebsv1.ScriptRef{{Name: "rpmbuild", UID: "61304b92-72cf-4a41-8bf7-8e0a9d14f6a5", ResourceVersion: "v1:1:1"}, {Name: "other", UID: "61304b92-72cf-4a41-8bf7-8e0a9d14f6a5", ResourceVersion: "v1:1:1"}}
	if errs := ValidateJob(job); len(errs) != 0 {
		t.Fatalf("multiple distinct scriptRefs rejected: %v", errs)
	}
	job.Spec.ScriptRefs[1].Name = "rpmbuild"
	if len(ValidateJob(job)) == 0 {
		t.Fatal("duplicate script names accepted")
	}
}

func TestValidateJobUpdate(t *testing.T) {
	old := validJob()
	errs := ValidateJobUpdate(old.DeepCopy(), old)
	assertErrorList(t, errs, 0, nil)
}

func TestFrozenJobPreservesSnapshotAndArchiveFinalizer(t *testing.T) {
	job := validJob()
	job.Annotations = map[string]string{ebsv1.JobArchiveActionAnnotation: "retain"}
	now := metav1.Now()
	job.DeletionTimestamp = &now
	job.Status.Phase = ebsv1.JobSucceeded
	job.Finalizers = []string{ebsv1.JobArchiveFinalizer, "example.test/other"}
	for _, change := range []func(*ebsv1.Job){
		func(j *ebsv1.Job) { j.Spec.Priority++ },
		func(j *ebsv1.Job) { j.Labels = map[string]string{ebsv1.JobBuildNameLabel: "another"} },
		func(j *ebsv1.Job) { j.Annotations[ebsv1.JobArchiveActionAnnotation] = "delete" },
		func(j *ebsv1.Job) { j.Finalizers = []string{"example.test/other"} },
	} {
		next := job.DeepCopy()
		change(next)
		if errs := ValidateJobUpdate(next, job); len(errs) == 0 {
			t.Fatalf("frozen Job mutation accepted: %+v", next)
		}
	}
	next := job.DeepCopy()
	next.Finalizers = []string{ebsv1.JobArchiveFinalizer}
	if errs := ValidateJobUpdate(next, job); len(errs) != 0 {
		t.Fatalf("other finalizer cannot finish: %v", errs)
	}
}

func TestDeletingJobFreezesOnTerminalPhase(t *testing.T) {
	job := validJob()
	now := metav1.Now()
	job.DeletionTimestamp = &now
	job.Status.Phase = ebsv1.JobRunning
	job.Finalizers = []string{ebsv1.JobArchiveFinalizer}
	next := job.DeepCopy()
	next.Spec.Priority++
	if errs := ValidateJobUpdate(next, job); len(errs) != 0 {
		t.Fatalf("nonterminal Job was frozen: %v", errs)
	}
	next = job.DeepCopy()
	next.Status.Phase = ebsv1.JobAborted
	next.Status.EndTime = now
	if errs := ValidateJobStatusUpdate(next, job); len(errs) != 0 {
		t.Fatalf("deleting Job could not become terminal: %v", errs)
	}
	job = next
	next = job.DeepCopy()
	next.Spec.Priority++
	if errs := ValidateJobUpdate(next, job); len(errs) == 0 {
		t.Fatal("terminal deleting Job must be frozen without a version annotation")
	}
}

func TestValidateJobArtifactInstance(t *testing.T) {
	job := validJob()
	job.Annotations = map[string]string{ebsv1.ProjectArtifactsAnnotation: "art-01"}
	assertErrorList(t, ValidateJob(job), 0, nil)

	updated := job.DeepCopy()
	updated.Annotations[ebsv1.ProjectArtifactsAnnotation] = "art-02"
	assertErrorList(t, ValidateJobUpdate(updated, job), 1, map[string]field.ErrorType{
		"metadata.annotations[ebs.io/artifacts]": field.ErrorTypeForbidden,
	})
}

func TestValidateJobStatusUpdate(t *testing.T) {
	tests := []struct {
		name       string
		status     ebsv1.JobStatus
		wantErrs   int
		wantFields map[string]field.ErrorType
	}{
		{name: "pending", status: ebsv1.JobStatus{Phase: ebsv1.JobPending, Stage: ebsv1.JobStagePending}},
		{name: "running", status: ebsv1.JobStatus{Phase: ebsv1.JobRunning, Stage: ebsv1.JobStageRunning}},
		{name: "post run", status: ebsv1.JobStatus{Phase: ebsv1.JobRunning, Stage: ebsv1.JobStagePostRun}},
		{name: "install failed result", status: ebsv1.JobStatus{Phase: ebsv1.JobRunning, Stage: ebsv1.JobStagePostRun, Result: &ebsv1.JobResult{Status: ebsv1.JobResultInstallFailed, MissingDeps: map[string]ebsv1.MissingDep{"dep": {}}}}},
		{name: "missing dependencies require install failure", status: ebsv1.JobStatus{Phase: ebsv1.JobRunning, Stage: ebsv1.JobStagePostRun, Result: &ebsv1.JobResult{Status: ebsv1.JobResultSucceeded, MissingDeps: map[string]ebsv1.MissingDep{"dep": {}}}}, wantErrs: 1, wantFields: map[string]field.ErrorType{"status.result.missingDeps": field.ErrorTypeForbidden}},
		{name: "rejects invalid build result", status: ebsv1.JobStatus{Phase: ebsv1.JobRunning, Stage: ebsv1.JobStagePostRun, Result: &ebsv1.JobResult{Status: "Unknown"}}, wantErrs: 1, wantFields: map[string]field.ErrorType{"status.result.status": field.ErrorTypeNotSupported}},
		{
			name:     "rejects unsupported phase",
			status:   ebsv1.JobStatus{Phase: ebsv1.JobPhase("Unknown"), Stage: ebsv1.JobStagePending},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"status.phase": field.ErrorTypeNotSupported,
			},
		},
		{
			name:     "rejects failed stage",
			status:   ebsv1.JobStatus{Phase: ebsv1.JobFailed, Stage: ebsv1.JobStage("Failed")},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"status.stage": field.ErrorTypeNotSupported,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := &ebsv1.Job{Status: tt.status}
			errs := ValidateJobStatusUpdate(job, validJob())
			assertErrorList(t, errs, tt.wantErrs, tt.wantFields)
		})
	}
}

func validJob() *ebsv1.Job {
	return &ebsv1.Job{Status: ebsv1.JobStatus{Phase: ebsv1.JobPending, Stage: ebsv1.JobStagePending}}
}

func TestMemoryUsageStatusValidation(t *testing.T) {
	value, zero := uint64(100), uint64(0)
	for _, test := range []struct {
		name    string
		memory  ebsv1.MemoryUsage
		invalid bool
	}{
		{"unknown", ebsv1.MemoryUsage{CollectionStatus: "unavailable"}, false},
		{"sampled", ebsv1.MemoryUsage{CollectionStatus: "partial", PeakBytes: &value, PeakSource: "sampled"}, false},
		{"incomplete marked complete", ebsv1.MemoryUsage{CollectionStatus: "complete", PeakBytes: &value, PeakSource: "sampled"}, true},
		{"kernel final", ebsv1.MemoryUsage{CollectionStatus: "complete", PeakBytes: &value, PeakSource: "kernel", OOMKills: &zero}, false},
		{"missing status", ebsv1.MemoryUsage{}, true},
		{"invalid status", ebsv1.MemoryUsage{CollectionStatus: "unknown"}, true},
		{"missing source", ebsv1.MemoryUsage{CollectionStatus: "partial", PeakBytes: &value}, true},
		{"invalid source", ebsv1.MemoryUsage{CollectionStatus: "partial", PeakBytes: &value, PeakSource: "unknown"}, true},
		{"source without peak", ebsv1.MemoryUsage{CollectionStatus: "partial", PeakSource: "kernel"}, true},
		{"unknown OOM count", ebsv1.MemoryUsage{CollectionStatus: "complete", PeakBytes: &value, PeakSource: "kernel"}, true},
		{"reason at limit", ebsv1.MemoryUsage{CollectionStatus: "unavailable", Reason: strings.Repeat("x", 4096)}, false},
		{"reason too long", ebsv1.MemoryUsage{CollectionStatus: "unavailable", Reason: strings.Repeat("x", 4097)}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			old := validJob()
			old.Status.Phase, old.Status.Stage = ebsv1.JobRunning, ebsv1.JobStagePostRun
			candidate := old.DeepCopy()
			candidate.Status.Phase = ebsv1.JobSucceeded
			candidate.Status.ResourceUsage = &ebsv1.ResourceUsage{Memory: &test.memory}
			errs := ValidateJobStatusUpdate(candidate, old)
			if (len(errs) > 0) != test.invalid {
				t.Fatalf("errors: %v", errs)
			}
		})
	}
}

func TestTerminalJobMemoryUsageIsImmutable(t *testing.T) {
	old := validJob()
	old.Status.Phase, old.Status.Stage = ebsv1.JobSucceeded, ebsv1.JobStagePostRun
	candidate := old.DeepCopy()
	candidate.Status.ResourceUsage = &ebsv1.ResourceUsage{Memory: &ebsv1.MemoryUsage{CollectionStatus: "unavailable"}}
	if errs := ValidateJobStatusUpdate(candidate, old); len(errs) == 0 {
		t.Fatal("terminal Job accepted a resource usage change")
	}
}
