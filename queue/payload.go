package queue

import (
	"encoding/json"
	"fmt"
	"time"
)

// now is replaceable in tests.
var now = func() time.Time { return time.Now() }

// payload is the envelope stored in the driver. The job's own fields live in
// Data, so the worker can rebuild the job from its registered name without
// relying on the order in which jobs were registered.
type payload struct {
	Version      int             `json:"version"`
	ID           JobID           `json:"id"`
	Job          string          `json:"job"`
	Data         json.RawMessage `json:"data"`
	DispatchedAt int64           `json:"dispatched_at"`
	TraceID      string          `json:"trace_id,omitempty"`
	// Headers carries the cross-process trace context written by the
	// Propagator, for example a W3C traceparent. It stays empty when no
	// propagator is configured and does not affect compatibility.
	Headers map[string]string `json:"headers,omitempty"`
}

func newPayload(id JobID, name string, data json.RawMessage, traceID string) *payload {
	return &payload{
		Version:      payloadVersion,
		ID:           id,
		Job:          name,
		Data:         data,
		DispatchedAt: now().Unix(),
		TraceID:      traceID,
		Headers:      make(map[string]string, 2),
	}
}

func (p *payload) encode() ([]byte, error) {
	data, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("queue: encode message: %w", err)
	}
	return data, nil
}

func decodePayload(data []byte) (*payload, error) {
	var p payload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, &UndecodableError{Err: err}
	}
	if p.Version != payloadVersion {
		return nil, &UndecodableError{
			Job: p.Job,
			Err: fmt.Errorf("unsupported message version %d (supported: %d)", p.Version, payloadVersion),
		}
	}
	if p.Job == "" {
		return nil, &UndecodableError{Err: fmt.Errorf("message has no job name")}
	}
	if p.ID == "" {
		return nil, &UndecodableError{Job: p.Job, Err: fmt.Errorf("message has no job ID")}
	}
	return &p, nil
}
