// Job dispatch and backfill use deterministic names to recover from uncertain create results without duplicating Jobs.
package buildinfo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	yaml "gopkg.in/yaml.v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	syaml "sigs.k8s.io/yaml"

	clientpkg "controller-manager/pkg/clients/apiserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/controllers/buildinfo/rpmver"
	"controller-manager/pkg/controllers/buildinfo/specparse"
	"controller-manager/pkg/labelcodec"
	ebsv1 "ebs-api/ebs/v1"
)

const (
	jobTimeoutSeconds  = 10800
	runnerArchSelector = "ebs.io/runner-arch"

	annDispatchGeneration = "ebs.io/dispatch-generation"
)

// jobNameFor derives the deterministic Job name from the first 8 bytes of SHA-256 over json.Marshal([buildInfoUID,
// specName, generation]). The generation remains in the hash input, but is not shown in the name.
func jobNameFor(buildInfoUID, specName string, generation int64) string {
	sum := jobNameHash(buildInfoUID, specName, generation)
	return fmt.Sprintf("%s-%x", labelcodec.Encode(specName), sum[:8])
}

func jobNameHash(buildInfoUID, specName string, generation int64) [sha256.Size]byte {
	identity, _ := json.Marshal([]string{buildInfoUID, specName, strconv.FormatInt(generation, 10)})
	return sha256.Sum256(identity)
}

// packageNameLabelValue uses the shared label encoding for repository names. Values over 63 bytes are truncated, so only
// untruncated values are reversible.
func packageNameLabelValue(name string) string {
	value := labelcodec.Encode(name)
	if len(value) > 63 {
		value = value[:63]
	}
	return strings.TrimRight(value, "-_.")
}

// archSupported checks the exclusiveArch whitelist; an empty whitelist means every arch (normalized at parse time,
// defensive here).
func archSupported(depend *specparse.SpecDepend, arch string) bool {
	if len(depend.ExclusiveArch) == 0 {
		return true
	}
	for _, allowed := range depend.ExclusiveArch {
		if allowed == arch {
			return true
		}
	}
	return false
}

// missingBuildRequires returns unavailable build requirements, excluding buildRemoves, in sorted order without
// duplicates.
func missingBuildRequires(depend *specparse.SpecDepend, sources *rpmver.RpmMetaSources) []string {
	var missing []string
	for _, name := range sortedConstKeys(depend.BuildRequires, depend.BuildRemoves) {
		if !sources.Available(name, depend.BuildRequires[name]) {
			missing = append(missing, name)
		}
	}
	return missing
}

// --- Dispatch ---

const maxJobCreatesPerReconcile = 20

type createdJob struct {
	job        *ebsv1.Job
	generation int64
}

