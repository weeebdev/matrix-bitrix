package connector

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"

	"github.com/weeebdev/matrix-bitrix/pkg/bitrix"
)

type BitrixClient struct {
	Main      *BitrixConnector
	UserLogin *bridgev2.UserLogin
	client    *bitrix.Client

	stopPull  context.CancelFunc
	loggedIn  bool
	stateLock sync.Mutex

	// chatID -> dialogID cache for push events that only carry chatId
	dialogLock sync.RWMutex
	dialogs    map[int64]string

	deletesLock   sync.Mutex
	matrixDeletes map[int64]time.Time

	typingLock  sync.Mutex
	typingStops map[string]context.CancelFunc

	recentSyncLock    sync.Mutex
	lastRecentSync    time.Time
	recentSyncPending bool
}

var (
	_ bridgev2.NetworkAPI                    = (*BitrixClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI        = (*BitrixClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*BitrixClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*BitrixClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*BitrixClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*BitrixClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*BitrixClient)(nil)
)

func newBitrixClient(main *BitrixConnector, login *bridgev2.UserLogin, client *bitrix.Client) *BitrixClient {
	bc := &BitrixClient{
		Main:      main,
		UserLogin: login,
		client:    client,
		dialogs:   make(map[int64]string),

		matrixDeletes: make(map[int64]time.Time),
		typingStops:   make(map[string]context.CancelFunc),
	}
	client.OnSessionChange = bc.saveSession
	return bc
}

func (bc *BitrixClient) saveSession() {
	meta := bc.UserLogin.Metadata.(*UserLoginMetadata)
	meta.Cookies = bc.client.Cookies()
	if err := bc.UserLogin.Save(context.Background()); err != nil {
		bc.UserLogin.Log.Err(err).Msg("Failed to save session cookies")
	}
}

func (bc *BitrixClient) Connect(ctx context.Context) {
	log := bc.UserLogin.Log
	if bc.meta().Paused {
		log.Info().Msg("Login is paused, not connecting to Bitrix")
		bc.sendPausedState()
		return
	}
	bc.sendState(status.BridgeState{StateEvent: status.StateConnecting})
	bc.stateLock.Lock()
	if bc.stopPull != nil {
		bc.stopPull()
	}
	runCtx, cancel := context.WithCancel(log.WithContext(context.Background()))
	bc.stopPull = cancel
	bc.stateLock.Unlock()

	if err := bc.client.EnsureSession(ctx); err != nil {
		log.Err(err).Msg("Failed to establish Bitrix session")
		// Retry in the background: Connect is called synchronously during bridge startup.
		go func() {
			if bc.retryLogin(runCtx, err) == nil {
				bc.startPull(runCtx, cancel)
			}
		}()
		return
	}
	bc.startPull(runCtx, cancel)
}

// reloginBackoff is the wait before each re-login attempt after the session was lost. The portal
// rejects even the right password while its login backend is down (seen during night
// maintenance), so a rejection isn't final. The gaps keep failed attempts far below typical
// account lockout limits. Total is about 8 hours.
var reloginBackoff = []time.Duration{
	time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, time.Hour, 2 * time.Hour, 2 * time.Hour,
}

func isAuthFailure(err error) bool {
	return errors.Is(err, bitrix.ErrInvalidLogin) || errors.Is(err, bitrix.ErrNotLoggedIn)
}

// retryLogin retries EnsureSession on the reloginBackoff schedule after it failed with err.
// It returns nil once the session works again. When the schedule runs out (or ctx is cancelled)
// it sends the final bridge state and returns the last error.
func (bc *BitrixClient) retryLogin(ctx context.Context, err error) error {
	log := bc.UserLogin.Log
	for _, wait := range reloginBackoff {
		log.Warn().Err(err).Dur("retry_in", wait).Msg("Bitrix session unavailable, retrying later")
		code := status.BridgeStateErrorCode("bitrix-connect-failed")
		if isAuthFailure(err) {
			code = "bitrix-relogin-retry"
		}
		bc.sendState(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      code,
			Message:    fmt.Sprintf("%v. Retrying at %s", err, time.Now().Add(wait).Format("15:04 MST")),
		})
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		if err = bc.client.EnsureSession(ctx); err == nil {
			log.Info().Msg("Bitrix session restored")
			return nil
		}
	}
	bc.stateLock.Lock()
	bc.loggedIn = false
	bc.stateLock.Unlock()
	if isAuthFailure(err) {
		bc.sendState(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "bitrix-invalid-auth",
			Message:    fmt.Sprintf("Bitrix re-login kept failing (%v), please log in again", err),
		})
	} else {
		bc.sendState(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      "bitrix-connect-failed",
			Message:    err.Error(),
		})
	}
	return err
}

