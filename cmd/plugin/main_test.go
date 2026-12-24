package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestApplySnapshotKeepsOldOnInvalidConfig(t *testing.T) {
	isolatePluginState(t)
	good := []byte("enabled: true\ngroups:\n  - id: one\n    members: [m1]\n")
	snap1, err := applySnapshot(good)
	if err != nil {
		t.Fatalf("initial apply: %v", err)
	}
	if current.Load() != snap1 || snap1.revision == "" || snap1.intent == nil || snap1.continuity == nil {
		t.Fatalf("snapshot not published correctly")
	}
	rev1, gen1 := snap1.revision, snap1.generation
	bad := []byte("enabled: true\ngroups:\n  - id: one\n    unknownField: true\n")
	if _, err := applySnapshot(bad); err == nil {
		t.Fatal("invalid config unexpectedly applied")
	}
	if current.Load() != snap1 {
		t.Fatal("invalid config replaced the running snapshot")
	}
	if snap1.revision != rev1 || snap1.generation != gen1 {
		t.Fatal("failed apply mutated snapshot metadata")
	}
	oldGroups := snap1.engine.Groups()
	if len(oldGroups) != 1 || oldGroups[0].ID != "one" {
		t.Fatalf("old snapshot unusable: %+v", oldGroups)
	}
	next := []byte("enabled: true\ngroups:\n  - id: two\n    members: [m2]\n")
	snap2, err := applySnapshot(next)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if current.Load() != snap2 || snap2.generation <= gen1 || snap2.revision == rev1 {
		t.Fatalf("new snapshot not published as new generation")
	}
	if snap1.intent == snap2.intent || snap1.continuity == snap2.continuity {
		t.Fatal("new generation reused per-generation caches")
	}
	if g := snap1.engine.Groups(); len(g) != 1 || g[0].ID != "one" {
		t.Fatal("old snapshot changed after hot update")
	}
}

func TestApplySnapshotEmptyConfig(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot(nil)
	if err != nil {
		t.Fatalf("empty config: %v", err)
	}
	if !snap.cfg.Enabled || len(snap.engine.Groups()) != 0 {
		t.Fatalf("empty config snapshot=%+v", snap.cfg)
	}
}

func TestCatalogSourceProjectsAccountsAndFailures(t *testing.T) {
	h := &fakeHost{
		catalog: pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{{
			ID: "m", Providers: []string{"mock"}, Thinking: &pluginapi.HostModelCatalogThinking{Levels: []string{"low", "high"}},
		}}},
		authModels: pluginapi.HostAuthModelsResponse{Credentials: []pluginapi.HostAuthModels{
			{ID: "id-a", AuthIndex: "0", Provider: "mock", Models: []string{"m"}},
			{ID: "id-b", AuthIndex: "1", Provider: "mock", Models: []string{"m"}},
		}},
		authFiles: []pluginapi.HostAuthFileEntry{
			{ID: "id-a", AuthIndex: "0", Provider: "mock", Label: "账号 1", Status: "active"},
			{ID: "id-b", AuthIndex: "1", Provider: "mock", Label: "账号 2", Disabled: true, Email: "secret@example.com", Name: "file.json"},
		},
	}
	res := readCatalogSource(h, true)
	if !res.Snapshot.Available || res.AccountsStatus != "available" || len(res.Accounts) != 2 {
		t.Fatalf("catalog result=%+v", res)
	}
	if res.Snapshot.Models[0].Provider != "mock" || res.Snapshot.Models[0].Model != "m" || len(res.Snapshot.Models[0].Levels) != 2 {
		t.Fatalf("models=%+v", res.Snapshot.Models)
	}
	if res.Accounts[0].Label != "账号 1" || res.Accounts[0].Status != "available" || res.Accounts[1].Status != "disabled" {
		t.Fatalf("accounts=%+v", res.Accounts)
	}
	raw, _ := json.Marshal(res.Accounts)
	for _, forbidden := range []string{"secret@example.com", "file.json", "auth_index", "AuthIndex"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("account projection leaked %q: %s", forbidden, raw)
		}
	}
	resNoAcc := readCatalogSource(h, false)
	if resNoAcc.AccountsStatus != "not_requested" || len(resNoAcc.Accounts) != 0 {
		t.Fatalf("accounts should not be read by default: %+v", resNoAcc)
	}

	// Catalog failure is distinct from an available empty catalog.
	hFail := &fakeHost{catalogErr: errors.New("catalog down")}
	down := readCatalogSource(hFail, false)
	if down.Snapshot.Available || down.CatalogErr == nil {
		t.Fatalf("catalog failure misrepresented: %+v", down)
	}
	foundWarning := false
	for _, w := range down.Warnings {
		if w.Code == "catalog_unavailable" {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("missing catalog_unavailable warning: %+v", down.Warnings)
	}
	hEmpty := &fakeHost{}
	empty := readCatalogSource(hEmpty, false)
	if !empty.Snapshot.Available || len(empty.Snapshot.Models) != 0 || empty.CatalogErr != nil {
		t.Fatalf("empty catalog misrepresented: %+v", empty)
	}

	// Account callback failure is explicitly unavailable, never unrestricted.
	hAccFail := &fakeHost{authModelsErr: errors.New("auth down")}
	accDown := readCatalogSource(hAccFail, true)
	if accDown.AccountsStatus != "unavailable" || accDown.AccountsErr == nil {
		t.Fatalf("account failure misrepresented: %+v", accDown)
	}
}

func TestManagementRoutesAndRegistrationShape(t *testing.T) {
	routes := managementRoutes()
	if len(routes) != 7 {
		t.Fatalf("management routes=%v", routes)
	}
	res := registrationResult()
	data := res.Data.(map[string]any)
	if data["schema_version"] == nil || data["capabilities"] == nil {
		t.Fatalf("registration result=%+v", data)
	}
	caps, ok := data["capabilities"].(map[string]any)
	if !ok || caps["usage_plugin"] != true {
		t.Fatalf("usage consumer capability not advertised: %+v", data["capabilities"])
	}
}
