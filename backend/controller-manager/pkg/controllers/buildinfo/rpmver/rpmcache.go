package rpmver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/klauspost/compress/zstd"

	ebsv1 "ebs-api/ebs/v1"
)

// ProvideEntry is one providesInfo leaf: the capability version (empty for an unversioned Provides) and the spec that
// produces it.
type ProvideEntry struct {
	Version  string
	SpecName string
}

// RpmMeta is one parsed RPM entry.
type RpmMeta struct {
	Name     string
	Version  string // epoch:version-release, version-constraint compare input
	SpecName string // derived from sourcerpm; rpm name fallback
	Provides map[string]string
	Requires map[string]ebsv1.VersionConstraint
}

// RpmMetaSource is the parse product of a single repository URL; sources are never merged so per-layer short-circuit
// query semantics are preserved.
type RpmMetaSource struct {
	URL          string
	RpmByName    map[string]RpmMeta
	ProvidesInfo map[string]map[string]ProvideEntry
}

// RpmMetaSources is one BuildInfo's layered cache: the RpmRepo layer plus the BootstrapRepo layers in declaration
// order.
type RpmMetaSources struct {
	RepoLayer      *RpmMetaSource
	BootstrapLayer []*RpmMetaSource
}

// maxMetadataBytes bounds one repository metadata response body and its decompressed size. primary.xml of large
// distributions can legitimately reach hundreds of MiB, so the cap is generous — its purpose is to stop an oversized or
// hostile payload (e.g. a gzip bomb) from ballooning controller memory under concurrent reconcile rounds, not to police
// normal repositories. The HTTP client timeout bounds time only, never size.
const maxMetadataBytes = 512 << 20

// Fetcher downloads a URL and returns the response body.
type Fetcher func(ctx context.Context, url string) ([]byte, error)

// HTTPStatusError preserves the response code so callers can distinguish a rejected repository request from an
// unavailable repository.
type HTTPStatusError struct {
	URL        string
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("GET %s: status %d", e.URL, e.StatusCode)
}

// HTTPFetcher returns a Fetcher backed by an *http.Client.
func HTTPFetcher(client *http.Client) Fetcher {
	return func(ctx context.Context, url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		// Some mirror WAFs reject Go's default User-Agent. Identify this client explicitly for both repomd.xml and primary
		// metadata downloads.
		req.Header.Set("User-Agent", "eulermaker-controller-manager/1.0")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, &HTTPStatusError{URL: url, StatusCode: resp.StatusCode}
		}
		return readLimited(resp.Body, url)
	}
}

// readLimited reads r fully but refuses bodies larger than maxMetadataBytes.
func readLimited(r io.Reader, what string) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxMetadataBytes {
		return nil, fmt.Errorf("%s: body exceeds %d bytes", what, maxMetadataBytes)
	}
	return body, nil
}

// FailureKind distinguishes download, parse, and configuration failures.
type FailureKind string

const (
	FailureDownload FailureKind = "Download"
	FailureParse    FailureKind = "Parse"
	FailureConfig   FailureKind = "Config"
)

// SourceError is a repository metadata load failure with its kind and URL.
type SourceError struct {
	Kind FailureKind
	URL  string
	Err  error
}

func (e *SourceError) Error() string {
	return fmt.Sprintf("rpm meta source %s (%s): %v", e.URL, e.Kind, e.Err)
}

func (e *SourceError) Unwrap() error { return e.Err }

// ParseRepoSource builds the full project repository indexes.
func ParseRepoSource(ctx context.Context, fetch Fetcher, baseURL, arch string) (*RpmMetaSource, error) {
	return parseRepoSource(ctx, fetch, baseURL, arch, false)
}

