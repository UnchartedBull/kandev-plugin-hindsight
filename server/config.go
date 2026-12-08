package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"regexp"
	"strings"
)

var identityPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

/* decodeStrict accepts exactly one JSON value without unknown fields. */
func decodeStrict(r io.Reader, v any) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON after the value")
	}
	return nil
}

func parseConfig(values map[string]any) (config, error) {
	data, err := json.Marshal(values)
	if err != nil {
		return config{}, errors.New("invalid plugin configuration")
	}
	var cfg config
	if err := decodeStrict(bytes.NewReader(data), &cfg); err != nil {
		return cfg, errors.New("invalid plugin configuration fields")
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
		if u.Scheme == "http" && !plainHTTPAllowed(u, cfg) {
			return cfg, errors.New("HTTP to a non-loopback host requires explicit allow_insecure_http on a trusted private connection")
		}
	}
	return cfg, nil
}

/* Loopback traffic never leaves the host, so plain HTTP there needs no opt-in. */
func plainHTTPAllowed(u *url.URL, cfg config) bool {
	if cfg.AllowInsecureHTTP || strings.EqualFold(u.Hostname(), "localhost") {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}
