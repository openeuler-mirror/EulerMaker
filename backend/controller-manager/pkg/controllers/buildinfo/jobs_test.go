package buildinfo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/controllers/buildinfo/rpmver"
	"controller-manager/pkg/controllers/buildinfo/specparse"
	"controller-manager/pkg/labelcodec"
	ebsv1 "ebs-api/ebs/v1"
)

// --- deterministic naming & label encoding ---

func TestApplyJobPhaseReplacesDiagnostic(t *testing.T) {
	for _, phase := range []ebsv1.JobPhase{ebsv1.JobPending, ebsv1.JobRunning, ebsv1.JobSucceeded, ebsv1.JobFailed} {
		t.Run(string(phase), func(t *testing.T) {
			result := ebsv1.SpecResult{
				Status: ebsv1.SpecBuildFailed, Message: "old build failure",
				MissingDeps: map[string]ebsv1.MissingDep{"old-dep": {}},
			}
			job := testJobObj(testBuildInfoObj(ebsv1.BuildInfoProcessing), "a", 2, phase)
			job.Status.Result = &ebsv1.JobResult{Status: ebsv1.JobResultSucceeded}
			if !applyJobPhase(&result, job) {
				t.Fatal("Job phase was not applied")
			}
			if phase == ebsv1.JobFailed {
				if result.Message != "job "+job.Name+" failed" {
					t.Fatalf("message = %q", result.Message)
				}
			} else {
				if result.Message != "" {
					t.Fatalf("stale diagnostic message: %q", result.Message)
				}
			}
			if len(result.MissingDeps) != 0 {
				t.Fatalf("stale missing dependencies: %v", result.MissingDeps)
			}
		})
	}
}

func TestApplyJobPhaseRetainsParseWarningUntilTerminal(t *testing.T) {
	const warning = specparse.RawFallbackWarning + "Unknown option v in pytest()"
	for _, phase := range []ebsv1.JobPhase{ebsv1.JobPending, ebsv1.JobRunning, ebsv1.JobSucceeded, ebsv1.JobFailed, ebsv1.JobAborted} {
		t.Run(string(phase), func(t *testing.T) {
			result := ebsv1.SpecResult{SpecName: "a", Status: ebsv1.SpecPrepared, Message: warning}
			job := testJobObj(testBuildInfoObj(ebsv1.BuildInfoProcessing), "a", 1, phase)
			job.Status.Result = &ebsv1.JobResult{Status: ebsv1.JobResultSucceeded}
			applyJobPhase(&result, job)
			switch phase {
			case ebsv1.JobPending, ebsv1.JobRunning:
				if result.Status != ebsv1.SpecRunning || result.Message != warning {
					t.Fatalf("warning not retained: %+v", result)
				}
			case ebsv1.JobSucceeded:
				if result.Status != ebsv1.SpecSucceeded || result.Message != "" {
					t.Fatalf("successful build retained warning: %+v", result)
				}
			default:
				if result.Status != ebsv1.SpecBuildFailed || result.Message == "" || strings.Contains(result.Message, warning) {
					t.Fatalf("failure did not replace warning: %+v", result)
				}
			}
		})
	}
}

func TestJobResultInvalidDiagnostic(t *testing.T) {
	for _, test := range []struct {
		name    string
		result  *ebsv1.JobResult
		message string
	}{
		{name: "missing", message: "has no script result"},
		{name: "invalid", result: &ebsv1.JobResult{}, message: "has invalid script result"},
	} {
		t.Run(test.name, func(t *testing.T) {
			job := testJobObj(testBuildInfoObj(ebsv1.BuildInfoProcessing), "a", 1, ebsv1.JobSucceeded)
			job.Status.Result = test.result
			result := ebsv1.SpecResult{Status: ebsv1.SpecRunning}
			applyJobPhase(&result, job)
			if result.Status != ebsv1.SpecBuildFailed || result.Message != "job "+job.Name+" "+test.message {
				t.Fatalf("invalid Job result diagnostic = %+v", result)
			}
		})
	}
}

func TestJobNameForDeterministic(t *testing.T) {
	first := jobNameFor("uid-1", "a", 2)
	if first != jobNameFor("uid-1", "a", 2) {
		t.Fatal("jobNameFor not deterministic")
	}
	if !strings.HasPrefix(first, "a-") {
		t.Fatalf("jobNameFor = %q, want specName- prefix", first)
	}
	if got := len(first) - len("a-"); got != 16 {
		t.Fatalf("hash suffix length = %d, want 16 lowercase hex chars", got)
	}
	if jobNameFor("uid-1", "a", 3) == first || jobNameFor("uid-2", "a", 2) == first ||
		jobNameFor("uid-1", "b", 2) == first {
		t.Fatal("jobNameFor must vary with generation, uid and spec")
	}
}

func TestEncodedSpecJobIdentityAndBackfill(t *testing.T) {
	const raw = "dvd+rw-tools"
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	job := testJobObj(bi, raw, 1, ebsv1.JobRunning)
	if !strings.HasPrefix(job.Name, "dvd_2Brw-tools-") || job.Labels[ebsv1.JobSpecNameLabel] != "dvd_2Brw-tools" {
		t.Fatalf("unsafe SPEC name was not encoded: name=%q label=%q", job.Name, job.Labels[ebsv1.JobSpecNameLabel])
	}
	if err := verifyJobIdentity(job, bi, raw, 1); err != nil {
		t.Fatalf("encoded Job identity rejected: %v", err)
	}
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{raw: {}})
	next := bi.DeepCopy()
	(&Controller{}).backfillJobs(&reconcileRound{current: bi}, next, []ebsv1.Job{*job}, nil)
	if got := next.Status.SpecResults.Entry(raw); got.DispatchCount != 1 || got.Status != ebsv1.SpecRunning {
		t.Fatalf("encoded spec result = %+v", got)
	}
}

func TestJobGenerationRequiresBuildInfoUIDInName(t *testing.T) {
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = "current-buildinfo"
	job := testJobObj(bi, "a", 1, ebsv1.JobRunning)
	if got := jobGeneration(job, string(bi.UID), "a"); got != 1 {
		t.Fatalf("matching Job generation = %d, want 1", got)
	}
	job.Name = "a-1-unrelated"
	if err := verifyJobIdentity(job, bi, "a", 1); err == nil {
		t.Fatal("unrelated Job name accepted")
	}
	if got := jobGeneration(job, string(bi.UID), "a"); got != 0 {
		t.Fatalf("unrelated Job generation = %d, want 0", got)
	}
	job.Name = jobNameFor("previous-buildinfo", "a", 1)
	if err := verifyJobIdentity(job, bi, "a", 1); err == nil {
		t.Fatal("foreign Job name accepted")
	}
	if got := jobGeneration(job, string(bi.UID), "a"); got != 0 {
		t.Fatalf("foreign Job generation = %d, want 0", got)
	}
}

func TestPackageNameLabelValue(t *testing.T) {
	tests := []struct {
		name, want string
	}{
		{"a", "a"},
		{"my-pkg_1.0", "my-pkg_5F1.0"},
		{"dvd+rw-tools", "dvd_2Brw-tools"},
		{"pkg.", "pkg_2E"},
		{"中文+包", labelcodec.Encode("中文+包")},
		{strings.Repeat("x", 70), strings.Repeat("x", 63)},
		{strings.Repeat("a", 62) + "-" + strings.Repeat("b", 10), strings.Repeat("a", 62)},
		{strings.Repeat("a", 62) + "+", strings.Repeat("a", 62)},
	}
	for _, tc := range tests {
		got := packageNameLabelValue(tc.name)
		if got != tc.want {
			t.Errorf("packageNameLabelValue(%q) = %q, want %q", tc.name, got, tc.want)
		}
		if reasons := kvalidation.IsValidLabelValue(got); len(reasons) != 0 {
			t.Errorf("packageNameLabelValue(%q) = %q is invalid: %v", tc.name, got, reasons)
		}
	}
}

// --- Resource merge ---

func TestResolveResourcesMerge(t *testing.T) {
	resource := &ebsv1.BuildResourceContent{
		Default: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "1", "memory": "2Gi"}},
		Packages: map[string]ebsv1.PackageResourceConfig{
			"a": {
				Default: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "2"}},
				Arches: map[string]ebsv1.ResourceRequirements{
					testArch: {Requests: map[string]string{"memory": "4Gi"}},
				},
			},
		},
	}
	merged := resolveResources(resource, "a", testArch)
	if merged.Requests["cpu"] != "2" || merged.Requests["memory"] != "4Gi" {
		t.Fatalf("requests = %v, want cpu=2 memory=4Gi (three-level merge)", merged.Requests)
	}
	if len(merged.Limits) != 0 {
		t.Fatalf("limits = %v, want no limits", merged.Limits)
	}

	resource.Default.Limits = map[string]string{"cpu": "6", "memory": "8Gi"}
	merged = resolveResources(resource, "a", testArch)
	if merged.Limits["cpu"] != "6" || merged.Limits["memory"] != "8Gi" {
		t.Fatalf("expected inherited CPU and memory limits, got %v", merged.Limits)
	}

	// An arch miss stops at the package default level.
	merged = resolveResources(resource, "a", "aarch64")
	if merged.Requests["cpu"] != "2" || merged.Requests["memory"] != "2Gi" {
		t.Fatalf("arch-miss requests = %v, want cpu=2 memory=2Gi", merged.Requests)
	}
	// A package without an entry gets the table default.
	merged = resolveResources(resource, "b", testArch)
	if merged.Requests["cpu"] != "1" || merged.Limits["memory"] != "8Gi" {
		t.Fatalf("default requests/limits = %+v, want cpu=1 memory limit=8Gi", merged)
	}
}

func TestResolveLimitOnlyResources(t *testing.T) {
	resource := &ebsv1.BuildResourceContent{
		Default: ebsv1.ResourceRequirements{Limits: map[string]string{"cpu": "8", "memory": "16Gi"}},
		Packages: map[string]ebsv1.PackageResourceConfig{
			"gcc": {Default: ebsv1.ResourceRequirements{Limits: map[string]string{"cpu": "4"}, Requests: map[string]string{"memory": "2Gi"}}},
		},
	}
	merged := resolveResources(resource, "gcc", testArch)
	if merged.Requests["cpu"] != "4" || merged.Requests["memory"] != "2Gi" || merged.Limits["memory"] != "16Gi" {
		t.Fatalf("resources after overrides: %+v", merged)
	}
	if resource.Default.Requests != nil || resource.Default.Limits["cpu"] != "8" {
		t.Fatal("resource resolution modified the source config")
	}
}

