package logx

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// RequestIDHeader carries the request id between the client, any proxy and the server.
const RequestIDHeader = "X-Request-ID"

const (
	keyID     = "logx.request_id"
	keyFields = "logx.log_fields"
	// Enough of an error answer to say what went wrong; never a whole body.
	maxErrorText = 300
)

// RequestID returns the id of the request, "" outside one.
func RequestID(c *gin.Context) string { id, _ := c.Get(keyID); s, _ := id.(string); return s }

// Annotate adds fields to every later log line of this request (for example the user).
func Annotate(c *gin.Context, kv ...any) {
	existing, _ := c.Get(keyFields)
	fields, _ := existing.([]any)
	fields = append(fields, kv...)
	c.Set(keyFields, fields)
	c.Request = c.Request.WithContext(Into(c.Request.Context(), From(c.Request.Context()).With(kv...)))
}

// validID accepts an id supplied by a caller only when it is plain and short, so a
// caller cannot inject anything into the logs through it.
func validID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// recorder watches what is sent: the status and size always, and the text of an
// error answer so a failure can be explained without logging success bodies.
type recorder struct {
	gin.ResponseWriter
	status int
	bytes  int
	errBuf bytes.Buffer
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.status >= 400 && r.errBuf.Len() < 2048 {
		r.errBuf.Write(p)
	}
	r.bytes += len(p)
	return r.ResponseWriter.Write(p)
}
func (r *recorder) WriteString(s string) (int, error) { return r.Write([]byte(s)) }

// errorText pulls the "error" message out of a JSON error answer.
func errorText(raw []byte) string {
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Error != "" {
		if len(body.Error) > maxErrorText {
			return body.Error[:maxErrorText]
		}
		return body.Error
	}
	return ""
}

// MiddlewareOptions configures MiddlewareWith. The zero value is what Middleware does.
type MiddlewareOptions struct {
	// Quiet lists route patterns (as in c.FullPath()) whose successful requests are not logged.
	Quiet []string
	// SlowRequest marks requests that take at least this long. Zero turns it off.
	SlowRequest time.Duration
	// Traceparent turns on reading the W3C Trace Context "traceparent" request header.
	Traceparent bool
	// Metrics receives the route metrics. Nil means DefaultMetrics.
	Metrics *Metrics
}

// Middleware gives every request an id (kept if the caller sent a sane one), puts a
// logger carrying it on the request's context, logs one line when the request ends,
// and turns a panic into a logged 500 with the stack instead of a dropped connection.
// It is MiddlewareWith(MiddlewareOptions{}).
func Middleware() gin.HandlerFunc { return MiddlewareWith(MiddlewareOptions{}) }

