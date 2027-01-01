package service

import (
	"strings"

	"gorm.io/gorm"

	"github.com/vgate-project/vgate-manager/internal/model"
)

// ListMine returns a user's own orders, newest first.
func (s *OrderService) ListMine(userID string, page, pageSize int) ([]model.Order, int64, error) {
	var orders []model.Order
	var total int64
	s.db.Model(&model.Order{}).Where("user_id = ?", userID).Count(&total)
	err := s.db.Where("user_id = ?", userID).Order("created_at DESC").
		Limit(pageSize).Offset((page - 1) * pageSize).
		Find(&orders).Error
	return orders, total, err
}

// OrderListFilter holds optional filtering/sorting parameters for List.
type OrderListFilter struct {
	Search string // substring match on user_id, user email or out_trade_no
	Status string // pending|paid|closed; empty = all
	SortBy string // created_at|amount|status|paid_at|user_id|kind|email
	Order  string // asc|desc
}

// orderSortableColumns whitelists columns for ORDER BY.
var orderSortableColumns = map[string]string{
	"created_at": "created_at",
	"amount":     "amount",
	"status":     "status",
	"paid_at":    "paid_at",
	"user_id":    "user_id",
	"kind":       "kind",
}

// List returns all orders (admin), with optional filtering/sorting. UserEmail
// is populated for display.
func (s *OrderService) List(filter OrderListFilter, page, pageSize int) ([]model.Order, int64, error) {
	q := s.db.Model(&model.Order{})
	if filter.Search != "" {
		like := "%" + filter.Search + "%"
		q = q.Where("user_id LIKE ? OR out_trade_no LIKE ? OR user_id IN (SELECT id FROM users WHERE email LIKE ?)", like, like, like)
	}
	if filter.Status != "" {
		q = q.Where("status = ?", filter.Status)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	order := "created_at DESC"
	if filter.SortBy == "email" {
		// Sorting by the owner's email needs the users table; LEFT JOIN keeps
		// orphaned orders (deleted user) listed instead of dropping them.
		q = q.Joins("LEFT JOIN users ON users.id = orders.user_id")
		dir := "ASC"
		if strings.EqualFold(filter.Order, "desc") {
			dir = "DESC"
		}
		order = "users.email " + dir
	} else if col, ok := orderSortableColumns[filter.SortBy]; ok {
		dir := "ASC"
		if strings.EqualFold(filter.Order, "desc") {
			dir = "DESC"
		}
		order = col + " " + dir
	}

	var orders []model.Order
	err := q.Order(order).
		Limit(pageSize).Offset((page - 1) * pageSize).
		Find(&orders).Error
	if err != nil {
		return nil, 0, err
	}
	s.populateUserEmails(orders)
	return orders, total, nil
}

// populateUserEmails batch-loads the owner emails for a page of orders.
func (s *OrderService) populateUserEmails(orders []model.Order) {
	if len(orders) == 0 {
		return
	}
	ids := make([]string, 0, len(orders))
	for _, o := range orders {
		ids = append(ids, o.UserID)
	}
	var users []model.User
	if err := s.db.Select("id, email").Where("id IN ?", ids).Find(&users).Error; err != nil {
		return
	}
	emailByID := make(map[string]string, len(users))
	for _, u := range users {
		emailByID[u.ID] = u.Email
	}
	for i := range orders {
		orders[i].UserEmail = emailByID[orders[i].UserID]
	}
}

// Get returns an order, enforcing that it belongs to userID.
func (s *OrderService) Get(id, userID string) (*model.Order, error) {
	var order model.Order
	if err := s.db.First(&order, "id = ?", id).Error; err != nil {
		return nil, err
	}
	if order.UserID != userID {
		return nil, gorm.ErrRecordNotFound
	}
	return &order, nil
}

// AdminGet returns any order by id (admin).
func (s *OrderService) AdminGet(id string) (*model.Order, error) {
	var order model.Order
	if err := s.db.First(&order, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &order, nil
}
