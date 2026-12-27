package collector

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/charlie-haley/omada_exporter/pkg/api"
	"github.com/charlie-haley/omada_exporter/pkg/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func TestFormatWifiMode(t *testing.T) {
	for mode, want := range map[int]string{
		5:  "802.11ac",
		6:  "802.11axa",
		7:  "802.11axg",
		8:  "802.11beg",
		9:  "802.11bea",
		99: "",
	} {
		if got := FormatWifiMode(mode); got != want {
			t.Errorf("FormatWifiMode(%d) = %q, want %q", mode, got, want)
		}
	}
}

// fakeController returns a server that acts like an Omada controller with
// the given clients.  replies are extra paths under the site, and their
// responses.
func fakeController(t *testing.T, clients string, replies ...[2]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	reply := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		})
	}
	reply("/api/info", `{"errorCode":0,"result":{"omadacId":"cid"}}`)
	reply("/cid/api/v2/loginStatus", `{"errorCode":0,"result":{"login":true}}`)
	reply("/cid/api/v2/users/current", `{"errorCode":0,"result":{"privilege":{"sites":[{"key":"site","name":"Test"}]}}}`)
	reply("/cid/api/v2/sites/site/clients", `{"errorCode":0,"result":{"data":[`+clients+`]}}`)
	for _, r := range replies {
		reply("/cid/api/v2/sites/site"+r[0], r[1])
	}
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// scrape returns the collector's metrics in Prometheus' text format.
func scrape(t *testing.T, c prometheus.Collector) string {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(c)
	recorder := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body)
	}
	return recorder.Body.String()
}

func TestClientModeAndBand(t *testing.T) {
	server := fakeController(t, `
		{"name":"old","wireless":true,"wifiMode":4,"radioId":0},
		{"name":"ax5","wireless":true,"wifiMode":6,"radioId":1},
		{"name":"ax5-2","wireless":true,"wifiMode":6,"radioId":2},
		{"name":"ax6","wireless":true,"wifiMode":6,"radioId":3},
		{"name":"be24","wireless":true,"wifiMode":8,"radioId":0},
		{"name":"be6","wireless":true,"wifiMode":9,"radioId":3,"uptime":4135},
		{"name":"noradio","wireless":true,"wifiMode":6},
		{"name":"wired","wireless":false,"port":5}`)
	client, err := api.Configure(&config.Config{Host: server.URL, Site: "Test", Timeout: 5})
	if err != nil {
		t.Fatal(err)
	}
	metrics := scrape(t, NewClientCollector(client))

	// Labels are in alphabetical order.
	for _, tc := range []struct{ metric, client, band, mode string }{
		{"omada_client_rssi_dbm", "old", "2.4GHz", "802.11ng"},
		{"omada_client_rssi_dbm", "ax5", "5GHz", "802.11axa"},
		{"omada_client_rssi_dbm", "ax5-2", "5GHz", "802.11axa"},
		{"omada_client_rssi_dbm", "ax6", "6GHz", "802.11axa"},
		{"omada_client_rssi_dbm", "be24", "2.4GHz", "802.11beg"},
		{"omada_client_rssi_dbm", "be6", "6GHz", "802.11bea"},
		{"omada_client_rssi_dbm", "noradio", "", "802.11axa"},
		{"omada_client_uptime_seconds", "be6", "6GHz", "802.11bea"},
		{"omada_client_download_activity_bytes", "be6", "6GHz", "802.11bea"},
		{"omada_client_download_activity_bytes", "wired", "", ""},
	} {
		found := false
		for _, line := range strings.Split(metrics, "\n") {
			if strings.HasPrefix(line, tc.metric+"{") &&
				strings.Contains(line, fmt.Sprintf(`client=%q`, tc.client)) &&
				strings.Contains(line, fmt.Sprintf(`band=%q`, tc.band)) &&
				strings.Contains(line, fmt.Sprintf(`wifi_mode=%q`, tc.mode)) {
				found = true
			}
		}
		if !found {
			t.Errorf("no %s for client %q with band %q and mode %q", tc.metric, tc.client, tc.band, tc.mode)
		}
	}

	if want := "} 4135\n"; !strings.Contains(metrics, want) {
		t.Errorf("no client uptime of 4135 seconds")
	}
}
