package service

import (
	"fmt"
	"strings"

	tb "gopkg.in/telebot.v4"
)

// handleAdminHelp lists the admin remote-control commands.
func (s *TelegramService) handleAdminHelp(c tb.Context) error {
	if !s.isAdmin(c.Sender().ID) {
		return c.Send("Unauthorized.")
	}
	help := "VGate Admin Commands\n\n" +
		"/astats - dashboard overview\n" +
		"/anodes - node list with status\n" +
		"/ausers - recent users\n" +
		"/abroadcast <text> - message all linked users\n" +
		"/aannounce <title> | <body> - create + broadcast an announcement"
	return c.Send(help)
}

// handleAdminStats replies with the dashboard overview.
func (s *TelegramService) handleAdminStats(c tb.Context) error {
	if !s.isAdmin(c.Sender().ID) {
		return c.Send("Unauthorized.")
	}
	if s.statsSvc == nil {
		return c.Send("Statistics service is not ready.")
	}
	ov, err := s.statsSvc.GetOverview("")
	if err != nil {
		return c.Send("Failed to load statistics.")
	}
	text := fmt.Sprintf("Overview\nUsers: %d (active 24h: %d)\nNodes: %d (online: %d)\nTraffic 24h: %s up / %s down",
		ov.UserCount, ov.OnlineUsers24h, ov.NodeCount, ov.NodeOnline,
		formatBytes(ov.Up24h), formatBytes(ov.Down24h))
	return c.Send(text)
}

// handleAdminNodes replies with the node list and online state.
func (s *TelegramService) handleAdminNodes(c tb.Context) error {
	if !s.isAdmin(c.Sender().ID) {
		return c.Send("Unauthorized.")
	}
	if s.nodeSvc == nil {
		return c.Send("Node service is not ready.")
	}
	// List only real nodes; virtual child nodes are not real data-plane
	// endpoints and should not appear in the admin node list.
	nodes, _, err := s.nodeSvc.List(1, 100, "real")
	if err != nil {
		return c.Send("Failed to load nodes.")
	}
	if len(nodes) == 0 {
		return c.Send("No nodes configured.")
	}
	var b strings.Builder
	b.WriteString("Nodes:\n")
	for _, n := range nodes {
		state := "offline"
		if n.Online {
			state = "online"
		}
		fmt.Fprintf(&b, "- %s [%s]\n", n.Name, state)
	}
	return c.Send(b.String())
}

// handleAdminUsers replies with the most recent users.
func (s *TelegramService) handleAdminUsers(c tb.Context) error {
	if !s.isAdmin(c.Sender().ID) {
		return c.Send("Unauthorized.")
	}
	users, _, err := s.userSvc.List(UserListFilter{}, 1, 10)
	if err != nil {
		return c.Send("Failed to load users.")
	}
	if len(users) == 0 {
		return c.Send("No users yet.")
	}
	var b strings.Builder
	b.WriteString("Recent users:\n")
	for _, u := range users {
		expiry := "never"
		if u.ExpireAt != nil {
			expiry = u.ExpireAt.Format("2006-01-02")
		}
		fmt.Fprintf(&b, "- %s (expires %s)\n", u.Email, expiry)
	}
	return c.Send(b.String())
}

// handleAdminBroadcast sends a message to every linked, opted-in user.
func (s *TelegramService) handleAdminBroadcast(c tb.Context) error {
	if !s.isAdmin(c.Sender().ID) {
		return c.Send("Unauthorized.")
	}
	text := strings.TrimSpace(strings.TrimPrefix(c.Text(), "/abroadcast"))
	if text == "" {
		return c.Send("Usage: /abroadcast <text>")
	}
	s.BroadcastToUsers(text)
	return c.Send("Broadcast queued.")
}

// handleAdminAnnounce creates an announcement and broadcasts it to linked users
// (when the announcement alert toggle is enabled).
func (s *TelegramService) handleAdminAnnounce(c tb.Context) error {
	if !s.isAdmin(c.Sender().ID) {
		return c.Send("Unauthorized.")
	}
	raw := strings.TrimSpace(strings.TrimPrefix(c.Text(), "/aannounce"))
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" {
		return c.Send("Usage: /aannounce <title> | <body>")
	}
	title := strings.TrimSpace(parts[0])
	body := strings.TrimSpace(parts[1])
	a, err := s.annSvc.Create(title, body, false, true, 0)
	if err != nil {
		return c.Send("Failed to create announcement.")
	}
	// Broadcast if the admin enabled announcement alerts; Create() already
	// broadcasts when enabled, so only send here if it did not.
	if !s.sysCfgAlertAnnouncement() {
		s.BroadcastToUsers(fmt.Sprintf("%s\n\n%s", title, body))
	}
	return c.Send(fmt.Sprintf("Announcement %s created.", a.ID))
}

// sysCfgAlertAnnouncement reports whether the announcement alert is enabled.
func (s *TelegramService) sysCfgAlertAnnouncement() bool {
	cfg, err := s.sysCfg.GetTelegramConfig()
	if err != nil {
		return false
	}
	return cfg.AlertAnnouncement
}
