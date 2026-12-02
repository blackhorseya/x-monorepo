// Package config owns AppConfig. Mapping AppConfig into per-component configs
// happens only in each app's wire.go (wire.FieldsOf), nowhere else.
//
// Sources, lowest to highest precedence:
//  1. defaults (below)
//  2. a YAML file, the base: $APP_CONFIG if set (must exist; `task run`/`task migrate` point it at
//     the gitignored configs/local.yaml, seeded from configs/config.example.yaml), else
//     the first of ./configs/config.yaml, ./config.yaml (optional)
//  3. a YAML file, the overlay: $APP_CONFIG_OVERLAY if set (must exist and parse; one path)
//  4. environment: APP_<SECTION>_<KEY>, e.g. APP_HTTP_ADDR, APP_POSTGRES_URL
//
// Every key has a default so an env var alone is enough — no file, no flags.
//
// Secrets and ordinary settings are kept apart by the loader. A field tagged `secret:"true"` is a
// secret key (the tag is the only place that set is written down). The base file must not
// contain one, and the overlay may contain nothing else; env may carry either. Both rules look at
// which keys a file spells, so an empty or null value counts. The files are read once, at start:
// a rotated secret takes effect when the process restarts.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

// AppConfig is the root configuration of a deployable.
type AppConfig struct {
	HTTP     HTTP     `mapstructure:"http"`
	Auth     Auth     `mapstructure:"auth"`
	Log      Log      `mapstructure:"log"`
	Postgres Postgres `mapstructure:"postgres"`
	Redis    Redis    `mapstructure:"redis"`
	OTel     OTel     `mapstructure:"otel"`
	Worker   Worker   `mapstructure:"worker"`
}

// HTTP configures the Connect/gRPC/HTTP server.
type HTTP struct {
	Addr string `mapstructure:"addr"`
	// Docs mounts /api/docs and /api/openapi/*.yaml. Keep false in production.
	Docs bool `mapstructure:"docs"`
	// ShutdownDelay is how long the server keeps serving after SIGTERM with
	// /api/readyz already answering 503, so a load balancer that polls it
	// stops routing before the listener closes. 0 (default) closes at once;
	// behind Kubernetes set it to at least one readiness probe period.
	ShutdownDelay time.Duration `mapstructure:"shutdown_delay"`
	// ShutdownTimeout bounds the drain of in-flight requests after the
	// listener closed; what is still running then is cut off. Default 15s.
	// terminationGracePeriodSeconds must exceed shutdown_delay + shutdown_timeout.
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout"`
	// Timeout is the server-side deadline of one RPC (platform/server
	// timeout interceptor): the use case's context expires and the client
	// gets DEADLINE_EXCEEDED. 0 = none. config.Load defaults it to 10s.
	Timeout time.Duration `mapstructure:"timeout"`
	// RateLimit is the token-bucket limit on RPCs (platform/server rate
	// limit interceptor). Off unless RPS is set.
	RateLimit RateLimit `mapstructure:"rate_limit"`
}

// RateLimit configures the rate limit interceptor: a token bucket refilled
// at RPS per second holding Burst tokens, either one bucket for the whole
// server (By "global") or one per client IP (By "peer", the connection's
// peer address — one key for everyone behind a proxy that does not preserve
// it). A request with no token gets RESOURCE_EXHAUSTED and Retry-After.
type RateLimit struct {
	RPS   float64 `mapstructure:"rps"`
	Burst int     `mapstructure:"burst"` // 0 = RPS rounded up
	By    string  `mapstructure:"by"`    // global | peer
}

// By values of RateLimit.By.
const (
	RateLimitGlobal = "global"
	RateLimitPeer   = "peer"
)

// DefaultAdminRole is auth.admin_role when unset.
const DefaultAdminRole = "admin"

