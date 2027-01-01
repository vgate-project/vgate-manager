package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// RegisterUser creates a new user account if registration is enabled. When
// invite codes are required it validates and consumes one; when email
// verification is required it creates a pending (disabled) account plus a
// verification token and emails the link, returning pending=true with no token
// (the caller should instruct the user to check their inbox). Otherwise it
// auto-logs-in and returns a token.
func (a *AuthService) RegisterUser(username, email, password, inviteCode string) (user *model.User, token string, exp time.Time, pending bool, err error) {
	// Normalize the email: it is the account's unique key and login identifier,
	// so store it lowercased for consistent case-insensitive matching.
	email = strings.ToLower(strings.TrimSpace(email))

	// Email-suffix whitelist: when configured, only allow registration from the
	// listed domains (exact match, case-insensitive). An empty list means no
	// restriction. Enforced before any further processing so a disallowed email
	// never reaches duplicate/quota checks.
	if a.sysCfg != nil {
		allowed, werr := a.sysCfg.GetRegisterEmailSuffixWhitelist()
		if werr != nil {
			return nil, "", time.Time{}, false, werr
		}
		if len(allowed) > 0 {
			domain := email[strings.LastIndex(email, "@")+1:]
			ok := slices.Contains(allowed, domain)
			if !ok {
				return nil, "", time.Time{}, false, errors.New("email domain not allowed")
			}
		}
	}

	if a.sysCfg != nil && !a.sysCfg.IsRegisterEnabled() {
		return nil, "", time.Time{}, false, errors.New("registration is disabled")
	}

	// Invite gating.
	if a.sysCfg != nil && a.sysCfg.IsRegisterRequireInvite() {
		if a.inviteSvc == nil {
			return nil, "", time.Time{}, false, errors.New("invite service unavailable")
		}
		if inviteCode == "" {
			return nil, "", time.Time{}, false, errors.New("invite code required")
		}
		if _, err = a.inviteSvc.ValidateAndConsume(inviteCode); err != nil {
			return nil, "", time.Time{}, false, err
		}
	}

	policy := DefaultPasswordPolicy()
	if a.sysCfg != nil {
		policy = a.sysCfg.GetPasswordPolicy()
	}
	if err = policy.Validate(password); err != nil {
		return nil, "", time.Time{}, false, err
	}

	// Check if username or email already exists.
	var count int64
	a.db.Model(&model.User{}).Where("username = ?", username).Count(&count)
	if count > 0 {
		return nil, "", time.Time{}, false, errors.New("username already exists")
	}
	a.db.Model(&model.User{}).Where("email = ?", email).Count(&count)
	if count > 0 {
		return nil, "", time.Time{}, false, errors.New("email already exists")
	}

	hash, herr := HashPassword(password)
	if herr != nil {
		return nil, "", time.Time{}, false, herr
	}

	requireVerify := a.sysCfg != nil && a.sysCfg.IsRegisterRequireEmailVerify()
	// New users inherit the global default invite quota (admin can override per
	// user later via Update).
	defaultQuota := 0
	if a.sysCfg != nil {
		defaultQuota = a.sysCfg.GetInviteDefaultUserQuota()
	}

	user = &model.User{
		ID:           util.NewUserID(),
		Username:     &username,
		Email:        email,
		PasswordHash: &hash,
		// Enabled is the admin on/off switch and is true at registration. The
		// pending (unverified) state is expressed by EmailVerified=false, not by
		// Enabled=false, so email_verified is the source of truth for "can use
		// the service". When verification is not required the account is
		// considered verified at creation.
		Enabled:       true,
		EmailVerified: !requireVerify,
		Level:         0,
		Credential:    util.NewCredential(),
		SubToken:      util.RandomToken(16),
		MaxInvites:    defaultQuota,
	}

	// New-user trial: grant a one-time free quota + optional expiry. Because
	// each person registers once, this is naturally one-time. QuotaResetEnabled
	// stays false so the monthly reset (userSvc.ResetDueQuotas) never wipes the
	// trial, and ExpireAt (when set) is honored by the node-sync filter in
	// server_api.go (expire_at IS NULL OR expire_at > now()).
	if a.sysCfg != nil && a.sysCfg.IsTrialEnabled() {
		if q := a.sysCfg.GetTrialQuotaBytes(); q > 0 {
			user.QuotaBytes = q
			user.QuotaResetEnabled = false
			if d := a.sysCfg.GetTrialDurationDays(); d > 0 {
				e := time.Now().Add(time.Duration(d) * 24 * time.Hour)
				user.ExpireAt = &e
			}
		}
	}

	if err = a.db.Create(user).Error; err != nil {
		return nil, "", time.Time{}, false, err
	}

	// Best-effort admin alert: notify on a new registration when the admin
	// enabled the new_registration alert. The bot service swallows errors.
	if a.telegramSvc != nil {
		source := "open"
		if a.sysCfg != nil && a.sysCfg.IsRegisterRequireInvite() {
			source = "invite"
		}
		a.telegramSvc.NotifyAdminEvent(CfgKeyAlertNewRegistration,
			fmt.Sprintf("New user registered: %s (via %s)", email, source))
	}

	// Email verification required → hold the account and email a link.
	if requireVerify {
		vtok := util.RandomToken(16)
		ev := &model.EmailVerification{
			ID:        util.NewVerificationID(),
			UserID:    user.ID,
			Email:     email,
			Token:     vtok,
			Purpose:   "register",
			ExpiresAt: time.Now().Add(24 * time.Hour),
		}
		if err = a.db.Create(ev).Error; err != nil {
			return user, "", time.Time{}, true, fmt.Errorf("create verification: %w", err)
		}
		if a.emailSvc != nil {
			link := a.buildVerifyLink(vtok)
			if serr := a.emailSvc.SendVerification(email, link, vtok); serr != nil {
				// Best-effort: the pending account + valid token still let the
				// user verify later; surface via log rather than failing signup.
				log.Warnf("registration: failed to send verification email to %s: %v", email, serr)
			}
		}
		// Issue a session even while pending: unverified accounts can now log in
		// (email verification only gates purchases and traffic, not login), so
		// the client can auto-log-in and land on the dashboard's verify banner
		// instead of a dead "waiting for verification" page.
		token, exp, _, err = a.UserLogin(email, password)
		if err != nil {
			return user, "", time.Time{}, true, fmt.Errorf("issue session: %w", err)
		}
		return user, token, exp, true, nil
	}

	// Auto-login: issue token.
	token, exp, _, err = a.UserLogin(email, password)
	if err != nil {
		return user, "", time.Time{}, false, fmt.Errorf("auto-login failed: %w", err)
	}
	return user, token, exp, false, nil
}