// dispatchSpec creates one deterministically named Job and stages its confirmation for a batched status write.
// Build-resource Config is read once per round. Architecture and dependency checks and image resolution happen
// at the caller.
func (c *Controller) dispatchSpec(
	ctx context.Context,
	round *reconcileRound,
	specName string,
	depend *specparse.SpecDepend,
	snapshot *ebsv1.Snapshot,
	image, contentURL string,
	sources *rpmver.RpmMetaSources,
) (controller.ReconcileResult, error) {
	if _, alreadyCreated := round.createdJobs[specName]; alreadyCreated {
		return controller.ReconcileResult{}, nil
	}
	entry := snapshot.Status.PackageRepoStatuses[depend.RepoName]
	if entry.Error != nil && !entry.Error.Retryable {
		return c.markSpecTerminal(ctx, round, specName, ebsv1.SpecPrepareFailed, entry.Error.Message)
	}
	if !entry.SourcesReady() {
		return controller.ReconcileResult{RequeueAfter: 5 * time.Second}, nil
	}
	if round.jobCreateRequests >= maxJobCreatesPerReconcile {
		return controller.ReconcileResult{Requeue: true}, nil
	}
	namespace := round.current.Namespace
	generation := round.specResult(specName).DispatchCount + 1
	name := jobNameFor(string(round.current.UID), specName, generation)
	var err error

	if round.isSingle() {
		contentURL, err = c.singleContentURL(ctx, round)
		if err != nil {
			return controller.ReconcileResult{}, err
		}
	}

	// The cluster-wide default table is the sole source of Job resources.
	resource := round.resourceContent
	if resource == nil {
		resource, err = c.client.GetBuildResourceContent(ctx)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				next := round.current.DeepCopy()
				upsertCondition(&next.Status.Conditions, ConditionResourceConfigUnavailable,
					ReasonResourceConfigMissing, "build-resource Config not found; waiting for configuration recovery")
				if result, writeErr := c.writeStatusIfChanged(ctx, round, next); writeErr != nil ||
					result != (controller.ReconcileResult{}) {
					return result, writeErr
				}
				return controller.ReconcileResult{RequeueAfter: 5 * time.Second}, nil
			}
			return controller.ReconcileResult{}, err
		}
		round.resourceContent = resource
		if findCondition(round.current.Status.Conditions, ConditionResourceConfigUnavailable) != nil {
			next := round.current.DeepCopy()
			removeCondition(&next.Status.Conditions, ConditionResourceConfigUnavailable)
			if result, writeErr := c.writeStatusIfChanged(ctx, round, next); writeErr != nil ||
				result != (controller.ReconcileResult{}) {
				return result, writeErr
			}
		}
	}

	if round.scriptRef == nil {
		scriptName, err := scriptNameFromPayload(round.current.Spec.BuildPayload)
		if err != nil {
			return controller.ReconcileResult{}, controller.NewPermanentError(
				fmt.Errorf("select Script for Job %s: %w", name, err),
			)
		}
		script, err := c.client.GetScript(ctx, scriptName)
		if err != nil {
			return controller.ReconcileResult{}, fmt.Errorf("get Script %q for Job %s: %w", scriptName, name, err)
		}
		round.scriptRef = &ebsv1.ScriptRef{
			Name:            script.Name,
			UID:             string(script.UID),
			ResourceVersion: script.ResourceVersion,
		}
	}
	// A Job owns its observation; the round only shares the fetched value.
	scriptRef := *round.scriptRef

	if len(payloadPrefer(c.parseBuildPayload(round.key, round.current.Spec.BuildPayload))) > 0 && sources == nil {
		if !round.isSingle() {
			return controller.ReconcileResult{}, fmt.Errorf(
				"RPM metadata unavailable for Job %s prefer selection",
				name,
			)
		}
		// Resolve repository metadata to derive this spec's prefer payload.
		var reason string
		sources, reason, err = c.loadSinglePreferSources(ctx, round, contentURL)
		if err != nil {
			if deterministicRpmRepoError(err) {
				return controller.ReconcileResult{}, controller.NewPermanentError(err)
			}
			if result, writeErr := c.recordRpmRepoRetrying(ctx, round, reason, err.Error()); writeErr != nil || result != (controller.ReconcileResult{}) {
				return result, writeErr
			}
			return controller.ReconcileResult{}, fmt.Errorf("single repository metadata (%s): %w", reason, err)
		}
		if result, err := c.clearRpmRepoRetrying(ctx, round); err != nil || result != (controller.ReconcileResult{}) {
			return result, err
		}
	}
	job := c.jobForSpec(
		round,
		specName,
		depend,
		snapshot,
		image,
		contentURL,
		resource,
		scriptRef,
		name,
		generation,
		sources,
	)
	round.jobCreateRequests++
	created, err := c.client.CreateJob(ctx, namespace, job)
	var writeErr *clientpkg.WriteError
	isWriteErr := errors.As(err, &writeErr)
	if !isWriteErr || writeErr.Outcome != clientpkg.WriteNotSent {
		// jobCreates counts create requests actually sent (metrics.go); WriteNotSent failed local validation before any
		// request left the controller, so it is not counted.
		jobCreates.Inc()
	}
	if err == nil {
		return c.stageCreatedJob(round, specName, generation, created)
	}
	if !isWriteErr {
		jobCreateFailures.Inc()
		return controller.ReconcileResult{}, err
	}
	switch writeErr.Outcome {
	case clientpkg.WriteNotSent:
		// Local validation failed before the create request was sent.
		jobCreateFailures.Inc()
		return controller.ReconcileResult{}, controller.NewPermanentError(err)
	case clientpkg.WriteRejected:
		switch writeErr.StatusCode {
		case 409:
			// AlreadyExists: identity verification takes precedence over the generic conflict requeue; a 404 confirmation read
			// is a retryable error, never the main-object NotFound rule.
			existing, gerr := c.client.GetJob(ctx, namespace, name)
			if gerr != nil {
				jobCreateFailures.Inc()
				return controller.ReconcileResult{}, gerr
			}
			if verr := verifyJobIdentity(existing, round.current, specName, generation); verr != nil {
				c.logf(round.key, "JobIdentityMismatch", "job %s identity mismatch after AlreadyExists: %v", name, verr)
				return controller.ReconcileResult{}, controller.NewPermanentError(verr)
			}
			return c.stageCreatedJob(round, specName, generation, existing)
		case 400, 422:
			// This Job was definitely rejected. Close only its spec so an independent spec can still be dispatched in the same
			// round.
			jobCreateFailures.Inc()
			c.logf(
				round.key,
				"JobCreateRejected",
				"job %s for spec %s rejected with HTTP %d: %v",
				name,
				specName,
				writeErr.StatusCode,
				err,
			)
			return c.markSpecFailed(ctx, round, specName,
				fmt.Sprintf("Job creation rejected with HTTP %d", writeErr.StatusCode))
		default:
			// Let the controller handle any other rejected create.
			jobCreateFailures.Inc()
			return controller.ReconcileResult{}, err
		}
	default:
		// An unknown create result needs a GET by deterministic name.
		unknownWrites.Inc()
		existing, gerr := c.client.GetJob(ctx, namespace, name)
		if gerr == nil {
			if verr := verifyJobIdentity(existing, round.current, specName, generation); verr != nil {
				c.logf(round.key, "JobIdentityMismatch", "job %s identity mismatch after Unknown: %v", name, verr)
				return controller.ReconcileResult{}, controller.NewPermanentError(verr)
			}
			return c.stageCreatedJob(round, specName, generation, existing)
		}
		jobCreateFailures.Inc()
		if errors.Is(gerr, ErrNotFound) {
			// A late create can still land. Re-entry uses the same deterministic name; 409 and the initial Job list both recover
			// it.
			return controller.ReconcileResult{}, err
		}
		return controller.ReconcileResult{}, gerr
	}
}