func parseRepoSource(ctx context.Context, fetch Fetcher, baseURL, arch string, bootstrap bool) (*RpmMetaSource, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, &SourceError{Kind: FailureConfig, URL: baseURL, Err: err}
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &SourceError{
			Kind: FailureConfig,
			URL:  baseURL,
			Err:  fmt.Errorf("repository URL must be an absolute HTTP URL"),
		}
	}
	base := strings.TrimSuffix(baseURL, "/")
	repomdURL := base + "/repodata/repomd.xml"
	body, err := fetch(ctx, repomdURL)
	if err != nil {
		return nil, &SourceError{Kind: FailureDownload, URL: repomdURL, Err: err}
	}
	var md repomdXML
	if err := xml.Unmarshal(body, &md); err != nil {
		return nil, &SourceError{Kind: FailureParse, URL: repomdURL, Err: err}
	}
	href := ""
	for _, d := range md.Data {
		if d.Type == "primary" {
			href = d.Location.Href
			break
		}
	}
	if href == "" {
		return nil, &SourceError{
			Kind: FailureParse,
			URL:  repomdURL,
			Err:  fmt.Errorf("repomd has no primary data record"),
		}
	}
	primaryURL := base + "/" + href
	body, err = fetch(ctx, primaryURL)
	if err != nil {
		return nil, &SourceError{Kind: FailureDownload, URL: primaryURL, Err: err}
	}
	switch {
	case strings.HasSuffix(href, ".gz"):
		body, err = gunzip(body)
	case strings.HasSuffix(href, ".zst"):
		body, err = unzstd(body)
	}
	if err != nil {
		return nil, &SourceError{Kind: FailureParse, URL: primaryURL, Err: err}
	}
	var meta primaryXML
	if err := xml.Unmarshal(body, &meta); err != nil {
		return nil, &SourceError{Kind: FailureParse, URL: primaryURL, Err: err}
	}
	return indexPackages(base, arch, meta.Packages, bootstrap), nil
}

func indexPackages(base, arch string, packages []packageXML, bootstrap bool) *RpmMetaSource {
	// Pick winners before allocating dependency maps. Target arch beats noarch;
	// within one arch, ties and comparison errors keep the first entry.
	type candidate struct {
		pkg     *packageXML
		version string
	}
	selected := make(map[string]candidate)
	for i := range packages {
		p := &packages[i]
		if p.Arch != arch && p.Arch != "noarch" {
			continue
		}
		version := joinVersion(p.Version.Epoch, p.Version.Ver, p.Version.Rel)
		if old, ok := selected[p.Name]; ok {
			if old.pkg.Arch == p.Arch {
				if better, err := VRCompare(version, OpGT, old.version); err != nil || !better {
					continue
				}
			} else if old.pkg.Arch == arch {
				continue
			}
		}
		selected[p.Name] = candidate{p, version}
	}

	src := &RpmMetaSource{
		URL:          base,
		RpmByName:    make(map[string]RpmMeta, len(selected)),
		ProvidesInfo: make(map[string]map[string]ProvideEntry, len(selected)),
	}
	for name, item := range selected {
		format := &item.pkg.Format
		rpm := RpmMeta{
			Name:     name,
			Version:  item.version,
			SpecName: specNameFromSourceRpm(format.SourceRpm, name),
		}
		// Only the project repository supplies reverse build expansion and install edges.
		if !bootstrap {
			rpm.Provides = make(map[string]string, len(format.Provides)+len(format.Files))
			rpm.Requires = make(map[string]ebsv1.VersionConstraint, len(format.Requires))
			for _, e := range format.Requires {
				rpm.Requires[e.Name] = flagsToVersionConstraint(e.Flags, joinVersion(e.Epoch, e.Ver, e.Rel))
			}
		}
		addProvide := func(capability, version string) {
			if !bootstrap {
				rpm.Provides[capability] = version
			}
			bucket := src.ProvidesInfo[capability]
			if bucket == nil {
				bucket = map[string]ProvideEntry{}
				src.ProvidesInfo[capability] = bucket
			}
			bucket[name] = ProvideEntry{Version: version, SpecName: rpm.SpecName}
		}
		for _, e := range format.Provides {
			addProvide(e.Name, joinVersion(e.Epoch, e.Ver, e.Rel))
		}
		// File entries override explicit provides for the same path.
		for _, path := range format.Files {
			if path != "" {
				addProvide(path, rpm.Version)
			}
		}
		src.RpmByName[name] = rpm
	}
	return src
}

// EnsureRepoLayer refreshes the RpmRepo layer:
// an empty contentURL is a normal empty state (nil layer, no failure count); an unchanged URL reuses the cache without
// downloading; only a changed URL re-downloads and overwrites.
func (s *RpmMetaSources) EnsureRepoLayer(ctx context.Context, fetch Fetcher, contentURL, arch string) error {
	if contentURL == "" {
		s.RepoLayer = nil
		return nil
	}
	if s.RepoLayer != nil && s.RepoLayer.URL == strings.TrimSuffix(contentURL, "/") {
		return nil
	}
	src, err := ParseRepoSource(ctx, fetch, contentURL, arch)
	if err != nil {
		return err
	}
	s.RepoLayer = src
	return nil
}

