package policy

import (
	"context"
	"errors"
	"net/http"

	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

type PolicyService interface {
	ListPolicies(ctx context.Context) ([]*Policy, error)
	GetPolicy(ctx context.Context, id string) (*Policy, error)
	GetPolicyByName(ctx context.Context, name string) (*Policy, error)
	CreatePolicy(ctx context.Context, policy *Policy) (*Policy, error)
	UpdatePolicy(ctx context.Context, id string, policy *Policy) (*Policy, error)
	DeletePolicy(ctx context.Context, id string) error
}

type policyService struct {
	repo PolicyRepository
}

func NewPolicyService(repo PolicyRepository) PolicyService {
	return &policyService{
		repo: repo,
	}
}

func (s *policyService) ListPolicies(ctx context.Context) ([]*Policy, error) {
	return s.repo.GetAllPolicies(ctx)
}

func (s *policyService) GetPolicy(ctx context.Context, id string) (*Policy, error) {
	policy, err := s.repo.GetPolicyById(ctx, id)
	if err != nil {
		return nil, mapRepoError(err)
	}

	return policy, nil
}

/* The name is the resource the policy applies to */
func (s *policyService) GetPolicyByName(ctx context.Context, name string) (*Policy, error) {
	policy, err := s.repo.GetPolicyByName(ctx, name)
	if err != nil {
		return nil, mapRepoError(err)
	}

	return policy, nil
}

func (s *policyService) CreatePolicy(ctx context.Context, policy *Policy) (*Policy, error) {
	if err := validatePolicy(policy); err != nil {
		return nil, err
	}

	created, err := s.repo.CreatePolicy(ctx, policy)
	if err != nil {
		return nil, mapRepoError(err)
	}

	return created, nil
}

func (s *policyService) UpdatePolicy(ctx context.Context, id string, policy *Policy) (*Policy, error) {
	if err := validatePolicy(policy); err != nil {
		return nil, err
	}

	updated, err := s.repo.UpdatePolicy(ctx, id, policy)
	if err != nil {
		return nil, mapRepoError(err)
	}

	return updated, nil
}

func (s *policyService) DeletePolicy(ctx context.Context, id string) error {
	if err := s.repo.DeletePolicy(ctx, id); err != nil {
		return mapRepoError(err)
	}

	return nil
}

/* Expected repository errors become AppErrors; anything else is returned as is and ends up a 500 */
func mapRepoError(err error) error {
	switch {
	case errors.Is(err, ErrPolicyNotFound):
		return apperror.New(http.StatusNotFound, apperror.CodeNotFound, "Policy not found", err, true)
	case apperror.IsPolicyNameConflict(err):
		return apperror.New(http.StatusConflict, apperror.CodeConflict, "A policy with this name already exists", err, true)
	default:
		return err
	}
}

/* Rules that hold no matter who creates the policy (HTTP, seed script, ...) */
func validatePolicy(p *Policy) error {
	var msg string

	switch {
	case p.GlobalLimit < 1 || p.DefaultProductLimit < 1 || p.DefaultTenantLimit < 1:
		msg = "Limits must be at least 1"
	case p.DefaultProductLimit > p.GlobalLimit || p.DefaultTenantLimit > p.GlobalLimit:
		msg = "Default product and tenant limits cannot exceed the global limit"
	case p.PermitTTL < 1 || p.MaxPermitTTL < p.PermitTTL:
		msg = "Permit TTL must be at least 1 and not exceed the max permit TTL"
	case p.MaxWaitDuration < 0 || p.MaxWaiters < 0:
		msg = "Wait settings cannot be negative"
	case p.WaitingEnabled && (p.MaxWaitDuration == 0 || p.MaxWaiters == 0):
		msg = "Max wait duration and max waiters are required when waiting is enabled"
	default:
		return nil
	}

	return apperror.New(http.StatusBadRequest, apperror.CodeBadRequest, msg, nil, true)
}
