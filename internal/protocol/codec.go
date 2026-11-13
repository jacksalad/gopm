package protocol

import (
	"bufio"
	"encoding/json"
	"fmt"
)

// MaxMessageSize is the maximum allowed size for a single JSON-line message (4 KiB).
const MaxMessageSize = 4096

// ReadMessage reads a single JSON-line message from the buffered reader.
// Returns the message type and raw JSON bytes.
// Rejects messages larger than MaxMessageSize to prevent memory exhaustion
// attacks. The cap is enforced while reading, so an attacker sending a huge
// line without a newline cannot force unbounded buffering.
func ReadMessage(r *bufio.Reader) (msgType string, data []byte, err error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > MaxMessageSize {
			return "", nil, fmt.Errorf("message too large: %d bytes (max %d)", len(buf), MaxMessageSize)
		}
		if err == nil {
			break
		}
		if err != bufio.ErrBufferFull {
			return "", nil, err
		}
	}
	var base BaseMessage
	if err := json.Unmarshal(buf, &base); err != nil {
		return "", nil, fmt.Errorf("invalid message: %w", err)
	}
	return base.Type, buf, nil
}

// WriteMessage writes a JSON-line message to the buffered writer and flushes.
func WriteMessage(w *bufio.Writer, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	if err := w.WriteByte('\n'); err != nil {
		return err
	}
	return w.Flush()
}

// DecodeMessage decodes raw JSON bytes into the target struct.
func DecodeMessage(data []byte, target any) error {
	return json.Unmarshal(data, target)
}
