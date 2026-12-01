-- Remote re-pairing of a node. A client asks its gateway, through a node
-- both still use, to mint a client pairing code on another node; the gateway
-- answers with the code sealed to a key only that client holds, so this node
-- relays ciphertext and never sees the code.
CREATE TABLE node_pairing_requests (
    id UUID PRIMARY KEY,
    owner_id UUID NOT NULL REFERENCES owners(id) ON DELETE CASCADE,
    client_device_id UUID NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    gateway_id UUID NOT NULL REFERENCES gateways(device_id) ON DELETE CASCADE,
    target_url TEXT NOT NULL CHECK (octet_length(target_url) BETWEEN 1 AND 2048),
    target_node_id TEXT CHECK (octet_length(target_node_id) <= 64),
    client_key TEXT NOT NULL CHECK (octet_length(client_key) BETWEEN 1 AND 512),
    status TEXT NOT NULL CHECK (status IN ('pending', 'fulfilled', 'failed')),
    sealed_code TEXT CHECK (octet_length(sealed_code) <= 4096),
    failure TEXT CHECK (octet_length(failure) <= 64),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX node_pairing_requests_gateway_idx ON node_pairing_requests(gateway_id, status, created_at);
CREATE INDEX node_pairing_requests_client_idx ON node_pairing_requests(client_device_id, created_at);

-- Codes a gateway minted for its owner's phones, for rate limiting and audit.
ALTER TABLE pairing_codes ADD COLUMN issued_by_device_id UUID REFERENCES devices(id) ON DELETE SET NULL;
CREATE INDEX pairing_codes_issuer_idx ON pairing_codes(issued_by_device_id, created_at) WHERE issued_by_device_id IS NOT NULL;

-- This server's stable identity, so phones and gateways that reach it under
-- different addresses (a LAN address at home, a public one outside) agree
-- that it is the same node. One row, created by the server on first use.
CREATE TABLE server_identity (
    singleton BOOLEAN PRIMARY KEY DEFAULT true CHECK (singleton),
    node_id UUID NOT NULL
);
