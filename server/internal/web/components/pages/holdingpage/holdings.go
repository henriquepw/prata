// Package holdingpage is the Investments screen: the account's holdings, the invested total and its evolution, and
// the holding sheet.
package holdingpage

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/henriquepw/prata/server/internal/l10n"
	"github.com/henriquepw/prata/server/internal/store"
	"github.com/henriquepw/prata/server/internal/web/components/ui/table"
	"github.com/henriquepw/prata/server/internal/web/components/view/layout"
	"github.com/henriquepw/prata/server/internal/web/form"
	"github.com/henriquepw/prata/server/internal/web/prefs"
	"github.com/henriquepw/prata/server/internal/web/session"
	"github.com/henriquepw/prata/server/pkg/id"
)

// Page is the holdings' handlers: the Investments screen and its sheet.
type Page struct {
	db    *store.Store
	shell layout.Func
}

// New returns the holdings page over db; shell reads the console chrome of an authenticated page, as web's shell does.
func New(db *store.Store, shell layout.Func) Page {
	return Page{db: db, shell: shell}
}

// holdingForm is the holding sheet: what the user typed, the stored holding when editing, its evolution, and an error
// message per field name, "form" holding a rejected commit.
type holdingForm struct {
	ID            id.ID
	Name          string
	Value         string
	Holding       store.Holding
	Evolution     []point
	Contributions []store.HoldingContribution
	Errors        map[string]string
}

// contributionForm is the contribution sheet of a holding: the kind, contribution or withdrawal, the amount and the
// date the user typed, and an error message per field name, "form" holding a rejected commit.
type contributionForm struct {
	HoldingID     id.ID
	Kind          string
	Amount        string
	ContributedOn string
	Errors        map[string]string
}

// withdrawal is the contribution kind that takes money out of a holding.
const withdrawal = "withdrawal"

// point is the invested total, or a holding's value, on the last day of Month, or today in the current month.
type point struct {
	Month time.Time
	Value int64
}

// holdingOrder is how the Investments table sorts by each column; a holding with one value has no change.
var holdingOrder = map[string]func(a, b store.Holding) int{
	"name":   func(a, b store.Holding) int { return table.CompareText(a.Name, b.Name) },
	"change": func(a, b store.Holding) int { return cmp.Compare(holdingChange(a), holdingChange(b)) },
	"yield":  func(a, b store.Holding) int { return cmp.Compare(a.Yield(), b.Yield()) },
	"amount": func(a, b store.Holding) int { return cmp.Compare(a.Value, b.Value) },
}

// holdingChange is the holding's change since its previous value, zero without one.
func holdingChange(h store.Holding) int64 {
	if h.Previous == nil {
		return 0
	}

	return h.Value - *h.Previous
}

// Holdings is the Investments screen.
func (p Page) Holdings(w http.ResponseWriter, r *http.Request) {
	accountID := session.From(r.Context()).AccountID
	holdings, err := p.db.Holdings(r.Context(), accountID)
	if err != nil {
		session.InternalError(w, "listing holdings", err)
		return
	}

	values, err := p.db.HoldingValues(r.Context(), accountID, "")
	if err != nil {
		session.InternalError(w, "listing holding values", err)
		return
	}

	s, ok := p.shell(w, r, "nav.investments")
	if !ok {
		return
	}

	sort := table.NewSort(r.URL.Query(), "name")
	kept := open(holdings)
	table.Apply(sort, kept, holdingOrder)

	session.Render(w, r, http.StatusOK, holdingsPage(s, holdings, kept, evolution(values, s.Now), sort))
}

// NewSheet is the sheet of a new holding.
func (p Page) NewSheet(w http.ResponseWriter, r *http.Request) {
	session.Render(w, r, http.StatusOK, holdingSheet(holdingForm{}))
}

// Edit is the sheet of a holding, with its evolution.
func (p Page) Edit(w http.ResponseWriter, r *http.Request) {
	fm, ok := p.storedForm(w, r)
	if !ok {
		return
	}

	session.Render(w, r, http.StatusOK, holdingSheet(fm))
}