// EnsureBootstrapLayers lazily parses the bootstrap repositories once, in declaration order, and reuses them for the
// BuildInfo lifetime.
func (s *RpmMetaSources) EnsureBootstrapLayers(ctx context.Context, fetch Fetcher, urls []string, arch string) error {
	if s.BootstrapLayer != nil {
		return nil
	}
	layers := make([]*RpmMetaSource, 0, len(urls))
	for _, u := range urls {
		src, err := parseRepoSource(ctx, fetch, u, arch, true)
		if err != nil {
			return err
		}
		layers = append(layers, src)
	}
	s.BootstrapLayer = layers
	return nil
}

// Visit layers in repository priority order without building a slice for every dependency.
func (s *RpmMetaSources) layers(yield func(*RpmMetaSource) bool) {
	if s.RepoLayer != nil && !yield(s.RepoLayer) {
		return
	}
	for _, src := range s.BootstrapLayer {
		if !yield(src) {
			return
		}
	}
}

// specNameFromSourceRpm derives the producing spec name by stripping the
// -<version>-<release>.src.rpm suffix; missing or anomalous input falls back
// to the RPM name.
func specNameFromSourceRpm(sourceRpm, rpmName string) string {
	s := strings.TrimSuffix(sourceRpm, ".src.rpm")
	if s == sourceRpm {
		return rpmName
	}
	i := strings.LastIndex(s, "-")
	if i <= 0 {
		return rpmName
	}
	j := strings.LastIndex(s[:i], "-")
	if j <= 0 {
		return rpmName
	}
	return s[:j]
}

// joinVersion concatenates epoch:version-release. An empty ver yields "" (valid for unversioned Provides, invalid for
// RPM package versions); a missing epoch defaults to 0.
func joinVersion(epoch, ver, rel string) string {
	if ver == "" {
		return ""
	}
	if epoch == "" {
		epoch = "0"
	}
	if rel == "" {
		return epoch + ":" + ver
	}
	return epoch + ":" + ver + "-" + rel
}

// flagsToVersionConstraint maps XML requires entry flags to a VersionConstraint; an empty version or unknown flag means no
// version constraint.
func flagsToVersionConstraint(flags, version string) ebsv1.VersionConstraint {
	if version == "" {
		return ebsv1.VersionConstraint{}
	}
	switch flags {
	case OpGT:
		return ebsv1.VersionConstraint{GT: version}
	case OpGE:
		return ebsv1.VersionConstraint{GE: version}
	case OpEQ:
		return ebsv1.VersionConstraint{EQ: version}
	case OpLE:
		return ebsv1.VersionConstraint{LE: version}
	case OpLT:
		return ebsv1.VersionConstraint{LT: version}
	default:
		return ebsv1.VersionConstraint{}
	}
}

func gunzip(body []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	// The decompressed stream is capped too: a small compressed payload can expand far beyond maxMetadataBytes (gzip
	// bomb).
	return readLimited(r, "decompressed metadata")
}

func unzstd(body []byte) ([]byte, error) {
	r, err := zstd.NewReader(bytes.NewReader(body),
		zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxMetadataBytes))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return readLimited(r, "decompressed metadata")
}

type repomdXML struct {
	Data []struct {
		Type     string `xml:"type,attr"`
		Location struct {
			Href string `xml:"href,attr"`
		} `xml:"location"`
	} `xml:"data"`
}

type primaryXML struct {
	Packages []packageXML `xml:"package"`
}

type packageXML struct {
	Name    string `xml:"name"`
	Arch    string `xml:"arch"`
	Version struct {
		Epoch string `xml:"epoch,attr"`
		Ver   string `xml:"ver,attr"`
		Rel   string `xml:"rel,attr"`
	} `xml:"version"`
	Format struct {
		SourceRpm string        `xml:"sourcerpm"`
		Provides  []rpmEntryXML `xml:"provides>entry"`
		Requires  []rpmEntryXML `xml:"requires>entry"`
		Files     []string      `xml:"file"`
	} `xml:"format"`
}

type rpmEntryXML struct {
	Name  string `xml:"name,attr"`
	Flags string `xml:"flags,attr"`
	Epoch string `xml:"epoch,attr"`
	Ver   string `xml:"ver,attr"`
	Rel   string `xml:"rel,attr"`
}