// startPull runs the push connection until runCtx is cancelled.
func (bc *BitrixClient) startPull(runCtx context.Context, cancel context.CancelFunc) {
	log := bc.UserLogin.Log
	// Logins made before the account avatar existed get it on connect.
	if bc.UserLogin.RemoteProfile.Avatar == "" {
		bc.UserLogin.RemoteProfile.Avatar = networkIcon
		if err := bc.UserLogin.Save(runCtx); err != nil {
			log.Err(err).Msg("Failed to save remote profile")
		}
	}
	bc.stateLock.Lock()
	bc.loggedIn = true
	bc.stateLock.Unlock()

	pull := bc.client.NewPullClient(log.With().Str("component", "pull").Logger(), bc.handlePullEvent)
	pull.OnConnect = func() {
		bc.sendState(status.BridgeState{StateEvent: status.StateConnected})
		bc.syncRecentChatsThrottled(runCtx)
	}
	pull.OnDisconnect = func(err error) {
		msg := "push connection lost"
		if err != nil {
			msg = err.Error()
		}
		bc.sendState(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      "bitrix-pull-disconnected",
			Message:    msg,
		})
		// The push config fetch can fail because the session expired; refresh it before retrying.
		// Other errors are left to the pull client's own retries.
		if refreshErr := bc.client.EnsureSession(runCtx); isAuthFailure(refreshErr) {
			bc.UserLogin.Log.Err(refreshErr).Msg("Bitrix re-login failed")
			if bc.retryLogin(runCtx, refreshErr) != nil {
				cancel()
			}
		}
	}
	go pull.Run(runCtx)
}

func (bc *BitrixClient) Disconnect() {
	bc.stateLock.Lock()
	if bc.stopPull != nil {
		bc.stopPull()
		bc.stopPull = nil
	}
	bc.stateLock.Unlock()
	bc.typingLock.Lock()
	for dialogID, stop := range bc.typingStops {
		stop()
		delete(bc.typingStops, dialogID)
	}
	bc.typingLock.Unlock()
}

// IsLoggedIn is false while paused, which makes bridgev2 reject Matrix events instead of
// passing them to the network API.
func (bc *BitrixClient) IsLoggedIn() bool {
	return bc.loggedIn && !bc.meta().Paused
}

// sendState sends a bridge state to Beeper and also logs it at INFO with stable field names. In
// websocket mode bridge states only go to Beeper, so this log line is what external monitoring
// (e.g. reading `kubectl logs`) can see. Keep it free of credentials and IDs.
func (bc *BitrixClient) sendState(state status.BridgeState) {
	// The bridge root logger, not the login's: that one adds login_id and user_mxid to every line.
	bc.Main.br.Log.Info().
		Str("bridge_state", string(state.StateEvent)).
		Str("error_code", string(state.Error)).
		Msg("Bridge state changed")
	bc.UserLogin.BridgeState.Send(state)
}

func (bc *BitrixClient) sendPausedState() {
	bc.sendState(status.BridgeState{
		StateEvent: status.StateTransientDisconnect,
		Error:      "bitrix-paused",
		Message:    "Bridge is paused. Send `resume` to the bridge bot to reconnect.",
	})
}

func (bc *BitrixClient) LogoutRemote(ctx context.Context) {
	bc.Disconnect()
	meta := bc.UserLogin.Metadata.(*UserLoginMetadata)
	meta.Password = ""
	meta.Cookies = nil
}

