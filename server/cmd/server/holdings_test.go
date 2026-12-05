package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henriquepw/prata/server/internal/openfinance"
	"github.com/henriquepw/prata/server/pkg/id"
)

func holdingForm(name, value string) url.Values {
	return url.Values{"name": {name}, "value": {value}}
}

func TestHoldings_CreateAndUpdateReachListTotalAndPull(t *testing.T) {
	w := newWebClient(t)
	today := time.Now().Format(time.DateOnly)

	w.mustSubmit(http.MethodPost, "/investments", holdingForm(" CDB Banco X ", "1.000,00"))
	ops := w.newOps()
	if len(ops) != 2 || ops[0].Entity != "HOLDING" || ops[0].Kind != "CREATE" || ops[0].Payload["name"] != "CDB Banco X" ||
		ops[1].Entity != "HOLDING_VALUE" || ops[1].Kind != "CREATE" || ops[1].Payload["holding_id"] != ops[0].EntityID ||
		ops[1].Payload["value"] != float64(100000) || ops[1].Payload["valued_on"] != today {
		t.Fatalf("ops after create = %+v, want a HOLDING CREATE and its first value dated today", ops)
	}

	holdingID := ops[0].EntityID
	w.assertBody("/investments", "CDB Banco X", "R$ 1.000,00")

	w.mustSubmit(http.MethodPost, "/investments/"+holdingID, holdingForm("CDB Banco X", "1.050,00"))
	ops = w.newOps()
	if len(ops) != 1 || ops[0].Entity != "HOLDING_VALUE" || ops[0].Kind != "UPDATE" || ops[0].EntityID == holdingID ||
		ops[0].Payload["value"] != float64(105000) {
		t.Errorf("ops after a second update today = %+v, want one UPDATE of today's value", ops)
	}

	w.assertBody("/investments", "R$ 1.050,00")
}

// createHolding creates a manual holding on the web and returns its id and the id of its first value.
func (w *webClient) createHolding(name, value string) (holdingID, valueID string) {
	w.t.Helper()
	w.mustSubmit(http.MethodPost, "/investments", holdingForm(name, value))
	ops := w.newOps()

	return ops[0].EntityID, ops[1].EntityID
}

// backdate moves a holding value to an earlier day through the device, as history the web cannot write.
func (w *webClient) backdate(valueID, day string) {
	w.t.Helper()
	if result := w.push(w.op("HOLDING_VALUE", valueID, "UPDATE", map[string]any{"valued_on": day})); len(result.Rejected) > 0 {
		w.t.Fatalf("backdating %s rejected: %+v", valueID, result.Rejected)
	}

	w.newOps()
}

// pushValue adds a value of the holding on day through the device.
func (w *webClient) pushValue(holdingID, day string, cents int) {
	w.t.Helper()
	result := w.push(w.op("HOLDING_VALUE", id.New().String(), "CREATE", map[string]any{
		"holding_id": holdingID, "value": cents, "valued_on": day, "created_at": day + "T12:00:00Z", "updated_at": day + "T12:00:00Z",
	}))
	if len(result.Rejected) > 0 {
		w.t.Fatalf("value of %s on %s rejected: %+v", holdingID, day, result.Rejected)
	}

	w.newOps()
}

