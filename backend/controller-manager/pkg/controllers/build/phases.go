package build

import (
	"fmt"
	"log"
	"slices"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"controller-manager/pkg/controller"
	ebsv1 "ebs-api/ebs/v1"
)

// pending ensures the Snapshot before advancing to Prepared. Non-single builds also resolve the base and ensure RpmRepo.
func (r *reconciler) pending() (controller.ReconcileResult, error) {
	if r.current.Spec.BuildType != ebsv1.BuildTypeSingle && r.current.Status.BaseBuildRef == nil {
		return r.recordBaseBuildRef()
	}
	if needsResultBaseline(r.current) {
		_, reason, err := r.resultBaseline(true)
		if err != nil {
			return controller.ReconcileResult{}, err
		}
		if reason != "" {
			return r.failResultBaseline(reason)
		}
	}
	snapshot, outcome := r.ensureSnapshot()
	if !outcome.ready {
		return outcome.result(), outcome.err
	}
	if snapshot.Status.Phase != ebsv1.SnapshotActive {
		return controller.ReconcileResult{}, nil
	}
	if r.current.Spec.BuildType == ebsv1.BuildTypeIncremental {
		packages, err := r.incrementalPackageSeeds(snapshot)
		if err != nil {
			return controller.ReconcileResult{}, err
		}
		if !slices.Equal(r.current.Spec.Packages, packages) {
			updated, result, err := r.writeIncrementalPackages(packages)
			if updated == nil {
				return result, err
			}
			r.current = updated
		}
	}
	if r.current.Spec.BuildType != ebsv1.BuildTypeSingle {
		if _, outcome := r.ensureRpmRepo(); !outcome.ready {
			return outcome.result(), outcome.err
		}
	}
	target := r.current.DeepCopy()
	target.Status.Phase = ebsv1.BuildPrepared
	intent := writeIntent{uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage}
	return r.apply(target, intent, nil)
}