// MiddlewareWith is Middleware with the options in opts. See MiddlewareOptions.
func MiddlewareWith(opts MiddlewareOptions) gin.HandlerFunc {
	// Copied now, so that the caller changing its slice later has no effect and no race.
	quiet := map[string]bool{"/healthz": true}
	for _, route := range opts.Quiet {
		// "" is what c.FullPath() gives when no route matched. It is not a pattern, and
		// keeping it (as from splitting an unset variable) would hide all those requests.
		if route != "" {
			quiet[route] = true
		}
	}
	return func(c *gin.Context) {
		start := time.Now()
		// Read per request, not when the middleware is built: a program may replace DefaultMetrics.
		metrics := opts.Metrics
		if metrics == nil {
			metrics = DefaultMetrics
		}
		metrics.inFlight.Add(1)
		// Registered before the logging defer below, so it runs after it, also after a panic.
		defer metrics.inFlight.Add(-1)

		id := c.GetHeader(RequestIDHeader)
		if !validID(id) {
			id = newID()
		}
		c.Set(keyID, id)
		c.Header(RequestIDHeader, id)
		logger := slog.Default().With("request_id", id)
		if opts.Traceparent {
			if traceID, parentID, ok := parseTraceparent(c.Request.Header.Values("traceparent")); ok {
				logger = logger.With("trace_id", traceID, "parent_span_id", parentID)
			}
		}
		ctx, timing := withTiming(Into(c.Request.Context(), logger))
		c.Request = c.Request.WithContext(ctx)

		rec := &recorder{ResponseWriter: c.Writer}
		c.Writer = rec

		defer func() {
			if p := recover(); p != nil {
				From(c.Request.Context()).Error("panic",
					"panic", fmt.Sprint(p), "stack", string(debug.Stack()), "method", c.Request.Method, "path", c.Request.URL.Path)
				if !c.Writer.Written() {
					c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error", "request_id": id})
				}
				rec.status = http.StatusInternalServerError
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			elapsed := time.Since(start)
			slow := opts.SlowRequest > 0 && elapsed >= opts.SlowRequest
			attrs := []any{
				"method", c.Request.Method,
				// The route pattern groups requests; the path says which record.
				"route", c.FullPath(),
				"path", c.Request.URL.Path,
				"status", status,
				"duration_ms", elapsed.Milliseconds(),
				"db_ms", timing.nanos.Load() / int64(time.Millisecond),
				"db_queries", timing.queries.Load(),
				"bytes", rec.bytes,
				"client_ip", c.ClientIP(),
			}
			if slow {
				attrs = append(attrs, "slow", true)
			}
			// The names of the query parameters, never their values, which can be personal data.
			if q := c.Request.URL.Query(); len(q) > 0 {
				keys := make([]string, 0, len(q))
				for k := range q {
					keys = append(keys, k)
				}
				attrs = append(attrs, "query_keys", strings.Join(keys, ","))
			}
			if LogSQL {
				timing.mu.Lock()
				attrs = append(attrs, "sql", timing.stmts)
				timing.mu.Unlock()
			}
			if ua := c.Request.UserAgent(); ua != "" {
				if len(ua) > 120 {
					ua = ua[:120]
				}
				attrs = append(attrs, "user_agent", ua)
			}
			if status >= 400 {
				if msg := errorText(rec.errBuf.Bytes()); msg != "" {
					attrs = append(attrs, "error", msg)
				}
			}
			if c.FullPath() != "" {
				metrics.Observe(c.Request.Method, c.FullPath(), status, elapsed,
					time.Duration(timing.nanos.Load()), timing.queries.Load())
			}
			level := slog.LevelInfo
			switch {
			case status >= 500:
				level = slog.LevelError
			case status >= 400 || slow:
				level = slog.LevelWarn
			}
			// A successful quiet request (such as a health probe) is not logged, unless it is slow.
			if quiet[c.FullPath()] && status < 400 && !slow {
				return
			}
			From(c.Request.Context()).Log(c.Request.Context(), level, "request", attrs...)
		}()
		c.Next()
	}
}

// parseTraceparent reads a W3C Trace Context "traceparent" header from the values sent
// for it. It returns the trace id and the parent id, and ok only when the header is valid
// by the specification: exactly one header, lower-case hex, no all-zero ids, and for
// version 00 exactly 55 bytes. Anything else is ignored, and nothing about it is logged.
func parseTraceparent(values []string) (traceID, parentID string, ok bool) {
	if len(values) != 1 {
		return "", "", false
	}
	h := values[0]
	if len(h) < 55 || h[2] != '-' || h[35] != '-' || h[52] != '-' {
		return "", "", false
	}
	if !isLowerHex(h[0:2]) || h[0:2] == "ff" {
		return "", "", false
	}
	if h[0:2] == "00" && len(h) != 55 {
		return "", "", false
	}
	if len(h) > 55 && h[55] != '-' {
		return "", "", false
	}
	traceID, parentID = h[3:35], h[36:52]
	if !isLowerHex(traceID) || allZero(traceID) || !isLowerHex(parentID) || allZero(parentID) {
		return "", "", false
	}
	if !isLowerHex(h[53:55]) {
		return "", "", false
	}
	return traceID, parentID, true
}

// isLowerHex reports whether s is made only of the digits 0-9 and the letters a-f.
func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// allZero reports whether s is made only of zeros.
func allZero(s string) bool { return strings.Trim(s, "0") == "" }
