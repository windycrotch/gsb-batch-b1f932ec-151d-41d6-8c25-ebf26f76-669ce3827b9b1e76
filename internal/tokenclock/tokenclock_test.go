package tokenclock_test

import (
	"testing"
	"time"

	"github.com/sgaunet/jwt-cli/internal/tokenclock"
)

// TestExpired pins the exp bound: exp is exclusive, so a token whose exp equals
// now is already expired.
func TestExpired(t *testing.T) {
	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		exp       time.Time
		tolerance time.Duration
		want      bool
	}{
		{"exp equal to now is expired", now, 0, true},
		{"exp one nanosecond ahead is not expired", now.Add(time.Nanosecond), 0, false},
		{"exp one second past is expired", now.Add(-time.Second), 0, true},
		{"exp plus tolerance equal to now is expired", now.Add(-time.Minute), time.Minute, true},
		{"exp inside tolerance is not expired", now.Add(-time.Minute), 2 * time.Minute, false},
		{"exp outside tolerance is expired", now.Add(-10 * time.Minute), time.Minute, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tokenclock.Expired(now, tt.exp, tt.tolerance); got != tt.want {
				t.Errorf("Expired(now, %v, %v) = %v, want %v", tt.exp, tt.tolerance, got, tt.want)
			}
		})
	}
}

// TestNotYetValid pins the nbf bound: nbf is inclusive, so a token whose nbf
// equals now is already valid.
func TestNotYetValid(t *testing.T) {
	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		nbf       time.Time
		tolerance time.Duration
		want      bool
	}{
		{"nbf equal to now is valid", now, 0, false},
		{"nbf one nanosecond ahead is not yet valid", now.Add(time.Nanosecond), 0, true},
		{"nbf in the past is valid", now.Add(-time.Hour), 0, false},
		{"nbf inside tolerance is valid", now.Add(time.Minute), 2 * time.Minute, false},
		{"nbf outside tolerance is not yet valid", now.Add(10 * time.Minute), time.Minute, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tokenclock.NotYetValid(now, tt.nbf, tt.tolerance); got != tt.want {
				t.Errorf("NotYetValid(now, %v, %v) = %v, want %v", tt.nbf, tt.tolerance, got, tt.want)
			}
		})
	}
}

// TestIssuedInFuture pins the iat rule, which shares NotYetValid's shape.
func TestIssuedInFuture(t *testing.T) {
	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		iat       time.Time
		tolerance time.Duration
		want      bool
	}{
		{"iat equal to now is fine", now, 0, false},
		{"iat in the past is fine", now.Add(-time.Hour), 0, false},
		{"iat in the future is rejected", now.Add(time.Minute), 0, true},
		{"iat inside tolerance is accepted", now.Add(time.Minute), 2 * time.Minute, false},
		{"iat outside tolerance is rejected", now.Add(10 * time.Minute), time.Minute, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tokenclock.IssuedInFuture(now, tt.iat, tt.tolerance); got != tt.want {
				t.Errorf("IssuedInFuture(now, %v, %v) = %v, want %v", tt.iat, tt.tolerance, got, tt.want)
			}
		})
	}
}