// stageCreatedJob records a confirmed Job in the current batch. The batch is folded into the next status write, or
// flushed once at the end of the round.
func (c *Controller) stageCreatedJob(
	round *reconcileRound,
	specName string,
	generation int64,
	job *ebsv1.Job,
) (controller.ReconcileResult, error) {
	key, err := jobResultKey(job)
	result, exists := round.current.Status.SpecResults[key]
	if err != nil || !exists || result.SpecName != specName || result.Status == ebsv1.SpecPrepareFailed {
		return controller.ReconcileResult{}, controller.NewPermanentError(
			fmt.Errorf("Job %s source identity does not match registered spec %s", job.Name, specName))
	}
	if round.createdJobs == nil {
		round.createdJobs = make(map[string]createdJob)
	}
	created := createdJob{job: job, generation: generation}
	round.createdJobs[specName] = created
	round.current = round.current.DeepCopy()
	applyCreatedJobs(round.current, map[string]createdJob{specName: created})
	return controller.ReconcileResult{}, nil
}

func applyCreatedJobs(next *ebsv1.BuildInfo, jobs map[string]createdJob) {
	for name, created := range jobs {
		key, err := jobResultKey(created.job)
		ss, exists := next.Status.SpecResults[key]
		if err != nil || !exists || ss.SpecName != name || ss.Status == ebsv1.SpecPrepareFailed {
			continue
		}
		if ss.DispatchCount < created.generation {
			ss.DispatchCount = created.generation
		}
		applyJobPhase(&ss, created.job)
		next.Status.SpecResults[key] = ss
	}
}

func (c *Controller) flushCreatedJobs(ctx context.Context, round *reconcileRound) (controller.ReconcileResult, error) {
	next := round.current.DeepCopy()
	return c.writeStatus(ctx, round, next)
}

func (c *Controller) confirmCreatedJobs(round *reconcileRound) {
	if len(round.createdJobs) > 0 {
		dispatches.Add(uint64(len(round.createdJobs)))
		round.createdJobs = nil
	}
}

func (c *Controller) markSpecFailed(
	ctx context.Context,
	round *reconcileRound,
	specName, message string,
) (controller.ReconcileResult, error) {
	return c.markSpecTerminal(ctx, round, specName, ebsv1.SpecBuildFailed, message)
}

func (c *Controller) markSpecTerminal(
	ctx context.Context,
	round *reconcileRound,
	specName string,
	status ebsv1.SpecResultPhase,
	message string,
) (controller.ReconcileResult, error) {
	next := round.current.DeepCopy()
	key := round.specKey(specName)
	ss, exists := next.Status.SpecResults[key]
	if !exists {
		return controller.ReconcileResult{}, controller.NewPermanentError(fmt.Errorf("spec %s has no registered result", specName))
	}
	ss.Status = status
	setSpecMessage(&ss, message)
	ss.MissingDeps = nil
	next.Status.SpecResults[key] = ss
	return c.writeStatus(ctx, round, next)
}

