package validation

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	ebsv1 "ebs-api/ebs/v1"
)

func TestProjectMemberLabels(t *testing.T) {
	for _, tc := range []struct {
		user, role string
		valid      bool
	}{
		{"alice", "owner", true}, {"bob", "editor", false}, {"carol", "builder", true},
		{"alice", "true", false}, {"alice", "", false}, {"alice", "admin", false},
		{"", "builder", false}, {"invalid/user", "owner", false},
	} {
		obj := validProject()
		key := ebsv1.ProjectMemberUserLabelPrefix + tc.user
		obj.Labels[key] = tc.role
		obj.Labels["custom"] = "true"
		for op, errs := range map[string]field.ErrorList{"create": ValidateProject(obj), "update": ValidateProjectUpdate(obj, validProject())} {
			if (len(errs) == 0) != tc.valid || len(errs) > 0 && errs[0].Field != "metadata.labels["+key+"]" {
				t.Errorf("%s %s=%q: %v", op, key, tc.role, errs)
			}
		}
	}
}

func TestValidateProjectBuildTargets(t *testing.T) {
	content := &ebsv1.BuildTargetContent{Targets: map[string]ebsv1.BuildTargetConfigEntry{
		"openEuler": {Arches: map[string]ebsv1.BuildTargetArch{"x86_64": {}, "aarch64": {}}},
		"other":     {Arches: map[string]ebsv1.BuildTargetArch{"riscv64": {}}},
	}}
	for _, tc := range []struct {
		name, distro   string
		arches, fields []string
	}{
		{"configured", "openEuler", []string{"x86_64", "aarch64"}, nil},
		{"unknown distro", "missing", []string{"x86_64"}, []string{"spec.distro"}},
		{"case sensitive distro", "openeuler", []string{"x86_64"}, []string{"spec.distro"}},
		{"arch belongs to another distro", "openEuler", []string{"riscv64"}, []string{"spec.buildArches[0]"}},
		{"all missing arches reported", "openEuler", []string{"x86_64", "unknown", "riscv64"}, []string{"spec.buildArches[1]", "spec.buildArches[2]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := &ebsv1.Project{Spec: ebsv1.ProjectSpec{Distro: tc.distro, BuildArches: tc.arches}}
			errs := ValidateProjectBuildTargets(project, content)
			var fields []string
			for _, err := range errs {
				fields = append(fields, err.Field)
			}
			if !slices.Equal(fields, tc.fields) {
				t.Fatalf("errors=%v want fields=%v", errs, tc.fields)
			}
		})
	}
}

func TestPackageRepoCommitID(t *testing.T) {
	for _, tc := range []struct {
		commitID string
		valid    bool
	}{
		{"", true},
		{"0123456789abcdef0123456789abcdef01234567", true},
		{"abc123", false},
		{"refs/heads/main", false},
	} {
		project := validProject()
		project.Spec.PackageRepos = []ebsv1.PackageRepo{{Name: "gcc", URL: "https://example.com/gcc.git", CommitID: tc.commitID}}
		snapshot := &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{PackageRepos: project.Spec.PackageRepos}}
		for operation, errs := range map[string]field.ErrorList{
			"project create":  ValidateProject(project),
			"project update":  ValidateProjectUpdate(project, validProject()),
			"snapshot create": ValidateSnapshot(snapshot),
			"snapshot update": ValidateSnapshotUpdate(snapshot, snapshot.DeepCopy()),
		} {
			if tc.valid {
				assertErrorList(t, errs, 0, nil)
			} else if len(errs) != 1 || errs[0].Field != "spec.packageRepos[0].commitID" {
				t.Fatalf("%s commitID=%q errors=%v", operation, tc.commitID, errs)
			}
		}
	}
}

