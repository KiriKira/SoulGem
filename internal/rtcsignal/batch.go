package rtcsignal

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"unicode/utf8"
)

// BatchVersion is the trickle-ICE batch frame (rtc_signal_batch_v1). It is an
// envelope only: every item becomes the exact v1 candidate or
// end_of_candidates command a client could have sent alone, is validated by
// DecodeCommand, keeps its own operation_id and sequence, and counts against
// the same per-leg limits. A batch commits all of its items or none.
const BatchVersion = 2

// MaxBatchItems bounds one batch well inside MaxFrameBytes.
const MaxBatchItems = 32

// DecodeBatch reads a version 2 frame:
//
//	{"version":2,"call_id","leg_id","attempt_id","generation",
//	 "items":[{"operation_id","kind":"candidate","ice":{...}} ...,
//	          {"operation_id","kind":"end_of_candidates"}]}
//
// Items run in order; end_of_candidates may only be last. As in v1, duplicate
// keys and nulls are rejected and the only array allowed is items.
func DecodeBatch(data []byte) ([]Command, error) {
	if len(data) == 0 || len(data) > MaxFrameBytes || !utf8.Valid(data) {
		return nil, ErrInvalid
	}
	fields, err := batchFields(data)
	if err != nil {
		return nil, err
	}
	for key := range fields {
		switch key {
		case "version", "call_id", "leg_id", "attempt_id", "generation", "items":
		default:
			return nil, ErrInvalid
		}
	}
	for _, name := range []string{"version", "call_id", "leg_id", "attempt_id", "generation", "items"} {
		if _, ok := fields[name]; !ok {
			return nil, ErrInvalid
		}
	}
	if string(bytes.TrimSpace(fields["version"])) != "2" {
		return nil, ErrInvalid
	}
	var items []json.RawMessage
	if err := json.Unmarshal(fields["items"], &items); err != nil || len(items) == 0 || len(items) > MaxBatchItems {
		return nil, ErrInvalid
	}
	commands := make([]Command, 0, len(items))
	seen := map[string]bool{}
	for index, raw := range items {
		if err := uniqueKeys(json.NewDecoder(bytes.NewReader(raw))); err != nil {
			return nil, ErrInvalid
		}
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, ErrInvalid
		}
		for key := range item {
			if key != "operation_id" && key != "kind" && key != "ice" {
				return nil, ErrInvalid
			}
		}
		// The item is exactly the v1 command it stands for.
		single := map[string]json.RawMessage{"version": json.RawMessage("1"), "revision": json.RawMessage("0")}
		for _, key := range []string{"call_id", "leg_id", "attempt_id", "generation"} {
			single[key] = fields[key]
		}
		for key, value := range item {
			single[key] = value
		}
		frame, err := json.Marshal(single)
		if err != nil {
			return nil, ErrInvalid
		}
		command, err := DecodeCommand(frame)
		if err != nil {
			return nil, err
		}
		if command.Kind != Candidate && command.Kind != EndCandidates ||
			command.Kind == EndCandidates && index != len(items)-1 || seen[command.OperationID] {
			return nil, ErrInvalid
		}
		seen[command.OperationID] = true
		commands = append(commands, command)
	}
	return commands, nil
}

// batchFields walks the top level like uniqueKeys, allowing one array: items,
// whose elements are objects checked individually.
func batchFields(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, ErrInvalid
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, ErrInvalid
		}
		if _, dup := fields[key]; dup {
			return nil, ErrInvalid
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, ErrInvalid
		}
		trimmed := bytes.TrimSpace(value)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] == '{' ||
			(trimmed[0] == '[') != (key == "items") ||
			trimmed[0] == '"' && !validUnicodeEscapes(trimmed) {
			return nil, ErrInvalid
		}
		fields[key] = value
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, ErrInvalid
	}
	return fields, nil
}

// ApplyBatch commits every command of one leg's batch in one transaction, in
// order, or none of them. Each keeps its own deduplication receipt, so a retry
// (even regrouped into different batches) re-applies nothing. duplicate is
// true only when every command was already committed.
func (s *Service) ApplyBatch(ctx context.Context, p Principal, legID string, commands []Command) ([]Ack, bool, error) {
	if len(commands) == 0 {
		return nil, false, ErrInvalid
	}
	var acks []Ack
	duplicate := true
	err := s.repository.Update(ctx, p, legID, func(l Leg) (Leg, error) {
		acks, duplicate = acks[:0], true
		now := s.now()
		for _, c := range commands {
			if c.LegID != legID {
				return Leg{}, ErrInvalid
			}
			transition, err := l.Apply(p, c, now)
			if err != nil {
				return Leg{}, err
			}
			l = transition.Leg
			acks = append(acks, transition.Ack)
			duplicate = duplicate && transition.Duplicate
		}
		return l, nil
	})
	if err != nil {
		return nil, false, err
	}
	return acks, duplicate, nil
}
