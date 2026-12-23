package buildinfo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	yaml "gopkg.in/yaml.v2"

	"controller-manager/pkg/clients/gitserver"
	"controller-manager/pkg/controller"
	"controller-manager/pkg/controllers/buildinfo/rpmver"
	"controller-manager/pkg/controllers/buildinfo/specparse"
	ebsv1 "ebs-api/ebs/v1"
)

// degradedCondition is one business-degradation condition collected during assembly; entries are aggregated by (type,
// reason) before persisting.
type degradedCondition struct {
	condType string
	reason   string
	items    []string
}

// terminalVerdict is a single-build init deterministic-failure closeout:
// persist condition SpecDependsFillFailed with the reason and set Completed.
type terminalVerdict struct {
	reason  string
	message string
}

// specAssembly is the outcome of one step-0 assembly round.
type specAssembly struct {
	err error
	// A selected repository with a nil file set seeds every root spec.
	selected map[string]map[string]bool
	// depends is the full view keyed by specName (nil when incomplete).
	depends map[string]specparse.SpecDepend
	// snapshot is the current Snapshot held for the round.
	snapshot *ebsv1.Snapshot
	// degraded collects the business-degradation conditions (skip paths).
	degraded []degradedCondition
	// incomplete marks transient gaps: stay Pending and re-assemble next round (no cache write-back, no build-set
	// determination).
	incomplete bool
	// failures records source-keyed preparation failures even when no RPM Name can be parsed.
	failures ebsv1.SpecResults
}

const maxConcurrentRepoParses = 20

type repoParseInput struct {
	name      string
	originURL string
	status    ebsv1.PackageRepoStatus
	files     map[string]bool
}

type repoParseResult struct {
	specs    map[string]specparse.SpecDepend
	failures ebsv1.SpecResults
	ok       bool
}

func (a *specAssembly) prepareFailed(repo, file, message string) {
	if a.failures == nil {
		a.failures = ebsv1.SpecResults{}
	}
	result := ebsv1.SpecResult{Status: ebsv1.SpecPrepareFailed}
	setSpecMessage(&result, message)
	a.failures[repo+"/"+file] = result
}

// currentSnapshot fetches the same-name Snapshot. A successful GET clears the failure counter; missing objects and
// query failures count toward the SnapshotUnavailable threshold. Below the threshold, they fail this round.
func (c *Controller) currentSnapshot(
	ctx context.Context,
	round *reconcileRound,
) (*ebsv1.Snapshot, bool, controller.ReconcileResult, error) {
	snapshot, err := c.client.GetSnapshot(ctx, round.current.Namespace, round.current.Name,
		"metadata,spec.defaultRef,spec.packageRepos,status.packageRepoStatuses")
	if err == nil {
		round.failures.SnapshotReady()
		return snapshot, false, controller.ReconcileResult{}, nil
	}
	reason := ReasonSnapshotQueryFailed
	if errors.Is(err, ErrNotFound) {
		reason = ReasonSnapshotNotFound
	}
	_, escalated := round.failures.SnapshotFailed(reason, err.Error())
	if escalated {
		result, escErr := c.escalateSnapshotUnavailable(ctx, round)
		return nil, true, result, escErr
	}
	return nil, true, controller.ReconcileResult{}, err
}