// Auth configures the server's auth interceptor (platform/server.NewAuthInterceptor):
// who an RPC runs as, carried to use cases as contextx.Principal. What a method
// admits, public methods included, is declared in its proto (common.v1.authz),
// not here.
type Auth struct {
	// Mode: "off" (no interceptor, every call is anonymous), "optional"
	// (a credential is verified when present, a call without one is
	// anonymous), "required" (no valid credential → Unauthenticated).
	Mode string `mapstructure:"mode"`
	// APIKeys are static keys as "name=key[:role|role…][,name=key…]" (one
	// string so an env var can carry it). A matching X-API-Key header makes
	// the principal {Subject: name, Roles: roles, Method: "api_key"}.
	APIKeys string `mapstructure:"api_keys" secret:"true"`
	// AdminRole is the role that holds the platform.admin permission, which
	// admin.v1.AdminService declares (default DefaultAdminRole); with auth.mode
	// off nothing is checked.
	AdminRole string `mapstructure:"admin_role"`
	JWT       JWT    `mapstructure:"jwt"`
	// OIDC is the external-login verifier (platform/oidc). Off by default; while
	// off, nothing about it is read or validated. On, the rpc also needs a
	// server.ExternalIdentityResolver wired in apps/rpc, or it refuses to start.
	OIDC OIDC `mapstructure:"oidc"`
	// ResolverTimeout bounds one server.CredentialResolver lookup (a
	// database read behind an X-API-Key the config does not know, when the
	// application wires a resolver). Auth runs outside http.timeout, so without this a stuck database
	// would hold every authenticating request. Default 2s; 0 = unbounded.
	ResolverTimeout time.Duration `mapstructure:"resolver_timeout"`
}

// JWT verifies `Authorization: Bearer <token>`: exactly one of HS256Secret
// (HS256) or PublicKey (PEM: RSA → RS256/384/512, EC → ES256/384/512, Ed25519 →
// EdDSA) must be set when auth is on and a JWT is expected. The token must
// carry exp, and iss / aud when Issuer / Audience are set. Claims read into
// the principal: sub, name, roles ([]string).
type JWT struct {
	Issuer      string `mapstructure:"issuer"`
	Audience    string `mapstructure:"audience"`
	HS256Secret string `mapstructure:"hs256_secret" secret:"true"`
	PublicKey   string `mapstructure:"public_key"`
}

// OIDC configures the multi-issuer OIDC token verifier (platform/oidc). Login
// itself happens at the IdP; the verifier only turns a bearer token into a
// verified external identity. The issuer list comes from the config file (a
// list does not fit an env var); enabled can still be flipped by APP_AUTH_OIDC_ENABLED.
type OIDC struct {
	Enabled bool         `mapstructure:"enabled"`
	Issuers []OIDCIssuer `mapstructure:"issuers"`
}

// OIDCIssuer is one trusted issuer and how its identities are used.
type OIDCIssuer struct {
	// Issuer must equal the token's iss exactly (a trailing slash matters). It
	// is also where /.well-known/openid-configuration lives.
	Issuer string `mapstructure:"issuer"`
	// Audience is our client id at this issuer; a token's aud must contain it.
	Audience string `mapstructure:"audience"`
	// Mapping is what an identity with no account yet may do (bound |
	// auto_provision, default bound). The platform only checks the value is one
	// of the two; it is for the ExternalIdentityResolver an application wires to
	// read, and nothing in the platform acts on it.
	Mapping string `mapstructure:"mapping"`
	// AllowInsecureIssuer lets an http:// issuer on a non-loopback host through
	// (dev compose / kind, where the name resolves inside the cluster). Never
	// set it in production.
	AllowInsecureIssuer bool `mapstructure:"allow_insecure_issuer"`
}

// Mapping values of OIDCIssuer.Mapping.
const (
	MappingBound         = "bound"
	MappingAutoProvision = "auto_provision"
)

