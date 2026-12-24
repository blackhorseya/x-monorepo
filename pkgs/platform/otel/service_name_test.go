package otel

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/blackhorseya/x-monorepo/pkgs/platform/config"
)

// The images run every app as /app, so with no configured name the executable name must not decide
// service.name: the build info's main package path does. Under go test that path ends in "otel.test".
func TestNew_UnsetServiceNameComesFromBuildInfo(t *testing.T) {
	argv0 := os.Args[0]
	os.Args[0] = "/app"
	t.Cleanup(func() { os.Args[0] = argv0 })

	tel, cleanup, err := New(config.OTel{}, config.Log{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if tel.ServiceName != "otel.test" {
		t.Errorf("Providers.ServiceName = %q, want %q", tel.ServiceName, "otel.test")
	}

	// target_info carries the resource, which is where the collector reads service.name from.
	rec := httptest.NewRecorder()
	tel.MetricsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/metrics", nil))
	var info string
	for line := range strings.Lines(rec.Body.String()) {
		if strings.HasPrefix(line, "target_info{") {
			info = strings.TrimSpace(line)
		}
	}
	if !strings.Contains(info, `service_name="otel.test"`) {
		t.Errorf(`target_info lacks service_name="otel.test": %s`, info)
	}
}

func TestResolveServiceName(t *testing.T) {
	const argv0 = "/usr/local/bin/app"
	for _, tc := range []struct {
		name       string
		configured string
		mainPath   string
		ok         bool
		want       string
	}{
		{"configured wins", "custom", "example.com/repo/apps/rpc", true, "custom"},
		{"rpc", "", "example.com/repo/apps/rpc", true, "rpc"},
		{"worker", "", "example.com/repo/apps/worker", true, "worker"},
		{"no build info", "", "example.com/repo/apps/rpc", false, "app"},
		{"empty path", "", "", true, "app"},
		{"built from a file list", "", "command-line-arguments", true, "app"},
		{"test binary", "", "example.com/repo/pkgs/otel.test", true, "otel.test"},
		{"test binary of a v2 directory", "", "example.com/repo/pkgs/foo/v2.test", true, "v2.test"},
		{"v2 suffix", "", "example.com/repo/apps/worker/v2", true, "worker"},
		{"v10 suffix", "", "example.com/repo/apps/worker/v10", true, "worker"},
		{"v1 is a directory, not a major version", "", "example.com/repo/apps/v1", true, "v1"},
		{"one element", "", "worker", true, "worker"},
		{"only a version", "", "v2", true, "app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveServiceName(tc.configured, tc.mainPath, tc.ok, argv0); got != tc.want {
				t.Errorf("resolveServiceName(%q, %q, %v) = %q, want %q", tc.configured, tc.mainPath, tc.ok, got, tc.want)
			}
		})
	}
}
