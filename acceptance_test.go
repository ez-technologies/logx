package logx_test

// Acceptance tests for MiddlewareWith and Metrics.Handler. See PLAN.md.
// They use only the public API. Do not change this file.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ez-technologies/logx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	accTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	accSpanID  = "00f067aa0ba902b7"
	accParent  = "00-" + accTraceID + "-" + accSpanID + "-01"
)

// accLogs sends the process log to a buffer for the length of the test.
func accLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("LOG_FORMAT", "json")
	t.Setenv("LOG_SQL", "")
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	out := &bytes.Buffer{}
	logx.Setup(logx.Options{Output: out})
	return out
}

func accLines(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if raw == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &m), raw)
		lines = append(lines, m)
	}
	return lines
}

func accEngine(mw gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	r.Use(mw)
	return r
}

func accGet(r http.Handler, path string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func accRender(m *logx.Metrics) string {
	var b bytes.Buffer
	m.Render(&b)
	return b.String()
}

// accHasLine reports whether text holds exactly this line.
func accHasLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func accInFlight(t *testing.T, m *logx.Metrics, prefix string, want int, when string) {
	t.Helper()
	text := accRender(m)
	assert.True(t, accHasLine(text, fmt.Sprintf("%srequests_in_flight %d", prefix, want)),
		"%s: want %srequests_in_flight %d in:\n%s", when, prefix, want, text)
}

// --- Quiet routes ---

func TestAcceptance_QuietRoutesAreNotLoggedButAreCounted(t *testing.T) {
	out := accLogs(t)
	m := logx.NewMetrics("q_")
	r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Quiet: []string{"/ready", "/items/:id"}, Metrics: m}))
	r.GET("/ready", func(c *gin.Context) { c.Status(200) })
	r.GET("/items/:id", func(c *gin.Context) { c.Redirect(302, "/ready") })
	r.GET("/healthz", func(c *gin.Context) { c.Status(200) })

	accGet(r, "/ready")
	accGet(r, "/items/7") // quiet by pattern; 302 is below 400
	accGet(r, "/healthz") // quiet although not listed

	assert.Empty(t, accLines(t, out))
	text := accRender(m)
	for _, route := range []string{"/ready", "/items/:id", "/healthz"} {
		line := fmt.Sprintf(`q_request_duration_seconds_count{method="GET",route=%q} 1`, route)
		assert.True(t, accHasLine(text, line), "missing %s in:\n%s", line, text)
	}
}

func TestAcceptance_QuietMatchesThePatternNotThePath(t *testing.T) {
	out := accLogs(t)
	r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Quiet: []string{"/items/7", "/ready"}, Metrics: logx.NewMetrics("")}))
	r.GET("/items/:id", func(c *gin.Context) { c.Status(200) })
	r.GET("/ready/deep", func(c *gin.Context) { c.Status(200) })
	accGet(r, "/items/7")
	accGet(r, "/ready/deep")
	lines := accLines(t, out)
	require.Len(t, lines, 2)
	assert.Equal(t, "/items/:id", lines[0]["route"])
	assert.Equal(t, "/ready/deep", lines[1]["route"])
}

func TestAcceptance_FailuresOnQuietRoutesAreLogged(t *testing.T) {
	for _, tc := range []struct {
		status int
		level  string
	}{{400, "WARN"}, {404, "WARN"}, {500, "ERROR"}} {
		for _, route := range []string{"/ready", "/healthz"} {
			t.Run(fmt.Sprint(route, tc.status), func(t *testing.T) {
				out := accLogs(t)
				r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Quiet: []string{"/ready"}, Metrics: logx.NewMetrics("")}))
				r.GET(route, func(c *gin.Context) { c.Status(tc.status) })
				accGet(r, route)
				lines := accLines(t, out)
				require.Len(t, lines, 1)
				assert.Equal(t, "request", lines[0]["msg"])
				assert.Equal(t, tc.level, lines[0]["level"])
				assert.EqualValues(t, tc.status, lines[0]["status"])
			})
		}
	}
}

