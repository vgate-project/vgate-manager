package service

import (
	"fmt"
	"strings"
	"time"

	tb "gopkg.in/telebot.v4"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// registerHandlers wires the inbound command handlers onto a telebot instance.
func (s *TelegramService) registerHandlers(b *tb.Bot) {
	// Public entry point. With a payload it binds the chat to a VGate account;
	// without it, it shows the help text.
	b.Handle("/start", func(c tb.Context) error {
		args := c.Args()
		if len(args) == 0 {
			return s.handleHelp(c)
		}
		// Telegram deep links can only carry a payload via /start, so the
		// bind code is prefixed (a_ = admin, u_ = user) to route it.
		switch {
		case strings.HasPrefix(args[0], telegramBindPrefixAdmin):
			return s.handleAdminBind(c, args[0])
		default:
			return s.handleBind(c, args[0])
		}
	})
	b.Handle("/status", s.handleStatus)
	b.Handle("/sub", s.handleSub)
	b.Handle("/unbind", s.handleUnbind)
	b.Handle("/help", s.handleHelp)

	// Master command for admins to link their own Telegram chat so they
	// can reply to tickets from the bot. The code is issued from the admin
	// console (POST /admin/me/telegram/bind).
	b.Handle("/astart", func(c tb.Context) error {
		args := c.Args()
		if len(args) > 0 {
			return s.handleAdminBind(c, args[0])
		}
		return s.handleAdminHelp(c)
	})

	// Admin-only remote-control commands.
	b.Handle("/ahelp", s.handleAdminHelp)
	b.Handle("/astats", s.handleAdminStats)
	b.Handle("/anodes", s.handleAdminNodes)
	b.Handle("/ausers", s.handleAdminUsers)
	b.Handle("/abroadcast", s.handleAdminBroadcast)
	b.Handle("/aannounce", s.handleAdminAnnounce)

	// Any plain-text reply (not a command) that quotes a ticket notification
	// message is treated as an admin reply to that ticket. Non-matching text
	// is ignored (returns nil) so commands and ordinary chat still work.
	b.Handle(tb.OnText, s.handleAdminTicketReply)
}

// handleBind links the sending Telegram chat to the VGate account that issued
// the one-time bind code. The code is redeemed from the user portal.
func (s *TelegramService) handleBind(c tb.Context, code string) error {
	now := time.Now()
	var u model.User
	if err := s.db.Where("telegram_bind_token = ? AND telegram_bind_expires_at > ?", stripBindPrefix(code), now).First(&u).Error; err != nil {
		return c.Send("Invalid or expired bind code. Please generate a new one from the user portal.")
	}
	wasBound := u.TelegramID != 0
	u.TelegramID = c.Sender().ID
	u.TelegramBoundAt = &now
	u.TelegramNotify = true
	u.TelegramBindToken = ""
	u.TelegramBindExpiresAt = nil
	if err := s.db.Save(&u).Error; err != nil {
		return c.Send("Failed to link your account. Please try again.")
	}
	s.clearAlert(u.ID)
	if err := c.Send(fmt.Sprintf("Your Telegram account is now linked to %s.", u.Email)); err != nil {
		return err
	}
	// On a first-ever bind, surface the available commands so the user
	// discovers what the bot can do.
	if !wasBound {
		return c.Send(s.userCommandsText())
	}
	return nil
}

// userCommandsText returns the list of bot commands available to a linked
// user. It is sent on first bind so new users discover what they can do.
func (s *TelegramService) userCommandsText() string {
	return "Here are the commands you can use:\n" +
		"/status - show your traffic, quota and expiry\n" +
		"/sub - get your subscription link\n" +
		"/unbind - unlink this Telegram account\n" +
		"/help - show help message"
}

// handleHelp shows the public command list to unbound or bound users.
func (s *TelegramService) handleHelp(c tb.Context) error {
	help := "VGate Telegram Bot\n\n" +
		"Link your account from the user portal, then use:\n" +
		"/status - show your traffic, quota and expiry\n" +
		"/sub - get your subscription link\n" +
		"/unbind - unlink this Telegram account\n" +
		"/help - show this message"
	return c.Send(help)
}

// handleStatus reports the caller's own usage summary.
func (s *TelegramService) handleStatus(c tb.Context) error {
	var u model.User
	if err := s.db.Where("telegram_id = ?", c.Sender().ID).First(&u).Error; err != nil {
		return c.Send("Your Telegram account is not linked to any VGate account. Use /start <code> from the user portal.")
	}
	quota := "No quota"
	if u.QuotaBytes == -1 {
		quota = "Unlimited"
	} else if u.QuotaBytes > 0 {
		used := u.UpTotal + u.DownTotal
		pct := float64(used) / float64(u.QuotaBytes) * 100
		quota = fmt.Sprintf("%s / %s (%.0f%%)", formatBytes(used), formatBytes(u.QuotaBytes), pct)
	}
	expiry := "never"
	if u.ExpireAt != nil {
		expiry = u.ExpireAt.Format("2006-01-02 15:04")
	}
	enabled := "yes"
	if !u.Enabled {
		enabled = "no"
	}
	text := fmt.Sprintf("Account: %s\nEnabled: %s\nTraffic: %s\nExpires: %s",
		u.Email, enabled, quota, expiry)
	return c.Send(text)
}

// handleSub returns the caller's subscription link.
func (s *TelegramService) handleSub(c tb.Context) error {
	var u model.User
	if err := s.db.Where("telegram_id = ?", c.Sender().ID).First(&u).Error; err != nil {
		return c.Send("Your Telegram account is not linked to any VGate account. Use /start <code> from the user portal.")
	}
	baseURLs, _ := s.sysCfg.GetSubBaseURLs()
	subURL, base64URL := s.subSvc.SubscribeURL(u.SubToken, baseURLs, "")
	text := fmt.Sprintf("Subscription link:\n%s\n\nv2ray base64:\n%s", subURL, base64URL)
	return c.Send(text)
}

// handleUnbind clears the Telegram link for the caller's account.
func (s *TelegramService) handleUnbind(c tb.Context) error {
	res := s.db.Model(&model.User{}).
		Where("telegram_id = ?", c.Sender().ID).
		Updates(map[string]any{
			"telegram_id":              0,
			"telegram_bound_at":        nil,
			"telegram_notify":          false,
			"telegram_bind_token":      "",
			"telegram_bind_expires_at": nil,
		})
	if res.Error != nil {
		return c.Send("Failed to unlink. Please try again.")
	}
	if res.RowsAffected == 0 {
		return c.Send("This Telegram account is not linked to any VGate account.")
	}
	return c.Send("Your Telegram account has been unlinked.")
}
