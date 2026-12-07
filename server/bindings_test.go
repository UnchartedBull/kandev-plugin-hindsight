package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdlbs/kandev/pluginsdk"
)

func TestLegacyBanksImportAsExportedAndStayBound(t *testing.T) {
	dir := t.TempDir()
	b, err := openBindings(dir, map[string]string{"workspace": "bank"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := b.get("workspace"); got != (binding{Bank: "bank", Enabled: true, Exported: true}) {
		t.Fatalf("legacy import = %+v", got)
	}
	if err := b.set("workspace", "other", true); !errors.Is(err, errBindingLocked) {
		t.Fatalf("exported legacy workspace was remapped: %v", err)
	}
	b.close()
	/* Import happens once; a later config value must not override the file. */
	b, err = openBindings(dir, map[string]string{"workspace": "changed", "second": "bank-two"})
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if got, _ := b.get("workspace"); got.Bank != "bank" || b.enabledBank("second") != "" {
		t.Fatalf("legacy config re-imported over the bindings file: %+v", *b.snapshot.Load())
	}
	if _, err := openBindings(t.TempDir(), map[string]string{"one": "shared", "two": "shared"}); err == nil {
		t.Fatal("shared legacy bank was imported")
	}
}

func TestBindingIsChangeableUntilFirstExport(t *testing.T) {
	b := testBindings(t, nil)
	if err := b.set("workspace", "wrong", true); err != nil {
		t.Fatal(err)
	}
	if err := b.set("workspace", "right", true); err != nil {
		t.Fatalf("unexported binding could not be corrected: %v", err)
	}
	if err := b.set("other", "right", true); !errors.Is(err, errBankInUse) {
		t.Fatalf("one bank was bound to two workspaces: %v", err)
	}
	if err := b.claim("workspace", "wrong"); !errors.Is(err, errBindingMoved) {
		t.Fatalf("claim accepted a stale bank: %v", err)
	}
	if err := b.claim("workspace", "right"); err != nil {
		t.Fatal(err)
	}
	if err := b.set("workspace", "wrong", true); !errors.Is(err, errBindingLocked) {
		t.Fatalf("exported binding was remapped: %v", err)
	}
	if err := b.set("workspace", "right", false); err != nil || b.enabledBank("workspace") != "" {
		t.Fatalf("disable failed: %v", err)
	}
	if got, _ := b.get("workspace"); !got.Exported || got.Bank != "right" {
		t.Fatalf("disable dropped the export claim: %+v", got)
	}
}

func TestClaimSeesBindingsWrittenByAnotherProcess(t *testing.T) {
	dir := t.TempDir()
	first, err := openBindings(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	second, err := openBindings(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	if err := first.set("workspace", "a", true); err != nil {
		t.Fatal(err)
	}
	if err := second.set("workspace", "b", true); err != nil {
		t.Fatal(err)
	}
	/* first's snapshot still says "a"; the claim must re-read the file and refuse. */
	if err := first.claim("workspace", "a"); !errors.Is(err, errBindingMoved) {
		t.Fatalf("stale process claimed a remapped workspace: %v", err)
	}
}

func TestFirstRecordSaveClaimsTheBinding(t *testing.T) {
	eng, _, mem := engineFixture(t)
	if err := eng.bindings.set("fresh", "fresh-bank", true); err != nil {
		t.Fatal(err)
	}
	src := eng.source.(*testSource)
	src.doc.Metadata["workspace_id"] = "fresh"
	if _, err := eng.ReconcileNext(context.Background(), "fresh"); err != nil {
		t.Fatal(err)
	}
	if len(mem.calls) != 1 {
		t.Fatalf("fresh workspace was not exported: %d calls", len(mem.calls))
	}
	if got, _ := eng.bindings.get("fresh"); !got.Exported {
		t.Fatal("export did not make the binding sticky")
	}
}

func TestDisabledWorkspaceStopsExportAndRecall(t *testing.T) {
	eng, _, mem := engineFixture(t)
	if err := eng.bindings.set("workspace", "bank", false); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReconcileNext(context.Background(), "workspace"); err == nil || len(mem.calls) != 0 {
		t.Fatalf("disabled workspace exported: %v", err)
	}
	p := &hindsightPlugin{engine: eng, client: &hindsightClient{}, source: &sdkSource{}}
	req := &pluginsdk.AgentToolRequest{Name: "recall", Context: pluginsdk.AgentToolContext{WorkspaceID: "workspace", Surface: "kanban-task"}, Arguments: map[string]any{"query": "why"}}
	if _, err := p.InvokeAgentTool(context.Background(), req); err == nil {
		t.Fatal("disabled workspace answered recall")
	}
}

func bankServer(t *testing.T, banks string) *hindsightClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != "/gateway%2Ftenant/v1/default/banks" || r.URL.Query().Get("limit") != "1000" {
			t.Errorf("unexpected bank request %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, banks)
	}))
	t.Cleanup(server.Close)
	return testHindsightClient(t, server)
}

func invoke(t *testing.T, p *hindsightPlugin, key, body string) (int, map[string]any) {
	t.Helper()
	resp, err := p.HandleAction(context.Background(), &pluginsdk.PluginActionRequest{ActionKey: key, Context: pluginsdk.VerifiedActionContext{WorkspaceID: "workspace", ActorID: "admin"}, Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	return status, out
}

func TestBankActionsListAndBindExistingBanks(t *testing.T) {
	eng, _, _ := engineFixture(t)
	fresh, err := openBindings(filepath.Join(t.TempDir(), "sync"), nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.bindings.close()
	eng.bindings = fresh
	client := bankServer(t, `{"banks":[{"bank_id":"homelab","name":"Homelab","display_alias":null,"fact_count":3},{"bank_id":"project:x","name":null}],"total":2,"limit":1000,"offset":0}`)
	p := &hindsightPlugin{engine: eng, client: client, wake: make(chan struct{}, 1)}

	status, out := invoke(t, p, "banks.get", "")
	banks, _ := out["banks"].([]any)
	if status != 200 || out["binding"] != nil || len(banks) != 2 || out["truncated"] != false {
		t.Fatalf("banks.get = %d %v", status, out)
	}
	first, second := banks[0].(map[string]any), banks[1].(map[string]any)
	if first["label"] != "Homelab" || first["supported"] != true || second["label"] != "project:x" || second["supported"] != false {
		t.Fatalf("bank options = %v", banks)
	}
	if status, _ := invoke(t, p, "banks.set", `{"bank":"missing","enabled":true}`); status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown bank status %d", status)
	}
	if status, _ := invoke(t, p, "banks.set", `{"bank":"homelab","enabled":true,"workspace_id":"other"}`); status != http.StatusBadRequest {
		t.Fatalf("body selector accepted: %d", status)
	}
	status, out = invoke(t, p, "banks.set", `{"bank":"homelab","enabled":true}`)
	if bound, _ := out["binding"].(map[string]any); status != 200 || bound["bank"] != "homelab" || bound["enabled"] != true {
		t.Fatalf("banks.set = %d %v", status, out)
	}
	select {
	case <-p.wake:
	default:
		t.Fatal("binding did not wake reconciliation")
	}
	if err := fresh.claim("workspace", "homelab"); err != nil {
		t.Fatal(err)
	}
	if status, out := invoke(t, p, "banks.set", `{"bank":"homelab","enabled":false}`); status != 200 || out["binding"].(map[string]any)["enabled"] != false {
		t.Fatalf("disable after export = %d %v", status, out)
	}
}

func TestBankActionsRefuseRemapAfterExportAndUnconfiguredPlugin(t *testing.T) {
	eng, _, _ := engineFixture(t)
	client := bankServer(t, `{"banks":[{"bank_id":"bank"},{"bank_id":"other"}],"total":2,"limit":1000,"offset":0}`)
	p := &hindsightPlugin{engine: eng, client: client, wake: make(chan struct{}, 1)}
	if status, out := invoke(t, p, "banks.set", `{"bank":"other","enabled":true}`); status != http.StatusConflict || out["error"] == "" {
		t.Fatalf("remap after export = %d %v", status, out)
	}
	if status, _ := invoke(t, &hindsightPlugin{}, "banks.get", ""); status != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured plugin status %d", status)
	}
}

func TestBindingsFileRejectsTampering(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bindings.json"), []byte(`{"a":{"bank":"x","enabled":true,"exported":true},"b":{"bank":"x","enabled":true,"exported":false}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openBindings(dir, nil); err == nil {
		t.Fatal("bindings file with a shared bank was accepted")
	}
}

/* pagedBankServer has 1,000 decoys matching "dev" before the exact "dev" bank on the second page. */
func pagedBankServer(t *testing.T, puts *[]string) *hindsightClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			*puts = append(*puts, r.URL.EscapedPath())
			fmt.Fprint(w, `{}`)
			return
		}
		if r.URL.Query().Get("q") == "" {
			fmt.Fprint(w, `{"banks":[],"total":1001,"limit":1000,"offset":0}`)
			return
		}
		var banks []string
		if r.URL.Query().Get("offset") == "0" {
			for i := range 1000 {
				banks = append(banks, fmt.Sprintf(`{"bank_id":"dev-%04d"}`, i))
			}
		} else {
			banks = []string{`{"bank_id":"dev"}`}
		}
		fmt.Fprintf(w, `{"banks":[%s],"total":1001,"limit":1000,"offset":%s}`, strings.Join(banks, ","), r.URL.Query().Get("offset"))
	}))
	t.Cleanup(server.Close)
	return testHindsightClient(t, server)
}

