// Package connectionpage is the Connections screen: the Pluggy Items feeding the user's accounts and the review of
// the pending movements they fetch or a file import brings.
package connectionpage

import (
	"cmp"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/henriquepw/prata/server/internal/l10n"
	"github.com/henriquepw/prata/server/internal/openfinance"
	"github.com/henriquepw/prata/server/internal/store"
	"github.com/henriquepw/prata/server/internal/web/components/ui/table"
	"github.com/henriquepw/prata/server/internal/web/components/view/layout"
	"github.com/henriquepw/prata/server/internal/web/form"
	"github.com/henriquepw/prata/server/internal/web/session"
	"github.com/henriquepw/prata/server/pkg/id"
	"github.com/henriquepw/prata/server/pkg/pluggy"
)

// Page is the Connections handlers.
type Page struct {
	db          *store.Store
	shell       layout.Func
	openFinance openfinance.Config
}

// New returns the connections page over db; shell reads the console chrome of an authenticated page, as web's shell does.
func New(db *store.Store, shell layout.Func, openFinance openfinance.Config) Page {
	return Page{db: db, shell: shell, openFinance: openFinance}
}

// connectionsView is the Connections screen: with Open Finance on, the user's Connections, whether the user has Pluggy
// credentials and the error of the last "fetch now"; then the pending movements and, after an import, its summary or
// the reason it was refused.
type connectionsView struct {
	OpenFinance    bool
	Connections    []store.Connection
	HasCredentials bool
	FetchError     string
	Categories     []store.Category
	Movements      []store.Movement
	Occurrences    []layout.Occurrence
	Summary        string
	Error          string
	ConnectionSort table.Sort
	MovementSort   table.Sort
}

// connectionForm is the "new connections" sheet: the Item ids as typed, one per line, and an error message per field
// name, "form" holding an error of the whole batch.
type connectionForm struct {
	ItemIDs string
	Errors  map[string]string
}

// connectionOrder is how the Connections table sorts by each column.
var connectionOrder = map[string]func(a, b store.Connection) int{
	"institution": func(a, b store.Connection) int { return table.CompareText(a.Institution, b.Institution) },
	"account":     func(a, b store.Connection) int { return table.CompareText(a.AccountName, b.AccountName) },
	"last_update": func(a, b store.Connection) int {
		return strings.Compare(a.LastUpdatedAt.String, b.LastUpdatedAt.String)
	},
	"state": func(a, b store.Connection) int { return strings.Compare(a.Status, b.Status) },
}

// movementOrder is how the pending movements table sorts by each column.
var movementOrder = map[string]func(a, b store.Movement) int{
	"date":        func(a, b store.Movement) int { return strings.Compare(a.OccurredAt, b.OccurredAt) },
	"description": func(a, b store.Movement) int { return table.CompareText(a.Description, b.Description) },
	"amount": func(a, b store.Movement) int {
		return cmp.Compare(form.Signed(a.Kind, a.Amount), form.Signed(b.Kind, b.Amount))
	},
	"kind": func(a, b store.Movement) int { return strings.Compare(a.Kind, b.Kind) },
	"bank_account": func(a, b store.Movement) int {
		return table.CompareText(a.Institution+a.BankAccount, b.Institution+b.BankAccount)
	},
}

// Connections is the Connections screen.
func (p Page) Connections(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, connectionsView{})
}

func (p Page) render(w http.ResponseWriter, r *http.Request, status int, view connectionsView) {
	sess := session.From(r.Context())

	view.OpenFinance = p.openFinance.Enabled()
	if view.OpenFinance && !p.readConnections(w, r, &view) {
		return
	}

	var err error
	if view.Categories, err = p.db.Categories(r.Context(), sess.AccountID); err != nil {
		session.InternalError(w, "listing categories", err)
		return
	}

	if view.Movements, err = p.db.PendingMovements(r.Context(), sess); err != nil {
		session.InternalError(w, "listing movements", err)
		return
	}

	if view.Occurrences, err = p.pendingThisMonth(r); err != nil {
		session.InternalError(w, "listing pending occurrences", err)
		return
	}

	view.ConnectionSort = table.Sort{Query: r.URL.Query(), Param: "connections"}
	view.MovementSort = table.NewSort(r.URL.Query(), "-date")
	table.Apply(view.ConnectionSort, view.Connections, connectionOrder)
	table.Apply(view.MovementSort, view.Movements, movementOrder)

	s, ok := p.shell(w, r, "nav.connections")
	if !ok {
		return
	}

	session.Render(w, r, status, connectionsPage(s, view))
}

// readConnections fills the view's Connections and whether the user has Pluggy credentials, or answers 500 and
// reports it did not.
func (p Page) readConnections(w http.ResponseWriter, r *http.Request, view *connectionsView) bool {
	userID := session.From(r.Context()).UserID

	var err error
	if view.Connections, err = p.db.Connections(r.Context(), userID); err != nil {
		session.InternalError(w, "listing connections", err)
		return false
	}

	_, err = p.db.PluggyCredentials(r.Context(), p.openFinance.Key, userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		session.InternalError(w, "reading pluggy credentials", err)
		return false
	}

	view.HasCredentials = err == nil

	return true
}

