package utils

import (
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/kossiitkgp/kwoc-backend/v2/models"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Initial database model migration
func MigrateModels(db *gorm.DB) error {
	student_mig_err := db.AutoMigrate(&models.Student{})
	if student_mig_err != nil {
		log.Err(student_mig_err).Msg("Students table automigrate error.")
		return student_mig_err
	}

	mentor_mig_err := db.AutoMigrate(&models.Mentor{})
	if mentor_mig_err != nil {
		log.Err(mentor_mig_err).Msg("Mentors table automigrate error.")
		return mentor_mig_err
	}

	project_mig_err := db.AutoMigrate(&models.Project{})
	if project_mig_err != nil {
		log.Err(project_mig_err).Msg("Projects table automigrate error.")
		return project_mig_err
	}

	if err := migrateProjectConstraints(db); err != nil {
		log.Err(err).Msg("Projects table constraint migration error.")
		return err
	}

	stats_mig_err := db.AutoMigrate(&models.Stats{})
	if stats_mig_err != nil {
		log.Err(stats_mig_err).Msg("Stats table automigrate error.")
		return stats_mig_err
	}

	return nil
}

// migrateProjectConstraints makes the project review state chain convergent:
//
//   - Every live (non soft-deleted) project has an explicit review state.
//   - At most one live project exists per repo_link. Pre-existing duplicates
//     are collapsed to the oldest surviving row before the unique index is
//     created so the migration never fails on legacy data.
//   - A partial unique index enforces the repo_link invariant at the database
//     level, so concurrent registrations can never create duplicate rows.
func migrateProjectConstraints(db *gorm.DB) error {
	// Backfill review states for rows created before the state column existed.
	if err := db.Exec(`
		UPDATE projects
		SET state = CASE WHEN project_status = true THEN 'APPROVED' ELSE 'PENDING' END
		WHERE state IS NULL OR state = ''
	`).Error; err != nil {
		return fmt.Errorf("backfilling project state: %w", err)
	}

	// Collapse duplicate live rows sharing the same repo_link, keeping the
	// earliest one (the record the first registration response referred to).
	if err := db.Exec(`
		DELETE FROM projects
		WHERE deleted_at IS NULL
		  AND id NOT IN (
			SELECT MIN(id) FROM projects
			WHERE deleted_at IS NULL
			GROUP BY repo_link
		  )
	`).Error; err != nil {
		return fmt.Errorf("deduplicating projects by repo_link: %w", err)
	}

	// Partial unique index: only live rows participate, so soft-deleted rows
	// never block re-registration of the same repository link.
	if err := db.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_repo_link_unique
		ON projects (repo_link)
		WHERE deleted_at IS NULL
	`).Error; err != nil {
		return fmt.Errorf("creating unique index on projects.repo_link: %w", err)
	}

	// Cover the public-list / unapproved-list filters.
	if err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_projects_project_status
		ON projects (project_status)
		WHERE deleted_at IS NULL
	`).Error; err != nil {
		return fmt.Errorf("creating index on projects.project_status: %w", err)
	}

	if err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_projects_state
		ON projects (state)
		WHERE deleted_at IS NULL
	`).Error; err != nil {
		return fmt.Errorf("creating index on projects.state: %w", err)
	}

	return nil
}

func GetDB() (db *gorm.DB, err error) {
	var dialector gorm.Dialector

	DB_USERNAME := os.Getenv("DATABASE_USERNAME")
	DB_PASSWORD := os.Getenv("DATABASE_PASSWORD")
	DB_NAME := os.Getenv("DATABASE_NAME")
	DB_HOST := os.Getenv("DATABASE_HOST")
	DB_PORT := os.Getenv("DATABASE_PORT")

	dsn := fmt.Sprintf(
		"host=%s user=%s password=%s dbname=%s port=%s sslmode=disable",
		DB_HOST,
		DB_USERNAME,
		DB_PASSWORD,
		DB_NAME,
		DB_PORT,
	)

	dialector = postgres.Open(dsn)

	// Disable prepared statements if using Supabase
	db, err = gorm.Open(dialector, &gorm.Config{
		PrepareStmt: false,
	})

	if err != nil {
		log.Err(err).Msg("Database open error.")

		return nil, err
	}

	// Size the connection pool for the concurrency target. Keeping the idle
	// pool as large as the open pool (and keeping idle connections alive) means
	// a burst of 50 concurrent requests reuses warm connections instead of
	// repeatedly re-dialing, which matters most when the database is reached
	// over a network hop. ConnMaxIdleTime bounds how long a warm connection is
	// retained so the pool does not hold stale connections indefinitely.
	sqlDB, poolErr := db.DB()
	if poolErr != nil {
		log.Err(poolErr).Msg("Database connection pool setup error.")
		return nil, poolErr
	}
	sqlDB.SetMaxOpenConns(50)
	sqlDB.SetMaxIdleConns(50)
	sqlDB.SetConnMaxIdleTime(30 * time.Minute)
	sqlDB.SetConnMaxLifetime(time.Hour)

	return db, nil
}
