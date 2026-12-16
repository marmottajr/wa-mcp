// Package state guarda o estado de ligação em memória (lido por get_connection_status).
package state

import (
	"sync"
	"time"
)

type Disconnect struct {
	TS     int64  `json:"ts_ms"`
	Reason string `json:"reason"`
}

type Snapshot struct {
	State          string      `json:"state"` // online|connecting|offline|logged_out|pairing_required|banned|client_outdated|stream_replaced|stub
	OwnJID         string      `json:"own_jid,omitempty"`
	DeviceName     string      `json:"device_name"`
	ConnectedSince int64       `json:"connected_since_ms,omitempty"`
	LastDisconnect *Disconnect `json:"last_disconnect,omitempty"`
	HistoryState   string      `json:"history_sync_state"` // idle|running|done
	LastBatchTS    int64       `json:"history_last_batch_ms,omitempty"`
	HistoryBatches int64       `json:"history_batches"`
	HistoryMsgs    int64       `json:"history_messages_received"`
	PairingOpen    bool        `json:"pairing_window_open"`
	QRExpiresAt    int64       `json:"qr_expires_at_ms,omitempty"`
}

type State struct {
	mu sync.RWMutex
	s  Snapshot
}

func New(deviceName string) *State {
	return &State{s: Snapshot{State: "offline", DeviceName: deviceName, HistoryState: "idle"}}
}

func (st *State) Get() Snapshot {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s
}

func (st *State) Update(f func(*Snapshot)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	f(&st.s)
}

func (st *State) SetState(s string) { st.Update(func(x *Snapshot) { x.State = s }) }

func (st *State) Connected(jid string) {
	st.Update(func(x *Snapshot) { x.State = "online"; x.OwnJID = jid; x.ConnectedSince = time.Now().UnixMilli() })
}

func (st *State) Disconnected(state, reason string) {
	st.Update(func(x *Snapshot) {
		x.State = state
		x.ConnectedSince = 0
		x.LastDisconnect = &Disconnect{TS: time.Now().UnixMilli(), Reason: reason}
	})
}
