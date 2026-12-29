package logx

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func rendered(m *Metrics) string {
	var out bytes.Buffer
	m.Render(&out)
	return out.String()
}

func answer(status int, wait time.Duration) func(r *gin.Engine) {
	return func(r *gin.Engine) {
		h := func(c *gin.Context) { time.Sleep(wait); c.Status(status) }
		r.GET("/q/:id", h)
		r.GET("/healthz", h)
	}
}

func TestMiddlewareWith_QuietRoutesAndSlowRequests(t *testing.T) {
	const wait, short = 5 * time.Millisecond, time.Millisecond
	for name, tc := range map[string]struct {
		path   string
		quiet  []string
		slow   time.Duration
		status int
		level  string // "" when no line is expected
		marked bool
	}{
		"quiet success":          {"/q/1", []string{"/q/:id"}, 0, 200, "", false},
		"quiet redirect":         {"/q/1", []string{"/q/:id"}, 0, 302, "", false},
		"quiet client error":     {"/q/1", []string{"/q/:id"}, 0, 400, "WARN", false},
		"quiet server error":     {"/q/1", []string{"/q/:id"}, 0, 500, "ERROR", false},
		"a path is no pattern":   {"/q/1", []string{"/q/1"}, 0, 200, "INFO", false},
		"healthz not listed":     {"/healthz", []string{"/q/:id"}, 0, 200, "", false},
		"slow":                   {"/q/1", nil, short, 200, "WARN", true},
		"slow on a quiet route":  {"/q/1", []string{"/q/:id"}, short, 200, "WARN", true},
		"slow healthz":           {"/healthz", nil, short, 200, "WARN", true},
		"slow server error":      {"/q/1", nil, short, 500, "ERROR", true},
		"under the limit":        {"/q/1", nil, time.Hour, 200, "INFO", false},
		"quiet, under the limit": {"/q/1", []string{"/q/:id"}, time.Hour, 200, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			m := NewMetrics("")
			_, lines := capturedWith(t, MiddlewareOptions{Quiet: tc.quiet, SlowRequest: tc.slow, Metrics: m},
				answer(tc.status, wait), httptest.NewRequest(http.MethodGet, tc.path, nil))
			assert.Contains(t, rendered(m), "request_duration_seconds_count{", "always counted")
			if tc.level == "" {
				assert.Empty(t, lines)
				return
			}
			require.Len(t, lines, 1)
			assert.Equal(t, tc.level, lines[0]["level"])
			if tc.marked {
				assert.Equal(t, true, lines[0]["slow"])
			} else {
				assert.NotContains(t, lines[0], "slow")
			}
		})
	}
}

const (
	traceID  = "4bf92f3577b34da6a3ce929d0e0e4736"
	parentID = "00f067aa0ba902b7"
	validTP  = "00-" + traceID + "-" + parentID + "-01"
)

func TestParseTraceparent(t *testing.T) {
	for _, h := range []string{
		validTP,
		"00-" + traceID + "-" + parentID + "-ff",
		"cc-" + traceID + "-" + parentID + "-01",
		"cc-" + traceID + "-" + parentID + "-01-what-comes-later",
	} {
		tr, p, ok := parseTraceparent([]string{h})
		assert.True(t, ok, h)
		assert.Equal(t, traceID, tr)
		assert.Equal(t, parentID, p)
	}
	for _, h := range []string{
		"",
		"garbage",
		validTP[:len(validTP)-1],
		validTP + "-extra",
		validTP + "0",
		"cc" + validTP[2:] + ".extra",
		"ff" + validTP[2:],
		"0G" + validTP[2:],
		strings.ToUpper(validTP),
		strings.Replace(validTP, "-", "_", 1),
		"00-" + strings.Repeat("0", 32) + "-" + parentID + "-01",
		"00-" + traceID + "-" + strings.Repeat("0", 16) + "-01",
		"00-" + traceID + "-" + parentID + "-0x",
		"00-" + traceID[:31] + "g-" + parentID + "-01",
	} {
		_, _, ok := parseTraceparent([]string{h})
		assert.False(t, ok, h)
	}
	_, _, ok := parseTraceparent(nil)
	assert.False(t, ok)
	_, _, ok = parseTraceparent([]string{validTP, validTP})
	assert.False(t, ok, "more than one header")
}

