package policy

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PolicyRepository interface {
	GetPolicyById(ctx context.Context, id string) (*Policy, error)
	GetPolicyByName(ctx context.Context, name string) (*Policy, error)
	GetAllPolicies(ctx context.Context) ([]*Policy, error)
	CreatePolicy(ctx context.Context, policy *Policy) (*Policy, error)
	UpdatePolicy(ctx context.Context, id string, policy *Policy) (*Policy, error)
	DeletePolicy(ctx context.Context, id string) error
}

var ErrPolicyNotFound = errors.New("Policy not found")

type policyRepository struct {
	db *gorm.DB
}

func NewPolicyRepository(db *gorm.DB) PolicyRepository {
	return &policyRepository{
		db: db,
	}
}

func (r *policyRepository) GetPolicyById(ctx context.Context, id string) (*Policy, error) {
	var policy Policy

	err := r.db.WithContext(ctx).First(&policy, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrPolicyNotFound
	}
	if err != nil {
		return nil, err
	}

	return &policy, nil
}

func (r *policyRepository) GetAllPolicies(ctx context.Context) ([]*Policy, error) {
	/* Non-nil so an empty table is sent as [] and not null */
	policies := []*Policy{}

	err := r.db.WithContext(ctx).Order("name").Find(&policies).Error
	if err != nil {
		return nil, err
	}

	return policies, nil
}

func (r *policyRepository) GetPolicyByName(ctx context.Context, name string) (*Policy, error) {
	var policy Policy

	err := r.db.WithContext(ctx).First(&policy, "name = ?", name).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrPolicyNotFound
	}
	if err != nil {
		return nil, err
	}

	return &policy, nil
}

/* The ID comes from the column default and GORM reads it back (RETURNING), so policy is complete after Create */
func (r *policyRepository) CreatePolicy(ctx context.Context, policy *Policy) (*Policy, error) {
	if err := r.db.WithContext(ctx).Create(policy).Error; err != nil {
		return nil, err
	}

	return policy, nil
}

/*
Replaces every column except id and created_at.
Select("*") makes GORM write zero values too (false, 0), which a plain Updates(struct) would skip.
RETURNING fills policy with the row as stored.
*/
func (r *policyRepository) UpdatePolicy(ctx context.Context, id string, policy *Policy) (*Policy, error) {
	policy.ID = id

	result := r.db.WithContext(ctx).
		Model(policy).
		Clauses(clause.Returning{}).
		Select("*").
		Omit("id", "created_at").
		Updates(policy)

	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, ErrPolicyNotFound
	}

	return policy, nil
}

func (r *policyRepository) DeletePolicy(ctx context.Context, id string) error {
	result := r.db.WithContext(ctx).
		Where("id = ?", id).
		Delete(&Policy{})

	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrPolicyNotFound
	}

	return nil
}
