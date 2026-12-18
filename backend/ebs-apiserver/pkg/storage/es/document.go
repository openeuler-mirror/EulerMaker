package es

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type Label struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type Metadata struct {
	Name              string  `json:"name"`
	Namespace         string  `json:"namespace,omitempty"`
	CreationTimestamp string  `json:"creationTimestamp,omitempty"`
	Labels            []Label `json:"labels,omitempty"`
}

type Document struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	DocumentID string          `json:"documentID"`
	Metadata   Metadata        `json:"metadata"`
	Data       json.RawMessage `json:"data"`
}

type Hit struct {
	ID          string
	Source      json.RawMessage
	SeqNo       int64
	PrimaryTerm int64
	Sort        []json.RawMessage
}

// Decode reads the source into the document type owned by the caller.
func (h *Hit) Decode(document any) error {
	return json.Unmarshal(h.Source, document)
}

type SearchResult struct {
	Hits  []Hit
	Total int64
	PITID string
}

type Version struct {
	SeqNo       int64
	PrimaryTerm int64
}

func docPathID(name string) string { return url.PathEscape(name) }

func (c *Client) Create(ctx context.Context, resource, id string, doc any) (Version, error) {
	return c.write(ctx, resource, id, doc, -1, -1, true)
}

func (c *Client) Update(ctx context.Context, resource, id string, doc any, seqNo, primaryTerm int64) (Version, error) {
	return c.write(ctx, resource, id, doc, seqNo, primaryTerm, false)
}

