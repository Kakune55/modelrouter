package router

import (
	"slices"
	"sync"
	"testing"

	"modelrouter/internal/config"
)

func sharedConfig() *config.Config {
	return &config.Config{
		Models: map[string]config.ModelConfig{"small": {RouteGroup: "limited"}, "large": {RouteGroup: "regular"}},
		RouteGroups: map[string]config.RouteGroupConfig{
			"limited": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "shared", MaxConcurrency: 1}, {Backend: "backup"}}},
			"regular": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "shared"}, {Backend: "backup"}}},
		},
		Backends: map[string]config.BackendConfig{
			"shared": {MaxConcurrency: 2, Endpoints: []config.EndpointConfig{{Name: "one", MaxConcurrency: 1}, {Name: "two"}, {Name: "three"}}},
			"backup": {Endpoints: []config.EndpointConfig{{Name: "one"}}},
		},
	}
}

func pick(t *testing.T, store *Store, model string) *Route {
	t.Helper()
	route, err := store.Get().Pick(model, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return route
}

func TestSharedCapsAcrossGroupsAndReload(t *testing.T) {
	cfg := sharedConfig()
	store := NewStore(cfg)
	acquire := func(model, client, backend, name string) Candidate {
		t.Helper()
		for c := range pick(t, store, model).Candidates() {
			if c.TryAcquire(client, 1) {
				if c.Backend != backend || c.Name != name {
					t.Fatalf("%s: got %s/%s, want %s/%s", model, c.Backend, c.Name, backend, name)
				}
				return c
			}
		}
		t.Fatal("no capacity")
		return Candidate{}
	}
	one := acquire("small", "a", "shared", "one")
	store.Update(cfg)
	fallback := acquire("small", "b", "backup", "one") // ref is full, but shared still has capacity
	two := acquire("large", "b", "shared", "two")      // shared/one is full across groups
	other := acquire("large", "c", "backup", "one")    // shared backend is full, including shared/three
	if items := store.Get().ClientEndpointInflight("a"); len(items) != 1 || items[0].RouteGroup != "limited" || items[0].Backend != "shared" {
		t.Fatalf("client status duplicated or leaked: %+v", items)
	}
	for _, h := range store.Get().Health() {
		if h.Backend == "shared" && (h.BackendInflight != 2 || h.RefInflight != 1) {
			t.Fatalf("incorrect shared/ref totals: %+v", h)
		}
	}
	one.Release("a")
	fallback.Release("b")
	two.Release("b")
	other.Release("c")
	for _, h := range store.Get().Health() {
		if h.Inflight != 0 || h.BackendInflight != 0 || h.RefInflight != 0 {
			t.Fatalf("leaked capacity: %+v", h)
		}
	}
}

func TestConcurrentClientsCompeteAcrossGroups(t *testing.T) {
	cfg := sharedConfig()
	b := cfg.Backends["shared"]
	b.MaxConcurrency = 0
	b.Endpoints = []config.EndpointConfig{{Name: "shared-endpoint"}}
	cfg.Backends["shared"] = b
	store := NewStore(cfg)
	var wg sync.WaitGroup
	var granted [2]int
	var mu sync.Mutex
	for i := range 100 {
		wg.Go(func() {
			client := i % 2
			c := pick(t, store, []string{"large", "small"}[(i/2)%2]).Endpoint
			if c.TryAcquire([]string{"a", "b"}[client], 1) {
				mu.Lock()
				granted[client]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if granted != [2]int{1, 1} {
		t.Fatalf("per-client grants = %v", granted)
	}
}

func TestIndependentBalancerLevels(t *testing.T) {
	cfg := sharedConfig()
	g := cfg.RouteGroups["regular"]
	g.Strategy = config.StrategyWeightedRoundRobin
	g.Backends[0].Weight = 2
	cfg.RouteGroups["regular"] = g
	for name, b := range cfg.Backends {
		b.Strategy = config.StrategyRoundRobin
		b.Endpoints = []config.EndpointConfig{{Name: "one"}, {Name: "two"}}
		cfg.Backends[name] = b
	}
	s := NewStore(cfg)
	counts := map[[2]string]int{}
	for range 6 {
		c := pick(t, s, "large").Endpoint
		counts[[2]string{c.Backend, c.Name}]++
	}
	for _, name := range []string{"one", "two"} {
		if counts[[2]string{"shared", name}] != 2 || counts[[2]string{"backup", name}] != 1 {
			t.Fatalf("hierarchical distribution = %v", counts)
		}
	}
}

func TestSnapshotPick(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a"},
				{Name: "b", BaseURL: "http://b"},
			},
		},
		},
	})

	first, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() first error = %v", err)
	}
	second, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() second error = %v", err)
	}
	if first.Endpoint.Name == second.Endpoint.Name {
		t.Fatalf("round robin did not rotate: first=%s second=%s", first.Endpoint.Name, second.Endpoint.Name)
	}
}

