package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/util/configupgrade"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
)

// fakeConnector is an in-memory network: no sockets, no servers. It is the network the tests
// drive bridgev2 with, the way a real connector would.
type fakeConnector struct {
	br *bridgev2.Bridge

	// minimal makes logins whose client supports nothing but plain sends.
	minimal bool
	// takesMarkedUnread gives the client bridgev2's "mark as unread" handler, as LinkedIn's has.
	takesMarkedUnread bool
	// markedUnread records each HandleMarkedUnread, true for set and false for clear.
	markedUnread []bool

	mu       sync.Mutex
	clients  []*fakeClient
	history  map[networkid.PortalID][]*bridgev2.BackfillMessage
	sent     []string
	sendSeq  int
	readRecs atomic.Int32
	unreacts atomic.Int32
	lastRead atomic.Pointer[bridgev2.MatrixReadReceipt]
}

var (
	fakeMu   sync.Mutex
	fakeLast *fakeConnector
	fakeNext = func() *fakeConnector { return &fakeConnector{} }
)

func init() {
	registerNetwork(&Network{Name: testNetworkName, New: func() bridgev2.NetworkConnector {
		fakeMu.Lock()
		defer fakeMu.Unlock()
		c := fakeNext()
		if c.history == nil {
			c.history = map[networkid.PortalID][]*bridgev2.BackfillMessage{}
		}
		fakeLast = c
		return c
	}})
}

func currentFake() *fakeConnector {
	fakeMu.Lock()
	defer fakeMu.Unlock()
	return fakeLast
}

func (f *fakeConnector) Init(br *bridgev2.Bridge)        { f.br = br }
func (f *fakeConnector) Start(ctx context.Context) error { return nil }
func (f *fakeConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{DisplayName: "Fake", NetworkID: "fake", BeeperBridgeType: "fake", DefaultCommandPrefix: "!fake"}
}
func (f *fakeConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{Ghost: func() any { return &map[string]any{} }}
}

// GetCapabilities asks for implicit read receipts, as Meta and Signal do. The helper must turn
// that off.
func (f *fakeConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{ImplicitReadReceipts: true}
}

func (f *fakeConnector) GetConfig() (string, any, configupgrade.Upgrader) { return "", nil, nil }
func (f *fakeConnector) GetBridgeInfoVersion() (int, int)                 { return 1, 1 }

func (f *fakeConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	base := &fakeClient{f: f, login: login}
	f.mu.Lock()
	f.clients = append(f.clients, base)
	f.mu.Unlock()
	switch {
	case f.minimal:
		login.Client = base
	case f.takesMarkedUnread:
		login.Client = &markedUnreadClient{fullClient: &fullClient{fakeClient: base}}
	default:
		login.Client = &fullClient{fakeClient: base}
	}
	return nil
}

func (f *fakeConnector) markedUnreadCalls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.markedUnread...)
}

// markedUnreadClient is a full client that also takes "mark as unread".
type markedUnreadClient struct{ *fullClient }

var _ bridgev2.MarkedUnreadHandlingNetworkAPI = (*markedUnreadClient)(nil)

func (c *markedUnreadClient) HandleMarkedUnread(ctx context.Context, msg *bridgev2.MatrixMarkedUnread) error {
	c.f.mu.Lock()
	c.f.markedUnread = append(c.f.markedUnread, msg.Content.Unread)
	c.f.mu.Unlock()
	return nil
}

func (f *fakeConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{
		{ID: "phone", Name: "Phone number", Description: "Log in with a code"},
		{ID: "qr", Name: "QR code", Description: "Scan a code"},
	}
}

func (f *fakeConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	switch flowID {
	case "phone", "qr":
		return &fakeLogin{f: f, user: user, flow: flowID}, nil
	}
	return nil, bridgev2.ErrInvalidLoginFlowID
}

func (f *fakeConnector) client() *fakeClient {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.clients) == 0 {
		return nil
	}
	return f.clients[len(f.clients)-1]
}

type fakeLogin struct {
	f    *fakeConnector
	user *bridgev2.User
	flow string
	step int
}

var (
	_ bridgev2.LoginProcessUserInput      = (*fakeLogin)(nil)
	_ bridgev2.LoginProcessDisplayAndWait = (*fakeLogin)(nil)
)

