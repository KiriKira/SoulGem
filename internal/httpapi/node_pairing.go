package httpapi

// Remote re-pairing of a node (node_pairing_v1).
//
// A phone that lost its pairing with one node asks its gateway, through a
// node both still use (the relay), for a new client pairing code on the lost
// node (the target). The gateway mints the code on the target with its own
// gateway credentials and returns it sealed to a one-time public key of the
// phone, so the relay only ever stores ciphertext. Nobody needs to touch the
// gateway or the target server.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	nodePairingRequestTTL = 5 * time.Minute
	// A request per client and a code per gateway at most this often in an hour.
	nodePairingHourlyLimit = 5
	gatewayClientCodeTTL   = 10 * time.Minute
	nodePairingBodyLimit   = 8192
)

var nodePairingFailure = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)

type nodePairingCreate struct {
	GatewayID    string `json:"gateway_id"`
	TargetURL    string `json:"target_url"`
	TargetNodeID string `json:"target_node_id,omitempty"`
	ClientKey    string `json:"client_key"`
}

type nodePairingResult struct {
	SealedCode string `json:"sealed_code,omitempty"`
	Failure    string `json:"failure,omitempty"`
}

// nodeID is this server's stable identity, created on first use. Empty while
// the database cannot be read; callers then leave it out.
func (s *Server) nodeID(ctx context.Context) string {
	s.nodeIDMu.Lock()
	defer s.nodeIDMu.Unlock()
	if s.nodeIDValue != "" || s.db == nil {
		return s.nodeIDValue
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO server_identity(singleton,node_id) VALUES (true,$1) ON CONFLICT DO NOTHING`, newUUID()); err != nil {
		return ""
	}
	var id string
	if err := s.db.QueryRowContext(ctx, `SELECT node_id::text FROM server_identity WHERE singleton`).Scan(&id); err != nil {
		return ""
	}
	s.nodeIDValue = id
	return id
}

func validNodeURL(value string) bool {
	if value == "" || len(value) > 2048 {
		return false
	}
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != "" &&
		parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func validClientKey(value string) bool {
	if value == "" || len(value) > 512 {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	return err == nil && len(decoded) >= 32 && len(decoded) <= 256
}

// createNodePairingRequest is POST /v1/node-pairing-requests (client).
func (s *Server) createNodePairingRequest(w http.ResponseWriter, r *http.Request, principal Principal) {
	if principal.Role != "client" {
		writeError(w, http.StatusForbidden, "CLIENT_REQUIRED", "Only a client can ask for a node to be paired again.", false)
		return
	}
	var request nodePairingCreate
	if !decodeOrError(w, r, &request, nodePairingBodyLimit) {
		return
	}
	request.GatewayID = strings.ToLower(strings.TrimSpace(request.GatewayID))
	request.TargetNodeID = strings.ToLower(strings.TrimSpace(request.TargetNodeID))
	if !validUUID(request.GatewayID) || !validNodeURL(request.TargetURL) || !validClientKey(request.ClientKey) ||
		(request.TargetNodeID != "" && !validUUID(request.TargetNodeID)) {
		writeError(w, http.StatusBadRequest, "INVALID_NODE_PAIRING_REQUEST", "gateway_id, target_url and client_key are required and must be valid.", false)
		return
	}
	tx, err := beginDurable(r.Context(), s.db)
	if err != nil {
		writeDBUnavailable(w)
		return
	}
	defer tx.Rollback()
	var gatewayActive bool
	if err := tx.QueryRowContext(r.Context(), `
		SELECT EXISTS(SELECT 1 FROM devices d JOIN gateways g ON g.device_id=d.id
			WHERE d.id=$1 AND d.owner_id=$2 AND d.state='active')`, request.GatewayID, principal.OwnerID).Scan(&gatewayActive); err != nil {
		writeDBUnavailable(w)
		return
	}
	if !gatewayActive {
		writeNotFound(w)
		return
	}
	// Serialize a client's requests so the hourly limit holds under concurrency.
	if _, err := tx.ExecContext(r.Context(), `SELECT 1 FROM devices WHERE id=$1 FOR UPDATE`, principal.DeviceID); err != nil {
		writeDBUnavailable(w)
		return
	}
	var recent int
	if err := tx.QueryRowContext(r.Context(), `
		SELECT count(*) FROM node_pairing_requests WHERE client_device_id=$1 AND created_at > now()-interval '1 hour'`,
		principal.DeviceID).Scan(&recent); err != nil {
		writeDBUnavailable(w)
		return
	}
	if recent >= nodePairingHourlyLimit {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many re-pairing requests; try again later.", false)
		return
	}
	id := newUUID()
	expires := s.now().UTC().Add(nodePairingRequestTTL)
	var targetNode any
	if request.TargetNodeID != "" {
		targetNode = request.TargetNodeID
	}
	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO node_pairing_requests(id,owner_id,client_device_id,gateway_id,target_url,target_node_id,client_key,status,expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'pending',$8)`,
		id, principal.OwnerID, principal.DeviceID, request.GatewayID, request.TargetURL, targetNode, request.ClientKey, expires); err != nil {
		writeDBUnavailable(w)
		return
	}
	if err := tx.Commit(); err != nil {
		writeDBUnavailable(w)
		return
	}
	s.kickWake()
	writeJSON(w, http.StatusCreated, map[string]any{"request_id": id, "status": "pending", "expires_at": expires.Format(time.RFC3339)})
}