func TestIPHashStableForSameIP(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyIPHash,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a"},
				{Name: "b", BaseURL: "http://b"},
			},
		},
		},
	})

	first, err := store.Get().Pick("demo", "10.0.0.5")
	if err != nil {
		t.Fatalf("Pick() first error = %v", err)
	}
	second, err := store.Get().Pick("demo", "10.0.0.5")
	if err != nil {
		t.Fatalf("Pick() second error = %v", err)
	}
	if first.Endpoint.Name != second.Endpoint.Name {
		t.Fatalf("ip hash changed endpoint: first=%s second=%s", first.Endpoint.Name, second.Endpoint.Name)
	}
}

func TestWeightedRoundRobinUsesEndpointWeights(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyWeightedRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a", Weight: 2},
				{Name: "b", BaseURL: "http://b", Weight: 1},
			},
		},
		},
	})

	counts := map[string]int{}
	for range 6 {
		route, err := store.Get().Pick("demo", "127.0.0.1")
		if err != nil {
			t.Fatalf("Pick() error = %v", err)
		}
		counts[route.Endpoint.Name]++
	}

	if counts["a"] != 4 || counts["b"] != 2 {
		t.Fatalf("counts = %+v", counts)
	}
}

func TestWeightedRoundRobinDeduplicatesFallbackCandidates(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyWeightedRoundRobin,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a", Weight: 3},
				{Name: "b", BaseURL: "http://b", Weight: 1},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	candidates := slices.Collect(route.Candidates())
	if len(candidates) != 2 {
		t.Fatalf("candidate count = %d, candidates = %+v", len(candidates), candidates)
	}
	if candidates[0].Name == candidates[1].Name {
		t.Fatalf("duplicate fallback candidate: %+v", candidates)
	}
}

func TestWeightedRandomReturnsAllCandidatesOnce(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyWeightedRandom,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a", Weight: 2},
				{Name: "b", BaseURL: "http://b", Weight: 1},
				{Name: "c", BaseURL: "http://c", Weight: 1},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	seen := map[string]bool{}
	for endpoint := range route.Candidates() {
		if seen[endpoint.Name] {
			t.Fatalf("duplicate candidate %q in %+v", endpoint.Name, slices.Collect(route.Candidates()))
		}
		seen[endpoint.Name] = true
	}
	if len(seen) != 3 {
		t.Fatalf("seen = %+v", seen)
	}
}

func TestPassiveHealthSkipsCoolingEndpoint(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}},
			PassiveHealth: config.PassiveHealthConfig{
				Enabled:          true,
				FailureThreshold: 1,
				CooldownSeconds:  60,
			},
		}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a"},
				{Name: "b", BaseURL: "http://b"},
			},
		},
		},
	})

	first, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() first error = %v", err)
	}
	if first.Endpoint.Name != "a" {
		t.Fatalf("first endpoint = %s", first.Endpoint.Name)
	}

	first.Endpoint.MarkFailure(502, nil)

	second, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() second error = %v", err)
	}
	if second.Endpoint.Name != "b" {
		t.Fatalf("second endpoint = %s", second.Endpoint.Name)
	}
}

func TestPassiveHealthReturnsErrorWhenAllEndpointsCooling(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}},
			PassiveHealth: config.PassiveHealthConfig{
				Enabled:          true,
				FailureThreshold: 1,
				CooldownSeconds:  60,
			},
		}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a"},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	route.Endpoint.MarkFailure(502, nil)

	if _, err := store.Get().Pick("demo", "127.0.0.1"); err == nil {
		t.Fatal("expected no available endpoint error")
	}
}

func TestHealthIncludesRecentEndpointStatus(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a"},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	route.Endpoint.MarkFailure(503, nil)

	health := store.Get().Health()
	if len(health) != 1 {
		t.Fatalf("health = %+v", health)
	}
	if health[0].LastStatusCode != 503 {
		t.Fatalf("last status = %d", health[0].LastStatusCode)
	}
	if health[0].LastError == "" || health[0].LastErrorUnix == 0 || health[0].LastFailureUnix == 0 {
		t.Fatalf("health item missing recent error fields: %+v", health[0])
	}

	route.Endpoint.MarkSuccess(200)
	health = store.Get().Health()
	if health[0].LastStatusCode != 200 || health[0].LastSuccessUnix == 0 {
		t.Fatalf("health item missing success fields: %+v", health[0])
	}
}

