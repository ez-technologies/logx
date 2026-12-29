package logx

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ok204(c *gin.Context) { c.Status(http.StatusNoContent) }

func TestMiddlewareWith_QuietRouteWritesNoLineOnSuccessButIsCounted(t *testing.T) {
	m := NewMetrics("")
	opts := MiddlewareOptions{Quiet: []string{"/poll"}, Metrics: m}
	_, lines := capturedWith(t, opts, func(r *gin.Engine) {
		r.GET("/poll", ok204)
		r.GET("/other", ok204)
	}, httptest.NewRequest(http.MethodGet, "/poll", nil))
	assert.Empty(t, lines)

	var out bytes.Buffer
	m.Render(&out)
	assert.Contains(t, out.String(), `request_duration_seconds_count{method="GET",route="/poll"} 1`)

	_, lines = capturedWith(t, opts, func(r *gin.Engine) { r.GET("/other", ok204) },
		httptest.NewRequest(http.MethodGet, "/other", nil))
	assert.Len(t, lines, 1, "a route not listed is logged as before")
}

func TestMiddlewareWith_QuietRouteStillLogsFailures(t *testing.T) {
	_, lines := capturedWith(t, MiddlewareOptions{Quiet: []string{"/poll"}}, func(r *gin.Engine) {
		r.GET("/poll", func(c *gin.Context) { c.JSON(404, gin.H{"error": "gone"}) })
	}, httptest.NewRequest(http.MethodGet, "/poll", nil))
	require.Len(t, lines, 1)
	assert.Equal(t, "WARN", lines[0]["level"])
	assert.Equal(t, "gone", lines[0]["error"])
}

