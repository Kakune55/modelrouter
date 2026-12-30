package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"modelrouter/internal/config"
	"modelrouter/internal/metrics"
	"modelrouter/internal/router"
)

type recordingEventExporter struct {
	events []metrics.Event
}

func (e *recordingEventExporter) Record(event metrics.Event) {
	e.events = append(e.events, event)
}

func TestUpstreamIdleConnectionExpiresBeforeVLLM(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Peer", r.RemoteAddr)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	h := NewHandler(nil, nil)
	defer h.Close()
	if h.client.Transport == nil || h.client.Transport == http.DefaultTransport || h.client.Timeout != 0 {
		t.Fatal("expected a private upstream transport without a client deadline")
	}
	peer := func() string {
		t.Helper()
		resp, err := h.client.Post(up.URL, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		return resp.Header.Get("X-Peer")
	}
	first := peer()
	if peer() != first {
		t.Fatal("expected immediate connection reuse")
	}
	time.Sleep(4 * time.Second)
	if peer() == first {
		t.Fatal("connection still reused near vLLM's 5s idle timeout")
	}
}

func TestBackendFallbackRebuildsMergedRequest(t *testing.T) {
	type object = map[string]any
	type attempt struct {
		path    string
		payload object
	}
	seen := make(chan attempt, 3)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload object
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		seen <- attempt{r.URL.Path, payload}
		if strings.HasPrefix(r.URL.Path, "/primary") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(503)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	primary := []config.EndpointConfig{{Name: "replica", BaseURL: up.URL + "/primary-1", RequestOverrides: object{"primary_only": true}}, {Name: "second", BaseURL: up.URL + "/primary-2"}}
	backup := config.EndpointConfig{Name: "replica", BaseURL: up.URL + "/backup", Model: "actual", RequestDefaults: object{"options": object{"ep": true, "priority": "endpoint", "array": []any{"endpoint"}}}, RequestOverrides: object{"policy": object{"ep": true, "priority": "endpoint"}, "replace": nil}}
	g := config.RouteGroupConfig{Strategy: config.StrategyFirstAvailable, PassiveHealth: config.PassiveHealthConfig{Enabled: true}, RequestDefaults: object{"options": object{"group": true, "priority": "group"}, "stream_options": object{"group": true}}, RequestOverrides: object{"policy": object{"group": true, "priority": "group"}, "replace": object{"group": true}}, Backends: []config.BackendRefConfig{
		{Backend: "primary", RequestOverrides: object{"primary_ref": true}},
		{Backend: "backup", RequestDefaults: object{"options": object{"priority": "ref", "ref": true}}, RequestOverrides: object{"policy": object{"priority": "ref", "ref": true, "array": []any{"ref"}}}},
	}}
	cfg := &config.Config{
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "g"}, "plain": {RouteGroup: "other"}},
		RouteGroups: map[string]config.RouteGroupConfig{"g": g, "other": {Backends: []config.BackendRefConfig{{Backend: "backup"}}}},
		Backends:    map[string]config.BackendConfig{"primary": {Endpoints: primary}, "backup": {Endpoints: []config.EndpointConfig{backup}}},
		Features:    config.FeaturesConfig{AutoIncludeStreamUsage: true},
	}
	before, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store := router.NewStore(cfg)
	exporter := &recordingEventExporter{}
	h := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)
	defer h.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","stream":true,"options":{"client":true,"array":["client"]},"replace":{"client":true},"policy":{"client":true,"priority":"client","array":["client"]}}`))
	w := httptest.NewRecorder()
	h.ChatCompletions(w, req)
	if w.Code != 200 || len(seen) != 3 {
		t.Fatalf("status=%d attempts=%d", w.Code, len(seen))
	}
	first, second, last := <-seen, <-seen, <-seen
	if first.path != "/primary-1/chat/completions" || second.path != "/primary-2/chat/completions" || last.path != "/backup/chat/completions" {
		t.Fatalf("unexpected fallback order: %s, %s, %s", first.path, second.path, last.path)
	}
	if first.payload["primary_only"] != true || second.payload["primary_only"] != nil || second.payload["primary_ref"] != true {
		t.Fatalf("replica overlay leaked: %v %v", first.payload, second.payload)
	}
	want := object{"model": "actual", "stream": true, "stream_options": object{"group": true, "include_usage": true}, "options": object{"ep": true, "group": true, "ref": true, "client": true, "priority": "ref", "array": []any{"client"}}, "policy": object{"ep": true, "group": true, "ref": true, "client": true, "priority": "ref", "array": []any{"ref"}}, "replace": object{"group": true}}
	if !reflect.DeepEqual(last.payload, want) {
		t.Fatalf("backup body = %#v, want %#v", last.payload, want)
	}
	w = httptest.NewRecorder()
	h.ChatCompletions(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"plain"}`)))
	if w.Code != 200 || len(seen) != 1 {
		t.Fatalf("plain model: status %d, attempts %d", w.Code, len(seen))
	}
	want = object{"model": "actual", "options": backup.RequestDefaults["options"], "policy": backup.RequestOverrides["policy"], "replace": nil}
	if got := (<-seen).payload; !reflect.DeepEqual(got, want) {
		t.Fatalf("group overlays leaked into plain model: got %#v want %#v", got, want)
	}
	after, _ := json.Marshal(cfg)
	if string(before) != string(after) {
		t.Fatal("request mutated the shared configuration")
	}
	if e := exporter.events[0]; e.Backend != "backup" || e.Endpoint != "replica" || e.RetryCount != 2 || e.UpstreamModel != "actual" {
		t.Fatalf("misattributed event: %+v", e)
	}
	for _, item := range store.Get().Health() {
		if item.Cooling != (item.Backend == "primary") || item.Inflight != 0 || item.BackendInflight != 0 || item.RefInflight != 0 {
			t.Fatalf("incorrect status after fallback: %+v", item)
		}
	}
}

func TestForwardIsolatesClientCredentials(t *testing.T) {
	seen := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		_, _ = io.WriteString(w, `{}`)
	}))
	defer up.Close()
	h := NewHandler(nil, nil)
	defer h.Close()

	// Reuse the incoming request as in a fallback to another endpoint.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Add("Authorization", "Bearer client")
	req.Header.Add("Authorization", "Bearer second")
	req.Header.Set("X-API-KEY", "client-key")
	req.Header.Set("X-Request-ID", "test-id")
	before := req.Header.Clone()
	for _, tc := range []struct {
		path, apiKey string
		headers      map[string]string
		wantAuth     []string
		wantKey      []string
	}{
		{path: "/chat/completions", apiKey: "upstream", headers: map[string]string{"Authorization": "override"}, wantAuth: []string{"Bearer upstream"}},
		{path: "/chat/completions"},
		{path: "/embeddings"},
		{path: "/embeddings", headers: map[string]string{"Authorization": "custom", "X-Api-Key": "provider"}, wantAuth: []string{"custom"}, wantKey: []string{"provider"}},
	} {
		ep := config.EndpointConfig{BaseURL: up.URL, APIKey: tc.apiKey, Headers: tc.headers}
		_, err := h.forward(httptest.NewRecorder(), req, []byte(`{}`), 0, 5*time.Second, 1024, ep, tc.path, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		got := <-seen
		if !reflect.DeepEqual(got.Values("Authorization"), tc.wantAuth) || !reflect.DeepEqual(got.Values("X-Api-Key"), tc.wantKey) {
			t.Errorf("%s: unexpected upstream credentials", tc.path)
		}
		if got.Get("X-Request-ID") != "test-id" || !reflect.DeepEqual(req.Header, before) {
			t.Fatal("lost request ID or mutated client headers")
		}
	}
}

func TestChatCompletionsProxiesRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected upstream path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer upstream-key" {
			t.Fatalf("unexpected authorization header: %s", got)
		}
		if got := r.Header.Get("X-Provider-Project"); got != "project-a" {
			t.Fatalf("unexpected custom header: %s", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"choices": []any{},
			"usage": map[string]int{
				"prompt_tokens":     3,
				"completion_tokens": 4,
				"total_tokens":      7,
			},
		})
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{
					Name:    "upstream",
					BaseURL: upstream.URL,
					APIKey:  "upstream-key",
					Headers: map[string]string{
						"Authorization":      "Bearer custom-key",
						"X-Provider-Project": "project-a",
					},
				},
			},
		},
		},
	})
	recorder := metrics.NewRecorder()
	exporter := &recordingEventExporter{}
	handler := NewHandler(store, recorder).WithMetricsExporter(exporter)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	stats := recorder.Snapshot()
	if len(stats.Items) != 1 {
		t.Fatalf("expected one stats item, got %d", len(stats.Items))
	}
	if stats.Items[0].TotalTokens != 7 {
		t.Fatalf("total tokens = %d", stats.Items[0].TotalTokens)
	}
	if len(exporter.events) != 1 {
		t.Fatalf("exported events = %+v", exporter.events)
	}
	if event := exporter.events[0]; event.Client != "anonymous" || event.Model != "demo" || event.UpstreamModel != "demo" ||
		event.Endpoint != "upstream" || event.APIEndpoint != "/v1/chat/completions" || event.TotalTokens != 7 || event.CompletedAt.IsZero() {
		t.Fatalf("exported event = %+v", event)
	}
}

func TestEmbeddingsProxiesRequest(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Fatalf("unexpected upstream path: %s", r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if req["model"] != "upstream-embedding-model" {
			t.Fatalf("model was not rewritten: %+v", req)
		}
		if got := r.Header.Get("X-Provider-Project"); got != "project-a" {
			t.Fatalf("unexpected custom header: %s", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []any{},
			"usage": map[string]int{
				"prompt_tokens": 5,
				"total_tokens":  5,
			},
		})
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"embedding-demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{
					Name:    "upstream",
					BaseURL: upstream.URL,
					Model:   "upstream-embedding-model",
					Headers: map[string]string{
						"X-Provider-Project": "project-a",
					},
				},
			},
		},
		},
	})
	recorder := metrics.NewRecorder()
	handler := NewHandler(store, recorder)

	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"embedding-demo","input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	handler.Embeddings(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	stats := recorder.Snapshot()
	if len(stats.Items) != 1 {
		t.Fatalf("expected one stats item, got %d", len(stats.Items))
	}
	if stats.Items[0].PromptTokens != 5 || stats.Items[0].TotalTokens != 5 {
		t.Fatalf("stats item = %+v", stats.Items[0])
	}
}

func TestChatCompletionsRejectsMissingAPIKey(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client", Key: "secret", AccessGroup: "group-a"},
			},
		},
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	exporter := &recordingEventExporter{}
	handler := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if len(exporter.events) != 1 || exporter.events[0].StatusCode != http.StatusUnauthorized ||
		exporter.events[0].Endpoint != "" || exporter.events[0].CompletedAt.IsZero() {
		t.Fatalf("unauthorized events = %+v", exporter.events)
	}
}

func TestChatCompletionsRejectsDisallowedModel(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {AllowedModels: []string{"allowed"}},
		},
		Models: map[string]config.ModelConfig{
			"blocked": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	exporter := &recordingEventExporter{}
	handler := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"blocked","messages":[]}`))
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if len(exporter.events) != 1 || exporter.events[0].StatusCode != http.StatusForbidden ||
		exporter.events[0].Model != "blocked" || exporter.events[0].RouteGroup != "group" || exporter.events[0].Endpoint != "" {
		t.Fatalf("forbidden events = %+v", exporter.events)
	}
}

