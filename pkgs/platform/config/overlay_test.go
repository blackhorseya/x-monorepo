package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/blackhorseya/x-monorepo/pkgs/platform/config"
)

// sentinel stands for a secret value. No error Load returns may contain it: YAML and mapstructure errors quote the
// value they choke on.
const sentinel = "SENTINEL-8c1f0e5a-do-not-print"

// secretKeys is the contract: these four, nothing else. They are declared once, as a `secret:"true"` tag on the
// AppConfig field; auth.jwt.public_key is public data and is not one of them.
var secretKeys = []string{"auth.api_keys", "auth.jwt.hs256_secret", "postgres.url", "redis.url"}

// yamlFor renders one dotted key as nested YAML.
func yamlFor(key, value string) string {
	parts := strings.Split(key, ".")
	var b strings.Builder
	for i, p := range parts {
		b.WriteString(strings.Repeat("  ", i) + p + ":")
		if i == len(parts)-1 {
			b.WriteString(" " + value + "\n")
		} else {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// loadWith runs Load from an empty directory with base as $APP_CONFIG and overlay as $APP_CONFIG_OVERLAY
// ("" = not set). It returns the files' paths so a test can look for them in an error.
func loadWith(t *testing.T, base, overlay string, env ...string) (cfg *config.AppConfig, basePath, overlayPath string, err error) {
	t.Helper()
	dir := chdirTemp(t)
	for _, kv := range env { // after chdirTemp, which clears the APP_* it knows
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	if base != "" {
		basePath = filepath.Join(dir, "base.yaml")
		if err := os.WriteFile(basePath, []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("APP_CONFIG", basePath)
	}
	if overlay != "" {
		overlayPath = filepath.Join(dir, "secrets.yaml")
		if err := os.WriteFile(overlayPath, []byte(overlay), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("APP_CONFIG_OVERLAY", overlayPath)
	}
	cfg, err = config.Load()

	return cfg, basePath, overlayPath, err
}

func mustLoad(t *testing.T, base, overlay string) *config.AppConfig {
	t.Helper()
	cfg, _, _, err := loadWith(t, base, overlay)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	return cfg
}

func noSentinel(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(strings.ToLower(err.Error()), strings.ToLower(sentinel)) {
		t.Fatalf("the error carries a secret value: %q", err)
	}
}

// The secret key set comes from the struct and from nowhere else.
func TestSecretTag_MarksExactlyTheSecretKeys(t *testing.T) {
	var got []string
	var walk func(rt reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			key := prefix + f.Tag.Get("mapstructure")
			if f.Tag.Get("secret") == "true" {
				got = append(got, key)
			}
			if f.Type.Kind() == reflect.Struct {
				walk(f.Type, key+".")
			}
		}
	}
	walk(reflect.TypeFor[config.AppConfig](), "")
	slices.Sort(got)
	if !slices.Equal(got, secretKeys) {
		t.Fatalf("fields tagged secret:\"true\" = %v, want %v", got, secretKeys)
	}
}

// defaults < base < overlay < env, one cell per layer a key can actually come from. base cannot hold a secret key, so
// the layers a secret key passes through are default, overlay, env; a non-secret key passes through default, base, env.
func TestLoadOrder(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		cfg := mustLoad(t, "", "")
		if cfg.HTTP.Addr != ":8080" || cfg.Postgres.URL != "" {
			t.Fatalf("defaults: %+v %+v", cfg.HTTP, cfg.Postgres)
		}
	})
	t.Run("base beats default", func(t *testing.T) {
		if cfg := mustLoad(t, yamlFor("http.addr", `":9191"`), ""); cfg.HTTP.Addr != ":9191" {
			t.Fatalf("http.addr = %q", cfg.HTTP.Addr)
		}
	})
	t.Run("overlay beats default", func(t *testing.T) {
		cfg := mustLoad(t, yamlFor("http.addr", `":9191"`), yamlFor("postgres.url", "postgres://overlay"))
		if cfg.Postgres.URL != "postgres://overlay" || cfg.HTTP.Addr != ":9191" {
			t.Fatalf("overlay: url=%q addr=%q", cfg.Postgres.URL, cfg.HTTP.Addr)
		}
	})
	t.Run("overlay without a base file", func(t *testing.T) {
		if cfg := mustLoad(t, "", yamlFor("redis.url", "redis://overlay")); cfg.Redis.URL != "redis://overlay" {
			t.Fatalf("redis.url = %q", cfg.Redis.URL)
		}
	})
	t.Run("env beats overlay", func(t *testing.T) {
		cfg, _, _, err := loadWith(t, "", yamlFor("postgres.url", "postgres://overlay")+yamlFor("redis.url", "redis://overlay"), "APP_POSTGRES_URL=postgres://env")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Postgres.URL != "postgres://env" || cfg.Redis.URL != "redis://overlay" {
			t.Fatalf("env must win key by key: postgres=%q redis=%q", cfg.Postgres.URL, cfg.Redis.URL)
		}
	})
	t.Run("env beats base", func(t *testing.T) {
		cfg, _, _, err := loadWith(t, yamlFor("http.addr", `":9191"`), "", "APP_HTTP_ADDR=:7000")
		if err != nil || cfg.HTTP.Addr != ":7000" {
			t.Fatalf("http.addr = %q, %v", cfg.HTTP.Addr, err)
		}
	})
	t.Run("an empty APP_CONFIG_OVERLAY is not set", func(t *testing.T) {
		chdirTemp(t)
		t.Setenv("APP_CONFIG_OVERLAY", "")
		if _, err := config.Load(); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
}

// The path every existing deployment uses: no overlay, secrets from env. Same as before.
func TestOverlay_AbsentKeepsEnvOnlySecrets(t *testing.T) {
	cfg, _, _, err := loadWith(t, yamlFor("http.addr", `":9191"`), "",
		"APP_POSTGRES_URL=postgres://env", "APP_REDIS_URL=redis://env",
		"APP_AUTH_API_KEYS=ci=0123456789abcdefAAAA:admin", "APP_AUTH_JWT_HS256_SECRET=0123456789abcdef0123456789abcdef01")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Postgres.URL != "postgres://env" || cfg.Redis.URL != "redis://env" || cfg.Auth.APIKeys == "" || cfg.Auth.JWT.HS256Secret == "" {
		t.Fatalf("env-only secrets lost: %+v", cfg)
	}
}

// A secret key in the base file is refused, whatever the value, and the error says where to move it.
func TestBase_RefusesSecretKeys(t *testing.T) {
	variants := map[string]func(key string) string{
		"value":      func(k string) string { return yamlFor(k, "x-"+sentinel) },
		"empty":      func(k string) string { return yamlFor(k, `""`) },
		"null":       func(k string) string { return yamlFor(k, "null") },
		"no value":   func(k string) string { return yamlFor(k, "") },
		"other case": func(k string) string { return strings.ToUpper(yamlFor(k, "x-"+sentinel)) },
		"flat key":   func(k string) string { return `"` + k + `": x-` + sentinel + "\n" },
		"flat other": func(k string) string { return `"` + strings.ToUpper(k) + `": x-` + sentinel + "\n" },
	}
	for _, key := range secretKeys {
		for name, render := range variants {
			t.Run(key+"/"+name, func(t *testing.T) {
				_, basePath, _, err := loadWith(t, render(key), "")
				if err == nil {
					t.Fatalf("a base file holding %s was accepted", key)
				}
				for _, want := range []string{key, basePath, "APP_CONFIG_OVERLAY"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not mention %q", err, want)
					}
				}
				noSentinel(t, err)
			})
		}
	}
	t.Run("an empty mapping in place of the value is refused too (by the decode step)", func(t *testing.T) {
		if _, _, _, err := loadWith(t, "postgres:\n  url: {}\n", ""); err == nil {
			t.Fatal("a base file holding postgres.url: {} was accepted")
		}
		if _, _, _, err := loadWith(t, "", "postgres:\n  url: {}\n"); err == nil {
			t.Fatal("an overlay holding postgres.url: {} was accepted")
		}
	})
	t.Run("the discovered ./configs/config.yaml is a base file too", func(t *testing.T) {
		dir := chdirTemp(t)
		if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "configs", "config.yaml"), []byte(yamlFor("postgres.url", "postgres://file")), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(); err == nil || !strings.Contains(err.Error(), "postgres.url") {
			t.Fatalf("Load = %v, want a refusal naming postgres.url", err)
		}
	})
	t.Run("every offending key is named", func(t *testing.T) {
		_, _, _, err := loadWith(t, yamlFor("postgres.url", "x")+yamlFor("redis.url", "y"), "")
		if err == nil || !strings.Contains(err.Error(), "postgres.url") || !strings.Contains(err.Error(), "redis.url") {
			t.Fatalf("error = %v, want both keys", err)
		}
	})
	t.Run("auth.jwt.public_key is public data", func(t *testing.T) {
		if cfg := mustLoad(t, yamlFor("auth.jwt.public_key", "pem"), ""); cfg.Auth.JWT.PublicKey != "pem" {
			t.Fatalf("public_key = %q", cfg.Auth.JWT.PublicKey)
		}
	})
	t.Run("a base file without secrets still loads unknown keys", func(t *testing.T) {
		mustLoad(t, "nonsense:\n  key: 1\n"+yamlFor("http.addr", `":9191"`), "")
	})
}

// The overlay holds secret keys and nothing else.
func TestOverlay_StrictKeys(t *testing.T) {
	t.Run("every secret key is accepted", func(t *testing.T) {
		cfg := mustLoad(t, "", "postgres:\n  url: postgres://o\nredis:\n  url: redis://o\nauth:\n  api_keys: a=0123456789abcdefAAAA\n  jwt:\n    hs256_secret: 0123456789abcdef0123456789abcdef01\n")
		if cfg.Postgres.URL != "postgres://o" || cfg.Redis.URL != "redis://o" || cfg.Auth.APIKeys != "a=0123456789abcdefAAAA" || cfg.Auth.JWT.HS256Secret != "0123456789abcdef0123456789abcdef01" {
			t.Fatalf("overlay not applied: %+v", cfg)
		}
	})
	t.Run("case and flat-key spellings of a secret key are accepted", func(t *testing.T) {
		if cfg := mustLoad(t, "", "Postgres:\n  URL: postgres://o\n"); cfg.Postgres.URL != "postgres://o" {
			t.Fatalf("other case: %q", cfg.Postgres.URL)
		}
		if cfg := mustLoad(t, "", `"postgres.url": postgres://o`+"\n"); cfg.Postgres.URL != "postgres://o" {
			t.Fatalf("flat key: %q", cfg.Postgres.URL)
		}
	})
	t.Run("an empty file is no secrets", func(t *testing.T) {
		chdirTemp(t)
		path := filepath.Join(t.TempDir(), "empty.yaml")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("APP_CONFIG_OVERLAY", path)
		if _, err := config.Load(); err != nil {
			t.Fatalf("empty overlay: %v", err)
		}
	})
	for name, overlay := range map[string]string{
		"a non-secret key":           yamlFor("http.addr", `":9191"`),
		"a public key":               yamlFor("auth.jwt.public_key", "pem"),
		"a typo next to a real key":  yamlFor("postgres.uri", "x-"+sentinel),
		"an unknown key":             "nonsense: x-" + sentinel + "\n",
		"a non-secret in other case": yamlFor("HTTP.ADDR", `":9191"`),
		"a non-secret as a flat key": `"http.addr": ":9191"` + "\n",
		"a typo in other case":       "Postgres:\n  Uri: x-" + sentinel + "\n",
		"a typo as a flat key":       `"postgres.uri": x-` + sentinel + "\n",
		"a secret and a stray key":   yamlFor("postgres.url", "x") + yamlFor("log.level", "debug"),
		"a section holding a scalar": "postgres: x-" + sentinel + "\n",
		"a null secret":              yamlFor("postgres.url", "null"),
		"a secret with no value":     yamlFor("redis.url", ""),
		"a null section":             "postgres:\n",
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			_, _, overlayPath, err := loadWith(t, "", overlay)
			if err == nil {
				t.Fatalf("overlay %q was accepted", overlay)
			}
			if !strings.Contains(err.Error(), overlayPath) {
				t.Errorf("error %q does not name the overlay file %s", err, overlayPath)
			}
			noSentinel(t, err)
		})
	}
}

// Whatever goes wrong with the overlay, the error is a fixed class + the path + a key name, never what the parsers quote.
func TestOverlay_ErrorsCarryNoSecretValue(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		chdirTemp(t)
		path := filepath.Join(t.TempDir(), "missing-"+sentinel+".yaml")
		t.Setenv("APP_CONFIG_OVERLAY", path)
		_, err := config.Load()
		if err == nil || !strings.Contains(err.Error(), "APP_CONFIG_OVERLAY") {
			t.Fatalf("Load = %v, want a refusal naming APP_CONFIG_OVERLAY", err)
		}
	})
	t.Run("a directory", func(t *testing.T) {
		chdirTemp(t)
		t.Setenv("APP_CONFIG_OVERLAY", t.TempDir())
		if _, err := config.Load(); err == nil {
			t.Fatal("a directory was accepted as the overlay")
		}
	})
	for name, overlay := range map[string]string{
		"not YAML":                  "postgres: {url: x-" + sentinel + "\n  : [\n",
		"a list at the top":         "- postgres\n- x-" + sentinel + "\n",
		"a scalar at the top":       "x-" + sentinel + "\n",
		"wrong type, a list":        "auth:\n  api_keys: [x-" + sentinel + "]\n",
		"wrong type, a mapping":     "postgres:\n  url: {a: x-" + sentinel + "}\n",
		"wrong type, a nested list": "auth:\n  jwt:\n    hs256_secret:\n      - x-" + sentinel + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, overlayPath, err := loadWith(t, "", overlay)
			if err == nil {
				t.Fatalf("overlay %q was accepted", overlay)
			}
			if !strings.Contains(err.Error(), overlayPath) && !strings.Contains(err.Error(), "decode config") {
				t.Errorf("error %q names neither the overlay file nor the decode step", err)
			}
			noSentinel(t, err)
		})
	}
	t.Run("a type error after the merge names the key", func(t *testing.T) {
		_, _, _, err := loadWith(t, "", "auth:\n  api_keys: [x-"+sentinel+"]\n")
		if err == nil || !strings.Contains(err.Error(), "auth.api_keys") {
			t.Fatalf("error = %v, want it to name auth.api_keys", err)
		}
		noSentinel(t, err)
	})
	// The decode step after the merge is shared: a base file's own bad value is reported through it too.
	t.Run("the shared decode error never prints a value either", func(t *testing.T) {
		_, _, _, err := loadWith(t, "http:\n  timeout: x-"+sentinel+"\n", yamlFor("postgres.url", "postgres://o"))
		if err == nil {
			t.Fatal("a bad http.timeout was accepted")
		}
		noSentinel(t, err)
	})
	t.Run("a secret that fails validation is not printed", func(t *testing.T) {
		_, _, _, err := loadWith(t, "", yamlFor("auth.jwt.hs256_secret", "x-"+sentinel)+"")
		noSentinel(t, err)
	})
}