func TestMiddlewareWith_HealthzStaysQuietWhetherOrNotListed(t *testing.T) {
	register := func(r *gin.Engine) { r.GET("/healthz", ok204) }
	for _, opts := range []MiddlewareOptions{{}, {Quiet: []string{"/healthz"}}} {
		_, lines := capturedWith(t, opts, register, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		assert.Empty(t, lines)
	}
}

func TestMiddlewareWith_SlowRequestIsMarkedWarnAndLoggedEvenOnAQuietRoute(t *testing.T) {
	opts := MiddlewareOptions{Quiet: []string{"/poll"}, SlowRequest: 10 * time.Millisecond}
	_, lines := capturedWith(t, opts, func(r *gin.Engine) {
		r.GET("/poll", func(c *gin.Context) { time.Sleep(30 * time.Millisecond); c.Status(http.StatusNoContent) })
	}, httptest.NewRequest(http.MethodGet, "/poll", nil))
	require.Len(t, lines, 1)
	assert.Equal(t, true, lines[0]["slow"])
	assert.Equal(t, "WARN", lines[0]["level"])
}

func TestMiddlewareWith_SlowRequestOnHealthzIsLogged(t *testing.T) {
	opts := MiddlewareOptions{SlowRequest: 10 * time.Millisecond}
	_, lines := capturedWith(t, opts, func(r *gin.Engine) {
		r.GET("/healthz", func(c *gin.Context) { time.Sleep(30 * time.Millisecond); c.Status(http.StatusOK) })
	}, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Len(t, lines, 1)
	assert.Equal(t, true, lines[0]["slow"])
}

func TestMiddlewareWith_SlowKeepsAnErrorsLevel(t *testing.T) {
	opts := MiddlewareOptions{SlowRequest: time.Nanosecond}
	_, lines := capturedWith(t, opts, func(r *gin.Engine) {
		r.GET("/x", func(c *gin.Context) { c.JSON(500, gin.H{"error": "down"}) })
	}, httptest.NewRequest(http.MethodGet, "/x", nil))
	require.Len(t, lines, 1)
	assert.Equal(t, "ERROR", lines[0]["level"])
	assert.Equal(t, true, lines[0]["slow"])
}

func TestMiddlewareWith_NotSlowHasNoSlowFieldAndZeroTurnsItOff(t *testing.T) {
	register := func(r *gin.Engine) {
		r.GET("/x", func(c *gin.Context) { time.Sleep(5 * time.Millisecond); c.Status(http.StatusOK) })
	}
	_, lines := capturedWith(t, MiddlewareOptions{SlowRequest: time.Hour}, register,
		httptest.NewRequest(http.MethodGet, "/x", nil))
	require.Len(t, lines, 1)
	assert.NotContains(t, lines[0], "slow")
	assert.Equal(t, "INFO", lines[0]["level"])

	_, lines = capturedWith(t, MiddlewareOptions{SlowRequest: 0}, register,
		httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.NotContains(t, lines[0], "slow")
	assert.Equal(t, "INFO", lines[0]["level"])
}

const validTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func TestMiddlewareWith_TraceparentIsOnEveryLineOfTheRequest(t *testing.T) {
	g := Gorm{Slow: time.Hour}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("traceparent", validTraceparent)
	_, lines := capturedWith(t, MiddlewareOptions{Traceparent: true}, func(r *gin.Engine) {
		r.GET("/x", func(c *gin.Context) {
			Annotate(c, "tenant", "alpha")
			From(c.Request.Context()).Info("handler did a thing")
			g.Trace(c.Request.Context(), time.Now(), func() (string, int64) { return "select 1", 1 }, errors.New("boom"))
			c.Status(http.StatusNoContent)
		})
	}, req)
	require.Len(t, lines, 3, "handler line, database line and request line")
	for _, l := range lines {
		assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", l["trace_id"], l["msg"])
		assert.Equal(t, "00f067aa0ba902b7", l["parent_span_id"], l["msg"])
	}
}

func TestMiddlewareWith_TraceparentIsOffByDefault(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("traceparent", validTraceparent)
	_, lines := captured(t, func(r *gin.Engine) { r.GET("/x", ok204) }, req)
	require.Len(t, lines, 1)
	assert.NotContains(t, lines[0], "trace_id")
	assert.NotContains(t, lines[0], "parent_span_id")
}

func TestMiddlewareWith_InvalidTraceparentIsIgnoredAndTheRequestIsServed(t *testing.T) {
	bad := []string{
		"",
		"garbage",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01", // uppercase
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01", // zero trace id
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", // version ff
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-x",
	}
	for _, v := range bad {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("traceparent", v)
		rec, lines := capturedWith(t, MiddlewareOptions{Traceparent: true}, func(r *gin.Engine) {
			r.GET("/x", ok204)
		}, req)
		assert.Equal(t, http.StatusNoContent, rec.Code, v)
		require.Len(t, lines, 1, v)
		assert.NotContains(t, lines[0], "trace_id", v)
		assert.NotContains(t, lines[0], "parent_span_id", v)
	}
}

func TestMiddlewareWith_RepeatedTraceparentHeaderIsIgnored(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Add("traceparent", validTraceparent)
	req.Header.Add("traceparent", validTraceparent)
	_, lines := capturedWith(t, MiddlewareOptions{Traceparent: true}, func(r *gin.Engine) {
		r.GET("/x", ok204)
	}, req)
	require.Len(t, lines, 1)
	assert.NotContains(t, lines[0], "trace_id")
}

func TestParseTraceparent(t *testing.T) {
	cases := []struct {
		in, trace, parent string
		ok                bool
	}{
		{validTraceparent, "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", true},
		{"01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra", "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", true},
		{"01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", true},
		{"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra", "", "", false}, // version 00 is exactly 55 characters
		{"01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01extra", "", "", false},  // extra data must follow a dash
		{"00-4bf92f3577b34da6a3ce929d0e0e47-00f067aa0ba902b7-01", "", "", false},         // short trace id
		{"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b-01", "", "", false},        // short parent id
		{"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01", "", "", false},       // zero parent id
		{"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-0g", "", "", false},       // non-hex flags
		{"00_4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "", "", false},       // wrong separator
		{"0-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "", "", false},        // short version
	}
	for _, c := range cases {
		trace, parent, ok := parseTraceparent(c.in)
		assert.Equal(t, c.ok, ok, c.in)
		assert.Equal(t, c.trace, trace, c.in)
		assert.Equal(t, c.parent, parent, c.in)
	}
}

func TestMetrics_InFlightCountsRequestsInsideTheMiddleware(t *testing.T) {
	m := NewMetrics("svc_")
	var during int64
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(MiddlewareWith(MiddlewareOptions{Metrics: m}))
	r.GET("/x", func(c *gin.Context) { during = m.inFlight.Load(); c.Status(http.StatusNoContent) })
	r.GET("/boom", func(c *gin.Context) { panic("x") })
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	setup(&bytes.Buffer{}, "info", "json", "")

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.EqualValues(t, 1, during)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/boom", nil))
	assert.EqualValues(t, 0, m.inFlight.Load(), "back to zero after a panic too")

	var out bytes.Buffer
	m.Render(&out)
	assert.Contains(t, out.String(), "# TYPE svc_requests_in_flight gauge\n")
	assert.Contains(t, out.String(), "svc_requests_in_flight 0\n")
}

func TestMetrics_MiddlewareWithFeedsOnlyTheMetricsItIsGiven(t *testing.T) {
	m := NewMetrics("own_")
	_, _ = capturedWith(t, MiddlewareOptions{Metrics: m}, func(r *gin.Engine) { r.GET("/own", ok204) },
		httptest.NewRequest(http.MethodGet, "/own", nil))
	assert.Nil(t, DefaultMetrics.routes[routeKey{"GET", "/own"}])
	assert.NotNil(t, m.routes[routeKey{"GET", "/own"}])
}

func TestMetricsHandler_PerMetricsHandlerServesOnlyThatMetrics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := MetricSources
	t.Cleanup(func() { MetricSources = prev })
	MetricSources = []func(io.Writer){func(w io.Writer) { _, _ = w.Write([]byte("extra_line 1\n")) }}

	m := NewMetrics("svc_")
	r := gin.New()
	r.GET("/m", m.Handler("s"))
	r.GET("/d", MetricsHandler("s"))
	for _, tc := range []struct {
		path, header string
		want         int
	}{{"/m", "", 404}, {"/m", "Bearer x", 404}, {"/m", "Bearer s", 200}} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, tc.want, rec.Code, tc)
	}
	req := httptest.NewRequest(http.MethodGet, "/m", nil)
	req.Header.Set("Authorization", "Bearer s")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assert.Contains(t, rec.Body.String(), "svc_requests_in_flight 0")
	assert.NotContains(t, rec.Body.String(), "extra_line")
}
