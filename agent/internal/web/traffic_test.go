package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"sharebridge/agent/internal/config"
	"sharebridge/agent/internal/traffic"
)

func (m *mockDaemonV1) Traffic() traffic.Snapshot         { return traffic.Snapshot{} }
func (m *mockDaemonMiddleware) Traffic() traffic.Snapshot { return traffic.Snapshot{} }

type trafficDaemon struct {
	mockDaemonMiddleware
	snapshot traffic.Snapshot
}

func (d *trafficDaemon) Traffic() traffic.Snapshot { return d.snapshot }

func TestTrafficWidget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot traffic.Snapshot
		want     []string
	}{
		{"idle", traffic.Snapshot{}, []string{"<dd>—</dd>", "<dd>Idle</dd>", "<dd>0 B</dd>"}},
		{"after upload", traffic.Snapshot{AverageBytesPerSecond: 2_000_000}, []string{"<dd>16.0 Mbps</dd>", "<dd>Idle</dd>"}},
		{"sending", traffic.Snapshot{
			BytesPerSecond: 6_025_000,
			Last30Days:     traffic.Totals{Direct: 12_400_000_000, Relay: 999_960},
		}, []string{"<dd>48.2 Mbps</dd>", "<dd>12.4 GB</dd>", "<dd>1.0 MB</dd>"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &WebServer{
				daemon:   &trafficDaemon{mockDaemonMiddleware{cfg: &config.Config{}}, tc.snapshot},
				staticFS: http.Dir("."),
			}
			mux := http.NewServeMux()
			ws.registerRoutes(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/traffic-widget", nil))

			require.Equal(t, http.StatusOK, rec.Code)
			for _, want := range tc.want {
				require.Contains(t, rec.Body.String(), want)
			}
		})
	}
}
