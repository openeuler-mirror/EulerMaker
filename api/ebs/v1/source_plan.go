package v1

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
)

// SourcePlan is the fixed execution input carried by Job payload.source_plan.
// It includes main; unlike SourceManifest, it contains no moving references.
type SourcePlan struct {
	Version         int                `json:"version"`
	ManifestPresent bool               `json:"manifest_present"`
	Sources         []SourcePlanSource `json:"sources"`
	Exports         []SourceExport     `json:"exports,omitempty"`
}

type SourcePlanSource struct {
	Name      string `json:"name"`
	OriginURL string `json:"origin_url"`
	CloneURL  string `json:"clone_url"`
	CommitID  string `json:"commit_id"`
}

// Validate checks fixed source inputs and reuses the manifest's export restrictions.
// Repository availability and checkout contents are checked by the consumers, not admission.
func (p *SourcePlan) Validate() error {
	if p == nil || len(p.Sources) == 0 || len(p.Sources) > SourceMaxCount+1 {
		return fmt.Errorf("source plan requires main and at most %d associated sources", SourceMaxCount)
	}
	manifest := SourceManifest{Version: p.Version, Present: p.ManifestPresent, Exports: p.Exports}
	mainFound := false
	for i, source := range p.Sources {
		if !validSourceURL(source.OriginURL) || !validSourceCloneURL(source.CloneURL) || !ValidSourceCommit(source.CommitID) {
			return fmt.Errorf("sources[%d]: valid origin_url, Git Server clone_url and full commit_id required", i)
		}
		if source.Name == "main" {
			if mainFound {
				return fmt.Errorf("duplicate main source")
			}
			mainFound = true
			continue
		}
		manifest.Sources = append(manifest.Sources, SourceRepository{
			Name: source.Name, URL: source.OriginURL, CommitID: source.CommitID,
		})
	}
	if !mainFound {
		return fmt.Errorf("main source required")
	}
	return manifest.Validate()
}

func validSourceCloneURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, "git-server:///git/") || u.Host != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "#?\\ \t\r\n") {
		return false
	}
	return strings.HasPrefix(u.Path, "/git/") && strings.IndexFunc(u.Path, unicode.IsControl) < 0 &&
		validSourcePath(strings.TrimPrefix(u.Path, "/"))
}