func TestProjectBuildPurpose(t *testing.T) {
	for _, labels := range []map[string]string{nil, {ebsv1.BuildPurposeLabel: ebsv1.BuildPurposeGating}, {ebsv1.BuildPurposeLabel: ""}, {ebsv1.BuildPurposeLabel: "other"}} {
		project := validProject()
		for key, role := range labels {
			project.Labels[key] = role
		}
		value, set := labels[ebsv1.BuildPurposeLabel]
		for operation, errs := range map[string]field.ErrorList{
			"create": ValidateProject(project), "update": ValidateProjectUpdate(project, validProject()),
		} {
			if set && value != ebsv1.BuildPurposeGating {
				assertErrorList(t, errs, 1, map[string]field.ErrorType{
					"metadata.labels[ebs.io/build-purpose]": field.ErrorTypeNotSupported,
				})
			} else if len(errs) != 0 {
				t.Fatalf("%s: %v", operation, errs)
			}
		}
	}
}

func TestProjectBuildArchUniqueness(t *testing.T) {
	tests := []struct {
		name    string
		targets []string
		wantErr bool
	}{
		{"duplicate", []string{"x86_64", "x86_64"}, true},
		{"different arch", []string{"x86_64", "aarch64"}, false},
		{"distinct names", []string{"c", "b-c"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project := validProject()
			project.Spec.BuildArches = tt.targets
			for operation, errs := range map[string]field.ErrorList{
				"create": ValidateProject(project),
				"update": ValidateProjectUpdate(project, validProject()),
			} {
				if !tt.wantErr {
					if len(errs) != 0 {
						t.Fatalf("%s: unexpected errors: %v", operation, errs)
					}
					continue
				}
				if len(errs) != 1 || errs[0].Type != field.ErrorTypeDuplicate || errs[0].Field != "spec.buildArches[1]" {
					t.Fatalf("%s: expected duplicate target error, got %v", operation, errs)
				}
			}
		})
	}
}

func TestProjectPackageRepoNameUniqueness(t *testing.T) {
	tests := []struct {
		name       string
		repos      []ebsv1.PackageRepo
		wantFields map[string]field.ErrorType
	}{
		{name: "empty list"},
		{name: "reserved spec separator with explicit URL", repos: []ebsv1.PackageRepo{
			{Name: "kernel/haoc-kernel.spec", URL: "https://example.com/kernel.git"},
		}, wantFields: map[string]field.ErrorType{"spec.packageRepos[0].name": field.ErrorTypeInvalid}},
		{name: "different names with same URL", repos: []ebsv1.PackageRepo{{Name: "a", URL: "https://example.com/repo.git"}, {Name: "b", URL: "https://example.com/repo.git"}}},
		{name: "duplicate with empty refs", repos: []ebsv1.PackageRepo{{Name: "a"}, {Name: "a"}}, wantFields: map[string]field.ErrorType{"spec.packageRepos[1].name": field.ErrorTypeDuplicate}},
		{name: "duplicate with different URL and ref", repos: []ebsv1.PackageRepo{
			{Name: "a", URL: "https://example.com/a.git", Ref: "refs/heads/main"},
			{Name: "a", URL: "https://example.com/b.git", Ref: "refs/tags/v1"},
		}, wantFields: map[string]field.ErrorType{"spec.packageRepos[1].name": field.ErrorTypeDuplicate}},
		{name: "nonadjacent duplicates", repos: []ebsv1.PackageRepo{{Name: "a"}, {Name: "b"}, {Name: "a"}, {Name: "a"}}, wantFields: map[string]field.ErrorType{"spec.packageRepos[2].name": field.ErrorTypeDuplicate, "spec.packageRepos[3].name": field.ErrorTypeDuplicate}},
		{name: "empty names remain required", repos: []ebsv1.PackageRepo{{}, {}}, wantFields: map[string]field.ErrorType{"spec.packageRepos[0].name": field.ErrorTypeRequired, "spec.packageRepos[1].name": field.ErrorTypeRequired}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project := validProject()
			project.Spec.PackageURLTemplate = "https://example.com/{name}.git"
			project.Spec.PackageRepos = tt.repos
			for operation, errs := range map[string]field.ErrorList{
				"create": ValidateProject(project),
				"update": ValidateProjectUpdate(project, validProject()),
			} {
				if len(errs) != len(tt.wantFields) {
					t.Fatalf("%s: unexpected errors: %v", operation, errs)
				}
				for _, err := range errs {
					if want, ok := tt.wantFields[err.Field]; !ok || err.Type != want {
						t.Errorf("%s: unexpected error: %v", operation, err)
					}
				}
			}
		})
	}
}

