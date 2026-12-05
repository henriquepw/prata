CREATE TABLE holdings (
  id TEXT PRIMARY KEY,
  account_id TEXT NOT NULL CHECK (account_id <> ''),
  owner_id TEXT NOT NULL,
  name TEXT NOT NULL CHECK (name <> ''),
  connection_id TEXT,
  external_id TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  deleted_at TEXT,
  server_seq INTEGER
);

CREATE INDEX holdings_account_id ON holdings (account_id);
-- Deleted rows stay in the index, so a fetch recognizes a deleted holding and does not recreate it.
CREATE UNIQUE INDEX holdings_connection_external ON holdings (connection_id, external_id) WHERE connection_id IS NOT NULL;

CREATE TABLE holding_values (
  id TEXT PRIMARY KEY,
  account_id TEXT NOT NULL CHECK (account_id <> ''),
  owner_id TEXT NOT NULL,
  holding_id TEXT NOT NULL,
  value INTEGER NOT NULL CHECK (value >= 0),
  valued_on TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  deleted_at TEXT,
  server_seq INTEGER
);

CREATE INDEX holding_values_account_id ON holding_values (account_id);
CREATE UNIQUE INDEX holding_values_one_per_day ON holding_values (holding_id, valued_on) WHERE deleted_at IS NULL;
