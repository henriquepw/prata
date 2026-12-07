// Package openfinance fetches the movements of the users' Connections from Pluggy.
package openfinance

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/henriquepw/prata/server/internal/store"
	"github.com/henriquepw/prata/server/pkg/id"
	"github.com/henriquepw/prata/server/pkg/importfile"
	"github.com/henriquepw/prata/server/pkg/pluggy"
)

// overlap is how far before the last fetch a later fetch reads again, since Pluggy can post a line dated in the
// past; the unique external id keeps the lines it already gave from becoming second Movements.
const overlap = 7 * 24 * time.Hour

// cardPayment is the operationType of the line that pays the card bill, which the bank account paying it shows too.
const cardPayment = "PAGAMENTO_FATURA"

// Config is the instance's Open Finance setup: Key encrypts the users' Pluggy credentials, and an empty Key turns
// the feature off. WebhookSecret is what Pluggy sends in the WebhookSecretHeader of every webhook.
type Config struct {
	Key           string
	Pluggy        pluggy.Client
	WebhookSecret string
}

// WebhookSecretHeader is the header set on the webhook in Pluggy, since Pluggy does not sign its webhooks.
const WebhookSecretHeader = "X-Prata-Webhook-Secret"

// Enabled reports whether Open Finance is on, that is, whether the instance has a Key.
func (c Config) Enabled() bool {
	return c.Key != ""
}

// Fetcher reads the Connections from Pluggy with the owners' saved credentials.
type Fetcher struct {
	DB *store.Store
	Config
}

// Fetch stores the posted lines of every bank account of the user's Connections as pending Movements, and their
// investments as holdings, or of every Connection when userID is empty. A Connection that fails does not stop the
// others: the error is returned, joined, after all were tried. Only the holdings make domain ops (ADR 0006).
func (f Fetcher) Fetch(ctx context.Context, userID id.ID, now time.Time) error {
	targets, err := f.DB.FetchTargets(ctx, userID)
	if err != nil {
		return err
	}

	return f.fetchAll(ctx, targets, now)
}

