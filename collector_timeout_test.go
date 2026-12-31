// Copyright 2026, Simon J Mudd <sjmudd@pobox.com>
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

var endpoints = []string{"/servers", "/services", "/maxscale", "/maxscale/threads", "/monitors"}

func gaugeValue(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatalf("reading gauge: %v", err)
	}
	return m.GetGauge().GetValue()
}

// slowMaxScale answers no request until the client goes away or maxWait passes.
func slowMaxScale(maxWait time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(maxWait):
		}
	}))
}

func TestCollectStopsAtTimeoutWhenMaxScaleIsSlow(t *testing.T) {
	server := slowMaxScale(10 * time.Second)
	defer server.Close()

	exporter, err := NewExporter(server.URL, "admin", "mariadb", "", false, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("NewExporter: %v", err)
	}

	ch := make(chan prometheus.Metric, 100)
	start := time.Now()
	exporter.Collect(ch)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Fatalf("Collect took %v, want it to stop near the 200ms timeout", elapsed)
	}
	if v := gaugeValue(t, exporter.up); v != 0 {
		t.Fatalf("up = %v, want 0 after timeout", v)
	}
	if d := gaugeValue(t, exporter.scrapeDuration); d < 0.2 || d > 2 {
		t.Fatalf("scrape duration = %vs, want about the 0.2s timeout", d)
	}
	for _, e := range endpoints {
		if v := gaugeValue(t, exporter.collectorSuccess.WithLabelValues(e)); v != 0 {
			t.Fatalf("collector success for %s = %v, want 0", e, v)
		}
	}
}

func TestCollectRecordsTimingWhenMaxScaleAnswers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()

	exporter, err := NewExporter(server.URL, "admin", "mariadb", "", false, time.Second)
	if err != nil {
		t.Fatalf("NewExporter: %v", err)
	}
	exporter.Collect(make(chan prometheus.Metric, 100))

	if v := gaugeValue(t, exporter.up); v != 1 {
		t.Fatalf("up = %v, want 1", v)
	}
	if d := gaugeValue(t, exporter.scrapeDuration); d <= 0 || d > 1 {
		t.Fatalf("scrape duration = %vs, want between 0 and 1s", d)
	}
	for _, e := range endpoints {
		if v := gaugeValue(t, exporter.collectorSuccess.WithLabelValues(e)); v != 1 {
			t.Fatalf("collector success for %s = %v, want 1", e, v)
		}
		if d := gaugeValue(t, exporter.collectorDuration.WithLabelValues(e)); d <= 0 {
			t.Fatalf("collector duration for %s = %vs, want > 0", e, d)
		}
	}
}

// blockingCollector holds Collect until release is closed.
type blockingCollector struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingCollector) Describe(ch chan<- *prometheus.Desc) {}

func (b *blockingCollector) Collect(ch chan<- prometheus.Metric) {
	close(b.entered)
	<-b.release
}

func TestMetricsHandlerRejectsConcurrentScrape(t *testing.T) {
	reg := prometheus.NewRegistry()
	collector := &blockingCollector{entered: make(chan struct{}), release: make(chan struct{})}
	reg.MustRegister(collector)

	server := httptest.NewServer(newMetricsHandler(reg, reg))
	defer server.Close()
	// Runs before server.Close: a failure must not leave the first scrape blocked.
	defer func() {
		select {
		case <-collector.release:
		default:
			close(collector.release)
		}
	}()

	first := make(chan int, 1)
	go func() {
		resp, err := http.Get(server.URL)
		if err != nil {
			first <- 0
			return
		}
		resp.Body.Close()
		first <- resp.StatusCode
	}()
	<-collector.entered

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatalf("second scrape: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second scrape status = %d, want %d while the first is in progress", resp.StatusCode, http.StatusServiceUnavailable)
	}

	close(collector.release)
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first scrape status = %d, want %d", code, http.StatusOK)
	}
}

func TestTimeoutSecondsFromEnvironment(t *testing.T) {
	t.Setenv("MAXSCALE_TIMEOUT_SECONDS", "3")
	setConfigFromEnvironmentVars()
	if maxScaleTimeout != 3*time.Second {
		t.Fatalf("maxScaleTimeout = %v, want 3s", maxScaleTimeout)
	}

	t.Setenv("MAXSCALE_TIMEOUT_SECONDS", "2.5")
	setConfigFromEnvironmentVars()
	if maxScaleTimeout != 2500*time.Millisecond {
		t.Fatalf("maxScaleTimeout = %v, want 2.5s", maxScaleTimeout)
	}

	t.Setenv("MAXSCALE_TIMEOUT_SECONDS", "") // GetEnvVar treats empty as unset
	setConfigFromEnvironmentVars()
	if maxScaleTimeout != defaultMaxScaleTimeout {
		t.Fatalf("maxScaleTimeout = %v, want default %v when unset", maxScaleTimeout, defaultMaxScaleTimeout)
	}
}

func TestTimeoutSecondsFromConfigFile(t *testing.T) {
	setConfigFromEnvironmentVars()
	parseConfigFile([]byte("timeout_seconds: 7\n"))
	if maxScaleTimeout != 7*time.Second {
		t.Fatalf("maxScaleTimeout = %v, want 7s", maxScaleTimeout)
	}

	parseConfigFile([]byte("timeout_seconds: 0.5\n"))
	if maxScaleTimeout != 500*time.Millisecond {
		t.Fatalf("maxScaleTimeout = %v, want 0.5s", maxScaleTimeout)
	}
}

// An invalid timeout is an error: the exporter exits at startup rather than using a default.
func TestInvalidTimeoutSecondsIsAnError(t *testing.T) {
	for _, value := range []string{"not-a-number", "NaN", "0", "-5"} {
		if d, err := parseTimeoutSeconds(value); err == nil {
			t.Fatalf("parseTimeoutSeconds(%q) = %v, want an error", value, d)
		}
	}
}