// verifyJobIdentity checks a found Job against the creation identity using its namespace, recomputed name, build/spec
// labels, and the dispatch-generation annotation must all match.
func verifyJobIdentity(job *ebsv1.Job, buildInfo *ebsv1.BuildInfo, specName string, generation int64) error {
	if job.Namespace != buildInfo.Namespace {
		return fmt.Errorf("namespace %q != %q", job.Namespace, buildInfo.Namespace)
	}
	if job.Name != jobNameFor(string(buildInfo.UID), specName, generation) {
		return fmt.Errorf(
			"name %q does not match the deterministic name for spec %q generation %d",
			job.Name,
			specName,
			generation,
		)
	}
	if job.Labels[ebsv1.JobBuildNameLabel] != buildInfo.Name {
		return fmt.Errorf("build-name label %q != %q", job.Labels[ebsv1.JobBuildNameLabel], buildInfo.Name)
	}
	if job.Labels[ebsv1.JobSpecNameLabel] != labelcodec.Encode(specName) {
		return fmt.Errorf("spec-name label %q != %q", job.Labels[ebsv1.JobSpecNameLabel], labelcodec.Encode(specName))
	}
	if job.Annotations[annDispatchGeneration] != strconv.FormatInt(generation, 10) {
		return fmt.Errorf("dispatch-generation annotation %q != %d", job.Annotations[annDispatchGeneration], generation)
	}
	return nil
}

// --- Job construction ---

// scriptNameFromPayload selects the script to observe before creating a Job. A malformed selection must not silently
// fall back to the default.
func scriptNameFromPayload(raw string) (string, error) {
	name := "rpmbuild"
	if strings.TrimSpace(raw) != "" {
		var payload map[string]any
		if err := yaml.Unmarshal([]byte(raw), &payload); err != nil {
			return "", fmt.Errorf("decode buildPayload: %w", err)
		}
		if payload == nil {
			return "", fmt.Errorf("buildPayload must be a map")
		}
		if value, exists := payload["rpmbuild_script"]; exists {
			selected, ok := value.(string)
			if !ok {
				return "", fmt.Errorf("buildPayload.rpmbuild_script must be a string")
			}
			if strings.TrimSpace(selected) != "" {
				name = selected
			}
		}
	}
	if reasons := kvalidation.IsDNS1123Subdomain(name); len(reasons) > 0 {
		return "", fmt.Errorf("invalid buildPayload.rpmbuild_script %q: %s", name, strings.Join(reasons, ", "))
	}
	return name, nil
}

// jobForSpec builds the Job object with every controller-filled field.
func (c *Controller) jobForSpec(
	round *reconcileRound,
	specName string,
	depend *specparse.SpecDepend,
	snapshot *ebsv1.Snapshot,
	image, contentURL string,
	resource *ebsv1.BuildResourceContent,
	scriptRef ebsv1.ScriptRef,
	name string,
	generation int64,
	sources *rpmver.RpmMetaSources,
) *ebsv1.Job {
	buildInfo := round.current
	arch := round.build.Spec.Arch
	artifactInstance := "default"
	if round.project != nil && round.project.Annotations[ebsv1.ProjectArtifactsAnnotation] != "" {
		artifactInstance = round.project.Annotations[ebsv1.ProjectArtifactsAnnotation]
	}
	runtimeSpec, _ := json.Marshal(map[string]string{"image": image, "networkMode": "host"})
	job := &ebsv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: ebsv1.SchemeGroupVersion.String(), Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: buildInfo.Namespace,
			Labels: map[string]string{
				ebsv1.JobBuildNameLabel:    buildInfo.Name,
				ebsv1.JobSpecNameLabel:     labelcodec.Encode(specName),
				ebsv1.JobPackageNameLabel:  packageNameLabelValue(depend.RepoName),
				ebsv1.BuildTargetArchLabel: arch,
			},
			Annotations: map[string]string{
				annDispatchGeneration:            strconv.FormatInt(generation, 10),
				ebsv1.ProjectArtifactsAnnotation: artifactInstance,
			},
		},
		Spec: ebsv1.JobSpec{
			Priority:       ptr.Deref(round.build.Spec.Priority, 0),
			ScriptRefs:     []ebsv1.ScriptRef{scriptRef},
			Runtime:        ebsv1.ExecutionTypeContainer,
			RuntimeSpec:    runtime.RawExtension{Raw: runtimeSpec},
			TimeoutSeconds: jobTimeoutSeconds,
			Resources:      resolveResources(resource, specName, arch),
			NodeSelector:   map[string]string{runnerArchSelector: arch},
			Payload:        c.jobPayload(round, specName, depend, snapshot, contentURL, sources),
		},
	}
	if round.build.Labels[ebsv1.BuildPurposeLabel] == ebsv1.BuildPurposeGating {
		job.Labels[ebsv1.BuildPurposeLabel] = ebsv1.BuildPurposeGating
		job.Spec.NodeSelector[ebsv1.RunnerPoolLabel] = ebsv1.BuildPurposeGating
		job.Spec.Tolerations = []ebsv1.Toleration{{
			Key: ebsv1.RunnerDedicatedTaint, Value: ebsv1.BuildPurposeGating,
			Operator: ebsv1.TolerationEqual, Effect: ebsv1.TaintEffectNoSchedule,
		}}
	}
	return job
}