// Save creates the holding with its first value, or renames the one in the path and, when a value was typed and the
// holding is manual, updates its value on today in the user's time zone. Zero closes a holding, so a new one needs more.
func (p Page) Save(w http.ResponseWriter, r *http.Request) {
	fm := holdingForm{Errors: map[string]string{}}
	if r.PathValue("id") != "" {
		var ok bool
		if fm, ok = p.storedForm(w, r); !ok {
			return
		}
	}

	fm.Name, fm.Value = strings.TrimSpace(r.PostFormValue("name")), r.PostFormValue("value")
	if fm.Name == "" {
		fm.Errors["name"] = l10n.T(r.Context(), "form.error.name")
	}

	cents, ok := prefs.ParseAmount(r.Context(), fm.Value)
	isNew := fm.ID == ""
	if !ok || cents < 0 || isNew && cents == 0 {
		fm.Errors["value"] = l10n.T(r.Context(), "holdings.error.value")
	}

	today := today(r)
	holding := store.Change{Entity: "HOLDING", EntityID: fm.ID, Kind: store.KindUpdate, Fields: map[string]any{"name": fm.Name}}
	if isNew {
		holding.EntityID, holding.Kind = id.New(), store.KindCreate
		session.Commit(p.db, w, r, fm.Errors, holdingSheet(fm), holding, store.NewHoldingValue(holding.EntityID, cents, today))
		return
	}

	changes := []store.Change{holding}
	if fm.Value != "" && fm.Holding.ConnectionID == nil && len(fm.Errors) == 0 {
		value, err := p.db.HoldingValueChange(r.Context(), fm.ID, cents, today)
		if err != nil {
			session.InternalError(w, "reading holding value", err)
			return
		}

		changes = append(changes, value)
	}

	session.Commit(p.db, w, r, fm.Errors, holdingSheet(fm), changes...)
}

// Delete tombstones the holding in the path and its whole history, which leaves the total in the past too.
func (p Page) Delete(w http.ResponseWriter, r *http.Request) {
	fm, ok := p.storedForm(w, r)
	if !ok {
		return
	}

	changes, err := p.db.HoldingDeletion(r.Context(), fm.ID)
	if err != nil {
		session.InternalError(w, "reading holding values", err)
		return
	}

	session.Commit(p.db, w, r, fm.Errors, holdingSheet(fm), changes...)
}

// storedForm fills the sheet with the live holding in the path and its evolution, answering 404 when the account
// has none.
func (p Page) storedForm(w http.ResponseWriter, r *http.Request) (holdingForm, bool) {
	accountID, holdingID := session.From(r.Context()).AccountID, id.ID(r.PathValue("id"))
	holding, err := p.db.Holding(r.Context(), accountID, holdingID)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return holdingForm{}, false
	}

	if err != nil {
		session.InternalError(w, "reading holding", err)
		return holdingForm{}, false
	}

	values, err := p.db.HoldingValues(r.Context(), accountID, holdingID)
	if err != nil {
		session.InternalError(w, "listing holding values", err)
		return holdingForm{}, false
	}

	contributions, err := p.db.HoldingContributions(r.Context(), accountID, holdingID)
	if err != nil {
		session.InternalError(w, "listing holding contributions", err)
		return holdingForm{}, false
	}

	now := time.Now().In(session.Location(r))

	return holdingForm{ID: holding.ID, Name: holding.Name, Holding: holding, Evolution: evolution(values, now), Contributions: contributions, Errors: map[string]string{}}, true
}

// NewContribution is the contribution sheet of the holding in the path, dated today.
func (p Page) NewContribution(w http.ResponseWriter, r *http.Request) {
	fm, ok := p.storedForm(w, r)
	if !ok {
		return
	}

	today := today(r)
	session.Render(w, r, http.StatusOK, contributionSheet(contributionForm{HoldingID: fm.ID, ContributedOn: today, Errors: map[string]string{}}))
}

// AddContribution records a contribution or withdrawal of the holding in the path, dated up to today and after its
// first value, which counts as the initial contribution (ADR 0007). A withdrawal takes at most the value on that day.
// On a manual holding it also moves that day's value by the amount; a connection's value comes only from Pluggy.
func (p Page) AddContribution(w http.ResponseWriter, r *http.Request) {
	fm, ok := p.storedForm(w, r)
	if !ok {
		return
	}

	cf := contributionForm{HoldingID: fm.ID, Kind: r.PostFormValue("kind"), Amount: r.PostFormValue("amount"), ContributedOn: r.PostFormValue("contributed_on"), Errors: map[string]string{}}
	cents, ok := prefs.ParseAmount(r.Context(), cf.Amount)
	if !ok || cents <= 0 {
		cf.Errors["amount"] = l10n.T(r.Context(), "form.error.amount")
	}

	if cf.Kind == withdrawal {
		cents = -cents
	}

	value, first, err := p.db.HoldingValueOn(r.Context(), fm.ID, cf.ContributedOn)
	if err != nil {
		session.InternalError(w, "reading holding value", err)
		return
	}

	today := today(r)
	if !form.IsDate(cf.ContributedOn) || cf.ContributedOn > today || cf.ContributedOn <= first {
		cf.Errors["contributed_on"] = l10n.T(r.Context(), "contributions.error.date", formatDay(r.Context(), first))
	}

	if -cents > value && cf.Errors["contributed_on"] == "" {
		cf.Errors["amount"] = l10n.T(r.Context(), "contributions.error.withdrawal", prefs.Money(r.Context(), value))
	}

	changes := []store.Change{store.NewHoldingContribution(fm.ID, cents, cf.ContributedOn)}
	if fm.Holding.ConnectionID == nil && len(cf.Errors) == 0 {
		point, err := p.db.HoldingValueChange(r.Context(), fm.ID, value+cents, cf.ContributedOn)
		if err != nil {
			session.InternalError(w, "reading the holding value of the day", err)
			return
		}

		changes = append(changes, point)
	}

	session.Commit(p.db, w, r, cf.Errors, contributionSheet(cf), changes...)
}

