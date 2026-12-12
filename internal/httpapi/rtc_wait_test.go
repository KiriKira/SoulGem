package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kirikira/gsm2sip-server/internal/rtcsignal"
)

type rtcTimedRead struct {
	state   rtcHTTPState
	status  int
	elapsed time.Duration
}

func rtcLongRead(api *Server, token, path string) <-chan rtcTimedRead {
	done := make(chan rtcTimedRead, 1)
	go func() {
		start := time.Now()
		reply := requestJSONNoTest(api.Handler(), "GET", path, token)
		var out rtcTimedRead
		out.status = reply.Code
		out.elapsed = time.Since(start)
		_ = json.Unmarshal(reply.Body.Bytes(), &out.state)
		done <- out
	}()
	return done
}

func rtcAwait(t *testing.T, done <-chan rtcTimedRead) rtcTimedRead {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(10 * time.Second):
		t.Fatal("long-polled read never returned")
	}
	return rtcTimedRead{}
}

func legWaitPath(legID string, after int64, waitMS int, extra string) string {
	return "/v1/rtc/legs/" + legID + "?after=" + strconv.FormatInt(after, 10) + "&wait_ms=" + strconv.Itoa(waitMS) + extra
}

func TestRTCLegLongPollWakesOnThePeersCommand(t *testing.T) {
	_, f, api, callID := rtcFixture(t, "outgoing")
	rtcRegister(t, api, f.gatewayToken)
	admission := rtcSelect(t, api, f.clientToken, callID)
	b := admission.Binding
	start := rtcRead(t, api, f.gatewayToken, b.LegID, 200).State.Snapshot.Revision
	done := rtcLongRead(api, f.gatewayToken, legWaitPath(b.LegID, start, 5000, ""))
	time.Sleep(150 * time.Millisecond)
	rtcPost(t, api, f.clientToken, rtcCommand(b, rtcsignal.Offer, start), 200)
	out := rtcAwait(t, done)
	if out.status != 200 || len(out.state.State.Signals) != 1 || out.state.State.Signals[0].Kind != rtcsignal.Offer {
		t.Fatalf("long-poll did not deliver the offer: status=%d signals=%v", out.status, out.state.State.Signals)
	}
	if out.elapsed > 2*time.Second {
		t.Fatalf("long-poll waited %v after the offer committed", out.elapsed)
	}
}

func TestRTCLegLongPollReturnsUnchangedAtItsDeadline(t *testing.T) {
	_, f, api, callID := rtcFixture(t, "outgoing")
	rtcRegister(t, api, f.gatewayToken)
	b := rtcSelect(t, api, f.clientToken, callID).Binding
	start := rtcRead(t, api, f.gatewayToken, b.LegID, 200).State.Snapshot.Revision
	out := rtcAwait(t, rtcLongRead(api, f.gatewayToken, legWaitPath(b.LegID, start, 400, "")))
	if out.status != 200 || out.state.State.Snapshot.Revision != start || out.elapsed < 400*time.Millisecond {
		t.Fatalf("status=%d revision=%d (want %d) after %v", out.status, out.state.State.Snapshot.Revision, start, out.elapsed)
	}
	// A reader already behind the leg is answered at once.
	out = rtcAwait(t, rtcLongRead(api, f.gatewayToken, legWaitPath(b.LegID, start-1, 5000, "")))
	if out.status != 200 || out.elapsed > 2*time.Second {
		t.Fatalf("stale reader waited %v", out.elapsed)
	}
	if api.rtc.waits.size() != 0 {
		t.Fatalf("%d wait keys left behind", api.rtc.waits.size())
	}
}

// The re-check also covers a change this process was never told about, as
// when another API replica commits it.
func TestRTCLegLongPollEndsWhenCellularActiveDiffersEvenWithoutALocalWake(t *testing.T) {
	database, f, api, callID := rtcFixture(t, "outgoing")
	rtcRegister(t, api, f.gatewayToken)
	b := rtcSelect(t, api, f.clientToken, callID).Binding
	start := rtcRead(t, api, f.clientToken, b.LegID, 200).State.Snapshot.Revision
	done := rtcLongRead(api, f.clientToken, legWaitPath(b.LegID, start, 5000, "&active=0"))
	time.Sleep(150 * time.Millisecond)
	if _, err := database.db.Exec(`UPDATE rtc_media_sessions SET cellular_active=true WHERE leg_id=$1`, b.LegID); err != nil {
		t.Fatal(err)
	}
	out := rtcAwait(t, done)
	if out.status != 200 || !out.state.CellularActive || out.elapsed > 2*time.Second {
		t.Fatalf("status=%d active=%v after %v", out.status, out.state.CellularActive, out.elapsed)
	}
	// Once seen, active=1 waits for a revision again.
	out = rtcAwait(t, rtcLongRead(api, f.clientToken, legWaitPath(b.LegID, out.state.State.Snapshot.Revision, 300, "&active=1")))
	if out.status != 200 || out.elapsed < 300*time.Millisecond {
		t.Fatalf("an unchanged active leg returned after %v", out.elapsed)
	}
}

