package rpmrepo

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	ebsv1 "ebs-api/ebs/v1"
)

// cleanupRpmRepo drains work and deletes build repositories before releasing the deletion finalizer.
func (r *reconciler) cleanupRpmRepo(repo *ebsv1.RpmRepo) (controller.ReconcileResult, error) {
	if !slices.Contains(repo.Finalizers, ebsv1.RpmRepoCleanupFinalizer) {
		return controller.ReconcileResult{}, nil
	}
	if !meta.IsStatusConditionTrue(repo.Status.Conditions, ebsv1.RpmRepoConditionCleanupReady) {
		result, err := r.drainCheckpoints(repo)
		if err == nil && result.RequeueAfter == 0 {
			result.RequeueAfter = time.Second
		}
		return result, err
	}
	if err := r.selectArtifactManager(repo); err != nil {
		return controller.ReconcileResult{}, err
	}
	// Drain release readers and preserve current-release protection before removing the source repositories.
	done, err := r.artifactClient().DeleteBuildReleases(r.ctx, r.project, repo.Name)
	if err != nil {
		return controller.ReconcileResult{}, classifyArtifactReadError(err)
	}
	if !done {
		return controller.ReconcileResult{RequeueAfter: 5 * time.Second}, nil
	}
	done, err = r.artifactClient().DeleteBuildRepositories(r.ctx, r.project, repo.Name)
	if err != nil {
		return controller.ReconcileResult{}, classifyArtifactReadError(err)
	}
	if !done {
		return controller.ReconcileResult{RequeueAfter: 5 * time.Second}, nil
	}
	target := repo.DeepCopy()
	target.Finalizers = slices.DeleteFunc(target.Finalizers, func(value string) bool { return value == ebsv1.RpmRepoCleanupFinalizer })
	updated, err := r.controller.client.UpdateRpmRepo(r.ctx, target)
	if apierrors.IsNotFound(err) {
		return controller.ReconcileResult{}, nil
	}
	if err == nil {
		if slices.Contains(updated.Finalizers, ebsv1.RpmRepoCleanupFinalizer) {
			return controller.ReconcileResult{}, fmt.Errorf("RpmRepo cleanup finalizer removal was not confirmed")
		}
		return controller.ReconcileResult{}, nil
	}
	var writeErr *clientpkg.WriteError
	if errors.As(err, &writeErr) && writeErr.Outcome == clientpkg.WriteUnknown {
		latest, getErr := r.controller.client.GetRpmRepo(r.ctx, r.project, repo.Name)
		if apierrors.IsNotFound(getErr) {
			return controller.ReconcileResult{}, nil
		}
		if getErr != nil {
			return controller.ReconcileResult{}, getErr
		}
		if latest.UID != repo.UID || !slices.Contains(latest.Finalizers, ebsv1.RpmRepoCleanupFinalizer) {
			return controller.ReconcileResult{}, nil
		}
	}
	// Leave conflicts and unconfirmed writes for a fresh reconcile; never replay the old target.
	return controller.ReconcileResult{}, err
}

// drainCheckpoints fences both producers and deletes the release, preserving process repositories for Job cleanup.
func (r *reconciler) drainCheckpoints(repo *ebsv1.RpmRepo) (controller.ReconcileResult, error) {
	if err := r.selectArtifactManager(repo); err != nil {
		return controller.ReconcileResult{}, err
	}
	build, err := r.controller.client.GetBuild(r.ctx, r.project, repo.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return controller.ReconcileResult{}, classifyReadError(err)
	}
	deleting := err == nil && build.DeletionTimestamp != nil
	// Activation may finish before the Build records success, even if it is later aborted.
	rollback := deleting && build.Spec.BuildType != ebsv1.BuildTypeSingle && (build.Spec.Publish == nil || *build.Spec.Publish)
	if rollback {
		if build.Status.BaseBuildRef == nil {
			return controller.ReconcileResult{}, fmt.Errorf("cannot roll back Build %s/%s without a resolved baseline", r.project, repo.Name)
		}
		done, err := r.artifactClient().RollbackBuildRelease(r.ctx, r.project, repo.Name, build.Spec.Arch, build.Status.BaseBuildRef.Name)
		if err != nil {
			return controller.ReconcileResult{}, classifyArtifactReadError(err)
		}
		if !done {
			return controller.ReconcileResult{RequeueAfter: 5 * time.Second}, nil
		}
		if err := r.controller.client.ReleaseBuildAdmission(r.ctx, build); err != nil {
			return controller.ReconcileResult{}, err
		}
	}
	done, err := r.artifactClient().DeleteBuildReleases(r.ctx, r.project, repo.Name)
	if err != nil {
		return controller.ReconcileResult{}, classifyArtifactReadError(err)
	}
	if !done {
		return controller.ReconcileResult{RequeueAfter: 5 * time.Second}, nil
	}
	if deleting && !rollback {
		if err := r.controller.client.ReleaseBuildAdmission(r.ctx, build); err != nil {
			return controller.ReconcileResult{}, err
		}
	}
	target := repo.DeepCopy()
	if target.Status.Repository != nil {
		target.Status.Repository.Transition = nil
	}
	if target.Status.Release != nil {
		target.Status.Release.Transition = nil
	}
	target.Status.Conditions, _ = MergeCondition(target.Status.Conditions,
		ebsv1.RpmRepoConditionCleanupReady, metav1.ConditionTrue, ebsv1.RpmRepoReasonOperationsDrained,
		"Submissions fenced, accepted operations drained and release removed", target.Generation, r.now)
	_, err = r.commitStatus(target, func(current *ebsv1.RpmRepo) bool { return reflect.DeepEqual(current.Status, target.Status) }, "BuildCleanupCheckpointDrained")
	return controller.ReconcileResult{}, err
}
