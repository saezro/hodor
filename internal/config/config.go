// Package config loads and validates hodor.yaml.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Config is the root of hodor.yaml.
type Config struct {
	Lang       string    `yaml:"lang"`
	SecretFile string    `yaml:"secret_file"`
	StateFile  string    `yaml:"state_file"`
	Listen     Listen    `yaml:"listen"`
	Admin      Admin     `yaml:"admin"`
	Public     Public    `yaml:"public"`
	Durations  []string  `yaml:"durations"`
	PassTTL    string    `yaml:"pass_ttl"`
	Services   []Service `yaml:"services"`
	APIKeys    []APIKey  `yaml:"api_keys"`
	OnChange   string    `yaml:"on_change"` // webhook URL, optional

	// ConfigOverlay is the path to the panel-editable overlay file (see
	// overlay.go): services/durations/api_keys added or changed from the
	// admin panel live there instead of this file, which stays hand-owned
	// and is never rewritten. Defaults to "managed.yaml" next to
	// StateFile; see OverlayPath.
	ConfigOverlay string `yaml:"config_overlay"`

	// Parsed form, filled by Validate.
	ParsedDurations []time.Duration `yaml:"-"`
	ParsedPassTTL   time.Duration   `yaml:"-"`
}

// Listen holds the two listener addresses.
type Listen struct {
	Public string `yaml:"public"`
	Admin  string `yaml:"admin"`
}

// Admin controls the admin listener and its API.
type Admin struct {
	AllowCIDRs     []string `yaml:"allow_cidrs"`
	PublicURL      string   `yaml:"public_url"`
	Token          string   `yaml:"token"`
	TrustedProxies []string `yaml:"trusted_proxies"`
	TrustedHeader  string   `yaml:"trusted_header"`

	// AuthHeader, if set, enables single sign-on through a reverse proxy
	// (Authelia, Authentik...) sitting in front of the admin listener:
	// a request carrying this header, from a direct peer listed in
	// TrustedProxies, authenticates as that header's value instead of
	// (or alongside) admin.token - see Server.headerUser. Empty (the
	// default) disables this entirely, matching prior behavior.
	AuthHeader string `yaml:"auth_header"`
	// AuthGroupsHeader names the header carrying the user's
	// comma-separated group memberships, used against AllowedGroups.
	// Only meaningful when AuthHeader is set; defaults to
	// "Remote-Groups" (Authelia/Authentik's own default) when left
	// empty.
	AuthGroupsHeader string `yaml:"auth_groups_header"`
	// AllowedUsers/AllowedGroups restrict which SSO identities may use
	// AuthHeader to reach the admin panel: a request is accepted if its
	// user is in AllowedUsers (exact match) or any of its groups is in
	// AllowedGroups (exact match). Both empty means any authenticated
	// user is allowed. User matching is case-sensitive; so is group
	// matching - set these to match the proxy's own casing exactly.
	AllowedUsers  []string `yaml:"allowed_users"`
	AllowedGroups []string `yaml:"allowed_groups"`

	ParsedCIDRs   []*net.IPNet `yaml:"-"`
	ParsedProxies []*net.IPNet `yaml:"-"`
}

// Public controls the trust boundary of the public listener: by
// default it never trusts X-Forwarded-* headers (a client could set
// them directly), only when the reverse proxy in front of it is known.
type Public struct {
	// TrustedProxies lists the CIDRs of reverse proxies allowed to set
	// X-Forwarded-Host/Proto/Uri on requests to the public listener. A
	// request whose RemoteAddr is outside this list is handled using
	// r.Host/r.URL/the actual TLS state instead, ignoring those headers.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// CookieSecure forces (or disables) the Secure flag on device-pass
	// cookies regardless of the request's own scheme. Defaults to true
	// unless listen.public is bound to loopback only (a common local-dev
	// setup with no TLS anywhere in front).
	CookieSecure *bool `yaml:"cookie_secure"`

	ParsedProxies []*net.IPNet `yaml:"-"`
}

// OnDeny selects the forwardauth denial behavior.
type OnDeny string

const (
	// OnDenyRedirect redirects denied requests to the closed page.
	OnDenyRedirect OnDeny = "redirect"
	// OnDeny401 responds to denied requests with a bare 401.
	OnDeny401 OnDeny = "401"
)

