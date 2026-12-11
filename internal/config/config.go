package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	StrategyRoundRobin         = "round_robin"
	StrategyRandom             = "random"
	StrategyWeightedRoundRobin = "weighted_round_robin"
	StrategyWeightedRandom     = "weighted_random"
	StrategyIPHash             = "ip_hash"
	StrategyFirstAvailable     = "first_available"

	AdminPermissionAll             = "admin:*"
	AdminPermissionRead            = "admin:read"
	AdminPermissionWrite           = "admin:write"
	AdminPermissionConfigRead      = "config:read"
	AdminPermissionConfigWrite     = "config:write"
	AdminPermissionClientKeysRead  = "client-keys:read"
	AdminPermissionClientKeysWrite = "client-keys:write"
	AdminPermissionMetricsRead     = "metrics:read"
	AdminPermissionHealthRead      = "health:read"
	AdminPermissionLimitsRead      = "limits:read"
)

type Config struct {
	Models       map[string]ModelConfig       `json:"models"`
	RouteGroups  map[string]RouteGroupConfig  `json:"route_groups"`
	Backends     map[string]BackendConfig     `json:"backends"`
	HTTP         HTTPConfig                   `json:"http"`
	Admin        AdminConfig                  `json:"admin"`
	Auth         AuthConfig                   `json:"auth"`
	AccessGroups map[string]AccessGroupConfig `json:"access_groups,omitempty"`
	Features     FeaturesConfig               `json:"features"`
	UsageLog     UsageLogConfig               `json:"usage_log"`
	Metrics      MetricsConfig                `json:"metrics"`
}

type HTTPConfig struct {
	TimeoutSeconds       int   `json:"timeout_seconds,omitempty"`
	IdleTimeoutSeconds   int   `json:"idle_timeout_seconds,omitempty"`
	TotalTimeoutSeconds  int   `json:"total_timeout_seconds,omitempty"`
	MaxResponseBodyBytes int64 `json:"max_response_body_bytes,omitempty"`
}

type AdminConfig struct {
	Token string           `json:"token,omitempty"`
	Keys  []AdminKeyConfig `json:"keys,omitempty"`
}

type AdminKeyConfig struct {
	Name        string   `json:"name"`
	Key         string   `json:"key"`
	Permissions []string `json:"permissions"`
}

type FeaturesConfig struct {
	AutoIncludeStreamUsage bool `json:"auto_include_stream_usage,omitempty"`
}

type UsageLogConfig struct {
	Enabled        bool   `json:"enabled,omitempty"`
	Dir            string `json:"dir,omitempty"`
	RetentionHours int    `json:"retention_hours,omitempty"`
}

type MetricsConfig struct {
	InfluxDB InfluxDBConfig `json:"influxdb"`
}

type InfluxDBConfig struct {
	Enabled              bool              `json:"enabled,omitempty"`
	APIVersion           int               `json:"api_version,omitempty"`
	URL                  string            `json:"url,omitempty"`
	Org                  string            `json:"org,omitempty"`
	Bucket               string            `json:"bucket,omitempty"`
	Database             string            `json:"database,omitempty"`
	Token                string            `json:"token,omitempty"`
	Tags                 map[string]string `json:"tags,omitempty"`
	BatchSize            int               `json:"batch_size,omitempty"`
	FlushIntervalSeconds int               `json:"flush_interval_seconds,omitempty"`
	QueueSize            int               `json:"queue_size,omitempty"`
	TimeoutSeconds       int               `json:"timeout_seconds,omitempty"`
}

type AuthConfig struct {
	Enabled bool              `json:"enabled,omitempty"`
	Keys    []ClientKeyConfig `json:"keys,omitempty"`
}

type ClientKeyConfig struct {
	Name        string `json:"name"`
	Key         string `json:"key"`
	AccessGroup string `json:"access_group"`
}

type AccessGroupConfig struct {
	AllowedModels []string        `json:"allowed_models,omitempty"`
	BlockedModels []string        `json:"blocked_models,omitempty"`
	RateLimit     RateLimitConfig `json:"rate_limit"`
}

type RateLimitConfig struct {
	MaxConcurrency            int `json:"max_concurrency,omitempty"`
	MaxConcurrencyPerEndpoint int `json:"max_concurrency_per_endpoint,omitempty"`
	RequestsPerMinute         int `json:"requests_per_minute,omitempty"`
}

