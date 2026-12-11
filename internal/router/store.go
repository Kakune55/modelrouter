package router

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"modelrouter/internal/config"
)

var ErrNoAvailableEndpoint = errors.New("route group has no available endpoint")

type Store struct {
	current  atomic.Pointer[Snapshot]
	capacity capacity
}
type Snapshot struct {
	Config *config.Config
	groups map[string]*groupRuntime
}
type groupRuntime struct {
	cfg      config.RouteGroupConfig
	refs     []*refRuntime
	balancer Balancer
}

// Sparse, name-keyed counters outlive snapshots: an in-flight request still
// consumes capacity after a config reload, even if replicas were reordered.
type capacity struct {
	mu              sync.RWMutex
	backends        map[string]int
	endpoints, refs map[[2]string]int
	clients         map[[3]string]int
	paths           map[[4]string]int
}
type backendRuntime struct {
	*capacity
	cfg      config.BackendConfig
	balancer Balancer
}
type refRuntime struct {
	cfg           config.BackendRefConfig
	backend       *backendRuntime
	groupName     string
	health        []EndpointHealth
	cooldownUntil []time.Time
	policy        config.PassiveHealthConfig
}

func NewStore(cfg *config.Config) *Store { s := &Store{}; s.Update(cfg); return s }
func (s *Store) Get() *Snapshot          { return s.current.Load() }
func (s *Store) Update(cfg *config.Config) {
	snap := &Snapshot{Config: cfg, groups: make(map[string]*groupRuntime)}
	backends := make(map[string]*backendRuntime, len(cfg.Backends))
	for name, b := range cfg.Backends {
		weights := make([]int, len(b.Endpoints))
		for i, ep := range b.Endpoints {
			weights[i] = ep.Weight
		}
		backends[name] = &backendRuntime{cfg: b, balancer: newBalancer(b.EffectiveStrategy(), weights), capacity: &s.capacity}
	}
	for name, g := range cfg.RouteGroups {
		group := &groupRuntime{cfg: g}
		var weights []int
		for _, ref := range g.Backends {
			b := backends[ref.Backend]
			if b == nil {
				continue
			}
			n := len(b.cfg.Endpoints)
			r := &refRuntime{cfg: ref, backend: b, policy: g.PassiveHealth, groupName: name, health: make([]EndpointHealth, n), cooldownUntil: make([]time.Time, n)}
			for i, ep := range b.cfg.Endpoints {
				r.health[i] = EndpointHealth{RouteGroup: name, Backend: ref.Backend, Endpoint: ep.Name, Model: ep.Model, PassiveHealth: g.PassiveHealth.Enabled, MaxConcurrency: ep.MaxConcurrency, BackendMaxConcurrency: b.cfg.MaxConcurrency, RefMaxConcurrency: ref.MaxConcurrency}
			}
			group.refs = append(group.refs, r)
			weights = append(weights, ref.Weight)
		}
		group.balancer = newBalancer(g.Strategy, weights)
		snap.groups[name] = group
	}
	s.current.Store(snap)
}

type Route struct {
	Model, UpstreamModel, Group string
	Endpoint                    Candidate
	first                       []Candidate
	remaining                   []*refRuntime
	clientIP                    string
	group                       *groupRuntime
}
type Candidate struct {
	config.EndpointConfig
	Backend string
	ref     *refRuntime
	index   int
	group   *groupRuntime
}