func TestMiddlewareWith_TraceparentIsOnEveryLineOfTheRequest(t *testing.T) {
	run := func(on bool, header string) []map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("traceparent", header)
		rec, lines := capturedWith(t, MiddlewareOptions{Traceparent: on, Metrics: NewMetrics("")}, func(r *gin.Engine) {
			r.GET("/x", func(c *gin.Context) {
				Annotate(c, "tenant", "alpha")
				From(c.Request.Context()).Info("handler line")
				Gorm{}.Trace(c.Request.Context(), time.Now(), func() (string, int64) { return "select 1", 0 }, errors.New("down"))
				c.Status(204)
			})
		}, req)
		assert.Equal(t, 204, rec.Code)
		require.Len(t, lines, 3)
		return lines
	}
	for _, l := range run(true, validTP) {
		assert.Equal(t, traceID, l["trace_id"], l["msg"])
		assert.Equal(t, parentID, l["parent_span_id"], l["msg"])
	}
	for _, lines := range [][]map[string]any{run(false, validTP), run(true, "garbage")} {
		for _, l := range lines {
			assert.NotContains(t, l, "trace_id")
			assert.NotContains(t, l, "parent_span_id")
		}
	}
}

func TestMiddlewareWith_FeedsItsOwnMetricsAndCountsRequestsInFlight(t *testing.T) {
	m := NewMetrics("own_")
	var during, defaultDuring string
	capturedWith(t, MiddlewareOptions{Metrics: m}, func(r *gin.Engine) {
		r.GET("/only-own", func(c *gin.Context) {
			during, defaultDuring = rendered(m), rendered(DefaultMetrics)
			panic("the gauge must still go down")
		})
	}, httptest.NewRequest(http.MethodGet, "/only-own", nil))

	assert.Contains(t, during, "# TYPE own_requests_in_flight gauge\nown_requests_in_flight 1\n")
	assert.Contains(t, defaultDuring, "\nrequests_in_flight 0\n")
	assert.Contains(t, rendered(m), "\nown_requests_in_flight 0\n")
	assert.Contains(t, rendered(m), `own_request_errors_total{method="GET",route="/only-own"} 1`)
	assert.NotContains(t, rendered(DefaultMetrics), "/only-own")
}

func TestMiddleware_CountsInFlightInDefaultMetrics(t *testing.T) {
	var during string
	captured(t, func(r *gin.Engine) {
		r.GET("/x", func(c *gin.Context) { during = rendered(DefaultMetrics) })
	}, httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.Contains(t, during, "\nrequests_in_flight 1\n")
	assert.Contains(t, rendered(DefaultMetrics), "\nrequests_in_flight 0\n")
}

func TestMetricsHandler_OfOneMetricsServesOnlyThatBehindTheToken(t *testing.T) {
	prev := MetricSources
	t.Cleanup(func() { MetricSources = prev })
	MetricSources = []func(io.Writer){func(w io.Writer) { _, _ = io.WriteString(w, "extra_source 1\n") }}
	m := NewMetrics("own_")
	m.Observe("GET", "/mine", 200, time.Millisecond, 0, 0)
	get := func(h gin.HandlerFunc, header string) *httptest.ResponseRecorder {
		r := gin.New()
		r.GET("/m", h)
		req := httptest.NewRequest(http.MethodGet, "/m", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	assert.Equal(t, 404, get(m.Handler(""), "Bearer ").Code)
	assert.Equal(t, 404, get(m.Handler("s"), "").Code)
	assert.Equal(t, 404, get(m.Handler("s"), "Bearer x").Code)
	rec := get(m.Handler("s"), "Bearer s")
	assert.Equal(t, 200, rec.Code)
	assert.Equal(t, "text/plain; version=0.0.4", rec.Header().Get("Content-Type"))
	assert.Equal(t, rendered(m), rec.Body.String())
	assert.Contains(t, get(MetricsHandler("s"), "Bearer s").Body.String(), "extra_source 1")
}
