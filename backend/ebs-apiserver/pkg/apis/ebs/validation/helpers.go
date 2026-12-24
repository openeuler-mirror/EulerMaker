package validation

import (
	"regexp"
	"strings"
	"unicode"

	"gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var commitIDPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// An empty filename denotes a failure before spec discovery.
func specResultFile(key string) (string, bool) {
	repo, file, found := strings.Cut(key, "/")
	valid := found && repo != "" && repo != "." && repo != ".." && !strings.Contains(key, "\\") &&
		!strings.Contains(file, "/") && (file == "" || strings.HasSuffix(file, ".spec"))
	return file, valid
}

func validateBuildPayload(raw string) field.ErrorList {
	// Use the same YAML decoder as BuildInfo so integers remain distinct from strings and floats.
	var payload map[string]any
	// Preserve the existing Controller error handling for malformed or non-map build payloads.
	if err := yaml.Unmarshal([]byte(raw), &payload); err != nil {
		return nil
	}
	var errs field.ErrorList
	path := field.NewPath("spec", "buildPayload")
	for key := range payload {
		if strings.EqualFold(key, "source_plan") {
			errs = append(errs, field.Forbidden(path.Child("source_plan"),
				"source_plan is generated from Snapshot and cannot be configured in buildPayload"))
			break
		}
	}
	if value, exists := payload["timeout_seconds"]; exists {
		if seconds, ok := value.(int); !ok || seconds < 1 {
			errs = append(errs, field.Invalid(path.Child("timeout_seconds"), field.OmitValueType{}, "must be a positive integer"))
		}
	}
	if value, exists := payload["skip_check"]; exists {
		errs = append(errs, validateSkipCheck(value, path.Child("skip_check"))...)
	}
	return errs
}

func validateSkipCheck(value any, path *field.Path) field.ErrorList {
	items, ok := value.([]any)
	if !ok {
		return field.ErrorList{field.Invalid(path, field.OmitValueType{}, `must be a list of spec names or ["*"]`)}
	}
	var errs field.ErrorList
	for i, item := range items {
		name, ok := item.(string)
		if name == "*" {
			if len(items) != 1 {
				return field.ErrorList{field.Invalid(path, field.OmitValueType{}, "wildcard * must be the only entry")}
			}
			continue
		}
		if !ok || name == "" || strings.ContainsAny(name, "/\\*") || strings.IndexFunc(name, unicode.IsSpace) >= 0 {
			errs = append(errs, field.Invalid(path.Index(i), field.OmitValueType{},
				"must be a non-empty spec name without whitespace, path separators or wildcards"))
		}
	}
	return errs
}

func validateDefaultRef(ref string, refPath *field.Path) field.ErrorList {
	if ref != "" && !validFullGitRef(ref) {
		return field.ErrorList{field.Invalid(refPath, ref, "must be a valid full Git ref starting with refs/")}
	}
	return nil
}

func validatePackageRepos(repos []ebsv1.PackageRepo, path *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	for i, repo := range repos {
		allErrs = append(allErrs, validateDefaultRef(repo.Ref, path.Index(i).Child("ref"))...)
		if repo.CommitID != "" && !commitIDPattern.MatchString(repo.CommitID) {
			allErrs = append(allErrs, field.Invalid(path.Index(i).Child("commitID"), repo.CommitID, "must be a full 40-character lowercase hexadecimal commit ID"))
		}
	}
	return allErrs
}

// validFullGitRef checks Git ref-name syntax without normalization or remote access.
func validFullGitRef(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || strings.HasSuffix(ref, ".") ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.ContainsAny(ref, " ~^:?*[\\") {
		return false
	}
	for _, ch := range ref {
		if ch < 0x20 || ch == 0x7f {
			return false
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