// NewSheet is the sheet that registers Connections in batch.
func (p Page) NewSheet(w http.ResponseWriter, r *http.Request) {
	if !p.openFinance.Enabled() {
		http.NotFound(w, r)
		return
	}

	session.Render(w, r, http.StatusOK, connectionSheet(connectionForm{}))
}

// Save registers every Item id of the sheet, one per line, on the current account after Pluggy confirms each Item
// exists for the user's credentials, fetches the user's Connections and reloads the page; it answers 422 with the
// sheet and stores nothing when any Item is unknown or unreachable or the account is not BRL.
func (p Page) Save(w http.ResponseWriter, r *http.Request) {
	if !p.openFinance.Enabled() {
		http.NotFound(w, r)
		return
	}

	sess := session.From(r.Context())
	fm := connectionForm{ItemIDs: r.PostFormValue("item_ids"), Errors: map[string]string{}}

	itemIDs := slices.Compact(slices.Sorted(slices.Values(strings.Fields(strings.ReplaceAll(fm.ItemIDs, ",", " ")))))
	if len(itemIDs) == 0 {
		fm.Errors["item_ids"] = l10n.T(r.Context(), "connections.error.empty")
	}

	items := make([]pluggy.Item, len(itemIDs))
	var failures []string
	for i, itemID := range itemIDs {
		item, err := p.fetchItem(r, sess.UserID, itemID)
		switch {
		case errors.Is(err, pluggy.ErrItemNotFound):
			failures = append(failures, itemID+": "+l10n.T(r.Context(), "connections.error.item"))
		case errors.Is(err, store.ErrNotFound), errors.Is(err, pluggy.ErrInvalidCredentials):
			fm.Errors["item_ids"] = l10n.T(r.Context(), "settings.error.pluggy_rejected")
		case err != nil:
			slog.Warn("reading pluggy item", "error", err)
			failures = append(failures, itemID+": "+l10n.T(r.Context(), "settings.error.pluggy_offline"))
		}

		if fm.Errors["item_ids"] != "" {
			break
		}

		items[i] = item
	}

	if len(failures) > 0 && fm.Errors["item_ids"] == "" {
		fm.Errors["item_ids"] = strings.Join(failures, " ")
	}

	for i := 0; len(fm.Errors) == 0 && i < len(itemIDs); i++ {
		err := p.db.AddConnection(r.Context(), sess.UserID, sess.AccountID, itemIDs[i], items[i])
		switch {
		case errors.Is(err, store.ErrNotFound):
			http.NotFound(w, r)
			return
		case errors.Is(err, store.ErrCurrency):
			fm.Errors["form"] = l10n.T(r.Context(), "connections.error.currency")
		case err != nil:
			session.InternalError(w, "adding connection", err)
			return
		}
	}

	if len(fm.Errors) > 0 {
		session.Render(w, r, http.StatusUnprocessableEntity, connectionSheet(fm))
		return
	}

	// The Connections are saved: a failed first fetch only leaves them for "fetch now", whose state shows the cause.
	fetcher := openfinance.Fetcher{DB: p.db, Config: p.openFinance}
	if err := fetcher.Fetch(r.Context(), sess.UserID, time.Now().In(session.Location(r))); err != nil {
		slog.Warn("fetching new connections", "error", err)
	}

	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusNoContent)
}

// fetchItem reads the Pluggy Item with the user's saved credentials, or store.ErrNotFound when there are none.
func (p Page) fetchItem(r *http.Request, userID id.ID, itemID string) (pluggy.Item, error) {
	credentials, err := p.db.PluggyCredentials(r.Context(), p.openFinance.Key, userID)
	if err != nil {
		return pluggy.Item{}, err
	}

	apiKey, err := p.openFinance.Pluggy.Authenticate(r.Context(), credentials.ClientID, credentials.ClientSecret)
	if err != nil {
		return pluggy.Item{}, err
	}

	return p.openFinance.Pluggy.Item(r.Context(), apiKey, itemID)
}

// Delete removes the user's Connection and its pending movements, without calling Pluggy.
func (p Page) Delete(w http.ResponseWriter, r *http.Request) {
	if !p.openFinance.Enabled() {
		http.NotFound(w, r)
		return
	}

	err := p.db.DeleteConnection(r.Context(), session.From(r.Context()).UserID, id.ID(r.PathValue("id")))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}

	if err != nil {
		session.InternalError(w, "deleting connection", err)
		return
	}

	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusNoContent)
}

// Fetch fetches the movements of the user's Connections now, then reloads the screen. When a Connection fails,
// the others are still fetched, the error is logged and the screen answers 502 with a warning over the Connections, whose
// state shows any Item that asks to reconnect.
func (p Page) Fetch(w http.ResponseWriter, r *http.Request) {
	if !p.openFinance.Enabled() {
		http.NotFound(w, r)
		return
	}

	fetcher := openfinance.Fetcher{DB: p.db, Config: p.openFinance}
	if err := fetcher.Fetch(r.Context(), session.From(r.Context()).UserID, time.Now().In(session.Location(r))); err != nil {
		slog.Warn("fetching connections", "error", err)
		p.render(w, r, http.StatusBadGateway, connectionsView{FetchError: l10n.T(r.Context(), "connections.error.fetch")})
		return
	}

	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusNoContent)
}
