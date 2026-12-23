package main

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

// catalogAccount is a read-only projection of one host credential. AuthIndex
// is intentionally omitted: it is a host lookup key, never an execution
// AuthID. Sensitive fields (email, file names, paths, status messages) stay
// inside the host and are not copied here.
type catalogAccount struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Label    string   `json:"label,omitempty"`
	Status   string   `json:"status"`
	Models   []string `json:"models,omitempty"`
}

// catalogResult is the read-only host catalog/account view shared with
// management endpoints. CatalogErr/AccountsErr are never exposed raw.
type hostAuthListResponse struct {
	Files []pluginapi.HostAuthFileEntry `json:"files"`
}

type catalogResult struct {
	Snapshot       router.CatalogSnapshot
	Models         []pluginapi.HostModelCatalogEntry
	Accounts       []catalogAccount
	AccountsStatus string // not_requested|available|unavailable
	Warnings       []router.Issue
	CatalogErr     error
	AccountsErr    error
}

// readCatalogSource reads host.model.catalog, host.auth.models and (when
// requested) host.auth.list into one read-only snapshot. Execution uses the
// same adapter, so dynamic matching and account restrictions see one view.
func readCatalogSource(host hostCaller, includeAccounts bool) catalogResult {
	res := catalogResult{AccountsStatus: "not_requested"}
	res.Snapshot.Available = false
	levelsByKey := map[string][]string{}
	levelsByModel := map[string][]string{}
	seenPair := map[string]bool{}
	addPair := func(provider, model string, levels []string) {
		provider = strings.TrimSpace(provider)
		model = strings.TrimSpace(model)
		if provider == "" || model == "" {
			return
		}
		key := provider + "\x00" + model
		if seenPair[key] {
			return
		}
		seenPair[key] = true
		res.Snapshot.Models = append(res.Snapshot.Models, router.CatalogModel{Provider: provider, Model: model, Levels: append([]string(nil), levels...)})
	}

	var cat pluginapi.HostModelCatalogResponse
	if err := host.Do(pluginabi.MethodHostModelCatalog, pluginapi.HostModelCatalogRequest{}, &cat, false); err != nil {
		res.CatalogErr = err
		res.Snapshot.Available = false
		res.Warnings = append(res.Warnings, router.Issue{Code: "catalog_unavailable", Message: "模型目录不可用"})
	} else {
		res.Snapshot.Available = true
		res.Models = append([]pluginapi.HostModelCatalogEntry(nil), cat.Models...)
		for _, entry := range cat.Models {
			var levels []string
			if entry.Thinking != nil {
				levels = append([]string(nil), entry.Thinking.Levels...)
			}
			if id := strings.TrimSpace(entry.ID); id != "" && len(levels) > 0 && len(levelsByModel[id]) == 0 {
				levelsByModel[id] = append([]string(nil), levels...)
			}
			for _, prov := range entry.Providers {
				p := strings.TrimSpace(prov)
				if p == "" {
					continue
				}
				key := p + "\x00" + strings.TrimSpace(entry.ID)
				if len(levels) > 0 && len(levelsByKey[key]) == 0 {
					levelsByKey[key] = append([]string(nil), levels...)
				}
				addPair(p, entry.ID, levels)
			}
		}
	}

	var authModels pluginapi.HostAuthModelsResponse
	authModelsErr := host.Do(pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{}, &authModels, false)
	if authModelsErr != nil {
		res.AccountsErr = authModelsErr
		if includeAccounts {
			res.AccountsStatus = "unavailable"
			res.Warnings = append(res.Warnings, router.Issue{Code: "accounts_unavailable", Message: "账号目录不可用"})
		}
	} else {
		// Provider/model pairs from credential registrations enrich (but do not
		// replace) the published catalog snapshot.
		for _, cred := range authModels.Credentials {
			prov := strings.TrimSpace(cred.Provider)
			if prov == "" {
				continue
			}
			for _, model := range cred.Models {
				m := strings.TrimSpace(model)
				if m == "" {
					continue
				}
				levels := levelsByKey[prov+"\x00"+m]
				if len(levels) == 0 {
					levels = levelsByModel[m]
				}
				addPair(prov, m, levels)
			}
		}
		if includeAccounts {
			var list hostAuthListResponse
			if err := host.Do(pluginabi.MethodHostAuthList, struct{}{}, &list, false); err != nil {
				res.AccountsErr = err
				res.AccountsStatus = "unavailable"
				res.Warnings = append(res.Warnings, router.Issue{Code: "accounts_unavailable", Message: "账号目录不可用"})
			} else {
				res.AccountsStatus = "available"
				byID := map[string]pluginapi.HostAuthFileEntry{}
				byIndex := map[string]pluginapi.HostAuthFileEntry{}
				for _, entry := range list.Files {
					if id := strings.TrimSpace(entry.ID); id != "" {
						byID[id] = entry
					}
					if idx := strings.TrimSpace(entry.AuthIndex); idx != "" {
						byIndex[idx] = entry
					}
				}
				for _, cred := range authModels.Credentials {
					id := strings.TrimSpace(cred.ID)
					if id == "" {
						continue
					}
					entry, ok := byID[id]
					if !ok {
						if e, okIdx := byIndex[strings.TrimSpace(cred.AuthIndex)]; okIdx {
							entry, ok = e, true
						}
					}
					acc := catalogAccount{
						ID:       id,
						Provider: strings.TrimSpace(cred.Provider),
						Label:    strings.TrimSpace(entry.Label),
						Status:   "unknown",
						Models:   append([]string(nil), cred.Models...),
					}
					if ok {
						if acc.Provider == "" {
							acc.Provider = strings.TrimSpace(entry.Provider)
						}
						acc.Status = catalogAccountStatus(entry)
					}
					res.Accounts = append(res.Accounts, acc)
				}
			}
		}
	}
	return res
}

func catalogAccountStatus(entry pluginapi.HostAuthFileEntry) string {
	status := strings.ToLower(strings.TrimSpace(entry.Status))
	if entry.Disabled || status == "disabled" {
		return "disabled"
	}
	if entry.Unavailable {
		return "unavailable"
	}
	switch status {
	case "", "active", "ready", "ok", "healthy", "available", "enabled":
		return "available"
	case "unavailable", "error", "failed", "expired", "invalid":
		return "unavailable"
	}
	return "unknown"
}

// executionCatalog returns the read-only snapshot used by real planning.
// A failed catalog read stays distinct from an available-but-empty catalog.
func executionCatalog(host hostCaller) router.CatalogSnapshot {
	res := readCatalogSource(host, false)
	return res.Snapshot
}