func (bc *BitrixClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return userID == makeUserID(bc.client.UserID)
}

func (bc *BitrixClient) meta() *UserLoginMetadata {
	return bc.UserLogin.Metadata.(*UserLoginMetadata)
}

func (bc *BitrixClient) myUserID() networkid.UserID {
	return makeUserID(bc.client.UserID)
}

func (bc *BitrixClient) portalKey(dialogID string) networkid.PortalKey {
	return networkid.PortalKey{ID: networkid.PortalID(dialogID), Receiver: bc.UserLogin.ID}
}

func (bc *BitrixClient) rememberDialog(chatID int64, dialogID string) {
	if chatID == 0 || dialogID == "" {
		return
	}
	bc.dialogLock.Lock()
	bc.dialogs[chatID] = dialogID
	bc.dialogLock.Unlock()
}

func (bc *BitrixClient) dialogForChat(chatID int64) string {
	bc.dialogLock.RLock()
	defer bc.dialogLock.RUnlock()
	return bc.dialogs[chatID]
}

func (bc *BitrixClient) sender(userID int64) bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    userID == bc.client.UserID,
		SenderLogin: ptrIf(userID == bc.client.UserID, bc.UserLogin.ID),
		Sender:      makeUserID(userID),
	}
}

func ptrIf(cond bool, id networkid.UserLoginID) networkid.UserLoginID {
	if cond {
		return id
	}
	return ""
}

// chatIDFor returns the numeric chat ID behind a portal, loading it if unknown.
func (bc *BitrixClient) chatIDFor(ctx context.Context, portal *bridgev2.Portal) (int64, error) {
	meta := portal.Metadata.(*PortalMetadata)
	if meta.ChatID != 0 {
		return meta.ChatID, nil
	}
	batch, err := bc.client.LoadChat(ctx, string(portal.ID), 0)
	if err != nil {
		return 0, err
	} else if batch.Chat == nil || batch.Chat.ID == 0 {
		return 0, fmt.Errorf("chat %s not found", portal.ID)
	}
	meta.ChatID = int64(batch.Chat.ID)
	meta.DiskFolderID = int64(batch.Chat.DiskFolder)
	bc.rememberDialog(meta.ChatID, string(portal.ID))
	if portal.MXID != "" {
		_ = portal.Save(ctx)
	}
	return meta.ChatID, nil
}

// recentSyncMinGap limits the catch-up sync (one recent-list request plus a chat info request per
// chat) on reconnect, so a flapping push connection can't flood the portal. A sync that comes too
// soon is postponed, not dropped, so messages missed while disconnected still arrive.
const recentSyncMinGap = 5 * time.Minute

func (bc *BitrixClient) syncRecentChatsThrottled(ctx context.Context) {
	bc.recentSyncLock.Lock()
	defer bc.recentSyncLock.Unlock()
	if bc.recentSyncPending {
		return
	}
	wait := time.Until(bc.lastRecentSync.Add(recentSyncMinGap))
	bc.recentSyncPending = true
	go func() {
		if wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				bc.recentSyncLock.Lock()
				bc.recentSyncPending = false
				bc.recentSyncLock.Unlock()
				return
			}
		}
		bc.recentSyncLock.Lock()
		bc.recentSyncPending = false
		bc.lastRecentSync = time.Now()
		bc.recentSyncLock.Unlock()
		bc.syncRecentChats(ctx)
	}()
}