func TestEndpointMaxConcurrency(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a", MaxConcurrency: 1},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	if !route.Endpoint.TryAcquire("", 0) {
		t.Fatal("first acquire failed")
	}
	if route.Endpoint.TryAcquire("", 0) {
		t.Fatal("second acquire should be limited")
	}
	route.Endpoint.Release("")
	if !route.Endpoint.TryAcquire("", 0) {
		t.Fatal("acquire after release failed")
	}
	route.Endpoint.Release("")
}

func TestEndpointMaxConcurrencyPerClient(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo": {RouteGroup: "group"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a", MaxConcurrency: 3},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	for range 2 {
		if !route.Endpoint.TryAcquire("client-a", 2) {
			t.Fatal("client-a acquire failed")
		}
	}
	if route.Endpoint.TryAcquire("client-a", 2) {
		t.Fatal("client-a should be limited")
	}
	if !route.Endpoint.TryAcquire("client-b", 2) {
		t.Fatal("client-b should have its own quota")
	}
	if route.Endpoint.TryAcquire("client-b", 2) {
		t.Fatal("endpoint global limit should apply")
	}

	route.Endpoint.Release("client-a")
	if !route.Endpoint.TryAcquire("client-b", 2) {
		t.Fatal("client-b acquire after release failed")
	}

	route.Endpoint.Release("client-a")
	for range 2 {
		route.Endpoint.Release("client-b")
	}
	state := &store.capacity
	if len(state.endpoints) != 0 || len(state.clients) != 0 || len(state.paths) != 0 {
		t.Fatalf("endpoint state was not released: %+v", state)
	}
}

func TestEndpointMaxConcurrencyPerClientWithoutGlobalLimit(t *testing.T) {
	store := NewStore(&config.Config{
		Models:      map[string]config.ModelConfig{"demo": {RouteGroup: "group"}},
		RouteGroups: map[string]config.RouteGroupConfig{"group": {Strategy: config.StrategyFirstAvailable, Backends: []config.BackendRefConfig{{Backend: "pool"}}}},
		Backends: map[string]config.BackendConfig{"pool": {Strategy: config.StrategyFirstAvailable,
			Endpoints: []config.EndpointConfig{
				{Name: "a", BaseURL: "http://a"},
			},
		},
		},
	})

	route, err := store.Get().Pick("demo", "127.0.0.1")
	if err != nil {
		t.Fatalf("Pick() error = %v", err)
	}
	if !route.Endpoint.TryAcquire("client-a", 1) {
		t.Fatal("first acquire failed")
	}
	if route.Endpoint.TryAcquire("client-a", 1) {
		t.Fatal("second acquire should be limited")
	}
	if !route.Endpoint.TryAcquire("client-b", 1) {
		t.Fatal("client-b should have its own quota")
	}

	route.Endpoint.Release("client-a")
	route.Endpoint.Release("client-b")
}

func TestClientEndpointInflight(t *testing.T) {
	store := NewStore(&config.Config{
		Models: map[string]config.ModelConfig{
			"demo-a": {RouteGroup: "group-a"},
			"demo-b": {RouteGroup: "group-b"},
		},
		RouteGroups: map[string]config.RouteGroupConfig{
			"group-b": {Backends: []config.BackendRefConfig{{Backend: "group-b"}}},
			"group-a": {Backends: []config.BackendRefConfig{{Backend: "group-a"}}},
		},
		Backends: map[string]config.BackendConfig{
			"group-b": {
				Strategy:  config.StrategyFirstAvailable,
				Endpoints: []config.EndpointConfig{{Name: "second", BaseURL: "http://b"}},
			},
			"group-a": {
				Strategy:  config.StrategyFirstAvailable,
				Endpoints: []config.EndpointConfig{{Name: "first", BaseURL: "http://a"}},
			},
		},
	})

	for _, model := range []string{"demo-b", "demo-a"} {
		route, err := store.Get().Pick(model, "127.0.0.1")
		if err != nil {
			t.Fatalf("Pick(%q) error = %v", model, err)
		}
		if !route.Endpoint.TryAcquire("client-a", 2) {
			t.Fatalf("acquire %q failed", route.Endpoint.Name)
		}
	}

	items := store.Get().ClientEndpointInflight("client-a")
	if len(items) != 2 || items[0].RouteGroup != "group-a" || items[0].Endpoint != "first" || items[1].RouteGroup != "group-b" || items[1].Endpoint != "second" {
		t.Fatalf("client endpoint inflight = %+v", items)
	}
	if other := store.Get().ClientEndpointInflight("client-b"); len(other) != 0 {
		t.Fatalf("unexpected client-b inflight = %+v", other)
	}
}