// EffectiveMapping is Mapping with the fail-closed default applied.
func (i OIDCIssuer) EffectiveMapping() string {
	if i.Mapping == "" {
		return MappingBound
	}

	return i.Mapping
}

// CheckIssuerURL is the issuer policy: an
// absolute https URL, or http only when the host is a loopback literal
// (localhost, 127.0.0.0/8, ::1) or insecure is true; no query or fragment.
// "Loopback" is judged on the host as written, never on what it resolves to.
func CheckIssuerURL(issuer string, insecure bool) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("issuer %q is not an absolute URL with a host", issuer)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("issuer %q must not carry a query", issuer)
	}
	if u.Fragment != "" || strings.Contains(issuer, "#") {
		return fmt.Errorf("issuer %q must not carry a fragment", issuer)
	}

	return CheckEndpointURL(issuer, insecure)
}

// CheckEndpointURL is the scheme/host half of the issuer policy, also applied
// to the endpoints an issuer's discovery document points at (jwks_uri): https,
// or http only for a loopback host or when insecure is true.
func CheckEndpointURL(raw string, insecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%q is not an absolute URL with a host", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !insecure && !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("%q uses http on a non-loopback host: use https, or set allow_insecure_issuer for a dev issuer", raw)
		}
	default:
		return fmt.Errorf("%q has scheme %q (want https, or http for loopback / allow_insecure_issuer)", raw, u.Scheme)
	}

	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// Mode values of Auth.Mode.
const (
	AuthOff      = "off"
	AuthOptional = "optional"
	AuthRequired = "required"
)