func TestAcceptance_APanicOnAQuietRouteIsLogged(t *testing.T) {
	out := accLogs(t)
	r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Quiet: []string{"/ready"}, Metrics: logx.NewMetrics("")}))
	r.GET("/ready", func(c *gin.Context) { panic("boom") })
	rec := accGet(r, "/ready")
	assert.Equal(t, 500, rec.Code)
	lines := accLines(t, out)
	require.Len(t, lines, 2)
	assert.Equal(t, "panic", lines[0]["msg"])
	assert.Equal(t, "request", lines[1]["msg"])
	assert.Equal(t, "ERROR", lines[1]["level"])
}

func TestAcceptance_AHandlersOwnLinesOnAQuietRouteAreKept(t *testing.T) {
	out := accLogs(t)
	r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Quiet: []string{"/ready"}, Metrics: logx.NewMetrics("")}))
	r.GET("/ready", func(c *gin.Context) {
		logx.From(c.Request.Context()).Info("from handler")
		c.Status(200)
	})
	accGet(r, "/ready")
	lines := accLines(t, out)
	require.Len(t, lines, 1)
	assert.Equal(t, "from handler", lines[0]["msg"])
}

// --- Slow requests ---

// Runs on synctest's fake clock, so durations are exact: a sleep of 50 ms takes 50 ms.
func TestAcceptance_SlowRequests(t *testing.T) {
	const limit = 50 * time.Millisecond
	for _, tc := range []struct {
		name   string
		limit  time.Duration
		route  string
		takes  time.Duration
		status int
		level  string // "" means no request line
		slow   bool
	}{
		{"just under is not slow", limit, "/x", limit - time.Nanosecond, 200, "INFO", false},
		{"exactly the limit is slow", limit, "/x", limit, 200, "WARN", true},
		{"over the limit is slow", limit, "/x", 3 * limit, 200, "WARN", true},
		{"a slow 404 stays WARN", limit, "/x", limit, 404, "WARN", true},
		{"a slow 500 stays ERROR", limit, "/x", limit, 500, "ERROR", true},
		{"a fast 500 has no slow field", limit, "/x", 0, 500, "ERROR", false},
		{"slow on a quiet route is logged", limit, "/ready", limit, 200, "WARN", true},
		{"slow on healthz is logged", limit, "/healthz", limit, 200, "WARN", true},
		{"fast on a quiet route is not logged", limit, "/ready", limit - time.Nanosecond, 200, "", false},
		{"zero turns it off", 0, "/x", time.Hour, 200, "INFO", false},
		{"zero turns it off for an instant request", 0, "/x", 0, 200, "INFO", false},
		{"zero turns it off on a quiet route", 0, "/ready", time.Hour, 200, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := accLogs(t)
			synctest.Test(t, func(t *testing.T) {
				r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{
					Quiet: []string{"/ready"}, SlowRequest: tc.limit, Metrics: logx.NewMetrics(""),
				}))
				r.GET(tc.route, func(c *gin.Context) {
					time.Sleep(tc.takes)
					c.Status(tc.status)
				})
				accGet(r, tc.route)
			})
			lines := accLines(t, out)
			if tc.level == "" {
				assert.Empty(t, lines)
				return
			}
			require.Len(t, lines, 1)
			assert.Equal(t, "request", lines[0]["msg"])
			assert.Equal(t, tc.level, lines[0]["level"])
			assert.EqualValues(t, tc.takes.Milliseconds(), lines[0]["duration_ms"])
			if tc.slow {
				assert.Equal(t, true, lines[0]["slow"], "slow is a JSON boolean")
			} else {
				assert.NotContains(t, lines[0], "slow")
			}
		})
	}
}

// --- Traceparent ---