type ModelConfig struct {
	RouteGroup    string `json:"route_group"`
	UpstreamModel string `json:"upstream_model,omitempty"`
}

type RouteGroupConfig struct {
	Strategy         string              `json:"strategy"`
	PassiveHealth    PassiveHealthConfig `json:"passive_health"`
	Backends         []BackendRefConfig  `json:"backends"`
	RequestDefaults  map[string]any      `json:"request_defaults,omitempty"`
	RequestOverrides map[string]any      `json:"request_overrides,omitempty"`
}

func (g *RouteGroupConfig) UnmarshalJSON(data []byte) error {
	type groupFields RouteGroupConfig
	v := struct {
		*groupFields
		Endpoints json.RawMessage `json:"endpoints"`
	}{groupFields: (*groupFields)(g)}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.Endpoints != nil {
		return errors.New("route_group endpoints are no longer supported; use backends references instead")
	}
	return nil
}

type BackendRefConfig struct {
	Backend          string         `json:"backend"`
	Weight           int            `json:"weight,omitempty"`
	MaxConcurrency   int            `json:"max_concurrency,omitempty"`
	RequestDefaults  map[string]any `json:"request_defaults,omitempty"`
	RequestOverrides map[string]any `json:"request_overrides,omitempty"`
}

type BackendConfig struct {
	Strategy       string           `json:"strategy,omitempty"`
	MaxConcurrency int              `json:"max_concurrency,omitempty"`
	Endpoints      []EndpointConfig `json:"endpoints"`
}

func (b BackendConfig) EffectiveStrategy() string {
	if b.Strategy == "" {
		return StrategyFirstAvailable
	}
	return b.Strategy
}

type PassiveHealthConfig struct {
	Enabled          bool `json:"enabled,omitempty"`
	FailureThreshold int  `json:"failure_threshold,omitempty"`
	CooldownSeconds  int  `json:"cooldown_seconds,omitempty"`
}

type EndpointConfig struct {
	Name             string            `json:"name"`
	Model            string            `json:"model,omitempty"`
	BaseURL          string            `json:"base_url"`
	APIKey           string            `json:"api_key,omitempty"`
	Headers          map[string]string `json:"headers,omitempty"`
	RequestDefaults  map[string]any    `json:"request_defaults,omitempty"`
	RequestOverrides map[string]any    `json:"request_overrides,omitempty"`
	Weight           int               `json:"weight,omitempty"`
	MaxConcurrency   int               `json:"max_concurrency,omitempty"`
}

func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return DecodeJSON(data)
}

