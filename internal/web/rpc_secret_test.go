package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/turygo/cd211/internal/rpckey"
)

func generateRPCSecretThroughUI(t *testing.T, fixture *webFixture) string {
	t.Helper()
	page := fixture.request(http.MethodGet, "/settings", nil, true)
	requireStatus(t, page, http.StatusOK)
	requireContains(t, page.Body.String(), `action="/settings/rpc-secret/generate"`)
	requireAbsent(t, page.Body.String(), "rpc_")

	response := fixture.post("/settings/rpc-secret/generate", nil)
	requireStatus(t, response, http.StatusSeeOther)
	if location := response.Header().Get("Location"); location != "/settings" {
		t.Fatalf("generate Location = %q, want /settings", location)
	}
	page = fixture.request(http.MethodGet, response.Header().Get("Location"), nil, true)
	requireStatus(t, page, http.StatusOK)
	_, remainder, ok := strings.Cut(page.Body.String(), `data-copy-value="rpc_`)
	if !ok {
		t.Fatal("settings page omitted saved aria2 RPC secret")
	}
	value, _, ok := strings.Cut(remainder, `"`)
	if !ok {
		t.Fatal("settings page has an incomplete saved aria2 RPC secret")
	}
	return "rpc_" + value
}

func TestRPCSecretSettingsRecoversMaskedKeyOnRepeatedVisits(t *testing.T) {
	fixture := newWebFixture(t)
	secret := generateRPCSecretThroughUI(t, fixture)
	info, err := fixture.store.GetRPCSecret(context.Background())
	if err != nil {
		t.Fatalf("GetRPCSecret(): %v", err)
	}
	for range 2 {
		page := fixture.request(http.MethodGet, "/settings", nil, true)
		requireStatus(t, page, http.StatusOK)
		if got := page.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("settings Cache-Control = %q, want no-store", got)
		}
		body := page.Body.String()
		requireContains(t, body, `data-copy-value="`+secret+`"`, `data-credential-value>`+info.Hint+`</code>`, `aria-pressed="false" aria-controls="rpc-secret-value"`, `action="/settings/rpc-secret/revoke"`)
		requireAbsent(t, body, `>`+secret+`<`, `title="`+secret+`"`, tr(LangEN).RPCSecretSecretUnavailable, "qbt_api_key")
	}
}

func TestRPCSecretGenerateWhenPresentConflicts(t *testing.T) {
	fixture := newWebFixture(t)
	generateRPCSecretThroughUI(t, fixture)
	response := fixture.post("/settings/rpc-secret/generate", nil)
	requireStatus(t, response, http.StatusConflict)
}

func TestRPCSecretRevokeDisablesAndIsIdempotent(t *testing.T) {
	fixture := newWebFixture(t)
	generateRPCSecretThroughUI(t, fixture)
	response := fixture.post("/settings/rpc-secret/revoke", url.Values{"expected_version": {"0"}})
	requireStatus(t, response, http.StatusSeeOther)
	location := response.Header().Get("Location")
	if location != "/settings?rpc-secret-revoked=1" {
		t.Errorf("revoke Location = %q, want qbt notice", location)
	}
	if _, err := fixture.store.GetRPCSecret(context.Background()); !errors.Is(err, rpckey.ErrNotFound) {
		t.Errorf("GetRPCSecret() after revoke = %v, want rpckey.ErrNotFound", err)
	}
	page := fixture.request(http.MethodGet, location, nil, true)
	requireStatus(t, page, http.StatusOK)
	requireContains(t, page.Body.String(), tr(LangEN).RPCSecretRevoked, `action="/settings/rpc-secret/generate"`)
	requireAbsent(t, page.Body.String(), "rpc_")
	idempotent := fixture.post("/settings/rpc-secret/revoke", url.Values{"expected_version": {"0"}})
	requireStatus(t, idempotent, http.StatusSeeOther)
}

func TestRPCSecretActionsRequireAuthAndCSRF(t *testing.T) {
	fixture := newWebFixture(t)
	anonymous := fixture.request(http.MethodPost, "/settings/rpc-secret/generate", url.Values{}, false)
	requireStatus(t, anonymous, http.StatusSeeOther)
	forbidden := fixture.request(http.MethodPost, "/settings/rpc-secret/generate", url.Values{"csrf_token": {"wrong"}}, true)
	requireStatus(t, forbidden, http.StatusForbidden)
	if _, err := fixture.store.GetRPCSecret(context.Background()); !errors.Is(err, rpckey.ErrNotFound) {
		t.Errorf("CSRF-rejected generate created qbt key: %v", err)
	}
}

func TestRPCSecretRotateRouteRemoved(t *testing.T) {
	fixture := newWebFixture(t)
	response := fixture.post("/settings/rpc-secret/rotate", url.Values{"expected_version": {"0"}})
	requireStatus(t, response, http.StatusNotFound)
	requireContains(t, response.Body.String(), "Not Found\n")
}
