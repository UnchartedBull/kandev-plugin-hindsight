package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const maxHindsightBody = 16 << 20

/*
API contracts: vectorize-io/hindsight/hindsight-docs/static/openapi.json;

	replay semantics: hindsight_api/engine/memory_engine.py _resolve_retain_replay.
*/
type hindsightClient struct {
	base           string
	key            string
	kandevPAT      string
	http           *http.Client
	replayMu       sync.Mutex
	replayVerified bool
}

/* errRetainRejected marks a payload Hindsight will never accept as-is, as opposed to an ambiguous failure. */
var errRetainRejected = errors.New("Hindsight rejected the retain request")

var errOperationNotFound = errors.New("Hindsight operation not found")

/* parseConfig has already vetted the URL and credentials. */
func newHindsightClient(cfg config) (*hindsightClient, error) {
	u, err := url.Parse(cfg.HindsightURL)
	if err != nil {
		return nil, errors.New("invalid Hindsight URL")
	}
	return &hindsightClient{base: strings.TrimRight(u.String(), "/"), key: cfg.APIKey, kandevPAT: cfg.KandevPAT, http: &http.Client{
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") },
	}}, nil
}

func (c *hindsightClient) endpoint(bank, suffix string) string {
	return c.base + "/v1/default/banks/" + url.PathEscape(bank) + suffix
}

func (c *hindsightClient) request(ctx context.Context, method, endpoint string, body, result any) error {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return errors.New("cannot encode Hindsight request")
		}
		if len(data) > maxHindsightBody {
			return errors.New("Hindsight request exceeds 16 MiB limit")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return errors.New("cannot create Hindsight request")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Transport errors can contain the URL, credentials, or an upstream body.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Hindsight request failed (transport, timeout, or refused redirect)")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusError(resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxHindsightBody+1))
	if err != nil {
		return errors.New("cannot read Hindsight response")
	}
	if len(data) > maxHindsightBody {
		return errors.New("Hindsight response exceeds 16 MiB limit")
	}
	if err = json.Unmarshal(data, result); err != nil {
		return errors.New("invalid Hindsight JSON response")
	}
	return nil
}

func (c *hindsightClient) Retain(ctx context.Context, bank string, doc document) (string, error) {
	if strings.TrimSpace(bank) == "" || strings.TrimSpace(doc.ID) == "" || strings.TrimSpace(doc.Metadata["source_hash"]) == "" || !validOperationUUID(doc.OperationID) {
		return "", fmt.Errorf("%w: missing bank, document ID, source_hash or operation UUID", errRetainRejected)
	}
	if err := c.VerifyReplaySupport(ctx); err != nil {
		return "", err
	}
	clean := sanitizeDocumentSecrets(doc, c.key, c.kandevPAT)
	if clean.ID != doc.ID || clean.Metadata["source_hash"] != doc.Metadata["source_hash"] {
		return "", fmt.Errorf("%w: retain identity contains sensitive text", errRetainRejected)
	}
	doc = clean
	var response struct {
		Success bool     `json:"success"`
		Async   bool     `json:"async"`
		ID      string   `json:"operation_id"`
		IDs     []string `json:"operation_ids"`
	}
	body := retainEnvelope{[]document{doc}, true, doc.OperationID}
	if err := c.request(ctx, http.MethodPost, c.endpoint(bank, "/memories"), body, &response); err != nil {
		/* Other 4xx mean this exact payload will never be accepted; auth, missing bank, timeouts, conflicts and throttling can clear unchanged. */
		var status statusError
		if errors.As(err, &status) && status >= 400 && status < 500 && !slices.Contains([]statusError{401, 403, 404, 408, 409, 429}, status) {
			return "", fmt.Errorf("%w: %v", errRetainRejected, err)
		}
		return "", err
	}
	if !response.Success || !response.Async || response.ID != doc.OperationID || len(response.IDs) > 1 || (len(response.IDs) == 1 && response.IDs[0] != response.ID) {
		/* A 2xx may already have queued work under this UUID; abandoning it could let that stale run overwrite a correction. */
		return "", errors.New("Hindsight did not acknowledge one asynchronous retain operation; replaying the same operation")
	}
	return response.ID, nil
}

func (c *hindsightClient) Operation(ctx context.Context, bank, id string) (operation, error) {
	if strings.TrimSpace(bank) == "" || strings.TrimSpace(id) == "" {
		return operation{}, errors.New("operation requires bank and ID")
	}
	var response struct {
		operation
		Children []operation `json:"child_operations"`
	}
	err := c.request(ctx, http.MethodGet, c.endpoint(bank, "/operations/"+url.PathEscape(id)), nil, &response)
	/* Only a lookup miss means "never accepted"; a 404 from retain or recall (e.g. a missing bank) must surface as-is. */
	if errors.Is(err, statusError(http.StatusNotFound)) {
		return operation{}, errOperationNotFound
	}
	if err != nil {
		return operation{}, err
	}
	if response.ID != id {
		return operation{}, errors.New("Hindsight returned a different operation ID")
	}
	switch response.Status {
	case "not_found":
		return operation{}, errOperationNotFound
	case "pending", "processing", "completed", "failed", "cancelled":
	default:
		return operation{}, errors.New("Hindsight returned an unknown operation status")
	}
	active := false
	for _, child := range response.Children {
		if strings.TrimSpace(child.ID) == "" {
			return operation{}, errors.New("Hindsight returned an invalid child operation ID")
		}
		switch child.Status {
		case "failed":
			response.Status = "failed"
		case "cancelled":
			if response.Status != "failed" {
				response.Status = "cancelled"
			}
		case "pending", "processing":
			active = true
		case "completed":
		default:
			return operation{}, errors.New("Hindsight returned an unknown child operation status")
		}
	}
	if active {
		response.Status = "processing"
	}
	return response.operation, nil
}