func DecodeJSON(data []byte) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func SaveFile(path string, cfg *Config) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("config path must not be empty")
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if len(c.Models) == 0 {
		return errors.New("models must not be empty")
	}
	if len(c.RouteGroups) == 0 {
		return errors.New("route_groups must not be empty")
	}
	if len(c.Backends) == 0 {
		return errors.New("backends must not be empty")
	}
	if c.HTTP.TimeoutSeconds < 0 {
		return errors.New("http.timeout_seconds must not be negative")
	}
	if c.HTTP.IdleTimeoutSeconds < 0 {
		return errors.New("http.idle_timeout_seconds must not be negative")
	}
	if c.HTTP.TotalTimeoutSeconds < 0 {
		return errors.New("http.total_timeout_seconds must not be negative")
	}
	if c.HTTP.MaxResponseBodyBytes < 0 {
		return errors.New("http.max_response_body_bytes must not be negative")
	}
	if c.UsageLog.RetentionHours < 0 {
		return errors.New("usage_log.retention_hours must not be negative")
	}
	if err := c.validateInfluxDB(); err != nil {
		return err
	}
	if err := c.validateAdmin(); err != nil {
		return err
	}
	if err := c.validateAuth(); err != nil {
		return err
	}

	for name, model := range c.Models {
		if strings.TrimSpace(name) == "" {
			return errors.New("model name must not be empty")
		}
		if strings.TrimSpace(model.RouteGroup) == "" {
			return fmt.Errorf("model %q route_group must not be empty", name)
		}
		if _, ok := c.RouteGroups[model.RouteGroup]; !ok {
			return fmt.Errorf("model %q references missing route_group %q", name, model.RouteGroup)
		}
	}

	for name, group := range c.RouteGroups {
		if strings.TrimSpace(name) == "" {
			return errors.New("route_group name must not be empty")
		}
		if !validStrategy(group.Strategy) {
			return fmt.Errorf("route_group %q has unsupported strategy %q", name, group.Strategy)
		}
		if len(group.Backends) == 0 {
			return fmt.Errorf("route_group %q backends must not be empty", name)
		}
		if group.PassiveHealth.FailureThreshold < 0 {
			return fmt.Errorf("route_group %q passive_health.failure_threshold must not be negative", name)
		}
		if group.PassiveHealth.CooldownSeconds < 0 {
			return fmt.Errorf("route_group %q passive_health.cooldown_seconds must not be negative", name)
		}
		seen := map[string]struct{}{}
		if err := validateOverlays(group.RequestDefaults, group.RequestOverrides); err != nil {
			return fmt.Errorf("route_group %q: %w", name, err)
		}
		for i, ref := range group.Backends {
			if strings.TrimSpace(ref.Backend) == "" {
				return fmt.Errorf("route_group %q backends[%d].backend must not be empty", name, i)
			}
			if _, ok := c.Backends[ref.Backend]; !ok {
				return fmt.Errorf("route_group %q references missing backend %q", name, ref.Backend)
			}
			if _, ok := seen[ref.Backend]; ok {
				return fmt.Errorf("route_group %q has duplicate backend %q", name, ref.Backend)
			}
			seen[ref.Backend] = struct{}{}
			if ref.Weight < 0 {
				return fmt.Errorf("route_group %q backend %q weight must not be negative", name, ref.Backend)
			}
			if ref.MaxConcurrency < 0 {
				return fmt.Errorf("route_group %q backend %q max_concurrency must not be negative", name, ref.Backend)
			}
			if err := validateOverlays(ref.RequestDefaults, ref.RequestOverrides); err != nil {
				return fmt.Errorf("route_group %q backend %q: %w", name, ref.Backend, err)
			}
		}
	}
	for name, b := range c.Backends {
		if strings.TrimSpace(name) == "" {
			return errors.New("backend name must not be empty")
		}
		if !validStrategy(b.EffectiveStrategy()) {
			return fmt.Errorf("backend %q has unsupported strategy %q", name, b.Strategy)
		}
		if b.MaxConcurrency < 0 {
			return fmt.Errorf("backend %q max_concurrency must not be negative", name)
		}
		if len(b.Endpoints) == 0 {
			return fmt.Errorf("backend %q endpoints must not be empty", name)
		}
		seen := map[string]struct{}{}
		for i, ep := range b.Endpoints {
			if strings.TrimSpace(ep.Name) == "" {
				return fmt.Errorf("backend %q endpoint %d name must not be empty", name, i)
			}
			if _, ok := seen[ep.Name]; ok {
				return fmt.Errorf("backend %q has duplicate endpoint %q", name, ep.Name)
			}
			seen[ep.Name] = struct{}{}
			if strings.TrimSpace(ep.BaseURL) == "" {
				return fmt.Errorf("backend %q endpoint %q base_url must not be empty", name, ep.Name)
			}
			for headerName := range ep.Headers {
				if strings.TrimSpace(headerName) == "" {
					return fmt.Errorf("backend %q endpoint %q has empty header name", name, ep.Name)
				}
			}
			if err := validateOverlays(ep.RequestDefaults, ep.RequestOverrides); err != nil {
				return fmt.Errorf("backend %q endpoint %q: %w", name, ep.Name, err)
			}
			if ep.Weight < 0 {
				return fmt.Errorf("backend %q endpoint %q weight must not be negative", name, ep.Name)
			}
			if ep.MaxConcurrency < 0 {
				return fmt.Errorf("backend %q endpoint %q max_concurrency must not be negative", name, ep.Name)
			}
		}
	}
	return nil
}

func validateOverlays(defaults, overrides map[string]any) error {
	for key := range defaults {
		if strings.TrimSpace(key) == "" {
			return errors.New("empty request_defaults field name")
		}
	}
	for key := range overrides {
		if strings.TrimSpace(key) == "" {
			return errors.New("empty request_overrides field name")
		}
	}
	return nil
}

