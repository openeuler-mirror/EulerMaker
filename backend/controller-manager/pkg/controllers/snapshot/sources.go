package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"time"

	"controller-manager/pkg/clients/gitserver"
	ebsv1 "ebs-api/ebs/v1"
	"gopkg.in/yaml.v3"
)

// readSourceManifest returns absent only after a successful tree lookup proves it.
// The fixed commit and literal filename never come from executable shell input.
func readSourceManifest(ctx context.Context, client gitserver.GitServerClient, originURL, commitID string) (string, bool, error) {
	return readSourceFile(ctx, client, originURL, commitID, ebsv1.SourceManifestFilename, ebsv1.SourceManifestMaxBytes)
}

func readSourceFile(ctx context.Context, client gitserver.GitServerClient, originURL, commitID, path string, maxBytes int) (string, bool, error) {
	if !ebsv1.ValidSourceCommit(commitID) {
		return "", false, manifestError(gitserver.ErrorValidation, "invalid commit")
	}
	tree, err := client.ExecCommand(ctx, originURL, "git-ls-tree -l -z "+commitID+" -- "+path)
	if err != nil {
		return "", false, manifestReadError(err)
	}
	if tree == "" {
		return "", false, nil
	}
	entry := strings.SplitN(strings.TrimSuffix(tree, "\x00"), "\t", 2)
	if len(entry) != 2 || entry[1] != path || !strings.HasSuffix(tree, "\x00") {
		return "", false, manifestError(gitserver.ErrorTemporary, "invalid tree response")
	}
	fields := strings.Fields(entry[0])
	if len(fields) != 4 {
		return "", false, manifestError(gitserver.ErrorTemporary, "invalid tree metadata")
	}
	if (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return "", false, manifestError(gitserver.ErrorValidation, "source file must be a regular blob")
	}
	size, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || size < 0 {
		return "", false, manifestError(gitserver.ErrorTemporary, "invalid blob size")
	}
	if size > int64(maxBytes) {
		return "", false, manifestError(gitserver.ErrorValidation, "source file exceeds size limit")
	}
	body, err := client.ExecCommand(ctx, originURL, "git-show "+commitID+":"+path)
	if err != nil {
		return "", false, manifestReadError(err)
	}
	if int64(len(body)) != size {
		return "", false, manifestError(gitserver.ErrorTemporary, "incomplete blob response")
	}
	return body, true, nil
}

func manifestReadError(err error) error {
	if errors.Is(err, gitserver.ErrCommandOutput) {
		return manifestError(gitserver.ErrorValidation, "manifest read rejected or output truncated")
	}
	return err
}

func manifestError(kind gitserver.ErrorKind, message string) error {
	return &gitserver.Error{Operation: "manifest", Kind: kind, Err: errors.New(message)}
}

func parseSourceManifest(body string) (*ebsv1.SourceManifest, error) {
	if len(body) > ebsv1.SourceManifestMaxBytes {
		return nil, fmt.Errorf("source manifest exceeds size limit")
	}
	var tree yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(body))
	if err := decoder.Decode(&tree); err != nil {
		return nil, fmt.Errorf("invalid YAML manifest")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("manifest must contain one document")
	}
	var version *yaml.Node
	if len(tree.Content) == 1 && tree.Content[0].Kind == yaml.MappingNode {
		fields := tree.Content[0].Content
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i].Value == "version" {
				version = fields[i+1]
			}
		}
	}
	var check func(*yaml.Node) bool
	check = func(n *yaml.Node) bool {
		if n.Kind == yaml.AliasNode || n.Anchor != "" || n.Tag == "!!merge" {
			return false
		}
		if n.Kind == yaml.ScalarNode && ((n == version && n.Tag != "!!int") || (n != version && n.Tag != "!!str")) {
			return false
		}
		for _, child := range n.Content {
			if !check(child) {
				return false
			}
		}
		return true
	}
	if !check(&tree) {
		return nil, fmt.Errorf("invalid YAML scalar types, anchors or aliases")
	}
	manifest := &ebsv1.SourceManifest{Present: true}
	decoder = yaml.NewDecoder(strings.NewReader(body))
	decoder.KnownFields(true)
	if err := decoder.Decode(manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest fields or types")
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	manifest.Normalize()
	return manifest, nil
}