// assembleSpecDepends runs the full assembly. Pending rounds re-assemble and overwrite the cache; Processing rounds
// reuse a cache hit without any download. The caller has already obtained the current Snapshot for the round.
func (c *Controller) assembleSpecDepends(
	ctx context.Context,
	round *reconcileRound,
	snapshot *ebsv1.Snapshot,
) *specAssembly {
	asm := &specAssembly{snapshot: snapshot}
	// Processing rounds reuse the cached full view.
	if round.current.Status.Phase == ebsv1.BuildInfoProcessing {
		if cached, ok := c.specDependsCache.Get(round.key); ok {
			specDependsCacheHits.Inc()
			asm.depends = cached
			return asm
		}
	}

	asm.selected = packageSelections(round.build.Spec.Packages)
	repos := enumerateRepos(round, snapshot, asm.selected)
	originURLs := make(map[string]string, len(snapshot.Spec.PackageRepos))
	for _, repo := range snapshot.Spec.PackageRepos {
		originURLs[repo.Name] = repo.URL
	}
	arch := round.build.Spec.Arch
	macros := payloadMacros(round.current.Spec.BuildPayload)
	merged := map[string]specparse.SpecDepend{}
	var commitMissing []string
	var readyRepos []repoParseInput

	for _, repo := range repos {
		originURL, declared := originURLs[repo]
		entry, ok := snapshot.Status.PackageRepoStatuses[repo]
		if !ok {
			// An undeclared seed is invalid; a declared repo without status may still be resolving.
			if !declared {
				asm.prepareFailed(repo, "", "repository not in packageRepos")
				commitMissing = append(commitMissing, repo+" (not in packageRepos)")
				continue
			}
			asm.incomplete = true
			continue
		}
		if entry.Error != nil {
			if entry.Error.Retryable {
				// Still resolving; retry in a later round.
				asm.incomplete = true
				continue
			}
			// Non-retryable resolution failure.
			asm.prepareFailed(repo, "", entry.Error.Message)
			commitMissing = append(commitMissing, fmt.Sprintf("%s (%s)", repo, entry.Error.Message))
			continue
		}
		if !entry.SourcesReady() {
			// The main commit alone is insufficient while associated sources are still resolving.
			asm.incomplete = true
			continue
		}
		if originURL == "" {
			asm.prepareFailed(repo, "", "origin URL missing from packageRepos")
			commitMissing = append(commitMissing, repo+" (origin URL missing from packageRepos)")
			continue
		}
		readyRepos = append(readyRepos, repoParseInput{
			name:      repo,
			originURL: originURL,
			status:    entry,
			files:     asm.selected[repo],
		})
	}

	var gitClient gitserver.GitServerClient
	if len(readyRepos) > 0 {
		var err error
		gitClient, err = c.roundServices(round).GitClient(ctx)
		if err != nil {
			asm.err = err
			return asm
		}
	}
	results := make([]repoParseResult, len(readyRepos))
	indices := make(chan int)
	var group sync.WaitGroup
	for worker := 0; worker < min(len(readyRepos), maxConcurrentRepoParses); worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range indices {
				input := readyRepos[index]
				local := &specAssembly{}
				specs, ok := c.fetchRepoSpecs(ctx, gitClient, round, input, arch, macros, local)
				results[index] = repoParseResult{
					specs:    specs,
					failures: local.failures,
					ok:       ok,
				}
			}
		}()
	}
	for index := range readyRepos {
		indices <- index
	}
	close(indices)
	group.Wait()

	for index, input := range readyRepos {
		result := results[index]
		for key, failure := range result.failures {
			if asm.failures == nil {
				asm.failures = ebsv1.SpecResults{}
			}
			asm.failures[key] = failure
		}
		if !result.ok {
			asm.incomplete = true
			continue
		}
		for name, depend := range result.specs {
			if previous, clash := merged[name]; clash {
				asm.prepareFailed(previous.RepoName, previous.SpecFileName, "duplicate spec name: "+name)
				c.logf(
					round.key,
					"SpecNameClash",
					"spec %s produced by both %s and %s; keeping %s",
					name,
					merged[name].RepoName,
					input.name,
					input.name,
				)
			}
			merged[name] = depend
		}
	}

	if len(commitMissing) > 0 {
		asm.degraded = append(
			asm.degraded,
			degradedCondition{
				condType: ConditionSpecCommitMissing,
				reason:   ReasonSpecCommitMissing,
				items:    commitMissing,
			},
		)
	}
	if asm.incomplete {
		// Transient gap: stay Pending without writing back.
		return asm
	}
	// Cache the completed full view only after all repos have been processed.
	c.ignoreBuildRequires(round, merged)
	c.specDependsCache.Set(round.key, merged)
	specDependsFills.Inc()
	asm.depends = merged
	return asm
}

// ignoreBuildRequires applies the BuildInfo's frozen spec-name list to the assembled view, not to the raw spec-file
// cache. Parsing still happens for every spec; only the controller's build-dependency decisions change.
func (c *Controller) ignoreBuildRequires(round *reconcileRound, depends map[string]specparse.SpecDepend) {
	value, exists := c.parseBuildPayload(round.key, round.current.Spec.BuildPayload)["unparsable_spec"]
	if !exists {
		return
	}
	items, ok := value.([]any)
	if !ok {
		c.logf(round.key, "UnparsableSpecInvalid", "buildPayload.unparsable_spec must be a list of spec names")
		return
	}
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			c.logf(round.key, "UnparsableSpecInvalid", "buildPayload.unparsable_spec contains a non-string item")
			continue
		}
		depend, found := depends[name]
		if !found {
			continue
		}
		depend.BuildRequires = map[string]ebsv1.VersionConstraint{}
		depends[name] = depend
	}
}

// A repository selector supersedes file selectors regardless of input order.
func packageSelections(packages []string) map[string]map[string]bool {
	selected := make(map[string]map[string]bool)
	for _, seed := range packages {
		repo, file, scoped := strings.Cut(seed, "/")
		if !scoped {
			selected[repo] = nil
			continue
		}
		files, found := selected[repo]
		if !found {
			files = map[string]bool{}
			selected[repo] = files
		}
		if files != nil {
			files[file] = true
		}
	}
	return selected
}

