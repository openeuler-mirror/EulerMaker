package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	apiPrefix           = "/apis/ebs/v1"
	requestTimeout      = 30 * time.Second
	runnerStatusTimeout = 10 * time.Second
)

type Client struct {
	baseURL    *url.URL
	httpClient *http.Client
	tokens     TokenSource
}

func NewClient(gateway string, tokens TokenSource, httpClient *http.Client) (*Client, error) {
	baseURL, err := parseGatewayURL(gateway)
	if err != nil {
		return nil, err
	}
	if tokens == nil {
		return nil, fmt.Errorf("token source is required")
	}
	if httpClient == nil {
		return nil, fmt.Errorf("http client is required")
	}
	return &Client{baseURL: baseURL, httpClient: httpClient, tokens: tokens}, nil
}

func (c *Client) GetRunner(ctx context.Context, name string) (*RunnerResource, error) {
	var runner RunnerResource
	if err := c.doJSON(ctx, http.MethodGet, apiPrefix+"/runners/"+url.PathEscape(name), nil, &runner); err != nil {
		return nil, err
	}
	return &runner, nil
}

func (c *Client) CreateRunner(ctx context.Context, runner RunnerResource) error {
	body := map[string]any{
		"apiVersion": runner.APIVersion,
		"kind":       runner.Kind,
		"metadata": map[string]any{
			"name":   runner.Metadata.Name,
			"labels": runner.Metadata.Labels,
		},
		"spec": map[string]any{
			"instanceID": runner.Spec.InstanceID,
			"type":       runner.Spec.Type,
			"arch":       runner.Spec.Arch,
		},
	}
	if len(runner.Spec.Taints) > 0 {
		body["spec"].(map[string]any)["taints"] = runner.Spec.Taints
	}
	return c.doJSON(ctx, http.MethodPost, apiPrefix+"/runners", body, nil)
}

