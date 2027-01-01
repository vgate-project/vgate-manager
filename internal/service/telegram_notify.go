package service

import (
	"errors"
	"fmt"
	"strconv"

	log "github.com/sirupsen/logrus"
	tb "gopkg.in/telebot.v4"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// SendToAdmin reports delivery failures without including credentials.
func (s *TelegramService) SendToAdmin(text string) error {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil || !cfg.Enabled {
		return err
	}
	bot := s.liveBot()
	if bot == nil {
		return errors.New("telegram bot unavailable")
	}
	var ids []int64
	if err := s.db.Model(&model.Admin{}).Where("telegram_id <> 0").Pluck("telegram_id", &ids).Error; err != nil {
		return err
	}
	failed := 0
	for _, id := range ids {
		if _, err := bot.Send(&tb.Chat{ID: id}, text); err != nil {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("telegram delivery failed for %d admin chats", failed)
	}
	return nil
}

// NotifyUser delivers text to a single user's linked Telegram chat. It is a
// no-op when Telegram is disabled, the bot is not running, or the user has not
// linked a chat / opted out of notifications.
func (s *TelegramService) NotifyUser(userID, text string) (bool, error) {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil || !cfg.Enabled || !cfg.UserBotEnabled {
		return false, err
	}
	var u model.User
	if err := s.db.Select("telegram_id", "telegram_notify").First(&u, "id = ?", userID).Error; err != nil {
		return false, err
	}
	if u.TelegramID == 0 || !u.TelegramNotify {
		return false, nil
	}
	bot := s.liveBot()
	if bot == nil {
		return false, errors.New("telegram bot unavailable")
	}
	_, err = bot.Send(&tb.Chat{ID: u.TelegramID}, text)
	return err == nil, err
}

// NotifyAdminEvent sends text to admins for the named event, but only if that
// event's toggle (telegram.alert_*) is enabled. Unknown event keys are dropped.
func (s *TelegramService) NotifyAdminEvent(eventKey, text string) error {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil || !cfg.Enabled {
		return err
	}
	var on bool
	switch eventKey {
	case CfgKeyAlertNewRegistration:
		on = cfg.AlertNewReg
	case CfgKeyAlertOrderPaid:
		on = cfg.AlertOrderPaid
	case CfgKeyAlertNodeUp:
		on = cfg.AlertNodeUp
	case CfgKeyAlertNodeDown:
		on = cfg.AlertNodeDown
	case CfgKeyAlertTrafficExceeded:
		on = cfg.AlertTraffic
	case CfgKeyAlertAnnouncement:
		on = cfg.AlertAnnouncement
	default:
		return err
	}
	if !on {
		return err
	}
	return s.SendToAdmin(text)
}

// BroadcastToUsers delivers text to every linked user who opted into Telegram
// notifications. It is a no-op when disabled or the bot is not running. Returns
// the number of recipients successfully reached and the total targeted.
func (s *TelegramService) BroadcastToUsers(text string) (sent, total int) {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil || !cfg.Enabled || !cfg.UserBotEnabled {
		return 0, 0
	}
	bot := s.liveBot()
	if bot == nil {
		return 0, 0
	}
	var users []model.User
	if err := s.db.Where("telegram_id <> 0 AND telegram_notify = ?", true).Find(&users).Error; err != nil {
		log.Errorf("telegram: broadcast query failed: %v", err)
		return 0, 0
	}
	for _, u := range users {
		if _, err := bot.Send(&tb.Chat{ID: u.TelegramID}, text); err != nil {
			log.Warnf("telegram: failed to broadcast to user %s: %v", u.Email, err)
		} else {
			sent++
		}
	}
	return sent, len(users)
}

// formatBytes renders a byte count in human-readable form (e.g. "1.2 GB").
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	return fmt.Sprintf("%.1f %s", float64(n)/float64(div), units[exp])
}