func TestChatCompletionsRewritesUpstreamModel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var req struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if req.Model != "Provider/RealModel" {
			t.Fatalf("upstream model = %q", req.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"public-model": {
				RouteGroup: "group",
			},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", Model: "Provider/RealModel", BaseURL: upstream.URL},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"public-model","messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestChatCompletionsAppliesEndpointRequestOverrides(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if req["model"] != "Provider/RealModel" {
			t.Fatalf("request_overrides should not override mapped model: %+v", req)
		}
		if req["temperature"] != 0.7 {
			t.Fatalf("temperature was not overridden: %+v", req)
		}
		if req["top_p"] != 0.8 {
			t.Fatalf("top_p was not overridden: %+v", req)
		}
		if req["top_k"] != float64(20) {
			t.Fatalf("top_k was not added: %+v", req)
		}
		kwargs, ok := req["chat_template_kwargs"].(map[string]any)
		if !ok || kwargs["enable_thinking"] != false {
			t.Fatalf("chat_template_kwargs was not overridden: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"public-model": {
				RouteGroup: "group",
			},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{
					Name:    "upstream",
					Model:   "Provider/RealModel",
					BaseURL: upstream.URL,
					RequestOverrides: map[string]any{
						"model":       "Ignored/OverrideModel",
						"temperature": 0.7,
						"top_p":       0.8,
						"top_k":       20,
						"chat_template_kwargs": map[string]any{
							"enable_thinking": false,
						},
					},
				},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"public-model","messages":[],"temperature":1.2,"top_p":1}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestChatCompletionsAppliesEndpointRequestDefaults(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if req["model"] != "Provider/RealModel" {
			t.Fatalf("request_defaults should not override mapped model: %+v", req)
		}
		if req["temperature"] != float64(1.2) {
			t.Fatalf("temperature default should not override client value: %+v", req)
		}
		if req["top_p"] != 0.8 {
			t.Fatalf("top_p default was not added: %+v", req)
		}
		if req["top_k"] != float64(20) {
			t.Fatalf("request_overrides should override request_defaults: %+v", req)
		}
		kwargs, ok := req["chat_template_kwargs"].(map[string]any)
		if !ok || kwargs["enable_thinking"] != false {
			t.Fatalf("chat_template_kwargs default was not added: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"public-model": {
				RouteGroup: "group",
			},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{
					Name:    "upstream",
					Model:   "Provider/RealModel",
					BaseURL: upstream.URL,
					RequestDefaults: map[string]any{
						"model":       "Ignored/DefaultModel",
						"temperature": 0.7,
						"top_p":       0.8,
						"top_k":       10,
						"chat_template_kwargs": map[string]any{
							"enable_thinking": false,
						},
					},
					RequestOverrides: map[string]any{
						"top_k": 20,
					},
				},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"public-model","messages":[],"temperature":1.2}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestEndpointModelOverridesModelUpstreamModel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var req struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if req.Model != "Endpoint/Model" {
			t.Fatalf("upstream model = %q", req.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"public-model": {
				RouteGroup:    "group",
				UpstreamModel: "Model/Default",
			},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", Model: "Endpoint/Model", BaseURL: upstream.URL},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"public-model","messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestChatCompletionsSkipsEndpointAtMaxConcurrency(t *testing.T) {
	firstCalled := false
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalled = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer first.Close()

	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer second.Close()

	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: first.URL, MaxConcurrency: 1},
				{Name: "second", BaseURL: second.URL},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	if !route.Endpoint.TryAcquire("", 0) {
		t.Fatal("failed to pre-acquire first endpoint")
	}
	defer route.Endpoint.Release("")

	handler := NewHandler(store, metrics.NewRecorder())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if firstCalled {
		t.Fatal("first endpoint should have been skipped")
	}
}

func TestChatCompletionsSkipsEndpointAtClientConcurrencyLimit(t *testing.T) {
	firstCalled := false
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalled = true
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer first.Close()

	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer second.Close()

	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client-a", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {
				RateLimit: config.RateLimitConfig{MaxConcurrencyPerEndpoint: 1},
			},
		},
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "group"}},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: first.URL},
				{Name: "second", BaseURL: second.URL},
			},
		},
		},
	})
	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	if !route.Endpoint.TryAcquire("client-a", 1) {
		t.Fatal("failed to pre-acquire first endpoint")
	}
	defer route.Endpoint.Release("client-a")

	handler := NewHandler(store, metrics.NewRecorder())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()
	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if firstCalled {
		t.Fatal("first endpoint should have been skipped")
	}
}

