package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackhorseya/x-monorepo/pkgs/platform/config"
)

// Review findings on the first version: the source rules are about which keys a file spells and what
// shape they have, so they have to hold when env also supplies the key, and they must not echo a name
// or a value the file supplied.

// The matrix: every secret key × every value shape × env supplying the key or not × base or overlay. The source check
// looks at the file alone, so env cannot change the answer: a mapping, a list or a null never passes, and a scalar in the
// base file never passes either. Only a scalar in the overlay does.
func TestSource_ShapeMatrix(t *testing.T) {
	envFor := map[string]string{
		"redis.url":             "APP_REDIS_URL=redis://unused:6379/0",
		"postgres.url":          "APP_POSTGRES_URL=postgres://unused/db",
		"auth.api_keys":         "APP_AUTH_API_KEYS=ops=0123456789abcdefAAAA",
		"auth.jwt.hs256_secret": "APP_AUTH_JWT_HS256_SECRET=0123456789abcdef0123456789abcdef01",
	}
	shapes := []struct {
		name, yaml    string
		overlayAccept bool // the only accepted cell: a scalar in the overlay
	}{
		{"scalar", "x-" + sentinel, true},
		{"null", "null", false},
		{"empty mapping", "{}", false},
		{"mapping with a value", "{password: " + sentinel + "}", false},
		{"mapping with a key", "{" + sentinel + ": 1}", false},
		{"list", "[" + sentinel + "]", false},
	}
	for _, key := range secretKeys {
		for _, sh := range shapes {
			for _, where := range []string{"base", "overlay"} {
				for _, withEnv := range []bool{false, true} {
					name := where + "/" + key + "/" + sh.name
					var env []string
					if withEnv {
						name += "/env"
						env = []string{envFor[key]}
					}
					t.Run(name, func(t *testing.T) {
						file := yamlFor(key, sh.yaml)
						base, overlay := file, ""
						if where == "overlay" {
							base, overlay = "", file
						}
						cfg, _, _, err := loadWith(t, base, overlay, env...)
						if where == "overlay" && sh.overlayAccept {
							if err != nil {
								t.Fatalf("a scalar in the overlay must load (env=%v): %v", withEnv, err)
							}
							want := "x-" + sentinel // the file's value; env, when it is set, wins
							if withEnv {
								_, want, _ = strings.Cut(envFor[key], "=")
							}
							if got := secretValue(cfg, key); got != want {
								t.Fatalf("%s = %q, want %q (env=%v)", key, got, want, withEnv)
							}

							return
						}
						if err == nil {
							t.Fatalf("%s %q (env=%v) was accepted", where, file, withEnv)
						}
						if !strings.Contains(err.Error(), key) {
							t.Errorf("error %q does not name %s", err, key)
						}
						noSentinel(t, err)
					})
				}
			}
		}
	}
}