func TestValidateProject(t *testing.T) {
	tests := []struct {
		name       string
		project    *ebsv1.Project
		wantErrs   int
		wantFields map[string]field.ErrorType
	}{
		{
			name:    "valid",
			project: validProject(),
		},
		{
			name: "requires name",
			project: &ebsv1.Project{
				Spec: validProjectSpec(),
			},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"metadata.name": field.ErrorTypeRequired,
			},
		},
		{
			name: "requires dns1123 name",
			project: &ebsv1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "Invalid_Name"},
				Spec:       validProjectSpec(),
			},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"metadata.name": field.ErrorTypeInvalid,
			},
		},
		{
			name: "rejects reserved default name",
			project: &ebsv1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
				Spec:       validProjectSpec(),
			},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"metadata.name": field.ErrorTypeForbidden,
			},
		},
		{
			name: "requires distro and build arches",
			project: &ebsv1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "project-a"},
			},
			wantErrs: 2,
			wantFields: map[string]field.ErrorType{
				"spec.distro":      field.ErrorTypeRequired,
				"spec.buildArches": field.ErrorTypeRequired,
			},
		},
		{
			name: "requires distro and nonempty arch",
			project: &ebsv1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "project-a"},
				Spec: ebsv1.ProjectSpec{
					BuildArches: []string{""},
				},
			},
			wantErrs: 2,
			wantFields: map[string]field.ErrorType{
				"spec.distro":         field.ErrorTypeRequired,
				"spec.buildArches[0]": field.ErrorTypeRequired,
			},
		},
		{
			name: "validates package refs",
			project: &ebsv1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "project-a"},
				Spec: ebsv1.ProjectSpec{
					Distro: "openEuler", BuildArches: []string{"x86_64"},
					PackageRepos: []ebsv1.PackageRepo{{Name: "pkg-a", URL: "https://example.com/pkg-a.git", Ref: "refs/heads/"}},
				},
			},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"spec.packageRepos[0].ref": field.ErrorTypeInvalid,
			},
		},
		{
			name: "requires package repo name",
			project: &ebsv1.Project{
				ObjectMeta: metav1.ObjectMeta{Name: "project-a"},
				Spec: ebsv1.ProjectSpec{
					Distro: "openEuler", BuildArches: []string{"x86_64"},
					PackageRepos: []ebsv1.PackageRepo{{
						Ref: "refs/heads/main",
					}},
				},
			},
			wantErrs: 1,
			wantFields: map[string]field.ErrorType{
				"spec.packageRepos[0].name": field.ErrorTypeRequired,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.project.Labels = validProject().Labels
			errs := ValidateProject(tt.project)
			assertErrorList(t, errs, tt.wantErrs, tt.wantFields)
		})
	}
}

func TestValidateProjectDefaultRef(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ref     string
		invalid bool
	}{
		{name: "omitted"},
		{name: "branch", ref: "refs/heads/release/main"},
		{name: "tag", ref: "refs/tags/v1.0"},
		{name: "PR", ref: "refs/merge-requests/501/head"},
		{name: "commit", ref: "0123456789012345678901234567890123456789", invalid: true},
		{name: "bare branch", ref: "main", invalid: true},
		{name: "empty component", ref: "refs/tags/", invalid: true},
		{name: "unsafe ref", ref: "refs/heads/bad..branch", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := validProject()
			obj.Spec.DefaultRef = tc.ref
			snapshot := &ebsv1.Snapshot{Spec: ebsv1.SnapshotSpec{DefaultRef: tc.ref}}
			for _, errs := range []field.ErrorList{ValidateProject(obj), ValidateProjectUpdate(obj, validProject()), ValidateSnapshot(snapshot), ValidateSnapshotUpdate(snapshot, snapshot.DeepCopy())} {
				if (len(errs) > 0) != tc.invalid {
					t.Fatalf("errors=%v, want invalid=%v", errs, tc.invalid)
				}
				for _, err := range errs {
					if err.Field != "spec.defaultRef" {
						t.Fatalf("unexpected error: %v", err)
					}
				}
			}
		})
	}
}

