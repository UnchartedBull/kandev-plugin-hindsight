package main

import (
	"context"
	"time"
)

type config struct {
	InstanceID   string `json:"instance_id"`
	KandevURL    string `json:"kandev_url"`
	KandevPAT    string `json:"kandev_pat"`
	HindsightURL string `json:"hindsight_url"`
	APIKey       string `json:"api_key"`
	/* Pre-0.2 mapping, imported once into the bindings file; Settings > Integrations owns it now. */
	LegacyBanks       map[string]string `json:"banks"`
	IntervalSeconds   int               `json:"interval_seconds"`
	AllowInsecureHTTP bool              `json:"allow_insecure_http"`
}

type taskRef struct {
	ID       string
	Archived bool
	/* Changes whenever the task row changes, including archive/unarchive; lets unchanged tasks skip a full transcript read. */
	Revision string
}

type document struct {
	ID          string            `json:"document_id"`
	Content     string            `json:"content"`
	Timestamp   string            `json:"timestamp,omitempty"`
	Context     string            `json:"context"`
	Metadata    map[string]string `json:"metadata"`
	Tags        []string          `json:"tags"`
	OperationID string            `json:"-"`
}

type source interface {
	Tasks(context.Context, string) ([]taskRef, error)
	Document(context.Context, string, string) (document, error)
}

type operation struct {
	ID     string `json:"operation_id"`
	Status string `json:"status"`
}

type memory interface {
	Retain(context.Context, string, document) (string, error)
	Operation(context.Context, string, string) (operation, error)
}

type recallRequest struct {
	Query     string   `json:"query"`
	Budget    string   `json:"budget"`
	MaxTokens int      `json:"max_tokens"`
	Types     []string `json:"types"`
}

type recallResponse struct {
	Results []map[string]any `json:"results"`
}

const requestTimeout = 25 * time.Second
