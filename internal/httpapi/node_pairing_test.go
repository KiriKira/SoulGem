package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %s", raw)
	}
	return body
}

// claimExtraClient pairs one more client phone under the fixture's owner.
func (f *meshFixture) claimExtraClient(t *testing.T, database *integrationDatabase, name string) PairingClaimResponse {
	t.Helper()
	code := randomToken()
	if _, err := database.db.Exec(`INSERT INTO pairing_codes(id,owner_id,role,code_hash,expires_at)
		VALUES ($1,$2,'client',$3,now()+interval '10 minutes')`, newUUID(), f.ownerID, tokenHash(code)); err != nil {
		t.Fatal("seed client code")
	}
	response := requestJSON(t, f.handler, http.MethodPost, "/v1/pairings/claim", "",
		PairingClaimRequest{PairingCode: code, DeviceName: name}, "")
	requireStatus(t, response, http.StatusOK)
	var result PairingClaimResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal("decode claim")
	}
	return result
}

var testClientKey = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 91)))

func TestPostgresGatewayMintsClientCodeForItsOwner(t *testing.T) {
	database := openIntegrationDatabase(t)
	target := pairMeshFixture(t, database)

	requireStatus(t, requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/client-code", target.client.AccessToken,
		map[string]any{}, ""), http.StatusForbidden)
	requireStatus(t, requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/client-code", "",
		map[string]any{}, ""), http.StatusUnauthorized)

	minted := requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/client-code", target.gateway.AccessToken, map[string]any{}, "")
	requireStatus(t, minted, http.StatusCreated)
	code := decodeBody(t, minted.Body.Bytes())["pairing_code"].(string)

	claimed := requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/claim", "",
		PairingClaimRequest{PairingCode: code, DeviceName: "re-paired phone"}, "")
	requireStatus(t, claimed, http.StatusOK)
	var result PairingClaimResponse
	if err := json.Unmarshal(claimed.Body.Bytes(), &result); err != nil || result.Role != "client" {
		t.Fatalf("a minted code pairs a client: %s", claimed.Body.String())
	}
	var owner string
	if err := database.db.QueryRow(`SELECT owner_id::text FROM devices WHERE id=$1`, result.DeviceID).Scan(&owner); err != nil || owner != target.ownerID {
		t.Fatal("the client joins the gateway's own owner")
	}
	requireStatus(t, requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/claim", "",
		PairingClaimRequest{PairingCode: code, DeviceName: "again"}, ""), http.StatusUnauthorized)

	for i := 1; i < nodePairingHourlyLimit; i++ {
		requireStatus(t, requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/client-code", target.gateway.AccessToken, map[string]any{}, ""), http.StatusCreated)
	}
	requireStatus(t, requestJSON(t, target.handler, http.MethodPost, "/v1/pairings/client-code", target.gateway.AccessToken,
		map[string]any{}, ""), http.StatusTooManyRequests)
}

