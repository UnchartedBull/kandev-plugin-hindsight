package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/kdlbs/kandev/pluginsdk"
)

type bankOption struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Supported bool   `json:"supported"`
}

type bankSettings struct {
	Binding   *binding     `json:"binding"`
	Banks     []bankOption `json:"banks"`
	Truncated bool         `json:"truncated"`
}

/* HandleAction serves the admin-only Integrations page; Kandev verifies the workspace and administrator role. */
func (p *hindsightPlugin) HandleAction(ctx context.Context, req *pluginsdk.PluginActionRequest) (*pluginsdk.PluginActionResponse, error) {
	if req == nil || req.Context.WorkspaceID == "" {
		return actionError(http.StatusBadRequest, "workspace is required"), nil
	}
	p.mu.RLock()
	eng, client := p.engine, p.client
	p.mu.RUnlock()
	if eng == nil || client == nil {
		return actionError(http.StatusServiceUnavailable, "finish the plugin settings (Hindsight URL, API key, Kandev URL, instance ID) first"), nil
	}
	workspace := req.Context.WorkspaceID
	switch req.ActionKey {
	case "banks.get":
		return p.bankSettings(ctx, eng, client, workspace)
	case "banks.set":
		var input struct {
			Bank    string `json:"bank"`
			Enabled bool   `json:"enabled"`
		}
		decoder := json.NewDecoder(bytes.NewReader(req.Body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !identityPattern.MatchString(input.Bank) {
			return actionError(http.StatusBadRequest, "choose a bank"), nil
		}
		/* Look the bank up before taking the bindings lock so a slow Hindsight never holds it. */
		matches, _, err := client.Banks(ctx, input.Bank)
		if err != nil {
			return actionError(http.StatusBadGateway, "Hindsight bank lookup failed"), nil
		}
		if !containsBank(matches, input.Bank) {
			return actionError(http.StatusUnprocessableEntity, "that bank does not exist in Hindsight"), nil
		}
		switch err := eng.bindings.set(workspace, input.Bank, input.Enabled); {
		case errors.Is(err, errBindingLocked), errors.Is(err, errBankInUse):
			return actionError(http.StatusConflict, err.Error()), nil
		case err != nil:
			return nil, err
		}
		select {
		case p.wake <- struct{}{}:
		default:
		}
		return p.bankSettings(ctx, eng, client, workspace)
	}
	return actionError(http.StatusNotFound, "unknown action"), nil
}

func (p *hindsightPlugin) bankSettings(ctx context.Context, eng *engine, client *hindsightClient, workspace string) (*pluginsdk.PluginActionResponse, error) {
	banks, truncated, err := client.Banks(ctx, "")
	if err != nil {
		return actionError(http.StatusBadGateway, "Hindsight bank list unavailable"), nil
	}
	settings := bankSettings{Banks: make([]bankOption, 0, len(banks)), Truncated: truncated}
	if b, ok := eng.bindings.get(workspace); ok {
		settings.Binding = &b
	}
	for _, bank := range banks {
		label := bank.ID
		if bank.Alias != "" {
			label = bank.Alias
		} else if bank.Name != "" {
			label = bank.Name
		}
		settings.Banks = append(settings.Banks, bankOption{ID: bank.ID, Label: label, Supported: identityPattern.MatchString(bank.ID)})
	}
	body, _ := json.Marshal(settings)
	return &pluginsdk.PluginActionResponse{Body: body, Headers: map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store"}}, nil
}

func containsBank(banks []bankInfo, id string) bool {
	for _, bank := range banks {
		if bank.ID == id {
			return true
		}
	}
	return false
}

func actionError(status int, message string) *pluginsdk.PluginActionResponse {
	body, _ := json.Marshal(map[string]string{"error": message})
	return &pluginsdk.PluginActionResponse{Status: status, Body: body, Headers: map[string]string{"Content-Type": "application/json"}}
}