// monthsAgo is the day of the month n months before now, clamped to the 1st so it never overflows.
func monthsAgo(n int) string {
	now := time.Now()

	return time.Date(now.Year(), now.Month()-time.Month(n), 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

func TestHoldings_TotalSumsTheLastKnownValueOfEach(t *testing.T) {
	w := newWebClient(t)
	cdb, cdbValue := w.createHolding("CDB", "1.000,00")
	w.backdate(cdbValue, monthsAgo(2))
	tesouro, tesouroValue := w.createHolding("Tesouro", "500,00")
	w.backdate(tesouroValue, monthsAgo(2))
	w.pushValue(tesouro, monthsAgo(1), 60000)

	w.assertBody("/investments", "Total investido", "R$ 1.600,00", "+R$ 100,00")

	page := get(w.handler, "/investments", w.cookie).Body.String()
	if !strings.Contains(page, "R$ 1.500,00 → ") || strings.Count(page, "<polyline") != 1 {
		t.Errorf("evolution chart should start at R$ 1.500,00 two months ago: %s", page)
	}

	if !strings.Contains(get(w.handler, "/investments/"+cdb, w.cookie).Body.String(), "<polyline") {
		t.Error("holding sheet lacks its evolution chart")
	}
}

func TestHoldings_ManualWithoutValueThisMonthIsStaleUntilUpdated(t *testing.T) {
	w := newWebClient(t)
	cdb, cdbValue := w.createHolding("CDB", "1.000,00")
	w.backdate(cdbValue, monthsAgo(1))

	w.assertBody("/investments", "[desatualizada]")

	w.mustSubmit(http.MethodPost, "/investments/"+cdb, holdingForm("CDB", "1.000,00"))
	if body := get(w.handler, "/investments", w.cookie).Body.String(); strings.Contains(body, "[desatualizada]") {
		t.Errorf("holding updated this month is still stale: %s", body)
	}
}

func TestHoldings_ZeroClosesWithoutChangingThePastTotal(t *testing.T) {
	w := newWebClient(t)
	cdb, cdbValue := w.createHolding("CDB", "1.000,00")
	w.backdate(cdbValue, monthsAgo(1))

	w.mustSubmit(http.MethodPost, "/investments/"+cdb, holdingForm("CDB", "0"))
	if ops := w.newOps(); len(ops) != 1 || ops[0].Kind != "CREATE" || ops[0].Payload["value"] != float64(0) {
		t.Errorf("ops after closing = %+v, want a zero value", ops)
	}

	page := get(w.handler, "/investments", w.cookie).Body.String()
	if strings.Contains(page, ">CDB") || !strings.Contains(page, "R$ 1.000,00 → ") {
		t.Errorf("closed holding should leave the list and keep last month's total: %s", page)
	}
}

func TestHoldings_DeleteRemovesTheHoldingAndItsPast(t *testing.T) {
	w := newWebClient(t)
	cdb, cdbValue := w.createHolding("CDB", "1.000,00")
	w.backdate(cdbValue, monthsAgo(1))
	w.pushValue(cdb, time.Now().Format(time.DateOnly), 110000)
	w.createHolding("Tesouro", "50,00")

	w.mustSubmit(http.MethodDelete, "/investments/"+cdb, nil)
	ops := w.newOps()
	if len(ops) != 3 || ops[0].Entity != "HOLDING" || ops[1].Kind != "DELETE" || ops[2].Kind != "DELETE" {
		t.Errorf("ops after delete = %+v, want the holding and its two values deleted", ops)
	}

	page := get(w.handler, "/investments", w.cookie).Body.String()
	if strings.Contains(page, ">CDB") || strings.Contains(page, "1.000,00") || strings.Contains(page, "1.100,00") {
		t.Errorf("deleted holding still shows, now or in the past: %s", page)
	}

	if code := get(w.handler, "/investments/"+cdb, w.cookie).Code; code != http.StatusNotFound {
		t.Errorf("sheet of deleted holding = %d, want %d", code, http.StatusNotFound)
	}
}

func TestHoldings_InvalidFormIs422AndWritesNothing(t *testing.T) {
	tests := []struct {
		name    string
		form    url.Values
		message string
	}{
		{"blank name", holdingForm(" ", "10,00"), "Informe um nome."},
		{"zero value", holdingForm("CDB", "0"), "Informe um valor maior que zero."},
		{"negative value", holdingForm("CDB", "-5,00"), "Informe um valor maior que zero."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWebClient(t)
			response := w.submit(http.MethodPost, "/investments", tt.form)
			if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), tt.message) {
				t.Errorf("create = %d, want %d with %q: %s", response.Code, http.StatusUnprocessableEntity, tt.message, response.Body)
			}

			if ops := w.newOps(); len(ops) != 0 {
				t.Errorf("ops after invalid create = %+v, want none", ops)
			}
		})
	}
}