func TestJobResourcesMatchPackageName(t *testing.T) {
	c, _, _, _ := newTestController(t)
	round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: testBuildObj("full")}
	resource := &ebsv1.BuildResourceContent{
		Default: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "4", "memory": "8Gi"}},
		Packages: map[string]ebsv1.PackageResourceConfig{
			"repo1": {
				Default: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "16"}},
				Arches: map[string]ebsv1.ResourceRequirements{
					testArch: {Requests: map[string]string{"memory": "64Gi"}},
				},
			},
			"a": {Default: ebsv1.ResourceRequirements{Requests: map[string]string{"cpu": "32"}}},
		},
	}
	for _, tc := range []struct{ spec, repo, cpu, memory string }{
		{"a", "repo1", "16", "64Gi"},
		{"b", "repo1", "16", "64Gi"},
		{"a", "unconfigured", "4", "8Gi"},
	} {
		t.Run(tc.spec+"/"+tc.repo, func(t *testing.T) {
			depend := dependEntry(tc.spec)
			depend.RepoName = tc.repo
			snapshot := readyJobSnapshot()
			snapshot.Status.PackageRepoStatuses[tc.repo] = snapshot.Status.PackageRepoStatuses["repo1"]
			job := c.jobForSpec(round, tc.spec, &depend, snapshot, testImage, testRepoURL,
				resource, testScriptRef(), "job-resource", 1, nil)
			resources := job.Spec.Resources
			if resources.Requests["cpu"] != tc.cpu || resources.Requests["memory"] != tc.memory ||
				len(resources.Limits) != 0 {
				t.Fatalf("resources = %+v, want cpu request=%s memory=%s", resources, tc.cpu, tc.memory)
			}
		})
	}
}

// --- repo payload helpers ---

func TestRepoPayloadURLs(t *testing.T) {
	if got := repoPayloadURLs("", nil); len(got) != 0 {
		t.Fatalf("empty repo list = %v, want empty", got)
	}
	if got := repoPayloadURLs("", []string{"u1", "u2"}); !reflect.DeepEqual(got, []string{"u1", "u2"}) {
		t.Fatalf("bootstrap-only repos = %v, want u1/u2", got)
	}
	if got := repoPayloadURLs(testRepoURL, []string{"u1"}); !reflect.DeepEqual(got, []string{testRepoURL, "u1"}) {
		t.Fatalf("repos = %v, want contentURL first", got)
	}
}

func TestConfiguredRepoURLs(t *testing.T) {
	for _, tc := range []struct {
		input any
		want  []string
	}{
		{input: "http://repo-a/ http://repo-b/", want: []string{"http://repo-a/", "http://repo-b/"}},
		{input: []any{"http://repo-a/", "http://repo-b/"}, want: []string{"http://repo-a/", "http://repo-b/"}},
		{input: nil},
	} {
		if got := configuredRepoURLs(tc.input); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("configuredRepoURLs(%v) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestBootstrapRepoURLs(t *testing.T) {
	repos := []ebsv1.BootstrapRepo{
		{Name: "base", URL: "https://example.com/base"},
		{Name: "updates", URL: "https://example.com/updates/"},
	}
	got := bootstrapRepoURLs(repos, "aarch64")
	want := []string{"https://example.com/base/aarch64", "https://example.com/updates/aarch64"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bootstrapRepoURLs = %v, want %v", got, want)
	}
	if repos[0].URL != "https://example.com/base" {
		t.Fatalf("bootstrapRepoURLs modified input: %+v", repos)
	}
}

// --- Job construction ---

func TestJobForSpecPriority(t *testing.T) {
	c, _, _, _ := newTestController(t)
	for _, buildType := range ebsv1.BuildTypeValues() {
		for _, priority := range []int64{-10, 0, 100} {
			build := testBuildObj(buildType)
			build.Spec.Priority = &priority
			round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: build}
			depend := dependEntry("a")
			for _, generation := range []int64{1, 2} {
				job := c.jobForSpec(round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL,
					testBuildResourceContent(), testScriptRef(), "job-priority", generation, nil)
				if job.Spec.Priority != priority {
					t.Fatalf("type=%s generation=%d: priority=%d, want %d", buildType, generation, job.Spec.Priority, priority)
				}
			}
		}
	}
}

func mustParseBuildPayload(t *testing.T, round *reconcileRound) {
	t.Helper()
	if err := round.parseBuildPayload(); err != nil {
		t.Fatal(err)
	}
}

func TestJobForSpecTimeout(t *testing.T) {
	c, _, _, _ := newTestController(t)
	depend := dependEntry("a")
	for _, buildType := range ebsv1.BuildTypeValues() {
		for _, tc := range []struct {
			payload string
			want    int64
		}{
			{"", 7200},
			{"timeout_seconds: 1", 1},
			{"timeout_seconds: 21600\nmacros: ['%dist .oe2403']", 21600},
			{"timeout_seconds: 172800", 172800},
			{"timeout_seconds: -1", 7200},
		} {
			round := &reconcileRound{
				current: testBuildInfoObj(ebsv1.BuildInfoProcessing),
				build:   testBuildObj(buildType),
				project: &ebsv1.Project{Spec: ebsv1.ProjectSpec{BuildPayload: "timeout_seconds: 600"}},
			}
			round.current.Spec.BuildPayload = tc.payload
			mustParseBuildPayload(t, round)
			for _, generation := range []int64{1, 2} {
				job := c.jobForSpec(round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL,
					testBuildResourceContent(), testScriptRef(), "job-timeout", generation, nil)
				if job.Spec.TimeoutSeconds != tc.want {
					t.Fatalf("type=%s generation=%d payload=%q: timeout=%d, want %d", buildType, generation, tc.payload, job.Spec.TimeoutSeconds, tc.want)
				}
				if _, ok := payloadFields(t, job.Spec.Payload)["timeout_seconds"]; ok {
					t.Fatal("timeout_seconds must not be sent to the build script")
				}
			}
		}
	}
}

func TestJobForSpecBuildGitRef(t *testing.T) {
	c, _, _, _ := newTestController(t)
	build := testBuildObj("single", "repo1")
	round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: build}
	depend := dependEntry("a")
	snapshot := readyJobSnapshot()
	snapshot.Spec.DefaultRef = "refs/heads/main"
	for _, ref := range []string{"", "refs/merge-requests/501/head", "refs/tags/v1"} {
		build.Annotations = map[string]string{"example.com/other": "ignore", ebsv1.JobGitCommitAnnotation: "forged"}
		if ref != "" {
			build.Annotations[ebsv1.BuildGitRefAnnotation] = ref
		}
		job := c.jobForSpec(round, "a", &depend, snapshot, testImage, testRepoURL,
			testBuildResourceContent(), testScriptRef(), "job-ref", 1, nil)
		if got, ok := job.Annotations[ebsv1.BuildGitRefAnnotation]; got != ref || ok != (ref != "") {
			t.Fatalf("build ref %q: got Job annotations %v", ref, job.Annotations)
		}
		if got := job.Annotations[ebsv1.JobGitCommitAnnotation]; got != payloadFields(t, job.Spec.Payload)["commit_id"] {
			t.Fatalf("build ref %q: Job commit %q differs from the build payload", ref, got)
		}
		if _, ok := job.Annotations["example.com/other"]; ok {
			t.Fatal("unrelated Build annotation copied to Job")
		}
	}
}

func TestJobForSpecGatingPlacement(t *testing.T) {
	c, _, _, _ := newTestController(t)
	for _, buildType := range ebsv1.BuildTypeValues() {
		for _, gating := range []bool{false, true} {
			build := testBuildObj(buildType)
			if gating {
				if build.Labels == nil {
					build.Labels = map[string]string{}
				}
				build.Labels[ebsv1.BuildPurposeLabel] = ebsv1.BuildPurposeGating
			}
			// A later Project edit must not change the Build's frozen purpose.
			project := &ebsv1.Project{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
			if !gating {
				project.Labels[ebsv1.BuildPurposeLabel] = ebsv1.BuildPurposeGating
			}
			round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: build, project: project}
			depend := dependEntry("a")
			for _, generation := range []int64{1, 2} {
				job := c.jobForSpec(round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL,
					testBuildResourceContent(), testScriptRef(), "job-purpose", generation, nil)
				if job.Spec.NodeSelector[runnerArchSelector] != testArch {
					t.Fatal("architecture selector lost")
				}
				if gating {
					want := ebsv1.Toleration{Key: ebsv1.RunnerDedicatedTaint, Value: ebsv1.BuildPurposeGating,
						Operator: ebsv1.TolerationEqual, Effect: ebsv1.TaintEffectNoSchedule}
					if len(job.Spec.NodeSelector) != 2 || job.Spec.NodeSelector[ebsv1.RunnerPoolLabel] != ebsv1.BuildPurposeGating ||
						len(job.Spec.Tolerations) != 1 || job.Spec.Tolerations[0] != want || job.Labels[ebsv1.BuildPurposeLabel] != ebsv1.BuildPurposeGating {
						t.Fatalf("gating placement: %+v", job.Spec)
					}
				} else if len(job.Spec.NodeSelector) != 1 || len(job.Spec.Tolerations) != 0 || job.Labels[ebsv1.BuildPurposeLabel] != "" {
					t.Fatalf("ordinary placement: %+v", job.Spec)
				}
			}
		}
	}
}