func TestChatCompletionsReturnsRateLimitWhenAllClientEndpointQuotasAreFull(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client-a", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {
				RateLimit: config.RateLimitConfig{MaxConcurrencyPerEndpoint: 1},
			},
		},
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "group"}},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: "http://127.0.0.1"},
				{Name: "second", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	for endpoint := range route.Candidates() {
		if !endpoint.TryAcquire("client-a", 1) {
			t.Fatalf("failed to pre-acquire endpoint %s", endpoint.Name)
		}
		defer endpoint.Release("client-a")
	}

	exporter := &recordingEventExporter{}
	handler := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()
	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusTooManyRequests || len(exporter.events) != 1 {
		t.Fatalf("status = %d events = %+v", rr.Code, exporter.events)
	}
	if event := exporter.events[0]; event.Endpoint != "" || event.UpstreamModel != "" || event.RetryCount != 0 {
		t.Fatalf("limited event = %+v", event)
	}
}

func TestClientLimitStatusIncludesEndpointInflight(t *testing.T) {
	cfg := &config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client-a", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {
				RateLimit: config.RateLimitConfig{MaxConcurrencyPerEndpoint: 4},
			},
		},
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "group"}},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{{Name: "first", BaseURL: "http://first"}},
		},
		},
	}
	store := router.NewStore(cfg)
	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	if !route.Endpoint.TryAcquire("client-a", 4) {
		t.Fatal("failed to acquire endpoint")
	}
	defer route.Endpoint.Release("client-a")

	items, ok := NewHandler(store, metrics.NewRecorder()).ClientLimitStatus().([]clientLimitStatus)
	if !ok || len(items) != 1 {
		t.Fatalf("limit status = %+v", items)
	}
	if items[0].MaxConcurrencyPerEndpoint != 4 || len(items[0].EndpointInflight) != 1 {
		t.Fatalf("limit status = %+v", items[0])
	}
	endpoint := items[0].EndpointInflight[0]
	if endpoint.RouteGroup != "group" || endpoint.Endpoint != "first" || endpoint.Inflight != 1 {
		t.Fatalf("endpoint inflight = %+v", endpoint)
	}
}

