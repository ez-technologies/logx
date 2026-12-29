package logx

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTraceparent_OnlyTheSpecifiedFormIsAccepted(t *testing.T) {
	const trace = "0af7651916cd43dd8448eb211c80319c"
	const parent = "b7ad6b7169203331"
	for _, tc := range []struct {
		name   string
		values []string
		ok     bool
	}{
		{"version 00", []string{"00-" + trace + "-" + parent + "-01"}, true},
		{"version 00 with flags 00", []string{"00-" + trace + "-" + parent + "-00"}, true},
		{"later version with a dash after the flags", []string{"01-" + trace + "-" + parent + "-01-x"}, true},
		{"nothing", nil, false},
		{"two identical headers", []string{"00-" + trace + "-" + parent + "-01", "00-" + trace + "-" + parent + "-01"}, false},
		{"leading space", []string{" 00-" + trace + "-" + parent + "-01"}, false},
		{"trailing space", []string{"00-" + trace + "-" + parent + "-01 "}, false},
		{"version 00 with a newline", []string{"00-" + trace + "-" + parent + "-01\n"}, false},
		{"trace id too short", []string{"00-" + trace[1:] + "-" + parent + "-01"}, false},
		{"only the first separator wrong", []string{"00_" + trace + "-" + parent + "-01"}, false},
		{"only the second separator wrong", []string{"00-" + trace + "_" + parent + "-01"}, false},
		{"only the third separator wrong", []string{"00-" + trace + "-" + parent + "_01"}, false},
		{"parent id too short", []string{"00-" + trace + "-" + parent[1:] + "-01"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traceID, parentID, ok := parseTraceparent(tc.values)
			assert.Equal(t, tc.ok, ok)
			if tc.ok {
				assert.Equal(t, trace, traceID)
				assert.Equal(t, parent, parentID)
			} else {
				assert.Empty(t, traceID)
				assert.Empty(t, parentID)
			}
		})
	}
}

func TestMiddlewareWith_ChangingTheQuietSliceAfterwardHasNoEffect(t *testing.T) {
	var out bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	setup(&out, "debug", "json", "")
	gin.SetMode(gin.TestMode)

	quiet := []string{"/ready"}
	r := gin.New()
	r.Use(MiddlewareWith(MiddlewareOptions{Quiet: quiet, Metrics: NewMetrics("")}))
	r.GET("/ready", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/other", func(c *gin.Context) { c.Status(http.StatusOK) })

	// The caller now changes the slice it passed in: the list it was given at build time stays.
	quiet[0] = "/other"

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ready", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/other", nil))

	var routes []string
	for _, raw := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if raw == "" {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &m), raw)
		routes = append(routes, m["route"].(string))
	}
	assert.Equal(t, []string{"/other"}, routes, "/ready was quiet when the middleware was built")
}

func TestMiddlewareWith_ANegativeSlowRequestMarksNothing(t *testing.T) {
	var out bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	setup(&out, "debug", "json", "")
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(MiddlewareWith(MiddlewareOptions{SlowRequest: -time.Second, Metrics: NewMetrics("")}))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))

	var line map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &line), out.String())
	assert.Equal(t, "INFO", line["level"])
	assert.NotContains(t, line, "slow")
}

func TestMiddlewareWith_AZeroValueMetricsWorks(t *testing.T) {
	var logs, out bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	setup(&logs, "debug", "json", "")
	gin.SetMode(gin.TestMode)

	m := &Metrics{}
	r := gin.New()
	r.Use(MiddlewareWith(MiddlewareOptions{Metrics: m}))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	require.NotPanics(t, func() {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	})

	m.Render(&out)
	assert.Contains(t, out.String(), `request_duration_seconds_count{method="GET",route="/x"} 1`)
	assert.Contains(t, logs.String(), `"msg":"request"`)
}
