package validation

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	strictjson "sigs.k8s.io/json"

	ebsv1 "ebs-api/ebs/v1"
)

func ValidateJob(obj *ebsv1.Job) field.ErrorList {
	resources := field.NewPath("spec", "resources")
	allErrs := validateResourceLevel(obj.Spec.Resources, resources)
	if _, exists := obj.Annotations[ebsv1.JobRetentionPeriodLabel]; exists {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "annotations").Key(ebsv1.JobRetentionPeriodLabel), "use the Job retention label"))
	}
	if value, exists := obj.Labels[ebsv1.JobRetentionPeriodLabel]; exists {
		if _, err := ebsv1.ParseJobRetentionPeriod(value); err != nil {
			allErrs = append(allErrs, field.Invalid(field.NewPath("metadata", "labels").Key(ebsv1.JobRetentionPeriodLabel), value, err.Error()))
		}
	}
	allErrs = append(allErrs, validateEffectiveResourceLevels(resources, obj.Spec.Resources)...)
	if _, err := jobSourcePlan(obj.Spec.Payload); err != nil {
		allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "payload", "source_plan"), nil, err.Error()))
	}
	if slices.Contains(obj.Finalizers, ebsv1.JobCleanupFinalizer) {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "finalizers"), "artifact cleanup belongs to OldJob"))
	}
	if executionType := obj.Spec.Runtime; executionType != "" && !executionType.IsValid() {
		allErrs = append(allErrs, field.NotSupported(field.NewPath("spec", "runtime"), executionType, ebsv1.ExecutionTypeValues()))
	}
	var runtimeSpec struct {
		Privileged bool `json:"privileged,omitempty"`
	}
	raw, err := obj.Spec.RuntimeSpec.MarshalJSON()
	if err == nil {
		// Match the Runner's struct decoding, including case-insensitive field names.
		err = json.Unmarshal(raw, &runtimeSpec)
	}
	if err != nil {
		allErrs = append(allErrs, field.Invalid(field.NewPath("spec", "runtimeSpec"), nil,
			"must be a JSON object or null with privileged omitted, null or boolean"))
	} else if runtimeSpec.Privileged {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "runtimeSpec", "privileged"),
			"privileged Job execution is not allowed"))
	}
	for i, toleration := range obj.Spec.Tolerations {
		path := field.NewPath("spec", "tolerations").Index(i)
		if toleration.Operator != "" && !toleration.Operator.IsValid() {
			allErrs = append(allErrs, field.NotSupported(path.Child("operator"), toleration.Operator,
				ebsv1.TolerationOperatorValues()))
		}
		if toleration.Effect != "" && !toleration.Effect.IsValid() {
			allErrs = append(allErrs, field.NotSupported(path.Child("effect"), toleration.Effect, ebsv1.TaintEffectValues()))
		}
	}
	if instance := obj.Annotations[ebsv1.ProjectArtifactsAnnotation]; instance != "" {
		for _, reason := range validation.IsDNS1123Label(instance) {
			allErrs = append(allErrs, field.Invalid(field.NewPath("metadata", "annotations").Key(ebsv1.ProjectArtifactsAnnotation), instance, reason))
		}
	}
	path := field.NewPath("spec", "scriptRefs")
	seenNames := make(map[string]struct{}, len(obj.Spec.ScriptRefs))
	for i, ref := range obj.Spec.ScriptRefs {
		refPath := path.Index(i)
		if ref.Name == "" {
			allErrs = append(allErrs, field.Required(refPath.Child("name"), "Script name is required"))
		} else {
			if _, exists := seenNames[ref.Name]; exists {
				allErrs = append(allErrs, field.Duplicate(refPath.Child("name"), ref.Name))
			}
			seenNames[ref.Name] = struct{}{}
			for _, reason := range validation.IsDNS1123Subdomain(ref.Name) {
				allErrs = append(allErrs, field.Invalid(refPath.Child("name"), ref.Name, reason))
			}
		}
		if ref.UID == "" {
			allErrs = append(allErrs, field.Required(refPath.Child("uid"), "Script UID is required"))
		} else if !uuidPattern.MatchString(ref.UID) {
			allErrs = append(allErrs, field.Invalid(refPath.Child("uid"), ref.UID, "must be a UUID"))
		}
		if ref.ResourceVersion == "" {
			allErrs = append(allErrs, field.Required(refPath.Child("resourceVersion"), "Script resourceVersion is required"))
		}
	}
	return allErrs
}

func ValidateJobUpdate(newObj, oldObj *ebsv1.Job) field.ErrorList {
	allErrs := ValidateJob(newObj)
	period, present := newObj.Labels[ebsv1.JobRetentionPeriodLabel]
	oldPeriod, wasPresent := oldObj.Labels[ebsv1.JobRetentionPeriodLabel]
	if present != wasPresent || period != oldPeriod {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "labels").Key(ebsv1.JobRetentionPeriodLabel), "Job retention is immutable"))
	}
	newPlan, newErr := jobSourcePlan(newObj.Spec.Payload)
	oldPlan, oldErr := jobSourcePlan(oldObj.Spec.Payload)
	if newErr == nil && oldErr == nil && !apiequality.Semantic.DeepEqual(newPlan, oldPlan) {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "payload", "source_plan"), "source plan is immutable"))
	}
	if newObj.Annotations[ebsv1.JobArchiveActionAnnotation] != oldObj.Annotations[ebsv1.JobArchiveActionAnnotation] {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "annotations").Key(ebsv1.JobArchiveActionAnnotation), "owned by archive lifecycle"))
	}
	if slices.Contains(oldObj.Finalizers, ebsv1.JobArchiveFinalizer) && !slices.Contains(newObj.Finalizers, ebsv1.JobArchiveFinalizer) {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "finalizers"), "use the finalizers subresource to finish archival"))
	}
	if oldObj.DeletionTimestamp != nil && oldObj.Status.Phase.IsTerminal() {
		a, b := newObj.DeepCopy(), oldObj.DeepCopy()
		a.ResourceVersion, b.ResourceVersion = "", ""
		a.Finalizers, b.Finalizers = nil, nil
		a.ManagedFields, b.ManagedFields = nil, nil
		if !apiequality.Semantic.DeepEqual(a, b) {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata"), "archived Job snapshot is frozen"))
		}
	}
	if newObj.Annotations[ebsv1.ProjectArtifactsAnnotation] != oldObj.Annotations[ebsv1.ProjectArtifactsAnnotation] {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "annotations").Key(ebsv1.ProjectArtifactsAnnotation), "artifact instance is immutable"))
	}
	if !apiequality.Semantic.DeepEqual(newObj.Spec.ScriptRefs, oldObj.Spec.ScriptRefs) {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "scriptRefs"), "Script observations are immutable"))
	}
	return allErrs
}