func TestHoldings_RequireSession(t *testing.T) {
	handler := newHandler(openStore(t), config{})
	signupKey(t, handler, newSignup())

	assertRedirectsToLogin(t, get(handler, "/investments"))
}

// pluggyInvestment is the JSON of one entry of GET /investments; balance is the literal Pluggy sends, in reais.
func pluggyInvestment(id, name string, balance any) map[string]any {
	return map[string]any{"id": id, "name": name, "balance": balance, "currencyCode": "BRL", "status": "ACTIVE", "type": "FIXED_INCOME"}
}

// serveInvestments makes the fake answer GET /investments for pluggyItemID with these investments, one per page.
func (f *fakePluggy) serveInvestments(investments ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.investments = investments
}

// connectedWithInvestments is a web client whose Connection already fetched these investments.
func connectedWithInvestments(t *testing.T, investments ...map[string]any) (*webClient, *fakePluggy) {
	t.Helper()
	w, fake := connected(t)
	fake.serveAccounts()
	fake.serveInvestments(investments...)
	if !w.connect(pluggyItemID) {
		t.Fatal("POST /connections did not reload the page")
	}

	return w, fake
}

func TestHoldingsFetch_CreatesOneHoldingPerInvestmentAndWritesOnlyChanges(t *testing.T) {
	w, fake := connectedWithInvestments(t,
		pluggyInvestment("i1", "CDB Pluggy", 1000.5),
		pluggyInvestment("i2", "Fundo DI", "250"),
		map[string]any{"id": "i3", "name": "Dólar", "balance": 10, "currencyCode": "USD"},
	)

	ops := w.newOps()
	if len(ops) != 4 || ops[0].Entity != "HOLDING" || ops[0].Payload["name"] != "CDB Pluggy" || ops[1].Payload["value"] != float64(100050) ||
		ops[2].Payload["name"] != "Fundo DI" || ops[3].Payload["value"] != float64(25000) || ops[0].DeviceID == w.deviceID {
		t.Fatalf("ops after the first fetch = %+v, want two holdings from the web device, each with its value, and no USD one", ops)
	}

	w.assertBody("/investments", "CDB Pluggy", "R$ 1.000,50", "Fundo DI", "R$ 1.250,50")
	if body := get(w.handler, "/investments", w.cookie).Body.String(); strings.Contains(body, "[desatualizada]") || strings.Contains(body, "Dólar") {
		t.Errorf("connection holdings are never stale and USD is skipped: %s", body)
	}

	w.fetchNow()
	if ops := w.newOps(); len(ops) != 0 {
		t.Errorf("ops after fetching the same values = %+v, want none", ops)
	}

	fake.serveInvestments(pluggyInvestment("i1", "CDB Pluggy", 1010), pluggyInvestment("i2", "Fundo DI", "250"))
	w.fetchNow()
	if ops := w.newOps(); len(ops) != 1 || ops[0].Kind != "UPDATE" || ops[0].Payload["value"] != float64(101000) {
		t.Errorf("ops after one value changed today = %+v, want one UPDATE of today's value", ops)
	}
}

func TestHoldingsFetch_KeepsTheRenameAndTheValueIsNotEditable(t *testing.T) {
	w, fake := connectedWithInvestments(t, pluggyInvestment("i1", "CDB Pluggy", 1000))
	holdingID := w.newOps()[0].EntityID

	w.mustSubmit(http.MethodPost, "/investments/"+holdingID, holdingForm("Meu CDB", "5,00"))
	if ops := w.newOps(); len(ops) != 1 || ops[0].Entity != "HOLDING" || ops[0].Payload["name"] != "Meu CDB" {
		t.Errorf("ops after renaming = %+v, want only the rename, no value", ops)
	}

	fake.serveInvestments(pluggyInvestment("i1", "CDB Pluggy", 1100))
	w.fetchNow()
	w.newOps()
	w.assertBody("/investments", "Meu CDB", "R$ 1.100,00")
	if body := get(w.handler, "/investments", w.cookie).Body.String(); strings.Contains(body, "CDB Pluggy") {
		t.Errorf("fetch overwrote the rename: %s", body)
	}
}

