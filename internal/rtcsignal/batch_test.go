package rtcsignal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func batchFrame(items ...string) []byte {
	return []byte(`{"version":2,"call_id":"call","leg_id":"leg","attempt_id":"attempt","generation":1,"items":[` + strings.Join(items, ",") + `]}`)
}
func candidateItem(id string) string {
	return `{"operation_id":"` + id + `","kind":"candidate","ice":{"candidate":"candidate:1 1 UDP 1 192.0.2.1 1234 typ host","sdp_mid":"0","sdp_mline_index":0}}`
}
func endItem(id string) string { return `{"operation_id":"` + id + `","kind":"end_of_candidates"}` }

func TestBatchItemsAreExactlyTheV1CommandsTheyStandFor(t *testing.T) {
	commands, err := DecodeBatch(batchFrame(candidateItem("c1"), candidateItem("c2"), endItem("eoc")))
	if err != nil || len(commands) != 3 {
		t.Fatal(err)
	}
	single, err := DecodeCommand([]byte(`{"version":1,"call_id":"call","leg_id":"leg","attempt_id":"attempt","operation_id":"c1","generation":1,"revision":0,"kind":"candidate","ice":{"candidate":"candidate:1 1 UDP 1 192.0.2.1 1234 typ host","sdp_mid":"0","sdp_mline_index":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(commands[0])
	b, _ := json.Marshal(single)
	if string(a) != string(b) || commands[2].Kind != EndCandidates {
		t.Fatalf("batch item %s differs from v1 %s", a, b)
	}
}

func TestBatchFramesAreClosed(t *testing.T) {
	many := make([]string, MaxBatchItems+1)
	for i := range many {
		many[i] = candidateItem(fmt.Sprintf("c%d", i))
	}
	for name, frame := range map[string][]byte{
		"empty":            batchFrame(),
		"too many":         batchFrame(many...),
		"offer":            batchFrame(`{"operation_id":"o","kind":"offer","sdp":"v=0"}`),
		"close":            batchFrame(`{"operation_id":"x","kind":"close"}`),
		"eoc not last":     batchFrame(endItem("eoc"), candidateItem("c1")),
		"repeated op":      batchFrame(candidateItem("c1"), candidateItem("c1")),
		"item revision":    batchFrame(`{"operation_id":"c","kind":"candidate","revision":0,"ice":{"candidate":"candidate:1","sdp_mid":"0","sdp_mline_index":0}}`),
		"item scope":       batchFrame(`{"operation_id":"c","kind":"candidate","leg_id":"other","ice":{"candidate":"candidate:1","sdp_mid":"0","sdp_mline_index":0}}`),
		"duplicate key":    []byte(`{"version":2,"version":2,"call_id":"call","leg_id":"leg","attempt_id":"attempt","generation":1,"items":[` + candidateItem("c1") + `]}`),
		"item dup key":     batchFrame(`{"operation_id":"a","operation_id":"b","kind":"end_of_candidates"}`),
		"extra field":      []byte(`{"version":2,"call_id":"call","leg_id":"leg","attempt_id":"attempt","generation":1,"revision":0,"items":[` + candidateItem("c1") + `]}`),
		"v1 version":       []byte(`{"version":1,"call_id":"call","leg_id":"leg","attempt_id":"attempt","generation":1,"items":[` + candidateItem("c1") + `]}`),
		"items not array":  []byte(`{"version":2,"call_id":"call","leg_id":"leg","attempt_id":"attempt","generation":1,"items":{}}`),
		"array elsewhere":  []byte(`{"version":2,"call_id":["call"],"leg_id":"leg","attempt_id":"attempt","generation":1,"items":[` + candidateItem("c1") + `]}`),
		"null item":        batchFrame(`null`),
		"bad ice":          batchFrame(`{"operation_id":"c","kind":"candidate","ice":{"candidate":"a\nb","sdp_mid":"0","sdp_mline_index":0}}`),
		"trailing content": append(batchFrame(candidateItem("c1")), []byte(`{}`)...),
	} {
		if _, err := DecodeBatch(frame); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBatchCommitsAllItemsOrNoneAndRetriesRegroupSafely(t *testing.T) {
	l := negotiated(t)
	repository := &testRepository{leg: l}
	service, _ := NewService(repository, func() time.Time { return epoch.Add(2 * time.Second) })
	ctx := context.Background()
	decode := func(items ...string) []Command {
		commands, err := DecodeBatch(batchFrame(items...))
		if err != nil {
			t.Fatal(err)
		}
		return commands
	}
	start := repository.leg.revision
	acks, duplicate, err := service.ApplyBatch(ctx, client, "leg", decode(candidateItem("c1"), candidateItem("c2")))
	if err != nil || duplicate || len(acks) != 2 || acks[0].Revision != start+1 || acks[1].Revision != start+2 {
		t.Fatalf("acks %+v duplicate %v err %v", acks, duplicate, err)
	}
	// A retry regrouped with one new item applies only the new one.
	acks, duplicate, err = service.ApplyBatch(ctx, client, "leg", decode(candidateItem("c1"), candidateItem("c2"), candidateItem("c3")))
	if err != nil || duplicate || acks[0].Revision != start+1 || acks[2].Revision != start+3 || repository.leg.revision != start+3 {
		t.Fatalf("regrouped retry: %+v %v %v", acks, duplicate, err)
	}
	if _, duplicate, _ = service.ApplyBatch(ctx, client, "leg", decode(candidateItem("c3"))); !duplicate {
		t.Fatal("a fully committed batch was not reported as a duplicate")
	}
	signals, err := repository.leg.Pending(gateway, epoch.Add(2*time.Second))
	if got := kinds(signals); err != nil || len(got) != 4 || got[0] != Offer || got[1] != Candidate || got[3] != Candidate {
		t.Fatalf("gateway sees %v: %v", got, err)
	}
	// One refused item (here past the candidate limit) refuses the whole batch.
	repository.leg.candidates[0] = MaxCandidates - 1
	before := repository.leg.revision
	if _, _, err = service.ApplyBatch(ctx, client, "leg", decode(candidateItem("c4"), candidateItem("c5"))); !errors.Is(err, ErrLimit) {
		t.Fatalf("over-limit batch: %v", err)
	}
	if repository.leg.revision != before || repository.leg.candidates[0] != MaxCandidates-1 {
		t.Fatal("a refused batch committed some items")
	}
	// The same operation_id with different content is still a conflict.
	changed := decode(candidateItem("c1"))
	changed[0].ICE.SDPMLineIndex = 1
	if _, _, err = service.ApplyBatch(ctx, client, "leg", changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting replay: %v", err)
	}
}