func TestJobForSpecConstruction(t *testing.T) {
	c, client, _, _ := newTestController(t)
	key := testNS + "/" + testBuild
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = "bi-job-construct"
	bi.Spec.BuildPayload = "custom: omit\nRepo: http://legacy-override\nrepo: http://base-override\n" +
		"repo_priority: \"7\"\nspec_name: forged\ncommit_id: forged\npreinstall:\n" +
		"- rpm-build\n- systemd-rpm-macros\nmacros:\n- '%_vendor openEuler'\n- '%dist .oe2403sp3'\n"
	bi.Spec.BootstrapRepos = []ebsv1.BootstrapRepo{{Name: "base", URL: "http://bootstrap.local/base"}}
	seeded := client.SeedBuildInfo(bi)
	round := &reconcileRound{key: key, current: seeded, build: testBuildObj("full"), failures: c.newRoundFailures(key)}
	mustParseBuildPayload(t, round)
	round.project = &ebsv1.Project{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		ebsv1.ProjectArtifactsAnnotation:          "art-01",
		ebsv1.ProjectJobRetentionPeriodAnnotation: "30d",
	}}}
	snapshot := testSnapshotObj(repoEntry{name: "repo1", cloneURL: gitURL1, commitID: "1111111111111111111111111111111111111111", declare: true})
	depend := dependEntry("a")
	resource := testBuildResourceContent()

	job := c.jobForSpec(
		round,
		"a",
		&depend,
		snapshot,
		testImage,
		testRepoURL,
		resource,
		testScriptRef(),
		"job-x",
		2,
		nil,
	)
	if len(job.Spec.ScriptRefs) != 1 || job.Spec.ScriptRefs[0].Name != "rpmbuild" {
		t.Fatalf("scriptRefs = %+v", job.Spec.ScriptRefs)
	}

	if job.Name != "job-x" || job.Namespace != testNS {
		t.Fatalf("job meta = %s/%s, want %s/job-x", job.Namespace, job.Name, testNS)
	}
	wantLabels := map[string]string{
		ebsv1.JobRetentionPeriodLabel: "30d",
		ebsv1.JobBuildNameLabel:       testBuild,
		ebsv1.JobSpecNameLabel:        labelcodec.Encode("a"),
		ebsv1.JobPackageNameLabel:     packageNameLabelValue("repo1"),
		ebsv1.BuildTargetArchLabel:    testArch,
	}
	for k, want := range wantLabels {
		if job.Labels[k] != want {
			t.Errorf("label %s = %q, want %q", k, job.Labels[k], want)
		}
	}
	wantAnnotations := map[string]string{
		annDispatchGeneration:            "2",
		ebsv1.ProjectArtifactsAnnotation: "art-01",
		ebsv1.JobGitCommitAnnotation:     "1111111111111111111111111111111111111111",
	}
	if len(job.Annotations) != len(wantAnnotations) {
		t.Fatalf("annotations = %v, want only %v", job.Annotations, wantAnnotations)
	}
	for k, want := range wantAnnotations {
		if job.Annotations[k] != want {
			t.Errorf("annotation %s = %q, want %q", k, job.Annotations[k], want)
		}
	}
	if job.Spec.Runtime != ebsv1.ExecutionTypeContainer {
		t.Errorf("runtime = %q, want %q", job.Spec.Runtime, ebsv1.ExecutionTypeContainer)
	}
	if job.Spec.NodeSelector[runnerArchSelector] != testArch {
		t.Errorf("nodeSelector = %v, want runner arch %q", job.Spec.NodeSelector, testArch)
	}
	var runtimeSpec struct {
		Image       string `json:"image"`
		NetworkMode string `json:"networkMode"`
	}
	if err := json.Unmarshal(job.Spec.RuntimeSpec.Raw, &runtimeSpec); err != nil {
		t.Fatalf("decode runtimeSpec: %v", err)
	}
	if runtimeSpec.Image != testImage || runtimeSpec.NetworkMode != "host" {
		t.Errorf("runtimeSpec = %+v, want image %q and host network", runtimeSpec, testImage)
	}
	if job.Spec.Resources.Requests["cpu"] != "1" {
		t.Errorf("resources = %+v, want the project default", job.Spec.Resources)
	}
	payload := payloadFields(t, job.Spec.Payload)
	for key, want := range map[string]any{
		"spec_name": "a", "spec_file_name": "a.spec", "clone_url": gitURL1,
		"commit_id": "1111111111111111111111111111111111111111", "package_name": "repo1", "origin_url": gitURL1, "origin_ref": "",
	} {
		if got := payload[key]; got != want {
			t.Errorf("payload[%s] = %v, want %v", key, got, want)
		}
	}
	if got, want := payload["repo"], []any{
		map[string]any{"url": testRepoURL, "priority": float64(10)},
		map[string]any{"url": "http://bootstrap.local/base/" + testArch, "priority": float64(99)},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("payload.repo = %v, want %v", got, want)
	}
	if got, want := payload["preinstall"], []any{"rpm-build", "systemd-rpm-macros"}; !reflect.DeepEqual(got, want) {
		t.Errorf("payload.preinstall = %v, want %v", got, want)
	}
	if got, want := payload["macros"], []any{"%_vendor openEuler", "%dist .oe2403sp3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("payload.macros = %v, want %v", got, want)
	}
	if len(payload) != 10 {
		t.Errorf("payload = %v, want only the ten recognized fields", payload)
	}
	delete(round.project.Annotations, ebsv1.ProjectJobRetentionPeriodAnnotation)
	next := c.jobForSpec(round, "a", &depend, snapshot, testImage, testRepoURL, resource, testScriptRef(), "job-y", 3, nil)
	if _, present := next.Labels[ebsv1.JobRetentionPeriodLabel]; present || job.Labels[ebsv1.JobRetentionPeriodLabel] != "30d" {
		t.Fatalf("retention after redispatch: original=%v next=%v", job.Labels, next.Labels)
	}
}

func TestJobPayloadYAMLValues(t *testing.T) {
	c, _, _, _ := newTestController(t)
	round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: testBuildObj("full")}
	round.current.Spec.BuildPayload = "preinstall: null\nmacros: ['%dist .oe2403', {1: [true, '001']}]\nskip_check: [a]"
	mustParseBuildPayload(t, round)
	snapshot := readyJobSnapshot()
	for _, name := range []string{"a", "b"} {
		depend := dependEntry(name)
		payload := payloadFields(t, c.jobPayload(round, name, &depend, snapshot, "", nil))
		if value, ok := payload["preinstall"]; !ok || value != nil {
			t.Fatalf("explicit null preinstall lost: %v", payload)
		}
		want := []any{"%dist .oe2403", map[string]any{"1": []any{true, "001"}}}
		if !reflect.DeepEqual(payload["macros"], want) {
			t.Fatalf("macros = %v, want %v", payload["macros"], want)
		}
		if _, skip := payload["skip_check"]; skip != (name == "a") || payload["spec_name"] != name {
			t.Fatalf("incorrect per-spec fields for %s: %v", name, payload)
		}
	}
}

func TestJobPayloadRejectsUnencodableValues(t *testing.T) {
	c, _, _, _ := newTestController(t)
	round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: testBuildObj("full")}
	round.current.Spec.BuildPayload = "preinstall: [gcc]\nmacros: [.nan]"
	mustParseBuildPayload(t, round)
	snapshot := readyJobSnapshot()
	for _, name := range []string{"a", "b"} {
		depend := dependEntry(name)
		if got := c.jobPayload(round, name, &depend, snapshot, "", nil); got != "" {
			t.Fatalf("Job %s received a partial payload: %s", name, got)
		}
	}
}

func BenchmarkJobPayload(b *testing.B) {
	c := &Controller{}
	round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: testBuildObj("full")}
	round.current.Spec.BuildPayload = "preinstall: [rpm-build, make, gcc]\nmacros: ['%_vendor openEuler', '%dist .oe2403']"
	if err := round.parseBuildPayload(); err != nil {
		b.Fatal(err)
	}
	snapshot := readyJobSnapshot()
	depend := dependEntry("a")
	b.ReportAllocs()
	for b.Loop() {
		if c.jobPayload(round, "a", &depend, snapshot, testRepoURL, nil) == "" {
			b.Fatal("empty Job payload")
		}
	}
}

func TestJobPayloadOrigin(t *testing.T) {
	const originURL = "https://atomgit.com/src-openeuler/example.git"
	const cloneURL = "git-server:///git/atomgit.com/src-openeuler/example.git"
	const commitID = "1111111111111111111111111111111111111111"
	for _, test := range []struct {
		name, ref, defaultRef, pinnedCommit, want string
	}{
		{"package branch", "refs/heads/package", "refs/heads/default", "", "refs/heads/package"},
		{"default branch", "", "refs/heads/default", "", "refs/heads/default"},
		{"tag", "refs/tags/v1", "refs/heads/default", "", "refs/tags/v1"},
		{"PR", "refs/merge-requests/501/head", "refs/heads/default", "", "refs/merge-requests/501/head"},
		{"default tag", "", "refs/tags/v1", "", "refs/tags/v1"},
		{"pinned commit", "", "refs/heads/default", commitID, "refs/heads/default"},
		{"commit only", "", "", commitID, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _, _, _ := newTestController(t)
			bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
			bi.Spec.BuildPayload = "origin_url: https://override.example/repo.git\norigin_ref: refs/heads/override\n"
			round := &reconcileRound{key: testNS + "/" + testBuild, current: bi, build: testBuildObj("full")}
			snapshot := testSnapshotObj(
				repoEntry{name: "other", originURL: "https://example.com/other.git", declare: true},
				repoEntry{name: "repo1", originURL: originURL, cloneURL: cloneURL, commitID: commitID, declare: true},
			)
			snapshot.Spec.DefaultRef = test.defaultRef
			snapshot.Spec.PackageRepos[0].Ref = "refs/heads/other"
			snapshot.Spec.PackageRepos[1].Ref = test.ref
			snapshot.Spec.PackageRepos[1].CommitID = test.pinnedCommit
			before := snapshot.DeepCopy()
			depend := dependEntry("a")
			mustParseBuildPayload(t, round)
			payload := payloadFields(t, c.jobPayload(round, "a", &depend, snapshot, "", nil))
			if payload["origin_ref"] != test.want || payload["origin_url"] != originURL || payload["commit_id"] != commitID || payload["clone_url"] != cloneURL {
				t.Fatalf("payload = %v, want origin_ref=%q and Snapshot source URLs and commit", payload, test.want)
			}
			if !reflect.DeepEqual(snapshot, before) {
				t.Fatal("payload assembly changed the Snapshot")
			}
		})
	}
}

