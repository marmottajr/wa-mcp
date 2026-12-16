// Package whatsmeow is the ONLY package that imports go.mau.fi/whatsmeow.
package whatsmeow

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"wa-mcp/internal/wa"
)

type Options struct {
	DeviceName      string
	PlatformType    string // DESKTOP|CHROME|...
	RequireFullSync bool
	Log             waLog.Logger
}

type Adapter struct {
	mu      sync.Mutex
	cli     *whatsmeow.Client
	device  *store.Device
	handler wa.Handler
	cont    *sqlstore.Container
	base    context.Context // process lifetime: the whatsmeow socket is bound to this context
}

// ConfigureDeviceProps applies the device profile BEFORE pairing (§1.10).
func ConfigureDeviceProps(o Options) {
	store.SetOSInfo(o.DeviceName, [3]uint32{1, 0, 0})
	if v, ok := waCompanionReg.DeviceProps_PlatformType_value[strings.ToUpper(o.PlatformType)]; ok {
		store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_PlatformType(v).Enum()
	}
	store.DeviceProps.RequireFullSync = proto.Bool(o.RequireFullSync)
	h := store.DeviceProps.HistorySyncConfig
	h.FullSyncDaysLimit = proto.Uint32(3650) // request the maximum (the phone decides)
	h.FullSyncSizeMbLimit = proto.Uint32(10240)
	h.StorageQuotaMb = proto.Uint32(10240)
	h.RecentSyncDaysLimit = proto.Uint32(3650)
}

// New opens session.db (already opened as *sql.DB, driver "sqlite") and prepares the client.
func New(ctx context.Context, sessionDB *sql.DB, o Options) (*Adapter, error) {
	ConfigureDeviceProps(o)
	log := o.Log
	if log == nil {
		log = waLog.Noop
	}
	cont := sqlstore.NewWithDB(sessionDB, "sqlite", log.Sub("store"))
	if err := cont.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("session.db upgrade: %w", err)
	}
	dev, err := cont.GetFirstDevice(ctx)
	if err != nil {
		return nil, err
	}
	cli := whatsmeow.NewClient(dev, log.Sub("client"))
	cli.EnableAutoReconnect = false // the supervisor does exponential backoff with jitter (§1.10)
	cli.SynchronousAck = true       // ack only after storing (no losses on kill -9)
	cli.AutomaticMessageRerequestFromPhone = true
	a := &Adapter{cli: cli, device: dev, cont: cont, base: ctx}
	cli.AddEventHandler(a.dispatch)
	return a, nil
}

func (a *Adapter) SetHandler(h wa.Handler) { a.mu.Lock(); a.handler = h; a.mu.Unlock() }
func (a *Adapter) IsPaired() bool          { return a.cli.Store.ID != nil }
func (a *Adapter) IsConnected() bool       { return a.cli.IsConnected() }
func (a *Adapter) Disconnect()             { a.cli.Disconnect() }
func (a *Adapter) Close() error            { a.cli.Disconnect(); return a.cont.Close() }

func (a *Adapter) OwnJID() string {
	if a.cli.Store.ID == nil {
		return ""
	}
	return a.cli.Store.ID.ToNonAD().String()
}

func (a *Adapter) Version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == "go.mau.fi/whatsmeow" {
				return d.Version
			}
		}
	}
	return "unknown"
}

// Connect: the context passed to whatsmeow governs the socket's LIFETIME (handler queue, keepalive);
// cancelling it after Connect() drops the connection right afterwards (bug of 05/12: "disconnected" in
// a loop). Hence the process context is used, and the caller's ctx only bounds the connect time.
func (a *Adapter) Connect(ctx context.Context) error {
	done := make(chan error, 1)
	go func() { done <- a.cli.ConnectContext(a.base) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		a.cli.Disconnect()
		return ctx.Err()
	}
}

func (a *Adapter) StartPairing(ctx context.Context) (<-chan wa.QRItem, error) {
	if a.IsPaired() {
		return nil, errors.New("already paired")
	}
	ch, err := a.cli.GetQRChannel(ctx)
	if err != nil {
		return nil, err
	}
	if err := a.cli.ConnectContext(a.base); err != nil {
		return nil, err
	}
	out := make(chan wa.QRItem, 4)
	go func() {
		defer close(out)
		for it := range ch {
			out <- wa.QRItem{Code: it.Code, Timeout: it.Timeout, Event: it.Event}
		}
	}()
	return out, nil
}

func (a *Adapter) PairPhone(ctx context.Context, phone string) (string, error) {
	phone = strings.TrimPrefix(strings.TrimSpace(phone), "+")
	return a.cli.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
}

func (a *Adapter) RequestAppStateRecovery(ctx context.Context, name string) error {
	_, err := a.cli.SendPeerMessage(ctx, whatsmeow.BuildAppStateRecoveryRequest(appstate.WAPatchName(name)))
	return err
}

func jidStr(j types.JID) string {
	if j.IsEmpty() {
		return ""
	}
	return j.ToNonAD().String()
}

