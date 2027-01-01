package service

import (
	"fmt"
	"strings"
	"time"

	tb "gopkg.in/telebot.v4"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// telegram bind-code payload prefixes. Telegram deep links can only carry a
// payload via /start, so we prefix the one-time code to route the redeeming
// chat to the right account type (user vs admin). The prefixed form is what we
// persist as the bind token and what the deep link embeds.
const (
	telegramBindPrefixUser  = "u_"
	telegramBindPrefixAdmin = "a_"
)

// stripBindPrefix removes a leading u_/a_ prefix if present, so codes typed or
// pasted by hand (e.g. "/astart a_xxx") still redeem correctly.
func stripBindPrefix(code string) string {
	return strings.TrimPrefix(strings.TrimPrefix(code, telegramBindPrefixAdmin), telegramBindPrefixUser)
}

// BindCode issues a one-time bind code for the given user and returns the deep
// link the user should open. The code (prefixed with u_) is valid for 10
// minutes. The prefix lets a single /start deep link route to the user flow.
func (s *TelegramService) BindCode(userID string) (code, deepLink, tgLink string, err error) {
	var u model.User
	if err := s.db.First(&u, "id = ?", userID).Error; err != nil {
		return "", "", "", err
	}
	// The DB token is the bare random string; the u_ prefix is only added
	// for the /start deep link and stripped again at redemption time.
	raw := util.RandomToken(16)
	code = telegramBindPrefixUser + raw
	u.TelegramBindToken = raw
	u.TelegramBindExpiresAt = new(time.Now().Add(10 * time.Minute))
	if err := s.db.Save(&u).Error; err != nil {
		return "", "", "", err
	}
	username := ""
	if cfg, cerr := s.sysCfg.GetTelegramConfig(); cerr == nil {
		username = cfg.BotUsername
	}
	deepLink = "https://t.me/" + username + "?start=" + code
	if username == "" {
		// Without a known bot username fall back to the raw code.
		deepLink = code
	} else {
		// Native-app deep link: opens the Telegram app directly and sends
		// /start <code>. Used by the user portal "Open in Telegram" button so
		// binding is not forced through a browser tab (which only lands on the
		// bot's t.me homepage and never runs /start).
		tgLink = "tg://resolve?domain=" + username + "&start=" + code
	}
	return code, deepLink, tgLink, nil
}

// AdminBindCode issues a one-time bind code for the given admin and returns the
// deep link the admin should open. The code (prefixed with a_) is valid for 10
// minutes and is embedded in /start so the admin deep link routes to the admin
// flow rather than the user flow.
func (s *TelegramService) AdminBindCode(adminID uint) (code, deepLink, tgLink string, err error) {
	var a model.Admin
	if err := s.db.First(&a, "id = ?", adminID).Error; err != nil {
		return "", "", "", err
	}
	// The DB token is the bare random string; the a_ prefix is only added
	// for the /start deep link and stripped again at redemption time.
	raw := util.RandomToken(16)
	code = telegramBindPrefixAdmin + raw
	a.TelegramBindToken = raw
	a.TelegramBindExpiresAt = new(time.Time)
	*a.TelegramBindExpiresAt = time.Now().Add(10 * time.Minute)
	if err := s.db.Save(&a).Error; err != nil {
		return "", "", "", err
	}
	username := ""
	if cfg, cerr := s.sysCfg.GetTelegramConfig(); cerr == nil {
		username = cfg.BotUsername
	}
	deepLink = "https://t.me/" + username + "?start=" + code
	if username == "" {
		deepLink = code
	} else {
		tgLink = "tg://resolve?domain=" + username + "&start=" + code
	}
	return code, deepLink, tgLink, nil
}

// AdminUnbindByID clears the Telegram link for the given admin (admin-initiated).
func (s *TelegramService) AdminUnbindByID(adminID uint) error {
	return s.authSvc.SetAdminTelegram(adminID, 0)
}

// handleAdminBind links the sending Telegram chat to the admin that issued the
// one-time bind code (master command /astart <code>). Only the chat that owns
// the linked admin may then reply to tickets via the bot.
func (s *TelegramService) handleAdminBind(c tb.Context, code string) error {
	now := time.Now()
	var a model.Admin
	if err := s.db.Where("telegram_bind_token = ? AND telegram_bind_expires_at > ?", stripBindPrefix(code), now).First(&a).Error; err != nil {
		return c.Send("Invalid or expired bind code. Generate a new one from the admin console.")
	}
	if err := s.authSvc.SetAdminTelegram(a.ID, c.Sender().ID); err != nil {
		return c.Send("Failed to link your account. Please try again.")
	}
	return c.Send(fmt.Sprintf("Your Telegram account is now linked to admin %q.", a.Username))
}

// UnbindByUser clears the Telegram link for the given user (user-initiated).
func (s *TelegramService) UnbindByUser(userID string) error {
	res := s.db.Model(&model.User{}).
		Where("id = ?", userID).
		Updates(map[string]any{
			"telegram_id":              0,
			"telegram_bound_at":        nil,
			"telegram_notify":          false,
			"telegram_bind_token":      "",
			"telegram_bind_expires_at": nil,
		})
	if res.Error != nil {
		return res.Error
	}
	s.clearAlert(userID)
	return nil
}

// SetNotify toggles the user's opt-in for announcement broadcasts.
func (s *TelegramService) SetNotify(userID string, notify bool) error {
	return s.db.Model(&model.User{}).
		Where("id = ?", userID).
		Update("telegram_notify", notify).Error
}

// TelegramStatus describes a user's current Telegram link state, returned to
// the user portal.
type TelegramStatus struct {
	Bound     bool `json:"bound"`
	Notify    bool `json:"telegram_notify"`
	Available bool `json:"available"`
}

// StatusForUser returns the link state for the given user. Available reports
// whether the user can actually bind right now (bot is live and user-binding
// is enabled by the admin); the user portal hides the Telegram card when false.
func (s *TelegramService) StatusForUser(userID string) (TelegramStatus, error) {
	var u model.User
	if err := s.db.First(&u, "id = ?", userID).Error; err != nil {
		return TelegramStatus{}, err
	}
	cfg, _ := s.sysCfg.GetTelegramConfig()
	available := s.liveBot() != nil && cfg.Enabled && cfg.UserBotEnabled
	return TelegramStatus{
		Bound:     u.TelegramID != 0,
		Notify:    u.TelegramNotify,
		Available: available,
	}, nil
}

// StatusForAdmin returns the link state for the given admin. Bound reports
// whether the admin has linked a Telegram chat (telegram_id != 0). The admin
// console uses this to render the correct "bound/unbound" state after a
// refresh, since the link is persisted server-side and not in local UI state.
func (s *TelegramService) StatusForAdmin(adminID uint) (TelegramStatus, error) {
	var a model.Admin
	if err := s.db.First(&a, "id = ?", adminID).Error; err != nil {
		return TelegramStatus{}, err
	}
	cfg, _ := s.sysCfg.GetTelegramConfig()
	// Admins can bind whenever the shared bot is live and Telegram is enabled
	// (unlike users, there is no separate user-bot gate for admins).
	available := s.liveBot() != nil && cfg.Enabled
	return TelegramStatus{
		Bound:     a.TelegramID != 0,
		Available: available,
	}, nil
}