func TestPostgresNodePairingRequestIsRelayedSealed(t *testing.T) {
	database := openIntegrationDatabase(t)
	relay := pairMeshFixture(t, database)
	other := pairMeshFixture(t, database)
	create := func(token string, body map[string]any) *httptest.ResponseRecorder {
		return requestJSON(t, relay.handler, http.MethodPost, "/v1/node-pairing-requests", token, body, "")
	}
	valid := map[string]any{"gateway_id": relay.gateway.DeviceID, "target_url": "https://node-b.example/v1",
		"target_node_id": newUUID(), "client_key": testClientKey}

	requireStatus(t, create(relay.gateway.AccessToken, valid), http.StatusForbidden)
	for _, bad := range []map[string]any{
		{"gateway_id": relay.gateway.DeviceID, "target_url": "ftp://node-b.example", "client_key": testClientKey},
		{"gateway_id": relay.gateway.DeviceID, "target_url": "https://node-b.example/v1", "client_key": "not base64!"},
		{"gateway_id": "nope", "target_url": "https://node-b.example/v1", "client_key": testClientKey},
	} {
		requireStatus(t, create(relay.client.AccessToken, bad), http.StatusBadRequest)
	}
	// Another owner's gateway is not addressable.
	requireStatus(t, create(relay.client.AccessToken, map[string]any{"gateway_id": other.gateway.DeviceID,
		"target_url": "https://node-b.example/v1", "client_key": testClientKey}), http.StatusNotFound)

	created := create(relay.client.AccessToken, valid)
	requireStatus(t, created, http.StatusCreated)
	id := decodeBody(t, created.Body.Bytes())["request_id"].(string)

	listPath := "/v1/gateways/" + relay.gateway.DeviceID + "/node-pairing-requests"
	requireStatus(t, requestJSON(t, relay.handler, http.MethodGet, listPath, relay.client.AccessToken, nil, ""), http.StatusForbidden)
	requireStatus(t, requestJSON(t, relay.handler, http.MethodGet, "/v1/gateways/"+relay.gateway.DeviceID+"/node-pairing-requests",
		other.gateway.AccessToken, nil, ""), http.StatusNotFound)
	listed := requestJSON(t, relay.handler, http.MethodGet, listPath, relay.gateway.AccessToken, nil, "")
	requireStatus(t, listed, http.StatusOK)
	items := decodeBody(t, listed.Body.Bytes())["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("one pending request: %s", listed.Body.String())
	}
	item := items[0].(map[string]any)
	if item["request_id"] != id || item["client_key"] != testClientKey || item["target_url"] != "https://node-b.example/v1" ||
		item["target_node_id"] != valid["target_node_id"] || item["client_name"] != "mesh test" {
		t.Fatalf("the gateway sees what it needs: %v", item)
	}

	status := func(token string) map[string]any {
		response := requestJSON(t, relay.handler, http.MethodGet, "/v1/node-pairing-requests/"+id, token, nil, "")
		if response.Code != http.StatusOK {
			return map[string]any{"code": float64(response.Code)}
		}
		return decodeBody(t, response.Body.Bytes())
	}
	if status(relay.client.AccessToken)["status"] != "pending" {
		t.Fatal("pending until answered")
	}
	if status(other.client.AccessToken)["code"] != float64(http.StatusNotFound) {
		t.Fatal("another owner's client cannot read the request")
	}
	second := relay.claimExtraClient(t, database, "second phone")
	if status(second.AccessToken)["code"] != float64(http.StatusNotFound) {
		t.Fatal("another phone of the same owner cannot read the request")
	}

	resultPath := listPath + "/" + id + "/result"
	requireStatus(t, requestJSON(t, relay.handler, http.MethodPost, resultPath, relay.gateway.AccessToken,
		map[string]any{"sealed_code": "x", "failure": "node_unknown"}, ""), http.StatusBadRequest)
	requireStatus(t, requestJSON(t, relay.handler, http.MethodPost, resultPath, relay.gateway.AccessToken,
		map[string]any{"sealed_code": "sealed-ciphertext"}, ""), http.StatusOK)
	requireStatus(t, requestJSON(t, relay.handler, http.MethodPost, resultPath, relay.gateway.AccessToken,
		map[string]any{"failure": "node_unknown"}, ""), http.StatusConflict)
	answered := status(relay.client.AccessToken)
	if answered["status"] != "fulfilled" || answered["sealed_code"] != "sealed-ciphertext" {
		t.Fatalf("the client receives the sealed code: %v", answered)
	}
	if items := decodeBody(t, requestJSON(t, relay.handler, http.MethodGet, listPath, relay.gateway.AccessToken, nil, "").Body.Bytes())["items"].([]any); len(items) != 0 {
		t.Fatal("an answered request is no longer listed")
	}

	// A failure is relayed as a code, and an expired request reads as expired.
	failed := decodeBody(t, create(relay.client.AccessToken, valid).Body.Bytes())["request_id"].(string)
	requireStatus(t, requestJSON(t, relay.handler, http.MethodPost, listPath+"/"+failed+"/result", relay.gateway.AccessToken,
		map[string]any{"failure": "node_unreachable"}, ""), http.StatusOK)
	expired := decodeBody(t, create(relay.client.AccessToken, valid).Body.Bytes())["request_id"].(string)
	if _, err := database.db.Exec(`UPDATE node_pairing_requests SET expires_at=now()-interval '1 second' WHERE id=$1`, expired); err != nil {
		t.Fatal("expire request")
	}
	id = expired
	if status(relay.client.AccessToken)["status"] != "expired" {
		t.Fatal("an unanswered request expires")
	}
	requireStatus(t, requestJSON(t, relay.handler, http.MethodPost, listPath+"/"+expired+"/result", relay.gateway.AccessToken,
		map[string]any{"sealed_code": "late"}, ""), http.StatusConflict)

	// Five requests an hour per phone.
	for i := 3; i < nodePairingHourlyLimit; i++ {
		requireStatus(t, create(relay.client.AccessToken, valid), http.StatusCreated)
	}
	requireStatus(t, create(relay.client.AccessToken, valid), http.StatusTooManyRequests)
}

