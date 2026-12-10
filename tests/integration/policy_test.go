package integration

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/policy"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
	"gorm.io/gorm"
)

// A UUID that is valid but never exists, so lookups return "not found" instead of a Postgres syntax error.
const missingID = "00000000-0000-0000-0000-000000000000"

// newPolicy returns a valid policy. Pass mutators to change just the fields a test cares about.
// A fresh struct is returned on every call because the repository writes the generated ID back into it.
func newPolicy(mutate ...func(*policy.Policy)) *policy.Policy {
	p := &policy.Policy{
		Name:                "pdf-parsing",
		Description:         "Parsing uploaded PDF files",
		GlobalLimit:         30,
		DefaultProductLimit: 15,
		DefaultTenantLimit:  3,
		PermitTTL:           120, // seconds
		AllowRenewal:        true,
		MaxPermitTTL:        600, // seconds
		WaitingEnabled:      true,
		MaxWaitDuration:     5000, // milliseconds
		MaxWaiters:          100,
	}
	for _, m := range mutate {
		m(p)
	}
	return p
}

func withName(name string) func(*policy.Policy) {
	return func(p *policy.Policy) { p.Name = name }
}

// requireAppError fails the test unless err is an AppError with the given status and code.
func requireAppError(t *testing.T, err error, status int, code string) {
	t.Helper()

	var appErr *apperror.AppError
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *apperror.AppError, got %T: %v", err, err)
	}
	if appErr.Status != status || appErr.Code != code {
		t.Fatalf("expected %d %s, got %d %s", status, code, appErr.Status, appErr.Code)
	}
}

