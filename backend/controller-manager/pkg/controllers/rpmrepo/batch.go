package rpmrepo

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"

	ebsv1 "ebs-api/ebs/v1"
)

// candidate is one succeeded Job eligible for materialization; its manifest is checked by Artifact Manager.
type candidate struct {
	job      *ebsv1.Job
	specName string
}

// selectBatch sorts only the eligible references, leaving the Job list untouched.
func selectBatch(candidates []candidate, maxJobs int) []ebsv1.RepositoryInput {
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i].job, candidates[j].job
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.UID < b.UID
	})
	capacity := min(len(candidates), maxJobs)
	seen := make(map[string]struct{}, capacity)
	inputs := make([]ebsv1.RepositoryInput, 0, capacity)
	for _, item := range candidates {
		if _, exists := seen[item.specName]; exists {
			continue
		}
		seen[item.specName] = struct{}{}
		inputs = append(inputs, ebsv1.RepositoryInput{JobName: item.job.Name, SpecName: item.specName})
		if len(inputs) == maxJobs {
			break
		}
	}
	return inputs
}

// repositoryUID reproduces the Artifact Manager identity: SHA-256 over length prefixed project, build name and
// base repository UID followed by the length prefixed Job names in ascending order.
func repositoryUID(project, buildName, baseRepositoryUID string, sortedManifests []ManifestReference) (string, error) {
	if project == "" || buildName == "" {
		return "", fmt.Errorf("repository UID requires project and build name")
	}
	if len(sortedManifests) == 0 {
		return "", fmt.Errorf("repository UID requires at least one input")
	}
	hash := sha256.New()
	writeLengthPrefixed := func(value string) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		hash.Write(length[:])
		hash.Write([]byte(value))
	}
	writeLengthPrefixed(project)
	writeLengthPrefixed(buildName)
	writeLengthPrefixed(baseRepositoryUID)
	for _, item := range sortedManifests {
		writeLengthPrefixed(item.JobName)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// repositoryRequests sorts the manifest references once for both the UID and the wire request.
// The checkpoint itself retains selection order.
func repositoryRequests(inputs []ebsv1.RepositoryInput) []ManifestReference {
	manifests := make([]ManifestReference, len(inputs))
	for i, item := range inputs {
		manifests[i].JobName = item.JobName
	}
	sort.Slice(manifests, func(i, j int) bool { return manifests[i].JobName < manifests[j].JobName })
	return manifests
}

// unionSortedNames merges the already published source Job names with the promoted batch.
func unionSortedNames(existing []string, batch []ebsv1.RepositoryInput) []string {
	seen := make(map[string]struct{}, len(existing)+len(batch))
	result := make([]string, 0, len(existing)+len(batch))
	for _, value := range existing {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	for _, item := range batch {
		if item.JobName == "" {
			continue
		}
		if _, exists := seen[item.JobName]; exists {
			continue
		}
		seen[item.JobName] = struct{}{}
		result = append(result, item.JobName)
	}
	sort.Strings(result)
	return result
}

func unionSortedStrings(existing []string, value string) []string {
	set := make(map[string]struct{}, len(existing)+1)
	for _, uid := range existing {
		if uid != "" {
			set[uid] = struct{}{}
		}
	}
	if value != "" {
		set[value] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for uid := range set {
		result = append(result, uid)
	}
	sort.Strings(result)
	return result
}
