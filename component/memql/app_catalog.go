package memql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
)

// AppCatalog is the signed-in person's view of the platform's app manifests.
type AppCatalog struct {
	UserID    string       `json:"userId"`
	Apps      []AppSummary `json:"apps"`
	Readable  []string     `json:"readable"`
	AccessKey string       `json:"accessKey"`
}

type AppSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AccessibleApps uses the same capability answers and navigation catalog as
// the OS, including per-organization visibility and its cache revision.
func (e *MemQLEngine) AccessibleApps(ctx context.Context) (AppCatalog, error) {
	ctx, failures := auth.ContextWithReadFailures(ctx)
	ctx = contextWithAccountScopeMemo(ctx, e)
	subject, ok := auth.SubjectFromContext(ctx)
	if !ok || subject.UserId == "" {
		return AppCatalog{}, errors.New("app discovery requires a person")
	}
	global := auth.EffectiveCapabilities(ctx, subject)
	organizations := e.ResolveOrganizationCapabilities(ctx, global)
	if err := failures.Err(); err != nil {
		return AppCatalog{}, err
	}
	catalog := appCatalogFor(global, organizations)
	catalog.UserID = subject.UserId
	return catalog, nil
}

func appCatalogFor(global []auth.Decision, organizations []OrganizationCapability) AppCatalog {
	readable := map[string]bool{}
	for _, d := range global {
		if d.Verb == auth.VerbRead && strings.HasPrefix(d.Resource, "app:") {
			readable[d.Resource] = d.Held
		}
	}
	// A per-organization answer supersedes the global answer. All three
	// reads (section, owning app, data) must hold in the same organization.
	byAccount := map[string]map[string]bool{}
	for _, d := range organizations {
		if d.Verb != auth.VerbRead {
			continue
		}
		if byAccount[d.AccountID] == nil {
			byAccount[d.AccountID] = map[string]bool{}
		}
		byAccount[d.AccountID][d.Resource] = d.Effect == auth.GrantAllow
		if strings.HasPrefix(d.Resource, "app:") {
			readable[d.Resource] = false
		}
	}
	for _, rights := range byAccount {
		if rights["data"] {
			for resource, held := range rights {
				door, _, _ := strings.Cut(resource, "/")
				if strings.HasPrefix(resource, "app:") && held && rights[door] {
					readable[resource] = true
				}
			}
		}
	}
	catalog := AppCatalog{Apps: []AppSummary{}, Readable: []string{}}
	for _, app := range filterNavigation(navigationApps(), func(resource string) bool { return readable[resource] }) {
		catalog.Apps = append(catalog.Apps, AppSummary{ID: app.ID, Name: app.Name})
	}
	for resource, held := range readable {
		if held && !strings.Contains(resource, "/") {
			catalog.Readable = append(catalog.Readable, resource)
		}
	}
	sort.Strings(catalog.Readable)
	// Both resolvers sort their decisions. Changes of account or action
	// access invalidate previously rendered records, even with the same apps.
	raw, _ := json.Marshal([]any{global, organizations})
	key := sha256.Sum256(raw)
	catalog.AccessKey = hex.EncodeToString(key[:])
	return catalog
}