// Non-single builds also need unselected repositories for downstream dependency discovery.
func enumerateRepos(round *reconcileRound, snapshot *ebsv1.Snapshot, selected map[string]map[string]bool) []string {
	var repos []string
	for repo := range selected {
		repos = append(repos, repo)
	}
	if !round.isSingle() {
		for repo := range snapshot.Status.PackageRepoStatuses {
			if _, found := selected[repo]; !found {
				repos = append(repos, repo)
			}
		}
	}
	sort.Strings(repos)
	return repos
}

type parsedRepoSpec struct {
	depend     *specparse.SpecDepend
	err        error
	gitFailure bool
}

// Only single builds can skip unselected spec files. Keep the complete root listing for parser source lookups.
func (c *Controller) fetchRepoSpecs(
	ctx context.Context,
	gitClient gitserver.GitServerClient,
	round *reconcileRound,
	input repoParseInput,
	arch string,
	macros []string,
	asm *specAssembly,
) (map[string]specparse.SpecDepend, bool) {
	repo, originURL, entry := input.name, input.originURL, input.status
	listing, err := gitClient.ExecCommand(ctx, originURL, "git-ls-tree --name-only "+entry.CommitID)
	if err != nil {
		return nil, c.handleGitFailure(round, repo, "", asm, err)
	}
	var files []string
	rootFiles := make(map[string]struct{})
	for _, line := range strings.Split(listing, "\n") {
		line = strings.TrimSpace(line)
		// Only root-level entries can contain target specs.
		if line == "" || strings.Contains(line, "/") {
			continue
		}
		rootFiles[line] = struct{}{}
		if strings.HasSuffix(line, ".spec") && (input.files == nil || !round.isSingle() || input.files[line]) {
			files = append(files, line)
		}
	}
	sort.Strings(files)
	if input.files != nil && round.build.Spec.BuildType != ebsv1.BuildTypeIncremental {
		for file := range input.files {
			if _, exists := rootFiles[file]; !exists {
				asm.prepareFailed(repo, file, "requested spec file not found in repository root")
			}
		}
	} else if len(files) == 0 {
		asm.prepareFailed(repo, "", "repository contains no root spec files")
	}

	specs := map[string]specparse.SpecDepend{}
	for _, file := range files {
		result := c.parseRepoSpec(ctx, gitClient, file, originURL, entry.CommitID, repo, arch, macros, rootFiles)
		if result.err != nil {
			if result.gitFailure {
				if !c.handleGitFailure(round, repo, file, asm, result.err) {
					return nil, false
				}
				continue
			}
			asm.prepareFailed(repo, file, result.err.Error())
			continue
		}
		depend := result.depend
		if depend.ParseWarning != "" {
			c.logf(round.key, "SpecParseDegraded", "repo %s spec %s: %s", repo, file, sanitizeMessage(depend.ParseWarning))
		}
		if previous, clash := specs[depend.SpecName]; clash {
			asm.prepareFailed(repo, previous.SpecFileName, "duplicate spec name: "+depend.SpecName)
			// Same as the cross-repo clash below: files iterate in dictionary order, so the lexicographically later file wins —
			// keep a trace.
			c.logf(
				round.key,
				"SpecNameClash",
				"spec %s produced by multiple files in repo %s; keeping %s",
				depend.SpecName,
				repo,
				file,
			)
		}
		specs[depend.SpecName] = *depend
	}
	return specs, true
}

func (c *Controller) parseRepoSpec(
	ctx context.Context,
	gitClient gitserver.GitServerClient,
	file, originURL, commitID, repo, arch string,
	macros []string,
	rootFiles map[string]struct{},
) parsedRepoSpec {
	content, hit := c.specFiles.Get(commitID, file)
	if hit {
		specFileCacheHits.Inc()
	} else {
		var err error
		content, err = gitClient.ExecCommand(ctx, originURL, "git-show "+commitID+":"+file)
		if err != nil {
			return parsedRepoSpec{err: err, gitFailure: true}
		}
		// Raw content remains valid at this commit even if parsing fails.
		c.specFiles.Add(commitID, file, content)
	}
	depend, err := specparse.ParseWithSources(ctx, content, file, repo, arch, macros, func(name string) (string, error) {
		if _, exists := rootFiles[name]; !exists {
			return "", os.ErrNotExist
		}
		return gitClient.ExecCommand(ctx, originURL, "git-show "+commitID+":"+name)
	})
	if err != nil {
		var fetchErr *specparse.SourceFetchError
		if errors.As(err, &fetchErr) {
			return parsedRepoSpec{err: fetchErr.Err, gitFailure: true}
		}
		return parsedRepoSpec{err: err}
	}
	return parsedRepoSpec{depend: depend}
}

