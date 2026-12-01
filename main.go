package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	switchbot "github.com/nasa9084/go-switchbot/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	listenAddress = flag.String("web.listen-address", ":8080", "The address to listen on for HTTP requests")
	openToken     = flag.String("switchbot.open-token", "", "The open token for switchbot-api")
	secretKey     = flag.String("switchbot.secret-key", "", "The secret key for switchbot-api")
)

// deviceLabels is global cache gauge which stores device id and device name as its label.
var deviceLabels = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "switchbot",
	Name:      "device",
}, []string{"device_id", "device_name", "device_slug"})

// StaticConfig is the type expected by the Prometheus HTTP service discovery.
type StaticConfig struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

type Handler struct {
	switchbotClient *switchbot.Client
}

func main() {
	flag.Parse()
	if err := run(); err != nil {
		log.Printf("error: %v", err)
		os.Exit(1)
	}
}

func run() error {
	openTokenFromEnv := os.Getenv("SWITCHBOT_OPENTOKEN")
	if openTokenFromEnv != "" {
		*openToken = openTokenFromEnv
	}

	if *openToken == "" {
		return errors.New("-switchbot.open-token is required")
	}

	secretKeyFromEnv := os.Getenv("SWITCHBOT_SECRETKEY")
	if secretKeyFromEnv != "" {
		*secretKey = secretKeyFromEnv
	}

	if *secretKey == "" {
		return errors.New("-switchbot.secret-key is required")
	}

	sc := switchbot.New(*openToken, *secretKey)

	if err := reloadDevices(sc); err != nil {
		return err
	}

	hup := make(chan os.Signal, 1)
	reloadCh := make(chan chan error)
	signal.Notify(hup, syscall.SIGHUP)

	go func() {
		// reload
		for {
			select {
			case <-hup:
				if err := reloadDevices(sc); err != nil {
					log.Printf("error reloading devices: %v", err)
				}
				log.Print("reloaded devices")
			case errCh := <-reloadCh:
				if err := reloadDevices(sc); err != nil {
					log.Printf("error reloading devices: %v", err)
					errCh <- err
				} else {
					errCh <- nil
				}
				log.Print("reloaded devices")
			}
		}
	}()

	h := &Handler{switchbotClient: sc}

	http.HandleFunc("/discover", h.Discover)

	http.HandleFunc("/-/reload", func(w http.ResponseWriter, r *http.Request) {
		if expectMethod := http.MethodPost; r.Method != expectMethod {
			w.WriteHeader(http.StatusMethodNotAllowed)
			if _, err := fmt.Fprintf(w, "This endpoint requires a %s request.\n", expectMethod); err != nil {
				log.Printf("writing method-not-allowed response: %v", err)
			}
			return
		}

		rc := make(chan error)
		reloadCh <- rc
		if err := <-rc; err != nil {
			http.Error(w, fmt.Sprintf("failed to reload config: %s", err), http.StatusInternalServerError)
		}
	})

	http.HandleFunc("/metrics", h.Metrics)

	srv := &http.Server{Addr: *listenAddress}
	srvc := make(chan error)
	term := make(chan os.Signal, 1)
	signal.Notify(term, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("listen on %s", *listenAddress)

		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvc <- err
		}
	}()

	for {
		select {
		case <-term:
			log.Print("received terminate signal")
			return nil
		case err := <-srvc:
			return err
		}
	}
}

func reloadDevices(sc *switchbot.Client) error {
	log.Print("reload device list")
	devices, infrared, err := sc.Device().List(context.Background())
	if err != nil {
		return fmt.Errorf("getting device list: %w", err)
	}
	log.Print("got device list")

	// drop devices that were removed or renamed since the last reload
	deviceLabels.Reset()
	for _, device := range devices {
		deviceLabels.WithLabelValues(device.ID, device.Name, slugify(device.Name)).Set(0)
	}
	for _, device := range infrared {
		deviceLabels.WithLabelValues(device.ID, device.Name, slugify(device.Name)).Set(0)
	}

	return nil
}

var transliterator = strings.NewReplacer(
	"ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss",
	"à", "a", "á", "a", "â", "a",
	"è", "e", "é", "e", "ê", "e", "ë", "e",
	"ì", "i", "í", "i", "î", "i", "ï", "i",
	"ò", "o", "ó", "o", "ô", "o",
	"ù", "u", "ú", "u", "û", "u",
	"ç", "c", "ñ", "n",
)

// slugify turns a device name into a URL-safe label value,
// e.g. "Büro Nord" -> "buero-nord".
func slugify(name string) string {
	s := transliterator.Replace(strings.ToLower(name))

	var b strings.Builder
	dash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}

	return strings.TrimSuffix(b.String(), "-")
}

