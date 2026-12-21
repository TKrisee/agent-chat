package runner

import (
	"strings"
	"sync"
)

// Retain only a small rolling suffix while classifying stderr. Neither
// stderr nor matched text is returned to the caller.
type claudeDiagnostic struct {
	mu     sync.Mutex
	tail   string
	reason string
}

func (d *claudeDiagnostic) Write(payload []byte) (int, error) {
	size := len(payload)
	d.mu.Lock()
	defer d.mu.Unlock()
	for len(payload) > 0 {
		chunk := payload
		if len(chunk) > 1024 {
			chunk = chunk[:1024]
		}
		combined := d.tail + strings.ToLower(string(chunk))
		if d.reason == "" {
			switch {
			case strings.Contains(combined, "not logged in"), strings.Contains(combined, "authentication failed"),
				strings.Contains(combined, "invalid api key"), strings.Contains(combined, "unauthorized"):
				d.reason = "authentication-unavailable"
			case strings.Contains(combined, "rate limit"), strings.Contains(combined, "usage limit"):
				d.reason = "provider-limit"
			case strings.Contains(combined, "unknown option"), strings.Contains(combined, "invalid option"),
				strings.Contains(combined, "cannot be used with"), strings.Contains(combined, "not supported with"),
				strings.Contains(combined, "requires --"), strings.Contains(combined, "incompatible"):
				d.reason = "cli-option-incompatible"
			case strings.Contains(combined, "permission denied"), strings.Contains(combined, "operation not permitted"):
				d.reason = "local-permission-denied"
			case strings.Contains(combined, "timed out"), strings.Contains(combined, "econnrefused"), strings.Contains(combined, "not connected"):
				d.reason = "provider-connection-failed"
			}
		}
		if len(combined) > 128 {
			combined = combined[len(combined)-128:]
		}
		d.tail = combined
		payload = payload[len(chunk):]
	}
	return size, nil
}

func (d *claudeDiagnostic) category() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tail = ""
	return d.reason
}