// handleGitFailure routes a git-server failure: transient failures drop the repo from this round (false = incomplete);
// deterministic failures skip the affected spec (or the repository for invalid commitID). It reports whether the repo
// can contribute already-parsed specs this round.
func (c *Controller) handleGitFailure(
	round *reconcileRound,
	repo, file string,
	asm *specAssembly,
	err error,
) bool {
	gitServerFailures.Inc()
	var gitErr *gitserver.Error
	if !errors.As(err, &gitErr) || gitErr.Kind == gitserver.ErrorTemporary {
		c.logf(round.key, "GitServerTransient", "repo %s git fetch failed transiently: %v", repo, err)
		return false
	}
	asm.prepareFailed(repo, file, gitErr.Err.Error())
	// Deterministic failures never make the round incomplete.
	return true
}

// parseBuildPayload decodes BuildInfo.spec.buildPayload:
// YAML to map; a parse failure or a non-map root yields {} plus a warning
// (prefer silently disabled would skew edge building — keep a trace).
func (c *Controller) parseBuildPayload(key, raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var decoded map[string]any
	if err := yaml.Unmarshal([]byte(raw), &decoded); err != nil || decoded == nil {
		c.logf(key, "BuildPayloadParseFailed", "buildPayload decode failed, using empty base: %v", err)
		return map[string]any{}
	}
	return decoded
}

// payloadMacros extracts the buildPayload macros list for specparse --load; a non-list macros key yields nil.
func payloadMacros(raw string) []string {
	var decoded map[string]any
	if err := yaml.Unmarshal([]byte(raw), &decoded); err != nil || decoded == nil {
		return nil
	}
	return stringList(decoded["macros"])
}

// payloadPrefer extracts the buildPayload prefer list; a non-list prefer key yields nil.
func payloadPrefer(base map[string]any) []string { return stringList(base["prefer"]) }

func stringList(value any) []string {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// --- Build-set determination ---

// determineBuildSet filters this round's full assembly into the build set per build type. Single builds use their
// assembled specs directly.
func (c *Controller) determineBuildSet(
	round *reconcileRound,
	asm *specAssembly,
	repoLayer *rpmver.RpmMetaSource,
) (map[string]specparse.SpecDepend, map[string][]string, error) {
	switch round.build.Spec.BuildType {
	case ebsv1.BuildTypeFull:
		// Full builds use the complete assembly without expansion.
		return asm.depends, nil, nil
	case ebsv1.BuildTypeIncremental, ebsv1.BuildTypeSpecified:
		seeds := map[string]specparse.SpecDepend{}
		for name, depend := range asm.depends {
			files, selected := asm.selected[depend.RepoName]
			if selected && (files == nil || files[depend.SpecFileName]) {
				seeds[name] = depend
			}
		}
		selected, triggers := expandBuildSet(seeds, asm.depends, repoLayer)
		return selected, triggers, nil
	default:
		return nil, nil, fmt.Errorf("unknown buildType %q", round.build.Spec.BuildType)
	}
}

// expandBuildSet selects only specs directly depending on a seed. BuildRequires is checked against the full assembly,
// and install Requires against RPMs from this project's repository layer. Newly selected specs do not become seeds.
func expandBuildSet(
	seeds, full map[string]specparse.SpecDepend,
	repoLayer *rpmver.RpmMetaSource,
) (map[string]specparse.SpecDepend, map[string][]string) {
	buildSet := make(map[string]specparse.SpecDepend, len(seeds))
	// Expansion matches capabilities, even when the graph selects a different RPM provider.
	providers := map[string][]string{}
	for name, depend := range seeds {
		buildSet[name] = depend
		providers[name] = append(providers[name], name)
		for _, provide := range depend.Provides {
			providers[provide] = append(providers[provide], name)
		}
	}
	if repoLayer != nil {
		for _, rpm := range repoLayer.RpmByName {
			if _, ok := seeds[rpm.SpecName]; !ok {
				continue
			}
			for provide := range rpm.Provides {
				providers[provide] = append(providers[provide], rpm.SpecName)
			}
		}
	}
	matches := map[string]map[string]bool{}
	collect := func(name string, requires map[string]ebsv1.VersionConstraint) {
		if _, seed := seeds[name]; seed {
			return
		}
		for req := range requires {
			for _, seed := range providers[req] {
				if matches[name] == nil {
					matches[name] = map[string]bool{}
				}
				matches[name][seed] = true
			}
		}
	}
	for name, depend := range full {
		collect(name, depend.BuildRequires)
	}
	if repoLayer != nil {
		for _, rpm := range repoLayer.RpmByName {
			if _, ok := full[rpm.SpecName]; ok {
				collect(rpm.SpecName, rpm.Requires)
			}
		}
	}
	triggers := make(map[string][]string, len(matches))
	for name, seeds := range matches {
		buildSet[name] = full[name]
		triggers[name] = sortedSpecNames(seeds)
	}
	return buildSet, triggers
}