func TestValidateProjectUpdate(t *testing.T) {
	errs := ValidateProjectUpdate(&ebsv1.Project{}, validProject())
	assertErrorList(t, errs, 5, map[string]field.ErrorType{
		"metadata.labels":  field.ErrorTypeRequired,
		"spec.distro":      field.ErrorTypeRequired,
		"metadata.name":    field.ErrorTypeRequired,
		"spec.buildArches": field.ErrorTypeRequired,
	})
}

func TestProjectRequiresOwner(t *testing.T) {
	old := validProject()
	for _, tc := range []struct {
		name   string
		labels map[string]string
		valid  bool
	}{
		{"missing", nil, false},
		{"last owner demoted", map[string]string{"ebs.io/member-user.creator": "builder", "other": "owner"}, false},
		{"multiple owners", map[string]string{"ebs.io/member-user.creator": "owner", "ebs.io/member-user.bob": "owner"}, true},
		{"replacement", map[string]string{"ebs.io/member-user.bob": "owner"}, true},
	} {
		obj := old.DeepCopy()
		obj.Labels = tc.labels
		for _, errs := range []field.ErrorList{ValidateProject(obj), ValidateProjectUpdate(obj, old)} {
			if (len(errs) == 0) != tc.valid {
				t.Errorf("%s: %v", tc.name, errs)
			}
		}
	}
}

func TestProjectDistroIsImmutable(t *testing.T) {
	old := validProject()
	updated := old.DeepCopy()
	updated.Spec.BuildArches = []string{"x86_64", "aarch64"}
	assertErrorList(t, ValidateProjectUpdate(updated, old), 0, nil)
	updated.Spec.Distro = "another-distro"
	assertErrorList(t, ValidateProjectUpdate(updated, old), 1, map[string]field.ErrorType{
		"spec.distro": field.ErrorTypeInvalid,
	})
}

func TestValidateProjectUpdateRequiresPackageRepoName(t *testing.T) {
	newProject := validProject()
	newProject.Spec.PackageRepos = []ebsv1.PackageRepo{{
		Ref: "refs/heads/main",
	}}
	err := ValidateProjectUpdate(newProject, validProject())
	assertErrorList(t, err, 1, map[string]field.ErrorType{
		"spec.packageRepos[0].name": field.ErrorTypeRequired,
	})
}

func TestValidateProjectType(t *testing.T) {
	for _, value := range []string{"personal", "community", "", "invalid"} {
		p := validProject()
		p.Labels[ebsv1.ProjectTypeLabel] = value
		valid := value == "personal" || value == "community"
		if errs := ValidateProject(p); (len(errs) == 0) != valid {
			t.Fatalf("create %q: %v", value, errs)
		}
		if errs := ValidateProjectUpdate(p, validProject()); (len(errs) == 0) != valid {
			t.Fatalf("update %q: %v", value, errs)
		}
	}
}

func TestValidateProjectStatusUpdate(t *testing.T) {
	errs := ValidateProjectStatusUpdate(&ebsv1.Project{}, validProject())
	assertErrorList(t, errs, 0, nil)
}

func validProject() *ebsv1.Project {
	return &ebsv1.Project{
		ObjectMeta: metav1.ObjectMeta{Name: "project-a", Labels: map[string]string{"ebs.io/member-user.creator": "owner"}},
		Spec:       validProjectSpec(),
	}
}