func TestAcceptance_TraceFieldsAreOnEveryLineOfTheRequest(t *testing.T) {
	out := accLogs(t)
	r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Traceparent: true, Metrics: logx.NewMetrics("")}))
	r.GET("/x", func(c *gin.Context) {
		ctx := c.Request.Context()
		logx.From(ctx).Info("from handler")
		logx.Gorm{}.Trace(ctx, time.Now(), func() (string, int64) { return "select 1", 0 }, errors.New("bad"))
		logx.Annotate(c, "tenant", "alpha")
		panic("boom")
	})
	rec := accGet(r, "/x", "traceparent", accParent, logx.RequestIDHeader, "req-1")
	assert.Equal(t, 500, rec.Code)

	lines := accLines(t, out)
	var msgs []any
	for _, l := range lines {
		msgs = append(msgs, l["msg"])
		assert.Equal(t, accTraceID, l["trace_id"], l["msg"])
		assert.Equal(t, accSpanID, l["parent_span_id"], l["msg"])
		assert.Equal(t, "req-1", l["request_id"], l["msg"])
	}
	require.Equal(t, []any{"from handler", "database error", "panic", "request"}, msgs)
	assert.Equal(t, "alpha", lines[3]["tenant"])
	assert.Equal(t, 1, strings.Count(strings.Split(out.String(), "\n")[3], `"trace_id"`), "the field is written once")
}

func TestAcceptance_TraceparentValidation(t *testing.T) {
	const rest = accTraceID + "-" + accSpanID
	for _, tc := range []struct {
		name    string
		headers []string
		valid   bool
	}{
		{"sampled", []string{accParent}, true},
		{"not sampled", []string{"00-" + rest + "-00"}, true},
		{"unknown flags", []string{"00-" + rest + "-ff"}, true},
		{"later version, same shape", []string{"01-" + rest + "-01"}, true},
		{"later version with more data", []string{"cc-" + rest + "-01-what-the-future-holds"}, true},

		{"no header", nil, false},
		{"empty", []string{""}, false},
		{"junk", []string{"hello"}, false},
		{"version ff", []string{"ff-" + rest + "-01"}, false},
		{"version not hex", []string{"0g-" + rest + "-01"}, false},
		{"version in upper case", []string{"CC-" + rest + "-01"}, false},
		{"version too short", []string{"0-" + rest + "-01"}, false},
		{"version 00 with more data", []string{accParent + "-extra"}, false},
		{"version 00 with a trailing dash", []string{accParent + "-"}, false},
		{"version 00 with a longer flags field", []string{accParent + "1"}, false},
		{"later version, more data without a dash", []string{"cc-" + rest + "-01.what"}, false},
		{"later version, too short", []string{"cc-" + rest + "-0"}, false},
		{"later version, no flags", []string{"cc-" + rest}, false},
		{"trace id all zero", []string{"00-" + strings.Repeat("0", 32) + "-" + accSpanID + "-01"}, false},
		{"parent id all zero", []string{"00-" + accTraceID + "-" + strings.Repeat("0", 16) + "-01"}, false},
		{"trace id in upper case", []string{"00-" + strings.ToUpper(accTraceID) + "-" + accSpanID + "-01"}, false},
		{"parent id in upper case", []string{"00-" + accTraceID + "-" + strings.ToUpper(accSpanID) + "-01"}, false},
		{"trace id not hex", []string{"00-" + "g" + accTraceID[1:] + "-" + accSpanID + "-01"}, false},
		{"parent id not hex", []string{"00-" + accTraceID + "-" + "g" + accSpanID[1:] + "-01"}, false},
		{"trace id too short", []string{"00-" + accTraceID[1:] + "-" + accSpanID + "-01"}, false},
		{"trace id too long, parent id too short", []string{"00-" + accTraceID + "a-" + accSpanID[1:] + "-01"}, false},
		{"flags not hex", []string{"00-" + rest + "-0x"}, false},
		{"flags in upper case", []string{"00-" + rest + "-0A"}, false},
		{"flags missing", []string{"00-" + rest}, false},
		{"wrong separators", []string{"00_" + accTraceID + "_" + accSpanID + "_01"}, false},
		{"two headers", []string{accParent, "00-" + strings.Repeat("a", 32) + "-" + strings.Repeat("b", 16) + "-01"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := accLogs(t)
			r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Traceparent: true, Metrics: logx.NewMetrics("")}))
			r.GET("/x", func(c *gin.Context) {
				logx.From(c.Request.Context()).Info("from handler")
				c.String(200, "served")
			})
			var headers []string
			for _, h := range tc.headers {
				headers = append(headers, "traceparent", h)
			}
			rec := accGet(r, "/x", headers...)
			assert.Equal(t, 200, rec.Code)
			assert.Equal(t, "served", rec.Body.String())
			assert.NotEmpty(t, rec.Header().Get(logx.RequestIDHeader))

			lines := accLines(t, out)
			require.Len(t, lines, 2, "an invalid header adds no line of its own")
			for _, l := range lines {
				if tc.valid {
					assert.Equal(t, accTraceID, l["trace_id"])
					assert.Equal(t, accSpanID, l["parent_span_id"])
				} else {
					assert.NotContains(t, l, "trace_id")
					assert.NotContains(t, l, "parent_span_id")
				}
			}
		})
	}
}