func (c *Client) UpdateRunner(ctx context.Context, runner RunnerResource) error {
	path := apiPrefix + "/runners/" + url.PathEscape(runner.Metadata.Name)
	labels := map[string]any{
		"ebs.io/runner-type": runner.Spec.Type,
		"ebs.io/runner-arch": runner.Spec.Arch,
	}
	body := map[string]any{
		"metadata": map[string]any{
			"name":   runner.Metadata.Name,
			"labels": labels,
		},
		"spec": map[string]any{
			"instanceID": runner.Spec.InstanceID,
			"type":       runner.Spec.Type,
			"arch":       runner.Spec.Arch,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, path, body, nil)
}

func (c *Client) PatchRunnerStatus(ctx context.Context, name string, status RunnerStatus) error {
	ctx, cancel := context.WithTimeout(ctx, runnerStatusTimeout)
	defer cancel()

	current, err := c.GetRunner(ctx, name)
	if err != nil {
		return err
	}
	if current.Metadata.ResourceVersion == "" {
		return fmt.Errorf("Runner %s has no resourceVersion", name)
	}
	// Heartbeats and shutdown reports must not undo administrative eviction.
	if current.Status.Phase == "Evicted" {
		status.Phase = "Evicted"
	}
	body := map[string]any{
		"metadata": map[string]string{"resourceVersion": current.Metadata.ResourceVersion},
		"status":   status,
	}
	path := apiPrefix + "/runners/" + url.PathEscape(name) + "/status"
	return c.doJSON(ctx, http.MethodPatch, path, body, nil)
}

func (c *Client) GetJob(ctx context.Context, project, name string) (*JobResource, error) {
	var job JobResource
	err := c.doJSON(ctx, http.MethodGet, apiPrefix+"/projects/"+url.PathEscape(project)+"/jobs/"+url.PathEscape(name), nil, &job)
	return &job, err
}

func (c *Client) GetScript(ctx context.Context, name string) (*ScriptResource, error) {
	var script ScriptResource
	if err := c.doJSON(ctx, http.MethodGet, apiPrefix+"/scripts/"+url.PathEscape(name), nil, &script); err != nil {
		return nil, err
	}
	return &script, nil
}

func (c *Client) GetServiceEndpoints(ctx context.Context) (ServiceEndpoints, error) {
	var endpoints ServiceEndpoints
	err := c.doJSON(ctx, http.MethodGet, apiPrefix+"/service-endpoints", nil, &endpoints)
	return endpoints, err
}

func (c *Client) UpdateJobStatus(ctx context.Context, job JobResource, status JobStatus) (*JobResource, error) {
	if job.Metadata.UID == "" || job.Metadata.ResourceVersion == "" {
		return nil, fmt.Errorf("Job UID and resourceVersion are required")
	}
	body := map[string]any{
		"metadata": map[string]string{"resourceVersion": job.Metadata.ResourceVersion},
		"status": map[string]any{
			"phase": status.Phase, "stage": status.Stage, "runner": status.Runner,
			"result":        status.Result,
			"resourceUsage": status.ResourceUsage,
			"startTime":     status.StartTime, "endTime": status.EndTime,
			"message": status.Message,
		},
	}
	path := apiPrefix + "/projects/" + url.PathEscape(job.Metadata.Namespace) + "/jobs/" + url.PathEscape(job.Metadata.Name) + "/status"
	var updated JobResource
	err := c.doJSON(ctx, http.MethodPatch, path, body, &updated)
	return &updated, err
}

func (c *Client) ListAssignedJobs(ctx context.Context, runner string) (*JobList, error) {
	const fields = "metadata.namespace,metadata.name,metadata.uid,metadata.deletionTimestamp,status.phase,status.runner"
	var list JobList
	path := apiPrefix + "/runners/" + url.PathEscape(runner) + "/jobs?includeFields=" + fields
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

func (c *Client) WatchAssignedJobs(ctx context.Context, runner, resourceVersion string) (<-chan WatchEvent, <-chan error) {
	events := make(chan WatchEvent)
	errs := make(chan error, 1)

	go func() {
		defer close(events)
		defer close(errs)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		values := url.Values{
			"watch":               []string{"true"},
			"allowWatchBookmarks": []string{"true"},
			"timeoutSeconds":      []string{"300"},
		}
		if resourceVersion != "" {
			values.Set("resourceVersion", resourceVersion)
		}
		path := apiPrefix + "/runners/" + url.PathEscape(runner) + "/jobs?" + values.Encode()
		req, err := c.newRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			errs <- err
			return
		}
		resp, err := c.execute(req)
		if err != nil {
			errs <- err
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			// A rejected Watch has an ordinary error body, not an event stream.
			timer := time.AfterFunc(requestTimeout, cancel)
			defer timer.Stop()
			errs <- responseError(resp)
			return
		}

		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var envelope struct {
				Type   string          `json:"type"`
				Object json.RawMessage `json:"object"`
			}
			if err := json.Unmarshal(line, &envelope); err != nil {
				errs <- fmt.Errorf("decode watch event: %w", err)
				return
			}
			if envelope.Type == "ERROR" {
				var status struct {
					Code    int    `json:"code"`
					Reason  string `json:"reason"`
					Message string `json:"message"`
				}
				if err := json.Unmarshal(envelope.Object, &status); err != nil {
					errs <- fmt.Errorf("decode watch error: %w", err)
					return
				}
				errs <- StatusError{Code: status.Code, Status: status.Reason, Message: status.Message}
				return
			}
			var event WatchEvent
			event.Type = envelope.Type
			if err := json.Unmarshal(envelope.Object, &event.Object); err != nil {
				errs <- fmt.Errorf("decode watch object: %w", err)
				return
			}
			select {
			case events <- event:
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			}
		}
		if err := scanner.Err(); err != nil {
			errs <- err
		}
	}()

	return events, errs
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) error {
	// Token lookup, a possible 401 replay and the response body share one deadline.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := c.newRequest(ctx, method, path, reader)
	if err != nil {
		return err
	}
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.execute(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return responseError(resp)
	}
	if out == nil {
		_, err := io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u := *c.baseURL
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		parsed, err := url.Parse(path)
		if err != nil {
			return nil, err
		}
		u = *parsed
	} else {
		parsed, err := url.Parse(path)
		if err != nil {
			return nil, err
		}
		u.Path = singleJoiningSlash(c.baseURL.Path, parsed.Path)
		u.RawQuery = parsed.RawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("get runner token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func (c *Client) execute(req *http.Request) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	_ = resp.Body.Close()
	rejected := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	token, err := c.tokens.RefreshAfterUnauthorized(req.Context(), rejected)
	if err != nil {
		return nil, fmt.Errorf("refresh runner token: %w", err)
	}
	retry := req.Clone(req.Context())
	if req.Body != nil {
		if req.GetBody == nil {
			return nil, fmt.Errorf("request body cannot be replayed after authentication failure")
		}
		retry.Body, err = req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("rebuild request body: %w", err)
		}
	}
	retry.Header = req.Header.Clone()
	retry.Header.Set("Authorization", "Bearer "+token)
	return c.httpClient.Do(retry)
}

func responseError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(data))
	if msg == "" {
		msg = resp.Status
	}
	statusErr := StatusError{Code: resp.StatusCode, Status: resp.Status, Message: msg}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		statusErr.RetryAfter = time.Duration(seconds) * time.Second
	}
	return statusErr
}

type StatusError struct {
	Code       int
	Status     string
	Message    string
	RetryAfter time.Duration
}

func (e StatusError) Error() string {
	return fmt.Sprintf("gateway returned %s: %s", e.Status, e.Message)
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	default:
		return a + b
	}
}