// jobPayload assembles only the recognized per-Job fields from buildPayload and the resolved spec and repository
// inputs.
func (c *Controller) jobPayload(
	round *reconcileRound,
	specName string,
	depend *specparse.SpecDepend,
	snapshot *ebsv1.Snapshot,
	contentURL string,
	sources *rpmver.RpmMetaSources,
) string {
	configured := c.parseBuildPayload(round.key, round.current.Spec.BuildPayload)
	payload := map[string]any{
		"spec_name":      specName,
		"spec_file_name": depend.SpecFileName,
		"package_name":   depend.RepoName,
	}
	var originURL string
	for _, repo := range snapshot.Spec.PackageRepos {
		if repo.Name == depend.RepoName {
			originURL = repo.URL
			payload["origin_url"] = repo.URL
			ref := repo.Ref
			if ref == "" {
				ref = snapshot.Spec.DefaultRef
			}
			payload["origin_ref"] = ref
			break
		}
	}
	if preinstall, exists := configured["preinstall"]; exists {
		// Keep the declared value so the script can reject malformed input.
		payload["preinstall"] = preinstall
	}
	if macros, exists := configured["macros"]; exists {
		payload["macros"] = macros
	}
	configuredPrefer := payloadPrefer(configured)
	if matched := jobPrefer(depend, sources, configuredPrefer); len(matched) > 0 {
		payload["prefer"] = strings.Join(matched, " ")
	}
	// The project-level list names package repositories, not spec files. Only a matching Job receives the flag; otherwise
	// omit the base list.
	if packageRepoListed(configured["disable_check_path"], depend.RepoName) {
		payload["disable_check_path"] = true
	}
	if packageRepoListed(configured["use_kmod_libs"], depend.RepoName) {
		payload["use_kmod_libs"] = true
	}
	if packageRepoListed(configured["use_git_lfs"], depend.RepoName) {
		payload["use_git_lfs"] = true
	}
	if packageRepoListed(configured["use_root"], depend.RepoName) {
		payload["use_root"] = true
	}
	if packageRepoListed(configured["use_xz"], depend.RepoName) {
		payload["use_xz"] = true
	}
	if packageRepoListed(configured["unuse_gcc_secure"], depend.RepoName) {
		payload["unuse_gcc_secure"] = true
	}
	// dispatchSpec checks readiness even when spec parsing used a cached result.
	entry := snapshot.Status.PackageRepoStatuses[depend.RepoName]
	payload["clone_url"] = entry.CloneURL
	payload["commit_id"] = entry.CommitID
	manifest := entry.SourceManifest.DeepCopy()
	manifest.Normalize()
	plan := ebsv1.SourcePlan{
		Version:         manifest.Version,
		ManifestPresent: manifest.Present,
		Exports:         manifest.Exports,
		Sources: []ebsv1.SourcePlanSource{{
			Name:      "main",
			OriginURL: originURL,
			CloneURL:  entry.CloneURL,
			CommitID:  entry.CommitID,
		}},
	}
	for _, input := range manifest.Sources {
		source := entry.Sources[input.Name]
		plan.Sources = append(plan.Sources, ebsv1.SourcePlanSource{
			Name:      input.Name,
			OriginURL: source.OriginURL,
			CloneURL:  source.CloneURL,
			CommitID:  source.CommitID,
		})
	}
	bootstrapRepos := bootstrapRepoURLs(round.current.Spec.BootstrapRepos, round.build.Spec.Arch)
	repoReference := jobRepositoryReference(round, contentURL)
	repoURLs := repoPayloadURLs(repoReference, bootstrapRepos)
	if len(repoURLs) == 0 && !round.isSingle() {
		// Use an explicitly configured fallback, but emit the same array shape as repositories resolved by the controller.
		repoURLs = configuredRepoURLs(configured["repo"])
	}
	if len(repoURLs) == 0 {
		return c.marshalPayload(round, payload, plan)
	}
	repos := make([]payloadRepo, len(repoURLs))
	for i, url := range repoURLs {
		priority := 99
		if i == 0 && repoReference != "" {
			priority = 10
		}
		repos[i] = payloadRepo{URL: url, Priority: priority}
	}
	payload["repo"] = repos
	return c.marshalPayload(round, payload, plan)
}