// --- Metrics ---

func TestAcceptance_MetricsGoOnlyToTheChosenMetrics(t *testing.T) {
	accLogs(t)
	a, b := logx.NewMetrics("a_"), logx.NewMetrics("b_")
	ra := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Metrics: a}))
	ra.GET("/acc-only-a", func(c *gin.Context) {
		accInFlight(t, a, "a_", 1, "a, during its request")
		accInFlight(t, b, "b_", 0, "b, during a request of a")
		accInFlight(t, logx.DefaultMetrics, "", 0, "default, during a request of a")
		c.Status(200)
	})
	accGet(ra, "/acc-only-a")
	assert.Contains(t, accRender(a), `a_request_duration_seconds_count{method="GET",route="/acc-only-a"} 1`)
	assert.NotContains(t, accRender(b), "/acc-only-a")
	assert.NotContains(t, accRender(logx.DefaultMetrics), "/acc-only-a")
}

func TestAcceptance_NilMetricsMeansTheCurrentDefaultMetrics(t *testing.T) {
	accLogs(t)
	r := accEngine(logx.Middleware())
	r.GET("/acc-default", func(c *gin.Context) {
		accInFlight(t, logx.DefaultMetrics, "d_", 1, "during")
		c.Status(200)
	})
	// As before, a program may replace DefaultMetrics after it has built the middleware.
	prev := logx.DefaultMetrics
	t.Cleanup(func() { logx.DefaultMetrics = prev })
	logx.DefaultMetrics = logx.NewMetrics("d_")
	accGet(r, "/acc-default")
	accInFlight(t, logx.DefaultMetrics, "d_", 0, "after")
	accInFlight(t, prev, "", 0, "the replaced metrics")
	assert.Contains(t, accRender(logx.DefaultMetrics), `d_request_duration_seconds_count{method="GET",route="/acc-default"} 1`)
}

func TestAcceptance_InFlightGauge(t *testing.T) {
	accLogs(t)
	m := logx.NewMetrics("old_")
	m.SetPrefix("app_")
	accInFlight(t, m, "app_", 0, "before any request")
	assert.True(t, accHasLine(accRender(m), "# TYPE app_requests_in_flight gauge"), "the type is declared")

	opts := logx.MiddlewareOptions{Quiet: []string{"/hold"}, Metrics: m}
	entered, release := make(chan struct{}), make(chan struct{})
	hold := func(c *gin.Context) {
		entered <- struct{}{}
		<-release
		c.Status(200)
	}
	// Two middlewares that feed the same Metrics add up.
	r1, r2 := accEngine(logx.MiddlewareWith(opts)), accEngine(logx.MiddlewareWith(opts))
	r1.GET("/hold", hold)
	r2.NoRoute(hold) // a request that matches no route is in flight too

	done := make(chan struct{})
	for _, r := range []*gin.Engine{r1, r1, r2} {
		go func() {
			accGet(r, "/hold")
			done <- struct{}{}
		}()
	}
	for range 3 {
		<-entered
	}
	accInFlight(t, m, "app_", 3, "three requests held")
	release <- struct{}{}
	<-done
	accInFlight(t, m, "app_", 2, "one released")
	close(release)
	<-done
	<-done
	accInFlight(t, m, "app_", 0, "all finished")
}