func TestJobPayloadKeepsArtifactReference(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Spec.BootstrapRepos = []ebsv1.BootstrapRepo{{Name: "base", URL: "http://bootstrap.local/base"}}
	round := &reconcileRound{
		key:         testNS + "/" + testBuild,
		current:     client.SeedBuildInfo(bi),
		build:       testBuildObj("full"),
		rpmRepo:     testRpmRepoObj("artifact:///repositories/project/builds/build/repo-1/"),
		rpmRepoHeld: true,
		failures:    c.newRoundFailures(testNS + "/" + testBuild),
	}
	snapshot := testSnapshotObj(repoEntry{name: "repo1", cloneURL: gitURL1, commitID: "1111111111111111111111111111111111111111", declare: true})
	depend := dependEntry("a")
	job := c.jobForSpec(round, "a", &depend, snapshot, testImage,
		"http://artifact.internal:8081/repositories/project/builds/build/repo-1/", testBuildResourceContent(), testScriptRef(),
		"job-x", 1, nil)

	got := payloadFields(t, job.Spec.Payload)["repo"]
	want := []any{
		map[string]any{"url": "artifact:///repositories/project/builds/build/repo-1/", "priority": float64(10)},
		map[string]any{"url": "http://bootstrap.local/base/" + testArch, "priority": float64(99)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload.repo = %v, want %v", got, want)
	}
}

func TestJobRepositoryReferenceNormalizesArtifactPath(t *testing.T) {
	round := &reconcileRound{
		build:       testBuildObj("full"),
		rpmRepo:     testRpmRepoObj("/repositories/project/builds/build/repo-1/"),
		rpmRepoHeld: true,
	}
	got := jobRepositoryReference(round, "http://artifact.internal:8081/repositories/project/builds/build/repo-1/")
	if want := "artifact:///repositories/project/builds/build/repo-1/"; got != want {
		t.Fatalf("repository reference = %q, want %q", got, want)
	}
}

func TestJobPayloadSkipCheck(t *testing.T) {
	c, _, _, _ := newTestController(t)
	for _, buildType := range ebsv1.BuildTypeValues() {
		round := &reconcileRound{
			current: testBuildInfoObj(ebsv1.BuildInfoProcessing),
			build:   testBuildObj(buildType),
			project: &ebsv1.Project{Spec: ebsv1.ProjectSpec{BuildPayload: "skip_check: ['*']"}},
		}
		for _, tc := range []struct {
			payload  string
			specName string
			enabled  bool
		}{
			{"", "kernel", false},
			{"skip_check: []", "kernel", false},
			{"skip_check: ['*']", "kernel", true},
			{"skip_check: [other, haoc-kernel]", "haoc-kernel", true},
			{"skip_check: [other, haoc-kernel]", "kernel", false},
			{"skip_check: [kernel]", "haoc-kernel", false},
			{"skip_check: [Kernel]", "kernel", false},
			{"skip_check: [repo1]", "kernel", false},
			{"skip_check: [file-kernel, file-kernel.spec]", "kernel", false},
			{"skip_check: true", "kernel", false},
		} {
			round.current.Spec.BuildPayload = tc.payload
			mustParseBuildPayload(t, round)
			depend := dependEntry(tc.specName)
			depend.SpecFileName = "file-" + tc.specName + ".spec"
			for _, generation := range []int64{1, 2} {
				job := c.jobForSpec(round, tc.specName, &depend, readyJobSnapshot(), testImage, testRepoURL,
					testBuildResourceContent(), testScriptRef(), "job-check", generation, nil)
				value, present := payloadFields(t, job.Spec.Payload)["skip_check"]
				if present != tc.enabled || present && value != true {
					t.Errorf("type=%s generation=%d spec=%s payload=%q: skip_check=%v, present=%t",
						buildType, generation, tc.specName, tc.payload, value, present)
				}
			}
		}
	}
}

func TestJobPayloadPackageFlagsMatchRepository(t *testing.T) {
	for _, flag := range []string{
		"use_root",
		"use_xz",
		"unuse_gcc_secure",
	} {
		t.Run(flag, func(t *testing.T) {
			type testCase struct {
				name        string
				config      string
				repoName    string
				wantPresent bool
			}
			tests := []testCase{
				{name: "matching repository", config: "- repo1", repoName: "repo1", wantPresent: true},
				{name: "spec name is not repository name", config: "- a", repoName: "repo1"},
				{name: "other repository", config: "- repo2", repoName: "repo1"},
				{name: "unset", repoName: "repo1"},
			}
			if flag == "unuse_gcc_secure" {
				tests = append(tests, testCase{name: "gcc-10 is handled by script", repoName: "gcc-10"})
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					c, client, _, _ := newTestController(t)
					bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
					if tt.config != "" {
						bi.Spec.BuildPayload = flag + ":\n" + tt.config + "\n"
					}
					round := &reconcileRound{current: client.SeedBuildInfo(bi), build: testBuildObj("full")}
					mustParseBuildPayload(t, round)
					depend := dependEntry("a")
					depend.RepoName = tt.repoName
					snapshot := readyJobSnapshot()
					snapshot.Spec.PackageRepos[0].Name = tt.repoName
					entry := snapshot.Status.PackageRepoStatuses["repo1"]
					snapshot.Status.PackageRepoStatuses = map[string]ebsv1.PackageRepoStatus{tt.repoName: entry}
					job := c.jobForSpec(
						round, "a", &depend, snapshot, testImage, "",
						testBuildResourceContent(), testScriptRef(), "job-a", 1, nil,
					)
					payload := payloadFields(t, job.Spec.Payload)
					value, present := payload[flag]
					if present != tt.wantPresent || present && value != true {
						t.Fatalf("%s = %v (present=%t), want present=%t and true when present",
							flag, value, present, tt.wantPresent)
					}
					if payload["package_name"] != tt.repoName {
						t.Fatalf("package_name = %v, want %s", payload["package_name"], tt.repoName)
					}
				})
			}
		})
	}
}

func TestMissingBuildRequires(t *testing.T) {
	depend := dependEntry("a")
	depend.BuildRequires = map[string]ebsv1.VersionConstraint{"z": {}, "removed": {}, "a": {}, "ok": {}}
	depend.BuildRemoves = map[string]ebsv1.VersionConstraint{"removed": {}}
	sources := &rpmver.RpmMetaSources{RepoLayer: &rpmver.RpmMetaSource{
		RpmByName: map[string]rpmver.RpmMeta{"ok": {Version: "0:1-1"}},
	}}
	if got := missingBuildRequires(&depend, sources); !reflect.DeepEqual(got, []string{"a", "z"}) {
		t.Fatalf("missing dependencies = %v, want [a z]", got)
	}
}

func TestJobPayloadPreferIsPerSpec(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Spec.BuildPayload = "prefer:\n- rpm-b\n- rpm-a\n- unused\n"
	round := &reconcileRound{
		key:     testNS + "/" + testBuild,
		current: client.SeedBuildInfo(bi),
		build:   testBuildObj("full"),
	}
	sources := &rpmver.RpmMetaSources{
		RepoLayer: &rpmver.RpmMetaSource{ProvidesInfo: map[string]map[string]rpmver.ProvideEntry{
			"cap-a": {
				"rpm-a@spec-a": {Version: "0:2.0-1", SpecName: "spec-a"},
				"rpm-b@spec-b": {Version: "0:1.0-1", SpecName: "spec-b"},
			},
			"cap-b": {
				"rpm-b": {Version: "0:1.0-1", SpecName: "spec-b"},
				"rpm-c": {Version: "0:2.0-1", SpecName: "spec-c"},
			},
			"single": {"rpm-a": {Version: "0:1.0-1", SpecName: "spec-a"}},
		}},
		BootstrapLayer: []*rpmver.RpmMetaSource{{ProvidesInfo: map[string]map[string]rpmver.ProvideEntry{
			"cap-a": {"unused": {Version: "0:9.0-1", SpecName: "other"}},
		}}},
	}
	spec := specText("a", "single", "removed") + "%package java\nBuildRequires: cap-a >= 1.0, cap-b, -removed\n"
	depend, err := specparse.Parse(spec, "a.spec", "repo1", testArch, nil)
	if err != nil {
		t.Fatal(err)
	}
	if missing := missingBuildRequires(depend, sources); len(missing) != 0 {
		t.Fatalf("unexpected missing dependencies: %v", missing)
	}
	buildSet := map[string]specparse.SpecDepend{
		"a":      *depend,
		"spec-a": dependEntry("spec-a"),
		"spec-b": dependEntry("spec-b"),
		"spec-c": dependEntry("spec-c"),
	}
	mustParseBuildPayload(t, round)
	nodes := BuildDcgNodes(buildSet, sources, round.prefer)
	if deps := nodes["a"].InDep; len(deps) != 2 || deps["spec-b"].GE != "1.0" ||
		!reflect.DeepEqual(nodes["spec-b"].OutDep, []string{"a"}) {
		t.Fatalf("expected the preferred subpackage build dependency on spec-b, got %v", deps)
	}
	job := c.jobForSpec(
		round,
		"a",
		depend,
		readyJobSnapshot(),
		testImage,
		testRepoURL,
		testBuildResourceContent(),
		testScriptRef(),
		"job-a",
		1,
		sources,
	)
	payload := payloadFields(t, job.Spec.Payload)
	if got := payload["prefer"]; got != "rpm-b" {
		t.Fatalf("prefer = %v, want only selected rpm-b", got)
	}
	depend.BuildRequires = map[string]ebsv1.VersionConstraint{"single": {}}
	job = c.jobForSpec(
		round,
		"a",
		depend,
		readyJobSnapshot(),
		testImage,
		testRepoURL,
		testBuildResourceContent(),
		testScriptRef(),
		"job-b",
		1,
		sources,
	)
	payload = payloadFields(t, job.Spec.Payload)
	if _, ok := payload["prefer"]; ok {
		t.Fatalf("single-candidate payload kept prefer: %s", job.Spec.Payload)
	}
}

func TestDispatchSpecRepoEntryMissing(t *testing.T) {
	c, client, _, _ := newTestController(t)
	key := testNS + "/" + testBuild
	seeded := client.SeedBuildInfo(testBuildInfoObj(ebsv1.BuildInfoProcessing))
	round := &reconcileRound{key: key, current: seeded, build: testBuildObj("full"), failures: c.newRoundFailures(key)}
	// Missing source checkpoints must block dispatch, including when parsed specs are cached.
	snapshot := testSnapshotObj()
	depend := dependEntry("a")

	result, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, "", nil)
	if err != nil || result.RequeueAfter <= 0 || round.jobCreateRequests != 0 {
		t.Fatalf("result=%+v err=%v creates=%d", result, err, round.jobCreateRequests)
	}
}