// The mount a Secrets Store CSI driver makes: the file is a symlink into ..data, itself a symlink to a timestamped
// directory that the driver swaps atomically. Reading has to follow both.
func TestOverlay_FollowsCSISymlinks(t *testing.T) {
	chdirTemp(t)
	mount := t.TempDir()
	stamp := filepath.Join(mount, "..2026_12_02_00_00_00.1234")
	if err := os.Mkdir(stamp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stamp, "secrets.yaml"), []byte(yamlFor("postgres.url", "postgres://csi")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(stamp), filepath.Join(mount, "..data")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(mount, "secrets.yaml")
	if err := os.Symlink(filepath.Join("..data", "secrets.yaml"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_CONFIG_OVERLAY", link)

	cfg, err := config.Load()
	if err != nil || cfg.Postgres.URL != "postgres://csi" {
		t.Fatalf("Load through the CSI layout = %q, %v", cfg.Postgres.URL, err)
	}
}

// The files in the repo that a developer starts from: the base one holds no secret, the secrets one is a valid overlay.
func TestExamples_KeepTheBoundary(t *testing.T) {
	base, err := filepath.Abs(filepath.Join("..", "..", "..", "configs", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := filepath.Abs(filepath.Join("..", "..", "..", "configs", "secrets.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	chdirTemp(t)
	t.Setenv("APP_CONFIG", base)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.example.yaml on its own: %v", err)
	}
	if cfg.Postgres.URL != "" || cfg.Redis.URL != "" || cfg.Auth.APIKeys != "" || cfg.Auth.JWT.HS256Secret != "" {
		t.Fatalf("config.example.yaml carries a secret key: %+v", cfg)
	}

	if _, err := os.Stat(secrets); err != nil {
		t.Fatalf("configs/secrets.example.yaml: %v", err)
	}
	t.Setenv("APP_CONFIG_OVERLAY", secrets)
	cfg, err = config.Load()
	if err != nil {
		t.Fatalf("config.example.yaml + secrets.example.yaml: %v", err)
	}
	if cfg.Postgres.URL == "" || cfg.Redis.URL == "" {
		t.Fatalf("secrets.example.yaml does not carry the local postgres.url / redis.url: %+v", cfg)
	}
}
