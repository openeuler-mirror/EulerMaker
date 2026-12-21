package build

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/source"
	ebsv1 "ebs-api/ebs/v1"
)

func publishes(build *ebsv1.Build) bool {
	return build.Spec.BuildType != ebsv1.BuildTypeSingle && (build.Spec.Publish == nil || *build.Spec.Publish)
}

func needsResultBaseline(build *ebsv1.Build) bool {
	return publishes(build) && (build.Spec.BuildType == ebsv1.BuildTypeIncremental || build.Spec.BuildType == ebsv1.BuildTypeSpecified)
}

// An unavailable route during a rolling upgrade must not be mistaken for a missing document.
func namedNotFound(err error, resource schema.GroupVersionResource, name string) bool {
	var status apierrors.APIStatus
	if err == nil || !apierrors.IsNotFound(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Group == resource.Group && details.Kind == resource.Resource && details.Name == name
}

func ownedResult(result *ebsv1.BuildResult, build *ebsv1.Build) bool {
	owner := metav1.GetControllerOf(result)
	return result.Namespace == build.Namespace && result.Name == build.Name && owner != nil &&
		owner.APIVersion == ebsv1.SchemeGroupVersion.String() && owner.Kind == "Build" &&
		owner.Name == build.Name && owner.UID == build.UID
}

// Only a definitive baseline failure may end a Pending Build. Once activated, even
// that failure must leave the Build in Processing/publish until the input is repaired.
func (r *reconciler) resultBaseline(metadataOnly bool) (*ebsv1.BuildResult, string, error) {
	ref := r.current.Status.BaseBuildRef
	if ref == nil || ref.Name == "" {
		return nil, ReasonBuildResultMissing, nil
	}
	base, err := r.controller.client.GetBuild(r.ctx, r.project, ref.Name)
	if namedNotFound(err, source.BuildsGVR, ref.Name) {
		return nil, ReasonBuildResultMissing, nil
	}
	if err != nil {
		return nil, "", classifyReadError(err)
	}
	if base.DeletionTimestamp != nil || !publishes(base) || base.Spec.Arch != r.current.Spec.Arch ||
		base.Status.Phase != ebsv1.BuildSuccess || base.Status.Stage != ebsv1.BuildStagePublish {
		return nil, ReasonBuildResultInvalid, nil
	}
	result, err := r.controller.client.GetBuildResult(r.ctx, r.project, ref.Name, metadataOnly)
	if namedNotFound(err, source.BuildResultsGVR, ref.Name) {
		return nil, ReasonBuildResultMissing, nil
	}
	if err != nil {
		return nil, "", classifyReadError(err)
	}
	if result.DeletionTimestamp != nil || !ownedResult(result, base) {
		return nil, ReasonBuildResultInvalid, nil
	}
	return result, "", nil
}

func (r *reconciler) failResultBaseline(reason string) (controller.ReconcileResult, error) {
	target := r.current.DeepCopy()
	target.Status.Phase = ebsv1.BuildFailed
	target.Status.EndTime = r.now
	conditions, intent := r.withCondition(target.Status.Conditions, ConditionBuildSucceed, metav1.ConditionFalse, reason)
	target.Status.Conditions = conditions
	return r.apply(target, writeIntent{
		uid: target.UID, phase: target.Status.Phase, setEndTime: true, endTime: r.now,
		setConditions: true, conditions: conditions, conditionIntents: []conditionIntent{intent},
	}, controller.NewPermanentError(fmt.Errorf("%s: Build %s baseline %q", reason, r.key, target.Status.BaseBuildRef.Name)))
}

func (r *reconciler) ensureBuildResult() (outcome ensureOutcome) {
	defer func() {
		if outcome.err != nil {
			baseline := ""
			if ref := r.current.Status.BaseBuildRef; ref != nil {
				baseline = ref.Name
			}
			outcome.err = fmt.Errorf("confirm BuildResult %s baseline %q: %w", r.key, baseline, outcome.err)
		}
	}()
	client, build := r.controller.client, r.current
	existing, err := client.GetBuildResult(r.ctx, r.project, build.Name, false)
	missing := namedNotFound(err, source.BuildResultsGVR, build.Name)
	if err != nil && !missing {
		return ensureOutcome{err: classifyReadError(err)}
	}
	expected, err := r.expectedBuildResult()
	if err != nil {
		return ensureOutcome{err: err}
	}
	if missing {
		existing, outcome = r.createBuildResult(expected)
		if !outcome.ready {
			return outcome
		}
	}
	if existing.DeletionTimestamp != nil || !ownedResult(existing, build) {
		return ensureOutcome{err: controller.NewPermanentError(errors.New("result is deleting or has a different owner"))}
	}
	if existing.Status.SpecResults == nil || !maps.Equal(existing.Status.SpecResults, expected.Status.SpecResults) {
		return ensureOutcome{err: controller.NewPermanentError(errors.New("stored specResults differ from the release result"))}
	}
	return ensureOutcome{ready: true}
}

func (r *reconciler) createBuildResult(expected *ebsv1.BuildResult) (*ebsv1.BuildResult, ensureOutcome) {
	client, build := r.controller.client, r.current
	latest, err := client.GetBuild(r.ctx, r.project, build.Name)
	if namedNotFound(err, source.BuildsGVR, build.Name) {
		return nil, ensureOutcome{}
	}
	if err != nil {
		return nil, ensureOutcome{err: classifyReadError(err)}
	}
	if latest.UID != build.UID || latest.DeletionTimestamp != nil || latest.Status.Phase != ebsv1.BuildProcessing ||
		latest.Status.Stage != ebsv1.BuildStagePublish {
		return nil, ensureOutcome{}
	}
	if latest.ResourceVersion != build.ResourceVersion {
		return nil, ensureOutcome{requeueAfter: conflictRequeueDelay}
	}
	existing, err := client.CreateBuildResult(r.ctx, r.project, expected)
	if err != nil {
		var write *clientpkg.WriteError
		if errors.As(err, &write) && write.Outcome == clientpkg.WriteRejected &&
			write.StatusCode == http.StatusConflict && !apierrors.IsAlreadyExists(err) {
			return nil, ensureOutcome{err: err}
		}
		if confirm, outcome := r.childCreateOutcome("BuildResult", err); !confirm {
			return nil, outcome
		}
		existing, err = client.GetBuildResult(r.ctx, r.project, build.Name, false)
		if namedNotFound(err, source.BuildResultsGVR, build.Name) {
			return nil, ensureOutcome{requeueAfter: conflictRequeueDelay}
		}
		if err != nil {
			return nil, ensureOutcome{err: classifyReadError(err)}
		}
	}
	return existing, ensureOutcome{ready: true}
}

func (r *reconciler) expectedBuildResult() (*ebsv1.BuildResult, error) {
	build := r.current
	info, err := r.controller.client.GetBuildInfo(r.ctx, r.project, build.Name)
	if err != nil {
		return nil, classifyReadError(err)
	}
	if info.DeletionTimestamp != nil || info.Status.Phase != ebsv1.BuildInfoCompleted {
		return nil, controller.NewPermanentError(fmt.Errorf("expected a Completed BuildInfo, got phase %q, deleting=%t",
			info.Status.Phase, info.DeletionTimestamp != nil))
	}
	var baseline *ebsv1.BuildResult
	var snapshot *ebsv1.Snapshot
	if needsResultBaseline(build) {
		var reason string
		baseline, reason, err = r.resultBaseline(false)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			return nil, controller.NewPermanentError(errors.New(reason))
		}
		snapshot, err = r.controller.client.GetResultSnapshot(r.ctx, r.project, build.Name)
		if err != nil {
			return nil, classifyReadError(err)
		}
		if snapshot.DeletionTimestamp != nil || snapshot.Status.Phase != ebsv1.SnapshotActive {
			return nil, controller.NewPermanentError(fmt.Errorf("Snapshot %s is not active", r.key))
		}
	}
	results, err := mergeSpecResults(baseline, snapshot, build.Spec.Packages, info.Status.SpecResults)
	if err != nil {
		return nil, controller.NewPermanentError(err)
	}
	return &ebsv1.BuildResult{
		TypeMeta: metav1.TypeMeta{APIVersion: ebsv1.SchemeGroupVersion.String(), Kind: "BuildResult"},
		ObjectMeta: metav1.ObjectMeta{
			Name: build.Name, Namespace: build.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(build, ebsv1.SchemeGroupVersion.WithKind("Build"))},
		},
		Status: ebsv1.BuildResultStatus{SpecResults: results},
	}, nil
}

