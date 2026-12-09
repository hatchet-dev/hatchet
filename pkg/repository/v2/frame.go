package v2

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// An event payload is framed as uint32 BE header length | JSON header | body. The header is the
// small part the scheduler's state machine reads (and what a wake-up carries); the body is the
// task input, output or user event body, opaque to the engine. From the tail POC
// (hack/v2tail/internal/poc/poc.go: Payload, HeaderOf, HeaderSQL).

// Frame frames a header and a body.
func Frame(header any, body []byte) ([]byte, error) {
	hb, err := json.Marshal(header)

	if err != nil {
		return nil, err
	}

	out := make([]byte, 4+len(hb)+len(body))
	binary.BigEndian.PutUint32(out, uint32(len(hb))) // nolint: gosec
	copy(out[4:], hb)
	copy(out[4+len(hb):], body)

	return out, nil
}

func headerLen(payload []byte) (int, error) {
	if len(payload) < 4 {
		return 0, fmt.Errorf("short payload")
	}

	n := int(binary.BigEndian.Uint32(payload))

	if 4+n > len(payload) {
		return 0, fmt.Errorf("bad header length %d", n)
	}

	return n, nil
}

// HeaderOf returns the header of a framed payload.
func HeaderOf(payload []byte) ([]byte, error) {
	n, err := headerLen(payload)

	if err != nil {
		return nil, err
	}

	return payload[4 : 4+n], nil
}

// BodyOf returns the body of a framed payload.
func BodyOf(payload []byte) ([]byte, error) {
	n, err := headerLen(payload)

	if err != nil {
		return nil, err
	}

	return payload[4+n:], nil
}

// HeaderSQL is the SQL projection of the header only: the framing length, then that many bytes.
// The tail read of a partition's log selects it in place of the payload.
const HeaderSQL = `substring(payload from 5 for (get_byte(payload, 0) << 24) | (get_byte(payload, 1) << 16) | (get_byte(payload, 2) << 8) | get_byte(payload, 3))`