// jobRepositoryReference keeps Job repository locations independent of the controller's internal Artifact Manager address.
func jobRepositoryReference(round *reconcileRound, resolvedURL string) string {
	if round.isSingle() {
		return round.singleRepoReference
	}
	if !round.rpmRepoHeld {
		return resolvedURL
	}
	reference := heldContentURL(round)
	if strings.HasPrefix(reference, "/") {
		// Bare paths are accepted by the metadata reader; normalize them to the same logical form as new RpmRepo objects.
		return "artifact://" + reference
	}
	return reference
}

type payloadRepo struct {
	URL      string `json:"url"`
	Priority int    `json:"priority"`
}

func packageRepoListed(value any, repoName string) bool {
	for _, configuredName := range stringList(value) {
		if configuredName == repoName {
			return true
		}
	}
	return false
}

// jobPrefer uses the same layered provider choice as dependency graph construction, but records only choices made by
// the prefer step. Dependency names are sorted so payloads are stable across reconciles.
func jobPrefer(depend *specparse.SpecDepend, sources *rpmver.RpmMetaSources, configured []string) []string {
	if sources == nil || len(configured) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var matched []string
	for _, name := range sortedConstKeys(depend.BuildRequires, depend.BuildRemoves) {
		selection, ok := sources.FindProvider(name, depend.BuildRequires[name], configured)
		if ok && selection.Reason == rpmver.SelectionPrefer && !seen[selection.RPMName] {
			seen[selection.RPMName] = true
			matched = append(matched, selection.RPMName)
		}
	}
	return matched
}

// repoPayloadURLs orders the RpmRepo reference (first when non-empty) before the bootstrap repo URLs in declaration order.
func repoPayloadURLs(repoReference string, bootstrapRepos []string) []string {
	parts := make([]string, 0, len(bootstrapRepos)+1)
	if repoReference != "" {
		parts = append(parts, repoReference)
	}
	parts = append(parts, bootstrapRepos...)
	return parts
}

func configuredRepoURLs(value any) []string {
	switch value := value.(type) {
	case string:
		return strings.Fields(value)
	case []any:
		urls := make([]string, 0, len(value))
		for _, item := range value {
			if url, ok := item.(string); ok && strings.TrimSpace(url) != "" {
				urls = append(urls, url)
			}
		}
		return urls
	default:
		return nil
	}
}

func (c *Controller) marshalPayload(round *reconcileRound, fields map[string]any, plan ebsv1.SourcePlan) string {
	payloadYAML, err := yaml.Marshal(fields)
	if err != nil {
		// Defensive: the fields are YAML-decoded values plus derived values, so a marshal failure is a programming error;
		// keep a trace.
		c.logf(round.key, "PayloadMarshalFailed", "payload marshal failed: %v", err)
		return ""
	}
	// buildPayload accepts YAML, including nested maps. Convert the assembled representation to JSON so scripts can parse
	// long scalar values reliably.
	payload, err := syaml.YAMLToJSON(payloadYAML)
	if err != nil {
		c.logf(round.key, "PayloadMarshalFailed", "payload JSON conversion failed: %v", err)
		return ""
	}
	// Normalize YAML-valued configuration first, then encode the typed plan with its JSON contract.
	var normalized map[string]json.RawMessage
	if err := json.Unmarshal(payload, &normalized); err != nil {
		c.logf(round.key, "PayloadMarshalFailed", "payload normalization failed: %v", err)
		return ""
	}
	if plan.ManifestPresent {
		normalized["source_plan"], err = json.Marshal(plan)
	}
	if err == nil {
		payload, err = json.Marshal(normalized)
	}
	if err != nil {
		c.logf(round.key, "PayloadMarshalFailed", "source plan encoding failed: %v", err)
		return ""
	}
	return string(payload)
}