// recordBaseBuildRef resolves the last published Build of the same target. A missing history is recorded as an
// empty object, which is distinct from nil (not resolved yet). The round returns right after the write.
func (r *reconciler) recordBaseBuildRef() (controller.ReconcileResult, error) {
	reference := &ebsv1.BaseBuildRef{}
	previous, err := r.controller.client.GetLastPublishedBuild(r.ctx, r.project, r.current.Spec.Arch)
	if err != nil {
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if previous != nil {
		reference.Name = previous.Name
	}
	target := r.current.DeepCopy()
	target.Status.BaseBuildRef = reference
	intent := writeIntent{
		uid:             target.UID,
		phase:           target.Status.Phase,
		stage:           target.Status.Stage,
		setBaseBuildRef: true,
		baseBuildRef:    reference,
	}
	return r.apply(target, intent, nil)
}

// prepared ensures the BuildInfo and enters the build stage.
func (r *reconciler) prepared() (controller.ReconcileResult, error) {
	if _, outcome := r.ensureBuildInfo(); !outcome.ready {
		return outcome.result(), outcome.err
	}
	target := r.current.DeepCopy()
	target.Status.Phase = ebsv1.BuildProcessing
	target.Status.Stage = ebsv1.BuildStageBuild
	target.Status.StartTime = r.now
	intent := writeIntent{
		uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
		setStartTime: true, startTime: r.now,
	}
	return r.apply(target, intent, nil)
}

// processingBuild waits for the BuildInfo of this round and aggregates its spec results.
func (r *reconciler) processingBuild() (controller.ReconcileResult, error) {
	info, err := r.controller.client.GetBuildInfo(r.ctx, r.project, r.current.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.failChildResourceMissing(ebsv1.BuildStageBuild, ConditionBuildSucceed, "BuildInfo")
		}
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if info.Status.Phase != ebsv1.BuildInfoCompleted {
		if info.Status.Phase == ebsv1.BuildInfoFailed {
			return r.failBuildPayload()
		}
		return controller.ReconcileResult{}, nil
	}
	succeeded, failing := aggregateSpecResults(info.Status.SpecResults)
	if r.current.Spec.BuildType == ebsv1.BuildTypeSingle {
		return r.finishSingleBuild(succeeded, failing)
	}
	return r.advanceNonSingleBuild(succeeded, failing)
}

func (r *reconciler) failBuildPayload() (controller.ReconcileResult, error) {
	target := r.current.DeepCopy()
	target.Status.Phase = ebsv1.BuildFailed
	target.Status.Stage = ebsv1.BuildStageBuild
	target.Status.EndTime = r.now
	merged, intent := r.withCondition(target.Status.Conditions, ConditionBuildSucceed, metav1.ConditionFalse, ReasonBuildPayloadParseFailed)
	target.Status.Conditions = merged
	return r.apply(target, writeIntent{
		uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
		setEndTime: true, endTime: r.now,
		setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
	}, nil)
}

// finishSingleBuild ends a single build directly: it never creates, reads or publishes a repository.
func (r *reconciler) finishSingleBuild(succeeded bool, failing string) (controller.ReconcileResult, error) {
	target := r.current.DeepCopy()
	target.Status.EndTime = r.now
	merged, intent := r.withCondition(target.Status.Conditions, ConditionBuildSucceed, conditionStatus(succeeded), buildResultReason(succeeded))
	target.Status.Conditions = merged
	target.Status.Stage = ebsv1.BuildStageBuild
	if succeeded {
		target.Status.Phase = ebsv1.BuildSuccess
	} else {
		target.Status.Phase = ebsv1.BuildFailed
	}
	write := writeIntent{
		uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
		setEndTime: true, endTime: r.now,
		setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
	}
	if succeeded {
		return r.apply(target, write, nil)
	}
	log.Printf("controller=%s key=%q uid=%q phase=%q stage=%q reason=%s spec=%q", Name, r.key, target.UID, target.Status.Phase, target.Status.Stage, ReasonBuildFailed, failing)
	return r.apply(target, write, controller.NewPermanentError(
		fmt.Errorf("Build %s/%s failed for spec %q", target.Namespace, target.Name, failing)))
}

// advanceNonSingleBuild records the build result and either skips publishing or waits for the release.
// BuildSucceed reports the build result only and never gates the release.
func (r *reconciler) advanceNonSingleBuild(succeeded bool, failing string) (controller.ReconcileResult, error) {
	target := r.current.DeepCopy()
	merged, intent := r.withCondition(target.Status.Conditions, ConditionBuildSucceed, conditionStatus(succeeded), buildResultReason(succeeded))
	target.Status.Conditions = merged
	target.Status.Stage = ebsv1.BuildStageBuild
	write := writeIntent{
		uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
		setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
	}
	if publishes(r.current) {
		target.Status.Stage = ebsv1.BuildStagePublish
		write.stage = target.Status.Stage
		return r.apply(target, write, nil)
	}
	if succeeded {
		target.Status.Phase = ebsv1.BuildSuccess
	} else {
		target.Status.Phase = ebsv1.BuildFailed
	}
	target.Status.EndTime = r.now
	write.phase = target.Status.Phase
	write.setEndTime = true
	write.endTime = r.now
	if succeeded {
		return r.apply(target, write, nil)
	}
	log.Printf("controller=%s key=%q uid=%q phase=%q stage=%q reason=%s spec=%q", Name, r.key, target.UID, target.Status.Phase, target.Status.Stage, ReasonBuildFailed, failing)
	return r.apply(target, write, controller.NewPermanentError(
		fmt.Errorf("Build %s/%s failed for spec %q", target.Namespace, target.Name, failing)))
}

// processingPublish consumes the release phase of the RpmRepo created for this Build.
func (r *reconciler) processingPublish() (controller.ReconcileResult, error) {
	repo, err := r.controller.client.GetRpmRepo(r.ctx, r.project, r.current.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.failChildResourceMissing(ebsv1.BuildStagePublish, ConditionPublishSucceed, "RpmRepo")
		}
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	if repo.DeletionTimestamp != nil {
		return controller.ReconcileResult{}, nil
	}
	release := repo.Status.Release
	if release == nil || (release.Phase != ebsv1.RpmRepoReleaseReady && release.Phase != ebsv1.RpmRepoReleaseFailed) {
		return controller.ReconcileResult{}, nil
	}
	succeeded := release.Phase == ebsv1.RpmRepoReleaseReady
	if succeeded && publishes(r.current) {
		if outcome := r.ensureBuildResult(); !outcome.ready {
			return outcome.result(), outcome.err
		}
	}
	target := r.current.DeepCopy()
	target.Status.Stage = ebsv1.BuildStagePublish
	target.Status.EndTime = r.now
	merged, intent := r.withCondition(target.Status.Conditions, ConditionPublishSucceed, conditionStatus(succeeded), publishResultReason(succeeded))
	target.Status.Conditions = merged
	write := writeIntent{
		uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
		setEndTime: true, endTime: r.now,
		setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
	}
	if !succeeded {
		target.Status.Phase = ebsv1.BuildFailed
		write.phase = target.Status.Phase
		return r.apply(target, write, controller.NewPermanentError(
			fmt.Errorf("release of Build %s/%s failed", target.Namespace, target.Name)))
	}
	target.Status.Phase = ebsv1.BuildSuccess
	write.phase = target.Status.Phase
	return r.apply(target, write, nil)
}

// failChildResourceMissing records a direct dependency that disappeared while the Build was processing.
func (r *reconciler) failChildResourceMissing(stage ebsv1.BuildStage, conditionType, kind string) (controller.ReconcileResult, error) {
	log.Printf("controller=%s key=%q uid=%q phase=%q stage=%q reason=ChildResourceMissing resource=%s name=%q", Name, r.key, r.current.UID, r.current.Status.Phase, r.current.Status.Stage, kind, r.current.Name)
	target := r.current.DeepCopy()
	target.Status.Phase = ebsv1.BuildFailed
	target.Status.Stage = stage
	target.Status.EndTime = r.now
	merged, intent := r.withCondition(target.Status.Conditions, conditionType, metav1.ConditionFalse, ReasonChildResourceMissing)
	target.Status.Conditions = merged
	write := writeIntent{
		uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
		setEndTime: true, endTime: r.now,
		setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
	}
	return r.apply(target, write, controller.NewPermanentError(
		fmt.Errorf("%s %s/%s is missing while Build is in %s/%s", kind, r.project, r.current.Name, r.current.Status.Phase, stage)))
}

// withCondition merges one result condition and returns the intent entry describing the written fields.
func (r *reconciler) withCondition(conditions []metav1.Condition, condType string, status metav1.ConditionStatus, reason string) ([]metav1.Condition, conditionIntent) {
	merged, _ := MergeCondition(conditions, condType, status, reason, reason, r.current.Generation, r.now)
	return merged, conditionIntent{
		condType:           condType,
		status:             status,
		reason:             reason,
		message:            reason,
		observedGeneration: r.current.Generation,
	}
}

// aggregateSpecResults reports whether every spec of a completed BuildInfo succeeded. An empty result set is a
// failure: a completed BuildInfo must describe every target spec of the build.
func aggregateSpecResults(specStatus ebsv1.SpecResults) (bool, string) {
	if specStatus.Len() == 0 {
		return false, ""
	}
	names := make([]string, 0, specStatus.Len())
	for name := range specStatus {
		names = append(names, name)
	}
	sort.Strings(names)
	allSucceeded := true
	for _, name := range names {
		status := specStatus[name]
		if status.Status == ebsv1.SpecSkipped {
			// Report the failed seed, even when a skipped dependent sorts first.
			allSucceeded = false
			continue
		}
		if status.Status != ebsv1.SpecSucceeded {
			if status.SpecName != "" {
				return false, status.SpecName
			}
			return false, name
		}
	}
	return allSucceeded, ""
}

func conditionStatus(succeeded bool) metav1.ConditionStatus {
	if succeeded {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

func buildResultReason(succeeded bool) string {
	if succeeded {
		return ReasonBuildSucceeded
	}
	return ReasonBuildFailed
}

func publishResultReason(succeeded bool) string {
	if succeeded {
		return ReasonPublishSucceeded
	}
	return ReasonPublishFailed
}
