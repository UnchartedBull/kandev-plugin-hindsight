package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

func TestEngineStateSurvivesProcessRestart(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"submit", "complete"} {
		cmd := exec.Command(executable, "-test.run=^TestEngineRestartHelper$")
		cmd.Env = append(os.Environ(), "HINDSIGHT_TEST_RESTART_DIR="+dir, "HINDSIGHT_TEST_PHASE="+phase)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restart phase %s: %v\n%s", phase, err, output)
		}
	}
}

func TestEngineRestartHelper(t *testing.T) {
	dir := os.Getenv("HINDSIGHT_TEST_RESTART_DIR")
	if dir == "" {
		t.Skip("subprocess helper")
	}
	fixture, src, mem := engineFixture(t)
	eng, err := newEngine(fixture.cfg, src, mem, dir)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("HINDSIGHT_TEST_PHASE") == "submit" {
		reconcile(t, eng)
		return
	}
	r, err := eng.load("workspace", "task")
	if err != nil || r.PendingHash == "" || r.OperationID == "" {
		t.Fatal("pending operation did not survive process exit")
	}
	mem.statuses = map[string]string{r.OperationID: "completed"}
	reconcile(t, eng)
	current, err := eng.load("workspace", "task")
	if err != nil || current.CompletedHash != r.PendingHash || current.OperationID != "" || len(mem.calls) != 0 {
		t.Fatal("restart did not recover the original operation without re-ingestion")
	}
}

func TestCancelledOperationNeverRacesReplacement(t *testing.T) {
	eng, src, mem := engineFixture(t)
	reconcile(t, eng)
	mem.statuses[mem.calls[0].OperationID] = "cancelled"
	src.doc.Content = "A corrected source revision."
	for range 2 {
		if err := reconcileResult(eng); err == nil {
			t.Fatal("cooperative cancellation was treated as stopped")
		}
	}
	if len(mem.calls) != 1 {
		t.Fatal("replacement raced possibly running cancelled work")
	}
}

func TestPrivateStateRejectsSymlinksAndCorruption(t *testing.T) {
	eng, _, mem := engineFixture(t)
	target := eng.dir + "/unrelated"
	if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	path := eng.recordPath("workspace", "task")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := reconcileResult(eng); err == nil || len(mem.calls) != 0 {
		t.Fatal("symlink record accepted")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "untouched" {
		t.Fatal("unrelated target was changed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"broken":`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reconcileResult(eng); err == nil || len(mem.calls) != 0 {
		t.Fatal("corrupt record was overwritten or acknowledged")
	}
}

func TestHindsightReplayCapabilityGatesWrites(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(fmt.Sprint(supported), func(t *testing.T) {
			posts, schemas := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/openapi.json" {
					schemas++
					property := `{}`
					if supported {
						property = `{"operation_id":{"type":"string"}}`
					}
					fmt.Fprintf(w, `{"paths":{"/v1/default/banks/{bank_id}/memories":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/RetainRequest"}}}}}}},"components":{"schemas":{"RetainRequest":{"properties":%s}}}}`, property)
					return
				}
				posts++
				fmt.Fprintf(w, `{"success":true,"async":true,"operation_id":%q}`, testOperationID)
			}))
			defer server.Close()
			client, err := newHindsightClient(config{HindsightURL: server.URL, APIKey: "test-key", AllowInsecureHTTP: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Retain(context.Background(), "bank", testDocument())
			if supported {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := client.Retain(context.Background(), "bank", testDocument()); err != nil {
					t.Fatal(err)
				}
				if schemas != 1 || posts != 2 {
					t.Fatal("compatible server was not cached and replayed")
				}
			} else if err == nil || posts != 0 {
				t.Fatal("unsupported server received a non-idempotent write")
			}
		})
	}
}