// Service is one proxied/guarded service.
type Service struct {
	Name               string      `yaml:"name" json:"name"`
	Title              string      `yaml:"title" json:"title"`
	Hosts              []string    `yaml:"hosts" json:"hosts"`
	Mode               string      `yaml:"mode" json:"mode"` // "proxy" or "forwardauth"
	Upstream           string      `yaml:"upstream" json:"upstream,omitempty"`
	Group              string      `yaml:"group" json:"group,omitempty"`
	PassBypassesClosed *bool       `yaml:"pass_bypasses_closed" json:"pass_bypasses_closed,omitempty"`
	Auth               ServiceAuth `yaml:"auth" json:"auth,omitempty"`

	// DefaultAccess is the Access applied to any request whose path
	// doesn't match any entry in Paths. Empty means AccessGated, i.e.
	// exactly today's behavior (open or valid pass required) - see
	// MatchAccess.
	DefaultAccess Access `yaml:"default_access,omitempty" json:"default_access,omitempty"`
	// Paths lists per-path access overrides, evaluated in order: the
	// first matching rule wins (see MatchAccess). Optional; an empty
	// list means every request falls through to DefaultAccess.
	Paths []PathRule `yaml:"paths,omitempty" json:"paths,omitempty"`

	// Alternate is an optional second way in to the same service, with its
	// own hosts and its own timed open/closed switch (see Alternate).
	Alternate *Alternate `yaml:"alternate,omitempty" json:"alternate,omitempty"`

	// Closed-page theming.
	Message     string `yaml:"message" json:"message,omitempty"`
	AccentColor string `yaml:"accent_color" json:"accent_color,omitempty"`
	LogoURL     string `yaml:"logo_url" json:"logo_url,omitempty"`

	// Source is "base" or "overlay", set by MergeOverlay (see overlay.go)
	// to tell the panel which services are read-only. It is derived, not
	// configuration: never read from or written to either YAML file.
	Source string `yaml:"-" json:"source,omitempty"`
}

// APIKey is one scoped credential for the versioned /api/v1 endpoints
// (see internal/admin and internal/apikey). Only its sha256 hash is
// ever persisted; the raw key is shown once, at creation time, by
// `hodor key new`.
type APIKey struct {
	ID           string   `yaml:"id" json:"id"`
	Name         string   `yaml:"name" json:"name"`
	Hash         string   `yaml:"hash" json:"-"`            // sha256 hex of the raw key; never exposed back over JSON
	Services     []string `yaml:"services" json:"services"` // service name, group name, or "*" for all
	Actions      []string `yaml:"actions" json:"actions"`   // subset of "open", "close", "status"
	AllowOrigins []string `yaml:"allow_origins" json:"allow_origins,omitempty"`
	CreatedAt    string   `yaml:"created_at" json:"created_at,omitempty"`

	// Source is "base" or "overlay", set by MergeOverlay. Derived, not
	// configuration: never (un)marshaled to/from YAML.
	Source string `yaml:"-" json:"source,omitempty"`
}

const (
	// KeyActionOpen is the API key action matching POST .../open.
	KeyActionOpen = "open"
	// KeyActionClose is the API key action matching POST .../close.
	KeyActionClose = "close"
	// KeyActionStatus is the API key action matching GET .../{name}.
	KeyActionStatus = "status"
)

// ServiceAuth holds forwardauth-mode specific options.
type ServiceAuth struct {
	OnDeny OnDeny `yaml:"on_deny" json:"on_deny,omitempty"`
}

const (
	// ModeProxy reverse-proxies the service through hodor.
	ModeProxy = "proxy"
	// ModeForwardAuth guards the service via forward-auth instead of proxying it.
	ModeForwardAuth = "forwardauth"
)