func (c *Config) validateInfluxDB() error {
	influx := c.Metrics.InfluxDB
	if influx.BatchSize < 0 {
		return errors.New("metrics.influxdb.batch_size must not be negative")
	}
	if influx.FlushIntervalSeconds < 0 {
		return errors.New("metrics.influxdb.flush_interval_seconds must not be negative")
	}
	if influx.QueueSize < 0 {
		return errors.New("metrics.influxdb.queue_size must not be negative")
	}
	if influx.TimeoutSeconds < 0 {
		return errors.New("metrics.influxdb.timeout_seconds must not be negative")
	}
	if influx.APIVersion != 0 && influx.APIVersion != 2 && influx.APIVersion != 3 {
		return errors.New("metrics.influxdb.api_version must be 2 or 3")
	}
	for key, value := range influx.Tags {
		if strings.TrimSpace(key) == "" {
			return errors.New("metrics.influxdb.tags must not contain an empty key")
		}
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("metrics.influxdb.tags[%q] must not be empty", key)
		}
		if strings.ContainsAny(key, "\r\n") || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("metrics.influxdb.tags[%q] must not contain newlines", key)
		}
	}
	if !influx.Enabled {
		return nil
	}
	if influx.APIVersion != 2 && influx.APIVersion != 3 {
		return errors.New("metrics.influxdb.api_version must be 2 or 3 when enabled")
	}
	if strings.TrimSpace(influx.URL) == "" {
		return errors.New("metrics.influxdb.url must not be empty when enabled")
	}
	parsedURL, err := url.Parse(influx.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return errors.New("metrics.influxdb.url must be an absolute HTTP or HTTPS URL")
	}
	if strings.TrimSpace(influx.Token) == "" {
		return errors.New("metrics.influxdb.token must not be empty when enabled")
	}
	if influx.APIVersion == 2 {
		if strings.TrimSpace(influx.Org) == "" {
			return errors.New("metrics.influxdb.org must not be empty for API version 2")
		}
		if strings.TrimSpace(influx.Bucket) == "" {
			return errors.New("metrics.influxdb.bucket must not be empty for API version 2")
		}
		return nil
	}
	if strings.TrimSpace(influx.Database) == "" {
		return errors.New("metrics.influxdb.database must not be empty for API version 3")
	}
	return nil
}

func (c *Config) validateAdmin() error {
	names := map[string]struct{}{}
	keys := map[string]struct{}{}
	if strings.TrimSpace(c.Admin.Token) != "" {
		keys[c.Admin.Token] = struct{}{}
	}
	for i, key := range c.Admin.Keys {
		if strings.TrimSpace(key.Name) == "" {
			return fmt.Errorf("admin.keys[%d].name must not be empty", i)
		}
		if strings.TrimSpace(key.Key) == "" {
			return fmt.Errorf("admin.keys[%d].key must not be empty", i)
		}
		if len(key.Permissions) == 0 {
			return fmt.Errorf("admin key %q permissions must not be empty", key.Name)
		}
		if _, ok := names[key.Name]; ok {
			return fmt.Errorf("admin key name %q is duplicated", key.Name)
		}
		names[key.Name] = struct{}{}
		if _, ok := keys[key.Key]; ok {
			return fmt.Errorf("admin key value for %q is duplicated", key.Name)
		}
		keys[key.Key] = struct{}{}
		for _, permission := range key.Permissions {
			if !validAdminPermission(permission) {
				return fmt.Errorf("admin key %q has unsupported permission %q", key.Name, permission)
			}
		}
	}
	return nil
}