func readyJobSnapshot() *ebsv1.Snapshot {
	return testSnapshotObj(repoEntry{
		name: "repo1", originURL: "https://example.test/repo1.git",
		cloneURL: "git-server:///git/repo1.git", commitID: "1111111111111111111111111111111111111111", declare: true,
	})
}

func TestJobPayloadSourcePlan(t *testing.T) {
	for _, mode := range []string{"absent", "empty", "main export", "sources", "refFrom"} {
		t.Run(mode, func(t *testing.T) {
			c, _, _, _ := newTestController(t)
			snapshot := readyJobSnapshot()
			entry := snapshot.Status.PackageRepoStatuses["repo1"]
			entry.SourceManifest.Present = mode != "absent"
			if mode == "sources" || mode == "refFrom" {
				entry.SourceManifest.Sources = []ebsv1.SourceRepository{
					{Name: "z", URL: "https://example.test/z.git", Ref: "refs/heads/main"},
					{Name: "a", URL: "https://example.test/a.git", Ref: "refs/tags/v1"},
				}
				entry.SourceManifest.Exports = []ebsv1.SourceExport{
					{Source: "z", Archive: &ebsv1.SourceArchive{Path: "z.tar.xz", Prefix: "z"}, Exclude: []string{"b", "a"}},
					{Source: "a", Directory: "a"},
				}
				entry.Sources = map[string]ebsv1.SourceStatus{}
				for _, source := range entry.SourceManifest.Sources {
					entry.Sources[source.Name] = ebsv1.SourceStatus{
						OriginURL: source.URL, CloneURL: "git-server:///git/" + source.Name,
						CommitID: "2222222222222222222222222222222222222222",
					}
				}
			}
			if mode == "refFrom" {
				entry.SourceManifest.Sources[0].Ref = ""
				entry.SourceManifest.Sources[0].RefFrom = &ebsv1.SourceRefFrom{Source: "a", ManifestSource: "kernel"}
				selected := entry.Sources["z"]
				selected.RefValue = selected.CommitID
				entry.Sources["z"] = selected
				if !entry.SourcesReady() {
					t.Fatal("indirect source plan is not ready")
				}
			}
			if mode == "main export" {
				entry.SourceManifest.Exports = []ebsv1.SourceExport{
					{Source: "main", Archive: &ebsv1.SourceArchive{Path: "main.tar.gz"}},
				}
			}
			snapshot.Status.PackageRepoStatuses["repo1"] = entry
			before := snapshot.DeepCopy()
			round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoProcessing), build: testBuildObj("full")}
			round.current.Spec.BuildPayload = "source_plan: {version: 99}\norigin_url: https://wrong.example/repo\n"
			mustParseBuildPayload(t, round)
			var first ebsv1.SourcePlan
			for generation, name := range []string{"a", "b", "a"} {
				depend := dependEntry(name)
				job := c.jobForSpec(round, name, &depend, snapshot, testImage, "", testBuildResourceContent(),
					testScriptRef(), "job", int64(generation+1), nil)
				var payload struct {
					Plan      ebsv1.SourcePlan `json:"source_plan"`
					OriginURL string           `json:"origin_url"`
					CloneURL  string           `json:"clone_url"`
					CommitID  string           `json:"commit_id"`
				}
				if mode == "refFrom" && (strings.Contains(job.Spec.Payload, "refFrom") || strings.Contains(job.Spec.Payload, "refValue")) {
					t.Fatal("runtime plan contains dynamic selector")
				}
				if err := json.Unmarshal([]byte(job.Spec.Payload), &payload); err != nil {
					t.Fatal(err)
				}
				if payload.CloneURL != entry.CloneURL || payload.CommitID != entry.CommitID || payload.OriginURL != snapshot.Spec.PackageRepos[0].URL {
					t.Fatalf("main source fields changed: %+v", payload)
				}
				if mode == "absent" {
					var fields map[string]json.RawMessage
					if err := json.Unmarshal([]byte(job.Spec.Payload), &fields); err != nil {
						t.Fatal(err)
					}
					if _, exists := fields["source_plan"]; exists {
						t.Fatal("absent manifest must omit source_plan, including configured overrides")
					}
					continue
				}
				if mode == "main export" && (len(payload.Plan.Sources) != 1 || len(payload.Plan.Exports) != 1 || payload.Plan.Exports[0].Source != "main") {
					t.Fatal("main-only export plan lost")
				}
				if err := payload.Plan.Validate(); err != nil {
					t.Fatalf("invalid generated plan: %v; %s", err, job.Spec.Payload)
				}
				if payload.Plan.ManifestPresent != (mode != "absent") {
					t.Fatal("manifest presence lost")
				}
				main := payload.Plan.Sources[0]
				if main.Name != "main" || main.OriginURL != payload.OriginURL || main.CloneURL != payload.CloneURL || main.CommitID != payload.CommitID {
					t.Fatalf("main differs from top-level source: %+v", payload)
				}
				if mode == "sources" && (len(payload.Plan.Sources) != 3 || payload.Plan.Sources[1].Name != "a" ||
					payload.Plan.Sources[2].Name != "z" || payload.Plan.Exports[0].Directory != "a") {
					t.Fatal("plan not canonical")
				}
				if generation == 0 {
					first = payload.Plan
				} else if !reflect.DeepEqual(first, payload.Plan) {
					t.Fatal("plan changed across specs or retries")
				}
			}
			if !reflect.DeepEqual(snapshot, before) {
				t.Fatal("payload construction mutated Snapshot")
			}
		})
	}
}

func TestDispatchSpecSourcesNotReady(t *testing.T) {
	for _, failed := range []bool{false, true} {
		c, client, _, _ := newTestController(t)
		round, _ := dispatchRound(t, c, client, "source-gate", "a")
		snapshot := readyJobSnapshot()
		entry := snapshot.Status.PackageRepoStatuses["repo1"]
		entry.SourceManifest = &ebsv1.SourceManifest{
			Version: 1, Present: true,
			Sources: []ebsv1.SourceRepository{{Name: "code", URL: "https://example.test/code.git", Ref: "refs/heads/main"}},
		}
		if failed {
			entry.Error = &ebsv1.PackageRepoError{Message: "source code: resolve failed"}
		}
		snapshot.Status.PackageRepoStatuses["repo1"] = entry
		depend := dependEntry("a")
		result, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, "", nil)
		if err != nil || len(listJobs(t, client)) != 0 || client.resourceReads != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if failed {
			got := getBuildInfo(t, client).Status.SpecResults["repo1/a.spec"]
			if got.Status != ebsv1.SpecPrepareFailed || got.Message != entry.Error.Message {
				t.Fatalf("result=%+v", got)
			}
		} else if result.RequeueAfter <= 0 {
			t.Fatal("incomplete sources must requeue")
		}
	}
}

// --- Per-round build-target Config snapshot ---

// --- dispatchSpec create outcomes ---

// dispatchRound builds a minimal Processing round for direct dispatchSpec calls: the seeded BuildInfo (specResults entry
// for the spec), the parent Build and the project BuildResourceConfig table.
func dispatchRound(
	t *testing.T,
	c *Controller,
	client *fakeClient,
	uid, spec string,
) (*reconcileRound, *ebsv1.BuildInfo) {
	t.Helper()
	key := testNS + "/" + testBuild
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = types.UID(uid)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{spec: {}})
	seeded := client.SeedBuildInfo(bi)
	client.SetBuildResourceContent(testBuildResourceContent())
	round := &reconcileRound{key: key, current: seeded, build: testBuildObj("full"), failures: c.newRoundFailures(key)}
	mustParseBuildPayload(t, round)
	return round, seeded
}

func testScriptRef() ebsv1.ScriptRef {
	return ebsv1.ScriptRef{Name: "rpmbuild", UID: "61304b92-72cf-4a41-8bf7-8e0a9d14f6a5", ResourceVersion: "1"}
}

func TestSingleDispatchMetadataRetryCondition(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		t.Run(fmt.Sprintf("bootstrap=%v", bootstrap), func(t *testing.T) {
			c, client, _, _ := newTestController(t)
			round, _ := dispatchRound(t, c, client, "single-metadata", "a")
			round.current.Spec.BuildPayload = "prefer:\n- rpm-a\n"
			repoURL := testRepoURL
			downloadReason, parseReason := ReasonRpmRepoXMLDownloadFailed, ReasonRpmRepoXMLParseFailed
			if bootstrap {
				round.current.Spec.BootstrapRepos = []ebsv1.BootstrapRepo{{URL: testRepoURL}}
				repoURL = ""
				downloadReason, parseReason = ReasonBootstrapRepoXMLUnavail, ReasonBootstrapRepoXMLParseFailed
			}
			client.SeedBuildInfo(round.current)
			oldFetch := rpmMetaFetch
			t.Cleanup(func() { rpmMetaFetch = oldFetch })
			cause := errors.New("dial tcp: i/o timeout")
			rpmMetaFetch = func(context.Context, string) ([]byte, error) { return nil, cause }
			dispatch := func() error {
				t.Helper()
				round = &reconcileRound{
					key:               round.key,
					current:           getBuildInfo(t, client),
					build:             testBuildObj("single"),
					failures:          c.newRoundFailures(round.key),
					singleRepoChecked: true,
					singleRepoURL:     repoURL,
				}
				mustParseBuildPayload(t, round)
				depend := dependEntry("a")
				result, err := c.dispatchSpec(context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, "", nil)
				if result != (controller.ReconcileResult{}) {
					t.Fatalf("unexpected requeue: %+v", result)
				}
				return err
			}
			if err := dispatch(); !errors.Is(err, cause) || controller.IsPermanent(err) {
				t.Fatalf("download error not retained for retry: %v", err)
			}
			first := getBuildInfo(t, client)
			cond := requireCondition(t, first.Status.Conditions, ConditionRpmRepoRetrying, downloadReason)
			if cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, cause.Error()) || client.statusWrites != 1 {
				t.Fatalf("condition=%+v status writes=%d", cond, client.statusWrites)
			}
			cause = errors.New("another download timeout")
			if err := dispatch(); !errors.Is(err, cause) {
				t.Fatalf("repeat failure: %v", err)
			}
			repeated := getBuildInfo(t, client)
			if client.statusWrites != 1 || !reflect.DeepEqual(first.Status.Conditions, repeated.Status.Conditions) {
				t.Fatal("same reason rewrote the condition")
			}
			rpmMetaFetch = func(context.Context, string) ([]byte, error) { return []byte("<repomd>"), nil }
			if err := dispatch(); err == nil || controller.IsPermanent(err) {
				t.Fatalf("parse error not retained for retry: %v", err)
			}
			requireCondition(t, getBuildInfo(t, client).Status.Conditions, ConditionRpmRepoRetrying, parseReason)
			if client.statusWrites != 2 || len(listJobs(t, client)) != 0 {
				t.Fatal("changed reason not recorded or Job dispatched during failure")
			}
			rpmMetaFetch = singleMetadataFixture
			if err := dispatch(); err != nil {
				t.Fatal(err)
			}
			requireNoCondition(t, getBuildInfo(t, client).Status.Conditions, ConditionRpmRepoRetrying)
			if client.statusWrites != 3 || len(listJobs(t, client)) != 1 {
				t.Fatalf("recovery: status writes=%d jobs=%d", client.statusWrites, len(listJobs(t, client)))
			}
		})
	}
}

