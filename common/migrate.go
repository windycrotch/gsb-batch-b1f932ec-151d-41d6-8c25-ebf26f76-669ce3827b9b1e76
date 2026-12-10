package common

import (
	"fmt"

	"gorm.io/gorm"
)

// MigrateSubmissionSchema ensures the tables and columns required by the
// beatmap submission flow exist. It is additive and idempotent: an existing
// database (for example one provisioned by the deployment compose stack) is
// left intact and only missing objects/columns are added.
func MigrateSubmissionSchema(db *gorm.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id serial PRIMARY KEY,
			name varchar(32) NOT NULL,
			email varchar(255) NOT NULL,
			password varchar(60) NOT NULL,
			country varchar(2) NOT NULL DEFAULT 'XX',
			created_at timestamptz NOT NULL DEFAULT now(),
			latest_activity timestamptz NOT NULL DEFAULT now(),
			restricted boolean NOT NULL DEFAULT false,
			activated boolean NOT NULL DEFAULT false
		)`,
		`CREATE TABLE IF NOT EXISTS stats (
			user_id integer PRIMARY KEY,
			rank integer NOT NULL DEFAULT 0,
			total_score bigint NOT NULL DEFAULT 0,
			ranked_score bigint NOT NULL DEFAULT 0,
			playcount integer NOT NULL DEFAULT 0,
			playtime integer NOT NULL DEFAULT 0,
			accuracy double precision NOT NULL DEFAULT 0,
			max_combo integer NOT NULL DEFAULT 0,
			total_hits bigint NOT NULL DEFAULT 0,
			xh_count integer NOT NULL DEFAULT 0,
			x_count integer NOT NULL DEFAULT 0,
			sh_count integer NOT NULL DEFAULT 0,
			s_count integer NOT NULL DEFAULT 0,
			a_count integer NOT NULL DEFAULT 0,
			b_count integer NOT NULL DEFAULT 0,
			c_count integer NOT NULL DEFAULT 0,
			d_count integer NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS beatmapsets (
			id serial PRIMARY KEY,
			title varchar(255) NOT NULL DEFAULT '',
			artist varchar(255) NOT NULL DEFAULT '',
			source varchar(255) NOT NULL DEFAULT '',
			tags text[] NOT NULL DEFAULT '{}',
			creator_id integer NOT NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			last_updated timestamptz NOT NULL DEFAULT now(),
			approved_at timestamptz NULL,
			approved_by integer NULL,
			status integer NOT NULL DEFAULT 1,
			description text NOT NULL DEFAULT '',
			has_video boolean NOT NULL DEFAULT false,
			availability_status integer NOT NULL DEFAULT 0,
			availability_info text NOT NULL DEFAULT '',
			topic_id integer NULL,
			revision bigint NOT NULL DEFAULT 0,
			package_checksum varchar(64) NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS beatmaps (
			id serial PRIMARY KEY,
			set_id integer NOT NULL,
			checksum varchar(32) NOT NULL DEFAULT '',
			version varchar(255) NOT NULL DEFAULT '',
			filename varchar(512) NOT NULL DEFAULT '',
			creator_id integer NOT NULL DEFAULT 0,
			created_at timestamptz NOT NULL DEFAULT now(),
			last_updated timestamptz NOT NULL DEFAULT now(),
			status integer NOT NULL DEFAULT 0,
			total_length integer NOT NULL DEFAULT 0,
			drain_length integer NOT NULL DEFAULT 0,
			total_circles integer NOT NULL DEFAULT 0,
			total_sliders integer NOT NULL DEFAULT 0,
			total_spinners integer NOT NULL DEFAULT 0,
			total_holds integer NOT NULL DEFAULT 0,
			max_combo integer NOT NULL DEFAULT 0,
			median_bpm double precision NOT NULL DEFAULT 0,
			highest_bpm double precision NOT NULL DEFAULT 0,
			lowest_bpm double precision NOT NULL DEFAULT 0,
			cs double precision NOT NULL DEFAULT 0,
			hp double precision NOT NULL DEFAULT 0,
			od double precision NOT NULL DEFAULT 0,
			ar double precision NOT NULL DEFAULT 0,
			sr double precision NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS forums (
			id serial PRIMARY KEY,
			parent_id integer NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			name varchar(32) NOT NULL,
			description varchar(255) NOT NULL DEFAULT '',
			hidden boolean NOT NULL DEFAULT false
		)`,
		`CREATE TABLE IF NOT EXISTS forum_topics (
			id serial PRIMARY KEY,
			forum_id integer NOT NULL,
			creator_id integer NOT NULL,
			title varchar(255) NOT NULL,
			status_text varchar(255) NULL,
			created_at timestamptz NOT NULL DEFAULT now(),
			last_post_at timestamptz NOT NULL DEFAULT now(),
			locked_at timestamptz NULL,
			views integer NOT NULL DEFAULT 0,
			announcement boolean NOT NULL DEFAULT false,
			hidden boolean NOT NULL DEFAULT false,
			pinned boolean NOT NULL DEFAULT false
		)`,
		`CREATE TABLE IF NOT EXISTS forum_posts (
			id serial PRIMARY KEY,
			topic_id integer NOT NULL,
			forum_id integer NOT NULL,
			user_id integer NOT NULL,
			content text NOT NULL DEFAULT '',
			created_at timestamptz NOT NULL DEFAULT now(),
			edit_time timestamptz NOT NULL DEFAULT now(),
			edit_count integer NOT NULL DEFAULT 0,
			edit_locked boolean NOT NULL DEFAULT false,
			hidden boolean NOT NULL DEFAULT false,
			deleted boolean NOT NULL DEFAULT false
		)`,
		`CREATE INDEX IF NOT EXISTS idx_beatmapsets_creator_status ON beatmapsets (creator_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_beatmapsets_topic ON beatmapsets (topic_id)`,
		`CREATE INDEX IF NOT EXISTS idx_beatmaps_set ON beatmaps (set_id)`,
		`CREATE INDEX IF NOT EXISTS idx_forum_topics_forum ON forum_topics (forum_id)`,
		`CREATE INDEX IF NOT EXISTS idx_forum_posts_topic ON forum_posts (topic_id, id)`,
		// Fencing columns added by the convergence layer to older schemas.
		`ALTER TABLE beatmapsets ADD COLUMN IF NOT EXISTS revision bigint NOT NULL DEFAULT 0`,
		`ALTER TABLE beatmapsets ADD COLUMN IF NOT EXISTS package_checksum varchar(64) NOT NULL DEFAULT ''`,
	}

	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("migration statement failed: %w\nSQL: %s", err, stmt)
		}
	}

	// At most one still-draft (NotSubmitted, status=1) beatmapset per creator.
	// This is the database-level backstop for concurrent genid applications;
	// the request layer serializes same-author applications in-process. The
	// index is best-effort: pre-existing duplicate drafts make creation fail,
	// but that must not prevent the server from starting.
	if err := db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_beatmapsets_active_draft
		 ON beatmapsets (creator_id) WHERE status = 1`,
	).Error; err != nil {
		CreateLogger("migration", WARNING).Warningf(
			"could not create active-draft unique index (pre-existing duplicates?): %s",
			err,
		)
	}

	return nil
}
