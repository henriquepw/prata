package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/henriquepw/prata/server/pkg/id"
	"github.com/jmoiron/sqlx"
)

// Holding is a live holding as the web shows it: its last value, the date of it, the value before it and its total
// contributed (ADR 0007), in cents. ConnectionID is nil for a manual holding.
type Holding struct {
	ID           id.ID   `db:"id"`
	Name         string  `db:"name"`
	ConnectionID *string `db:"connection_id"`
	Value        int64   `db:"value"`
	ValuedOn     string  `db:"valued_on"`
	Previous     *int64  `db:"previous"`
	Contributed  int64   `db:"contributed"`
}

// Yield is what the holding earned: its value minus its total contributed.
func (h Holding) Yield() int64 {
	return h.Value - h.Contributed
}

// HoldingContribution is one live contribution of a holding, negative for a withdrawal; ContributedOn is YYYY-MM-DD.
type HoldingContribution struct {
	ID            id.ID  `db:"id"`
	Amount        int64  `db:"amount"`
	ContributedOn string `db:"contributed_on"`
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
			) AS previous,
			(
				SELECT f.value
				FROM holding_values f
				WHERE f.holding_id = h.id AND f.deleted_at IS NULL
				ORDER BY f.valued_on
				LIMIT 1
			) + (
				SELECT COALESCE(SUM(c.amount), 0)
				FROM holding_contributions c
				WHERE c.holding_id = h.id AND c.deleted_at IS NULL
			) AS contributed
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

// HoldingValueChange is the change that sets the holding's value on day (YYYY-MM-DD): an UPDATE of that day's point
// when there is one, so a second update the same day replaces the first, and a CREATE otherwise.
func (s *Store) HoldingValueChange(ctx context.Context, holdingID id.ID, value int64, day string) (Change, error) {
	return valueChange(ctx, s, holdingID, value, day)
}

// HoldingValueOn returns the holding's last value up to day (YYYY-MM-DD), zero before its first, and the date of its
// first value.
func (s *Store) HoldingValueOn(ctx context.Context, holdingID id.ID, day string) (value int64, first string, err error) {
	query := `
		SELECT
			COALESCE((
				SELECT value
				FROM holding_values
				WHERE holding_id = ? AND deleted_at IS NULL AND valued_on <= ?
				ORDER BY valued_on DESC
				LIMIT 1
			), 0) AS value,
			COALESCE((
				SELECT MIN(valued_on)
				FROM holding_values
				WHERE holding_id = ? AND deleted_at IS NULL
			), '') AS first
	`

	var row struct {
		Value int64  `db:"value"`
		First string `db:"first"`
	}
	if err := s.GetContext(ctx, &row, query, holdingID, day, holdingID); err != nil {
		return 0, "", fmt.Errorf("reading holding value on %s: %w", day, err)
	}

	return row.Value, row.First, nil
}

// HoldingContributions returns the live contributions of the account's holding, newest first.
func (s *Store) HoldingContributions(ctx context.Context, accountID, holdingID id.ID) ([]HoldingContribution, error) {
	query := `
		SELECT id, amount, contributed_on
		FROM holding_contributions
		WHERE account_id = ? AND holding_id = ? AND deleted_at IS NULL
		ORDER BY contributed_on DESC, created_at DESC
	`

	contributions := []HoldingContribution{}
	if err := s.SelectContext(ctx, &contributions, query, accountID, holdingID); err != nil {
		return nil, fmt.Errorf("listing holding contributions: %w", err)
	}

	return contributions, nil
}

// NewHoldingContribution is the change that records a contribution of amount, negative for a withdrawal, on day
// (YYYY-MM-DD).
func NewHoldingContribution(holdingID id.ID, amount int64, day string) Change {
	fields := map[string]any{"holding_id": holdingID.String(), "amount": amount, "contributed_on": day}

	return Change{Entity: "HOLDING_CONTRIBUTION", EntityID: id.New(), Kind: KindCreate, Fields: fields}
}

// NewHoldingValue is the change that creates a point of the holding's history on day (YYYY-MM-DD).
func NewHoldingValue(holdingID id.ID, value int64, day string) Change {
	fields := map[string]any{"holding_id": holdingID.String(), "value": value, "valued_on": day}

	return Change{Entity: "HOLDING_VALUE", EntityID: id.New(), Kind: KindCreate, Fields: fields}
}

func valueChange(ctx context.Context, q sqlx.QueryerContext, holdingID id.ID, value int64, day string) (Change, error) {
	query := "SELECT id FROM holding_values WHERE holding_id = ? AND valued_on = ? AND deleted_at IS NULL"

	var pointID id.ID
	err := sqlx.GetContext(ctx, q, &pointID, query, holdingID, day)
	if errors.Is(err, sql.ErrNoRows) {
		return NewHoldingValue(holdingID, value, day), nil
	}

	if err != nil {
		return Change{}, fmt.Errorf("reading the holding value on %s: %w", day, err)
	}

	return Change{Entity: "HOLDING_VALUE", EntityID: pointID, Kind: KindUpdate, Fields: map[string]any{"value": value}}, nil
}

// HoldingDeletion is the changes that delete the holding, every point of its history and every contribution.
func (s *Store) HoldingDeletion(ctx context.Context, holdingID id.ID) ([]Change, error) {
	query := `
		SELECT 'HOLDING_VALUE' AS entity, id
		FROM holding_values
		WHERE holding_id = ? AND deleted_at IS NULL
		UNION ALL
		SELECT 'HOLDING_CONTRIBUTION', id
		FROM holding_contributions
		WHERE holding_id = ? AND deleted_at IS NULL
	`

	var rows []struct {
		Entity string `db:"entity"`
		ID     id.ID  `db:"id"`
	}
	if err := s.SelectContext(ctx, &rows, query, holdingID, holdingID); err != nil {
		return nil, fmt.Errorf("listing holding values and contributions: %w", err)
	}

	changes := []Change{{Entity: "HOLDING", EntityID: holdingID, Kind: KindDelete}}
	for _, row := range rows {
		changes = append(changes, Change{Entity: row.Entity, EntityID: row.ID, Kind: KindDelete})
	}

	return changes, nil
}

// SyncConnectionHoldings records the quotes of the Connection as web ops of its owner, without review (ADR 0006): a
// new investment becomes a holding with its first value, a changed value a point on today (YYYY-MM-DD), and an open
// holding missing from the quotes is closed with a zero and a withdrawal of its last value, which keeps its yield
// (ADR 0007); on the day of its first value there is nothing to withdraw from yet. A deleted holding stays deleted, and
// the name comes from the quote only on creation. A quote of UnknownValue changes nothing.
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
			), 0) AS value,
			COALESCE((
				SELECT MIN(valued_on)
				FROM holding_values
				WHERE holding_id = h.id AND deleted_at IS NULL
			), '') AS first
		FROM holdings h
		WHERE h.connection_id = ?
	`

	var stored []struct {
		ID         id.ID  `db:"id"`
		ExternalID string `db:"external_id"`
		Deleted    bool   `db:"deleted"`
		Value      int64  `db:"value"`
		First      string `db:"first"`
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
		if value == 0 && holding.First < today {
			changes = append(changes, NewHoldingContribution(holding.ID, -holding.Value, today))
		}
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
