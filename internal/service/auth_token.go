package service

import (
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// VerifyToken parses and validates a JWT, returning the claims.
func (a *AuthService) VerifyToken(tokenStr string) (*Claims, error) {
	claims := &Claims{}
	_, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return []byte(a.secret), nil
	})
	if err != nil {
		return nil, err
	}
	return claims, nil
}

func (a *AuthService) issueAdminToken(admin *model.Admin) (string, time.Time, error) {
	at, _ := a.ttl()
	exp := time.Now().Add(at)
	claims := Claims{
		Type:     "admin",
		AdminID:  admin.ID,
		Username: admin.Username,
		Role:     admin.Role,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(a.secret))
	return s, exp, err
}

func (a *AuthService) issueRefreshToken(adminID uint) (string, error) {
	_, rtTTL := a.ttl()
	rt := model.RefreshToken{
		ID:        util.RandomToken(16),
		AdminID:   adminID,
		ExpiresAt: time.Now().Add(rtTTL),
	}
	if err := a.db.Create(&rt).Error; err != nil {
		return "", err
	}
	return rt.ID, nil
}