// Alternate is a service's alternate entry: extra hosts that reach the same
// upstream under the same per-path rules, but gated by their own switch,
// which is only ever opened for a limited time from the panel. It is
// deliberately generic (hodor does not know why one would want it): the
// label and description are shown next to the service in the panel.
type Alternate struct {
	Hosts       []string `yaml:"hosts" json:"hosts"`
	Label       string   `yaml:"label,omitempty" json:"label,omitempty"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
}

const (
	// AlternateKeyPrefix starts the state-store key of every alternate
	// entry ("alt/<service>"). Service names cannot contain "/" (see
	// serviceNameRe) and Validate rejects group names that start with
	// this prefix, so the key can never equal a service or group key.
	AlternateKeyPrefix = "alt/"

	maxAlternateHosts       = 8
	maxHostLen              = 253
	maxAlternateLabelLen    = 32
	maxAlternateDescription = 500
)

// StateKey is the key of the service's open/closed switch in the state
// store: its group name if it belongs to one (grouped services share one
// switch), otherwise its own name.
func (s *Service) StateKey() string {
	if s.Group != "" {
		return s.Group
	}
	return s.Name
}

// AlternateKey is the state-store key of the service's alternate entry.
// It is never shared with a group or with the main entry. Only meaningful
// when s.Alternate != nil.
func (s *Service) AlternateKey() string { return AlternateKeyPrefix + s.Name }

// NormalizeHost lowercases host and trims surrounding space: hostnames are
// case-insensitive, so every host comparison and lookup goes through this.
func NormalizeHost(host string) string { return strings.ToLower(strings.TrimSpace(host)) }

// StateKeys returns the state keys and service names currently in c, for
// state.Store.PurgeAbsent and pin.Manager.PurgeAbsent. An alternate entry's
// key is live only while the service still declares an alternate, so
// removing it from the configuration (and adding it back later) always
// starts closed.
func (c *Config) StateKeys() (stateKeys, serviceNames map[string]bool) {
	stateKeys = make(map[string]bool, len(c.Services))
	serviceNames = make(map[string]bool, len(c.Services))
	for i := range c.Services {
		svc := &c.Services[i]
		serviceNames[svc.Name] = true
		stateKeys[svc.StateKey()] = true
		if svc.Alternate != nil {
			stateKeys[svc.AlternateKey()] = true
		}
	}
	return stateKeys, serviceNames
}

// validate checks the alternate block of service name and normalizes its
// hosts. Host uniqueness across services is checked by the caller.
func (a *Alternate) validate(name, mode string) error {
	if mode != ModeProxy {
		return fmt.Errorf("services[%s]: alternate requires mode %q", name, ModeProxy)
	}
	if len(a.Hosts) == 0 {
		return fmt.Errorf("services[%s]: alternate.hosts is required", name)
	}
	if len(a.Hosts) > maxAlternateHosts {
		return fmt.Errorf("services[%s]: alternate.hosts has more than %d entries", name, maxAlternateHosts)
	}
	for i, h := range a.Hosts {
		h = NormalizeHost(h)
		if h == "" || len(h) > maxHostLen || strings.ContainsAny(h, " \t\r\n/\\?#@:") || hasControl(h) {
			return fmt.Errorf("services[%s]: alternate.hosts[%d]: %q is not a valid host name (no port, scheme or path)", name, i, a.Hosts[i])
		}
		a.Hosts[i] = h
	}
	a.Label = strings.TrimSpace(a.Label)
	if utf8.RuneCountInString(a.Label) > maxAlternateLabelLen || hasControl(a.Label) {
		return fmt.Errorf("services[%s]: alternate.label must be at most %d characters, without control characters", name, maxAlternateLabelLen)
	}
	a.Description = strings.TrimSpace(a.Description)
	if utf8.RuneCountInString(a.Description) > maxAlternateDescription || hasControlExceptNewline(a.Description) {
		return fmt.Errorf("services[%s]: alternate.description must be at most %d characters, without control characters", name, maxAlternateDescription)
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasControlExceptNewline(s string) bool {
	for _, r := range s {
		if r != '\n' && unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// serviceNameRe constrains service names: used as map keys, YAML
// keys-ish identifiers and in URL paths/ids, so no whitespace or
// characters that would need escaping.
var serviceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var defaultDurations = []string{"1h", "3h", "6h", "24h"}

var defaultCIDRs = []string{
	"127.0.0.0/8",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"fc00::/7",
}

// dataDir resolves the zero-file-setup data directory (docs/DESIGN.md
// "Phase 3 — zero-file setup"): env HODOR_DATA_DIR, or "/data" to match
// the Dockerfile's VOLUME. Used to default state_file/secret_file/the
// config_overlay (via StateFile's directory) when hodor.yaml doesn't
// set them - or doesn't exist at all.
func dataDir() string {
	if v := os.Getenv("HODOR_DATA_DIR"); v != "" {
		return v
	}
	return "/data"
}

// LoadRaw reads and parses path's YAML *without* applying defaults or
// validation. It exists for callers that need to know whether a field
// was actually set in the base file, as opposed to defaulted - e.g.
// the admin "general" settings' read-only check (see
// LockedGeneralFields) - since Validate's defaults would otherwise
// make every field look "set". A missing file is not an error: it
// returns an empty Config, same as Load (see Load's zero-file-setup
// doc comment).
func LoadRaw(path string) (*Config, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path comes from this process's own config, not request input
	if err != nil {
		if os.IsNotExist(err) {
			return &Config{}, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &c, nil
}

// Load reads and parses the YAML file at path, then validates it. A
// missing file is not an error (docs/DESIGN.md "Phase 3 — zero-file
// setup"): hodor starts fine with no hodor.yaml at all, using only
// defaults/env/the panel from then on; this is logged at info level so
// it's clear on startup whether a base config was actually found. A
// file that exists but fails to parse is still a hard error, same as
// before.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path comes from this process's own config, not request input
	if err != nil {
		if os.IsNotExist(err) {
			slog.Info("config file not found, starting with defaults only", "path", path)
			c := &Config{}
			if err := c.Validate(); err != nil {
				return nil, err
			}
			return c, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate applies defaults and checks the configuration for errors,
// returning a descriptive error on the first problem found.
func (c *Config) Validate() error {
	if c.Lang == "" {
		c.Lang = "es"
	}
	if c.StateFile == "" {
		c.StateFile = filepath.Join(dataDir(), "state.json")
	}
	if c.SecretFile == "" {
		c.SecretFile = filepath.Join(dataDir(), "secret")
	}
	if c.Listen.Public == "" {
		c.Listen.Public = ":8080"
	}
	if c.Listen.Admin == "" {
		c.Listen.Admin = ":8081"
	}
	if len(c.Admin.AllowCIDRs) == 0 {
		c.Admin.AllowCIDRs = defaultCIDRs
	}
	if len(c.Durations) == 0 {
		c.Durations = defaultDurations
	}
	if c.PassTTL == "" {
		c.PassTTL = "720h" // 30 days
	}

	// Startup-only env overrides (docs/DESIGN.md "Phase 3"): not
	// hot-reloadable (read once, here, every time a Config is built,
	// including on reload/panel-save - but the env itself never
	// changes at runtime so that's a no-op in practice), and always win
	// over both hodor.yaml and the panel overlay. HODOR_ADMIN_ALLOW_CIDRS
	// in particular is the anti-lockout valve: it always works even if
	// the panel's own allow_cidrs is broken.
	if v := os.Getenv("HODOR_LISTEN_PUBLIC"); v != "" {
		c.Listen.Public = v
	}
	if v := os.Getenv("HODOR_LISTEN_ADMIN"); v != "" {
		c.Listen.Admin = v
	}
	if v, ok := os.LookupEnv("HODOR_ADMIN_ALLOW_CIDRS"); ok {
		cidrs := splitTrimmedComma(v)
		if len(cidrs) == 0 {
			return fmt.Errorf("admin.allow_cidrs: HODOR_ADMIN_ALLOW_CIDRS is set but empty")
		}
		c.Admin.AllowCIDRs = cidrs
	}
	if v, ok := os.LookupEnv("HODOR_ADMIN_TRUSTED_PROXIES"); ok {
		proxies := splitTrimmedComma(v)
		if len(proxies) == 0 {
			return fmt.Errorf("admin.trusted_proxies: HODOR_ADMIN_TRUSTED_PROXIES is set but empty")
		}
		c.Admin.TrustedProxies = proxies
	}
	if v := strings.TrimSpace(os.Getenv("HODOR_ADMIN_TRUSTED_HEADER")); v != "" {
		c.Admin.TrustedHeader = v
	}

	for _, s := range c.Admin.AllowCIDRs {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return fmt.Errorf("admin.allow_cidrs: invalid CIDR %q: %w", s, err)
		}
		c.Admin.ParsedCIDRs = append(c.Admin.ParsedCIDRs, n)
	}
	for _, s := range c.Admin.TrustedProxies {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return fmt.Errorf("admin.trusted_proxies: invalid CIDR %q: %w", s, err)
		}
		c.Admin.ParsedProxies = append(c.Admin.ParsedProxies, n)
	}
	if c.Admin.AuthHeader != "" {
		if len(c.Admin.TrustedProxies) == 0 {
			return fmt.Errorf("admin.auth_header requires admin.trusted_proxies to be set (otherwise any direct client could forge it)")
		}
		if c.Admin.AuthGroupsHeader == "" {
			c.Admin.AuthGroupsHeader = "Remote-Groups"
		}
	}
	for _, s := range c.Public.TrustedProxies {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return fmt.Errorf("public.trusted_proxies: invalid CIDR %q: %w", s, err)
		}
		c.Public.ParsedProxies = append(c.Public.ParsedProxies, n)
	}
	if c.Public.CookieSecure == nil {
		secure := !isLoopbackListen(c.Listen.Public)
		c.Public.CookieSecure = &secure
	}

	for _, d := range c.Durations {
		dur, err := time.ParseDuration(d)
		if err != nil {
			return fmt.Errorf("durations: invalid duration %q: %w", d, err)
		}
		c.ParsedDurations = append(c.ParsedDurations, dur)
	}

	ttl, err := time.ParseDuration(c.PassTTL)
	if err != nil {
		return fmt.Errorf("pass_ttl: invalid duration %q: %w", c.PassTTL, err)
	}
	c.ParsedPassTTL = ttl

	if err := validateOnChange(c.OnChange); err != nil {
		return err
	}

	names := map[string]bool{}
	hosts := map[string]string{}
	for i := range c.Services {
		s := &c.Services[i]
		if s.Name == "" {
			return fmt.Errorf("services[%d]: name is required", i)
		}
		if !serviceNameRe.MatchString(s.Name) {
			return fmt.Errorf("services[%d]: name %q is invalid (must match %s)", i, s.Name, serviceNameRe.String())
		}
		if names[s.Name] {
			return fmt.Errorf("services: duplicate name %q", s.Name)
		}
		names[s.Name] = true

		if len(s.Hosts) == 0 {
			return fmt.Errorf("services[%s]: hosts is required", s.Name)
		}
		for _, h := range s.Hosts {
			// Hosts are matched case-insensitively (see NormalizeHost), so
			// duplicates are too.
			key := NormalizeHost(h)
			if owner, ok := hosts[key]; ok {
				return fmt.Errorf("services[%s]: host %q already used by service %q", s.Name, h, owner)
			}
			hosts[key] = s.Name
		}

		switch s.Mode {
		case "":
			s.Mode = ModeProxy
		case ModeProxy, ModeForwardAuth:
		default:
			return fmt.Errorf("services[%s]: invalid mode %q (want %q or %q)", s.Name, s.Mode, ModeProxy, ModeForwardAuth)
		}

		if s.Mode == ModeProxy {
			if s.Upstream == "" {
				return fmt.Errorf("services[%s]: upstream is required in proxy mode", s.Name)
			}
			u, err := url.Parse(s.Upstream)
			if err != nil {
				return fmt.Errorf("services[%s]: upstream: invalid URL %q: %w", s.Name, s.Upstream, err)
			}
			if u.Scheme != "http" && u.Scheme != "https" {
				return fmt.Errorf("services[%s]: upstream: %q must use http or https", s.Name, s.Upstream)
			}
			if u.Host == "" {
				return fmt.Errorf("services[%s]: upstream: %q is missing a host", s.Name, s.Upstream)
			}
		}
		if s.Mode == ModeForwardAuth {
			switch s.Auth.OnDeny {
			case "":
				s.Auth.OnDeny = OnDenyRedirect
			case OnDenyRedirect, OnDeny401:
			default:
				return fmt.Errorf("services[%s]: invalid auth.on_deny %q", s.Name, s.Auth.OnDeny)
			}
		}

		if s.Alternate != nil {
			if err := s.Alternate.validate(s.Name, s.Mode); err != nil {
				return err
			}
			for _, h := range s.Alternate.Hosts {
				if owner, ok := hosts[h]; ok {
					return fmt.Errorf("services[%s]: alternate host %q already used by service %q", s.Name, h, owner)
				}
				hosts[h] = s.Name
			}
		}

		if s.PassBypassesClosed == nil {
			b := true
			s.PassBypassesClosed = &b
		}
		if s.Title == "" {
			s.Title = s.Name
		}

		switch s.DefaultAccess {
		case "", AccessGated, AccessDeny, AccessPublic:
		default:
			return fmt.Errorf("services[%s]: invalid default_access %q (want %q, %q or %q)", s.Name, s.DefaultAccess, AccessGated, AccessDeny, AccessPublic)
		}
		for j := range s.Paths {
			if err := s.Paths[j].validate(); err != nil {
				return fmt.Errorf("services[%s]: paths[%d]: %w", s.Name, j, err)
			}
		}
	}

	groups := map[string]bool{}
	for i := range c.Services {
		if g := c.Services[i].Group; g != "" {
			groups[g] = true
		}
	}
	for g := range groups {
		if strings.HasPrefix(g, AlternateKeyPrefix) {
			return fmt.Errorf("services: group name %q is invalid (the prefix %q is reserved)", g, AlternateKeyPrefix)
		}
	}
	for name := range names {
		if groups[name] {
			return fmt.Errorf("services: %q is used both as a service name and as a group name", name)
		}
	}

	if err := c.validateAPIKeys(names, groups); err != nil {
		return err
	}

	return nil
}

// validateAPIKeys checks c.APIKeys against the already-validated set of
// service names and group names.
func (c *Config) validateAPIKeys(names, groups map[string]bool) error {
	ids := map[string]bool{}
	validActions := map[string]bool{KeyActionOpen: true, KeyActionClose: true, KeyActionStatus: true}

	for i := range c.APIKeys {
		k := &c.APIKeys[i]
		if k.ID == "" {
			return fmt.Errorf("api_keys[%d]: id is required", i)
		}
		if ids[k.ID] {
			return fmt.Errorf("api_keys: duplicate id %q", k.ID)
		}
		ids[k.ID] = true

		if k.Name == "" {
			return fmt.Errorf("api_keys[%s]: name is required", k.ID)
		}
		if len(k.Hash) != 64 || !isHexString(k.Hash) {
			return fmt.Errorf("api_keys[%s]: hash must be 64 hex characters (sha256)", k.ID)
		}

		if len(k.Actions) == 0 {
			return fmt.Errorf("api_keys[%s]: actions is required", k.ID)
		}
		for _, a := range k.Actions {
			if !validActions[a] {
				return fmt.Errorf("api_keys[%s]: invalid action %q (want one of open, close, status)", k.ID, a)
			}
		}

		if len(k.Services) == 0 {
			return fmt.Errorf("api_keys[%s]: services is required", k.ID)
		}
		for _, svc := range k.Services {
			if svc == "*" || names[svc] || groups[svc] {
				continue
			}
			return fmt.Errorf("api_keys[%s]: %q is not a known service, group or \"*\"", k.ID, svc)
		}

		for _, origin := range k.AllowOrigins {
			if err := ValidateOrigin(origin); err != nil {
				return fmt.Errorf("api_keys[%s]: allow_origins: %w", k.ID, err)
			}
		}
	}
	return nil
}

// splitTrimmedComma splits s on commas, trimming whitespace and
// dropping empty elements - used for env-provided lists like
// HODOR_ADMIN_ALLOW_CIDRS.
func splitTrimmedComma(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isHexString(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// validateOnChange checks that onChange, if set, is an http(s) URL with
// a host: internal/webhook.Notifier POSTs to it unauthenticated, so a
// scheme like file:// or javascript: (or a bare host with no scheme)
// must be rejected rather than reaching http.Client.
func validateOnChange(onChange string) error {
	if onChange == "" {
		return nil
	}
	u, err := url.Parse(onChange)
	if err != nil {
		return fmt.Errorf("on_change: invalid URL %q: %w", onChange, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("on_change: %q must use http or https", onChange)
	}
	if u.Host == "" {
		return fmt.Errorf("on_change: %q is missing a host", onChange)
	}
	return nil
}

// ValidateOrigin checks that origin is a bare scheme+host, as required
// for an Access-Control-Allow-Origin echo value: http(s) only, no path,
// no query, no wildcard.
func ValidateOrigin(origin string) error {
	if origin == "*" {
		return fmt.Errorf("wildcard %q is not allowed", origin)
	}
	u, err := url.Parse(origin)
	if err != nil {
		return fmt.Errorf("invalid origin %q: %w", origin, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("origin %q must use http or https", origin)
	}
	if u.Host == "" {
		return fmt.Errorf("origin %q is missing a host", origin)
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("origin %q must be scheme+host only, no path", origin)
	}
	rebuilt := u.Scheme + "://" + u.Host
	if rebuilt != origin {
		return fmt.Errorf("origin %q must be scheme+host only (got extra: %q)", origin, origin)
	}
	return nil
}

// isLoopbackListen reports whether addr (a listen address like ":8080",
// "127.0.0.1:8080" or "localhost:8080") is bound to loopback only,
// meaning nothing but the local machine can ever reach it directly.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return false // e.g. ":8080" binds all interfaces
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Secret resolves the HMAC secret: env HODOR_SECRET takes priority over
// secret_file. If the file does not exist, it is generated (32 random
// bytes, base64, mode 0600) so first run works without manual setup.
func (c *Config) Secret() ([]byte, error) {
	if v := os.Getenv("HODOR_SECRET"); v != "" {
		return []byte(v), nil
	}
	return loadOrCreateSecret(c.SecretFile)
}
