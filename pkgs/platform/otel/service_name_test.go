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