func (l *fakeLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	if l.flow == "qr" {
		return &bridgev2.LoginStep{
			Type: bridgev2.LoginStepTypeDisplayAndWait, StepID: "fake.qr", Instructions: "Scan this",
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{Type: bridgev2.LoginDisplayTypeQR, Data: "fake://qr/1"},
		}, nil
	}
	return &bridgev2.LoginStep{
		Type: bridgev2.LoginStepTypeUserInput, StepID: "fake.phone", Instructions: "Enter your number",
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{
			{Type: bridgev2.LoginInputFieldTypePhoneNumber, ID: "phone", Name: "Phone number"},
		}},
	}, nil
}

func (l *fakeLogin) Cancel() {}

func (l *fakeLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	l.step++
	switch l.step {
	case 1:
		if input["phone"] != "+15125550100" {
			return nil, fmt.Errorf("unexpected phone %q", input["phone"])
		}
		return &bridgev2.LoginStep{
			Type: bridgev2.LoginStepTypeUserInput, StepID: "fake.code", Instructions: "Enter the code",
			UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{
				{Type: bridgev2.LoginInputFieldType2FACode, ID: "code", Name: "Code"},
			}},
		}, nil
	default:
		if input["code"] != "12345" {
			return nil, errors.New("wrong code")
		}
		return l.complete(ctx)
	}
}

func (l *fakeLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	select {
	case <-time.After(50 * time.Millisecond):
		return l.complete(ctx)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *fakeLogin) complete(ctx context.Context) (*bridgev2.LoginStep, error) {
	ul, err := l.user.NewLogin(ctx, &database.UserLogin{ID: "me1", RemoteName: "Test Person"}, nil)
	if err != nil {
		return nil, err
	}
	go ul.Client.Connect(ul.Log.WithContext(context.Background()))
	return &bridgev2.LoginStep{
		Type: bridgev2.LoginStepTypeComplete, StepID: "fake.complete", Instructions: "Done",
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: ul.ID, UserLogin: ul},
	}, nil
}

// fakeClient is a login's client with the bare NetworkAPI.
type fakeClient struct {
	f     *fakeConnector
	login *bridgev2.UserLogin
}

var _ bridgev2.NetworkAPI = (*fakeClient)(nil)

func (c *fakeClient) Connect(ctx context.Context) {
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
}
func (c *fakeClient) Disconnect()                      {}
func (c *fakeClient) IsLoggedIn() bool                 { return true }
func (c *fakeClient) LogoutRemote(ctx context.Context) {}
func (c *fakeClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return userID == "self"
}

func (c *fakeClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	self := bridgev2.ChatMember{EventSender: bridgev2.EventSender{IsFromMe: true, Sender: "self"}, Membership: event.MembershipJoin}
	alice := bridgev2.ChatMember{EventSender: bridgev2.EventSender{Sender: "alice"}, Membership: event.MembershipJoin}
	if portal.ID == "dm-alice" {
		dm := database.RoomTypeDM
		return &bridgev2.ChatInfo{
			Type:        &dm,
			Members:     &bridgev2.ChatMemberList{IsFull: true, OtherUserID: "alice", Members: []bridgev2.ChatMember{self, alice}},
			CanBackfill: true,
		}, nil
	}
	name := "Book club"
	return &bridgev2.ChatInfo{
		Name:        &name,
		Members:     &bridgev2.ChatMemberList{IsFull: true, Members: []bridgev2.ChatMember{self, alice}},
		CanBackfill: true,
	}, nil
}

func (c *fakeClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	if ghost.ID == "alice" {
		name := "Alice Liddell"
		return &bridgev2.UserInfo{Name: &name, Identifiers: []string{"tel:+15125550111"}}, nil
	}
	name := string(ghost.ID)
	return &bridgev2.UserInfo{Name: &name}, nil
}