func (bc *BitrixClient) syncRecentChats(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	recent, err := bc.client.RecentList(ctx, bc.Main.Config.InitialChatLimit, "")
	if err != nil {
		log.Err(err).Msg("Failed to fetch recent chats")
		return
	}
	for _, item := range recent.Items {
		dialogID := string(item.ID)
		// Recent also lists colleagues you've never talked to (e.g. new employees);
		// rooms for those are created when the first real message arrives.
		if dialogID == "" || item.Type == "notification" || item.Message.ID == 0 {
			continue
		}
		bc.rememberDialog(int64(item.ChatID), dialogID)
		ts := item.Message.Date.Time
		if ts.IsZero() {
			ts = item.DateUpdate.Time
		}
		bc.UserLogin.Bridge.QueueRemoteEvent(bc.UserLogin, &simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventChatResync,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.Str("dialog_id", dialogID)
				},
				PortalKey:    bc.portalKey(dialogID),
				CreatePortal: true,
			},
			GetChatInfoFunc:     bc.GetChatInfo,
			LatestMessageTS:     ts,
			BundledBackfillData: &backfillHint{Unread: item.Counter > 0 || item.Unread},
		})
		// Mirror Bitrix's read state: chats read elsewhere (or before the bridge existed) are
		// marked read on Matrix up to their last message.
		if item.Counter == 0 && !item.Unread {
			bc.UserLogin.Bridge.QueueRemoteEvent(bc.UserLogin, &simplevent.Receipt{
				EventMeta: simplevent.EventMeta{
					Type:      bridgev2.RemoteEventReadReceipt,
					PortalKey: bc.portalKey(dialogID),
					Sender:    bc.sender(bc.client.UserID),
					Timestamp: ts,
				},
				LastTarget: makeMessageID(int64(item.Message.ID)),
				ReadUpTo:   time.Now(),
			})
		}
	}
	log.Info().Int("count", len(recent.Items)).Msg("Queued recent chat sync")
}

func (bc *BitrixClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	dialogID := string(portal.ID)
	if !bitrix.IsChatDialog(dialogID) {
		// DMs don't need a server round-trip, and may not exist on Bitrix yet when started from
		// Matrix: the chat is created when the first message is sent.
		return bc.dmChatInfo(dialogID), nil
	}
	batch, err := bc.client.LoadChat(ctx, dialogID, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to load chat: %w", err)
	} else if batch.Chat == nil {
		return nil, fmt.Errorf("chat %s not found", dialogID)
	}
	chat := batch.Chat
	chatID := int64(chat.ID)
	folderID := int64(chat.DiskFolder)
	bc.rememberDialog(chatID, dialogID)
	info := &bridgev2.ChatInfo{
		CanBackfill: true,
		ExtraUpdates: func(ctx context.Context, p *bridgev2.Portal) bool {
			meta := p.Metadata.(*PortalMetadata)
			changed := meta.ChatID != chatID || (folderID != 0 && meta.DiskFolderID != folderID)
			meta.ChatID = chatID
			if folderID != 0 {
				meta.DiskFolderID = folderID
			}
			return changed
		},
	}
	info.Type = ptr.Ptr(database.RoomTypeDefault)
	info.Name = ptr.Ptr(chat.Name)
	info.Topic = ptr.Ptr(chat.Description)
	if avatarURL := string(chat.Avatar); avatarURL != "" {
		info.Avatar = bc.makeAvatar(avatarURL)
	} else {
		info.Avatar = &bridgev2.Avatar{Remove: true}
	}
	// Creating a ghost per member takes several Matrix requests each and blocks the portal, so big
	// chats only list members once they post.
	if chat.UserCounter > bc.Main.Config.MaxMemberSync {
		info.Members = &bridgev2.ChatMemberList{
			TotalMemberCount: chat.UserCounter,
			Members: []bridgev2.ChatMember{
				{EventSender: bc.sender(bc.client.UserID), Membership: event.MembershipJoin},
			},
		}
		return info, nil
	}
	users, err := bc.client.DialogUsers(ctx, dialogID)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch chat members")
	}
	memberList := &bridgev2.ChatMemberList{
		IsFull:           err == nil && len(users) <= bc.Main.Config.MaxMemberSync,
		TotalMemberCount: max(chat.UserCounter, len(users)),
	}
	hasSelf := false
	for i, user := range users {
		if i >= bc.Main.Config.MaxMemberSync {
			break
		}
		uid := int64(user.ID)
		member := bridgev2.ChatMember{
			EventSender: bc.sender(uid),
			Membership:  event.MembershipJoin,
			UserInfo:    bc.userInfo(user),
		}
		if uid == int64(chat.Owner) {
			member.PowerLevel = ptr.Ptr(95)
		}
		if uid == bc.client.UserID {
			hasSelf = true
		}
		memberList.Members = append(memberList.Members, member)
	}
	if !hasSelf {
		memberList.Members = append(memberList.Members, bridgev2.ChatMember{
			EventSender: bc.sender(bc.client.UserID),
			Membership:  event.MembershipJoin,
		})
	}
	info.Members = memberList
	return info, nil
}

