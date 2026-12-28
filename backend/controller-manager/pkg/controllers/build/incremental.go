package build

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	ebsv1 "ebs-api/ebs/v1"
)

func (r *reconciler) incrementalPackageSeeds(snapshot *ebsv1.Snapshot) ([]string, error) {
	current := snapshot.Status.PackageRepoStatuses
	seeds := map[string]bool{}
	baseName := r.current.Status.BaseBuildRef.Name
	var baseStatuses map[string]ebsv1.PackageRepoStatus
	baseURLs := map[string]string{}
	if baseName != "" {
		baseSnapshot, err := r.controller.client.GetSnapshot(r.ctx, r.project, baseName, incrementalSnapshotFields)
		if err != nil {
			return nil, historicalReadError("Snapshot", baseName, err)
		}
		if baseSnapshot.Status.Phase != ebsv1.SnapshotActive {
			return nil, controller.NewPermanentError(fmt.Errorf("historical Snapshot %s/%s is not Active", r.project, baseName))
		}
		if err := requirePackageStatuses(baseSnapshot); err != nil {
			return nil, err
		}
		baseStatuses = baseSnapshot.Status.PackageRepoStatuses
		for _, repo := range baseSnapshot.Spec.PackageRepos {
			baseURLs[repo.Name] = repo.URL
		}
		seeds, err = r.historicalFailureSeeds(baseName)
		if err != nil {
			return nil, err
		}
	}
	if err := requirePackageStatuses(snapshot); err != nil {
		return nil, err
	}
	for _, repo := range snapshot.Spec.PackageRepos {
		name, entry := repo.Name, current[repo.Name]
		old, found := baseStatuses[name]
		if !found || repo.URL != baseURLs[name] || !sameSourceInputs(entry, old) {
			seeds[name] = true
		}
	}
	packages := make([]string, 0, len(seeds))
	for seed := range seeds {
		repo := ebsv1.SpecResultRepo(seed)
		// A source change or repository-wide failure supersedes all individual retries.
		if _, exists := current[repo]; !exists || seed != repo && seeds[repo] {
			continue
		}
		packages = append(packages, seed)
	}
	sort.Strings(packages)
	return packages, nil
}

// historicalFailureSeeds follows specified rounds newest first. Only the latest verdict for a spec counts;
// successful siblings cannot hide an unresolved failure. A normal incremental/full round closes the history.
func (r *reconciler) historicalFailureSeeds(name string) (map[string]bool, error) {
	visited := map[string]bool{r.current.Name: true}
	seenSpecs := map[string]bool{}
	seenRepos := map[string]bool{}
	failed := map[string]bool{}
	for name != "" {
		if visited[name] {
			return nil, controller.NewPermanentError(fmt.Errorf("historical Build baseline cycle at %s/%s", r.project, name))
		}
		visited[name] = true
		build, err := r.controller.client.GetBuild(r.ctx, r.project, name, "metadata,spec.buildType,status.baseBuildRef")
		if err != nil {
			return nil, historicalReadError("Build", name, err)
		}
		info, err := r.controller.client.GetBuildInfo(r.ctx, r.project, name, buildInfoResultFields)
		if err != nil {
			return nil, historicalReadError("BuildInfo", name, err)
		}
		if info.Status.Phase != ebsv1.BuildInfoCompleted {
			return nil, controller.NewPermanentError(fmt.Errorf("historical BuildInfo %s/%s is not Completed", r.project, name))
		}
		for key, result := range info.Status.SpecResults {
			repo := ebsv1.SpecResultRepo(key)
			if repo == "" {
				return nil, controller.NewPermanentError(fmt.Errorf("historical BuildInfo %s/%s has an empty package", r.project, name))
			}
			// A later round that reached a verdict supersedes an older repository-wide discovery failure.
			// Skipping an expansion says nothing about an earlier failed build of this spec.
			if result.Status == ebsv1.SpecSkipped || seenSpecs[key] || key == repo+"/" && seenRepos[repo] || !result.Status.IsTerminal() {
				continue
			}
			seenSpecs[key] = true
			if result.Status.IsPackageFailure() {
				failed[strings.TrimSuffix(key, "/")] = true
			}
		}
		for key, result := range info.Status.SpecResults {
			if result.Status != ebsv1.SpecSkipped && result.Status.IsTerminal() {
				seenRepos[ebsv1.SpecResultRepo(key)] = true
			}
		}
		switch build.Spec.BuildType {
		case ebsv1.BuildTypeFull, ebsv1.BuildTypeIncremental:
			name = ""
		case ebsv1.BuildTypeSpecified:
			if build.Status.BaseBuildRef == nil {
				return nil, controller.NewPermanentError(fmt.Errorf("historical specified Build %s/%s has no resolved baseline", r.project, name))
			}
			name = build.Status.BaseBuildRef.Name
		default:
			return nil, controller.NewPermanentError(fmt.Errorf("historical Build %s/%s has invalid baseline type %q", r.project, name, build.Spec.BuildType))
		}
	}
	return failed, nil
}