// resolveResources overlays spec defaults, package defaults, then architecture settings. Missing limits inherit
// requests from the same level.
func resolveResources(resource *ebsv1.BuildResourceContent, specName, arch string) ebsv1.ResourceRequirements {
	merged := normalizeResourceLevel(resource.Default)
	if pkg, ok := resource.Packages[specName]; ok {
		merged = overlayResources(merged, pkg.Default)
		if archLevel, ok := pkg.Arches[arch]; ok {
			merged = overlayResources(merged, archLevel)
		}
	}
	return merged
}

// normalizeResourceLevel fills a level's missing limits from its own requests.
func normalizeResourceLevel(level ebsv1.ResourceRequirements) ebsv1.ResourceRequirements {
	out := deepCopyResources(level)
	for _, key := range []string{"cpu", "memory"} {
		if out.Limits[key] == "" {
			if request := out.Requests[key]; request != "" {
				if out.Limits == nil {
					out.Limits = map[string]string{}
				}
				out.Limits[key] = request
			}
		}
	}
	return out
}

// overlayResources applies one more specific level over the merged base.
func overlayResources(base, over ebsv1.ResourceRequirements) ebsv1.ResourceRequirements {
	over = normalizeResourceLevel(over)
	out := deepCopyResources(base)
	for key, value := range over.Requests {
		if out.Requests == nil {
			out.Requests = map[string]string{}
		}
		out.Requests[key] = value
	}
	for key, value := range over.Limits {
		if out.Limits == nil {
			out.Limits = map[string]string{}
		}
		out.Limits[key] = value
	}
	return out
}

func deepCopyResources(in ebsv1.ResourceRequirements) ebsv1.ResourceRequirements {
	out := ebsv1.ResourceRequirements{}
	if in.Requests != nil {
		out.Requests = make(map[string]string, len(in.Requests))
		for key, value := range in.Requests {
			out.Requests[key] = value
		}
	}
	if in.Limits != nil {
		out.Limits = make(map[string]string, len(in.Limits))
		for key, value := range in.Limits {
			out.Limits[key] = value
		}
	}
	return out
}

// --- Job backfill ---

// jobResultKey reads the immutable source identity from the dispatched payload.
func jobResultKey(job *ebsv1.Job) (string, error) {
	var payload struct {
		PackageName  string `json:"package_name"`
		SpecFileName string `json:"spec_file_name"`
	}
	if err := json.Unmarshal([]byte(job.Spec.Payload), &payload); err != nil {
		return "", fmt.Errorf("decode Job source identity: %w", err)
	}
	if payload.PackageName == "" || strings.ContainsAny(payload.PackageName, "/\\") ||
		payload.SpecFileName == "" || strings.ContainsAny(payload.SpecFileName, "/\\") ||
		!strings.HasSuffix(payload.SpecFileName, ".spec") {
		return "", fmt.Errorf("Job payload lacks a valid repository/root-spec identity")
	}
	return payload.PackageName + "/" + payload.SpecFileName, nil
}

// groupJobsBySpec groups listed Jobs by their spec-name label; Jobs without a label or outside the scope set are
// skipped.
func (c *Controller) groupJobsBySpec(
	round *reconcileRound,
	jobs []ebsv1.Job,
	scope map[string]bool,
) map[string][]ebsv1.Job {
	bySpec := map[string][]ebsv1.Job{}
	for i := range jobs {
		job := jobs[i]
		encoded := job.Labels[ebsv1.JobSpecNameLabel]
		spec, valid := labelcodec.Decode(encoded)
		if !valid || !scope[spec] {
			c.logf(round.key, "OrphanJob", "job %s spec-name %q out of scope, skipped", job.Name, encoded)
			continue
		}
		bySpec[spec] = append(bySpec[spec], job)
	}
	return bySpec
}

