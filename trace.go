package logx

import "net/http"

const traceparentHeader = "traceparent"

// traceContext returns the trace id and the parent span id from the request's
// traceparent header. It is ok only when there is exactly one such header and it is
// valid; anything else is ignored.
func traceContext(h http.Header) (traceID, parentID string, ok bool) {
	values := h.Values(traceparentHeader)
	if len(values) != 1 {
		return "", "", false
	}
	return parseTraceparent(values[0])
}

// parseTraceparent checks a value against the W3C Trace Context specification:
//
//	version "-" trace-id "-" parent-id "-" trace-flags
//
// with lowercase hex fields of 2, 32, 16 and 2 characters. Version ff is invalid, and so
// are an all-zero trace-id or parent-id. Version 00 is exactly 55 characters long. A
// later version may add fields after a dash, which are not read here.
func parseTraceparent(v string) (traceID, parentID string, ok bool) {
	if len(v) < 55 || v[2] != '-' || v[35] != '-' || v[52] != '-' {
		return "", "", false
	}
	version := v[0:2]
	if !isLowerHex(version) || version == "ff" {
		return "", "", false
	}
	if len(v) > 55 && (version == "00" || v[55] != '-') {
		return "", "", false
	}
	traceID, parentID = v[3:35], v[36:52]
	if !isLowerHex(traceID) || allZeros(traceID) || !isLowerHex(parentID) || allZeros(parentID) || !isLowerHex(v[53:55]) {
		return "", "", false
	}
	return traceID, parentID, true
}

func isLowerHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func allZeros(s string) bool {
	for _, r := range s {
		if r != '0' {
			return false
		}
	}
	return true
}