// Each successful step is persisted before a later step can consume it.
func (c *Controller) resolveSources(ctx context.Context, git gitserver.GitServerClient, task resolveTask, baseline time.Time) resolveResult {
	status := task.status
	status.Sources = maps.Clone(status.Sources)
	status.Error = nil
	result := resolveResult{index: task.index, repo: task.repo, state: stateProgress, status: status}
	if status.SourceManifest == nil {
		body, present, err := readSourceManifest(ctx, git, task.repo.URL, status.CommitID)
		if err != nil {
			return c.sourceFailure(ctx, task, status, "", "manifest", err)
		}
		manifest := &ebsv1.SourceManifest{Version: 1}
		if present {
			manifest, err = parseSourceManifest(body)
			if err != nil {
				failure := skippedResult(task.index, task.repo, ebsv1.PackageRepoValidationFailed, "manifest: "+err.Error())
				failure.status = withSourceFailure(status, "", "", failure.status.Error)
				return failure
			}
		}
		result.status.SourceManifest = manifest
		return result
	}
	for _, source := range status.SourceManifest.Sources {
		if status.Sources[source.Name].CommitID != "" {
			continue
		}
		value := status.Sources[source.Name].RefValue
		if from := source.RefFrom; from != nil {
			origin, commit := task.repo.URL, status.CommitID
			if from.Source != "main" {
				dependency := status.Sources[from.Source]
				if dependency.CommitID == "" {
					continue
				}
				origin, commit = dependency.OriginURL, dependency.CommitID
			}
			if value == "" {
				selected, err := readManifestSource(ctx, git, origin, commit, source)
				value = selected
				if err != nil {
					failed := c.sourceFailure(ctx, task, status, source.Name, "refFrom", err)
					entry := failed.status.Sources[source.Name]
					entry.OriginURL = source.URL
					failed.status.Sources[source.Name] = entry
					return failed
				}
				if result.status.Sources == nil {
					result.status.Sources = make(map[string]ebsv1.SourceStatus)
				}
				result.status.Sources[source.Name] = ebsv1.SourceStatus{OriginURL: source.URL, RefValue: value}
				return result
			}
		}
		// The effective main ref comes from immutable Snapshot inputs, never live Project state.
		ref := source.Ref
		if ref == "" && source.CommitID == "" && source.RefFrom == nil {
			if !strings.HasPrefix(task.repo.Ref, "refs/heads/") || !ebsv1.ValidSourceRef(task.repo.Ref) {
				failed := skippedResult(task.index, task.repo, ebsv1.PackageRepoValidationFailed,
					"associated source without a selector requires a main branch ref")
				failed.status = withSourceFailure(status, source.Name, source.URL, failed.status.Error)
				return failed
			}
			ref = task.repo.Ref
		}
		sourceTask := resolveTask{
			index: task.index,
			repo: ebsv1.PackageRepo{
				Name:     source.Name,
				URL:      source.URL,
				Ref:      ref,
				CommitID: source.CommitID,
			},
		}
		resolved := c.resolveRepository(ctx, git, sourceTask, baseline, value)
		if resolved.state != stateResolved {
			resolved.index, resolved.repo = task.index, task.repo
			resolved.status = withSourceFailure(status, source.Name, source.URL, resolved.status.Error)
			return resolved
		}
		if result.status.Sources == nil {
			result.status.Sources = make(map[string]ebsv1.SourceStatus)
		}
		result.status.Sources[source.Name] = ebsv1.SourceStatus{
			OriginURL: source.URL,
			RefValue:  value,
			CommitID:  resolved.status.CommitID,
			CloneURL:  resolved.status.CloneURL,
		}
		return result
	}
	result.state = stateResolved
	return result
}