func TestBankLookupSeesPastTheFirstPage(t *testing.T) {
	eng, _, _ := engineFixture(t)
	var puts []string
	p := &hindsightPlugin{engine: eng, client: pagedBankServer(t, &puts), wake: make(chan struct{}, 1)}
	if status, _ := invoke(t, p, "banks.create", `{"bank":"dev"}`); status != http.StatusConflict || len(puts) != 0 {
		t.Fatalf("existing bank past the first page was reset: %d %v", status, puts)
	}
	if status, out := invoke(t, p, "banks.set", `{"bank":"dev","enabled":true}`); status != http.StatusConflict || !strings.Contains(out["error"].(string), "already exported") {
		t.Fatalf("bank past the first page was not found: %d %v", status, out)
	}
}

func TestDisableWorksWhileHindsightIsDown(t *testing.T) {
	eng, _, _ := engineFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer server.Close()
	p := &hindsightPlugin{engine: eng, client: testHindsightClient(t, server), wake: make(chan struct{}, 1)}
	status, out := invoke(t, p, "banks.set", `{"bank":"bank","enabled":false}`)
	if bound, _ := out["binding"].(map[string]any); status != http.StatusOK || bound["enabled"] != false || out["unavailable"] != true {
		t.Fatalf("disable during outage = %d %v", status, out)
	}
	if eng.bindings.enabledBank("workspace") != "" {
		t.Fatal("workspace still enabled")
	}
	if status, out := invoke(t, p, "banks.get", ""); status != http.StatusOK || out["binding"] == nil {
		t.Fatalf("binding hidden during outage: %d %v", status, out)
	}
	if status, _ := invoke(t, p, "banks.set", `{"bank":"elsewhere","enabled":true}`); status != http.StatusBadGateway {
		t.Fatalf("new bank accepted without a lookup: %d", status)
	}
}

func TestDisableDuringFetchStopsExportAndClaim(t *testing.T) {
	eng, src, mem := engineFixture(t)
	if err := eng.bindings.set("fresh", "fresh-bank", true); err != nil {
		t.Fatal(err)
	}
	src.doc.Metadata["workspace_id"] = "fresh"
	src.onDocument = func() {
		if err := eng.bindings.set("fresh", "fresh-bank", false); err != nil {
			t.Error(err)
		}
	}
	if _, err := eng.ReconcileNext(context.Background(), "fresh"); err == nil {
		t.Fatal("disabled workspace reported a clean export")
	}
	if len(mem.calls) != 0 {
		t.Fatalf("disabled workspace was sent to Hindsight: %d calls", len(mem.calls))
	}
	if got, _ := eng.bindings.get("fresh"); got.Exported {
		t.Fatal("disabled workspace was claimed as exported")
	}
}