func (c *Config) validateAuth() error {
	if !c.Auth.Enabled {
		return nil
	}
	if len(c.Auth.Keys) == 0 {
		return errors.New("auth.keys must not be empty when auth is enabled")
	}
	if len(c.AccessGroups) == 0 {
		return errors.New("access_groups must not be empty when auth is enabled")
	}
	names := map[string]struct{}{}
	keys := map[string]struct{}{}
	for i, key := range c.Auth.Keys {
		if strings.TrimSpace(key.Name) == "" {
			return fmt.Errorf("auth.keys[%d].name must not be empty", i)
		}
		if strings.TrimSpace(key.Key) == "" {
			return fmt.Errorf("auth.keys[%d].key must not be empty", i)
		}
		if strings.TrimSpace(key.AccessGroup) == "" {
			return fmt.Errorf("auth.keys[%d].access_group must not be empty", i)
		}
		if _, ok := c.AccessGroups[key.AccessGroup]; !ok {
			return fmt.Errorf("auth key %q references missing access_group %q", key.Name, key.AccessGroup)
		}
		if _, ok := names[key.Name]; ok {
			return fmt.Errorf("auth key name %q is duplicated", key.Name)
		}
		names[key.Name] = struct{}{}
		if _, ok := keys[key.Key]; ok {
			return fmt.Errorf("auth key value for %q is duplicated", key.Name)
		}
		keys[key.Key] = struct{}{}
	}
	for name, access := range c.AccessGroups {
		if strings.TrimSpace(name) == "" {
			return errors.New("access group name must not be empty")
		}
		for _, model := range access.AllowedModels {
			if strings.TrimSpace(model) == "" {
				return fmt.Errorf("access group %q has empty allowed model", name)
			}
		}
		for _, model := range access.BlockedModels {
			if strings.TrimSpace(model) == "" {
				return fmt.Errorf("access group %q has empty blocked model", name)
			}
		}
		if access.RateLimit.MaxConcurrency < 0 {
			return fmt.Errorf("access group %q rate_limit.max_concurrency must not be negative", name)
		}
		if access.RateLimit.MaxConcurrencyPerEndpoint < 0 {
			return fmt.Errorf("access group %q rate_limit.max_concurrency_per_endpoint must not be negative", name)
		}
		if access.RateLimit.RequestsPerMinute < 0 {
			return fmt.Errorf("access group %q rate_limit.requests_per_minute must not be negative", name)
		}
	}
	return nil
}

func validAdminPermission(permission string) bool {
	switch permission {
	case AdminPermissionAll,
		AdminPermissionRead,
		AdminPermissionWrite,
		AdminPermissionConfigRead,
		AdminPermissionConfigWrite,
		AdminPermissionClientKeysRead,
		AdminPermissionClientKeysWrite,
		AdminPermissionMetricsRead,
		AdminPermissionHealthRead,
		AdminPermissionLimitsRead:
		return true
	default:
		return false
	}
}

func (c *Config) IdleTimeout() time.Duration {
	if c.HTTP.IdleTimeoutSeconds <= 0 {
		return 120 * time.Second
	}
	return time.Duration(c.HTTP.IdleTimeoutSeconds) * time.Second
}

func (c *Config) TotalTimeout() time.Duration {
	if c.HTTP.TotalTimeoutSeconds > 0 {
		return time.Duration(c.HTTP.TotalTimeoutSeconds) * time.Second
	}
	// timeout_seconds is the deprecated name for the total request timeout.
	// Keeping it as a fallback preserves the behavior of existing configs.
	if c.HTTP.TimeoutSeconds > 0 {
		return time.Duration(c.HTTP.TimeoutSeconds) * time.Second
	}
	return 0
}

func (c *Config) MaxResponseBodyBytes() int64 {
	if c.HTTP.MaxResponseBodyBytes <= 0 {
		return 64 << 20
	}
	return c.HTTP.MaxResponseBodyBytes
}

func (c InfluxDBConfig) EffectiveBatchSize() int {
	if c.BatchSize <= 0 {
		return 100
	}
	return c.BatchSize
}

func (c InfluxDBConfig) FlushInterval() time.Duration {
	if c.FlushIntervalSeconds <= 0 {
		return time.Second
	}
	return time.Duration(c.FlushIntervalSeconds) * time.Second
}

func (c InfluxDBConfig) EffectiveQueueSize() int {
	if c.QueueSize <= 0 {
		return 4096
	}
	return c.QueueSize
}

func (c InfluxDBConfig) RequestTimeout() time.Duration {
	if c.TimeoutSeconds <= 0 {
		return 5 * time.Second
	}
	return time.Duration(c.TimeoutSeconds) * time.Second
}

func validStrategy(strategy string) bool {
	switch strategy {
	case StrategyRoundRobin, StrategyRandom, StrategyWeightedRoundRobin, StrategyWeightedRandom, StrategyIPHash, StrategyFirstAvailable:
		return true
	default:
		return false
	}
}