func (c *Controller) sourceFailure(ctx context.Context, task resolveTask, status ebsv1.PackageRepoStatus, source, operation string, err error) resolveResult {
	result := c.requestFailure(ctx, task, operation, err)
	result.status = withSourceFailure(status, source, "", result.status.Error)
	if result.status.Error != nil && source == "" {
		result.status.Error.Message = operation + ": " + result.status.Error.Message
	}
	return result
}

func withSourceFailure(status ebsv1.PackageRepoStatus, name, origin string, failure *ebsv1.PackageRepoError) ebsv1.PackageRepoStatus {
	status.Error = failure
	if name != "" {
		if failure != nil {
			copy := *failure
			copy.Message = "source " + name + ": " + copy.Message
			status.Error = &copy
		}
		if status.Sources == nil {
			status.Sources = make(map[string]ebsv1.SourceStatus)
		}
		status.Sources[name] = ebsv1.SourceStatus{OriginURL: origin, RefValue: status.Sources[name].RefValue, Error: failure}
	}
	return status
}

// Resolve both namespaces for a bare name, including annotated tags; ambiguity is an error.
func resolveSourceValue(ctx context.Context, git gitserver.GitServerClient, origin, value string) (string, error) {
	if ebsv1.ValidSourceCommit(value) {
		return git.ResolveCommitID(ctx, origin, value)
	}
	if strings.HasPrefix(value, "refs/") {
		return git.ResolveFullRef(ctx, origin, value)
	}
	var commit string
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		resolved, err := git.ResolveFullRef(ctx, origin, prefix+value)
		if err != nil {
			kind, _ := gitErrorKind(err)
			if kind == gitserver.ErrorNotFound {
				continue
			}
			return "", err
		}
		if commit != "" {
			return "", manifestError(gitserver.ErrorValidation, "ambiguous refFrom branch/tag name")
		}
		commit = resolved
	}
	if commit == "" {
		return "", manifestError(gitserver.ErrorNotFound, "refFrom reference not found")
	}
	return commit, nil
}

// Only confirmed manifest absence enables the transitional fixed-path SOURCE fallback.
// A present manifest is authoritative, including when its selected source is invalid.
func readManifestSource(ctx context.Context, git gitserver.GitServerClient, origin, commit string, source ebsv1.SourceRepository) (string, error) {
	body, present, err := readSourceManifest(ctx, git, origin, commit)
	if err != nil {
		return "", err
	}
	if !present {
		body, present, err = readSourceFile(ctx, git, origin, commit, "SOURCE", ebsv1.SourceRefMaxBytes)
		if err != nil {
			return "", err
		}
		value := strings.TrimSpace(body)
		if !present || !ebsv1.ValidSourceRefValue(value) {
			return "", manifestError(gitserver.ErrorValidation, "legacy SOURCE is missing or invalid")
		}
		return value, nil
	}
	manifest, err := parseSourceManifest(body)
	if err != nil {
		return "", manifestError(gitserver.ErrorValidation, "invalid referenced source manifest")
	}
	for _, selected := range manifest.Sources {
		if selected.Name != source.RefFrom.ManifestSource {
			continue
		}
		if selected.RefFrom != nil {
			return "", manifestError(gitserver.ErrorValidation, "nested manifestSource reference is unsupported")
		}
		expected, expectedErr := gitserver.RepositoryKey(source.URL)
		actual, actualErr := gitserver.RepositoryKey(selected.URL)
		if expectedErr != nil || actualErr != nil || expected != actual {
			return "", manifestError(gitserver.ErrorValidation, "manifestSource repository does not match")
		}
		if selected.CommitID != "" {
			return selected.CommitID, nil
		}
		if !ebsv1.ValidSourceRefValue(selected.Ref) {
			return "", manifestError(gitserver.ErrorValidation, "manifestSource ref is invalid or too long")
		}
		return selected.Ref, nil
	}
	return "", manifestError(gitserver.ErrorValidation, "manifestSource was not found")
}
