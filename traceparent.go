package logx

import "strings"

// parseTraceparent reads the values of the W3C Trace Context "traceparent" header:
//
//	version "-" trace-id "-" parent-id "-" trace-flags
//
// all in lowercase hex. ok is false unless there is exactly one, valid value. A version
// after 00 may carry more fields at the end, which are ignored, as the specification asks.
func parseTraceparent(values []string) (traceID, parentID string, ok bool) {
	const size = 2 + 1 + 32 + 1 + 16 + 1 + 2
	if len(values) != 1 || len(values[0]) < size {
		return "", "", false
	}
	h := values[0]
	version, flags := h[:2], h[53:size]
	traceID, parentID = h[3:35], h[36:52]
	if h[2] != '-' || h[35] != '-' || h[52] != '-' ||
		!lowerHex(version) || !lowerHex(traceID) || !lowerHex(parentID) || !lowerHex(flags) {
		return "", "", false
	}
	if version == "ff" || strings.Trim(traceID, "0") == "" || strings.Trim(parentID, "0") == "" {
		return "", "", false
	}
	if len(h) > size && (version == "00" || h[size] != '-') {
		return "", "", false
	}
	return traceID, parentID, true
}

func lowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}
	return true
}
