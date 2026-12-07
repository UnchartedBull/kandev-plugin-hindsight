package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSanitizeSecrets(t *testing.T) {
	for _, tc := range []struct {
		text    string
		secrets []string
	}{
		{"password=unlabelled-value\nDecision: keep PostgreSQL.", []string{"unlabelled-value"}},
		{"export AWS_SECRET_ACCESS_KEY='aws-secret-value'", []string{"aws-secret-value"}},
		{`{"client_secret": "multiline\nsecret-value", "api-key": "key-value"}`, []string{"secret-value", "key-value"}},
		{"api_key=\"first-line\nsecond-line\"\nDecision: keep PostgreSQL.", []string{"first-line", "second-line"}},
		{"password: |\n  first-secret-line\n  second-secret-line\nDecision: keep PostgreSQL.", []string{"first-secret-line", "second-secret-line"}},
		{"Authorization: Bearer abcdefg12345\nCookie: sid=secret-cookie; session=second-cookie\nDecision: keep PostgreSQL.", []string{"abcdefg12345", "secret-cookie", "second-cookie"}},
		{"Authorization: Basic dXNlcjpwYXNz\n continuation-secret\nDecision: keep PostgreSQL.", []string{"dXNlcjpwYXNz", "continuation-secret"}},
		{"Bearer opaque-value-12345", []string{"opaque-value-12345"}},
		{"-----BEGIN RSA PRIVATE KEY-----\nprivate-material-line\n-----END RSA PRIVATE KEY-----\nDecision: keep PostgreSQL.", []string{"private-material-line"}},
		{"-----BEGIN OPENSSH PRIVATE KEY-----\nunterminated-private-material", []string{"unterminated-private-material"}},
		{"https://url-user:URL-secret@example.org/task?access_token=query-secret&view=full", []string{"url-user", "URL-secret", "query-secret"}},
		{"postgresql://db-user:db-password@localhost/database", []string{"db-user", "db-password"}},
		{"https://example.org/?X-Amz-Credential=signed-credential&X-Amz-Signature=signed-secret", []string{"signed-credential", "signed-secret"}},
		{"https://example.org/?next=https%3A%2F%2Fnested-user%3Anested-password%40internal.example", []string{"nested-user", "nested-password"}},
		{"ghp_abcdefghijklmnopqrstuvwxyz012345 github_pat_abcdefghijklmnopqrstuvwxyz012345 sk-proj-abcdefghijklmnopqrstuvwxyz012345 xoxb-1234567890-abcdefghijk AKIA1234567890ABCDEF", []string{"ghp_abcdefghijklmnopqrstuvwxyz012345", "github_pat_abcdefghijklmnopqrstuvwxyz012345", "sk-proj-abcdefghijklmnopqrstuvwxyz012345", "xoxb-1234567890-abcdefghijk", "AKIA1234567890ABCDEF"}},
		{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.abcdefghijklmnop", []string{"eyJhbGciOiJIUzI1NiJ9"}},
	} {
		clean := sanitizeText(tc.text)
		for _, secret := range tc.secrets {
			if strings.Contains(clean, secret) {
				t.Errorf("secret %q retained in %q", secret, clean)
			}
		}
		if strings.Contains(tc.text, "Decision: keep PostgreSQL.") && !strings.Contains(clean, "Decision: keep PostgreSQL.") {
			t.Errorf("lost benign evidence: %q", clean)
		}
	}
}

func TestSanitizePrivateBlocks(t *testing.T) {
	for _, tag := range []string{"system", "system-reminder", "system-notice", "thinking", "analysis", "hidden", "private", "assistant_thinking", "redacted_thinking", "antml:thinking"} {
		text := "Decision: keep PostgreSQL.\n<" + tag + " role=\"private\">\nprivate-unexportable-text\n</" + tag + ">\nVisible rationale: durability."
		clean := sanitizeText(text)
		if strings.Contains(clean, "private-unexportable-text") || !strings.Contains(clean, "Decision: keep PostgreSQL.") || !strings.Contains(clean, "Visible rationale: durability.") {
			t.Errorf("failed block isolation for %s: %q", tag, clean)
		}
		clean = sanitizeText("Decision: keep PostgreSQL.\n<" + tag + ">unterminated-text")
		if reasoningTag(tag) == strings.Contains(clean, "unterminated-text") || !strings.Contains(clean, "Decision: keep PostgreSQL.") {
			t.Errorf("unterminated %s: reasoning must be dropped, prose kept: %q", tag, clean)
		}
	}
	clean := sanitizeText("before<thinking>outer-private<thinking>inner-private</thinking>tail-private</thinking>after")
	if strings.Contains(clean, "private") || !strings.HasSuffix(clean, "after") {
		t.Errorf("nested private block leaked: %q", clean)
	}
	clean = sanitizeText("Avoid <system> prompts here; use the config file.\n<thinking>private</thinking>Done.")
	if !strings.Contains(clean, "Avoid  prompts here; use the config file.") || strings.Contains(clean, ">private<") || !strings.HasSuffix(clean, "Done.") {
		t.Errorf("unclosed prose tag swallowed the rest of the message: %q", clean)
	}
	clean = sanitizeText("a<thinking>secret<system>nested-open</thinking>after")
	if strings.Contains(clean, "secret") || strings.Contains(clean, "nested-open") || !strings.HasSuffix(clean, "after") {
		t.Errorf("mismatched inner tag swallowed text after the outer block: %q", clean)
	}
	for _, text := range []string{"before</thinking>after", "before<thinking/>after"} {
		clean = sanitizeText(text)
		if !strings.HasPrefix(clean, "before") || !strings.HasSuffix(clean, "after") {
			t.Errorf("lost text around standalone tag: %q", clean)
		}
	}
}

func TestSanitizeBenignEvidence(t *testing.T) {
	for _, text := range []string{
		"Decision: use PostgreSQL because transactional durability matters. The task failed; test was cancelled.",
		"The access token flow uses OAuth. Keep passwords out of the repository.",
		"https://example.org/tasks/task-123?view=full&workspace=normal#evidence",
		"Analysis: prefer the standard library.\nSystem design: keep existing sources unchanged.",
	} {
		if clean := sanitizeText(text); clean != text {
			t.Errorf("changed benign source evidence: %q", clean)
		}
	}
}

func TestSanitizeDocumentAndLiteralCredential(t *testing.T) {
	doc := document{ID: "stable-doc", OperationID: testOperationID, Content: "Decision: keep PostgreSQL. opaque-key", Context: "opaque-key", Metadata: map[string]string{"source_hash": "hash123", "title": "opaque-key", "password": "unknown-format", "source_url": "https://user:secret@example.org/task"}, Tags: []string{"opaque-key"}}
	clean := sanitizeDocumentSecrets(doc, "opaque-key")
	encoded, err := json.Marshal(clean)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"opaque-key", "unknown-format", "user:secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Errorf("metadata/content leak: %s", encoded)
		}
	}
	if clean.ID != doc.ID || clean.Metadata["source_hash"] != "hash123" || clean.OperationID != testOperationID {
		t.Fatal("changed source/recovery identity")
	}
	if doc.Metadata["title"] != "opaque-key" || doc.Tags[0] != "opaque-key" {
		t.Fatal("sanitizer mutated caller-owned source")
	}
}