func TestHoldingsFetch_NeverRecreatesADeletedHolding(t *testing.T) {
	w, _ := connectedWithInvestments(t, pluggyInvestment("i1", "Previdência", 1000))
	holdingID := w.newOps()[0].EntityID

	w.mustSubmit(http.MethodDelete, "/investments/"+holdingID, nil)
	w.newOps()
	w.fetchNow()
	if ops := w.newOps(); len(ops) != 0 {
		t.Errorf("ops after fetching a deleted holding = %+v, want none", ops)
	}
}

func TestHoldingsFetch_ClosesTheHoldingThatLeftOrWasWithdrawn(t *testing.T) {
	withdrawn := pluggyInvestment("i2", "Fundo", 0)
	withdrawn["status"] = "TOTAL_WITHDRAWAL"
	w, fake := connectedWithInvestments(t, pluggyInvestment("i1", "CDB", 1000), pluggyInvestment("i2", "Fundo", 500))
	w.newOps()

	fake.serveInvestments(withdrawn)
	w.fetchNow()
	ops := w.newOps()
	if len(ops) != 2 || ops[0].Payload["value"] != float64(0) || ops[1].Payload["value"] != float64(0) {
		t.Errorf("ops after both left = %+v, want each closed with a zero", ops)
	}

	if body := get(w.handler, "/investments", w.cookie).Body.String(); strings.Contains(body, ">CDB") || strings.Contains(body, ">Fundo") {
		t.Errorf("closed connection holdings still listed: %s", body)
	}
}

func TestHoldingsFetch_RemovingTheConnectionMakesItsHoldingsManual(t *testing.T) {
	w, _ := connectedWithInvestments(t, pluggyInvestment("i1", "CDB", 1000))
	holdingID := w.newOps()[0].EntityID

	w.mustSubmit(http.MethodDelete, "/connections/"+w.connectionID(), nil)
	ops := w.newOps()
	if len(ops) != 1 || ops[0].EntityID != holdingID || ops[0].Kind != "UPDATE" || ops[0].Payload["connection_id"] != nil {
		t.Fatalf("ops after removing the connection = %+v, want the holding without connection", ops)
	}

	w.mustSubmit(http.MethodPost, "/investments/"+holdingID, holdingForm("CDB", "1.200,00"))
	if ops := w.newOps(); len(ops) != 1 || ops[0].Payload["value"] != float64(120000) {
		t.Errorf("ops after updating the now manual holding = %+v, want its new value", ops)
	}
}

func TestHoldingsFetch_PeriodicFetchReadsEveryConnection(t *testing.T) {
	w, fake := connectedWithInvestments(t, pluggyInvestment("i1", "CDB", 1000))
	w.newOps()
	fake.serveInvestments(pluggyInvestment("i1", "CDB", 1200))

	fetcher := openfinance.Fetcher{DB: w.db, Config: fake.config().openFinance()}
	if err := fetcher.Fetch(context.Background(), "", time.Now()); err != nil {
		t.Fatal(err)
	}

	if ops := w.newOps(); len(ops) != 1 || ops[0].Payload["value"] != float64(120000) {
		t.Errorf("ops after the periodic fetch = %+v, want the new value", ops)
	}
}

func TestHoldingsFetch_UnreadableBalanceLeavesTheHoldingAlone(t *testing.T) {
	w, fake := connectedWithInvestments(t, pluggyInvestment("i1", "CDB", 1000))
	w.newOps()

	fake.serveInvestments(pluggyInvestment("i1", "CDB", -1))
	w.fetchNow()
	if ops := w.newOps(); len(ops) != 0 {
		t.Errorf("ops after a negative balance = %+v, want none", ops)
	}
}
