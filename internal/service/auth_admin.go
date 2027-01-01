package service

import (
	"errors"
	"fmt"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
	"github.com/vgate-project/vgate-manager/internal/util"
)

// BootstrapAdmin creates a super_admin account iff no admins exist yet. Called
// on startup, and idempotent. If password is empty, a random password is
// generated and returned so the caller can surface it to the operator (the
// plaintext is never stored — only its bcrypt hash). Returns the password
// actually used (empty when an admin already existed).
func (a *AuthService) BootstrapAdmin(username, password string) (string, error) {
	var count int64
	if err := a.db.Model(&model.Admin{}).Count(&count).Error; err != nil {
		return "", fmt.Errorf("count admins: %w", err)
	}
	if count > 0 {
		return "", nil
	}
	if password == "" {
		password = util.RandomToken(12)
	}
	hash, err := a.HashPassword(password)
	if err != nil {
		return "", err
	}
	if err := a.db.Create(&model.Admin{
		Username:     username,
		PasswordHash: hash,
		Role:         "super_admin",
	}).Error; err != nil {
		return "", err
	}
	return password, nil
}

// CreateAdmin creates a new admin account (for the CLI / super_admin API).
func (a *AuthService) CreateAdmin(username, password, role string) (*model.Admin, error) {
	if role == "" {
		role = "admin"
	}
	if !validAdminRole(role) {
		return nil, errors.New("invalid role")
	}
	hash, err := a.HashPassword(password)
	if err != nil {
		return nil, err
	}
	admin := &model.Admin{Username: username, PasswordHash: hash, Role: role}
	if err := a.db.Create(admin).Error; err != nil {
		return nil, err
	}
	return admin, nil
}

// ListAdmins returns admin accounts, paginated.
func (a *AuthService) ListAdmins(page, pageSize int) ([]model.Admin, int64, error) {
	var admins []model.Admin
	var total int64
	a.db.Model(&model.Admin{}).Count(&total)
	err := a.db.Order("created_at ASC").
		Limit(pageSize).Offset((page - 1) * pageSize).
		Find(&admins).Error
	return admins, total, err
}

// UpdateAdminPassword sets a new password for an admin.
func (a *AuthService) UpdateAdminPassword(id uint, password string) error {
	hash, err := a.HashPassword(password)
	if err != nil {
		return err
	}
	res := a.db.Model(&model.Admin{}).Where("id = ?", id).Update("password_hash", hash)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// validAdminRole reports whether role is one of the known admin roles.
func validAdminRole(role string) bool {
	return role == "super_admin" || role == "admin"
}

// GetAdmin returns a single admin by id.
func (a *AuthService) GetAdmin(id uint) (*model.Admin, error) {
	var admin model.Admin
	if err := a.db.First(&admin, id).Error; err != nil {
		return nil, err
	}
	return &admin, nil
}

// GetAdminByTelegramID returns the admin linked to a Telegram chat ID, or
// nil when none is linked.
func (a *AuthService) GetAdminByTelegramID(telegramID int64) (*model.Admin, error) {
	if telegramID == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	var admin model.Admin
	if err := a.db.Where("telegram_id = ?", telegramID).First(&admin).Error; err != nil {
		return nil, err
	}
	return &admin, nil
}

// SetAdminTelegram links (or unlinks, with chatID 0) a Telegram chat to an
// admin account. Used by the admin Telegram bind flow. A chat may only be
// linked to one admin, so before linking we clear any other admin that already
// holds the same chat id; this prevents two admins from answering tickets under
// the same Telegram identity. Unlinking (chatID 0) only touches the target row.
func (a *AuthService) SetAdminTelegram(adminID uint, chatID int64) error {
	if chatID != 0 {
		// Clear the chat from any other admin that may still hold it.
		if res := a.db.Model(&model.Admin{}).
			Where("telegram_id = ? AND id <> ?", chatID, adminID).
			Updates(map[string]any{
				"telegram_id":              0,
				"telegram_bind_token":      "",
				"telegram_bind_expires_at": nil,
			}); res.Error != nil {
			return res.Error
		}
	}
	res := a.db.Model(&model.Admin{}).
		Where("id = ?", adminID).
		Updates(map[string]any{
			"telegram_id":              chatID,
			"telegram_bind_token":      "",
			"telegram_bind_expires_at": nil,
		})
	return res.Error
}

// UpdateAdmin changes an admin's username and/or role. An empty field is left
// unchanged. Role, when set, must be a known value.
func (a *AuthService) UpdateAdmin(id uint, username, role string) (*model.Admin, error) {
	var admin model.Admin
	if err := a.db.First(&admin, id).Error; err != nil {
		return nil, err
	}
	if role != "" {
		if !validAdminRole(role) {
			return nil, errors.New("invalid role")
		}
		// Demoting the last remaining super_admin would leave zero super admins
		// and lock out management; refuse it (mirrors DeleteAdmin's guard).
		if role != "super_admin" && admin.Role == "super_admin" {
			var n int64
			a.db.Model(&model.Admin{}).Where("role = ?", "super_admin").Count(&n)
			if n <= 1 {
				return nil, errors.New("cannot demote the last super admin")
			}
		}
		admin.Role = role
	}
	if username != "" {
		admin.Username = username
	}
	if err := a.db.Save(&admin).Error; err != nil {
		return nil, err
	}
	return &admin, nil
}

// DeleteAdmin removes an admin. The caller may not delete their own account,
// and the last remaining super_admin may not be deleted (to avoid locking out
// management). currentAdminID is the authenticated caller's id.
func (a *AuthService) DeleteAdmin(id, currentAdminID uint) error {
	if id == currentAdminID {
		return errors.New("cannot delete your own account")
	}
	var admin model.Admin
	if err := a.db.First(&admin, id).Error; err != nil {
		return err
	}
	if admin.Role == "super_admin" {
		var n int64
		a.db.Model(&model.Admin{}).Where("role = ?", "super_admin").Count(&n)
		if n <= 1 {
			return errors.New("cannot delete the last super admin")
		}
	}
	return a.db.Delete(&admin).Error
}

// ChangeOwnAdminPassword lets an admin rotate their own password. It verifies
// the current password before hashing the new one, then revokes all of the
// admin's outstanding refresh tokens so any other active sessions are forced to
// re-authenticate.
func (a *AuthService) ChangeOwnAdminPassword(adminID uint, oldPwd, newPwd string) error {
	var admin model.Admin
	if err := a.db.First(&admin, adminID).Error; err != nil {
		return err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(admin.PasswordHash), []byte(oldPwd)); err != nil {
		return errors.New("invalid current password")
	}
	policy := DefaultPasswordPolicy()
	if a.sysCfg != nil {
		policy = a.sysCfg.GetPasswordPolicy()
	}
	if err := policy.Validate(newPwd); err != nil {
		return err
	}
	hash, err := a.HashPassword(newPwd)
	if err != nil {
		return err
	}
	if err := a.db.Model(&admin).Update("password_hash", hash).Error; err != nil {
		return err
	}
	// Force re-login on every other session: revoke issued refresh tokens.
	return a.db.Model(&model.RefreshToken{}).
		Where("admin_id = ?", adminID).Update("revoked", true).Error
}