func TestChatCompletionsDoesNotInventEndpointWhenAllAreConcurrencyLimited(t *testing.T) {
	store := router.NewStore(&config.Config{
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "group"}},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: "http://127.0.0.1", MaxConcurrency: 1},
				{Name: "second", BaseURL: "http://127.0.0.1", MaxConcurrency: 1},
			},
		},
		},
	})
	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	for endpoint := range route.Candidates() {
		if !endpoint.TryAcquire("", 0) {
			t.Fatalf("failed to pre-acquire endpoint %s", endpoint.Name)
		}
		defer endpoint.Release("")
	}

	exporter := &recordingEventExporter{}
	handler := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	rr := httptest.NewRecorder()
	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusTooManyRequests || len(exporter.events) != 1 {
		t.Fatalf("status = %d events = %+v", rr.Code, exporter.events)
	}
	if event := exporter.events[0]; event.Endpoint != "" || event.UpstreamModel != "" || event.RetryCount != 0 {
		t.Fatalf("limited event = %+v", event)
	}
}

func TestChatCompletionsAttributesTransportFailureToLastAttempt(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	firstURL := first.URL
	first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	secondURL := second.URL
	second.Close()

	store := router.NewStore(&config.Config{
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "group"}},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: firstURL},
				{Name: "second", BaseURL: secondURL},
			},
		},
		},
	})
	exporter := &recordingEventExporter{}
	handler := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	rr := httptest.NewRecorder()
	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusBadGateway || len(exporter.events) != 1 {
		t.Fatalf("status = %d events = %+v", rr.Code, exporter.events)
	}
	if event := exporter.events[0]; event.Endpoint != "second" || event.RetryCount != 1 {
		t.Fatalf("transport failure event = %+v", event)
	}
}