// Postgres configures the shared connection pool. An empty URL means "no
// database": apps fall back to in-memory repositories (local dev, tests).
type Postgres struct {
	URL string `mapstructure:"url" secret:"true"` // e.g. postgres://user:pass@host:5432/db?sslmode=disable

	// ExpectTarget, when set, is the host:port every connection attempt for URL
	// must dial; NewDB refuses to connect otherwise. It catches a host= (or a
	// host list) in the URL sending the pool somewhere other than intended.
	// Empty = no check. Only the target is checked, not TLS.
	ExpectTarget string `mapstructure:"expect_target"`

	// MaxOpenConns caps the connections this process opens (database/sql
	// SetMaxOpenConns): a query past the cap waits for a free one. 0 =
	// unlimited, which is database/sql's own default and an explicit opt-out
	// here. The total a deployment can open is replicas x this, and it must stay
	// below the server's max_connections (docs/operations.md).
	MaxOpenConns int `mapstructure:"max_open_conns"`
	// MaxIdleConns is how many connections stay open when idle. 0 = database/sql's
	// default (2). Must not exceed MaxOpenConns when that is capped.
	MaxIdleConns int `mapstructure:"max_idle_conns"`
	// ConnMaxLifetime recycles a connection after this age, so a pool does not
	// pin itself to one backend after a failover or a pgbouncer / DNS change.
	// 0 = never.
	ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`
	// ConnMaxIdleTime closes a connection idle this long, so a burst's extra
	// connections go back to the server. 0 = never.
	ConnMaxIdleTime time.Duration `mapstructure:"conn_max_idle_time"`
}

// Redis configures the Redis the worker uses as its broker when
// worker.broker is "redis" (platform/eventbus Redis Streams). Nothing else
// reads it, and with the default broker the worker does not even connect
// (apps/worker ProvideRedis), so a URL pointing at a Redis that is not
// running is harmless there.
type Redis struct {
	URL string `mapstructure:"url" secret:"true"` // e.g. redis://:pass@host:6379/0
}

// OTel configures OpenTelemetry export (traces + bridged Prometheus metrics)
// over OTLP/gRPC. An empty Endpoint disables it: providers become no-ops.
type OTel struct {
	Endpoint string `mapstructure:"endpoint"` // host:port, e.g. 127.0.0.1:4317
	Insecure bool   `mapstructure:"insecure"` // plaintext gRPC (local collectors)
	// ServiceName becomes service.name (Prometheus job); empty = executable name.
	ServiceName string `mapstructure:"service_name"`
}

// Worker configures apps/worker, the process that runs every BC's event
// consumers (platform/eventbus).
type Worker struct {
	// ConsumerGroup names the offset cursor: replicas sharing a group split
	// the work; a new group starts from the beginning of every topic.
	ConsumerGroup string `mapstructure:"consumer_group"`
	// Broker is where the handlers read from: "postgres" consumes the outbox
	// tables directly; "redis" has the worker forward each outbox table into a
	// Redis Stream and consume that (needs redis.url). The outbox stays the
	// write path either way.
	Broker string `mapstructure:"broker"`
	// StartFrom is where a consumer group that has NO cursor yet begins:
	// "beginning" replays every retained message, "latest" starts after what
	// is already there. A group that already has a cursor is never moved, so
	// this only matters the first time a group name (or the forwarder) appears.
	StartFrom string `mapstructure:"start_from"`
	// HandlerTimeout bounds one handler attempt (the consumer-side twin of
	// HTTP.Timeout): the use case's context expires, the attempt fails and is
	// retried, then parked on the poison topic. 0 = none.
	HandlerTimeout time.Duration `mapstructure:"handler_timeout"`
	// PollInterval is how long each Postgres subscriber waits before it
	// queries its outbox table again after finding nothing. It bounds how soon
	// an idle consumer sees a new event, and costs one query per subscriber
	// (handler topics x BCs, plus the redis forwarder) per replica per
	// interval. Only the postgres broker (and the forwarder's SQL side) polls.
	// Must be positive.
	PollInterval time.Duration `mapstructure:"poll_interval"`
}

// Broker values of Worker.Broker.
const (
	BrokerPostgres = "postgres"
	BrokerRedis    = "redis"
)

// StartFrom values of Worker.StartFrom.
const (
	StartFromBeginning = "beginning"
	StartFromLatest    = "latest"
)

// Log configures the structured logger.
type Log struct {
	Level  string `mapstructure:"level"`  // debug | info | warn | error
	Format string `mapstructure:"format"` // json | text
}

// EnvPrefix is the prefix of every environment override (APP_HTTP_ADDR, ...).
const EnvPrefix = "APP"

// FileEnv names the env var that points at an explicit config file.
const FileEnv = EnvPrefix + "_CONFIG"

// OverlayEnv names the env var that points at the overlay: one YAML file holding secret keys only
// (a Secrets Store CSI mount in a cluster, configs/local.secrets.yaml locally).
const OverlayEnv = EnvPrefix + "_CONFIG_OVERLAY"

// Load builds AppConfig from defaults, an optional base YAML file, an optional overlay of secret keys
// and APP_* env vars.
//
// No error it returns carries a configuration value from the overlay or the environment: file
// errors, YAML errors and decode errors quote the value they stop at, so those are reported as a
// fixed class plus a path and key names.
func Load() (*AppConfig, error) {
	v := viper.New()
	setDefaults(v)

	v.SetEnvPrefix(EnvPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	secrets := SecretKeys()
	if err := readFile(v); err != nil {
		return nil, err
	}
	if err := refuseSecretsInBase(v.ConfigFileUsed(), secrets); err != nil {
		return nil, err
	}
	if err := refuseRemoved(v); err != nil {
		return nil, err
	}
	// APP_CONFIG_OVERLAY is read through viper too, like APP_CONFIG: an empty value is not set.
	if path := v.GetString("config_overlay"); path != "" {
		if err := mergeOverlay(v, path, secrets); err != nil {
			return nil, err
		}
	}

	var cfg AppConfig
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, decodeError(err)
	}

	return &cfg, cfg.validate()
}

// SecretKeys is the set of dotted keys (as the YAML spells them, lower case) of the AppConfig fields
// tagged `secret:"true"`. It is derived from the struct on every call and written nowhere else.
func SecretKeys() map[string]bool {
	keys := map[string]bool{}
	var walk func(rt reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("mapstructure"), ",")
			if name == "" || name == "-" {
				continue
			}
			key := prefix + name
			if f.Tag.Get("secret") == "true" {
				keys[key] = true
			}
			if f.Type.Kind() == reflect.Struct {
				walk(f.Type, key+".")
			}
		}
	}
	walk(reflect.TypeFor[AppConfig](), "")

	return keys
}

// fileKeys is the leaf key set of one YAML file, read on its own: a viper that has no defaults, no env
// and no other file, so every key it lists is a key this file spells. (The Load viper cannot answer
// that: every secret key has a default, so its AllKeys lists them all, and after a merge no key
// says which file it came from.) Keys are lower-cased and a dotted key spelled flat is the same key
// as the nested one. A key whose value is null is listed; an empty mapping holds no key.
func fileKeys(data []byte) (*viper.Viper, []string, error) {
	f := viper.New()
	f.SetConfigType("yaml")
	if err := f.ReadConfig(bytes.NewReader(data)); err != nil {
		return nil, nil, err //nolint:wrapcheck // the callers decide what may be said about it
	}
	keys := f.AllKeys()
	slices.Sort(keys)

	return f, keys, nil
}

// refuseSecretsInBase fails when the base file spells a secret key, whatever the value, empty and null included.
// path "" is no file. The parse error of the base file itself is reported as it always was, with its text.
func refuseSecretsInBase(path string, secrets map[string]bool) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	_, keys, err := fileKeys(data)
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	var found []string
	for _, k := range keys {
		if secrets[k] {
			found = append(found, k)
		}
	}
	if len(found) == 0 {
		return nil
	}

	return fmt.Errorf("%s sets secret key(s) %s: a secret does not belong in the base config file. Move them to the overlay file "+
		"named by %s (locally configs/local.secrets.yaml, seeded from configs/secrets.example.yaml by `task config`), or set the "+
		"APP_<SECTION>_<KEY> env var",
		path, strings.Join(found, ", "), OverlayEnv)
}

// mergeOverlay reads the overlay and merges it over what v holds. The overlay holds secret keys and nothing
// else; its errors name the file, a class and key names, never a value or the text of a parser's error.
func mergeOverlay(v *viper.Viper, path string, secrets map[string]bool) error {
	prefix := OverlayEnv + "=" + path + ": "
	data, err := os.ReadFile(path) // follows symlinks: a Secrets Store CSI mount is a symlink chain
	if err != nil {
		class := "cannot be read"
		switch {
		case errors.Is(err, os.ErrNotExist):
			class = "does not exist"
		case errors.Is(err, os.ErrPermission):
			class = "is not readable (permission denied)"
		}

		return errors.New(prefix + "the file " + class)
	}
	f, keys, err := fileKeys(data)
	if err != nil {
		return errors.New(prefix + "not a YAML mapping (the parser's message is withheld: it quotes values)")
	}
	allowed := make([]string, 0, len(secrets))
	for k := range secrets {
		allowed = append(allowed, k)
	}
	slices.Sort(allowed)
	var stray, empty, shape []string
	for _, k := range keys {
		switch val := f.Get(k); {
		case !secrets[k]:
			stray = append(stray, k)
		case val == nil:
			empty = append(empty, k)
		case reflect.ValueOf(val).Kind() == reflect.Map || reflect.ValueOf(val).Kind() == reflect.Slice:
			shape = append(shape, k)
		}
	}
	switch {
	case len(stray) > 0:
		return fmt.Errorf("%sonly secret keys may be set here, not: %s (secret keys: %s)", prefix, strings.Join(stray, ", "), strings.Join(allowed, ", "))
	case len(empty) > 0:
		return fmt.Errorf("%skey(s) %s are null: give a value, or leave the key out", prefix, strings.Join(empty, ", "))
	case len(shape) > 0:
		return fmt.Errorf("%skey(s) %s must be a single value, not a list or a mapping", prefix, strings.Join(shape, ", "))
	}
	if err := v.MergeConfig(bytes.NewReader(data)); err != nil {
		return errors.New(prefix + "cannot be merged (the parser's message is withheld: it quotes values)")
	}

	return nil
}

// decodeError reports a failed decode by the keys it failed on. The decoder's text quotes the value
// that did not fit, and a value can be a secret from the overlay or from env, so none of it is passed on.
func decodeError(err error) error {
	keys := decodeKeys(err)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if len(keys) == 0 {
		return errors.New("decode config: failed (the decoder's message is withheld: it quotes values)")
	}

	return fmt.Errorf("decode config: wrong type or format for %s (the decoder's message is withheld: it quotes values)", strings.Join(keys, ", "))
}

// decodeKeys is the field names of the innermost decode errors in err, which mapstructure joins.
func decodeKeys(err error) []string {
	var keys []string
	if joined, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // a joined error is walked, not matched
		for _, e := range joined.Unwrap() {
			keys = append(keys, decodeKeys(e)...)
		}

		return keys
	}
	var de *mapstructure.DecodeError
	if !errors.As(err, &de) {
		return nil
	}
	if inner := decodeKeys(de.Unwrap()); len(inner) > 0 {
		return inner
	}

	return []string{de.Name()}
}

// removedAuthPublic is a key that no longer exists. viper drops a key nothing
// reads without a word, and a deployment that sets this one believes some
// procedures need no credential, so it is refused.
const removedAuthPublic = "auth.public"

// refuseRemoved fails when the file or the environment still sets a removed key,
// whatever the value, empty included.
func refuseRemoved(v *viper.Viper) error {
	env := EnvPrefix + "_" + strings.ToUpper(strings.ReplaceAll(removedAuthPublic, ".", "_"))
	_, inEnv := os.LookupEnv(env)
	// AllKeys lists a key whose value is null too; the prefix covers a mapping.
	inFile := slices.ContainsFunc(v.AllKeys(), func(k string) bool {
		return k == removedAuthPublic || strings.HasPrefix(k, removedAuthPublic+".")
	}) || v.InConfig(removedAuthPublic)
	if !inEnv && !inFile {
		return nil
	}

	return fmt.Errorf("%s (env %s) was removed: delete it, and declare a method public in its proto, option (common.v1.authz) = {public: true}", removedAuthPublic, env)
}

// validateOIDC checks auth.oidc only when it is enabled. With a legacy auth.jwt
// verifier configured, its issuer must be pinned and differ from every OIDC
// issuer: a wildcard legacy verifier would
// otherwise share a trust boundary with the OIDC one.
func (a Auth) validateOIDC() error {
	if !a.OIDC.Enabled {
		return nil
	}
	if len(a.OIDC.Issuers) == 0 {
		return errors.New("auth.oidc.enabled needs at least one entry in auth.oidc.issuers")
	}
	seen := map[string]bool{}
	for n, is := range a.OIDC.Issuers {
		if is.Issuer == "" {
			return fmt.Errorf("auth.oidc.issuers[%d]: issuer must not be empty", n)
		}
		if err := CheckIssuerURL(is.Issuer, is.AllowInsecureIssuer); err != nil {
			return fmt.Errorf("auth.oidc.issuers[%d]: %w", n, err)
		}
		if is.Audience == "" {
			return fmt.Errorf("auth.oidc.issuers[%d] (%s): audience (our client id) must not be empty", n, is.Issuer)
		}
		switch is.EffectiveMapping() {
		case MappingBound, MappingAutoProvision:
		default:
			return fmt.Errorf("auth.oidc.issuers[%d] (%s): invalid mapping %q (want bound|auto_provision)", n, is.Issuer, is.Mapping)
		}
		if seen[is.Issuer] {
			return fmt.Errorf("auth.oidc.issuers[%d]: duplicate issuer %s", n, is.Issuer)
		}
		seen[is.Issuer] = true
	}
	if a.JWT.HS256Secret != "" || a.JWT.PublicKey != "" {
		switch {
		case a.JWT.Issuer == "":
			return errors.New("auth.jwt.issuer must be set (and pinned to the legacy issuer) when auth.oidc is enabled and auth.jwt is configured")
		case seen[a.JWT.Issuer]:
			return fmt.Errorf("auth.jwt.issuer %q must differ from every auth.oidc issuer", a.JWT.Issuer)
		}
	}

	return nil
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("http.addr", ":8080")
	v.SetDefault("http.docs", false)
	v.SetDefault("http.shutdown_delay", 0)
	v.SetDefault("http.shutdown_timeout", 15*time.Second)
	v.SetDefault("http.timeout", 10*time.Second)
	v.SetDefault("http.rate_limit.rps", 0)
	v.SetDefault("http.rate_limit.burst", 0)
	v.SetDefault("http.rate_limit.by", RateLimitGlobal)
	v.SetDefault("auth.mode", AuthOff)
	v.SetDefault("auth.api_keys", "")
	v.SetDefault("auth.admin_role", DefaultAdminRole)
	v.SetDefault("auth.jwt.issuer", "")
	v.SetDefault("auth.jwt.audience", "")
	v.SetDefault("auth.jwt.hs256_secret", "")
	v.SetDefault("auth.jwt.public_key", "")
	v.SetDefault("auth.oidc.enabled", false)
	v.SetDefault("auth.oidc.issuers", []OIDCIssuer{})
	v.SetDefault("auth.resolver_timeout", 2*time.Second)
	v.SetDefault("log.level", "info")
	v.SetDefault("log.format", "json")
	v.SetDefault("postgres.url", "")
	v.SetDefault("postgres.expect_target", "")
	v.SetDefault("postgres.max_open_conns", 25)
	v.SetDefault("postgres.max_idle_conns", 10)
	v.SetDefault("postgres.conn_max_lifetime", 30*time.Minute)
	v.SetDefault("postgres.conn_max_idle_time", 5*time.Minute)
	v.SetDefault("redis.url", "")
	v.SetDefault("otel.endpoint", "")
	v.SetDefault("otel.insecure", false)
	v.SetDefault("otel.service_name", "")
	v.SetDefault("worker.consumer_group", "worker")
	v.SetDefault("worker.broker", BrokerPostgres)
	v.SetDefault("worker.start_from", StartFromBeginning)
	v.SetDefault("worker.handler_timeout", 10*time.Second)
	v.SetDefault("worker.poll_interval", 200*time.Millisecond)
}

func readFile(v *viper.Viper) error {
	v.SetConfigType("yaml")

	// APP_CONFIG is read through viper too, so it honours the same prefix rules.
	if explicit := v.GetString("config"); explicit != "" {
		v.SetConfigFile(explicit)
		if err := v.ReadInConfig(); err != nil {
			return fmt.Errorf("read %s=%s: %w", FileEnv, explicit, err)
		}
		return nil
	}

	v.SetConfigName("config")
	v.AddConfigPath("configs")
	v.AddConfigPath(".")
	err := v.ReadInConfig()
	var notFound viper.ConfigFileNotFoundError
	if err != nil && !errors.As(err, &notFound) {
		return fmt.Errorf("read config file: %w", err)
	}

	return nil
}

func (x *AppConfig) validate() error {
	if x.HTTP.ShutdownDelay < 0 {
		return fmt.Errorf("invalid http.shutdown_delay %s (want >= 0)", x.HTTP.ShutdownDelay)
	}
	if x.HTTP.ShutdownTimeout <= 0 {
		return fmt.Errorf("invalid http.shutdown_timeout %s (want > 0)", x.HTTP.ShutdownTimeout)
	}
	if x.HTTP.Timeout < 0 {
		return fmt.Errorf("invalid http.timeout %s (want >= 0, 0 = none)", x.HTTP.Timeout)
	}
	if x.HTTP.RateLimit.RPS < 0 || x.HTTP.RateLimit.Burst < 0 {
		return fmt.Errorf("invalid http.rate_limit rps=%v burst=%d (want >= 0)", x.HTTP.RateLimit.RPS, x.HTTP.RateLimit.Burst)
	}
	if by := x.HTTP.RateLimit.By; by != RateLimitGlobal && by != RateLimitPeer {
		return fmt.Errorf("invalid http.rate_limit.by %q (want global|peer)", by)
	}
	if x.Log.Format != "json" && x.Log.Format != "text" {
		return fmt.Errorf("invalid log.format %q (want json|text)", x.Log.Format)
	}
	switch x.Auth.Mode {
	case AuthOff:
	case AuthOptional, AuthRequired:
		// No static key and no jwt is allowed here only when the application
		// wires a server.CredentialResolver, which then answers for keys the
		// config does not know (apps/rpc wires none, so there it is refused).
		// NewAuthInterceptor refuses when it has no credential source at all,
		// and server.New warns when the resolver is the only one.
	default:
		return fmt.Errorf("invalid auth.mode %q (want off|optional|required)", x.Auth.Mode)
	}
	if x.Auth.AdminRole == "" {
		return errors.New("auth.admin_role must not be empty")
	}
	if x.Postgres.MaxOpenConns < 0 || x.Postgres.MaxIdleConns < 0 {
		return errors.New("postgres.max_open_conns and postgres.max_idle_conns must not be negative (max_open_conns 0 = unlimited; max_idle_conns 0 = the database/sql default)")
	}
	if x.Postgres.MaxOpenConns > 0 && x.Postgres.MaxIdleConns > x.Postgres.MaxOpenConns {
		return fmt.Errorf("postgres.max_idle_conns %d exceeds postgres.max_open_conns %d", x.Postgres.MaxIdleConns, x.Postgres.MaxOpenConns)
	}
	if x.Postgres.ConnMaxLifetime < 0 || x.Postgres.ConnMaxIdleTime < 0 {
		return errors.New("postgres.conn_max_lifetime and postgres.conn_max_idle_time must not be negative (0 = never)")
	}
	if x.Auth.ResolverTimeout < 0 {
		return errors.New("auth.resolver_timeout must not be negative")
	}
	if x.Auth.JWT.HS256Secret != "" && x.Auth.JWT.PublicKey != "" {
		return errors.New("auth.jwt.hs256_secret and auth.jwt.public_key are exclusive")
	}
	if err := x.Auth.validateOIDC(); err != nil {
		return err
	}
	switch x.Worker.Broker {
	case BrokerPostgres:
	case BrokerRedis:
		if x.Redis.URL == "" {
			return errors.New("worker.broker is redis but redis.url is empty")
		}
	default:
		return fmt.Errorf("invalid worker.broker %q (want postgres|redis)", x.Worker.Broker)
	}
	if x.Worker.StartFrom != StartFromBeginning && x.Worker.StartFrom != StartFromLatest {
		return fmt.Errorf("invalid worker.start_from %q (want beginning|latest)", x.Worker.StartFrom)
	}
	if x.Worker.PollInterval <= 0 {
		return fmt.Errorf("invalid worker.poll_interval %s (want > 0)", x.Worker.PollInterval)
	}
	if x.Worker.HandlerTimeout < 0 {
		return fmt.Errorf("invalid worker.handler_timeout %s (want >= 0, 0 = none)", x.Worker.HandlerTimeout)
	}

	return nil
}
