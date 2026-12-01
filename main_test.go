package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	switchbot "github.com/nasa9084/go-switchbot/v5"
	"github.com/prometheus/client_golang/prometheus"
)

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"Nordfenster":        "nordfenster",
		"Büro Nord":          "buero-nord",
		"  Küche / Süd  ":    "kueche-sued",
		"Schlafzimmer 2":     "schlafzimmer-2",
		"Außen (Balkon)":     "aussen-balkon",
		"Hub 2 — Wohnzimmer": "hub-2-wohnzimmer",
	}
	for in, want := range cases {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeAPI serves a SwitchBot API with the given device list (JSON) and
// statuses. Devices without a status entry answer with HTTP 500.
func fakeAPI(t *testing.T, deviceList string, statuses map[string]string) *switchbot.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.1/devices", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"statusCode":100,"message":"success","body":{"deviceList":%s,"infraredRemoteList":[]}}`, deviceList)
	})
	mux.HandleFunc("/v1.1/devices/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		status, ok := statuses[r.PathValue("id")]
		if !ok {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"statusCode":100,"message":"success","body":%s}`, status)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return switchbot.New("token", "secret", switchbot.WithEndpoint(srv.URL))
}

func TestDiscoverSkipsUnsupportedDevices(t *testing.T) {
	sc := fakeAPI(t, `[
		{"deviceId":"B1","deviceName":"Bot","deviceType":"Bot"},
		{"deviceId":"M1","deviceName":"Büro Nord","deviceType":"MeterPlus"}
	]`, nil)

	rec := httptest.NewRecorder()
	(&Handler{switchbotClient: sc}).Discover(rec, httptest.NewRequest(http.MethodGet, "/discover", nil))

	var got []StaticConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding %s: %v", rec.Body, err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d target groups, want 1 (no empty entries for unsupported devices): %s", len(got), rec.Body)
	}
	if got[0].Targets[0] != "M1" || got[0].Labels["device_slug"] != "buero-nord" {
		t.Errorf("unexpected target group: %+v", got[0])
	}
}

func TestMetricsSkipsFailingDevice(t *testing.T) {
	sc := fakeAPI(t, `[
		{"deviceId":"BAD","deviceName":"Broken","deviceType":"Meter"},
		{"deviceId":"M1","deviceName":"Nord","deviceType":"Meter"}
	]`, map[string]string{
		"M1": `{"deviceId":"M1","deviceType":"Meter","temperature":21.5,"humidity":40}`,
	})

	rec := httptest.NewRecorder()
	(&Handler{switchbotClient: sc}).Metrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if want := `switchbot_meter_temperature{device_id="M1"} 21.5`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("missing %s after a failing device in\n%s", want, rec.Body)
	}
}

func TestReloadDevicesDropsRemovedDevices(t *testing.T) {
	if err := reloadDevices(fakeAPI(t, `[
		{"deviceId":"A","deviceName":"Old Name","deviceType":"Meter"},
		{"deviceId":"B","deviceName":"Gone","deviceType":"Meter"}
	]`, nil)); err != nil {
		t.Fatal(err)
	}
	if err := reloadDevices(fakeAPI(t, `[
		{"deviceId":"A","deviceName":"New Name","deviceType":"Meter"}
	]`, nil)); err != nil {
		t.Fatal(err)
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(deviceLabels)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range families {
		for _, m := range f.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			got = append(got, strings.Join(labels, ","))
		}
	}
	want := []string{"device_id=A,device_name=New Name,device_slug=new-name"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("device labels = %q, want %q", got, want)
	}
}
