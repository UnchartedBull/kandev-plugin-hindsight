package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/kdlbs/kandev/pluginsdk"
)

type bankOption struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Supported bool   `json:"supported"`
}

type bankSettings struct {
	Binding     *binding     `json:"binding"`
	Banks       []bankOption `json:"banks"`
	Truncated   bool         `json:"truncated"`
	Unavailable bool         `json:"unavailable"`
	Created     string       `json:"created,omitempty"`
}

/* HandleAction serves the settings page (admin actions) and the top-bar popups (member actions); Kandev enforces access per key. */
func (p *hindsightPlugin) HandleAction(ctx context.Context, req *pluginsdk.PluginActionRequest) (*pluginsdk.PluginActionResponse, error) {
	if req == nil || req.Context.WorkspaceID == "" {
		return actionError(http.StatusBadRequest, "workspace is required"), nil
	}
	/* Runs from the stored settings, so it also explains why the plugin is not configured. */
	if req.ActionKey == "connection.test" {
		return p.testConnection(ctx), nil
	}
	p.mu.RLock()
	eng, client := p.engine, p.client
	p.mu.RUnlock()
	if eng == nil || client == nil {
		return actionError(http.StatusServiceUnavailable, "finish the plugin settings (Hindsight URL, API key, Kandev URL, instance ID) first"), nil
	}
	workspace := req.Context.WorkspaceID
	switch req.ActionKey {
	case "status.workspace":
		/* The body is only a page cursor; it carries no authority. */
		var input struct {
			After string `json:"after"`
		}
		_ = json.Unmarshal(req.Body, &input)
		return p.workspaceStatus(ctx, eng, workspace, input.After)
	case "status.scan":
		select {
		case p.wake <- struct{}{}:
		default:
		}
		return jsonAction(map[string]bool{"queued": true}), nil
	case "status.task":
		if req.Context.TaskID == "" {
			return actionError(http.StatusBadRequest, "task is required"), nil
		}
		/* The body only chooses whether to run recall; it carries no authority. */
		var input struct {
			Related bool `json:"related"`
		}
		_ = json.Unmarshal(req.Body, &input)
		return p.taskStatusAction(ctx, eng, workspace, req.Context.TaskID, input.Related)
	case "banks.get":
		return p.bankSettings(ctx, eng, client, workspace, "")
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
		/* Rebinding the current bank (e.g. disabling) needs no Hindsight round-trip, so it works while Hindsight is down. */
		if current, ok := eng.bindings.get(workspace); !ok || current.Bank != input.Bank {
			/* Look the bank up before taking the bindings lock so a slow Hindsight never holds it. */
			exists, err := client.BankExists(ctx, input.Bank)
			if err != nil {
				return actionError(http.StatusBadGateway, "Hindsight bank lookup failed"), nil
			}
			if !exists {
				return actionError(http.StatusUnprocessableEntity, "that bank does not exist in Hindsight"), nil
			}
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
		return p.bankSettings(ctx, eng, client, workspace, "")
	case "banks.create":
		var input struct {
			Bank string `json:"bank"`
		}
		decoder := json.NewDecoder(bytes.NewReader(req.Body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !identityPattern.MatchString(input.Bank) {
			return actionError(http.StatusBadRequest, "bank IDs use letters, digits, dot, dash and underscore (up to 128)"), nil
		}
		exists, err := client.BankExists(ctx, input.Bank)
		if err != nil {
			return actionError(http.StatusBadGateway, "Hindsight bank lookup failed"), nil
		}
		if exists {
			return actionError(http.StatusConflict, "that bank already exists; choose it from the list"), nil
		}
		/* ponytail: check-then-PUT; Hindsight has no create-only call, so a bank created in between would get default settings. Fine for one admin. */
		if err := client.CreateBank(ctx, input.Bank); err != nil {
			return actionError(http.StatusBadGateway, "Hindsight did not create the bank"), nil
		}
		return p.bankSettings(ctx, eng, client, workspace, input.Bank)
	}
	return actionError(http.StatusNotFound, "unknown action"), nil
}

func (p *hindsightPlugin) bankSettings(ctx context.Context, eng *engine, client *hindsightClient, workspace, created string) (*pluginsdk.PluginActionResponse, error) {
	settings := bankSettings{Banks: []bankOption{}, Created: created}
	if b, ok := eng.bindings.get(workspace); ok {
		settings.Binding = &b
	}
	/* The local binding stays visible (and switchable) when Hindsight is unreachable. */
	banks, truncated, err := client.Banks(ctx, "")
	settings.Truncated, settings.Unavailable = truncated, err != nil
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

type connectionCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

func (p *hindsightPlugin) testConnection(ctx context.Context) *pluginsdk.PluginActionResponse {
	checks := []connectionCheck{{Name: "settings"}}
	reply := func() *pluginsdk.PluginActionResponse {
		body, _ := json.Marshal(map[string]any{"checks": checks})
		return &pluginsdk.PluginActionResponse{Body: body, Headers: map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store"}}
	}
	host := p.Host()
	if host == nil {
		checks[0].Detail = "the plugin is not connected to Kandev yet"
		return reply()
	}
	values, err := host.GetConfig(ctx)
	if err == nil {
		var cfg config
		if cfg, err = parseConfig(values); err == nil {
			checks[0].OK = true
			checks = append(checks, connectionCheck{Name: "hindsight"}, connectionCheck{Name: "kandev"})
			/* Both probes share the 15 s action deadline, so run them side by side. */
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); checks[1] = result("hindsight", probeHindsight(ctx, cfg)) }()
			go func() { defer wg.Done(); checks[2] = result("kandev", probeKandev(ctx, cfg)) }()
			wg.Wait()
			return reply()
		}
	}
	checks[0].Detail = err.Error()
	return reply()
}

func probeHindsight(ctx context.Context, cfg config) error {
	client, err := newHindsightClient(cfg)
	if err != nil {
		return err
	}
	if _, _, err := client.Banks(ctx, ""); err != nil {
		var status statusError
		if errors.As(err, &status) && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
			return errors.New("Hindsight rejected the API key")
		}
		return err
	}
	/* Export depends on idempotent retain replay; an older Hindsight would fail every archive. */
	return client.VerifyReplaySupport(ctx)
}

func result(name string, err error) connectionCheck {
	if err != nil {
		return connectionCheck{Name: name, Detail: err.Error()}
	}
	return connectionCheck{Name: name, OK: true}
}
