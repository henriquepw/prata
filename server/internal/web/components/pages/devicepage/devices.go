// Package devicepage is the Dispositivos screen and its activity log.
package devicepage

import (
	"errors"
	"net/http"
	"strings"

	"github.com/henriquepw/prata/server/internal/store"
	"github.com/henriquepw/prata/server/internal/web/components/ui/table"
	"github.com/henriquepw/prata/server/internal/web/components/view/layout"
	"github.com/henriquepw/prata/server/internal/web/session"
	"github.com/henriquepw/prata/server/pkg/id"
)

// Page is the Dispositivos handlers.
type Page struct {
	db    *store.Store
	shell layout.Func
}

// deviceOrder is how the Devices table sorts by each column.
var deviceOrder = map[string]func(a, b store.Device) int{
	"name":      func(a, b store.Device) int { return table.CompareText(a.Name, b.Name) },
	"last_seen": func(a, b store.Device) int { return strings.Compare(a.LastSeenAt, b.LastSeenAt) },
	"created":   func(a, b store.Device) int { return strings.Compare(a.CreatedAt, b.CreatedAt) },
}

// New returns the devices page over db; shell reads the console chrome of an authenticated page, as web's shell does.
func New(db *store.Store, shell layout.Func) Page {
	return Page{db: db, shell: shell}
}

// Devices is the Dispositivos screen.
func (p Page) Devices(w http.ResponseWriter, r *http.Request) {
	devices, err := p.db.Devices(r.Context(), session.From(r.Context()).AccountID)
	if err != nil {
		session.InternalError(w, "listing devices", err)
		return
	}

	activity, err := p.db.Activity(r.Context(), session.From(r.Context()).AccountID)
	if err != nil {
		session.InternalError(w, "reading activity", err)
		return
	}

	s, ok := p.shell(w, r, "nav.devices")
	if !ok {
		return
	}

	sort := table.NewSort(r.URL.Query(), "-created")
	table.Apply(sort, devices, deviceOrder)

	session.Render(w, r, http.StatusOK, devicesPage(s, devices, activity, sort))
}

// Revoke revokes the account's device.
func (p Page) Revoke(w http.ResponseWriter, r *http.Request) {
	err := p.db.RevokeDevice(r.Context(), session.From(r.Context()).AccountID, id.ID(r.PathValue("id")))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}

	if err != nil {
		session.InternalError(w, "revoking device", err)
		return
	}

	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusNoContent)
}
