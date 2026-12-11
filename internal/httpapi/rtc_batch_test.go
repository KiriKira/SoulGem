package httpapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kirikira/gsm2sip-server/internal/rtcsignal"
)

func rtcBatchBody(b rtcsignal.Binding, items ...string) string {
	return fmt.Sprintf(`{"version":2,"call_id":%q,"leg_id":%q,"attempt_id":%q,"generation":1,"items":[%s]}`, b.CallID, b.LegID, b.AttemptID, strings.Join(items, ","))
}
func rtcBatchCandidate(id string, port int) string {
	return fmt.Sprintf(`{"operation_id":%q,"kind":"candidate","ice":{"candidate":"candidate:1 1 UDP 1 192.0.2.1 %d typ host","sdp_mid":"0","sdp_mline_index":0}}`, id, port)
}
func rtcPostRaw(t *testing.T, api *Server, token, legID, body string, status int) map[string]json.RawMessage {
	t.Helper()
	reply := requestJSONNoTestBody(api, "/v1/rtc/legs/"+legID, token, body)
	if reply.Code != status {
		t.Fatalf("status %d (want %d): %s", reply.Code, status, reply.Body.String())
	}
	var out map[string]json.RawMessage
	_ = json.Unmarshal(reply.Body.Bytes(), &out)
	return out
}

func TestRTCSignalBatchRelaysEveryCandidateWithItsOwnSequence(t *testing.T) {
	_, f, api, callID := rtcFixture(t, "outgoing")
	rtcRegister(t, api, f.gatewayToken)
	b := rtcSelect(t, api, f.clientToken, callID).Binding
	host := rtcRead(t, api, f.clientToken, b.LegID, 200)
	rtcPost(t, api, f.clientToken, rtcCommand(b, rtcsignal.Offer, host.State.Snapshot.Revision), 200)
	before := rtcRead(t, api, f.clientToken, b.LegID, 200).State.Snapshot.Revision
	ids := []string{newUUID(), newUUID(), newUUID()}
	body := rtcBatchBody(b, rtcBatchCandidate(ids[0], 1000), rtcBatchCandidate(ids[1], 1001),
		fmt.Sprintf(`{"operation_id":%q,"kind":"end_of_candidates"}`, ids[2]))
	reply := rtcPostRaw(t, api, f.clientToken, b.LegID, body, 200)
	var acks []rtcsignal.Ack
	var last rtcsignal.Ack
	if json.Unmarshal(reply["acks"], &acks) != nil || json.Unmarshal(reply["ack"], &last) != nil || len(acks) != 3 ||
		acks[0].Revision != before+1 || last.Revision != before+3 || string(reply["duplicate"]) != "false" {
		t.Fatalf("batch reply %v", reply)
	}
	gateway := rtcRead(t, api, f.gatewayToken, b.LegID, 200)
	var kinds []rtcsignal.Kind
	for _, signal := range gateway.State.Signals {
		kinds = append(kinds, signal.Kind)
	}
	if fmt.Sprint(kinds) != "[offer candidate candidate end_of_candidates]" || gateway.State.Signals[3].Sequence != before+3 {
		t.Fatalf("gateway signals %v", kinds)
	}
	// A network retry is answered with the original ACKs.
	if again := rtcPostRaw(t, api, f.clientToken, b.LegID, body, 200); string(again["duplicate"]) != "true" || string(again["ack"]) != string(reply["ack"]) {
		t.Fatalf("retry %v", again)
	}
	// After end_of_candidates nothing more is accepted, batched or not.
	rtcPostRaw(t, api, f.clientToken, b.LegID, rtcBatchBody(b, rtcBatchCandidate(newUUID(), 1002)), 409)
	// Malformed batches are refused whole.
	rtcPostRaw(t, api, f.gatewayToken, b.LegID, rtcBatchBody(b), 400)
	rtcPostRaw(t, api, f.gatewayToken, b.LegID, strings.Replace(rtcBatchBody(b, rtcBatchCandidate(newUUID(), 1)), b.LegID, newUUID(), 1), 400)
}