// getNodePairingRequest is GET /v1/node-pairing-requests/{request_id}, for the requesting client only.
func (s *Server) getNodePairingRequest(w http.ResponseWriter, r *http.Request, principal Principal) {
	id := strings.ToLower(r.PathValue("request_id"))
	if principal.Role != "client" || !validUUID(id) {
		writeNotFound(w)
		return
	}
	var status string
	var sealed, failure sql.NullString
	var expires time.Time
	err := s.db.QueryRowContext(r.Context(), `
		SELECT status, sealed_code, failure, expires_at FROM node_pairing_requests
		WHERE id=$1 AND client_device_id=$2 AND owner_id=$3`, id, principal.DeviceID, principal.OwnerID).
		Scan(&status, &sealed, &failure, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		writeNotFound(w)
		return
	}
	if err != nil {
		writeDBUnavailable(w)
		return
	}
	if status == "pending" && !expires.After(s.now()) {
		status = "expired"
	}
	body := map[string]any{"request_id": id, "status": status, "expires_at": expires.UTC().Format(time.RFC3339)}
	if sealed.Valid {
		body["sealed_code"] = sealed.String
	}
	if failure.Valid {
		body["failure"] = failure.String
	}
	writeJSON(w, http.StatusOK, body)
}

// listGatewayNodePairingRequests is GET /v1/gateways/{gateway_id}/node-pairing-requests.
func (s *Server) listGatewayNodePairingRequests(w http.ResponseWriter, r *http.Request, principal Principal) {
	if !ownsGatewayPath(w, r, principal) {
		return
	}
	if principal.Role != "gateway" {
		writeError(w, http.StatusForbidden, "GATEWAY_REQUIRED", "Only the paired gateway can read its re-pairing requests.", false)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT q.id::text, q.target_url, q.target_node_id, q.client_key, d.name, q.expires_at
		FROM node_pairing_requests q JOIN devices d ON d.id=q.client_device_id
		WHERE q.gateway_id=$1 AND q.owner_id=$2 AND q.status='pending' AND q.expires_at>now() AND d.state='active'
		ORDER BY q.created_at LIMIT 20`, principal.DeviceID, principal.OwnerID)
	if err != nil {
		writeDBUnavailable(w)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, target, key, name string
		var node sql.NullString
		var expires time.Time
		if err := rows.Scan(&id, &target, &node, &key, &name, &expires); err != nil {
			writeDBUnavailable(w)
			return
		}
		item := map[string]any{"request_id": id, "target_url": target, "client_key": key, "client_name": name,
			"expires_at": expires.UTC().Format(time.RFC3339), "target_node_id": nil}
		if node.Valid {
			item["target_node_id"] = node.String
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		writeDBUnavailable(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// completeNodePairingRequest is POST /v1/gateways/{gateway_id}/node-pairing-requests/{request_id}/result.
func (s *Server) completeNodePairingRequest(w http.ResponseWriter, r *http.Request, principal Principal) {
	if !ownsGatewayPath(w, r, principal) {
		return
	}
	if principal.Role != "gateway" {
		writeError(w, http.StatusForbidden, "GATEWAY_REQUIRED", "Only the paired gateway can answer its re-pairing requests.", false)
		return
	}
	id := strings.ToLower(r.PathValue("request_id"))
	if !validUUID(id) {
		writeNotFound(w)
		return
	}
	var result nodePairingResult
	if !decodeOrError(w, r, &result, nodePairingBodyLimit) {
		return
	}
	if (result.SealedCode == "") == (result.Failure == "") || len(result.SealedCode) > 4096 ||
		(result.Failure != "" && !nodePairingFailure.MatchString(result.Failure)) {
		writeError(w, http.StatusBadRequest, "INVALID_NODE_PAIRING_RESULT", "Send exactly one of sealed_code or failure.", false)
		return
	}
	status := "fulfilled"
	var sealed, failure any
	if result.Failure != "" {
		status, failure = "failed", result.Failure
	} else {
		sealed = result.SealedCode
	}
	outcome, err := s.db.ExecContext(r.Context(), `
		UPDATE node_pairing_requests SET status=$1, sealed_code=$2, failure=$3, updated_at=now()
		WHERE id=$4 AND gateway_id=$5 AND owner_id=$6 AND status='pending' AND expires_at>now()`,
		status, sealed, failure, id, principal.DeviceID, principal.OwnerID)
	if err != nil {
		writeDBUnavailable(w)
		return
	}
	if changed, _ := outcome.RowsAffected(); changed == 0 {
		writeError(w, http.StatusConflict, "NODE_PAIRING_REQUEST_CLOSED", "The request was already answered or has expired.", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"request_id": id, "status": status})
}

// createGatewayClientCode is POST /v1/pairings/client-code: the paired gateway
// mints a one-time client pairing code for its own owner on this node.
func (s *Server) createGatewayClientCode(w http.ResponseWriter, r *http.Request, principal Principal) {
	if principal.Role != "gateway" {
		writeError(w, http.StatusForbidden, "GATEWAY_REQUIRED", "Only a paired gateway can create client pairing codes.", false)
		return
	}
	tx, err := beginDurable(r.Context(), s.db)
	if err != nil {
		writeDBUnavailable(w)
		return
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), `SELECT 1 FROM devices WHERE id=$1 FOR UPDATE`, principal.DeviceID); err != nil {
		writeDBUnavailable(w)
		return
	}
	var recent int
	if err := tx.QueryRowContext(r.Context(), `
		SELECT count(*) FROM pairing_codes WHERE issued_by_device_id=$1 AND created_at > now()-interval '1 hour'`,
		principal.DeviceID).Scan(&recent); err != nil {
		writeDBUnavailable(w)
		return
	}
	if recent >= nodePairingHourlyLimit {
		writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many client pairing codes; try again later.", false)
		return
	}
	code := randomToken()
	expires := s.now().UTC().Add(gatewayClientCodeTTL)
	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO pairing_codes(id,owner_id,role,code_hash,expires_at,issued_by_device_id)
		VALUES ($1,$2,'client',$3,$4,$5)`, newUUID(), principal.OwnerID, tokenHash(code), expires, principal.DeviceID); err != nil {
		writeDBUnavailable(w)
		return
	}
	if err := tx.Commit(); err != nil {
		writeDBUnavailable(w)
		return
	}
	s.logger.Info("gateway minted a client pairing code", "gateway_id", principal.DeviceID)
	writeJSON(w, http.StatusCreated, map[string]any{"pairing_code": code, "role": "client", "expires_at": expires.Format(time.RFC3339)})
}