func (h *Handler) Discover(w http.ResponseWriter, r *http.Request) {
	log.Printf("discovering devices...")
	devices, _, err := h.switchbotClient.Device().List(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to discover devices: %s", err), http.StatusInternalServerError)
		return
	}
	log.Printf("discovered device count: %d", len(devices))

	supportedDeviceTypes := map[switchbot.PhysicalDeviceType]struct{}{
		switchbot.Hub2:          {},
		switchbot.Hub3:          {},
		switchbot.Humidifier:    {},
		switchbot.Meter:         {},
		switchbot.MeterPlus:     {},
		switchbot.MeterPro:      {},
		switchbot.MeterProCO2:   {},
		switchbot.PlugMiniJP:    {},
		switchbot.WoIOSensor:    {}, // outdoor sensor
		switchbot.ContactSensor: {},
	}

	data := make([]StaticConfig, 0, len(devices))

	for _, device := range devices {
		_, deviceTypeIsSupported := supportedDeviceTypes[device.Type]
		if !deviceTypeIsSupported {
			log.Printf("ignoring device %s with unsupported type: %s", device.ID, device.Type)
			continue
		}

		log.Printf("discovered device %s of type %s", device.ID, device.Type)
		staticConfig := StaticConfig{}
		staticConfig.Targets = make([]string, 1)
		staticConfig.Labels = make(map[string]string)

		staticConfig.Targets[0] = device.ID
		staticConfig.Labels["device_id"] = device.ID
		staticConfig.Labels["device_name"] = device.Name
		staticConfig.Labels["device_slug"] = slugify(device.Name)
		staticConfig.Labels["device_type"] = string(device.Type)

		data = append(data, staticConfig)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("encoding discover response: %v", err)
	}
}

func brightnessStateToFloat64(s switchbot.BrightnessState) float64 {
	brightness, _ := s.AmbientBrightness()
	switch brightness {
	case switchbot.AmbientBrightnessDim:
		return 0
	case switchbot.AmbientBrightnessBright:
		return 1
	default:
		return math.NaN() // unknown/unexpected value
	}
}

func openStateToFloat64(s switchbot.OpenState) float64 {
	switch s {
	case switchbot.ContactClose:
		return 0
	case switchbot.ContactOpen:
		return 1
	case switchbot.ContactTimeoutNotClose:
		return 2
	default:
		return math.NaN() // unknown/unexpected value
	}
}

func (h *Handler) Metrics(w http.ResponseWriter, r *http.Request) {
	log.Print("called /metrics")

	registry := prometheus.NewRegistry()
	var targets []string

	if target := r.FormValue("target"); target != "" {
		targets = []string{target}

		log.Printf("target parameter is given: %s", target)
	} else {
		log.Print("target parameter is not given")
		devices, _, err := h.switchbotClient.Device().List(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		for _, device := range devices {
			targets = append(targets, device.ID)
		}
	}

	registry.MustRegister(deviceLabels) // register global device labels cache

	meterHumidity := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "meter",
		Name:      "humidity",
	}, []string{"device_id"})

	meterTemperature := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "meter",
		Name:      "temperature",
	}, []string{"device_id"})

	meterCO2 := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "meter",
		Name:      "CO2",
	}, []string{"device_id"})

	contactOpen := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "contactsensor",
		Name:      "open",
	}, []string{"device_id"})

	contactBrightness := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "contactsensor",
		Name:      "brightness",
	}, []string{"device_id"})

	plugWeight := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "plug",
		Name:      "weight",
	}, []string{"device_id"})

	plugVoltage := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "plug",
		Name:      "voltage",
	}, []string{"device_id"})

	plugElectricCurrent := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "switchbot",
		Subsystem: "plug",
		Name:      "electricCurrent",
	}, []string{"device_id"})

	registry.MustRegister(meterHumidity, meterTemperature, meterCO2)
	registry.MustRegister(contactOpen, contactBrightness)
	registry.MustRegister(plugWeight, plugVoltage, plugElectricCurrent)

	log.Printf("will try to retrieve metrics for %d devices", len(targets))

	for _, target := range targets {
		log.Printf("getting device status: %s", target)
		status, err := h.switchbotClient.Device().Status(r.Context(), target)
		if err != nil {
			log.Printf("getting device status of %s: %v", target, err)
			continue
		}
		log.Printf("got device status: %s", target)

		switch status.Type {
		case switchbot.Meter, switchbot.MeterPlus, switchbot.MeterPro, switchbot.Hub2, switchbot.Hub3, switchbot.WoIOSensor, switchbot.Humidifier:
			log.Printf("device is a meter-ish device")

			meterHumidity.WithLabelValues(status.ID).Set(float64(status.Humidity))
			meterTemperature.WithLabelValues(status.ID).Set(status.Temperature)

		case switchbot.MeterProCO2:
			log.Print("device is a CO2 meter")

			meterCO2.WithLabelValues(status.ID).Set(float64(status.CO2))
			meterHumidity.WithLabelValues(status.ID).Set(float64(status.Humidity))
			meterTemperature.WithLabelValues(status.ID).Set(status.Temperature)

		case switchbot.ContactSensor:
			log.Printf("device is a contact sensor")

			contactOpen.WithLabelValues(status.ID).Set(openStateToFloat64(status.OpenState))
			contactBrightness.WithLabelValues(status.ID).Set(brightnessStateToFloat64(status.Brightness))

		case switchbot.PlugMiniJP, switchbot.PlugMiniUS, switchbot.PlugMiniEU:
			log.Print("device is a plug mini")

			plugWeight.WithLabelValues(status.ID).Set(status.Weight)
			plugVoltage.WithLabelValues(status.ID).Set(status.Voltage)
			plugElectricCurrent.WithLabelValues(status.ID).Set(status.ElectricCurrent)

		default:
			log.Printf("unrecognized device type: %s", status.Type)
		}
	}

	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(w, r)
}
