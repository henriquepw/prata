CREATE TABLE holding_contributions (
  id TEXT PRIMARY KEY,
  account_id TEXT NOT NULL CHECK (account_id <> ''),
  owner_id TEXT NOT NULL,
  holding_id TEXT NOT NULL,
  amount INTEGER NOT NULL CHECK (amount <> 0),
  contributed_on TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  deleted_at TEXT,
  server_seq INTEGER
);

CREATE INDEX holding_contributions_account_id ON holding_contributions (account_id);