func (c *fakeClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	if c.f.minimal {
		return &event.RoomFeatures{ID: "fake-minimal"}
	}
	return &event.RoomFeatures{
		ID: "fake-full", Edit: event.CapLevelFullySupported, Delete: event.CapLevelFullySupported,
		Reply: event.CapLevelFullySupported, Reaction: event.CapLevelFullySupported,
		File: event.FileFeatureMap{
			event.MsgImage: {MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": event.CapLevelFullySupported}, Caption: event.CapLevelFullySupported, MaxSize: MaxMediaBytes},
			event.MsgFile:  {MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": event.CapLevelFullySupported}, Caption: event.CapLevelFullySupported, MaxSize: MaxMediaBytes},
		},
	}
}

func (c *fakeClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	c.f.mu.Lock()
	c.f.sendSeq++
	n := c.f.sendSeq
	body := msg.Content.Body
	if msg.Content.URL != "" {
		data, err := msg.Portal.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, nil)
		if err != nil {
			c.f.mu.Unlock()
			return nil, err
		}
		body = fmt.Sprintf("%s (%d bytes)", msg.Content.FileName, len(data))
	}
	c.f.sent = append(c.f.sent, body)
	c.f.mu.Unlock()
	return &bridgev2.MatrixMessageResponse{DB: &database.Message{
		ID: networkid.MessageID(fmt.Sprintf("sent-%d", n)), SenderID: "self", Timestamp: time.UnixMilli(1_700_000_100_000 + int64(n)),
	}}, nil
}

// fullClient adds edits, reactions, deletions, backfill, and a read-receipt handler that counts
// every call: the helper must never cause one.
type fullClient struct {
	*fakeClient
}

var (
	_ bridgev2.EditHandlingNetworkAPI        = (*fullClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*fullClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*fullClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*fullClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*fullClient)(nil)
)

func (c *fullClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	return nil
}

func (c *fullClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	return bridgev2.MatrixReactionPreResponse{SenderID: "self", Emoji: msg.Content.RelatesTo.Key, MaxReactions: 1}, nil
}

func (c *fullClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	return &database.Reaction{}, nil
}

func (c *fullClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	c.f.unreacts.Add(1)
	return nil
}

func (c *fullClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	return nil
}

func (c *fullClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	c.f.readRecs.Add(1)
	copied := *msg
	c.f.lastRead.Store(&copied)
	return nil
}

func (c *fullClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	c.f.mu.Lock()
	msgs := c.f.history[params.Portal.ID]
	c.f.mu.Unlock()
	if !params.Forward {
		return &bridgev2.FetchMessagesResponse{}, nil
	}
	if params.Count > 0 && len(msgs) > params.Count {
		msgs = msgs[len(msgs)-params.Count:]
	}
	return &bridgev2.FetchMessagesResponse{Messages: msgs, Forward: true}, nil
}

// Remote events the tests send in, as a connector would.

func textPart(body string) *bridgev2.ConvertedMessage {
	return &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{{
		Type: event.EventMessage, Content: &event.MessageEventContent{MsgType: event.MsgText, Body: body},
	}}}
}

func remoteText(chat networkid.PortalID, sender bridgev2.EventSender, msgID, body string, ts int64) *simplevent.Message[string] {
	return &simplevent.Message[string]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessage, PortalKey: networkid.PortalKey{ID: chat}, Sender: sender,
			CreatePortal: true, Timestamp: time.UnixMilli(ts),
		},
		ID: networkid.MessageID(msgID), Data: body,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, data string) (*bridgev2.ConvertedMessage, error) {
			return textPart(data), nil
		},
	}
}

func remoteEdit(chat networkid.PortalID, sender bridgev2.EventSender, target, body string, ts int64) *simplevent.Message[string] {
	return &simplevent.Message[string]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventEdit, PortalKey: networkid.PortalKey{ID: chat}, Sender: sender, Timestamp: time.UnixMilli(ts),
		},
		TargetMessage: networkid.MessageID(target), Data: body,
		ConvertEditFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, data string) (*bridgev2.ConvertedEdit, error) {
			return &bridgev2.ConvertedEdit{ModifiedParts: []*bridgev2.ConvertedEditPart{{
				Part: existing[0], Type: event.EventMessage, Content: &event.MessageEventContent{MsgType: event.MsgText, Body: data},
			}}}, nil
		},
	}
}

func (c *fullClient) HandleMatrixMembership(ctx context.Context, m *bridgev2.MatrixMembershipChange) (*bridgev2.MatrixMembershipResult, error) {
	if m.Portal.ID == "refused-group" {
		return nil, errors.New("provider refused leave")
	}
	if m.Type != bridgev2.Leave || m.Target != c.login || m.Portal.ID != "book-club" || m.Event.GetStateKey() != string(localUserMXID) {
		return nil, errors.New("wrong membership change")
	}
	return nil, nil
}
