package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	if !ebsv1.ValidSourceCommit(commitID) {
		return "", false, manifestError(gitserver.ErrorValidation, "invalid commit")
	}
	tree, err := client.ExecCommand(ctx, originURL, "git-ls-tree -l -z "+commitID+" -- "+ebsv1.SourceManifestFilename)
	if err != nil {
		return "", false, manifestReadError(err)
	}
	if tree == "" {
		return "", false, nil
	}
	entry := strings.SplitN(strings.TrimSuffix(tree, "\x00"), "\t", 2)
	if len(entry) != 2 || entry[1] != ebsv1.SourceManifestFilename || !strings.HasSuffix(tree, "\x00") {
		return "", false, manifestError(gitserver.ErrorTemporary, "invalid tree response")
	}
	fields := strings.Fields(entry[0])
	if len(fields) != 4 {
		return "", false, manifestError(gitserver.ErrorTemporary, "invalid tree metadata")
	}
	if (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return "", false, manifestError(gitserver.ErrorValidation, "manifest must be a regular blob")
	}
	size, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || size < 0 {
		return "", false, manifestError(gitserver.ErrorTemporary, "invalid blob size")
	}
	if size > ebsv1.SourceManifestMaxBytes {
		return "", false, manifestError(gitserver.ErrorValidation, "manifest exceeds size limit")
	}
	body, err := client.ExecCommand(ctx, originURL, "git-show "+commitID+":"+ebsv1.SourceManifestFilename)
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
	status := *task.status.DeepCopy()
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
		// Reuse sync/resolve, but never inherit the main package default ref.
		sourceTask := resolveTask{
			index: task.index,
			repo: ebsv1.PackageRepo{
				Name:     source.Name,
				URL:      source.URL,
				Ref:      source.Ref,
				CommitID: source.CommitID,
			},
		}
		resolved := c.resolveOne(ctx, git, sourceTask, baseline)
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
		status.Sources[name] = ebsv1.SourceStatus{OriginURL: origin, Error: failure}
	}
	return status
}