func TestChatCompletionsFallsBackOnBufferedUpstreamFailure(t *testing.T) {
	firstCalled := false
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalled = true
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream failed"}}`))
	}))
	defer first.Close()

	secondCalled := false
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer second.Close()

	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client-a", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {
				RateLimit: config.RateLimitConfig{MaxConcurrencyPerEndpoint: 1},
			},
		},
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: first.URL},
				{Name: "second", BaseURL: second.URL},
			},
		},
		},
	})
	exporter := &recordingEventExporter{}
	handler := NewHandler(store, metrics.NewRecorder()).WithMetricsExporter(exporter)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if !firstCalled || !secondCalled {
		t.Fatalf("firstCalled=%v secondCalled=%v", firstCalled, secondCalled)
	}
	if strings.Contains(rr.Body.String(), "upstream failed") {
		t.Fatalf("response should come from fallback endpoint: %s", rr.Body.String())
	}
	if len(exporter.events) != 1 {
		t.Fatalf("exported events = %+v", exporter.events)
	}
	event := exporter.events[0]
	if event.Endpoint != "second" || event.RetryCount != 1 || event.UpstreamDuration <= 0 {
		t.Fatalf("fallback metrics = %+v", event)
	}
	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	for endpoint := range route.Candidates() {
		if !endpoint.TryAcquire("client-a", 1) {
			t.Fatalf("endpoint %s quota was not released", endpoint.Name)
		}
		endpoint.Release("client-a")
	}
}

