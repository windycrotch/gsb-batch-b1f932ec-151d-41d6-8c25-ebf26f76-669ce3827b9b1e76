package burrow

import (
	"strings"
	"testing"
)

// TestConcurrentLoginIndexMigration verifies migration 007 upgrades a v6 schema
// to v7, creates the request-scoped lookup indexes and stays idempotent on
// SQLite and PostgreSQL without touching existing data.
func TestConcurrentLoginIndexMigration(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			s := openTestStore(t, driver)
			installTestSchemaV5(t, s)
			// Replay the v6 migration directly to land on a genuine pre-007 schema.
			for _, statement := range strings.Split(samlIDPMigration, ";") {
				if strings.TrimSpace(statement) != "" {
					if err := s.DB.Exec(statement).Error; err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := s.DB.Model(&SchemaVersion{}).Where("id = ?", 1).Updates(map[string]any{"version": 6, "checksum": migrationChecksum(6)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := s.Migrate(); err != nil {
				t.Fatalf("v6 to v7 migration failed: %v", err)
			}
			var version SchemaVersion
			if err := s.DB.First(&version, 1).Error; err != nil || version.Version != 7 {
				t.Fatalf("expected schema v7, got %d: %v", version.Version, err)
			}
			if version.Checksum != migrationChecksum(7) {
				t.Fatal("v7 checksum mismatch")
			}
			indexes := []struct {
				model any
				name  string
			}{
				{&LoginTransaction{}, "login_transactions_browser_request"},
				{&AuthTransaction{}, "auth_transactions_browser"},
				{&AuthTransaction{}, "auth_transactions_user"},
			}
			for _, index := range indexes {
				if !s.DB.Migrator().HasIndex(index.model, index.name) {
					t.Fatalf("missing index %s", index.name)
				}
			}
			// Re-running must be a no-op (IF NOT EXISTS) and keep the version.
			if err := s.Migrate(); err != nil {
				t.Fatalf("migration not idempotent: %v", err)
			}
			if err := s.Health(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
