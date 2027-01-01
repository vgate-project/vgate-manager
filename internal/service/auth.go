package service

import (
	"fmt"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// Claims is the JWT claim set shared by admin and user tokens. The Type field
// distinguishes "admin" from "user" so one middleware can guard both.
type Claims struct {
	Type     string `json:"type"` // "admin" | "user"
	AdminID  uint   `json:"admin_id,omitempty"`
	Username string `json:"username,omitempty"`
	Role     string `json:"role,omitempty"` // super_admin | admin
	UserID   string `json:"user_id,omitempty"`
	Level    int    `json:"level,omitempty"` // user's access tier, carried for identity/display
	jwt.RegisteredClaims
}

type AuthService struct {
	db     *gorm.DB
	secret string
	// accessTTL/refreshTTL are the config.yml defaults, used when no
	// SystemConfigService is wired (e.g. the `admin create` CLI) or when the
	// DB read fails. Runtime overrides come from the system_configs table.
	accessTTL   time.Duration
	refreshTTL  time.Duration
	sysCfg      *SystemConfigService
	inviteSvc   *InviteService
	emailSvc    *EmailService
	telegramSvc *TelegramService
}

func NewAuthService(db *gorm.DB, secret string, accessTTL, refreshTTL time.Duration) *AuthService {
	return &AuthService{db: db, secret: secret, accessTTL: accessTTL, refreshTTL: refreshTTL}
}

// SetConfigService injects the SystemConfigService so JWT TTLs can be read from
// the database at token-issue time (allowing admin edits without restart).
func (a *AuthService) SetConfigService(svc *SystemConfigService) {
	a.sysCfg = svc
}

// SetInviteService wires the invite service so registration can validate and
// consume invite codes.
func (a *AuthService) SetInviteService(svc *InviteService) {
	a.inviteSvc = svc
}

// SetEmailService wires the email service so registration can send the
// verification mail when email verification is required.
func (a *AuthService) SetEmailService(svc *EmailService) {
	a.emailSvc = svc
}

// SetTelegramService wires the Telegram bot service so registration can emit
// an admin alert (when the admin enabled the new_registration alert).
func (a *AuthService) SetTelegramService(svc *TelegramService) {
	a.telegramSvc = svc
}

// ttl returns the effective access/refresh TTLs, preferring DB overrides and
// falling back to the config.yml defaults on any error.
func (a *AuthService) ttl() (access, refresh time.Duration) {
	access, refresh = a.accessTTL, a.refreshTTL
	if a.sysCfg == nil {
		return
	}
	m, err := a.sysCfg.GetAll()
	if err != nil {
		return
	}
	if v, ok := m[CfgKeyJWTAccessTTLSecs]; ok {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			access = time.Duration(n) * time.Second
		}
	}
	if v, ok := m[CfgKeyJWTRefreshTTLSecs]; ok {
		if n, e := strconv.Atoi(v); e == nil && n > 0 {
			refresh = time.Duration(n) * time.Second
		}
	}
	return
}

// HashPassword returns a bcrypt hash of the plaintext password.
func (a *AuthService) HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}
