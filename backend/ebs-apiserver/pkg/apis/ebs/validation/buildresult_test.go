package validation

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ebsv1 "ebs-api/ebs/v1"
)

func TestValidateBuildResult(t *testing.T) {
	const name = "22222222-2222-4222-8222-222222222222"
	parent := &ebsv1.Build{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "owner"}}
	result := &ebsv1.BuildResult{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, ebsv1.SchemeGroupVersion.WithKind("Build"))},
		},
		Status: ebsv1.BuildResultStatus{SpecResults: map[string]ebsv1.SpecResultPhase{
			"kernel/kernel.spec":      ebsv1.SpecSucceeded,
			"kernel/haoc-kernel.spec": ebsv1.SpecBuildFailed,
			"foo/":                    ebsv1.SpecPrepareFailed,
			"bar/":                    ebsv1.SpecBuildFailed,
		}},
	}
	if errs := ValidateBuildResult(result); len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, phase := range ebsv1.SpecResultPhaseValues() {
		obj := result.DeepCopy()
		obj.Status.SpecResults["repo/x.spec"] = ebsv1.SpecResultPhase(phase)
		want := false
		switch ebsv1.SpecResultPhase(phase) {
		case ebsv1.SpecSucceeded, ebsv1.SpecInstallFailed, ebsv1.SpecPrepareFailed, ebsv1.SpecBuildFailed, ebsv1.SpecRpmDependsMissing, ebsv1.SpecArchUnsupported:
			want = true
		}
		if errs := ValidateBuildResult(obj); (len(errs) == 0) != want {
			t.Errorf("status %s: expected valid=%t, errors=%v", phase, want, errs)
		}
	}
	result.Status.SpecResults = map[string]ebsv1.SpecResultPhase{}
	if errs := ValidateBuildResult(result); len(errs) != 0 {
		t.Fatalf("empty result: %v", errs)
	}
	for _, tc := range []struct {
		name   string
		change func(*ebsv1.BuildResult)
	}{
		{"missing map", func(b *ebsv1.BuildResult) { b.Status.SpecResults = nil }},
		{"finalizer", func(b *ebsv1.BuildResult) { b.Finalizers = []string{"ebs.io/block"} }},
		{"missing owner", func(b *ebsv1.BuildResult) { b.OwnerReferences = nil }},
		{"wrong kind", func(b *ebsv1.BuildResult) { b.OwnerReferences[0].Kind = "BuildInfo" }},
		{"wrong name", func(b *ebsv1.BuildResult) { b.OwnerReferences[0].Name = "11111111-1111-4111-8111-111111111111" }},
		{"missing UID", func(b *ebsv1.BuildResult) { b.OwnerReferences[0].UID = "" }},
		{"not controller", func(b *ebsv1.BuildResult) { b.OwnerReferences[0].Controller = nil }},
	} {
		obj := result.DeepCopy()
		tc.change(obj)
		if len(ValidateBuildResult(obj)) == 0 {
			t.Errorf("accepted %s", tc.name)
		}
	}
	for _, tc := range []struct {
		key   string
		phase ebsv1.SpecResultPhase
	}{
		{"repo", ebsv1.SpecSucceeded},
		{"repo/dir/a.spec", ebsv1.SpecSucceeded},
		{"../x.spec", ebsv1.SpecSucceeded},
		{"repo/x", ebsv1.SpecSucceeded},
		{"repo/", ebsv1.SpecSucceeded},
		{"repo/", ebsv1.SpecArchUnsupported},
		{"repo/x.spec", ""},
		{"repo/x.spec", "Unknown"},
	} {
		obj := result.DeepCopy()
		obj.Status.SpecResults[tc.key] = tc.phase
		if errs := ValidateBuildResult(obj); len(errs) != 1 || errs[0].Field != "status.specResults["+tc.key+"]" {
			t.Errorf("invalid entry %+v: %v", tc, errs)
		}
	}
}