func (bc *BitrixClient) dmChatInfo(dialogID string) *bridgev2.ChatInfo {
	otherID := makeUserID(parseUserID(networkid.UserID(dialogID)))
	members := []bridgev2.ChatMember{
		{EventSender: bc.sender(bc.client.UserID), Membership: event.MembershipJoin},
	}
	if otherID != bc.myUserID() {
		members = append(members, bridgev2.ChatMember{
			EventSender: bridgev2.EventSender{Sender: otherID},
			Membership:  event.MembershipJoin,
		})
	}
	return &bridgev2.ChatInfo{
		CanBackfill: true,
		Type:        ptr.Ptr(database.RoomTypeDM),
		Members: &bridgev2.ChatMemberList{
			IsFull:      true,
			OtherUserID: otherID,
			Members:     members,
		},
	}
}

func (bc *BitrixClient) makeAvatar(avatarURL string) *bridgev2.Avatar {
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(avatarURL),
		Get: func(ctx context.Context) ([]byte, error) {
			data, _, err := bc.client.Download(ctx, avatarURL)
			return data, err
		},
	}
}

func (bc *BitrixClient) userInfo(user *bitrix.User) *bridgev2.UserInfo {
	if user == nil || user.Name == "" {
		return nil
	}
	info := &bridgev2.UserInfo{
		Name:  ptr.Ptr(user.Name),
		IsBot: ptr.Ptr(user.Bot),
	}
	if avatarURL := user.AvatarURL(); avatarURL != "" {
		info.Avatar = bc.makeAvatar(avatarURL)
	} else {
		info.Avatar = &bridgev2.Avatar{Remove: true}
	}
	return info
}

func (bc *BitrixClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	user, err := bc.client.GetUser(ctx, parseUserID(ghost.ID))
	if err != nil {
		return nil, err
	}
	info := bc.userInfo(user)
	if info == nil {
		info = &bridgev2.UserInfo{Name: ptr.Ptr("Bitrix user " + string(ghost.ID))}
	}
	return info, nil
}

func (bc *BitrixClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	fileFeature := &event.FileFeatures{
		MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": event.CapLevelFullySupported},
		Caption:   event.CapLevelFullySupported,
		MaxSize:   100 << 20,
	}
	return &event.RoomFeatures{
		ID: "kz.adil.bitrix.capabilities.2026_10_12",
		Formatting: event.FormattingFeatureMap{
			event.FmtBold:          event.CapLevelFullySupported,
			event.FmtItalic:        event.CapLevelFullySupported,
			event.FmtUnderline:     event.CapLevelFullySupported,
			event.FmtStrikethrough: event.CapLevelFullySupported,
			event.FmtInlineCode:    event.CapLevelPartialSupport,
			event.FmtCodeBlock:     event.CapLevelFullySupported,
			event.FmtBlockquote:    event.CapLevelPartialSupport,
			event.FmtInlineLink:    event.CapLevelFullySupported,
			event.FmtUserLink:      event.CapLevelFullySupported,
		},
		File: event.FileFeatureMap{
			event.MsgImage: fileFeature,
			event.MsgFile:  fileFeature,
			event.MsgVideo: fileFeature,
			event.MsgAudio: fileFeature,
		},
		MaxTextLength:       20000,
		Reply:               event.CapLevelFullySupported,
		Edit:                event.CapLevelFullySupported,
		Delete:              event.CapLevelFullySupported,
		Reaction:            event.CapLevelPartialSupport,
		ReactionCount:       1,
		AllowedReactions:    allowedReactions(),
		ReadReceipts:        true,
		TypingNotifications: true,
	}
}

func parseDialogInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}