func TestChatCompletionsFallsBackWhenUpstreamResponseBodyTooLarge(t *testing.T) {
	firstCalled := false
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"padding":"too-large"}`))
	}))
	defer first.Close()

	secondCalled := false
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer second.Close()

	store := router.NewStore(&config.Config{
		HTTP: config.HTTPConfig{MaxResponseBodyBytes: 20},
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "first", BaseURL: first.URL},
				{Name: "second", BaseURL: second.URL},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	if !firstCalled || !secondCalled {
		t.Fatalf("firstCalled=%v secondCalled=%v", firstCalled, secondCalled)
	}
	if strings.Contains(rr.Body.String(), "too-large") {
		t.Fatalf("response should come from fallback endpoint: %s", rr.Body.String())
	}
}

func TestChatCompletionsWritesUsageLogWhenEnabled(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	store := router.NewStore(&config.Config{
		UsageLog: config.UsageLogConfig{Enabled: true, Dir: dir},
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: upstream.URL},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)
	handler.Close()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	files, err := filepath.Glob(filepath.Join(dir, "usage-*.jsonl"))
	if err != nil {
		t.Fatalf("glob usage logs: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("usage log files = %v", files)
	}
}

func TestChatCompletionsCapturesStreamingUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		streamOptions, ok := req["stream_options"].(map[string]any)
		if !ok || streamOptions["include_usage"] != true {
			t.Fatalf("stream_options.include_usage not injected: %+v", req["stream_options"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":3,\"total_tokens\":5}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	store := router.NewStore(&config.Config{
		Features: config.FeaturesConfig{AutoIncludeStreamUsage: true},
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: upstream.URL},
			},
		},
		},
	})
	recorder := metrics.NewRecorder()
	handler := NewHandler(store, recorder)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","stream":true,"messages":[]}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	stats := recorder.Snapshot()
	if stats.Summary.TotalTokens != 5 {
		t.Fatalf("total tokens = %d", stats.Summary.TotalTokens)
	}
	if !strings.Contains(rr.Body.String(), "data: [DONE]") {
		t.Fatalf("stream body missing DONE: %s", rr.Body.String())
	}
}

func TestForwardIdleTimeoutResetsWhenStreamingDataArrives(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, data := range []string{
			"data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"two\"}}]}\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, data)
			flusher.Flush()
			time.Sleep(60 * time.Millisecond)
		}
	}))
	defer upstream.Close()

	handler := NewHandler(router.NewStore(&config.Config{}), metrics.NewRecorder())
	defer handler.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo"}`))
	rr := httptest.NewRecorder()

	resp, err := handler.forward(rr, req, []byte(`{"model":"demo"}`), 100*time.Millisecond, 0, 64<<20, config.EndpointConfig{BaseURL: upstream.URL}, "/chat/completions", time.Now())
	if err != nil {
		t.Fatalf("forward() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if !strings.Contains(rr.Body.String(), "data: [DONE]") {
		t.Fatalf("stream body missing DONE: %s", rr.Body.String())
	}
}

func TestForwardIdleTimeoutWhileWaitingForUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()

	handler := NewHandler(router.NewStore(&config.Config{}), metrics.NewRecorder())
	defer handler.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo"}`))
	rr := httptest.NewRecorder()
	started := time.Now()

	_, err := handler.forward(rr, req, []byte(`{"model":"demo"}`), 50*time.Millisecond, 0, 64<<20, config.EndpointConfig{BaseURL: upstream.URL}, "/chat/completions", time.Now())
	if !errors.Is(err, errUpstreamIdleTimeout) {
		t.Fatalf("forward() error = %v, want %v", err, errUpstreamIdleTimeout)
	}
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("idle timeout took too long: %s", elapsed)
	}
}

