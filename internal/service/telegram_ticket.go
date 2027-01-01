package service

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	log "github.com/sirupsen/logrus"
	tb "gopkg.in/telebot.v4"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// NotifyAdminsTicket sends a ticket summary to every admin chat so they can
// follow (and reply to) tickets from Telegram. It is gated by the
// alert_ticket toggle and is a no-op when disabled or the bot is not running.
// Each sent message is remembered (chatID:msgID -> ticketID) so an admin can
// reply by quoting it. A "ref:<ticketID>" footer provides a restart-safe
// fallback if the in-memory map is lost.
func (s *TelegramService) NotifyAdminsTicket(t *model.Ticket, content string) {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil {
		log.Warnf("telegram: ticket alert skipped: failed to read config: %v", err)
		return
	}
	if !cfg.Enabled {
		log.Debugf("telegram: ticket alert skipped: telegram.enabled is false")
		return
	}
	if !cfg.AlertTicket {
		log.Debugf("telegram: ticket alert skipped: telegram.alert_ticket is false")
		return
	}
	bot := s.liveBot()
	if bot == nil {
		log.Warnf("telegram: ticket alert skipped: bot is not running (check telegram.enabled and telegram.bot_token)")
		return
	}
	admins := s.linkedAdminChatIDs()
	if len(admins) == 0 {
		log.Warnf("telegram: ticket alert skipped: no admin has linked a Telegram chat (telegram_id = 0)")
		return
	}
	var u model.User
	userLabel := t.UserID
	if err := s.db.First(&u, "id = ?", t.UserID).Error; err == nil && u.Email != "" {
		userLabel = u.Email
	}
	text := fmt.Sprintf("🎫 Ticket: %s\nPriority: %s\nFrom: %s\nStatus: %s\n\n%s\n\nref:%s",
		t.Subject, t.Priority, userLabel, t.Status, content, t.ID)
	for _, id := range admins {
		sent, err := bot.Send(&tb.Chat{ID: id}, text)
		if err != nil {
			log.Warnf("telegram: failed to send ticket alert to admin %d: %v", id, err)
			continue
		}
		if sent != nil {
			s.ticketReplyMu.Lock()
			s.ticketReplyMap[fmt.Sprintf("%d:%d", id, sent.ID)] = t.ID
			s.ticketReplyMu.Unlock()
		}
	}
}

// ticketIDFromReply resolves the ticket a quoted message refers to: first via
// the in-memory map, then via the "ref:<ticketID>" footer embedded in the text.
func (s *TelegramService) ticketIDFromReply(m *tb.Message) string {
	if m == nil {
		return ""
	}
	s.ticketReplyMu.Lock()
	if id, ok := s.ticketReplyMap[fmt.Sprintf("%d:%d", m.Chat.ID, m.ID)]; ok {
		s.ticketReplyMu.Unlock()
		return id
	}
	s.ticketReplyMu.Unlock()
	// Fallback: parse "ref:<ticketID>" from the quoted message text.
	const prefix = "ref:"
	idx := strings.LastIndex(m.Text, prefix)
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(m.Text[idx+len(prefix):])
}

// handleAdminTicketReply lets an admin reply to a ticket by quoting the bot's
// ticket notification message. It only acts on replies from admin chats to a
// tracked ticket message; everything else is left untouched so commands and
// ordinary chatter keep working.
func (s *TelegramService) handleAdminTicketReply(c tb.Context) error {
	msg := c.Message()
	if msg.ReplyTo == nil {
		return nil
	}
	if !s.isAdmin(c.Sender().ID) {
		return nil
	}
	ticketID := s.ticketIDFromReply(msg.ReplyTo)
	if ticketID == "" {
		return nil
	}
	content := strings.TrimSpace(c.Text())
	if content == "" {
		return c.Send("Empty reply ignored.")
	}
	if s.ticketSvc == nil {
		return c.Send("Ticket service unavailable.")
	}
	// Map the Telegram chat back to a VGate admin ID so the reply is
	// attributed to the right admin (not the raw Telegram chat ID).
	adminID, err := s.adminIDForChat(c.Sender().ID)
	if err != nil {
		return c.Send("Link your Telegram to an admin account before replying (set admin telegram_id).")
	}
	if _, err := s.ticketSvc.AddAdminMessage(adminID, ticketID, content); err != nil {
		return c.Send("Failed to save reply: " + err.Error())
	}
	return c.Send("✅ Replied to ticket.")
}

// adminIDForChat resolves a Telegram chat ID to the owning VGate admin's
// numeric ID. Admins must link their Telegram chat (admin.telegram_id) for
// reply attribution; an unlinked chat yields an error so replies are never
// mis-attributed to the wrong admin.
func (s *TelegramService) adminIDForChat(chatID int64) (string, error) {
	if s.authSvc == nil {
		return "", errors.New("auth service unavailable")
	}
	admin, err := s.authSvc.GetAdminByTelegramID(chatID)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(uint64(admin.ID), 10), nil
}