func (c *Client) write(ctx context.Context, resource, id string, doc interface{}, seqNo, primaryTerm int64, create bool) (Version, error) {
	body, err := json.Marshal(doc)
	if err != nil {
		return Version{}, err
	}
	u, err := url.Parse(fmt.Sprintf("%s/%s/_doc/%s", c.addr(), resourceIndex(resource), docPathID(id)))
	if err != nil {
		return Version{}, err
	}
	q := u.Query()
	q.Set("refresh", "wait_for")
	if create {
		q.Set("op_type", "create")
	} else {
		q.Set("if_seq_no", strconv.FormatInt(seqNo, 10))
		q.Set("if_primary_term", strconv.FormatInt(primaryTerm, 10))
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(body))
	if err != nil {
		return Version{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return Version{}, err
	}
	defer resp.Body.Close()
	var result struct {
		SeqNo       int64 `json:"_seq_no"`
		PrimaryTerm int64 `json:"_primary_term"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return Version{}, err
	}
	if result.PrimaryTerm <= 0 || result.SeqNo < 0 {
		return Version{}, fmt.Errorf("elasticsearch write response missing valid concurrency version")
	}
	return Version{SeqNo: result.SeqNo, PrimaryTerm: result.PrimaryTerm}, nil
}

func (c *Client) Get(ctx context.Context, resource, id string) (*Hit, error) {
	return c.GetWithSourceFilter(ctx, resource, id, SourceFilter{})
}

// SourceFilter limits fields returned from Elasticsearch without changing stored documents.
type SourceFilter struct {
	Includes []string
	Excludes []string
}

func (c *Client) GetWithSourceFilter(ctx context.Context, resource, id string, filter SourceFilter) (*Hit, error) {
	u := fmt.Sprintf("%s/%s/_doc/%s", c.addr(), resourceIndex(resource), docPathID(id))
	if len(filter.Includes) != 0 || len(filter.Excludes) != 0 {
		parsed, err := url.Parse(u)
		if err != nil {
			return nil, err
		}
		query := parsed.Query()
		if len(filter.Includes) != 0 {
			query.Set("_source_includes", strings.Join(filter.Includes, ","))
		}
		if len(filter.Excludes) != 0 {
			query.Set("_source_excludes", strings.Join(filter.Excludes, ","))
		}
		parsed.RawQuery = query.Encode()
		u = parsed.String()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result struct {
		ID          string          `json:"_id"`
		SeqNo       int64           `json:"_seq_no"`
		PrimaryTerm int64           `json:"_primary_term"`
		Source      json.RawMessage `json:"_source"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &Hit{ID: result.ID, Source: result.Source, SeqNo: result.SeqNo, PrimaryTerm: result.PrimaryTerm}, nil
}

func (c *Client) Delete(ctx context.Context, resource, id string, seqNo, primaryTerm int64) error {
	u, err := url.Parse(fmt.Sprintf("%s/%s/_doc/%s", c.addr(), resourceIndex(resource), docPathID(id)))
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("refresh", "wait_for")
	q.Set("if_seq_no", strconv.FormatInt(seqNo, 10))
	q.Set("if_primary_term", strconv.FormatInt(primaryTerm, 10))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *Client) OpenPIT(ctx context.Context, resource, keepAlive string) (string, error) {
	u := fmt.Sprintf("%s/%s/_pit?keep_alive=%s", c.addr(), resourceIndex(resource), url.QueryEscape(keepAlive))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result.ID, nil
}

func (c *Client) ClosePIT(ctx context.Context, id string) error {
	body, _ := json.Marshal(map[string]string{"id": id})
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.addr()+"/_pit", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Exists checks for a matching document without opening a PIT or fetching its source.
func (c *Client) Exists(ctx context.Context, resource string, query map[string]interface{}) (bool, error) {
	data, err := json.Marshal(map[string]interface{}{
		"query": query, "size": 1, "_source": false, "track_total_hits": false,
	})
	if err != nil {
		return false, err
	}
	u := fmt.Sprintf("%s/%s/_search?allow_partial_search_results=false", c.addr(), resourceIndex(resource))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var result struct {
		TimedOut bool `json:"timed_out"`
		Shards   struct {
			Failed int `json:"failed"`
		} `json:"_shards"`
		Hits *struct {
			Hits []json.RawMessage `json:"hits"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}
	if result.TimedOut || result.Shards.Failed > 0 || result.Hits == nil || result.Hits.Hits == nil {
		return false, fmt.Errorf("elasticsearch existence query returned an incomplete result")
	}
	return len(result.Hits.Hits) != 0, nil
}

// Count counts matching documents without fetching their source.
func (c *Client) Count(ctx context.Context, resource string, query map[string]interface{}) (int64, error) {
	data, err := json.Marshal(map[string]interface{}{"query": query})
	if err != nil {
		return 0, err
	}
	u := fmt.Sprintf("%s/%s/_count", c.addr(), resourceIndex(resource))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var result struct {
		Count  *int64 `json:"count"`
		Shards struct {
			Failed *int `json:"failed"`
		} `json:"_shards"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}
	if result.Count == nil || *result.Count < 0 || result.Shards.Failed == nil || *result.Shards.Failed != 0 {
		return 0, fmt.Errorf("elasticsearch count query returned an incomplete result")
	}
	return *result.Count, nil
}

func (c *Client) SearchPIT(ctx context.Context, pitID, keepAlive string, query map[string]interface{}, size int64, searchAfter []json.RawMessage) (*SearchResult, error) {
	return c.SearchPITWithSourceFilter(ctx, pitID, keepAlive, query, size, searchAfter, SourceFilter{})
}

func (c *Client) SearchPITWithSourceFilter(ctx context.Context, pitID, keepAlive string, query map[string]interface{}, size int64, searchAfter []json.RawMessage, filter SourceFilter) (*SearchResult, error) {
	body := map[string]interface{}{
		"pit":   map[string]string{"id": pitID, "keep_alive": keepAlive},
		"query": query,
		"size":  size,
		"sort": []interface{}{
			map[string]interface{}{"metadata.creationTimestamp": map[string]string{"order": "desc", "missing": "_last"}},
			map[string]interface{}{"documentID": map[string]string{"order": "desc"}},
		},
		"track_total_hits":    true,
		"seq_no_primary_term": true,
	}
	if len(filter.Includes) != 0 || len(filter.Excludes) != 0 {
		source := make(map[string]interface{})
		if len(filter.Includes) != 0 {
			source["includes"] = filter.Includes
		}
		if len(filter.Excludes) != 0 {
			source["excludes"] = filter.Excludes
		}
		body["_source"] = source
	}
	if len(searchAfter) > 0 {
		body["search_after"] = searchAfter
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.addr()+"/_search", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result struct {
		PITID    string `json:"pit_id"`
		TimedOut bool   `json:"timed_out"`
		Shards   struct {
			Failed int `json:"failed"`
		} `json:"_shards"`
		Hits struct {
			Total struct {
				Value int64 `json:"value"`
			} `json:"total"`
			Hits []struct {
				ID          string            `json:"_id"`
				SeqNo       int64             `json:"_seq_no"`
				PrimaryTerm int64             `json:"_primary_term"`
				Source      json.RawMessage   `json:"_source"`
				Sort        []json.RawMessage `json:"sort"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.TimedOut || result.Shards.Failed > 0 || result.Hits.Hits == nil {
		return nil, fmt.Errorf("elasticsearch PIT search returned an incomplete result")
	}
	out := &SearchResult{Total: result.Hits.Total.Value, PITID: result.PITID}
	for _, h := range result.Hits.Hits {
		out.Hits = append(out.Hits, Hit{
			ID: h.ID, Source: h.Source, SeqNo: h.SeqNo, PrimaryTerm: h.PrimaryTerm, Sort: h.Sort,
		})
	}
	return out, nil
}