func TestStreamingDetectsReasoningContentAsFirstToken(t *testing.T) {
	event := parseSSEEvent([]byte(`data: {"choices":[{"delta":{"reasoning_content":"thinking"}}]}`))
	if !event.HasContent {
		t.Fatal("expected reasoning_content to count as generated text")
	}

	roleOnly := parseSSEEvent([]byte(`data: {"choices":[{"delta":{"role":"assistant"}}]}`))
	if roleOnly.HasContent {
		t.Fatal("role-only delta should not count as generated text")
	}
}

func TestStreamingParsesMultiLineSSEDataEvent(t *testing.T) {
	event := parseSSEEvent([]byte("event: message\n" +
		"data: {\"choices\":[{\"delta\":{\n" +
		"data: \"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":3,\"total_tokens\":5}}\n"))

	if !event.HasContent {
		t.Fatal("expected multiline SSE data to count as generated text")
	}
	if !event.HasUsage || event.Usage.TotalTokens != 5 {
		t.Fatalf("usage = %+v hasUsage=%v", event.Usage, event.HasUsage)
	}
}

func TestChatCompletionsRejectsUnknownModel(t *testing.T) {
	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"missing"}`))
	rr := httptest.NewRecorder()

	handler.ChatCompletions(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestModelsListsConfiguredModels(t *testing.T) {
	store := router.NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"z-model": {RouteGroup: "group"},
			"a-model": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rr := httptest.NewRecorder()

	handler.Models(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}

	var resp modelsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Object != "list" {
		t.Fatalf("object = %s", resp.Object)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("model count = %d", len(resp.Data))
	}
	if resp.Data[0].ID != "a-model" || resp.Data[1].ID != "z-model" {
		t.Fatalf("models not sorted: %+v", resp.Data)
	}
}

func TestModelsFiltersByAPIKey(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {AllowedModels: []string{"a-model"}},
		},
		Models: map[string]config.ModelConfig{
			"z-model": {RouteGroup: "group"},
			"a-model": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()

	handler.Models(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}

	var resp modelsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "a-model" {
		t.Fatalf("models = %+v", resp.Data)
	}
}

func TestModelsRejectsInvalidAPIKey(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {AllowedModels: []string{"demo"}},
		},
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer wrong-secret")
	rr := httptest.NewRecorder()

	handler.Models(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
}

func TestModelsExcludesBlockedModels(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {BlockedModels: []string{"blocked-model"}},
		},
		Models: map[string]config.ModelConfig{
			"allowed-model": {RouteGroup: "group"},
			"blocked-model": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()

	handler.Models(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}

	var resp modelsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "allowed-model" {
		t.Fatalf("models = %+v", resp.Data)
	}
}

func TestModelsSupportsAccessPatterns(t *testing.T) {
	store := router.NewStore(&config.Config{
		Auth: config.AuthConfig{
			Enabled: true,
			Keys: []config.ClientKeyConfig{
				{Name: "client", Key: "secret", AccessGroup: "group-a"},
			},
		},
		AccessGroups: map[string]config.AccessGroupConfig{
			"group-a": {
				AllowedModels: []string{"qwen-*", "deepseek-r?"},
				BlockedModels: []string{"*-private", "qwen-bad"},
			},
		},
		Models: map[string]config.ModelConfig{
			"qwen-good":       {RouteGroup: "group"},
			"qwen-private":    {RouteGroup: "group"},
			"qwen-bad":        {RouteGroup: "group"},
			"deepseek-r1":     {RouteGroup: "group"},
			"deepseek-r10":    {RouteGroup: "group"},
			"unmatched-model": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "upstream", BaseURL: "http://127.0.0.1"},
			},
		},
		},
	})
	handler := NewHandler(store, metrics.NewRecorder())

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rr := httptest.NewRecorder()

	handler.Models(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}

	var resp modelsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	got := make([]string, 0, len(resp.Data))
	for _, model := range resp.Data {
		got = append(got, model.ID)
	}
	want := []string{"deepseek-r1", "qwen-good"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("models = %v, want %v", got, want)
	}
}
