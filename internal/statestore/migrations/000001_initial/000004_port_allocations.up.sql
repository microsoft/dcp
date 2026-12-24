CREATE TABLE IF NOT EXISTS port_allocations (
	protocol TEXT NOT NULL,
	ip BLOB NOT NULL CHECK(length(ip) IN (4, 16)),
	port INTEGER NOT NULL,
	owner_pid INTEGER NOT NULL,
	owner_identity_time TEXT NOT NULL,
	updated_at_unix_nano INTEGER NOT NULL,
	-- Lease key of the persistent resource the claim was declared for, or empty.
	resource_key TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(protocol, ip, port)
);

CREATE INDEX IF NOT EXISTS idx_port_allocations_protocol_port ON port_allocations(protocol, port, ip);

CREATE INDEX IF NOT EXISTS idx_port_allocations_resource_key ON port_allocations(resource_key);
