package protocol

import (
	"bufio"
	"strings"
	"testing"
)

func TestReadMessageOK(t *testing.T) {
	r := bufio.NewReader(strings.NewReader(`{"type":"ping","ts":1}` + "\n"))
	msgType, data, err := ReadMessage(r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if msgType != "ping" {
		t.Fatalf("msgType = %q, want %q", msgType, "ping")
	}
	if data == nil {
		t.Fatal("data = nil, want raw JSON bytes")
	}
}

func TestReadMessageOversizeRejected(t *testing.T) {
	// A line without a newline that far exceeds MaxMessageSize must be
	// rejected as too large, not buffered until the newline arrives.
	r := bufio.NewReader(strings.NewReader(strings.Repeat("a", MaxMessageSize*2) + "\n"))
	_, _, err := ReadMessage(r)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want message too large error", err)
	}
}

func TestReadMessageAtMaxAllowed(t *testing.T) {
	// Exactly MaxMessageSize bytes passes the size cap (then fails JSON
	// decoding, which is fine — it must not be rejected as too large).
	line := strings.Repeat("a", MaxMessageSize-1) + "\n"
	r := bufio.NewReader(strings.NewReader(line))
	_, _, err := ReadMessage(r)
	if err == nil || strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want invalid message error", err)
	}
}

func TestReadMessageInvalidJSON(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("not json\n"))
	_, _, err := ReadMessage(r)
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}