func (s *Snapshot) Pick(modelName, clientIP string) (*Route, error) {
	model, ok := s.Config.Models[modelName]
	if !ok {
		return nil, fmt.Errorf("model not configured: %s", modelName)
	}
	g := s.groups[model.RouteGroup]
	if g == nil {
		return nil, fmt.Errorf("route group not found: %s", model.RouteGroup)
	}
	r := &Route{Model: modelName, UpstreamModel: model.UpstreamModel, Group: model.RouteGroup, clientIP: clientIP, group: g}
	for _, i := range g.balancer.Order(clientIP) {
		ref := g.refs[i]
		if len(r.first) == 0 {
			r.first = r.order(ref)
		} else {
			r.remaining = append(r.remaining, ref)
		}
	}
	if len(r.first) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoAvailableEndpoint, model.RouteGroup)
	}
	r.Endpoint = r.first[0]
	return r, nil
}
func (r *Route) order(ref *refRuntime) []Candidate {
	b := ref.backend
	order := b.balancer.Order(r.clientIP)
	now := time.Now()
	b.mu.RLock()
	defer b.mu.RUnlock()
	candidates := make([]Candidate, 0, len(order))
	for _, i := range order {
		if !now.Before(ref.cooldownUntil[i]) {
			candidates = append(candidates, Candidate{EndpointConfig: b.cfg.Endpoints[i], Backend: ref.cfg.Backend, ref: ref, index: i, group: r.group})
		}
	}
	return candidates
}

// Candidates advances a fallback backend's balancer only if it is reached.
func (r *Route) Candidates() iter.Seq[Candidate] {
	return func(yield func(Candidate) bool) {
		for _, c := range r.first {
			if !yield(c) {
				return
			}
		}
		for _, ref := range r.remaining {
			for _, c := range r.order(ref) {
				if !yield(c) {
					return
				}
			}
		}
	}
}

func (c Candidate) GroupParams() (defaults, overrides map[string]any) {
	return c.group.cfg.RequestDefaults, c.group.cfg.RequestOverrides
}
func (c Candidate) RefParams() (defaults, overrides map[string]any) {
	return c.ref.cfg.RequestDefaults, c.ref.cfg.RequestOverrides
}

func (c Candidate) TryAcquire(client string, limit int) bool {
	ref := c.ref
	b := ref.backend
	b.mu.Lock()
	defer b.mu.Unlock()
	ep, r, cl, path := c.keys(client)
	if full(b.backends[c.Backend], b.cfg.MaxConcurrency) || full(b.refs[r], ref.cfg.MaxConcurrency) || full(b.endpoints[ep], c.MaxConcurrency) || full(b.clients[cl], limit) {
		return false
	}
	increment(&b.backends, c.Backend)
	increment(&b.refs, r)
	increment(&b.endpoints, ep)
	increment(&b.clients, cl)
	increment(&b.paths, path)
	return true
}
func (c Candidate) keys(client string) ([2]string, [2]string, [3]string, [4]string) {
	return [2]string{c.Backend, c.Name}, [2]string{c.ref.groupName, c.Backend}, [3]string{c.Backend, c.Name, client}, [4]string{c.ref.groupName, c.Backend, c.Name, client}
}
func full(n, limit int) bool { return limit > 0 && n >= limit }
func increment[K comparable](m *map[K]int, key K) {
	if *m == nil {
		*m = make(map[K]int)
	}
	(*m)[key]++
}
func decrement[K comparable](m map[K]int, key K) {
	if m[key] <= 1 {
		delete(m, key)
	} else {
		m[key]--
	}
}
func (c Candidate) Release(client string) {
	b := c.ref.backend
	b.mu.Lock()
	defer b.mu.Unlock()
	ep, r, cl, path := c.keys(client)
	if b.paths[path] == 0 {
		return
	}
	decrement(b.backends, c.Backend)
	decrement(b.refs, r)
	decrement(b.endpoints, ep)
	decrement(b.clients, cl)
	decrement(b.paths, path)
}