// The overlay selector is the APP_CONFIG_OVERLAY env var and nothing a file says.
func TestSource_SelectorIsOnlyTheEnvVar(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.yaml")
	if err := os.WriteFile(valid, []byte(yamlFor("redis.url", "redis://from-a-file-named-by-base")), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.yaml")
	for name, key := range map[string]string{"config_overlay": "config_overlay", "config.overlay": "config:\n  overlay", "other case": "CONFIG_OVERLAY"} {
		for pathName, path := range map[string]string{"missing": missing, "valid": valid} {
			t.Run(name+"/"+pathName, func(t *testing.T) {
				base := key + ": " + path + "\n"
				cfg, _, _, err := loadWith(t, base, "")
				if err != nil {
					t.Fatalf("a base key %q must be ignored like any unknown base key: %v", key, err)
				}
				if cfg.Redis.URL != "" {
					t.Fatalf("the base file chose the overlay: redis.url = %q", cfg.Redis.URL)
				}
			})
		}
	}
	t.Run("an empty env var with a base key of that name", func(t *testing.T) {
		cfg, _, _, err := loadWith(t, "config_overlay: "+valid+"\n", "", "APP_CONFIG_OVERLAY=")
		if err != nil || cfg.Redis.URL != "" {
			t.Fatalf("Load = %v, redis.url=%q", err, cfg.Redis.URL)
		}
	})
	t.Run("the env var still selects", func(t *testing.T) {
		cfg, _, _, err := loadWith(t, "config_overlay: "+missing+"\n", "", "APP_CONFIG_OVERLAY="+valid)
		if err != nil || cfg.Redis.URL != "redis://from-a-file-named-by-base" {
			t.Fatalf("Load = %v, redis.url=%q", err, cfg.Redis.URL)
		}
	})
}

// A name or a value the overlay supplies is never echoed. An unknown key is reported by the schema path it
// sits under; a known non-secret key by its own name.
func TestSource_DiagnosticsNeverEchoWhatTheFileSupplied(t *testing.T) {
	for name, overlay := range map[string]string{
		"a key inside a secret mapping":       "redis:\n  url:\n    " + sentinel + ": 1\n",
		"a key inside a secret mapping, up":   "redis:\n  url:\n    " + strings.ToUpper(sentinel) + ": 1\n",
		"an unknown top-level key":            sentinel + ": 1\n",
		"an unknown key under a section":      "postgres:\n  " + sentinel + ": x\n",
		"an unknown flat key":                 `"postgres.` + sentinel + `": x` + "\n",
		"an unknown key under a stray block":  "http:\n  " + sentinel + ": x\n",
		"an unknown key deep in a section":    "auth:\n  jwt:\n    " + sentinel + ": x\n",
		"a quoted key with a dot and a space": `"postgres.url ` + sentinel + `": x` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, overlayPath, err := loadWith(t, "", overlay)
			if err == nil {
				t.Fatalf("overlay %q was accepted", overlay)
			}
			if !strings.Contains(err.Error(), overlayPath) {
				t.Errorf("error %q does not name the overlay file", err)
			}
			noSentinel(t, err)
		})
	}
	t.Run("an unknown key still says where", func(t *testing.T) {
		_, _, _, err := loadWith(t, "", "postgres:\n  uri: postgres://x\n")
		if err == nil || !strings.Contains(err.Error(), "postgres") {
			t.Fatalf("error = %v, want it to point at the postgres section", err)
		}
	})
	t.Run("a known non-secret key is named", func(t *testing.T) {
		_, _, _, err := loadWith(t, "", yamlFor("http.addr", `":1"`))
		if err == nil || !strings.Contains(err.Error(), "http.addr") {
			t.Fatalf("error = %v, want it to name http.addr", err)
		}
	})
}

// The shared decode step names a key and nothing else: here the bad value arrives from env, after the file checks.
func TestSource_SharedDecodeErrorFromEnv(t *testing.T) {
	_, _, _, err := loadWith(t, "", "", "APP_HTTP_TIMEOUT=x-"+sentinel)
	if err == nil || !strings.Contains(err.Error(), "http.timeout") {
		t.Fatalf("error = %v, want it to name http.timeout", err)
	}
	noSentinel(t, err)
}

// The local-development edit the docs describe: no database = no postgres block at all. A bare `postgres:` is a null
// section, which the overlay refuses.
func TestExamples_NoDatabaseEdit(t *testing.T) {
	secrets, err := filepath.Abs(filepath.Join("..", "..", "..", "configs", "secrets.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(secrets)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	skip := false
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case line == "postgres:":
			skip = true
			continue
		case skip && strings.HasPrefix(line, "  "):
			continue
		}
		skip = false
		kept = append(kept, line)
	}
	cfg, _, _, err := loadWith(t, "", strings.Join(kept, "\n"))
	if err != nil {
		t.Fatalf("the example without its postgres block: %v", err)
	}
	if cfg.Postgres.URL != "" {
		t.Fatalf("postgres.url = %q, want none", cfg.Postgres.URL)
	}
	if _, _, _, err := loadWith(t, "", "postgres:\nredis:\n  url: redis://x\n"); err == nil {
		t.Fatal("a bare postgres: (a null section) was accepted")
	}
}

