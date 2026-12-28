package build

import (
	"fmt"
	"log"
	"slices"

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
			return r.finish(ebsv1.BuildFailed, ConditionBuildSucceed, reason,
				fmt.Errorf("%s: Build %s baseline %q", reason, r.key, r.current.Status.BaseBuildRef.Name))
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
		inputs, err := r.controller.client.GetSnapshot(r.ctx, r.project, r.current.Name, incrementalSnapshotFields)
		if apierrors.IsNotFound(err) {
			return controller.ReconcileResult{RequeueAfter: conflictRequeueDelay}, nil
		}
		if err != nil {
			return controller.ReconcileResult{}, classifyReadError(err)
		}
		if inputs.UID != snapshot.UID || inputs.DeletionTimestamp != nil || inputs.Status.Phase != ebsv1.SnapshotActive {
			return controller.ReconcileResult{}, nil
		}
		packages, err := r.incrementalPackageSeeds(inputs)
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
	info, err := r.controller.client.GetBuildInfo(r.ctx, r.project, r.current.Name, phaseFields)
	if err == nil && info.Status.Phase == ebsv1.BuildInfoCompleted {
		uid := info.UID
		info, err = r.controller.client.GetBuildInfo(r.ctx, r.project, r.current.Name, buildInfoResultFields)
		if err == nil && info.UID != uid {
			return controller.ReconcileResult{RequeueAfter: conflictRequeueDelay}, nil
		}
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.failChildResourceMissing(ConditionBuildSucceed, "BuildInfo")
		}
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	switch info.Status.Phase {
	case ebsv1.BuildInfoFailed:
		return r.finish(ebsv1.BuildFailed, ConditionBuildSucceed, ReasonBuildPayloadParseFailed, nil)
	case ebsv1.BuildInfoCompleted:
		return r.finishBuild(aggregateSpecResults(info.Status.SpecResults))
	default:
		return controller.ReconcileResult{}, nil
	}
}

// BuildSucceed reports the build result but does not gate publication.
func (r *reconciler) finishBuild(succeeded bool, failing string) (controller.ReconcileResult, error) {
	if publishes(r.current) {
		target := r.current.DeepCopy()
		target.Status.Stage = ebsv1.BuildStagePublish
		merged, intent := r.withCondition(target.Status.Conditions, ConditionBuildSucceed, conditionStatus(succeeded), buildResultReason(succeeded))
		target.Status.Conditions = merged
		return r.apply(target, writeIntent{
			uid: target.UID, phase: target.Status.Phase, stage: target.Status.Stage,
			setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
		}, nil)
	}
	if succeeded {
		return r.finish(ebsv1.BuildSuccess, ConditionBuildSucceed, ReasonBuildSucceeded, nil)
	}
	build := r.current
	log.Printf("controller=%s key=%q uid=%q phase=%q stage=%q reason=%s spec=%q", Name, r.key, build.UID, ebsv1.BuildFailed, build.Status.Stage, ReasonBuildFailed, failing)
	return r.finish(ebsv1.BuildFailed, ConditionBuildSucceed, ReasonBuildFailed,
		fmt.Errorf("Build %s/%s failed for spec %q", build.Namespace, build.Name, failing))
}

// processingPublish consumes the release phase of the RpmRepo created for this Build.
func (r *reconciler) processingPublish() (controller.ReconcileResult, error) {
	repo, err := r.controller.client.GetRpmRepo(r.ctx, r.project, r.current.Name, "metadata,status.release.phase")
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.failChildResourceMissing(ConditionPublishSucceed, "RpmRepo")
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
	if release.Phase == ebsv1.RpmRepoReleaseFailed {
		return r.finish(ebsv1.BuildFailed, ConditionPublishSucceed, ReasonPublishFailed,
			fmt.Errorf("release of Build %s/%s failed", r.project, r.current.Name))
	}
	if publishes(r.current) {
		if outcome := r.ensureBuildResult(); !outcome.ready {
			return outcome.result(), outcome.err
		}
	}
	return r.finish(ebsv1.BuildSuccess, ConditionPublishSucceed, ReasonPublishSucceeded, nil)
}

func (r *reconciler) failChildResourceMissing(conditionType, kind string) (controller.ReconcileResult, error) {
	build := r.current
	log.Printf("controller=%s key=%q uid=%q phase=%q stage=%q reason=ChildResourceMissing resource=%s name=%q", Name, r.key, build.UID, build.Status.Phase, build.Status.Stage, kind, build.Name)
	return r.finish(ebsv1.BuildFailed, conditionType, ReasonChildResourceMissing,
		fmt.Errorf("%s %s/%s is missing while Build is in %s/%s", kind, r.project, build.Name, build.Status.Phase, build.Status.Stage))
}

// finish preserves the current stage. Report a business error only after the terminal write is confirmed.
func (r *reconciler) finish(phase ebsv1.BuildPhase, conditionType, reason string, outcomeErr error) (controller.ReconcileResult, error) {
	target := r.current.DeepCopy()
	target.Status.Phase = phase
	target.Status.EndTime = r.now
	merged, intent := r.withCondition(target.Status.Conditions, conditionType, conditionStatus(phase == ebsv1.BuildSuccess), reason)
	target.Status.Conditions = merged
	if outcomeErr != nil {
		outcomeErr = controller.NewPermanentError(outcomeErr)
	}
	return r.apply(target, writeIntent{
		uid: target.UID, phase: phase, stage: target.Status.Stage,
		setEndTime: true, endTime: r.now,
		setConditions: true, conditions: merged, conditionIntents: []conditionIntent{intent},
	}, outcomeErr)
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
func aggregateSpecResults(results ebsv1.SpecResults) (bool, string) {
	allSucceeded := len(results) > 0
	var firstKey string
	foundFailure := false
	for key, result := range results {
		if result.Status == ebsv1.SpecSucceeded {
			continue
		}
		allSucceeded = false
		// Keep the first failing key in lexical order, ignoring skipped dependents.
		if result.Status != ebsv1.SpecSkipped && (!foundFailure || key < firstKey) {
			firstKey, foundFailure = key, true
		}
	}
	if !foundFailure {
		return allSucceeded, ""
	}
	if name := results[firstKey].SpecName; name != "" {
		return false, name
	}
	return false, firstKey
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