func requirePackageStatuses(snapshot *ebsv1.Snapshot) error {
	for _, repo := range snapshot.Spec.PackageRepos {
		if repo.Name == "" {
			return controller.NewPermanentError(fmt.Errorf("Snapshot %s/%s has an empty package name", snapshot.Namespace, snapshot.Name))
		}
		entry, exists := snapshot.Status.PackageRepoStatuses[repo.Name]
		if !exists {
			return controller.NewPermanentError(fmt.Errorf("active Snapshot %s/%s lacks status for package %q", snapshot.Namespace, snapshot.Name, repo.Name))
		}
		if !entry.SourcesReady() && (entry.Error == nil || entry.Error.Retryable) {
			return controller.NewPermanentError(fmt.Errorf("active Snapshot %s/%s has incomplete sources for package %q", snapshot.Namespace, snapshot.Name, repo.Name))
		}
	}
	return nil
}

// Transport addresses and diagnostics are not build inputs. Failed resolutions always seed a new build.
func sameSourceInputs(current, previous ebsv1.PackageRepoStatus) bool {
	if !current.SourcesReady() || !previous.SourcesReady() || current.CommitID != previous.CommitID {
		return false
	}
	currentManifest, previousManifest := current.SourceManifest.DeepCopy(), previous.SourceManifest.DeepCopy()
	currentManifest.Normalize()
	previousManifest.Normalize()
	if !reflect.DeepEqual(currentManifest, previousManifest) {
		return false
	}
	for name, source := range current.Sources {
		old, exists := previous.Sources[name]
		if !exists || source.OriginURL != old.OriginURL || source.CommitID != old.CommitID {
			return false
		}
	}
	return true
}

func historicalReadError(kind, name string, err error) error {
	if apierrors.IsNotFound(err) {
		return controller.NewPermanentError(fmt.Errorf("historical %s %s is missing: %w", kind, name, err))
	}
	return classifyReadError(err)
}

// writeIncrementalPackages never replays a PUT whose outcome is unknown. It confirms the original
// package list with a GET and uses that returned object for the subsequent /status CAS.
func (r *reconciler) writeIncrementalPackages(packages []string) (*ebsv1.Build, controller.ReconcileResult, error) {
	latest, err := r.controller.client.GetBuild(r.ctx, r.project, r.current.Name, fullBuildFields)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, controller.ReconcileResult{}, nil
		}
		return nil, controller.ReconcileResult{}, classifyReadError(err)
	}
	if latest.UID != r.current.UID || latest.Status.Phase.IsTerminal() || latest.DeletionTimestamp != nil {
		return nil, controller.ReconcileResult{}, nil
	}
	if latest.ResourceVersion != r.current.ResourceVersion || latest.Status.Phase != ebsv1.BuildPending {
		return nil, controller.ReconcileResult{RequeueAfter: conflictRequeueDelay}, nil
	}
	request := latest.DeepCopy()
	request.Spec.Packages = packages
	updated, err := r.controller.client.UpdateBuild(r.ctx, request)
	if err == nil {
		if updated.Status.Phase.IsTerminal() || updated.DeletionTimestamp != nil {
			return nil, controller.ReconcileResult{}, nil
		}
		if updated.Status.Phase != ebsv1.BuildPending || !slices.Equal(updated.Spec.Packages, packages) {
			return nil, controller.ReconcileResult{RequeueAfter: conflictRequeueDelay}, nil
		}
		return updated, controller.ReconcileResult{}, nil
	}
	var writeErr *clientpkg.WriteError
	if !errors.As(err, &writeErr) {
		return nil, controller.ReconcileResult{}, err
	}
	switch writeErr.Outcome {
	case clientpkg.WriteUnknown:
		confirmed, getErr := r.controller.client.GetBuild(r.ctx, r.project, r.current.Name, fullBuildFields)
		if apierrors.IsNotFound(getErr) {
			return nil, controller.ReconcileResult{}, nil
		}
		if getErr != nil {
			return nil, controller.ReconcileResult{}, classifyReadError(getErr)
		}
		if confirmed.UID != r.current.UID || confirmed.Status.Phase.IsTerminal() || confirmed.DeletionTimestamp != nil {
			return nil, controller.ReconcileResult{}, nil
		}
		if confirmed.Status.Phase == ebsv1.BuildPending && slices.Equal(confirmed.Spec.Packages, packages) {
			return confirmed, controller.ReconcileResult{}, nil
		}
		return nil, controller.ReconcileResult{RequeueAfter: conflictRequeueDelay}, nil
	case clientpkg.WriteRejected:
		result, classified := classifyUpdateRejection(writeErr, err)
		return nil, result, classified
	case clientpkg.WriteNotSent:
		return nil, controller.ReconcileResult{}, classifyNotSentWrite(err)
	default:
		return nil, controller.ReconcileResult{}, err
	}
}
