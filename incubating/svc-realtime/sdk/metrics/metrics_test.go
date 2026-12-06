package metrics_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"platfarm/sdk/go/metrics"
)

func Test_Middleware_exposes_service_label_on_counter(t *testing.T) {
	// Given
	const service = "svc-demo"
	mux := http.NewServeMux()
	mux.Handle("/ping", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	mux.Handle("/metrics", metrics.Handler())
	srv := httptest.NewServer(metrics.Middleware(service, mux))
	t.Cleanup(srv.Close)

	// When
	for range 2 {
		resp, err := http.Get(srv.URL + "/ping")
		if err != nil {
			t.Fatalf("ping: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("ping status = %d", resp.StatusCode)
		}
	}
	metricsResp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	body, err := io.ReadAll(metricsResp.Body)
	_ = metricsResp.Body.Close()
	if err != nil {
		t.Fatalf("read metrics: %v", err)
	}
	text := string(body)

	// Then
	if !strings.Contains(text, `http_requests_total{code="200",method="GET",service="svc-demo"}`) &&
		!strings.Contains(text, `service="svc-demo"`) {
		t.Fatalf("metrics text missing service label; got:\n%s", text)
	}
	if !strings.Contains(text, "http_requests_total") {
		t.Fatalf("metrics text missing http_requests_total; got:\n%s", text)
	}
}

type hijackFlushRecorder struct {
	*httptest.ResponseRecorder
	flushed  bool
	hijacked bool
}

func (h *hijackFlushRecorder) Flush() {
	h.flushed = true
	h.ResponseRecorder.Flush()
}

func (h *hijackFlushRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, bufio.NewReadWriter(bufio.NewReader(c1), bufio.NewWriter(c1)), nil
}

func Test_Middleware_preserves_Hijacker_Flusher_Unwrap(t *testing.T) {
	rec := &hijackFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
	var gotUnwrap http.ResponseWriter
	h := metrics.Middleware("svc-ws", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			gotUnwrap = u.Unwrap()
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack err: %v", err)
			}
			if conn != nil {
				_ = conn.Close()
			}
		} else {
			t.Errorf("wrapped ResponseWriter does not implement http.Hijacker")
		}
	}))
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ws", nil))
	if gotUnwrap != rec {
		t.Fatalf("Unwrap did not return underlying ResponseWriter")
	}
	if !rec.flushed {
		t.Fatalf("Flush was not forwarded")
	}
	if !rec.hijacked {
		t.Fatalf("Hijack was not forwarded")
	}
}
