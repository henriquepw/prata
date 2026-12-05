package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/henriquepw/prata/server/pkg/id"
	"github.com/henriquepw/prata/server/pkg/importfile"
	"github.com/henriquepw/prata/server/pkg/pluggy"
)

// ErrCurrency means the account's currency is not BRL, the only one a Connection accepts.
var ErrCurrency = errors.New("account currency is not BRL")

// Connection is a user's Pluggy Item feeding movements into one of their accounts.
type Connection struct {
	ID              id.ID          `db:"id"`
	AccountName     string         `db:"account_name"`
	Institution     string         `db:"institution"`
	Status          string         `db:"status"`
	ExecutionStatus string         `db:"execution_status"`
	LastUpdatedAt   sql.NullString `db:"last_updated_at"`
}

// Connections are the user's Connections, oldest first.
func (s *Store) Connections(ctx context.Context, userID id.ID) ([]Connection, error) {
	query := `
		SELECT n.id, a.name AS account_name, n.institution, n.status, n.execution_status, n.last_updated_at
		FROM connections n
		JOIN accounts a ON a.id = n.account_id
		WHERE n.user_id = ?
		ORDER BY n.created_at, n.id
	`

	var connections []Connection
	if err := s.SelectContext(ctx, &connections, query, userID); err != nil {
		return nil, fmt.Errorf("listing connections: %w", err)
	}

	return connections, nil
}

// AddConnection stores the user's Connection to the Pluggy Item with that id, feeding the account. It returns
// ErrNotFound when the user does not belong to the account and ErrCurrency when the account's currency is not BRL.
func (s *Store) AddConnection(ctx context.Context, userID, accountID id.ID, itemID string, item pluggy.Item) error {
	query := `
		SELECT c.currency
		FROM account_users a
		JOIN accounts c ON c.id = a.account_id
		WHERE a.user_id = ? AND a.account_id = ? AND c.deleted_at IS NULL
	`

	var currency string
	err := s.GetContext(ctx, &currency, query, userID, accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}

	if err != nil {
		return fmt.Errorf("checking account: %w", err)
	}

	if currency != importfile.CurrencyBRL {
		return ErrCurrency
	}

	query = `
		INSERT INTO connections (id, user_id, account_id, item_id, institution, status, execution_status, last_updated_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?)
	`
	if _, err := s.ExecContext(ctx, query, id.New(), userID, accountID, itemID, item.Connector.Name, item.Status, item.ExecutionStatus, item.LastUpdatedAt, formatTime(time.Now())); err != nil {
		return fmt.Errorf("adding connection: %w", err)
	}

	return nil
}

// DeleteConnection removes the user's Connection and its pending movements, keeping the confirmed and ignored ones, and
// turns its holdings into manual ones, history and all. It returns ErrNotFound when the user has no such Connection.
func (s *Store) DeleteConnection(ctx context.Context, userID, connectionID id.ID) error {
	tx, err := s.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting connection removal: %w", err)
	}
	defer tx.Rollback()

	query := "DELETE FROM connections WHERE id = ? AND user_id = ? RETURNING account_id"

	var accountID id.ID
	err = tx.GetContext(ctx, &accountID, query, connectionID, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}

	if err != nil {
		return fmt.Errorf("deleting connection: %w", err)
	}

	query = "DELETE FROM movements WHERE connection_id = ? AND status = 'PENDING'"
	if _, err := tx.ExecContext(ctx, query, connectionID); err != nil {
		return fmt.Errorf("deleting pending movements: %w", err)
	}

	query = "SELECT id FROM holdings WHERE connection_id = ? AND deleted_at IS NULL"

	var holdingIDs []id.ID
	if err := tx.SelectContext(ctx, &holdingIDs, query, connectionID); err != nil {
		return fmt.Errorf("listing connection holdings: %w", err)
	}

	changes := make([]Change, len(holdingIDs))
	for i, holdingID := range holdingIDs {
		changes[i] = Change{Entity: "HOLDING", EntityID: holdingID, Kind: KindUpdate, Fields: map[string]any{"connection_id": nil}}
	}

	reason, err := commitChanges(ctx, tx, Session{UserID: userID, AccountID: accountID}, changes)
	if err != nil {
		return err
	}

	if reason != "" {
		return fmt.Errorf("releasing connection holdings rejected: %s", reason)
	}

	return tx.Commit()
}

// FetchTarget is a Connection to fetch movements for: its owner, the account it feeds and when it was last fetched.
type FetchTarget struct {
	ID            id.ID          `db:"id"`
	UserID        id.ID          `db:"user_id"`
	AccountID     id.ID          `db:"account_id"`
	ItemID        string         `db:"item_id"`
	Institution   string         `db:"institution"`
	LastFetchedAt sql.NullString `db:"last_fetched_at"`
}

// FetchTargets are the Connections of the user, or of every user when userID is empty.
func (s *Store) FetchTargets(ctx context.Context, userID id.ID) ([]FetchTarget, error) {
	query := `
		SELECT id, user_id, account_id, item_id, institution, last_fetched_at
		FROM connections
		WHERE ? IS NULL OR user_id = ?
		ORDER BY created_at, id
	`

	var targets []FetchTarget
	if err := s.SelectContext(ctx, &targets, query, userID, userID); err != nil {
		return nil, fmt.Errorf("listing connections to fetch: %w", err)
	}

	return targets, nil
}

// UpdateConnectionItem records the state Pluggy reported for the Connection's Item.
func (s *Store) UpdateConnectionItem(ctx context.Context, id id.ID, item pluggy.Item) error {
	query := `
		UPDATE connections
		SET status = ?, execution_status = ?, last_updated_at = NULLIF(?, '')
		WHERE id = ?
	`
	if _, err := s.ExecContext(ctx, query, item.Status, item.ExecutionStatus, item.LastUpdatedAt, id); err != nil {
		return fmt.Errorf("updating connection item: %w", err)
	}

	return nil
}

// MarkFetched records when the Connection's movements were last fetched in full.
func (s *Store) MarkFetched(ctx context.Context, id id.ID, fetchedAt time.Time) error {
	query := "UPDATE connections SET last_fetched_at = ? WHERE id = ?"
	if _, err := s.ExecContext(ctx, query, formatTime(fetchedAt), id); err != nil {
		return fmt.Errorf("marking connection fetched: %w", err)
	}

	return nil
}