func (c Candidate) MarkSuccess(status int) {
	ref := c.ref
	ref.backend.mu.Lock()
	defer ref.backend.mu.Unlock()
	h := &ref.health[c.index]
	h.LastSuccessUnix = time.Now().Unix()
	h.ConsecutiveFailures = 0
	if status > 0 {
		h.LastStatusCode = status
	}
}
func (c Candidate) MarkFailure(status int, err error) {
	ref := c.ref
	ref.backend.mu.Lock()
	defer ref.backend.mu.Unlock()
	h := &ref.health[c.index]
	now := time.Now()
	h.LastFailureUnix = now.Unix()
	h.LastErrorUnix = now.Unix()
	if status > 0 {
		h.LastStatusCode = status
	}
	switch {
	case err != nil:
		h.LastError = err.Error()
	case status > 0:
		h.LastError = fmt.Sprintf("upstream returned status %d", status)
	default:
		h.LastError = "upstream request failed"
	}
	if ref.policy.Enabled {
		h.ConsecutiveFailures++
		if h.ConsecutiveFailures >= max(1, ref.policy.FailureThreshold) {
			seconds := ref.policy.CooldownSeconds
			if seconds <= 0 {
				seconds = 30
			}
			until := now.Add(time.Duration(seconds) * time.Second)
			ref.cooldownUntil[c.index] = until
			h.CooldownUntilUnix = until.Unix()
			h.ConsecutiveFailures = 0
		}
	}
}

type EndpointHealth struct {
	RouteGroup            string `json:"route_group"`
	Backend               string `json:"backend"`
	Endpoint              string `json:"endpoint"`
	Model                 string `json:"model,omitempty"`
	PassiveHealth         bool   `json:"passive_health"`
	Cooling               bool   `json:"cooling"`
	CooldownUntilUnix     int64  `json:"cooldown_until_unix_sec,omitempty"`
	ConsecutiveFailures   int    `json:"consecutive_failures"`
	LastStatusCode        int    `json:"last_status_code,omitempty"`
	LastError             string `json:"last_error,omitempty"`
	LastErrorUnix         int64  `json:"last_error_unix_sec,omitempty"`
	LastFailureUnix       int64  `json:"last_failure_unix_sec,omitempty"`
	LastSuccessUnix       int64  `json:"last_success_unix_sec,omitempty"`
	MaxConcurrency        int    `json:"max_concurrency,omitempty"`
	Inflight              int    `json:"inflight"`
	BackendMaxConcurrency int    `json:"backend_max_concurrency,omitempty"`
	BackendInflight       int    `json:"backend_inflight"`
	RefMaxConcurrency     int    `json:"ref_max_concurrency,omitempty"`
	RefInflight           int    `json:"ref_inflight"`
}
type ClientEndpointInflight struct {
	RouteGroup string `json:"route_group"`
	Backend    string `json:"backend"`
	Endpoint   string `json:"endpoint"`
	Inflight   int    `json:"inflight"`
}

func (s *Snapshot) visit(f func(*refRuntime, int, EndpointHealth)) {
	for _, name := range slices.Sorted(maps.Keys(s.groups)) {
		for _, ref := range s.groups[name].refs {
			ref.backend.mu.RLock()
			for i, h := range ref.health {
				f(ref, i, h)
			}
			ref.backend.mu.RUnlock()
		}
	}
}
func (s *Snapshot) ClientEndpointInflight(client string) []ClientEndpointInflight {
	items := []ClientEndpointInflight{}
	s.visit(func(ref *refRuntime, i int, h EndpointHealth) {
		if n := ref.backend.paths[[4]string{h.RouteGroup, h.Backend, h.Endpoint, client}]; n > 0 {
			items = append(items, ClientEndpointInflight{h.RouteGroup, h.Backend, h.Endpoint, n})
		}
	})
	return items
}
func (s *Snapshot) Health() []EndpointHealth {
	items := []EndpointHealth{}
	now := time.Now()
	s.visit(func(ref *refRuntime, i int, h EndpointHealth) {
		h.Cooling = now.Before(ref.cooldownUntil[i])
		h.Inflight = ref.backend.endpoints[[2]string{h.Backend, h.Endpoint}]
		h.BackendInflight = ref.backend.backends[h.Backend]
		h.RefInflight = ref.backend.refs[[2]string{h.RouteGroup, h.Backend}]
		items = append(items, h)
	})
	return items
}