// rawMessage is the persisted format of events.Message: info (JSON) + message (protobuf).
type rawMessage struct {
	Info       types.MessageInfo `json:"info"`
	Message    []byte            `json:"message_pb"`
	IsEdit     bool              `json:"is_edit,omitempty"`
	RetryCount int               `json:"retry_count,omitempty"`
	SentVia    string            `json:"sent_via,omitempty"` // "wa-mcp": sent by this service (Stage 4)
}

func (a *Adapter) emit(ev wa.Event) {
	a.mu.Lock()
	h := a.handler
	a.mu.Unlock()
	if h == nil {
		return
	}
	if err := h(context.Background(), ev); err != nil {
		// Returning an error does not prevent the library's ack; the handler is responsible for storing
		// durably. Errors go to the handler's log.
		_ = err
	}
}

func (a *Adapter) dispatch(raw any) {
	switch e := raw.(type) {
	case *events.Connected:
		a.emit(wa.Event{Kind: wa.EvConnected})
	case *events.Disconnected:
		a.emit(wa.Event{Kind: wa.EvDisconnected})
	case *events.KeepAliveTimeout:
		a.emit(wa.Event{Kind: wa.EvKeepAliveTimeout, Detail: fmt.Sprintf("errors=%d", e.ErrorCount), LastSuccess: e.LastSuccess})
	case *events.KeepAliveRestored:
		a.emit(wa.Event{Kind: wa.EvKeepAliveRestored})
	case *events.LoggedOut:
		a.emit(wa.Event{Kind: wa.EvLoggedOut, Detail: e.Reason.String()})
	case *events.StreamReplaced:
		a.emit(wa.Event{Kind: wa.EvStreamReplaced})
	case *events.TemporaryBan:
		a.emit(wa.Event{Kind: wa.EvTemporaryBan, Detail: e.String(), BanExpire: e.Expire})
	case *events.ConnectFailure:
		a.emit(wa.Event{Kind: wa.EvConnectFailure, Detail: fmt.Sprintf("%d %s", int(e.Reason), e.Reason.String()), IsLogout: e.Reason.IsLoggedOut()})
	case *events.ClientOutdated:
		a.emit(wa.Event{Kind: wa.EvClientOutdated})
	case *events.AppStateSyncError:
		a.emit(wa.Event{Kind: wa.EvAppStateError, AppStateName: string(e.Name), Detail: "app state sync error"})
	case *events.OfflineSyncCompleted:
		a.emit(wa.Event{Kind: wa.EvOfflineSyncDone, Detail: fmt.Sprintf("count=%d", e.Count)})
	case *events.PairSuccess:
		a.emit(wa.Event{Kind: wa.EvPairSuccess, Detail: e.Platform})
	case *events.Message:
		pb, _ := proto.Marshal(e.Message)
		b, _ := json.Marshal(rawMessage{Info: e.Info, Message: pb, IsEdit: e.IsEdit, RetryCount: e.RetryCount})
		a.emit(wa.Event{Kind: wa.EvMessage, WAMessageID: e.Info.ID, ChatJID: jidStr(e.Info.Chat), SenderJID: jidStr(e.Info.Sender),
			EventTS: e.Info.Timestamp, Payload: b, PayloadFormat: "events.Message/json+pb/v1", DedupeSuffix: contentMark(pb)})
	case *events.UndecryptableMessage:
		b, _ := json.Marshal(e)
		a.emit(wa.Event{Kind: wa.EvUndecryptable, WAMessageID: e.Info.ID, ChatJID: jidStr(e.Info.Chat), SenderJID: jidStr(e.Info.Sender),
			EventTS: e.Info.Timestamp, Payload: b, PayloadFormat: "events.UndecryptableMessage/json/v1"})
	case *events.Receipt:
		b, _ := json.Marshal(e)
		a.emit(wa.Event{Kind: wa.EvReceipt, ChatJID: jidStr(e.Chat), SenderJID: jidStr(e.Sender), EventTS: e.Timestamp,
			Payload: b, PayloadFormat: "events.Receipt/json/v1"})
	case *events.HistorySync:
		pb, err := proto.Marshal(e.Data)
		if err != nil {
			return
		}
		msgs := 0
		for _, c := range e.Data.GetConversations() {
			msgs += len(c.GetMessages())
		}
		a.emit(wa.Event{Kind: wa.EvHistorySync, Payload: pb, PayloadFormat: "waHistorySync.HistorySync/pb/v1",
			HistoryType: e.Data.GetSyncType().String(), HistoryChunk: int(e.Data.GetChunkOrder()), HistoryProgress: int(e.Data.GetProgress()),
			HistoryConvs: len(e.Data.GetConversations()), HistoryMsgs: msgs})
	case *events.QR:
		// not stored
	default:
		// Other events (groups, contacts, app-state, calls, photos…) → raw_events "other".
		b, err := json.Marshal(e)
		if err != nil {
			return
		}
		a.emit(wa.Event{Kind: wa.EvOther, Subtype: fmt.Sprintf("%T", e), Payload: b, PayloadFormat: "json/v1"})
	}
}

// contentMark: short mark of a message's content (protobuf); distinguishes the "sender key only" event
// from the event with the content, which share the same id.
func contentMark(pb []byte) string {
	h := sha256.Sum256(pb)
	return hex.EncodeToString(h[:8])
}