func TestSingleDispatchMetadataConditionWriteFailure(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		for _, statusCode := range []int{409, 503} {
			t.Run(fmt.Sprintf("recovering=%v/status=%d", recovering, statusCode), func(t *testing.T) {
				c, client, _, _ := newTestController(t)
				round, _ := dispatchRound(t, c, client, "single-metadata-write", "a")
				round.current.Spec.BuildPayload = "prefer:\n- rpm-a\n"
				mustParseBuildPayload(t, round)
				round.build = testBuildObj("single")
				round.singleRepoChecked, round.singleRepoURL = true, testRepoURL
				oldFetch := rpmMetaFetch
				t.Cleanup(func() { rpmMetaFetch = oldFetch })
				rpmMetaFetch = func(context.Context, string) ([]byte, error) { return nil, errors.New("download failed") }
				if recovering {
					upsertCondition(&round.current.Status.Conditions, ConditionRpmRepoRetrying, ReasonRpmRepoXMLDownloadFailed, "old failure")
					rpmMetaFetch = singleMetadataFixture
				}
				round.current = client.SeedBuildInfo(round.current)
				client.InjectWrite("update-status", clientpkg.WriteRejected, statusCode, false)
				depend := dependEntry("a")
				result, err := c.dispatchSpec(context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, "", nil)
				if err == nil && result == (controller.ReconcileResult{}) {
					t.Fatal("failed condition write was ignored")
				}
				if client.statusWrites != 0 || len(listJobs(t, client)) != 0 {
					t.Fatal("unconfirmed condition write allowed dispatch")
				}
			})
		}
	}
}

func TestDispatchBatchWritesStatusOnce(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.UID = "batch-dispatch"
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{"a": {}, "b": {}})
	seeded := client.SeedBuildInfo(bi)
	client.SetBuildResourceContent(testBuildResourceContent())
	key := testNS + "/" + testBuild
	round := &reconcileRound{key: key, current: seeded, build: testBuildObj("full"), failures: c.newRoundFailures(key)}
	mustParseBuildPayload(t, round)
	var batch *ebsv1.BuildInfo
	for _, name := range []string{"a", "b"} {
		depend := dependEntry(name)
		if _, err := c.dispatchSpec(
			context.Background(), round, name, &depend, readyJobSnapshot(), testImage, testRepoURL, nil,
		); err != nil {
			t.Fatalf("dispatch %s: %v", name, err)
		}
		if batch == nil {
			batch = round.current
		}
		if round.current != batch || batch == seeded || seeded.Status.SpecResults.Entry(name).DispatchCount != 0 {
			t.Fatal("dispatch must reuse a private working copy until the batch is confirmed")
		}
		if round.specResult(name).DispatchCount != 1 {
			t.Fatalf("staged dispatch for %s not visible to later gates", name)
		}
	}
	if client.statusWrites != 0 || client.resourceReads != 1 {
		t.Fatalf(
			"before flush: status writes=%d, resource reads=%d; want 0 and 1",
			client.statusWrites,
			client.resourceReads,
		)
	}
	if _, err := c.flushCreatedJobs(context.Background(), round); err != nil {
		t.Fatalf("flush created jobs: %v", err)
	}
	if client.statusWrites != 1 {
		t.Fatalf("status writes=%d, want one batch confirmation", client.statusWrites)
	}
	for _, name := range []string{"a", "b"} {
		if got := getBuildInfo(t, client).Status.SpecResults.Entry(name).DispatchCount; got != 1 {
			t.Fatalf("spec %s dispatch count=%d, want 1", name, got)
		}
	}
}

func TestDispatchBatchUnknownWriteStartsNewBatchAfterConfirmation(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoPending)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{"a": {}, "b": {}})
	round := &reconcileRound{current: client.SeedBuildInfo(bi)}
	next := round.current.DeepCopy()
	next.Status.Phase = ebsv1.BuildInfoProcessing
	if _, err := c.stageCreatedJob(round, "a", 1, testJobObj(bi, "a", 1, ebsv1.JobPending)); err != nil {
		t.Fatal(err)
	}
	client.InjectWrite("update-status", clientpkg.WriteUnknown, 0, true)
	if result, err := c.writeStatus(context.Background(), round, next); err != nil || result != (controller.ReconcileResult{}) {
		t.Fatalf("confirm status = %+v, %v", result, err)
	}
	confirmed := round.current
	if len(round.createdJobs) != 0 || round.specResult("a").DispatchCount != 1 || client.statusWrites != 1 {
		t.Fatal("intermediate write must merge and confirm the staged Job without replay")
	}
	if _, err := c.stageCreatedJob(round, "b", 1, testJobObj(bi, "b", 1, ebsv1.JobPending)); err != nil {
		t.Fatal(err)
	}
	if confirmed.Status.SpecResults.Entry("b").DispatchCount != 0 || round.current.ResourceVersion != confirmed.ResourceVersion {
		t.Fatal("new batch must use the confirmed version without changing its status")
	}
}

func TestDispatchBatchStatusConflictRecoversFromJobList(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "batch-conflict", "a")
	depend := dependEntry("a")
	if _, err := c.dispatchSpec(
		context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL, nil,
	); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	client.InjectWrite("update-status", clientpkg.WriteRejected, 409, false)
	result, err := c.flushCreatedJobs(context.Background(), round)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("conflicted flush = %+v, %v, want delayed requeue", result, err)
	}
	if got := getBuildInfo(t, client).Status.SpecResults.Entry("a").DispatchCount; got != 0 {
		t.Fatalf("dispatch count after rejected flush = %d, want 0", got)
	}

	// A new reconcile starts from the persisted BuildInfo, not the discarded local batch, and recovers the confirmed Job
	// by deterministic identity.
	fresh := &reconcileRound{
		key:      round.key,
		current:  getBuildInfo(t, client),
		build:    round.build,
		failures: c.newRoundFailures(round.key),
	}
	jobs, err := c.listRoundJobs(context.Background(), fresh)
	if err != nil {
		t.Fatalf("list Jobs: %v", err)
	}
	next := fresh.current.DeepCopy()
	c.backfillJobs(fresh, next, jobs, nil)
	if _, err := c.writeStatusIfChanged(context.Background(), fresh, next); err != nil {
		t.Fatalf("backfill status: %v", err)
	}
	if got := getBuildInfo(t, client).Status.SpecResults.Entry("a").DispatchCount; got != 1 {
		t.Fatalf("recovered dispatch count = %d, want 1", got)
	}
}

func TestBackfillDispatchCountUsesHighestGeneration(t *testing.T) {
	for _, tc := range []struct {
		current int64
		want    int64
	}{
		{current: 0, want: 3},
		{current: 4, want: 4},
	} {
		bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
		bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{"a": {DispatchCount: tc.current}})
		job := testJobObj(bi, "a", 3, ebsv1.JobRunning)
		round := &reconcileRound{current: bi}
		next := bi.DeepCopy()
		(&Controller{}).backfillJobs(round, next, []ebsv1.Job{*job}, nil)
		if got := next.Status.SpecResults.Entry("a").DispatchCount; got != tc.want {
			t.Errorf("current=%d, DispatchCount=%d, want %d", tc.current, got, tc.want)
		}
	}
}

func TestBackfillUsesPayloadSourceKey(t *testing.T) {
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Status.SpecResults = ebsv1.SpecResults{
		"source/different-file.spec": {SpecName: "rpm-name", Status: ebsv1.SpecRunning, DispatchCount: 1},
		"source/broken.spec":         {Status: ebsv1.SpecPrepareFailed},
	}
	job := testJobObj(bi, "rpm-name", 1, ebsv1.JobSucceeded)
	job.Status.Result = &ebsv1.JobResult{
		Status:      ebsv1.JobResultInstallFailed,
		MissingDeps: map[string]ebsv1.MissingDep{"libmissing": {NeededBy: "rpm-name"}},
	}
	round := &reconcileRound{current: bi}
	next := bi.DeepCopy()
	(&Controller{}).backfillJobs(round, next, []ebsv1.Job{*job}, nil)
	result := next.Status.SpecResults["source/different-file.spec"]
	if result.Status != ebsv1.SpecInstallFailed || !result.Status.BuildSucceeded() ||
		result.SpecName != "rpm-name" || len(result.MissingDeps) != 1 {
		t.Fatalf("source result = %+v", result)
	}
	if next.Status.SpecResults["source/broken.spec"].Status != ebsv1.SpecPrepareFailed {
		t.Fatal("backfill replaced an unrelated preparation failure")
	}
	// A source filename is not inferred from the RPM Name or a truncated package label.
	job.Spec.Payload = `{"package_name":"source","spec_file_name":"broken.spec"}`
	(&Controller{}).backfillJobs(round, next, []ebsv1.Job{*job}, nil)
	if next.Status.SpecResults["source/broken.spec"].Status != ebsv1.SpecPrepareFailed {
		t.Fatal("mismatched Job identity changed preparation result")
	}
}

