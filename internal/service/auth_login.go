package service

import (
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// AdminLogin authenticates an admin and returns (access token, refresh token, access expiry).
func (a *AuthService) AdminLogin(username, password string) (string, string, time.Time, error) {
	var admin model.Admin
	if err := a.db.Where("username = ?", username).First(&admin).Error; err != nil {
		return "", "", time.Time{}, errors.New("invalid credentials")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(admin.PasswordHash), []byte(password)); err != nil {
		return "", "", time.Time{}, errors.New("invalid credentials")
	}
	access, exp, err := a.issueAdminToken(&admin)
	if err != nil {
		return "", "", time.Time{}, err
	}
	refresh, err := a.issueRefreshToken(admin.ID)
	if err != nil {
		return "", "", time.Time{}, err
	}
	return access, refresh, exp, nil
}

// RefreshAdmin exchanges a refresh token for a new access token. The refresh
// token is opaque, DB-stored, and revocable.
func (a *AuthService) RefreshAdmin(refreshToken string) (string, time.Time, error) {
	var rt model.RefreshToken
	if err := a.db.Where("id = ?", refreshToken).First(&rt).Error; err != nil {
		return "", time.Time{}, errors.New("invalid refresh token")
	}
	if rt.Revoked || time.Now().After(rt.ExpiresAt) {
		return "", time.Time{}, errors.New("refresh token revoked or expired")
	}
	var admin model.Admin
	if err := a.db.First(&admin, rt.AdminID).Error; err != nil {
		return "", time.Time{}, errors.New("admin not found")
	}
	return a.issueAdminToken(&admin)
}

// UserLogin authenticates a user by email (only if a password is set) and
// returns an access token plus the user's level. Users do not receive refresh
// tokens. The email is normalized to lowercase so login is case-insensitive.
func (a *AuthService) UserLogin(email, password string) (string, time.Time, int, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var user model.User
	if err := a.db.Where("email = ?", email).First(&user).Error; err != nil {
		return "", time.Time{}, 0, errors.New("invalid credentials")
	}
	if user.PasswordHash == nil {
		return "", time.Time{}, 0, errors.New("user has no password set")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(password)); err != nil {
		return "", time.Time{}, 0, errors.New("invalid credentials")
	}
	if !user.Enabled {
		return "", time.Time{}, 0, errors.New("user disabled")
	}
	at, _ := a.ttl()
	exp := time.Now().Add(at)
	claims := Claims{
		Type:   "user",
		UserID: user.ID,
		Level:  user.Level,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}
	if user.Username != nil {
		claims.Username = *user.Username
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(a.secret))
	return s, exp, user.Level, err
}
