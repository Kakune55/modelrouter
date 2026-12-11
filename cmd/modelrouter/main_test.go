package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"modelrouter/internal/admin"
	"modelrouter/internal/config"
	"modelrouter/internal/metrics"
	"modelrouter/internal/proxy"
	"modelrouter/internal/router"
)

func TestBackendUpdateThroughAdminAndProxy(t *testing.T) {
	cfg, err := config.DecodeJSON([]byte(`{
		"models":{"direct":{"route_group":"a"},"biz":{"route_group":"b"}},
		"route_groups":{"a":{"strategy":"first_available","backends":[{"backend":"shared"}]},
		                "b":{"strategy":"first_available","backends":[{"backend":"shared"}]}},
		"backends":{"shared":{"endpoints":[{"name":"old","base_url":"http://unused.invalid/v1"}]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "new-model" || r.Header.Get("Authorization") != "Bearer test-secret" {
			http.Error(w, "unexpected forwarded request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"from-new-endpoint"}`)
	}))
	t.Cleanup(upstream.Close)
	path := filepath.Join(t.TempDir(), "test.json")
	store, recorder := router.NewStore(cfg), metrics.NewRecorder()
	p := proxy.NewHandler(store, recorder)
	t.Cleanup(p.Close)
	mux := routes(p, admin.NewHandler(store, recorder, path))
	request := func(method, url, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code/100 != 2 {
			t.Fatalf("%s %s: HTTP %d: %s", method, url, w.Code, w.Body.String())
		}
		return w
	}
	request("PUT", "/admin/backends/shared", fmt.Sprintf(`{"max_concurrency":3,"endpoints":[{"name":"new","model":"new-model","base_url":%q,"api_key":"test-secret"}]}`, upstream.URL))
	for _, model := range []string{"direct", "biz"} {
		resp := request("POST", "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[]}`, model))
		if !strings.Contains(resp.Body.String(), "from-new-endpoint") {
			t.Fatalf("%s: %s", model, resp.Body.String())
		}
	}
	if strings.Contains(request("GET", "/admin/backends/shared", "").Body.String(), "test-secret") {
		t.Fatal("backend API exposed credential")
	}
	saved, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := saved.Backends["shared"]; got.MaxConcurrency != 3 || len(got.Endpoints) != 1 || got.Endpoints[0].APIKey != "test-secret" {
		t.Fatal("updated backend not persisted intact")
	}
}