func TestDispatchSpecRecordsScriptObservation(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-script", "a")
	round.current.Spec.BuildPayload = "rpmbuild_script: custom-script\n"
	mustParseBuildPayload(t, round)
	client.buildinfos[testNS+"/"+testBuild].Spec.BuildPayload = round.current.Spec.BuildPayload
	client.scripts["custom-script"] = &ebsv1.Script{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "custom-script",
			UID:             "a56761f8-2058-4210-814b-3b8858508232",
			ResourceVersion: "v1:2:3",
		},
		Spec: ebsv1.ScriptSpec{Content: "#!/bin/sh\n"},
	}
	depend := dependEntry("a")
	if _, err := c.dispatchSpec(
		context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL, nil,
	); err != nil {
		t.Fatal(err)
	}
	jobs := listJobs(t, client)
	want := ebsv1.ScriptRef{
		Name:            "custom-script",
		UID:             "a56761f8-2058-4210-814b-3b8858508232",
		ResourceVersion: "v1:2:3",
	}
	if len(jobs) != 1 || len(jobs[0].Spec.ScriptRefs) != 1 || jobs[0].Spec.ScriptRefs[0] != want {
		t.Fatalf("Jobs and script refs = %+v", jobs)
	}
	if got := payloadScriptName(t, jobs[0].Spec.Payload); got != "" {
		t.Fatalf("payload still carries rpmbuild_script = %q", got)
	}
}

func TestDispatchSpecDefaultsScriptName(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-script-default", "a")
	depend := dependEntry("a")
	if _, err := c.dispatchSpec(
		context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL, nil,
	); err != nil {
		t.Fatal(err)
	}
	jobs := listJobs(t, client)
	if len(jobs) != 1 || len(jobs[0].Spec.ScriptRefs) != 1 || jobs[0].Spec.ScriptRefs[0] != testScriptRef() {
		t.Fatalf("Jobs and script refs = %+v", jobs)
	}
}

func TestDispatchSpecReusesRoundInputs(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-script-shared", "a")
	client.buildinfos[testNS+"/"+testBuild].Status.SpecResults["repo1/b.spec"] = ebsv1.SpecResult{SpecName: "b", Status: ebsv1.SpecPrepared}
	round.current.Status.SpecResults["repo1/b.spec"] = ebsv1.SpecResult{SpecName: "b", Status: ebsv1.SpecPrepared}
	snapshot := readyJobSnapshot()
	for _, specName := range []string{"a", "b"} {
		depend := dependEntry(specName)
		if _, err := c.dispatchSpec(
			context.Background(), round, specName, &depend, snapshot, testImage, testRepoURL, nil,
		); err != nil {
			t.Fatalf("dispatch %s: %v", specName, err)
		}
		if specName == "a" {
			client.scripts["rpmbuild"].ResourceVersion = "2"
			// Replace the inputs to detect any re-decoding or repository scans on the second dispatch.
			round.current.Spec.BuildPayload = "timeout_seconds: 123"
			snapshot = snapshot.DeepCopy()
			snapshot.Spec.PackageRepos[0].URL = "https://example.test/next.git"
		}
	}
	if client.scriptReads != 1 {
		t.Fatalf("Script reads in one round = %d, want 1", client.scriptReads)
	}
	jobs := listJobs(t, client)
	if len(jobs) != 2 {
		t.Fatalf("first round created %d Jobs, want 2", len(jobs))
	}
	for _, job := range jobs {
		origin := payloadFields(t, job.Spec.Payload)["origin_url"]
		if job.Spec.TimeoutSeconds != ebsv1.DefaultJobTimeoutSeconds || origin != "https://example.test/repo1.git" {
			t.Fatalf("Job %s did not reuse the round payload and repository index", job.Name)
		}
		if len(job.Spec.ScriptRefs) != 1 || job.Spec.ScriptRefs[0].ResourceVersion != "1" {
			t.Fatalf("Job %s ScriptRefs = %+v, want first round observation", job.Name, job.Spec.ScriptRefs)
		}
	}

	client.buildinfos[testNS+"/"+testBuild].Status.SpecResults["repo1/c.spec"] = ebsv1.SpecResult{SpecName: "c", Status: ebsv1.SpecPrepared}
	newRound := &reconcileRound{
		key: round.key, current: getBuildInfo(t, client), build: round.build,
		failures: c.newRoundFailures(round.key),
	}
	newRound.current.Spec.BuildPayload = "timeout_seconds: 123"
	mustParseBuildPayload(t, newRound)
	depend := dependEntry("c")
	if _, err := c.dispatchSpec(
		context.Background(), newRound, "c", &depend, snapshot, testImage, testRepoURL, nil,
	); err != nil {
		t.Fatalf("dispatch c in new round: %v", err)
	}
	if client.scriptReads != 2 {
		t.Fatalf("Script reads across rounds = %d, want 2", client.scriptReads)
	}
	for _, job := range listJobs(t, client) {
		if job.Labels[ebsv1.JobSpecNameLabel] != labelcodec.Encode("c") {
			continue
		}
		if job.Spec.TimeoutSeconds != 123 || payloadFields(t, job.Spec.Payload)["origin_url"] != "https://example.test/next.git" {
			t.Fatalf("Job %s reused inputs from the previous round", job.Name)
		}
		if len(job.Spec.ScriptRefs) != 1 || job.Spec.ScriptRefs[0].ResourceVersion != "2" {
			t.Fatalf("new round Job ScriptRefs = %+v, want current observation", job.Spec.ScriptRefs)
		}
		return
	}
	t.Fatal("new round did not create a Job for c")
}

func TestDispatchSpecMissingScriptDoesNotCreateJob(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-script-missing", "a")
	round.current.Spec.BuildPayload = "rpmbuild_script: missing-script\n"
	mustParseBuildPayload(t, round)
	client.buildinfos[testNS+"/"+testBuild].Spec.BuildPayload = round.current.Spec.BuildPayload
	depend := dependEntry("a")
	if _, err := c.dispatchSpec(
		context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL, nil,
	); !errors.Is(
		err,
		ErrNotFound,
	) {
		t.Fatalf("dispatchSpec error = %v, want ErrNotFound", err)
	}
	if got := len(listJobs(t, client)); got != 0 {
		t.Fatalf("Jobs = %d, want none", got)
	}
}

func TestParseBuildPayloadScriptName(t *testing.T) {
	for _, tc := range []struct {
		payload string
		want    string
		bad     bool
	}{
		{payload: "", want: "rpmbuild"},
		{payload: "rpmbuild_script: ''\n", want: "rpmbuild"},
		{payload: "rpmbuild_script: custom-script\n", want: "custom-script"},
		{payload: "rpmbuild_script: [bad]\n", bad: true},
		{payload: "rpmbuild_script: ../bad\n", bad: true},
		{payload: "rpmbuild_script: [\n", bad: true},
	} {
		round := &reconcileRound{current: testBuildInfoObj(ebsv1.BuildInfoPending)}
		round.current.Spec.BuildPayload = tc.payload
		err := round.parseBuildPayload()
		got := round.scriptRef.Name
		if (err != nil) != tc.bad || (!tc.bad && got != tc.want) {
			t.Errorf("script for %q = %q, %v; want %q, bad=%v", tc.payload, got, err, tc.want, tc.bad)
		}
	}
}

func payloadScriptName(t *testing.T, payload string) string {
	t.Helper()
	values := payloadFields(t, payload)
	name, _ := values["rpmbuild_script"].(string)
	return name
}

func payloadFields(t *testing.T, payload string) map[string]any {
	t.Helper()
	var values map[string]any
	if err := json.Unmarshal([]byte(payload), &values); err != nil {
		t.Fatalf("decode Job payload JSON: %v: %s", err, payload)
	}
	return values
}

func TestJobPayloadJSONPreservesLongRepo(t *testing.T) {
	c, client, _, _ := newTestController(t)
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Spec.BootstrapRepos = []ebsv1.BootstrapRepo{
		{Name: "local", URL: "https://repo.example.com/openEuler-24.03-LTS-SP3/local"},
		{Name: "everything", URL: "https://repo.example.com/openEuler-24.03-LTS-SP3/everything"},
	}
	round := &reconcileRound{current: client.SeedBuildInfo(bi), build: testBuildObj("full")}
	contentURL := "http://artifact.example.com/repositories/project/builds/build/" +
		"ceff5ee3568f76de0efdc98e2783f8c1adbf61944b305f736f5152322b5f19da/"
	depend := dependEntry("a")
	job := c.jobForSpec(
		round,
		"a",
		&depend,
		readyJobSnapshot(),
		testImage,
		contentURL,
		testBuildResourceContent(),
		testScriptRef(),
		"job-a",
		1,
		nil,
	)
	if strings.Contains(job.Spec.Payload, "\n") {
		t.Fatalf("Job payload should be compact JSON, got %q", job.Spec.Payload)
	}
	want := []any{
		map[string]any{"url": contentURL, "priority": float64(10)},
		map[string]any{
			"url":      "https://repo.example.com/openEuler-24.03-LTS-SP3/local/" + round.build.Spec.Arch,
			"priority": float64(99),
		},
		map[string]any{
			"url":      "https://repo.example.com/openEuler-24.03-LTS-SP3/everything/" + round.build.Spec.Arch,
			"priority": float64(99),
		},
	}
	if got := payloadFields(t, job.Spec.Payload)["repo"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("repo = %v, want %v", got, want)
	}
}

func TestDispatchSpecNotSentNotCountedAsSent(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-dispatch-notsent", "a")
	// Local validation failed before sending the request, so jobCreates must not count it.
	before := jobCreates.Value()
	client.InjectWrite("create", clientpkg.WriteNotSent, 0, false)
	depend := dependEntry("a")
	snapshot := readyJobSnapshot()

	_, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil)
	if err == nil || !controller.IsPermanent(err) {
		t.Fatalf("dispatchSpec error = %v, want a permanent NotSent error", err)
	}
	if delta := jobCreates.Value() - before; delta != 0 {
		t.Fatalf("jobCreates delta = %d, want 0 (WriteNotSent never sent a request)", delta)
	}
}

