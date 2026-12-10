package flow

import (
	"context"
	"fmt"

	"keyway/internal/connection"
	"keyway/internal/normalize"
)

// FinishResult hands the callback handler everything for the app redirect:
// the single-use code plus the values that must round-trip with it.
type FinishResult struct {
	// Code is the single-use redemption secret for /token.
	Code string

	// RedirectURI is the validated application callback from /authorize.
	RedirectURI string

	// AppState is the application's state parameter, returned verbatim.
	AppState string
}

// claimRequest wins the pending login for one callback. The claim is a
// single atomic delete-and-return gated on the connection in the callback
// URL, the protocol of the endpoint it arrived on, and the expiry window:
// exactly one of any number of concurrent or repeated callbacks walks away
// with the record, and every other one gets the same ErrNotFound a
// never-started login would produce. The protocol check runs before any
// adapter is touched, so a state value can never smuggle a record into the
// wrong flow's checks.
func (s *Service) claimRequest(ctx context.Context, connectionID, state string, protocol connection.ConnectionType) (AuthRequest, error) {
	req, err := s.store.ClaimAuthRequest(ctx, state, protocol, connectionID, s.now().Unix())
	if err != nil {
		return AuthRequest{}, fmt.Errorf("flow: finish login: %w", err)
	}
	return req, nil
}

// finishIdentity issues the code for one verified identity. The insert is
// gated on the connection still being active on the epoch the login
// started with, checked in the same statement as the insert, so a
// connection disabled, deleted, or re-enabled while the IdP exchange was
// in flight cannot have a code minted through its old logins. The pending
// login is already retired by the claim, so the same login can never mint
// a second code.
func (s *Service) finishIdentity(ctx context.Context, req AuthRequest, identity normalize.Identity) (FinishResult, error) {
	code, err := NewAuthCode(req.TenantID, identity, req.RedirectURI, s.now())
	if err != nil {
		return FinishResult{}, err
	}
	if err := s.store.IssueCodeForActiveConnection(ctx, code, req.ConnectionID, req.ConnectionEpoch); err != nil {
		return FinishResult{}, fmt.Errorf("flow: finish login: %w", err)
	}
	return FinishResult{Code: code.Code, RedirectURI: req.RedirectURI, AppState: req.AppState}, nil
}

// Redeem exchanges one single-use code for its verified Identity. The
// redirect URI must match the callback the login started with; a mismatch
// burns the code (it is already consumed) and rejects, fail-closed.
func (s *Service) Redeem(ctx context.Context, code, redirectURI string) (normalize.Identity, error) {
	if code == "" || redirectURI == "" {
		return normalize.Identity{}, fmt.Errorf("flow: redeem: code and redirect URI are required")
	}
	consumed, err := s.store.ConsumeCode(ctx, code, s.now().Unix())
	if err != nil {
		return normalize.Identity{}, fmt.Errorf("flow: redeem: %w", err)
	}
	if consumed.RedirectURI != redirectURI {
		return normalize.Identity{}, fmt.Errorf("flow: redeem: redirect URI mismatch")
	}
	return consumed.Identity, nil
}
