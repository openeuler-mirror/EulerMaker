package job

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	ebsv1 "ebs-api/ebs/v1"
)

type historyQueryKey struct{}

// WithStartTimeOrder binds the sorted list to the project and query excluding continue.
func WithStartTimeOrder(ctx context.Context, project, query string) context.Context {
	return context.WithValue(ctx, historyQueryKey{}, project+"\x00"+query)
}

type historyKey struct {
	start time.Time
	name  string
}

func jobHistoryKey(job *ebsv1.Job) historyKey {
	start := job.Status.StartTime
	if start.IsZero() {
		start = job.CreationTimestamp
	}
	return historyKey{start.Time, job.Name}
}

func (k historyKey) compare(other historyKey) int {
	if order := other.start.Compare(k.start); order != 0 {
		return order
	}
	return strings.Compare(k.name, other.name)
}

func (k historyKey) token(revision, query string) string {
	cursor := revision + "\n" + k.start.UTC().Format(time.RFC3339Nano) + "\n" + k.name
	checksum := sha256.Sum256([]byte(query + "\x00" + cursor))
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%s\n%x", cursor, checksum)))
}

func parseHistoryToken(token, query string) (string, historyKey, error) {
	invalid := apierrors.NewBadRequest("invalid or mismatched Job history continue token")
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", historyKey{}, invalid
	}
	parts := strings.SplitN(string(raw), "\n", 4)
	if len(parts) != 4 || parts[2] == "" {
		return "", historyKey{}, invalid
	}
	revision, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || revision <= 0 {
		return "", historyKey{}, invalid
	}
	start, err := time.Parse(time.RFC3339Nano, parts[1])
	key := historyKey{start, parts[2]}
	if err != nil || key.token(parts[0], query) != token {
		return "", historyKey{}, invalid
	}
	return parts[0], key, nil
}

func (s *Lifecycle) List(ctx context.Context, options *internalversion.ListOptions) (runtime.Object, error) {
	query, sorted := ctx.Value(historyQueryKey{}).(string)
	if !sorted {
		return s.Store.List(ctx, options)
	}
	if options.Limit < 1 || options.Limit > 100 {
		return nil, apierrors.NewBadRequest("sorted Job lists require a limit from 1 to 100")
	}
	if options.ResourceVersion != "" || options.ResourceVersionMatch != "" {
		return nil, apierrors.NewBadRequest("sorted Job lists use continue instead of an explicit resource version")
	}

	scan := *options
	scan.Limit = 100
	scan.Continue = ""
	var after historyKey
	if options.Continue != "" {
		var err error
		scan.ResourceVersion, after, err = parseHistoryToken(options.Continue, query)
		if err != nil {
			return nil, err
		}
		scan.ResourceVersionMatch = metav1.ResourceVersionMatchExact
	}

	// etcd orders by storage key. Keep only the best page across batches at one revision.
	limit := int(options.Limit)
	result := &ebsv1.JobList{Items: make([]ebsv1.Job, 0, limit+int(scan.Limit))}
	var count int64
	for {
		obj, err := s.Store.List(ctx, &scan)
		if err != nil {
			return nil, err
		}
		batch := obj.(*ebsv1.JobList)
		result.ResourceVersion = batch.ResourceVersion
		for i := range batch.Items {
			if after.name != "" && jobHistoryKey(&batch.Items[i]).compare(after) <= 0 {
				continue
			}
			count++
			result.Items = append(result.Items, batch.Items[i])
		}
		sort.Slice(result.Items, func(i, j int) bool {
			return jobHistoryKey(&result.Items[i]).compare(jobHistoryKey(&result.Items[j])) < 0
		})
		if len(result.Items) > limit {
			clear(result.Items[limit:])
			result.Items = result.Items[:limit]
		}
		if batch.Continue == "" {
			break
		}
		// Native etcd continuation already carries the revision.
		scan.Continue = batch.Continue
		scan.ResourceVersion, scan.ResourceVersionMatch = "", ""
	}
	remaining := count - int64(len(result.Items))
	result.RemainingItemCount = &remaining
	if remaining > 0 {
		result.Continue = jobHistoryKey(&result.Items[limit-1]).token(result.ResourceVersion, query)
	}
	return result, nil
}