// A whole-repository seed with successful discovery is the only partial build
// that can prove a sibling spec disappeared. Skipped files still count as present.
func mergeSpecResults(base *ebsv1.BuildResult, snapshot *ebsv1.Snapshot, packages []string, current ebsv1.SpecResults) (map[string]ebsv1.SpecResultPhase, error) {
	results := make(map[string]ebsv1.SpecResultPhase, len(current))
	if base != nil {
		active := make(map[string]bool, len(snapshot.Spec.PackageRepos))
		for _, repo := range snapshot.Spec.PackageRepos {
			active[repo.Name] = true
		}
		whole := make(map[string]bool, len(packages))
		for _, name := range packages {
			whole[name] = true
		}
		discovered := make(map[string]bool)
		for key := range current {
			if repo, file, _ := strings.Cut(key, "/"); file != "" {
				discovered[repo] = true
			}
		}
		for key, phase := range base.Status.SpecResults {
			repo := ebsv1.SpecResultRepo(key)
			if !active[repo] {
				continue
			}
			_, failed := current[repo+"/"]
			_, present := current[key]
			if key != repo+"/" && whole[repo] && discovered[repo] && !failed && !present {
				continue
			}
			results[key] = phase
		}
	}
	for key, entry := range current {
		if !entry.Status.IsTerminal() {
			return nil, fmt.Errorf("nonterminal result for %q: %s", key, entry.Status)
		}
		if entry.Status == ebsv1.SpecSkipped {
			continue
		}
		repoKey := ebsv1.SpecResultRepo(key) + "/"
		if _, failed := current[repoKey]; !failed {
			delete(results, repoKey)
		}
		results[key] = entry.Status
	}
	return results, nil
}
