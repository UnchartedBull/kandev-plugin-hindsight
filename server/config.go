package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
)

var identityPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func parseConfig(values map[string]any) (config, error) {
	data, err := json.Marshal(values)
	if err != nil {
		return config{}, errors.New("invalid plugin configuration")
	}
	var cfg config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, errors.New("invalid plugin configuration fields")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("invalid plugin configuration trailer")
	}
	if strings.TrimSpace(cfg.APIKey) == "" || strings.ContainsAny(cfg.APIKey, "\r\n") {
		return cfg, errors.New("api_key must be configured")
	}
	/* Authentication-disabled Kandev authorizes webhooks with a synthetic identity, so the PAT is only needed when auth is on. */
	if strings.ContainsAny(cfg.KandevPAT, "\r\n") {
		return cfg, errors.New("kandev_pat must be a single-line token")
	}
	if !identityPattern.MatchString(cfg.InstanceID) {
		return cfg, errors.New("instance_id must be a stable non-secret identifier")
	}
	if len(cfg.Banks) == 0 {
		return cfg, errors.New("banks must explicitly map authorized workspace IDs to bank IDs")
	}
	seen := make(map[string]bool)
	for workspace, bank := range cfg.Banks {
		if !identityPattern.MatchString(workspace) || !identityPattern.MatchString(bank) {
			return cfg, errors.New("workspace and bank IDs must be non-secret identifiers")
		}
		if seen[bank] {
			return cfg, errors.New("each workspace must have a separate bank")
		}
		seen[bank] = true
	}
	if cfg.IntervalSeconds == 0 {
		cfg.IntervalSeconds = 300
	}
	if cfg.IntervalSeconds < 10 || cfg.IntervalSeconds > 86400 {
		return cfg, errors.New("interval_seconds must be between 10 and 86400")
	}
	for _, raw := range []string{cfg.KandevURL, cfg.HindsightURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") {
			return cfg, errors.New("service URLs must be absolute HTTP(S) URLs without credentials, queries or fragments")
		}
		if u.Scheme == "http" && !cfg.AllowInsecureHTTP {
			return cfg, errors.New("HTTP requires explicit allow_insecure_http on a trusted private connection")
		}
	}
	return cfg, nil
}