func TestRTCLegLongPollRejectsMalformedParametersAndStillAuthorizes(t *testing.T) {
	_, f, api, callID := rtcFixture(t, "outgoing")
	rtcRegister(t, api, f.gatewayToken)
	b := rtcSelect(t, api, f.clientToken, callID).Binding
	for _, query := range []string{"?wait_ms=x&after=1", "?wait_ms=1000&after=-1", "?wait_ms=-5&after=1", "?wait_ms=1000&after=1&active=2", "?wait_ms=600001&after=1"} {
		requireStatus(t, requestJSON(t, api.Handler(), "GET", "/v1/rtc/legs/"+b.LegID+query, f.clientToken, nil, ""), 400)
	}
	// A wait never lets another gateway read the leg.
	start := time.Now()
	requireStatus(t, requestJSON(t, api.Handler(), "GET", legWaitPath(b.LegID, 1000, 5000, ""), f.otherGatewayToken, nil, ""), 403)
	if time.Since(start) > 2*time.Second {
		t.Fatal("an unauthorized reader was held open")
	}
	// wait_ms without after is an ordinary read.
	if out := rtcAwait(t, rtcLongRead(api, f.clientToken, "/v1/rtc/legs/"+b.LegID+"?wait_ms=5000")); out.status != 200 || out.elapsed > 2*time.Second {
		t.Fatalf("wait without after: status=%d after %v", out.status, out.elapsed)
	}
}

func TestRTCMediaLongPollWakesTheGatewayWhenTheHostSelects(t *testing.T) {
	_, f, api, callID := rtcFixture(t, "incoming")
	rtcRegister(t, api, f.gatewayToken)
	path := "/v1/calls/" + callID + "/media"
	pending := requestJSON(t, api.Handler(), "GET", path+"?wait_ms=300", f.gatewayToken, nil, "")
	requireStatus(t, pending, 200)
	if !jsonHas(pending.Body.Bytes(), "media_transport", "pending") {
		t.Fatalf("media before selection: %s", pending.Body.String())
	}
	done := make(chan []byte, 1)
	began := time.Now()
	go func() {
		done <- requestJSONNoTest(api.Handler(), "GET", path+"?wait_ms=5000", f.gatewayToken).Body.Bytes()
	}()
	time.Sleep(150 * time.Millisecond)
	selected := rtcSelect(t, api, f.clientToken, callID)
	var body []byte
	select {
	case body = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("media long-poll never returned")
	}
	var admission rtcAdmission
	if err := json.Unmarshal(body, &admission); err != nil || admission.Binding != selected.Binding {
		t.Fatalf("gateway admission %s", body)
	}
	if time.Since(began) > 2*time.Second {
		t.Fatal("gateway waited after the host selected")
	}
	requireStatus(t, requestJSON(t, api.Handler(), "GET", path+"?wait_ms=soon", f.gatewayToken, nil, ""), 400)
}

func TestRTCWaitersReleaseKeysAndWakeEveryWatcher(t *testing.T) {
	w := newRTCWaiters()
	a, releaseA := w.watch("leg:x")
	b, releaseB := w.watch("leg:x")
	w.notify("leg:x")
	for _, ch := range []<-chan struct{}{a, b} {
		select {
		case <-ch:
		default:
			t.Fatal("a watcher was not woken")
		}
	}
	c, releaseC := w.watch("leg:x")
	releaseA()
	releaseB()
	select {
	case <-c:
		t.Fatal("an old notify woke a new watcher")
	default:
	}
	releaseC()
	w.notify("leg:y")
	if w.size() != 0 {
		t.Fatalf("%d keys left", w.size())
	}
}

// requestJSONNoTest is requestJSON for a goroutine, where t.Fatal must not run.
func requestJSONNoTest(handler http.Handler, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func jsonHas(body []byte, key, value string) bool {
	var fields map[string]any
	return json.Unmarshal(body, &fields) == nil && fields[key] == value
}

func requestJSONNoTestBody(api *Server, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	api.Handler().ServeHTTP(response, req)
	return response
}
