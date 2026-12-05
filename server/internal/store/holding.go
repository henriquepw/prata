package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/henriquepw/prata/server/pkg/id"
	"github.com/jmoiron/sqlx"
)

// Holding is a live holding as the web shows it: its last value, the date of it and the value before it, in cents.
// ConnectionID is nil for a manual holding.
type Holding struct {
	ID           id.ID   `db:"id"`
	Name         string  `db:"name"`
	ConnectionID *string `db:"connection_id"`
	Value        int64   `db:"value"`
	ValuedOn     string  `db:"valued_on"`
	Previous     *int64  `db:"previous"`
}

// HoldingValue is one live point of a live holding's history; ValuedOn is YYYY-MM-DD.
type HoldingValue struct {
	HoldingID id.ID  `db:"holding_id"`
	Value     int64  `db:"value"`
	ValuedOn  string `db:"valued_on"`
}

// UnknownValue is the Value of a Quote whose investment is still there but whose value could not be read.
const UnknownValue = -1

// Quote is the value a Connection reports today for one of its investments.
type Quote struct {
	ExternalID string
	Name       string
	Value      int64
}

// Holdings returns the account's live holdings by name, the closed ones included.
func (s *Store) Holdings(ctx context.Context, accountID id.ID) ([]Holding, error) {
	return s.holdings(ctx, accountID, "")
}

// Holding returns one live holding of the account.
func (s *Store) Holding(ctx context.Context, accountID, holdingID id.ID) (Holding, error) {
	holdings, err := s.holdings(ctx, accountID, holdingID)
	if err != nil {
		return Holding{}, err
	}

	if len(holdings) == 0 {
		return Holding{}, ErrNotFound
	}

	return holdings[0], nil
}

// holdings reads the account's live holdings, or only the one with holdingID when it is not empty.
func (s *Store) holdings(ctx context.Context, accountID, holdingID id.ID) ([]Holding, error) {
	query := `
		SELECT h.id, h.name, h.connection_id, v.value, v.valued_on,
			(
				SELECT p.value
				FROM holding_values p
				WHERE p.holding_id = h.id AND p.deleted_at IS NULL AND p.valued_on < v.valued_on
				ORDER BY p.valued_on DESC
				LIMIT 1
			) AS previous
		FROM holdings h
		JOIN holding_values v ON v.holding_id = h.id AND v.deleted_at IS NULL
		WHERE h.account_id = ?
			AND h.deleted_at IS NULL
			AND (? IS NULL OR h.id = ?)
			AND v.valued_on = (
				SELECT MAX(valued_on)
				FROM holding_values
				WHERE holding_id = h.id AND deleted_at IS NULL
			)
		ORDER BY h.name, h.id
	`

	holdings := []Holding{}
	if err := s.SelectContext(ctx, &holdings, query, accountID, holdingID, holdingID); err != nil {
		return nil, fmt.Errorf("listing holdings: %w", err)
	}

	return holdings, nil
}

// HoldingValues returns the history of the account's live holdings, or of the one with holdingID when it is not
// empty, oldest first.
func (s *Store) HoldingValues(ctx context.Context, accountID, holdingID id.ID) ([]HoldingValue, error) {
	query := `
		SELECT v.holding_id, v.value, v.valued_on
		FROM holding_values v
		JOIN holdings h ON h.id = v.holding_id
		WHERE h.account_id = ?
			AND h.deleted_at IS NULL
			AND v.deleted_at IS NULL
			AND (? IS NULL OR h.id = ?)
		ORDER BY v.valued_on, v.holding_id
	`

	values := []HoldingValue{}
	if err := s.SelectContext(ctx, &values, query, accountID, holdingID, holdingID); err != nil {
		return nil, fmt.Errorf("listing holding values: %w", err)
	}

	return values, nil
}

// HoldingValueChange is the change that sets the holding's value on today (YYYY-MM-DD): an UPDATE of today's point
// when there is one, so a second update the same day replaces the first, and a CREATE otherwise.
func (s *Store) HoldingValueChange(ctx context.Context, holdingID id.ID, value int64, today string) (Change, error) {
	return valueChange(ctx, s, holdingID, value, today)
}

// NewHoldingValue is the change that creates a point of the holding's history on day (YYYY-MM-DD).
func NewHoldingValue(holdingID id.ID, value int64, day string) Change {
	fields := map[string]any{"holding_id": holdingID.String(), "value": value, "valued_on": day}

	return Change{Entity: "HOLDING_VALUE", EntityID: id.New(), Kind: KindCreate, Fields: fields}
}