func secretValue(cfg *config.AppConfig, key string) string {
	switch key {
	case "postgres.url":
		return cfg.Postgres.URL
	case "redis.url":
		return cfg.Redis.URL
	case "auth.api_keys":
		return cfg.Auth.APIKeys
	case "auth.jwt.hs256_secret":
		return cfg.Auth.JWT.HS256Secret
	}

	return ""
}

// One secret key spelled twice (nested and flat, or in two cases) is refused whatever the two nodes hold, every time:
// the answer must not depend on the order a map happens to be walked in, and a later valid spelling must not hide an
// invalid earlier one.
func TestSource_SeveralSpellingsOfOneKey(t *testing.T) {
	for name, overlay := range map[string]string{
		"nested empty mapping, then flat scalar":                 "redis:\n  url: {}\n\"redis.url\": redis://unused\n",
		"nested mapping, then flat scalar":                       "redis:\n  url: {k: " + sentinel + "}\n\"redis.url\": redis://unused\n",
		"flat null, then nested scalar":                          "\"redis.url\": null\nredis:\n  url: redis://unused\n",
		"flat list, then nested scalar":                          "\"redis.url\": [" + sentinel + "]\nredis:\n  url: redis://unused\n",
		"a node below the key, then a scalar":                    "\"redis.url.x\": " + sentinel + "\nredis:\n  url: redis://unused\n",
		"two cases, mapping and scalar":                          "Redis:\n  URL: {}\nredis:\n  url: redis://unused\n",
		"two valid scalars":                                      "redis:\n  url: redis://one\n\"redis.url\": redis://two\n",
		"nested scalar and a differently cased flat scalar":      "redis:\n  url: redis://one\n\"REDIS.URL\": redis://two\n",
		"a flat key through a section that is also spelled":      "redis: {}\n\"redis.url\": redis://unused\n",
		"a section spelled twice, only one holding the key":      "Redis: {}\nredis:\n  url: redis://unused\n",
		"a section spelled twice, each holding a different leaf": "Auth:\n  api_keys: ops=0123456789abcdefAAAA\nauth:\n  jwt:\n    hs256_secret: 0123456789abcdef0123456789abcdef01\n",
		"a nested section spelled twice below the same parent":   "auth:\n  JWT:\n    hs256_secret: 0123456789abcdef0123456789abcdef01\n  jwt: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			for i := range 40 { // Go randomises map iteration: one run proves nothing
				for _, env := range [][]string{nil, {"APP_REDIS_URL=redis://env"}} {
					_, _, _, err := loadWith(t, "", overlay, env...)
					if err == nil {
						t.Fatalf("run %d (env=%v): overlay %q was accepted", i, env, overlay)
					}
					if !strings.Contains(err.Error(), "spelled more than once") && !strings.Contains(err.Error(), "redis.url") {
						t.Fatalf("run %d: error %q names neither redis.url nor a duplicate spelling", i, err)
					}
					noSentinel(t, err)
				}
			}
		})
	}
	t.Run("the same in the base file", func(t *testing.T) {
		for range 20 {
			if _, _, _, err := loadWith(t, "redis:\n  url: {}\n\"redis.url\": redis://unused\n", ""); err == nil {
				t.Fatal("base accepted")
			}
		}
	})
}

// The same input gives the same error every time: two spellings with different bad shapes must not make the message
// depend on which one the parser's map yields first.
func TestSource_ErrorIsStableAcrossRuns(t *testing.T) {
	overlay := "redis:\n  url: {}\n\"redis.url\": [" + sentinel + "]\n\"Redis.Url\": null\n"
	first := ""
	for i := range 60 {
		_, _, overlayPath, err := loadWith(t, "", overlay)
		if err == nil {
			t.Fatal("overlay accepted")
		}
		msg := strings.ReplaceAll(err.Error(), overlayPath, "<overlay>") // every run has its own temp dir
		if i == 0 {
			first = msg
		} else if msg != first {
			t.Fatalf("run %d: error differs from run 0:\n%q\n%q", i, msg, first)
		}
		noSentinel(t, err)
	}
}
