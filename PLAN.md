# Plan: configurable request middleware

Add `MiddlewareWith(MiddlewareOptions)`, `(*Metrics).Handler(token)` and an in-flight gauge to `logx`.
`Middleware()` and `MetricsHandler(token)` keep working as before.

`acceptance_test.go` decides pass or fail. **Do not change it.** It does not compile until the feature
exists, so `go test` and `go vet` fail for the whole package until step 3 is done. It has been checked
against a working implementation. If a test fails, fix the code.

## Rules

- Files to change: `http.go`, `timing.go`, `README.md`, and one new test file `middleware_test.go`.
  Do not edit existing tests, `go.mod`, `go.sum`, `.claude/` or `.ezc/`. No new dependencies.
- Work from the current branch only. Do not fetch or read other branches. Do not open a pull request.
- Write doc comments on every new exported name, in the plain style of the existing ones.

## API

```go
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

func MiddlewareWith(opts MiddlewareOptions) gin.HandlerFunc

// Handler serves only this Metrics, with the same token rules as MetricsHandler.
func (m *Metrics) Handler(token string) gin.HandlerFunc
```

## Steps

### 1. `timing.go`: gauge and handler

- Add `inFlight atomic.Int64` to `Metrics` (`sync/atomic` is already imported).
- In `Render`, always write these two lines, also when the value is 0 or there are no routes. Use the
  prefix `p` that was read under the lock. Put them before the histogram's `# TYPE` line:
  ```
  # TYPE <prefix>requests_in_flight gauge
  <prefix>requests_in_flight <n>
  ```
- Move the token check and `Content-Type` of `MetricsHandler` into one unexported helper that takes the
  token and a `func(io.Writer)`. Use it for both handlers:
  - `MetricsHandler`: `DefaultMetrics.Render`, then every `MetricSources` writer. Read both variables
    when the request comes in, as today, not when the handler is built.
  - `(*Metrics).Handler`: only `m.Render`. **No `MetricSources`.**
- Update the comment on `DefaultMetrics` ("fed by Middleware").

### 2. `http.go`: options and traceparent parser

Turn the body of `Middleware()` into `MiddlewareWith(opts)`, and make `Middleware()` return
`MiddlewareWith(MiddlewareOptions{})`.

Before returning the handler, copy `opts.Quiet` into a `map[string]bool` that also holds `/healthz`.
The copy means a caller who changes the slice later causes no data race.

Add an unexported parser that takes `c.Request.Header.Values("traceparent")` and returns the trace id,
the parent id and whether the header is valid. It is valid only if all of this holds:

| Part | Rule |
| ---- | ---- |
| Header count | Exactly one `traceparent` header. Two or more are invalid. So do not use `c.GetHeader`. |
| Length | At least 55 bytes. |
| Separators | `-` at byte offsets 2, 35 and 52. |
| Version, `[0:2]` | Two lowercase hex digits, not `ff`. |
| Trace id, `[3:35]` | 32 lowercase hex digits, not all zero. |
| Parent id, `[36:52]` | 16 lowercase hex digits, not all zero. |
| Flags, `[53:55]` | Two lowercase hex digits, any value. |
| Rest | Version `00`: length is exactly 55. Later versions: end there, or have `-` at offset 55 and then anything. |

Uppercase hex is invalid. Do not lowercase it, and do not use `hex.DecodeString` alone, because it
accepts uppercase. Check the length before indexing. Never log the invalid header or an error about it.

### 3. `http.go`: the request flow

In this order inside the handler:

1. `start := time.Now()`.
2. Pick the metrics **once per request**: `opts.Metrics`, or the current `DefaultMetrics` if nil. Do not
   resolve nil when the middleware is built: today a program may replace `DefaultMetrics` afterwards.
   Use this one variable for the increment, the decrement and `Observe`.
3. Add 1 to its in-flight gauge and `defer` the subtraction immediately, as its **own** `defer`,
   before the existing one. It then runs last and also after a panic. Count every request, including
   quiet ones and those that match no route.