func TestPostgresCapabilitiesNameTheNode(t *testing.T) {
	database := openIntegrationDatabase(t)
	read := func() map[string]any {
		return decodeBody(t, requestJSON(t, New(database.db, nil).Handler(), http.MethodGet, "/v1/capabilities", "", nil, "").Body.Bytes())
	}
	first, again := read(), read()
	id, _ := first["node_id"].(string)
	if !validUUID(id) || again["node_id"] != id || first["node_pairing_v1"] != true {
		t.Fatalf("a stable node_id and node_pairing_v1 are advertised: %v %v", first, again)
	}
}

func TestPostgresRepairedPhoneRetiresItsLostPairing(t *testing.T) {
	database := openIntegrationDatabase(t)
	f := pairMeshFixture(t, database)
	handler := NewWithOptions(database.db, nil, Options{Push: &fakePush{}}).Handler()
	f.handler = handler
	other := f.claimExtraClient(t, database, "another phone")
	register := func(token, endpoint string) {
		requireStatus(t, requestJSON(t, handler, http.MethodPut, "/v1/devices/self/push-endpoint", token,
			map[string]string{"endpoint": endpoint}, ""), http.StatusOK)
	}
	register(f.client.AccessToken, "https://relay.example/v1/w/phone-one")
	register(other.AccessToken, "https://relay.example/v1/w/phone-two")

	// The same phone pairs again (its old credentials were lost) and registers its endpoint.
	repaired := f.claimExtraClient(t, database, "mesh test")
	register(repaired.AccessToken, "https://relay.example/v1/w/phone-one")

	state := func(id string) string {
		var value string
		if err := database.db.QueryRow(`SELECT state FROM devices WHERE id=$1`, id).Scan(&value); err != nil {
			t.Fatal("read device state")
		}
		return value
	}
	if state(f.client.DeviceID) != "revoked" {
		t.Fatal("the lost pairing of the same phone is retired")
	}
	if state(other.DeviceID) != "active" || state(repaired.DeviceID) != "active" {
		t.Fatal("other phones and the new pairing stay")
	}
	var endpoints int
	if err := database.db.QueryRow(`SELECT count(*) FROM push_endpoints WHERE endpoint='https://relay.example/v1/w/phone-one'`).Scan(&endpoints); err != nil || endpoints != 1 {
		t.Fatal("the phone is woken once, through its new pairing")
	}
	requireStatus(t, requestJSON(t, handler, http.MethodGet, "/v1/gateways", f.client.AccessToken, nil, ""), http.StatusUnauthorized)
}