func valueChange(ctx context.Context, q sqlx.QueryerContext, holdingID id.ID, value int64, today string) (Change, error) {
	query := "SELECT id FROM holding_values WHERE holding_id = ? AND valued_on = ? AND deleted_at IS NULL"

	var pointID id.ID
	err := sqlx.GetContext(ctx, q, &pointID, query, holdingID, today)
	if errors.Is(err, sql.ErrNoRows) {
		return NewHoldingValue(holdingID, value, today), nil
	}

	if err != nil {
		return Change{}, fmt.Errorf("reading today's holding value: %w", err)
	}

	return Change{Entity: "HOLDING_VALUE", EntityID: pointID, Kind: KindUpdate, Fields: map[string]any{"value": value}}, nil
}

// HoldingDeletion is the changes that delete the holding and every point of its history.
func (s *Store) HoldingDeletion(ctx context.Context, holdingID id.ID) ([]Change, error) {
	query := "SELECT id FROM holding_values WHERE holding_id = ? AND deleted_at IS NULL"

	var pointIDs []id.ID
	if err := s.SelectContext(ctx, &pointIDs, query, holdingID); err != nil {
		return nil, fmt.Errorf("listing holding values: %w", err)
	}

	changes := []Change{{Entity: "HOLDING", EntityID: holdingID, Kind: KindDelete}}
	for _, pointID := range pointIDs {
		changes = append(changes, Change{Entity: "HOLDING_VALUE", EntityID: pointID, Kind: KindDelete})
	}

	return changes, nil
}

// SyncConnectionHoldings records the quotes of the Connection as web ops of its owner, without review (ADR 0006): a
// new investment becomes a holding with its first value, a changed value a point on today (YYYY-MM-DD), and an open
// holding missing from the quotes is closed with a zero. A deleted holding stays deleted, and the name comes from the
// quote only on creation. A quote of UnknownValue changes nothing.
func (s *Store) SyncConnectionHoldings(ctx context.Context, target FetchTarget, quotes []Quote, today string) error {
	tx, err := s.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting holdings sync: %w", err)
	}
	defer tx.Rollback()

	query := `
		SELECT h.id, h.external_id, h.deleted_at IS NOT NULL AS deleted,
			COALESCE((
				SELECT value
				FROM holding_values
				WHERE holding_id = h.id AND deleted_at IS NULL
				ORDER BY valued_on DESC
				LIMIT 1
			), 0) AS value
		FROM holdings h
		WHERE h.connection_id = ?
	`

	var stored []struct {
		ID         id.ID  `db:"id"`
		ExternalID string `db:"external_id"`
		Deleted    bool   `db:"deleted"`
		Value      int64  `db:"value"`
	}
	known := map[string]bool{}
	if err := tx.SelectContext(ctx, &stored, query, target.ID); err != nil {
		return fmt.Errorf("listing connection holdings: %w", err)
	}

	for _, holding := range stored {
		known[holding.ExternalID] = true
	}

	quoted := map[string]int64{}
	var changes []Change
	for _, quote := range quotes {
		if _, ok := quoted[quote.ExternalID]; ok {
			continue
		}

		quoted[quote.ExternalID] = quote.Value
		if quote.Value <= 0 || known[quote.ExternalID] {
			continue
		}

		holdingID := id.New()
		changes = append(changes,
			Change{Entity: "HOLDING", EntityID: holdingID, Kind: KindCreate,
				Fields: map[string]any{"name": quote.Name, "connection_id": target.ID.String(), "external_id": quote.ExternalID}},
			NewHoldingValue(holdingID, quote.Value, today))
	}

	for _, holding := range stored {
		value := quoted[holding.ExternalID]
		if holding.Deleted || holding.Value == value || value == UnknownValue {
			continue
		}

		change, err := valueChange(ctx, tx, holding.ID, value, today)
		if err != nil {
			return err
		}

		changes = append(changes, change)
	}

	if len(changes) == 0 {
		return nil
	}

	reason, err := commitChanges(ctx, tx, Session{UserID: target.UserID, AccountID: target.AccountID}, changes)
	if err != nil {
		return err
	}

	if reason != "" {
		return fmt.Errorf("holdings sync rejected: %s", reason)
	}

	return tx.Commit()
}
