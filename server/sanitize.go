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

const redacted = "[REDACTED]"

// Fixed patterns are defense in depth, not detection of arbitrary secrets.
// Operators must scope export to reviewed source text; unknown credential
// formats, encrypted/encoded secrets, and unlabelled passwords are not covered.
var secretName = `(?:[a-z0-9_.-]*(?:password|passwd|pwd|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key|authorization|cookie)[a-z0-9_.-]*)`
var secretAssignments = regexp.MustCompile(`(?is)\b(` + secretName + `\s*["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,;<>\x60]+)`)
var secretBlocks = regexp.MustCompile(`(?im)^[^\r\n]*\b` + secretName + `\s*["']?\s*:\s*[|>][-+0-9]*[^\r\n]*\r?\n(?:[ \t]+[^\r\n]*(?:\r?\n|$)|[ \t]*\r?\n)*`)
var privateKeys = regexp.MustCompile(`(?is)-----BEGIN (?:[A-Z0-9 ]*PRIVATE KEY|OPENSSH PRIVATE KEY)-----.*?(?:-----END (?:[A-Z0-9 ]*PRIVATE KEY|OPENSSH PRIVATE KEY)-----|$)`)
var bearerTokens = regexp.MustCompile(`(?i)\bbearer\s+[a-z0-9._~+/=-]+`)
var secretHeaders = regexp.MustCompile(`(?im)^(\s*(?:authorization|proxy-authorization|cookie|set-cookie|x-api-key)\s*:\s*)[^\r\n]*(?:\r?\n[ \t]+[^\r\n]+)*`)
var knownTokens = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|sk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|(?:AKIA|ASIA)[A-Z0-9]{16}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})\b`)
var textURLs = regexp.MustCompile(`(?i)\b(?:https?|ftp|ssh|postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|amqps?)://[^\s<>"'\x60]+`)
var secretQueryKey = regexp.MustCompile(`(?i)(?:password|passwd|pwd|secret|token|credential|api[-_]?key|access[-_]?key|authorization|signature|^key$|^auth$|^sig$)`)
var hiddenTokens = regexp.MustCompile(`(?i)<(/?)(system-reminder|system-notice|system|thinking|analysis|hidden|private|assistant_thinking|redacted_thinking|antml:thinking)(?:\s[^>]*)?\s*/?>`)

func removePrivateBlocks(text string) string {
	if !hiddenTokens.MatchString(text) {
		return text
	}
	var out strings.Builder
	var stack []string
	position, visibleStart := 0, 0
	for {
		match := hiddenTokens.FindStringSubmatchIndex(text[position:])
		if match == nil {
			break
		}
		start, end := position+match[0], position+match[1]
		name := strings.ToLower(text[position+match[4] : position+match[5]])
		closing := match[2] != match[3]
		if !closing {
			if len(stack) == 0 {
				out.WriteString(text[visibleStart:start])
				out.WriteString("[PRIVATE BLOCK REMOVED]")
			}
			if !strings.HasSuffix(text[start:end], "/>") {
				stack = append(stack, name)
			}
		} else if len(stack) > 0 && stack[len(stack)-1] == name {
			stack = stack[:len(stack)-1]
		} else if len(stack) == 0 {
			out.WriteString(text[visibleStart:start])
		}
		if len(stack) == 0 {
			visibleStart = end
		}
		position = end
	}
	if len(stack) == 0 {
		out.WriteString(text[visibleStart:])
	}
	return out.String()
}

func sanitizeText(text string) string {
	text = removePrivateBlocks(text)
	text = privateKeys.ReplaceAllString(text, redacted)
	text = secretBlocks.ReplaceAllString(text, redacted+"\n")
	text = textURLs.ReplaceAllStringFunc(text, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return "[REDACTED URL]"
		}
		u.User = nil
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return "[REDACTED URL]"
		}
		changed := false
		for key, values := range query {
			for i, value := range values {
				clean := scrubCredentials(value)
				// Nested/encoded URLs can carry userinfo and credentials themselves.
				if secretQueryKey.MatchString(key) || textURLs.MatchString(value) {
					clean = redacted
				}
				if clean != value {
					values[i] = clean
					changed = true
				}
			}
		}
		if changed {
			u.RawQuery = query.Encode()
		}
		u.Fragment = scrubCredentials(u.Fragment)
		return u.String()
	})
	return scrubCredentials(text)
}

func scrubCredentials(text string) string {
	text = secretHeaders.ReplaceAllString(text, `${1}`+redacted)
	text = bearerTokens.ReplaceAllString(text, "Bearer "+redacted)
	text = knownTokens.ReplaceAllString(text, redacted)
	return secretAssignments.ReplaceAllString(text, `${1}`+redacted)
}

func sanitizeDocument(doc document) document {
	return sanitizeDocumentSecrets(doc, "")
}

func sanitizeDocumentSecrets(doc document, secrets ...string) document {
	cleanText := func(text string) string { return sanitizeTextSecrets(text, secrets...) }
	doc.ID = cleanText(doc.ID)
	if content, err := sanitizeEvidenceJSON([]byte(doc.Content), secrets...); err == nil {
		doc.Content = string(content)
	} else {
		doc.Content = cleanText(doc.Content)
	}
	doc.Context = cleanText(doc.Context)
	doc.Timestamp = cleanText(doc.Timestamp)
	metadata := make(map[string]string, len(doc.Metadata))
	for key, value := range doc.Metadata {
		clean := cleanText(value)
		if secretQueryKey.MatchString(key) && key != "source_hash" {
			clean = redacted
		}
		metadata[cleanText(key)] = clean
	}
	doc.Metadata = metadata
	doc.Tags = append([]string(nil), doc.Tags...)
	for i := range doc.Tags {
		doc.Tags[i] = cleanText(doc.Tags[i])
	}
	scopes := make([][]string, len(doc.ObservationScopes))
	for i, scope := range doc.ObservationScopes {
		scopes[i] = append([]string(nil), scope...)
		for j := range scopes[i] {
			scopes[i][j] = cleanText(scopes[i][j])
		}
	}
	doc.ObservationScopes = scopes
	return doc
}

// Decode first: regexes over serialized JSON cannot reliably identify escaped
// multiline private blocks. Keys are the source adapter's allowlisted schema.
func sanitizeEvidenceJSON(data []byte, secrets ...string) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New("invalid source evidence JSON")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid trailing source evidence JSON")
	}
	clean := sanitizeEvidenceValue(value, secrets)
	result, err := json.Marshal(clean)
	if err != nil {
		return nil, errors.New("cannot encode sanitized source evidence JSON")
	}
	return result, nil
}

func sanitizeEvidenceValue(value any, secrets []string) any {
	switch value := value.(type) {
	case string:
		return sanitizeTextSecrets(value, secrets...)
	case []any:
		for i := range value {
			value[i] = sanitizeEvidenceValue(value[i], secrets)
		}
		return value
	case map[string]any:
		for key, item := range value {
			if secretQueryKey.MatchString(key) && key != "source_hash" {
				value[key] = redacted
			} else {
				value[key] = sanitizeEvidenceValue(item, secrets)
			}
		}
		return value
	default:
		return value
	}
}

// redactLiteral also covers the operator's configured credential even when its
// format is unknown to the fixed patterns. Never put it in returned errors.
func redactLiteral(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, redacted)
}

func sanitizeTextSecrets(text string, secrets ...string) string {
	text = sanitizeText(text)
	for _, secret := range secrets {
		text = redactLiteral(text, secret)
	}
	return text
}