func TestProjectJobRetentionPeriod(t *testing.T) {
	project := validProject()
	project.Annotations = map[string]string{ebsv1.ProjectJobRetentionPeriodAnnotation: "30d"}
	assertErrorList(t, ValidateProject(project), 0, nil)
	assertErrorList(t, ValidateProjectUpdate(project, validProject()), 0, nil)
	assertErrorList(t, ValidateProjectUpdate(validProject(), project), 0, nil)
	project.Annotations[ebsv1.ProjectJobRetentionPeriodAnnotation] = "12h"
	assertErrorList(t, ValidateProjectUpdate(project, validProject()), 0, nil)
	for _, value := range []string{"", "0d", "24m", "106752d"} {
		project.Annotations[ebsv1.ProjectJobRetentionPeriodAnnotation] = value
		for _, errs := range []field.ErrorList{ValidateProject(project), ValidateProjectUpdate(project, validProject())} {
			assertErrorList(t, errs, 1, map[string]field.ErrorType{
				"metadata.annotations[ebs.io/job-retention-period]": field.ErrorTypeInvalid,
			})
		}
	}
}

func TestValidateProjectArtifactInstance(t *testing.T) {
	content := &ebsv1.ServiceConfigContent{ArtifactManagers: map[string]ebsv1.ServiceEndpoints{
		"default": {},
		"art-01":  {},
		"art-x":   {},
	}}
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		wantErrors  int
	}{
		{"default", nil, 0},
		{"named instance", map[string]string{ebsv1.ProjectArtifactsAnnotation: "art-01"}, 0},
		{"nonnumeric instance", map[string]string{ebsv1.ProjectArtifactsAnnotation: "art-x"}, 0},
		{"missing instance", map[string]string{ebsv1.ProjectArtifactsAnnotation: "art-02"}, 1},
		{"explicit empty instance", map[string]string{ebsv1.ProjectArtifactsAnnotation: ""}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := &ebsv1.Project{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations}}
			errs := ValidateProjectArtifactInstance(project, content)
			if len(errs) != tc.wantErrors {
				t.Fatalf("errors = %v, want %d", errs, tc.wantErrors)
			}
			if len(errs) > 0 && errs[0].Field != "metadata.annotations[ebs.io/artifacts]" {
				t.Fatalf("field = %q", errs[0].Field)
			}
		})
	}
}

func validProjectSpec() ebsv1.ProjectSpec {
	return ebsv1.ProjectSpec{
		Distro: "openEuler", BuildArches: []string{"x86_64"},
	}
}

func TestProjectPackageURLTemplate(t *testing.T) {
	for _, tc := range []struct {
		name, template, url string
		valid               bool
	}{
		{"template", "https://example.com/{name}.git", "", true},
		{"explicit", "", "https://example.com/override.git", true},
		{"override", "https://example.com/{name}.git", "git@example.com:override.git", true},
		{"missing", "", "", false},
		{"host", "https://{name}.example.com/repo.git", "", false},
		{"credentials", "https://user:secret@example.com/{name}.git", "", false},
		{"query", "https://example.com/repo?name={name}", "", false},
		{"duplicate", "https://example.com/{name}/{name}", "", false},
		{"unknown", "https://example.com/{name}/{other}", "", false},
		{"scheme", "file:///tmp/{name}", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := validProject()
			p.Spec.PackageURLTemplate = tc.template
			p.Spec.PackageRepos = []ebsv1.PackageRepo{{Name: "gcc", URL: tc.url}}
			for _, errs := range []field.ErrorList{ValidateProject(p), ValidateProjectUpdate(p, validProject())} {
				if (len(errs) == 0) != tc.valid {
					t.Fatalf("errors=%v, valid=%v", errs, tc.valid)
				}
			}
			if p.Spec.PackageRepos[0].URL != tc.url {
				t.Fatal("validation mutated Project")
			}
		})
	}
}
