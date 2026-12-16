package whatsmeow

import (
	"context"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"

	"wa-mcp/internal/wa"
)

// ContactSnapshot lê (só leitura, pela API da biblioteca) os contactos que o whatsmeow guardou
// do app state do telemóvel principal: nome na agenda, nome comercial e push name, mais o
// mapeamento LID↔PN. Não toca na rede nem na sessão.
func (a *Adapter) ContactSnapshot(ctx context.Context) ([]wa.ContactEntry, error) {
	st := a.cli.Store
	if st == nil || st.Contacts == nil {
		return nil, nil
	}
	all, err := st.Contacts.GetAllContacts(ctx)
	if err != nil {
		return nil, err
	}
	var pns []types.JID
	for j := range all {
		if j.Server == types.DefaultUserServer {
			pns = append(pns, j)
		}
	}
	lids := map[types.JID]types.JID{}
	if st.LIDs != nil {
		for i := 0; i < len(pns); i += 400 {
			end := i + 400
			if end > len(pns) {
				end = len(pns)
			}
			m, err := st.LIDs.GetManyLIDsForPNs(ctx, pns[i:end])
			if err != nil {
				break // o mapeamento é um extra: os nomes continuam a valer
			}
			for k, v := range m {
				lids[k] = v
			}
		}
	}
	out := make([]wa.ContactEntry, 0, len(all))
	for j, ci := range all {
		if j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer {
			continue
		}
		e := wa.ContactEntry{JID: js(j), AgendaName: ci.FullName, AgendaFirst: ci.FirstName, BusinessName: ci.BusinessName, PushName: ci.PushName}
		switch j.Server {
		case types.DefaultUserServer:
			if l, ok := lids[j]; ok && !l.IsEmpty() {
				e.AltJID = js(l)
			}
		case types.HiddenUserServer:
			if st.LIDs != nil {
				if pn, err := st.LIDs.GetPNForLID(ctx, j); err == nil && !pn.IsEmpty() {
					e.AltJID = js(pn)
				}
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, k int) bool { return strings.Compare(out[i].JID, out[k].JID) < 0 })
	return out, nil
}

// SyncContactsState pede ao servidor o app state "critical_unblock_low" (onde vivem os contactos
// da agenda). full=true descarta a versão local e volta a pedir o snapshot completo — SEM
// re-emparelhar. As chaves de sync já estão na sessão; se faltarem, a biblioteca pede-as ao telemóvel.
func (a *Adapter) SyncContactsState(ctx context.Context, full bool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return a.cli.FetchAppState(ctx, appstate.WAPatchCriticalUnblockLow, full, false)
}
