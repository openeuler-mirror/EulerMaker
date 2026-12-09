package validation

import (
	"reflect"

	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func ValidateSnapshot(obj *ebsv1.Snapshot) field.ErrorList {
	allErrs := validateDefaultRef(obj.Spec.DefaultRef, field.NewPath("spec", "defaultRef"))
	return append(allErrs, validatePackageRepos(obj.Spec.PackageRepos, field.NewPath("spec", "packageRepos"))...)
}

func ValidateSnapshotUpdate(newObj, oldObj *ebsv1.Snapshot) field.ErrorList {
	errs := ValidateSnapshot(newObj)
	if !reflect.DeepEqual(newObj.Spec, oldObj.Spec) {
		errs = append(errs, field.Forbidden(field.NewPath("spec"), "Snapshot inputs are immutable"))
	}
	return errs
}

func ValidateSnapshotStatusUpdate(obj, old *ebsv1.Snapshot) field.ErrorList {
	var errs field.ErrorList
	root := field.NewPath("status", "packageRepoStatuses")
	repos := make(map[string]ebsv1.PackageRepo, len(obj.Spec.PackageRepos))
	for _, repo := range obj.Spec.PackageRepos {
		repos[repo.Name] = repo
	}
	for name, status := range obj.Status.PackageRepoStatuses {
		p := root.Key(name)
		repo, ok := repos[name]
		if !ok {
			errs = append(errs, field.Forbidden(p, "unknown package"))
			continue
		}
		if status.CommitID != "" && (!ebsv1.ValidSourceCommit(status.CommitID) || status.CloneURL == "" || repo.CommitID != "" && status.CommitID != repo.CommitID) {
			errs = append(errs, field.Forbidden(p.Child("commitID"), "full commit and cloneURL must match the package input"))
		}
		if status.SourceManifest == nil {
			if len(status.Sources) != 0 {
				errs = append(errs, field.Forbidden(p, "source manifest is required before source results"))
			}
		} else {
			if status.CommitID == "" {
				errs = append(errs, field.Required(p.Child("commitID"), "main commit must be fixed first"))
			}
			if err := status.SourceManifest.Validate(); err != nil {
				errs = append(errs, field.Forbidden(p.Child("sourceManifest"), err.Error()))
			} else {
				inputs := make(map[string]ebsv1.SourceRepository)
				for _, source := range status.SourceManifest.Sources {
					inputs[source.Name] = source
				}
				for key, source := range status.Sources {
					input, exists := inputs[key]
					q := p.Child("sources").Key(key)
					if !exists || source.OriginURL != input.URL {
						errs = append(errs, field.Forbidden(q, "source must match manifest"))
						continue
					}
					if !ebsv1.ValidSourceRefState(input, source) {
						errs = append(errs, field.Forbidden(q, "refValue must match the source selector"))
					}
					if input.RefFrom != nil && source.RefValue != "" && input.RefFrom.Source != "main" {
						dependency := status.Sources[input.RefFrom.Source]
						if !ebsv1.ValidSourceCommit(dependency.CommitID) || dependency.CloneURL == "" || dependency.Error != nil {
							errs = append(errs, field.Forbidden(q, "refFrom dependency must be fixed first"))
						}
					}
					if source.CommitID != "" && (!ebsv1.ValidSourceCommit(source.CommitID) || source.CloneURL == "" || source.Error != nil || input.CommitID != "" && source.CommitID != input.CommitID) {
						errs = append(errs, field.Forbidden(q, "resolved source requires matching commit, cloneURL and no error"))
					}
				}
			}
		}
		if obj.Status.Phase == ebsv1.SnapshotActive && !status.SourcesReady() && (status.Error == nil || status.Error.Retryable) {
			errs = append(errs, field.Forbidden(p, "Active Snapshot requires ready or permanently failed package results"))
		}
	}
	for name, previous := range old.Status.PackageRepoStatuses {
		next, exists := obj.Status.PackageRepoStatuses[name]
		p := root.Key(name)
		if previous.CommitID != "" && (!exists || next.CommitID != previous.CommitID || next.CloneURL != previous.CloneURL) {
			errs = append(errs, field.Forbidden(p, "fixed main source is immutable"))
		}
		if previous.SourceManifest != nil && !reflect.DeepEqual(previous.SourceManifest, next.SourceManifest) {
			errs = append(errs, field.Forbidden(p.Child("sourceManifest"), "frozen manifest is immutable"))
		}
		for key, source := range previous.Sources {
			if source.RefValue != "" && source.RefValue != next.Sources[key].RefValue {
				errs = append(errs, field.Forbidden(p.Child("sources").Key(key), "fixed refFrom value is immutable"))
			}
			if source.CommitID != "" && !reflect.DeepEqual(source, next.Sources[key]) {
				errs = append(errs, field.Forbidden(p.Child("sources").Key(key), "fixed source is immutable"))
			}
		}
		if previous.SourcesReady() && !reflect.DeepEqual(previous, next) {
			errs = append(errs, field.Forbidden(p, "completed source plan is immutable"))
		}
	}
	return errs
}
