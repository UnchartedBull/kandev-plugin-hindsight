package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

const pluginID = "kandev-plugin-hindsight"

type reconcileReply struct {
	More  bool `json:"more"`
	Retry bool `json:"retry"`
}

/*
scheduleReconciliation drives each workspace through the authenticated webhook. Failures Kandev returns before the
plugin's handler runs (expired PAT, wrong URL) are reported through noteScan, since the handler never sees them.
*/
func scheduleReconciliation(ctx context.Context, cfg config, workspaces []string, noteScan func(string, error)) error {
	endpoint, err := url.JoinPath(cfg.KandevURL, "api", "plugins", pluginID, "webhooks", "reconcile")
	if err != nil {
		return errors.New("invalid Kandev reconciliation URL")
	}
	/* Outlives the handler's own deadline so a slow batch reports its result instead of a client timeout. */
	client := &http.Client{Timeout: requestTimeout + 10*time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var failures []error
	for _, workspace := range workspaces {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			body, _ := json.Marshal(map[string]string{"workspace_id": workspace})
			req, err := newReconcileRequest(ctx, endpoint, cfg.KandevPAT, body)
			if err != nil {
				return err
			}
			response, err := client.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				err = errors.New("Kandev is unreachable at the configured URL")
				noteScan(workspace, err)
				failures = append(failures, err)
				break
			}
			if response.StatusCode != http.StatusOK {
				response.Body.Close()
				err = webhookStatusError(response.StatusCode)
				noteScan(workspace, err)
				failures = append(failures, err)
				break
			}
			decoder := json.NewDecoder(io.LimitReader(response.Body, 4097))
			decoder.DisallowUnknownFields()
			var reply struct {
				More  *bool `json:"more"`
				Retry *bool `json:"retry"`
			}
			err = decoder.Decode(&reply)
			if err == nil && decoder.Decode(new(any)) != io.EOF {
				err = errors.New("invalid reconciliation response trailer")
			}
			response.Body.Close()
			if err != nil || reply.More == nil || reply.Retry == nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				err = errors.New("invalid Kandev reconciliation response")
				noteScan(workspace, err)
				failures = append(failures, err)
				break
			}
			if *reply.Retry {
				failures = append(failures, errors.New("task ingestion remains incomplete"))
			}
			if !*reply.More {
				break
			}
		}
	}
	return errors.Join(failures...)
}

func webhookStatusError(status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("Kandev rejected the viewer PAT (HTTP %d)", status)
	case http.StatusNotFound:
		return errors.New("the plugin webhook was not found; check the Kandev URL and proxy prefix")
	}
	return fmt.Errorf("Kandev reconciliation answered HTTP %d", status)
}

func newReconcileRequest(ctx context.Context, endpoint, pat string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("cannot create authenticated reconciliation request")
	}
	if pat != "" {
		req.Header.Set("Authorization", "Bearer "+pat)
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

/* probeKandev proves the plugin can reach its own authenticated webhook with the configured PAT, without doing work. */
func probeKandev(ctx context.Context, cfg config) error {
	endpoint, err := url.JoinPath(cfg.KandevURL, "api", "plugins", pluginID, "webhooks", "reconcile")
	if err != nil {
		return errors.New("invalid Kandev URL")
	}
	req, err := newReconcileRequest(ctx, endpoint, cfg.KandevPAT, []byte(`{"probe":true}`))
	if err != nil {
		return err
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return errors.New("Kandev is unreachable at the configured URL")
	}
	response.Body.Close()
	switch response.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("Kandev rejected the viewer PAT (or authentication needs one)")
	case http.StatusNotFound:
		return errors.New("the plugin webhook was not found; check the Kandev URL and proxy prefix")
	default:
		return fmt.Errorf("Kandev answered HTTP %d", response.StatusCode)
	}
}

func (p *hindsightPlugin) HandleWebhook(ctx context.Context, req *pluginsdk.WebhookRequest) (*pluginsdk.WebhookResponse, error) {
	if req == nil || req.WebhookKey != "reconcile" {
		return &pluginsdk.WebhookResponse{Status: 404}, nil
	}
	if req.Method != http.MethodPost {
		return &pluginsdk.WebhookResponse{Status: 405}, nil
	}
	if len(req.Body) > 1024 {
		return &pluginsdk.WebhookResponse{Status: 413}, nil
	}
	var input struct {
		Workspace string `json:"workspace_id"`
		Probe     bool   `json:"probe"`
	}
	decoder := json.NewDecoder(bytes.NewReader(req.Body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return &pluginsdk.WebhookResponse{Status: 400}, nil
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return &pluginsdk.WebhookResponse{Status: 400}, nil
	}
	if input.Probe {
		return &pluginsdk.WebhookResponse{Status: http.StatusNoContent}, nil
	}
	if strings.TrimSpace(input.Workspace) == "" {
		return &pluginsdk.WebhookResponse{Status: 400}, nil
	}
	p.mu.RLock()
	eng := p.engine
	p.mu.RUnlock()
	if eng == nil {
		return &pluginsdk.WebhookResponse{Status: 503}, nil
	}
	if eng.bindings.enabledBank(input.Workspace) == "" {
		return &pluginsdk.WebhookResponse{Status: 403}, nil
	}
	/* This live, authenticated invocation is the authority for all Host reads; never detach its context. */
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	more, err := eng.ReconcileNext(ctx, input.Workspace)
	if err != nil {
		/* Errors are generic by construction: no source text, credentials or upstream bodies. */
		log.Printf("Hindsight reconciliation for workspace %s: %v", input.Workspace, err)
	}
	body, _ := json.Marshal(reconcileReply{More: more, Retry: err != nil})
	return &pluginsdk.WebhookResponse{Status: 200, Headers: map[string]string{"Content-Type": "application/json"}, Body: body}, nil
}