// backfillJobs folds listed Jobs into next.Status. Only Jobs named for this BuildInfo UID count, so a replacement with
// the same name cannot inherit old phases or dispatch counts. Source entries are persisted before Job creation.
func (c *Controller) backfillJobs(
	round *reconcileRound,
	next *ebsv1.BuildInfo,
	jobs []ebsv1.Job,
	scope map[string]bool,
) map[string][]ebsv1.Job {
	bySpec := c.groupJobsBySpec(round, jobs, scope)
	uid := string(round.current.UID)
	for spec, group := range bySpec {
		own := filterJobsByIdentity(group, uid)
		if len(own) < len(group) {
			c.logf(
				round.key,
				"ForeignIncarnationJob",
				"spec %s: %d of %d listed jobs belong to a previous same-name buildinfo; excluded from folding",
				spec,
				len(group)-len(own),
				len(group),
			)
		}
		verified := make([]ebsv1.Job, 0, len(own))
		for i := range own {
			key, err := jobResultKey(&own[i])
			result, exists := next.Status.SpecResults[key]
			if err != nil || !exists || result.SpecName != spec || result.Status == ebsv1.SpecPrepareFailed {
				c.logf(round.key, "JobResultIdentityMismatch", "job %s has no matching source result", own[i].Name)
				continue
			}
			verified = append(verified, own[i])
		}
		own = verified
		if len(own) > 0 {
			latest := latestJob(own)
			key, _ := jobResultKey(latest)
			ss := next.Status.SpecResults[key]
			// Preserve the highest confirmed generation even if older Jobs were cleaned up.
			for i := range own {
				job := &own[i]
				if gen, err := strconv.ParseInt(job.Annotations[annDispatchGeneration], 10, 64); err == nil &&
					gen > ss.DispatchCount {
					ss.DispatchCount = gen
				}
			}
			if !applyJobPhase(&ss, latest) {
				c.logf(
					round.key, "UnknownJobPhase", "job %s phase %q unknown, status mapping skipped",
					latest.Name, latest.Status.Phase,
				)
			}
			next.Status.SpecResults[key] = ss
		}
		bySpec[spec] = own
	}
	return bySpec
}

// filterJobsByIdentity checks the deterministic name against the current BuildInfo UID, spec label and dispatch
// generation.
func filterJobsByIdentity(jobs []ebsv1.Job, uid string) []ebsv1.Job {
	out := make([]ebsv1.Job, 0, len(jobs))
	for i := range jobs {
		job := &jobs[i]
		generation, err := strconv.ParseInt(job.Annotations[annDispatchGeneration], 10, 64)
		spec, valid := labelcodec.Decode(job.Labels[ebsv1.JobSpecNameLabel])
		if err == nil && generation > 0 && valid && job.Name == jobNameFor(uid, spec, generation) {
			out = append(out, jobs[i])
		}
	}
	return out
}

// latestJob picks the multi-generation target Job by the greatest (creationTimestamp, name) pair; a zero timestamp
// sorts earliest. An empty group yields nil — callers dispatching on the result must guard.
func latestJob(group []ebsv1.Job) *ebsv1.Job {
	if len(group) == 0 {
		return nil
	}
	best := -1
	for i := range group {
		if best < 0 || jobLess(&group[best], &group[i]) {
			best = i
		}
	}
	return &group[best]
}

func jobLess(a, b *ebsv1.Job) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// applyJobPhase maps the target Job phase onto the spec result. An unknown phase leaves the result unchanged.
func applyJobPhase(ss *ebsv1.SpecResult, job *ebsv1.Job) bool {
	switch job.Status.Phase {
	case ebsv1.JobPending, ebsv1.JobRunning, ebsv1.JobSucceeded, ebsv1.JobFailed, ebsv1.JobAborted:
		ss.Message = ""
		ss.MissingDeps = nil
	default:
		return false
	}
	switch job.Status.Phase {
	case ebsv1.JobPending, ebsv1.JobRunning:
		ss.Status = ebsv1.SpecRunning
	case ebsv1.JobSucceeded:
		result := job.Status.Result
		if result == nil {
			ss.Status = ebsv1.SpecBuildFailed
			setSpecMessage(ss, "job "+job.Name+" has no script result")
			break
		}
		switch result.Status {
		case ebsv1.JobResultSucceeded:
			ss.Status = ebsv1.SpecSucceeded
		case ebsv1.JobResultBuildFailed:
			ss.Status = ebsv1.SpecBuildFailed
			setSpecMessage(ss, "job "+job.Name+" reported build failure")
		case ebsv1.JobResultInstallFailed:
			ss.Status = ebsv1.SpecInstallFailed
			if len(result.MissingDeps) > 0 {
				ss.MissingDeps = make(map[string]ebsv1.MissingDep, len(result.MissingDeps))
				for name, dep := range result.MissingDeps {
					ss.MissingDeps[name] = dep
				}
			}
			setSpecMessage(ss, "job "+job.Name+" install check failed")
		default:
			ss.Status = ebsv1.SpecBuildFailed
			setSpecMessage(ss, "job "+job.Name+" has invalid script result")
		}
	case ebsv1.JobFailed:
		ss.Status = ebsv1.SpecBuildFailed
		setSpecMessage(ss, "job "+job.Name+" failed")
	case ebsv1.JobAborted:
		ss.Status = ebsv1.SpecBuildFailed
		setSpecMessage(ss,
			"job "+job.Name+" aborted (defensive: treated as Failed; parent Build is not Aborted)",
		)
	default:
		return false
	}
	return true
}