// One Postgres container for the whole group (starting one is slow).
// Every subtest empties the table first, so subtests cannot affect each other and can run in any order.
func TestPolicyService(t *testing.T) {
	ctx := context.Background()
	db := setupPostgres(t)
	if err := db.AutoMigrate(&policy.Policy{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})

	svc := policy.NewPolicyService(policy.NewPolicyRepository(db))

	reset := func(t *testing.T) {
		t.Helper()
		if err := db.Exec("TRUNCATE TABLE policies").Error; err != nil {
			t.Fatalf("truncate: %v", err)
		}
	}

	// seed creates a policy through the service and fails the test if that doesn't work.
	seed := func(t *testing.T, mutate ...func(*policy.Policy)) *policy.Policy {
		t.Helper()
		created, err := svc.CreatePolicy(ctx, newPolicy(mutate...))
		if err != nil {
			t.Fatalf("seed policy: %v", err)
		}
		return created
	}

	t.Run("CreatePolicy", func(t *testing.T) {
		t.Run("creates a policy", func(t *testing.T) {
			reset(t)

			res, err := svc.CreatePolicy(ctx, newPolicy())
			if err != nil {
				t.Fatalf("create policy: %v", err)
			}
			if res.ID == "" {
				t.Fatal("expected the database to generate an ID")
			}

			var got policy.Policy
			if err := db.First(&got, "id = ?", res.ID).Error; err != nil {
				t.Fatalf("policy was not saved: %v", err)
			}
			if got.Name != "pdf-parsing" || got.GlobalLimit != 30 || !got.WaitingEnabled {
				t.Errorf("saved row does not match input: %+v", got)
			}
		})

		t.Run("rejects invalid policies", func(t *testing.T) {
			// Table-driven: one row per rule, the loop runs each as its own subtest.
			tests := []struct {
				name   string
				mutate func(*policy.Policy)
			}{
				{"global limit below 1", func(p *policy.Policy) { p.GlobalLimit = 0 }},
				{"product limit above global", func(p *policy.Policy) { p.DefaultProductLimit = 31 }},
				{"tenant limit above global", func(p *policy.Policy) { p.DefaultTenantLimit = 31 }},
				{"permit ttl below 1", func(p *policy.Policy) { p.PermitTTL = 0 }},
				{"max ttl below permit ttl", func(p *policy.Policy) { p.MaxPermitTTL = 60 }},
				{"negative max waiters", func(p *policy.Policy) { p.MaxWaiters = -1 }},
				{"waiting enabled without wait duration", func(p *policy.Policy) { p.MaxWaitDuration = 0 }},
				{"waiting enabled without waiters", func(p *policy.Policy) { p.MaxWaiters = 0 }},
			}

			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					reset(t)

					_, err := svc.CreatePolicy(ctx, newPolicy(tc.mutate))
					requireAppError(t, err, http.StatusBadRequest, apperror.CodeBadRequest)

					var count int64
					db.Model(&policy.Policy{}).Count(&count)
					if count != 0 {
						t.Errorf("invalid policy must not be saved, found %d rows", count)
					}
				})
			}
		})

		t.Run("allows waiting to be disabled with no wait settings", func(t *testing.T) {
			reset(t)

			_, err := svc.CreatePolicy(ctx, newPolicy(func(p *policy.Policy) {
				p.WaitingEnabled = false
				p.MaxWaitDuration = 0
				p.MaxWaiters = 0
			}))
			if err != nil {
				t.Fatalf("expected success, got %v", err)
			}
		})

		t.Run("returns conflict for a duplicate name", func(t *testing.T) {
			reset(t)
			seed(t)

			_, err := svc.CreatePolicy(ctx, newPolicy())

			requireAppError(t, err, http.StatusConflict, apperror.CodeConflict)
			// The mapped error still wraps the database's unique violation.
			if !apperror.IsPolicyNameConflict(err) {
				t.Errorf("expected a unique violation on idx_policy_name, got %v", err)
			}
		})

		t.Run("throws unique constraint on concurrent writes", func(t *testing.T) {
			reset(t)

			const workers = 20
			var (
				wg      sync.WaitGroup
				start   = make(chan struct{}) // closed to release every goroutine at the same moment
				results = make([]error, workers)
			)

			for i := range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start                                            // wait for the starting gun so the inserts really overlap
					_, results[i] = svc.CreatePolicy(ctx, newPolicy()) // same name on purpose
				}()
			}
			close(start)
			wg.Wait()

			// Assert from the test goroutine only (never t.Fatal inside a child goroutine).
			var succeeded, conflicts int
			for i, err := range results {
				switch {
				case err == nil:
					succeeded++
				case apperror.IsPolicyNameConflict(err):
					conflicts++
				default:
					t.Errorf("worker %d: unexpected error: %v", i, err)
				}
			}
			if succeeded != 1 {
				t.Errorf("expected exactly 1 successful insert, got %d", succeeded)
			}
			if conflicts != workers-1 {
				t.Errorf("expected %d conflicts, got %d", workers-1, conflicts)
			}

			var count int64
			if err := db.Model(&policy.Policy{}).Where("name = ?", "pdf-parsing").Count(&count).Error; err != nil {
				t.Fatalf("count: %v", err)
			}
			if count != 1 {
				t.Errorf("expected 1 row in db, got %d", count)
			}
		})
	})

	t.Run("GetPolicy", func(t *testing.T) {
		t.Run("returns the policy by id", func(t *testing.T) {
			reset(t)
			created := seed(t)

			got, err := svc.GetPolicy(ctx, created.ID)
			if err != nil {
				t.Fatalf("get policy: %v", err)
			}
			if got.ID != created.ID || got.Name != "pdf-parsing" {
				t.Errorf("got the wrong policy: %+v", got)
			}
		})

		t.Run("returns not found for an unknown id", func(t *testing.T) {
			reset(t)

			_, err := svc.GetPolicy(ctx, missingID)

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
			if !errors.Is(err, policy.ErrPolicyNotFound) {
				t.Errorf("expected the cause to be ErrPolicyNotFound, got %v", err)
			}
		})
	})

	t.Run("GetPolicyByName", func(t *testing.T) {
		t.Run("returns the policy by name", func(t *testing.T) {
			reset(t)
			seed(t, withName("pdf-parsing"))
			other := seed(t, withName("image-resize"))

			got, err := svc.GetPolicyByName(ctx, "image-resize")
			if err != nil {
				t.Fatalf("get by name: %v", err)
			}
			if got.ID != other.ID {
				t.Errorf("expected policy %s, got %s", other.ID, got.ID)
			}
		})

		t.Run("returns not found for an unknown name", func(t *testing.T) {
			reset(t)

			_, err := svc.GetPolicyByName(ctx, "does-not-exist")

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
		})
	})

	t.Run("ListPolicies", func(t *testing.T) {
		t.Run("returns an empty non-nil list when there are no policies", func(t *testing.T) {
			reset(t)

			got, err := svc.ListPolicies(ctx)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if got == nil || len(got) != 0 {
				t.Errorf("expected an empty non-nil slice, got %#v", got)
			}
		})

		t.Run("returns all policies ordered by name", func(t *testing.T) {
			reset(t)
			seed(t, withName("c-policy"))
			seed(t, withName("a-policy"))
			seed(t, withName("b-policy"))

			got, err := svc.ListPolicies(ctx)
			if err != nil {
				t.Fatalf("list: %v", err)
			}

			want := []string{"a-policy", "b-policy", "c-policy"}
			if len(got) != len(want) {
				t.Fatalf("expected %d policies, got %d", len(want), len(got))
			}
			for i, name := range want {
				if got[i].Name != name {
					t.Errorf("position %d: expected %s, got %s", i, name, got[i].Name)
				}
			}
		})
	})

	t.Run("UpdatePolicy", func(t *testing.T) {
		t.Run("replaces every field and keeps id and created_at", func(t *testing.T) {
			reset(t)
			created := seed(t)

			updated, err := svc.UpdatePolicy(ctx, created.ID, newPolicy(func(p *policy.Policy) {
				p.Name = "renamed"
				p.GlobalLimit = 50
				// Zero values must be written too, not skipped.
				p.AllowRenewal = false
				p.WaitingEnabled = false
				p.MaxWaitDuration = 0
				p.MaxWaiters = 0
			}))
			if err != nil {
				t.Fatalf("update: %v", err)
			}
			if updated.ID != created.ID {
				t.Errorf("id changed: %s -> %s", created.ID, updated.ID)
			}

			var got policy.Policy
			if err := db.First(&got, "id = ?", created.ID).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if got.Name != "renamed" || got.GlobalLimit != 50 {
				t.Errorf("fields were not updated: %+v", got)
			}
			if got.AllowRenewal || got.WaitingEnabled || got.MaxWaiters != 0 {
				t.Errorf("zero values were not written: %+v", got)
			}
			if !got.CreatedAt.Equal(created.CreatedAt) {
				t.Errorf("created_at changed: %v -> %v", created.CreatedAt, got.CreatedAt)
			}
		})

		t.Run("returns not found for an unknown id", func(t *testing.T) {
			reset(t)

			_, err := svc.UpdatePolicy(ctx, missingID, newPolicy())

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
		})

		t.Run("returns conflict when the name belongs to another policy", func(t *testing.T) {
			reset(t)
			seed(t, withName("taken"))
			second := seed(t, withName("free"))

			_, err := svc.UpdatePolicy(ctx, second.ID, newPolicy(withName("taken")))

			requireAppError(t, err, http.StatusConflict, apperror.CodeConflict)
		})

		t.Run("rejects invalid values and leaves the row unchanged", func(t *testing.T) {
			reset(t)
			created := seed(t)

			_, err := svc.UpdatePolicy(ctx, created.ID, newPolicy(func(p *policy.Policy) { p.GlobalLimit = 0 }))

			requireAppError(t, err, http.StatusBadRequest, apperror.CodeBadRequest)

			var got policy.Policy
			db.First(&got, "id = ?", created.ID)
			if got.GlobalLimit != 30 {
				t.Errorf("row must be unchanged, global limit is %d", got.GlobalLimit)
			}
		})
	})

	t.Run("DeletePolicy", func(t *testing.T) {
		t.Run("deletes the policy", func(t *testing.T) {
			reset(t)
			created := seed(t)

			if err := svc.DeletePolicy(ctx, created.ID); err != nil {
				t.Fatalf("delete: %v", err)
			}

			var got policy.Policy
			err := db.First(&got, "id = ?", created.ID).Error
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Errorf("expected the row to be gone, got err=%v", err)
			}
		})

		t.Run("returns not found for an unknown id", func(t *testing.T) {
			reset(t)

			err := svc.DeletePolicy(ctx, missingID)

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
		})

		t.Run("only deletes the requested policy", func(t *testing.T) {
			reset(t)
			target := seed(t, withName("target"))
			seed(t, withName("bystander"))

			if err := svc.DeletePolicy(ctx, target.ID); err != nil {
				t.Fatalf("delete: %v", err)
			}

			var count int64
			db.Model(&policy.Policy{}).Count(&count)
			if count != 1 {
				t.Errorf("expected 1 remaining policy, got %d", count)
			}
		})
	})
}
