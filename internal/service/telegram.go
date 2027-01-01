package service

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	tb "gopkg.in/telebot.v4"
	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// TelegramService owns the VGate Telegram bot: its lifecycle, the admin
// alerts, the user self-service commands, and the admin remote-control
// commands. Configuration is sourced from SystemConfig (the telegram.* keys)
// so an admin can enable / reconfigure the bot at runtime without a restart.
//
// The scheduler reconciles the bot on configuration changes and periodically.
type TelegramService struct {
	db       *gorm.DB
	sysCfg   *SystemConfigService
	authSvc  *AuthService
	userSvc  *UserService
	annSvc   *AnnouncementService
	orderSvc *OrderService
	nodeSvc  *NodeService
	statsSvc *StatsService
	subSvc   *SubscriptionService

	// botMu guards the live bot instance + its config signature.
	botMu sync.Mutex
	bot   *tb.Bot
	// sig is a stable signature of the bot-affecting config; when it changes
	// the watcher (re)starts the bot.
	sig string

	// prevOnline tracks each node's last observed online state so the monitor
	// can emit node_up / node_down transitions exactly once.
	prevOnline map[string]bool
	// trafficAlerted guards the "traffic exceeded" alert so it fires once
	// per user; cleared automatically when the user drops back under quota
	// (e.g. after a reset).
	alertMu        sync.Mutex
	trafficAlerted map[string]bool

	// ticketSvc is injected so an admin can reply to a ticket from Telegram by
	// quoting the bot's ticket notification message.
	ticketSvc *TicketService

	// ticketReplyMu guards ticketReplyMap, which maps a Telegram message id
	// (sent by the bot to an admin) back to the ticket it describes, so an
	// admin's quoted reply can be attributed to the right ticket.
	ticketReplyMu  sync.Mutex
	ticketReplyMap map[string]string
}

// NewTelegramService constructs the service. The individual sub-services are
// injected (all in the same package) so the bot can serve user commands and
// admin overviews without re-importing them. nodeSvc and statsSvc may be
// nil at construction and supplied later via SetNodeService /
// SetStatsService (they are created after this call site in the router).
func NewTelegramService(
	db *gorm.DB,
	sysCfg *SystemConfigService,
	authSvc *AuthService,
	userSvc *UserService,
	annSvc *AnnouncementService,
	orderSvc *OrderService,
	nodeSvc *NodeService,
	statsSvc *StatsService,
	subSvc *SubscriptionService,
) *TelegramService {
	return &TelegramService{
		db:             db,
		sysCfg:         sysCfg,
		authSvc:        authSvc,
		userSvc:        userSvc,
		annSvc:         annSvc,
		orderSvc:       orderSvc,
		nodeSvc:        nodeSvc,
		statsSvc:       statsSvc,
		subSvc:         subSvc,
		prevOnline:     map[string]bool{},
		trafficAlerted: map[string]bool{},
		ticketReplyMap: map[string]string{},
	}
}

// SetNodeService injects the node service (used by the /anodes command).
func (s *TelegramService) SetNodeService(svc *NodeService) {
	s.nodeSvc = svc
}

// SetStatsService injects the stats service (used by the /astats command).
func (s *TelegramService) SetStatsService(svc *StatsService) {
	s.statsSvc = svc
}

// SetTicketService injects the ticket service so an admin can reply to a ticket
// from Telegram by quoting the bot's ticket notification message.
func (s *TelegramService) SetTicketService(svc *TicketService) {
	s.ticketSvc = svc
}

func (s *TelegramService) Stop() {
	s.botMu.Lock()
	b := s.bot
	s.bot = nil
	s.sig = ""
	s.botMu.Unlock()
	if b != nil {
		b.Stop()
	}
}

// reconcile compares the current config to the running bot and starts/stops the
// bot as needed. It is safe to call repeatedly; it is a no-op when nothing
// changed.
func (s *TelegramService) reconcile() error {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil {
		return err
	}
	sig := fmt.Sprintf("%v|%s", cfg.Enabled, cfg.BotToken)
	s.botMu.Lock()
	defer s.botMu.Unlock()
	if sig == s.sig {
		return nil
	}
	// Config changed: tear down the old bot (if any) before (re)starting.
	if s.bot != nil {
		s.bot.Stop()
		s.bot = nil
	}
	s.sig = sig
	if !cfg.Enabled || cfg.BotToken == "" {
		log.Infof("telegram: bot stopped (enabled=%v, token_set=%v)", cfg.Enabled, cfg.BotToken != "")
		return nil
	}
	b, err := tb.NewBot(tb.Settings{
		Token: cfg.BotToken, Client: &http.Client{Timeout: 20 * time.Second},
		Poller: &tb.LongPoller{Timeout: 10 * time.Second},
	})
	if err != nil {
		s.sig = ""
		return errors.New("telegram bot initialization failed")
	}
	s.registerHandlers(b)
	s.bot = b
	go b.Start()
	log.Infof("telegram: bot started (user_bot=%v)", cfg.UserBotEnabled)
	return nil
}

// liveBot returns the currently running bot (or nil). Callers must not hold
// botMu while calling bot methods that block.
func (s *TelegramService) liveBot() *tb.Bot {
	s.botMu.Lock()
	defer s.botMu.Unlock()
	return s.bot
}

// isAdmin reports whether the given Telegram chat ID belongs to a linked
// admin (model.Admin.telegram_id). Admins authorize themselves by linking
// their chat via /astart <code> from the console, so the admin identity is the
// linked admin set — there is no separate hand-maintained chat-ID list.
func (s *TelegramService) isAdmin(chatID int64) bool {
	if chatID == 0 || s.authSvc == nil {
		return false
	}
	_, err := s.authSvc.GetAdminByTelegramID(chatID)
	return err == nil
}

// linkedAdminChatIDs returns the Telegram chat IDs of every admin that has
// linked their chat (model.Admin.telegram_id != 0). These are the recipients
// of admin alerts and the chats permitted to issue remote-control commands.
func (s *TelegramService) linkedAdminChatIDs() []int64 {
	var ids []int64
	if err := s.db.Model(&model.Admin{}).
		Where("telegram_id <> ?", 0).
		Pluck("telegram_id", &ids).Error; err != nil {
		log.Errorf("telegram: failed to load linked admins: %v", err)
		return nil
	}
	return ids
}