// Webhook answers Pluggy's notice at once and fetches the Connections of the notified Item in the background,
// since Pluggy wants the answer within seconds. Every event carries the itemId, so the event name is not read.
func (f Fetcher) Webhook(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(WebhookSecretHeader)), []byte(f.WebhookSecret)) != 1 {
		http.Error(w, "invalid webhook secret", http.StatusUnauthorized)
		return
	}

	var event struct {
		ItemID string `json:"itemId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&event); err != nil || event.ItemID == "" {
		http.Error(w, "itemId is required", http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusAccepted)

	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
		defer cancel()

		if err := f.fetchItem(ctx, event.ItemID, time.Now()); err != nil {
			slog.Warn("fetching notified item", "item", event.ItemID, "error", err)
		}
	}()
}

func (f Fetcher) fetchItem(ctx context.Context, itemID string, now time.Time) error {
	targets, err := f.DB.FetchTargets(ctx, "")
	if err != nil {
		return err
	}

	// ponytail: scans every Connection, query by item_id if instances grow large.
	targets = slices.DeleteFunc(targets, func(t store.FetchTarget) bool { return t.ItemID != itemID })

	return f.fetchAll(ctx, targets, now)
}

func (f Fetcher) fetchAll(ctx context.Context, targets []store.FetchTarget, now time.Time) error {
	var errs []error
	for _, target := range targets {
		if err := f.fetch(ctx, target, now); err != nil {
			errs = append(errs, fmt.Errorf("connection %s: %w", target.ID, err))
		}
	}

	return errors.Join(errs...)
}

// fetching serializes fetches, so a burst of webhooks, the ticker and "fetch now" never sync the same holdings at once.
// ponytail: global lock, per-Connection locks if many users fetch at the same time.
var fetching sync.Mutex

func (f Fetcher) fetch(ctx context.Context, target store.FetchTarget, now time.Time) error {
	fetching.Lock()
	defer fetching.Unlock()

	credentials, err := f.DB.PluggyCredentials(ctx, f.Key, target.UserID)
	if err != nil {
		return fmt.Errorf("reading credentials: %w", err)
	}

	apiKey, err := f.Pluggy.Authenticate(ctx, credentials.ClientID, credentials.ClientSecret)
	if err != nil {
		return err
	}

	item, err := f.Pluggy.Item(ctx, apiKey, target.ItemID)
	if err != nil {
		return err
	}

	if err := f.DB.UpdateConnectionItem(ctx, target.ID, item); err != nil {
		return err
	}

	accounts, err := f.Pluggy.Accounts(ctx, apiKey, target.ItemID)
	if err != nil {
		return err
	}

	dateFrom := dateFrom(target, now)

	var statements []importfile.Statement
	for _, account := range accounts {
		kind, ok := bankAccountKinds[account.Type]
		if !ok || account.Currency != importfile.CurrencyBRL {
			continue
		}

		transactions, err := f.Pluggy.Transactions(ctx, apiKey, account.ID, dateFrom)
		if err != nil {
			return err
		}

		statements = append(statements, importfile.Statement{Institution: target.Institution, Account: account.Name, Kind: kind, Rows: rows(transactions)})
	}

	if _, _, err := f.DB.ImportConnectionMovements(ctx, target.UserID, target.AccountID, target.ID, statements); err != nil {
		return err
	}

	// Marked before the investments, so an item without them still advances its movements.
	if err := f.DB.MarkFetched(ctx, target.ID, now); err != nil {
		return err
	}

	investments, err := f.Pluggy.Investments(ctx, apiKey, target.ItemID)
	if err != nil {
		return err
	}

	return f.DB.SyncConnectionHoldings(ctx, target, quotes(investments), now.Format(time.DateOnly))
}

var bankAccountKinds = map[string]string{"BANK": importfile.Checking, "CREDIT": importfile.Card}

// quotes keeps the BRL investments that were not withdrawn, in cents; a withdrawn one is left out, so its holding closes,
// and one whose balance does not read as cents is store.UnknownValue, so its holding stays as it is.
func quotes(investments []pluggy.Investment) []store.Quote {
	var kept []store.Quote
	for _, investment := range investments {
		if investment.Status == "TOTAL_WITHDRAWAL" || investment.Currency != "" && investment.Currency != importfile.CurrencyBRL {
			continue
		}

		cents, ok := reaisToCents(string(investment.Balance))
		if !ok || cents < 0 {
			cents = store.UnknownValue
		}

		kept = append(kept, store.Quote{ExternalID: investment.ID, Name: investment.Name, Value: cents})
	}

	return kept
}

// dateFrom is the first day to read: the start of the month on the first fetch, then a week before the last one.
func dateFrom(target store.FetchTarget, now time.Time) string {
	last, err := time.Parse(time.RFC3339, target.LastFetchedAt.String)
	if err != nil {
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).Format(time.DateOnly)
	}

	return last.Add(-overlap).In(now.Location()).Format(time.DateOnly)
}

// rows keeps the posted lines but the card bill payments. The sign of the amount tells the Tipo, whatever the type
// says: a card purchase comes as CREDIT with a negative amount in the sandbox.
func rows(transactions []pluggy.Transaction) []importfile.Row {
	var posted []importfile.Row
	for _, t := range transactions {
		cents, ok := reaisToCents(string(t.Amount))
		if t.Status != "POSTED" || t.OperationType == cardPayment || !ok || cents == 0 || len(t.Date) < len(time.DateOnly) {
			continue
		}

		row := importfile.Row{ID: t.ID, Description: t.Description, Date: t.Date[:len(time.DateOnly)]}
		row.Kind, row.Amount = importfile.BySign(cents)
		posted = append(posted, row)
	}

	return posted
}

// reaisToCents reads an amount in reais, as Pluggy writes it, into signed cents, rounding half away from zero
// without going through a float.
func reaisToCents(amount string) (cents int64, ok bool) {
	r, ok := new(big.Rat).SetString(amount)
	if !ok {
		return 0, false
	}

	sign := int64(r.Sign())
	r.Abs(r).Mul(r, big.NewRat(100, 1))
	rounded := new(big.Int).Quo(new(big.Int).Add(new(big.Int).Lsh(r.Num(), 1), r.Denom()), new(big.Int).Lsh(r.Denom(), 1))

	return sign * rounded.Int64(), true
}