4. Build the logger. If `opts.Traceparent` is on and the header is valid, add `trace_id` and
   `parent_span_id` with `.With(...)` **before** `Into(...)`. The handler's lines, GORM's lines, the
   panic line and the request line then all get the fields. Do not also add them to `attrs`, and do
   not use `Annotate`.
5. In the existing `defer`, after the panic part, measure `elapsed := time.Since(start)` once. Use it for
   `duration_ms`, `Observe` and the slow check, so that they agree.
6. `slow := opts.SlowRequest > 0 && elapsed >= opts.SlowRequest`. Compare durations, not milliseconds.
   If slow, append `"slow", true` (a boolean). If not, add no field.
7. Level: 500 and above is ERROR; else 400 and above **or slow** is WARN; else INFO.
8. Call `Observe` before the quiet check, and only for matched routes, as today.
9. Skip the request line only if the route is quiet **and** status < 400 **and** not slow.

### 4. `middleware_test.go` (package `logx`)

Do not copy the acceptance tests. Add a short table test of the unexported parser and a test
that changing the `Quiet` slice after `MiddlewareWith` has no effect. Test names must not start with
`TestAcceptance_`.

### 5. `README.md`

- A "How to" section on `MiddlewareWith` with one example that sets all four options, and what each does.
  Say that quiet routes still count in the metrics, that failures and slow requests on them are logged,
  and that an invalid `traceparent` is ignored.
- `m.Handler(token)`: serves only that `Metrics`, without `MetricSources`; same token rules.
  `MetricPrefix` in `Setup` applies only to `DefaultMetrics`; for others use `NewMetrics(prefix)`.
- Metrics table: add `requests_in_flight`, gauge. The text after the table says labels are `method` and
  `route` and that unmatched requests are not counted: say that the gauge has no labels and does count
  them. A scrape that passes through the middleware counts itself.
- "What the request line contains": add `slow`, `trace_id` and `parent_span_id`, with when they appear.
  Correct the paragraph below it on levels and `/healthz`: a slow request is at least `WARN`, and a slow
  `/healthz` is logged when `SlowRequest` is set.

### 6. Check, commit, push

Commit with a clear message, then: `git push origin HEAD:refs/heads/claude/model-cost-c1`

## Edge cases

| Case | Expected |
| ---- | -------- |
| Quiet route, status 200 or 302 | No request line; counted |
| Quiet route, status 400+ or panic | Logged; a panic gives the panic line and the request line |
| Handler logs its own line on a quiet route | That line stays |
| `Quiet: "/items/:id"`, request `/items/7` | Quiet |
| `Quiet: "/items/7"`, route `/items/:id` | Not quiet: patterns are compared, not paths or prefixes |
| Duration exactly `SlowRequest` | Slow |
| Slow 200 / 404 / 500 | WARN / WARN / ERROR, all with `slow: true` |
| Slow request on a quiet route or `/healthz` | Logged at WARN |
| `SlowRequest` zero or negative | Never slow |
| `Traceparent` off, valid header | No trace fields |
| Two middlewares with the same `Metrics` | The gauge is their sum |
| `Metrics` set | `DefaultMetrics` gets nothing from this middleware |

## Pass or fail

The work passes only if **all** of these hold:

1. `go test ./...` passes, including every `TestAcceptance_*` test and all existing tests, none skipped.
2. `go test -race .` passes.
3. `go vet ./...` reports nothing.
4. `gofmt -l .` prints nothing.
5. `git diff` against the commit that added this plan shows changes only in `http.go`, `timing.go`,
   `README.md` and `middleware_test.go`. `acceptance_test.go` is unchanged.
6. The README covers every point in step 5.
7. The work is committed and pushed to `claude/model-cost-c1`, with no pull request.

Do not use `-count` above 1 on the whole package: the existing
`TestMiddleware_LogsDatabaseTimeAndQueryCountAndFeedsMetrics` reads global counters and fails on the
second run. That is not caused by this work. To repeat the new tests, add `-run Acceptance`.