func jobSourcePlan(raw string) (*ebsv1.SourcePlan, error) {
	// Non-object payloads belong to other execution contracts. A source plan is only a JSON object member.
	if !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return nil, nil
	}
	var payload map[string]json.RawMessage
	strictErrors, err := strictjson.UnmarshalStrict([]byte(raw), &payload)
	if err != nil {
		return nil, fmt.Errorf("payload must be a valid JSON object")
	}
	for key := range payload {
		if strings.EqualFold(key, "source_plan") && key != "source_plan" {
			return nil, fmt.Errorf("use the exact source_plan field name")
		}
	}
	data, exists := payload["source_plan"]
	if !exists {
		return nil, nil
	}
	if len(strictErrors) != 0 {
		return nil, fmt.Errorf("source plan payload must not contain duplicate fields")
	}
	var plan *ebsv1.SourcePlan
	strictErrors, err = strictjson.UnmarshalStrict(data, &plan)
	if err != nil || len(strictErrors) != 0 || plan == nil {
		return nil, fmt.Errorf("source_plan must be an object with known fields and valid types")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(data, &fields)
	if flag := string(fields["manifest_present"]); flag != "true" && flag != "false" {
		return nil, fmt.Errorf("manifest_present must be an explicit boolean")
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	for _, source := range plan.Sources {
		if source.Name != "main" {
			continue
		}
		for key, expected := range map[string]string{
			"origin_url": source.OriginURL, "clone_url": source.CloneURL, "commit_id": source.CommitID,
		} {
			var value string
			if err := json.Unmarshal(payload[key], &value); err != nil || value != expected {
				return nil, fmt.Errorf("payload %s must match the main source", key)
			}
		}
	}
	return plan, nil
}

func ValidateJobStatusUpdate(newObj, oldObj *ebsv1.Job) field.ErrorList {
	allErrs := validateMemoryUsage(newObj.Status.ResourceUsage)
	switch oldObj.Status.Phase {
	case ebsv1.JobSucceeded, ebsv1.JobFailed, ebsv1.JobAborted:
		if !apiequality.Semantic.DeepEqual(newObj.Status, oldObj.Status) {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("status"), "terminal Job status is immutable"))
		}
	}
	if !newObj.Status.Phase.IsValid() {
		allErrs = append(allErrs, field.NotSupported(field.NewPath("status", "phase"), newObj.Status.Phase, ebsv1.JobPhaseValues()))
	}
	if !newObj.Status.Stage.IsValid() {
		allErrs = append(allErrs, field.NotSupported(field.NewPath("status", "stage"), newObj.Status.Stage, ebsv1.JobStageValues()))
	}
	if result := newObj.Status.Result; result != nil {
		if !result.Status.IsValid() {
			allErrs = append(allErrs, field.NotSupported(field.NewPath("status", "result", "status"), result.Status,
				[]string{string(ebsv1.JobResultSucceeded), string(ebsv1.JobResultBuildFailed), string(ebsv1.JobResultInstallFailed)}))
		}
		if result.Status != ebsv1.JobResultInstallFailed && len(result.MissingDeps) > 0 {
			allErrs = append(allErrs, field.Forbidden(field.NewPath("status", "result", "missingDeps"),
				"missing dependencies are only valid for InstallFailed"))
		}
	}
	return allErrs
}

func validateMemoryUsage(usage *ebsv1.ResourceUsage) field.ErrorList {
	var errs field.ErrorList
	if usage == nil || usage.Memory == nil {
		return errs
	}
	m := usage.Memory
	p := field.NewPath("status", "resourceUsage", "memory")
	switch m.CollectionStatus {
	case "complete", "partial", "unavailable":
	default:
		errs = append(errs, field.NotSupported(p.Child("collectionStatus"), m.CollectionStatus, []string{"complete", "partial", "unavailable"}))
	}
	if m.PeakBytes != nil && m.PeakSource != "kernel" && m.PeakSource != "sampled" {
		errs = append(errs, field.NotSupported(p.Child("peakSource"), m.PeakSource, []string{"kernel", "sampled"}))
	}
	if m.PeakBytes == nil && m.PeakSource != "" {
		errs = append(errs, field.Invalid(p.Child("peakSource"), m.PeakSource, "requires peakBytes"))
	}
	if m.CollectionStatus == "complete" && (m.PeakBytes == nil || m.PeakSource != "kernel" || m.OOMKills == nil) {
		errs = append(errs, field.Invalid(p.Child("collectionStatus"), m.CollectionStatus, "requires kernel peak and OOM count"))
	}
	if len(m.Reason) > 4096 {
		errs = append(errs, field.TooLong(p.Child("reason"), "", 4096))
	}
	return errs
}