func TestDispatchSpecRejectedJobDoesNotBlockIndependentSpec(t *testing.T) {
	for _, status := range []int{400, 422} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			c, client, _, _ := newTestController(t)
			round, _ := dispatchRound(t, c, client, "rejected-job", "a")
			client.buildinfos[testNS+"/"+testBuild].Status.SpecResults["repo1/b.spec"] = ebsv1.SpecResult{SpecName: "b", Status: ebsv1.SpecPrepared}
			round.current.Status.SpecResults["repo1/b.spec"] = ebsv1.SpecResult{SpecName: "b", Status: ebsv1.SpecPrepared}
			client.InjectWrite("create", clientpkg.WriteRejected, status, false)
			for _, spec := range []string{"a", "b"} {
				depend := dependEntry(spec)
				result, err := c.dispatchSpec(
					context.Background(),
					round,
					spec,
					&depend,
					readyJobSnapshot(),
					testImage,
					testRepoURL,
					nil,
				)
				if err != nil || result != (controller.ReconcileResult{}) {
					t.Fatalf("dispatch %s = %+v, %v", spec, result, err)
				}
			}
			if _, err := c.flushCreatedJobs(context.Background(), round); err != nil {
				t.Fatalf("flush created jobs: %v", err)
			}
			stored := getBuildInfo(t, client)
			if got := stored.Status.SpecResults.Entry("a"); got.Status != ebsv1.SpecBuildFailed ||
				got.Message != fmt.Sprintf("Job creation rejected with HTTP %d", status) {
				t.Fatalf("rejected spec status = %+v", got)
			}
			if got := stored.Status.SpecResults.Entry("b"); got.Status == ebsv1.SpecBuildFailed ||
				got.DispatchCount != 1 {
				t.Fatalf("independent spec status = %+v", got)
			}
			if jobs := listJobs(t, client); len(jobs) != 1 ||
				jobs[0].Labels[ebsv1.JobSpecNameLabel] != labelcodec.Encode("b") {
				t.Fatalf("created Jobs = %+v, want only b", jobs)
			}
		})
	}
}

func TestDispatchSpecRateLimitRetainsPendingSpec(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "rate-limited-job", "a")
	client.InjectWrite("create", clientpkg.WriteRejected, 429, false)
	depend := dependEntry("a")
	_, err := c.dispatchSpec(context.Background(), round, "a", &depend, readyJobSnapshot(), testImage, testRepoURL, nil)
	if err == nil || controller.IsPermanent(err) {
		t.Fatalf("rate-limited dispatch error = %v, want retryable error", err)
	}
	stored := getBuildInfo(t, client)
	if got := stored.Status.SpecResults.Entry("a").Status; got == ebsv1.SpecBuildFailed {
		t.Fatalf("rate-limited dispatch marked spec failed")
	}
	if client.statusWrites != 0 {
		t.Fatalf("status writes = %d, want none", client.statusWrites)
	}
}

func TestDispatchSpecAlreadyExistsConfirms(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, seeded := dispatchRound(t, c, client, "bi-dispatch-409", "a")
	// A previous round's create already landed (the List missed it): the deterministic name collides, AlreadyExists
	// triggers the identity verification confirms the existing Job without creating a duplicate.
	existing := seedJobAt(client, seeded, "a", 1, ebsv1.JobRunning, testStart)
	round.project = &ebsv1.Project{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		ebsv1.ProjectJobRetentionPeriodAnnotation: "7d",
	}}}
	depend := dependEntry("a")
	snapshot := testSnapshotObj(repoEntry{name: "repo1", cloneURL: gitURL1, commitID: "1111111111111111111111111111111111111111", declare: true})

	result, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil)
	if err != nil || result != (controller.ReconcileResult{}) {
		t.Fatalf("dispatchSpec = %v, %v, want success", result, err)
	}
	if got := len(listJobs(t, client)); got != 1 {
		t.Fatalf("jobs = %d, want 1 (no duplicate)", got)
	}
	if _, present := listJobs(t, client)[0].Labels[ebsv1.JobRetentionPeriodLabel]; present {
		t.Fatal("confirmation applied a later Project retention period to an existing Job")
	}
	if got := listJobs(t, client)[0].Name; got != existing.Name {
		t.Fatalf("job name = %q, want existing job %q", got, existing.Name)
	}
	if _, err := c.flushCreatedJobs(context.Background(), round); err != nil {
		t.Fatalf("flush created jobs: %v", err)
	}
	persisted := getBuildInfo(t, client)
	a := persisted.Status.SpecResults.Entry("a")
	if a.DispatchCount != 1 || a.Status != ebsv1.SpecRunning {
		t.Fatalf("specResults[a] = %+v, want confirmed Running dispatch of the existing job", a)
	}
}

func TestDispatchSpecAlreadyExistsIdentityMismatch(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, seeded := dispatchRound(t, c, client, "bi-dispatch-mismatch", "a")
	clash := testJobObj(seeded, "a", 1, ebsv1.JobRunning)
	clash.Labels[ebsv1.JobSpecNameLabel] = "another-spec"
	client.SeedJob(clash)
	depend := dependEntry("a")
	snapshot := readyJobSnapshot()

	_, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil)
	if err == nil || !controller.IsPermanent(err) {
		t.Fatalf("dispatchSpec error = %v, want a permanent identity-mismatch error", err)
	}
}

func TestDispatchSpecAlreadyExistsConfirm404Retried(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-dispatch-409-404", "a")
	// 409 without a stored object: the confirmation GET 404 is retryable.
	client.InjectWrite("create", clientpkg.WriteRejected, 409, false)
	depend := dependEntry("a")
	snapshot := readyJobSnapshot()

	_, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil)
	if err == nil || controller.IsPermanent(err) {
		t.Fatalf("dispatchSpec error = %v, want a retryable confirmation-read error", err)
	}
}

func TestDispatchSpecUnknownLandedConfirms(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-dispatch-unknown-ok", "a")
	// Unknown with the write landed: the deterministic-name GET confirms the late-landing create without replaying the
	// request.
	client.InjectWrite("create", clientpkg.WriteUnknown, 0, true)
	depend := dependEntry("a")
	snapshot := testSnapshotObj(repoEntry{name: "repo1", cloneURL: gitURL1, commitID: "1111111111111111111111111111111111111111", declare: true})

	result, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil)
	if err != nil || result != (controller.ReconcileResult{}) {
		t.Fatalf("dispatchSpec = %v, %v, want success after the Unknown landing", result, err)
	}
	if _, err := c.flushCreatedJobs(context.Background(), round); err != nil {
		t.Fatalf("flush created jobs: %v", err)
	}
	persisted := getBuildInfo(t, client)
	a := persisted.Status.SpecResults.Entry("a")
	if a.DispatchCount != 1 {
		t.Fatalf("specResults[a] = %+v, want the landed job confirmed", a)
	}
	if got := len(listJobs(t, client)); got != 1 {
		t.Fatalf("jobs = %d, want 1", got)
	}
}

func TestDispatchSpecUnknownMissingRetriesDeterministicName(t *testing.T) {
	c, client, _, _ := newTestController(t)
	round, _ := dispatchRound(t, c, client, "bi-dispatch-unknown-404", "a")
	// When an unknown write has not landed, retry with the same deterministic name.
	client.InjectWrite("create", clientpkg.WriteUnknown, 0, false)
	depend := dependEntry("a")
	snapshot := readyJobSnapshot()

	_, err := c.dispatchSpec(context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil)
	if err == nil {
		t.Fatal("dispatchSpec error = nil, want the Unknown write error")
	}
	if got := len(listJobs(t, client)); got != 0 {
		t.Fatalf("jobs = %d, want 0", got)
	}
	if _, err := c.dispatchSpec(
		context.Background(), round, "a", &depend, snapshot, testImage, testRepoURL, nil,
	); err != nil {
		t.Fatalf("retry deterministic create: %v", err)
	}
	if got := len(listJobs(t, client)); got != 1 {
		t.Fatalf("jobs after retry = %d, want 1", got)
	}
}

func TestBackfillLatestJobAndPublication(t *testing.T) {
	bi := testBuildInfoObj(ebsv1.BuildInfoProcessing)
	bi.Status.SpecResults = testSpecResults(map[string]ebsv1.SpecResult{"a": {}})
	round := &reconcileRound{current: bi, rpmRepoHeld: true, rpmRepo: testRpmRepoObj(testRepoURL)}
	first := testJobObj(bi, "a", 1, ebsv1.JobRunning)
	second := testJobObj(bi, "a", 2, ebsv1.JobRunning)
	first.CreationTimestamp = metav1.NewTime(testStart)
	second.CreationTimestamp = first.CreationTimestamp
	if first.Name > second.Name {
		first, second = second, first
	}
	second.Status.Phase = ebsv1.JobSucceeded
	second.Status.Result = &ebsv1.JobResult{Status: ebsv1.JobResultSucceeded}
	older := testJobObj(bi, "a", 3, ebsv1.JobRunning) // zero timestamp, highest valid generation
	foreign := testJobObj(bi, "a", 4, ebsv1.JobRunning)
	foreign.Name = jobNameFor("previous-buildinfo", "a", 4)
	mismatch := testJobObj(bi, "a", 5, ebsv1.JobRunning)
	mismatch.Spec.Payload = "{}"
	foreign.CreationTimestamp = metav1.NewTime(testStart.Add(time.Minute))
	mismatch.CreationTimestamp = foreign.CreationTimestamp
	jobs := []ebsv1.Job{*first, *second, *older, *foreign, *mismatch}
	next := bi.DeepCopy()
	bySpec := (&Controller{}).backfillJobs(round, next, jobs, nil)
	if result := next.Status.SpecResults.Entry("a"); result.Status != ebsv1.SpecSucceeded || result.DispatchCount != 3 {
		t.Fatalf("expected phase from latest Job and count from highest verified generation, got %+v", result)
	}
	round.rpmRepo.Status.Repository.SourceJobNames = []string{first.Name, older.Name, foreign.Name, mismatch.Name}
	if publishedSpecs(round, bySpec)["a"] {
		t.Fatal("non-latest or unverified Job satisfied publication")
	}
	round.rpmRepo.Status.Repository.SourceJobNames = []string{second.Name}
	if !publishedSpecs(round, bySpec)["a"] {
		t.Fatal("latest verified Job did not satisfy publication")
	}
}