func TestAcceptance_InFlightGoesDownAfterAPanic(t *testing.T) {
	accLogs(t)
	m := logx.NewMetrics("")
	r := accEngine(logx.MiddlewareWith(logx.MiddlewareOptions{Metrics: m}))
	r.GET("/panic", func(c *gin.Context) { panic("boom") })
	accGet(r, "/panic")
	accGet(r, "/panic")
	accInFlight(t, m, "", 0, "after two panics")
}

func TestAcceptance_HandlerHasTheTokenRulesOfMetricsHandler(t *testing.T) {
	accLogs(t)
	m := logx.NewMetrics("h_")
	for _, tc := range []struct {
		token, header string
		want          int
	}{
		{"", "", 404}, {"", "Bearer ", 404},
		{"s", "", 404}, {"s", "s", 404}, {"s", "Bearer x", 404}, {"s", "Bearer s", 200},
	} {
		r := gin.New()
		r.GET("/m", m.Handler(tc.token))
		rec := accGet(r, "/m", "Authorization", tc.header)
		assert.Equal(t, tc.want, rec.Code, "%+v", tc)
		if tc.want == 200 {
			assert.Equal(t, "text/plain; version=0.0.4", rec.Header().Get("Content-Type"))
			assert.Contains(t, rec.Body.String(), "h_requests_in_flight 0")
		} else {
			assert.Empty(t, rec.Body.String(), "%+v", tc)
		}
	}
}

func TestAcceptance_HandlerServesOnlyItsOwnMetrics(t *testing.T) {
	accLogs(t)
	prev := logx.MetricSources
	t.Cleanup(func() { logx.MetricSources = prev })
	logx.MetricSources = []func(io.Writer){func(w io.Writer) { fmt.Fprintln(w, "acc_extra_source 1") }}
	logx.DefaultMetrics.Observe("GET", "/acc-in-default", 200, time.Millisecond, 0, 0)
	m := logx.NewMetrics("own_")
	m.Observe("GET", "/acc-in-own", 200, time.Millisecond, 0, 0)

	r := gin.New()
	r.GET("/own", m.Handler("s"))
	r.GET("/default", logx.MetricsHandler("s"))

	own := accGet(r, "/own", "Authorization", "Bearer s").Body.String()
	assert.Contains(t, own, "/acc-in-own")
	assert.NotContains(t, own, "/acc-in-default")
	assert.NotContains(t, own, "acc_extra_source")

	def := accGet(r, "/default", "Authorization", "Bearer s").Body.String()
	assert.Contains(t, def, "/acc-in-default")
	assert.Contains(t, def, "acc_extra_source 1")
	assert.True(t, accHasLine(def, "requests_in_flight 0"), def)
	assert.NotContains(t, def, "/acc-in-own")
}

// --- Middleware() keeps its behaviour ---

func TestAcceptance_MiddlewareIsTheZeroOptions(t *testing.T) {
	for name, mw := range map[string]func() gin.HandlerFunc{
		"Middleware":     logx.Middleware,
		"MiddlewareWith": func() gin.HandlerFunc { return logx.MiddlewareWith(logx.MiddlewareOptions{}) },
	} {
		t.Run(name, func(t *testing.T) {
			out := accLogs(t)
			synctest.Test(t, func(t *testing.T) {
				r := accEngine(mw())
				r.GET("/healthz", func(c *gin.Context) { time.Sleep(time.Hour); c.Status(200) })
				r.GET("/x", func(c *gin.Context) { time.Sleep(time.Hour); c.Status(200) })
				accGet(r, "/healthz")
				accGet(r, "/x", "traceparent", accParent)
			})
			lines := accLines(t, out)
			require.Len(t, lines, 1)
			assert.Equal(t, "/x", lines[0]["route"])
			assert.Equal(t, "INFO", lines[0]["level"])
			for _, k := range []string{"slow", "trace_id", "parent_span_id"} {
				assert.NotContains(t, lines[0], k)
			}
		})
	}
}