// buildVerifyLink returns the clickable verification URL, or "" when
// site.base_url is not configured (the raw token is shown in the email).
func (a *AuthService) buildVerifyLink(token string) string {
	if a.sysCfg == nil {
		return ""
	}
	base := a.sysCfg.GetSiteBaseURL()
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/verify-email?token=" + token
}

// VerifyEmail activates a pending account by redeeming its verification token.
func (a *AuthService) VerifyEmail(token string) error {
	if token == "" {
		return errors.New("verification token required")
	}
	var ev model.EmailVerification
	if err := a.db.Where("token = ?", token).First(&ev).Error; err != nil {
		return errors.New("invalid verification token")
	}
	var user model.User
	if err := a.db.First(&user, "id = ?", ev.UserID).Error; err != nil {
		return errors.New("user not found")
	}
	// Idempotent: if the account is already verified, treat a repeated or
	// already-consumed token as success rather than "invalid". This avoids
	// confusing "Verification failed" messages on the client when the user
	// refreshes the page or the auto-POST fires more than once.
	if user.EmailVerified {
		return nil
	}
	if !ev.Valid(time.Now()) {
		return errors.New("verification token is invalid or expired")
	}
	if err := a.db.Model(&user).Updates(map[string]any{
		"enabled":        true,
		"email_verified": true,
	}).Error; err != nil {
		return err
	}
	return a.db.Model(&ev).Update("consumed_at", new(time.Now())).Error
}

// ResendVerification re-issues the registration verification email for a
// pending (registered-but-unverified) account. Any prior un-consumed
// verification token for that user is invalidated so only the newest link
// works. To avoid leaking which addresses are already registered, a missing
// pending account (or disabled verification) is treated as a silent no-op.
func (a *AuthService) ResendVerification(email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if a.sysCfg != nil && !a.sysCfg.IsRegisterRequireEmailVerify() {
		return nil
	}
	var user model.User
	// Pending users now have enabled=true with email_verified=false, so match
	// only on the verification flag.
	if err := a.db.Where("email = ? AND email_verified = ?", email, false).
		First(&user).Error; err != nil {
		return nil // no pending account → silent no-op
	}
	now := time.Now()
	// Invalidate prior un-consumed tokens for this user/registration purpose.
	a.db.Model(&model.EmailVerification{}).
		Where("user_id = ? AND purpose = ? AND consumed_at IS NULL", user.ID, "register").
		Update("consumed_at", &now)
	vtok := util.RandomToken(16)
	ev := &model.EmailVerification{
		ID:        util.NewVerificationID(),
		UserID:    user.ID,
		Email:     email,
		Token:     vtok,
		Purpose:   "register",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	if err := a.db.Create(ev).Error; err != nil {
		return fmt.Errorf("create verification: %w", err)
	}
	if a.emailSvc != nil {
		link := a.buildVerifyLink(vtok)
		if serr := a.emailSvc.SendVerification(email, link, vtok); serr != nil {
			// Unlike registration (a best-effort side effect of signup), this
			// is a user-initiated resend: return the error so the client can
			// tell the user the email failed instead of falsely reporting a
			// 200 "sent". The pending account + valid token remain, so the
			// user can still retry later.
			log.Warnf("resend-verification: failed to send email to %s: %v", email, serr)
			return fmt.Errorf("failed to send verification email: %w", serr)
		}
	}
	return nil
}

func (a *AuthService) IsRegisterEnabled() bool {
	if a.sysCfg == nil {
		return false
	}
	return a.sysCfg.IsRegisterEnabled()
}

// IsRegisterRequireInvite reports whether registration requires an invite code.
func (a *AuthService) IsRegisterRequireInvite() bool {
	if a.sysCfg == nil {
		return false
	}
	return a.sysCfg.IsRegisterRequireInvite()
}

// IsRegisterRequireEmailVerify reports whether new accounts must verify email.
func (a *AuthService) IsRegisterRequireEmailVerify() bool {
	if a.sysCfg == nil {
		return false
	}
	return a.sysCfg.IsRegisterRequireEmailVerify()
}