type bankInfo struct {
	ID    string `json:"bank_id"`
	Name  string `json:"name"`
	Alias string `json:"display_alias"`
}

type bankPage struct {
	Banks []bankInfo `json:"banks"`
	Total int        `json:"total"`
}

func (c *hindsightClient) listBanks(ctx context.Context, query url.Values) (bankPage, error) {
	query.Set("limit", "1000")
	var page bankPage
	err := c.request(ctx, http.MethodGet, c.base+"/v1/default/banks?"+query.Encode(), nil, &page)
	return page, err
}

/* Banks lists banks visible to the writer key; truncated means more exist than one page holds. */
func (c *hindsightClient) Banks(ctx context.Context) (banks []bankInfo, truncated bool, err error) {
	page, err := c.listBanks(ctx, url.Values{})
	if err != nil {
		return nil, false, err
	}
	return page.Banks, page.Total > len(page.Banks), nil
}

/* BankExists pages through every match for id; q also matches names, so the first page alone proves nothing. */
func (c *hindsightClient) BankExists(ctx context.Context, id string) (bool, error) {
	for offset := 0; ; {
		page, err := c.listBanks(ctx, url.Values{"q": {id}, "offset": {strconv.Itoa(offset)}})
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(page.Banks, func(b bankInfo) bool { return b.ID == id }) {
			return true, nil
		}
		offset += len(page.Banks)
		if len(page.Banks) == 0 || offset >= page.Total {
			return false, nil
		}
	}
}

/* CreateBank creates or, if the ID already exists, resets a bank to defaults; callers check existence first. */
func (c *hindsightClient) CreateBank(ctx context.Context, id string) error {
	var response map[string]any
	return c.request(ctx, http.MethodPut, c.endpoint(id, ""), map[string]string{}, &response)
}

var operationUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validOperationUUID(id string) bool {
	return operationUUID.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

/* Recall uses the one budget every caller needs: low effort, 2,048 tokens, world facts and experiences. */
func (c *hindsightClient) Recall(ctx context.Context, bank, query string) (recallResponse, error) {
	var response recallResponse
	if strings.TrimSpace(bank) == "" || strings.TrimSpace(query) == "" {
		return response, errors.New("invalid Hindsight recall request")
	}
	req := recallRequest{Query: sanitizeTextSecrets(query, c.key, c.kandevPAT), Budget: "low", MaxTokens: 2048, Types: []string{"world", "experience"}}
	err := c.request(ctx, http.MethodPost, c.endpoint(bank, "/memories/recall"), req, &response)
	return response, err
}

func (c *hindsightClient) VerifyReplaySupport(ctx context.Context) error {
	c.replayMu.Lock()
	defer c.replayMu.Unlock()
	if c.replayVerified {
		return nil
	}
	var schema struct {
		Paths map[string]struct {
			Post struct {
				RequestBody struct {
					Content map[string]struct {
						Schema struct {
							Ref string `json:"$ref"`
						}
					}
				}
			}
		}
		Components struct {
			Schemas map[string]struct{ Properties map[string]json.RawMessage }
		}
	}
	if err := c.request(ctx, http.MethodGet, c.base+"/openapi.json", nil, &schema); err != nil {
		return err
	}
	ref := schema.Paths["/v1/default/banks/{bank_id}/memories"].Post.RequestBody.Content["application/json"].Schema.Ref
	if ref != "#/components/schemas/RetainRequest" || len(schema.Components.Schemas["RetainRequest"].Properties["operation_id"]) == 0 {
		return errors.New("Hindsight must advertise caller-supplied retain operation_id replay support")
	}
	c.replayVerified = true
	return nil
}

type retainEnvelope struct {
	Items       []document `json:"items"`
	Async       bool       `json:"async"`
	OperationID string     `json:"operation_id"`
}

func validateRetainSize(doc document) error {
	data, err := json.Marshal(retainEnvelope{[]document{doc}, true, doc.OperationID})
	if err != nil {
		return errors.New("cannot encode retain envelope")
	}
	if len(data) > maxHindsightBody {
		return errors.New("retain envelope exceeds 16 MiB; source export remains unsubmitted and can be corrected")
	}
	return nil
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("Hindsight returned HTTP %d", int(e)) }
