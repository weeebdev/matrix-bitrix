package connector

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"strings"

	"go.mau.fi/util/configupgrade"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/weeebdev/matrix-bitrix/pkg/bitrix"
)

type BitrixConnector struct {
	br     *bridgev2.Bridge
	Config Config
	sealer *contentSealer
}

var _ bridgev2.NetworkConnector = (*BitrixConnector)(nil)

//go:embed example-config.yaml
var ExampleConfig string

type Config struct {
	// Portal URL pre-filled in the login form (e.g. https://portal.example.com).
	DefaultPortalURL string `yaml:"default_portal_url"`
	// How many recent chats to sync when connecting.
	InitialChatLimit int `yaml:"initial_chat_limit"`
	// Max members to sync for group chats (large "general" chats can have thousands).
	MaxMemberSync int `yaml:"max_member_sync"`
	// How far back the backfill queue fetches history, in days. Negative means no limit.
	BackfillMaxDays int `yaml:"backfill_max_days"`
}

func upgradeConfig(helper configupgrade.Helper) {
	helper.Copy(configupgrade.Str, "default_portal_url")
	helper.Copy(configupgrade.Int, "initial_chat_limit")
	helper.Copy(configupgrade.Int, "max_member_sync")
	helper.Copy(configupgrade.Int, "backfill_max_days")
}

func (bc *BitrixConnector) GetConfig() (example string, data any, upgrader configupgrade.Upgrader) {
	return ExampleConfig, &bc.Config, configupgrade.SimpleUpgrader(upgradeConfig)
}

func (bc *BitrixConnector) Init(bridge *bridgev2.Bridge) {
	bc.br = bridge
	if bc.Config.InitialChatLimit == 0 {
		bc.Config.InitialChatLimit = 30
	}
	if bc.Config.MaxMemberSync == 0 {
		bc.Config.MaxMemberSync = 50
	}
	if bc.Config.BackfillMaxDays == 0 {
		bc.Config.BackfillMaxDays = 365
	}
}

func (bc *BitrixConnector) Start(ctx context.Context) error {
	var err error
	if bc.sealer, err = newContentSealerFromEnv(); err != nil {
		return err
	} else if bc.sealer == nil {
		bc.br.Log.Warn().Msg(contentKeyEnv + " not set: message content won't be stored, so keep-deleted and show-edits are degraded")
	}
	if err = bc.wipePlaintextContent(ctx); err != nil {
		return fmt.Errorf("failed to wipe plaintext message content: %w", err)
	}
	bc.vacuumSQLite(ctx)
	if proc, ok := bc.br.Commands.(*commands.Processor); ok {
		proc.AddHandlers(cmdDeleteEmptyPortals, cmdInvisible, cmdKeepDeleted, cmdShowEdits, cmdPause, cmdResume)
	}
	return nil
}

// assets/bitrix24.png, uploaded to the Beeper media repo. Also used as the account avatar.
const networkIcon = "mxc://local.beeper.com/weeebdev_492sCiEpxNtUNhsVI08GUdH1gdk3vUFUkTJBO7mF10Fq1Em6lmY2AFcK5fGaxhmm"

func (bc *BitrixConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Bitrix24",
		NetworkURL:           "https://www.bitrix24.com",
		NetworkIcon:          networkIcon,
		NetworkID:            "bitrix",
		BeeperBridgeType:     "github.com/weeebdev/matrix-bitrix",
		DefaultPort:          29340,
		DefaultCommandPrefix: "!bitrix",
	}
}

func (bc *BitrixConnector) GetBridgeInfoVersion() (info, capabilities int) {
	return 2, 2
}

func (bc *BitrixConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		Provisioning: bridgev2.ProvisioningCapabilities{
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
				CreateDM:       true,
				LookupUsername: true,
				Search:         true,
			},
		},
	}
}

type UserLoginMetadata struct {
	PortalURL string            `json:"portal_url"`
	Login     string            `json:"login"`
	Password  string            `json:"password,omitempty"`
	UserID    int64             `json:"user_id"`
	Cookies   map[string]string `json:"cookies"`

	// Settings, toggled with bot commands
	Invisible   bool  `json:"invisible,omitempty"`
	Paused      bool  `json:"paused,omitempty"`
	KeepDeleted *bool `json:"keep_deleted,omitempty"`
	ShowEdits   *bool `json:"show_edits,omitempty"`
}

// MessageMetadata keeps the bridged content of each message part, so a message deleted in
// Bitrix can be marked as deleted in place instead of disappearing.
type MessageMetadata struct {
	// Encrypted storedContent (see sealed.go): the bridged content and previous versions.
	Sealed  string `json:"sealed,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
}

type PortalMetadata struct {
	ChatID       int64 `json:"chat_id,omitempty"`
	DiskFolderID int64 `json:"disk_folder_id,omitempty"`
}

func (bc *BitrixConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal:    func() any { return &PortalMetadata{} },
		Ghost:     nil,
		Message:   func() any { return &MessageMetadata{} },
		Reaction:  nil,
		UserLogin: func() any { return &UserLoginMetadata{} },
	}
}

func (bc *BitrixConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*UserLoginMetadata)
	client, err := bitrix.NewClient(meta.PortalURL)
	if err != nil {
		return err
	}
	client.Login, client.Password = meta.Login, meta.Password
	client.UserID = meta.UserID
	client.SetCookies(meta.Cookies)
	// A re-login of an existing account (bridgev2 NewLogin) reloads it without disconnecting the
	// old client, whose re-login retries would keep using the old, rejected password.
	if old, ok := login.Client.(*BitrixClient); ok && old != nil {
		old.Disconnect()
	}
	login.Client = newBitrixClient(bc, login, client)
	return nil
}

func makeUserLoginID(host string, userID int64) networkid.UserLoginID {
	return networkid.UserLoginID(fmt.Sprintf("%s:%d", host, userID))
}

func makeUserID(userID int64) networkid.UserID {
	return networkid.UserID(strconv.FormatInt(userID, 10))
}

func parseUserID(userID networkid.UserID) int64 {
	v, _ := strconv.ParseInt(string(userID), 10, 64)
	return v
}

func makeMessageID(messageID int64) networkid.MessageID {
	return networkid.MessageID(strconv.FormatInt(messageID, 10))
}

func parseMessageID(messageID networkid.MessageID) int64 {
	v, _ := strconv.ParseInt(string(messageID), 10, 64)
	return v
}

func hostOf(portalURL string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(portalURL, "https://"), "http://")
	return strings.TrimRight(strings.SplitN(s, "/", 2)[0], "/")
}