func TestSanitizeEvidenceJSON(t *testing.T) {
	input := []byte(`{"summary":"Decision: use PostgreSQL. opaque-runtime-credential","messages":[{"content":"-----BEGIN PRIVATE KEY-----\nprivate-line-one\nprivate-line-two\n-----END PRIVATE KEY-----\nVisible decision: durable writes."},{"content":"\u003cthinking\u003esecret-hidden-analysis\u003c/thinking\u003eVisible rationale: transactions."}],"counter":9007199254740993,"active":true,"optional":null}`)
	clean, err := sanitizeEvidenceJSON(input, "opaque-runtime-credential")
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"opaque-runtime-credential", "private-line-one", "private-line-two", "secret-hidden-analysis"} {
		if strings.Contains(string(clean), secret) {
			t.Errorf("encoded source leaked %s", secret)
		}
	}
	var evidence struct {
		Summary  string `json:"summary"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
		Active bool `json:"active"`
	}
	if err := json.Unmarshal(clean, &evidence); err != nil {
		t.Fatalf("sanitization broke source JSON: %v", err)
	}
	if !strings.Contains(evidence.Summary, "Decision: use PostgreSQL.") || len(evidence.Messages) != 2 || !strings.Contains(evidence.Messages[0].Content, "Visible decision: durable writes.") || !strings.Contains(evidence.Messages[1].Content, "Visible rationale: transactions.") || !evidence.Active {
		t.Fatalf("lost benign source fields: %s", clean)
	}
	if !strings.Contains(string(clean), "9007199254740993") {
		t.Fatal("rounded a source number")
	}
	for _, input := range []string{"{broken-secret", `{"summary":"okay"} {"summary":"extra-secret"}`} {
		if _, err := sanitizeEvidenceJSON([]byte(input), ""); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("invalid evidence error is missing/unsafe: %v", err)
		}
	}
}

func TestSanitizeBothOperatorCredentials(t *testing.T) {
	clean, err := sanitizeEvidenceJSON([]byte(`{"summary":"opaque-hindsight-key","messages":[{"content":"opaque-kandev-pat"}]}`), "opaque-hindsight-key", "opaque-kandev-pat")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(clean), "opaque-hindsight-key") || strings.Contains(string(clean), "opaque-kandev-pat") {
		t.Fatal("operator credential retained in decoded evidence")
	}
	doc := sanitizeDocumentSecrets(document{ID: "stable", Content: "opaque-hindsight-key", Metadata: map[string]string{"title": "opaque-kandev-pat", "source_hash": "stablehash"}}, "opaque-hindsight-key", "opaque-kandev-pat")
	if doc.Content != redacted || doc.Metadata["title"] != redacted || doc.Metadata["source_hash"] != "stablehash" {
		t.Fatal("operator credential retained in document fields")
	}
}
