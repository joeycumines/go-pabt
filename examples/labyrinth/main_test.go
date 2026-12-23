//go:build example

package main

import (
	"encoding/json"
	"testing"
)

// TestEventPayloadEncodingRejectsCycles proves an unencodable payload is
// detected via json.Marshal's error rather than silently producing a partial
// or empty event. The websocket writer uses exactly this check before send.
func TestEventPayloadEncodingRejectsCycles(t *testing.T) {
	payload := map[string]any{}
	payload["self"] = payload
	if _, err := json.Marshal(payload); err == nil {
		t.Fatal("cyclic payload unexpectedly encoded")
	}
	plain := map[string]any{"type": "stunned"}
	data, err := json.Marshal(plain)
	if err != nil || len(data) == 0 {
		t.Fatalf("valid payload encoding failed: %v, %s", err, data)
	}
}