// DeleteContribution tombstones a contribution of the holding in the path, leaving its history of values alone.
func (p Page) DeleteContribution(w http.ResponseWriter, r *http.Request) {
	fm, ok := p.storedForm(w, r)
	if !ok {
		return
	}

	contributionID := id.ID(r.PathValue("contribution"))
	if !slices.ContainsFunc(fm.Contributions, func(c store.HoldingContribution) bool { return c.ID == contributionID }) {
		http.NotFound(w, r)
		return
	}

	session.Commit(p.db, w, r, fm.Errors, holdingSheet(fm), store.Change{Entity: "HOLDING_CONTRIBUTION", EntityID: contributionID, Kind: store.KindDelete})
}

// Close withdraws the whole value of the manual holding in the path today, which zeroes it and keeps its yield. On
// the day of its first value there is nothing to withdraw from yet, so it only zeroes.
func (p Page) Close(w http.ResponseWriter, r *http.Request) {
	fm, ok := p.storedForm(w, r)
	if !ok {
		return
	}

	if fm.Holding.ConnectionID != nil || fm.Holding.Value == 0 {
		http.NotFound(w, r)
		return
	}

	today := today(r)
	_, first, err := p.db.HoldingValueOn(r.Context(), fm.ID, today)
	if err != nil {
		session.InternalError(w, "reading holding value", err)
		return
	}

	point, err := p.db.HoldingValueChange(r.Context(), fm.ID, 0, today)
	if err != nil {
		session.InternalError(w, "reading the holding value of the day", err)
		return
	}

	changes := []store.Change{point}
	if first < today {
		changes = append(changes, store.NewHoldingContribution(fm.ID, -fm.Holding.Value, today))
	}

	session.Commit(p.db, w, r, fm.Errors, holdingSheet(fm), changes...)
}

// open keeps the holdings whose last value is not zero.
func open(holdings []store.Holding) []store.Holding {
	var kept []store.Holding
	for _, holding := range holdings {
		if holding.Value > 0 {
			kept = append(kept, holding)
		}
	}

	return kept
}

// total is the sum of the holdings' last values.
func total(holdings []store.Holding) int64 {
	var sum int64
	for _, holding := range holdings {
		sum += holding.Value
	}

	return sum
}

// today is the request's day in the user's time zone, as YYYY-MM-DD.
func today(r *http.Request) string {
	return time.Now().In(session.Location(r)).Format(time.DateOnly)
}

// formatDay writes a YYYY-MM-DD day in the request's date format, or the raw value when it does not parse.
func formatDay(ctx context.Context, day string) string {
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return day
	}

	return t.Format(prefs.DateLayout(ctx))
}

// contributed is the sum of the holdings' totals contributed.
func contributed(holdings []store.Holding) int64 {
	var sum int64
	for _, holding := range holdings {
		sum += holding.Contributed
	}

	return sum
}

// isStale reports whether a manual holding has no value in the month of now.
func isStale(holding store.Holding, now time.Time) bool {
	return holding.ConnectionID == nil && holding.ValuedOn < now.Format("2006-01")
}

// evolution is one point per month, from the month of the first value to the month of now: the sum, over the
// holdings, of the last value of each up to the month's last day, or up to today in the current month. values must
// be sorted by date.
func evolution(values []store.HoldingValue, now time.Time) []point {
	if len(values) == 0 {
		return nil
	}

	first, err := time.Parse(time.DateOnly, values[0].ValuedOn)
	if err != nil {
		return nil
	}

	today := now.Format(time.DateOnly)
	last := map[id.ID]int64{}
	var points []point
	i := 0
	for month := time.Date(first.Year(), first.Month(), 1, 0, 0, 0, 0, time.UTC); month.Format(time.DateOnly) <= today; month = month.AddDate(0, 1, 0) {
		end := min(month.AddDate(0, 1, -1).Format(time.DateOnly), today)
		for ; i < len(values) && values[i].ValuedOn <= end; i++ {
			last[values[i].HoldingID] = values[i].Value
		}

		var sum int64
		for _, value := range last {
			sum += value
		}

		points = append(points, point{Month: month, Value: sum})
	}

	return points
}
