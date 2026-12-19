package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"tresor/internal/config"

	_ "modernc.org/sqlite"
)

// Store wraps the SQLite database connection and provides access to rules and downstreams.
type Store struct {
	db *sql.DB

	// regexAliasCache caches the list of active regex aliases for fast lookup.
	// Invalidated on any alias mutation (CreateAlias, UpdateAlias, DeleteAlias,
	// DeleteGroup, ReorderGroups, upsertAliases).
	regexAliasCache struct {
		sync.RWMutex
		entries []cachedRegexAlias
	}
}

// cachedRegexAlias holds a single cached active regex alias.
type cachedRegexAlias struct {
	ID              string
	InputModelID    string
	DownstreamID    string
	OutputModelID   string
	IsRegex         bool
	GroupOrder      int
	CreatedAt       time.Time
	CompiledPattern *regexp.Regexp
	// AnnouncedNames are concrete model IDs announced by this regex group.
	// These are surfaced in /v1/models listings and resolved as exact matches
	// at request time (routing to the group's currently active option).
	AnnouncedNames []string
}

// Open opens (or creates) the SQLite database and runs migrations.
func Open(dbPath string) (*Store, error) {
	// Ensure parent directory exists so SQLite can create the file
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// DB returns the underlying *sql.DB for use in other store sub-packages.
func (s *Store) DB() *sql.DB {
	return s.db
}

// invalidateRegexCache clears the regex alias cache.
// Call this after any alias mutation (Create, Update, Delete, Reorder, Upsert).
func (s *Store) invalidateRegexCache() {
	s.regexAliasCache.Lock()
	s.regexAliasCache.entries = nil
	s.regexAliasCache.Unlock()
}

// populateRegexCache loads active regex aliases from the database into the cache.
// Returns the populated cache entries.
func (s *Store) populateRegexCache() ([]cachedRegexAlias, error) {
	rows, err := s.db.Query(
		`SELECT a.id, a.input_model_id, a.downstream_id, a.output_model_id, a.is_active, a.is_regex, a.group_order, a.created_at, a.announced_names
		 FROM aliases a
		 WHERE a.is_active = 1
		   AND (a.is_regex = 1
		     OR EXISTS (
		       SELECT 1 FROM aliases a2
		       WHERE a2.input_model_id = a.input_model_id
		         AND a2.is_regex = 1
		     ))
		 ORDER BY a.group_order, a.rowid`)
	if err != nil {
		return nil, fmt.Errorf("query regex aliases: %w", err)
	}
	defer rows.Close()

	var entries []cachedRegexAlias
	for rows.Next() {
		var id, inputModelID, downstreamID, outputModelID, announcedJSON string
		var active, isRegex, groupOrder int
		var createdAt time.Time
		if err := rows.Scan(&id, &inputModelID, &downstreamID, &outputModelID, &active, &isRegex, &groupOrder, &createdAt, &announcedJSON); err != nil {
			return nil, err
		}
		re, err := compileRegex(inputModelID)
		if err != nil {
			// Skip aliases with invalid regex patterns
			continue
		}
		announcedNames := []string{}
		if announcedJSON != "" && announcedJSON != "[]" {
			if err := json.Unmarshal([]byte(announcedJSON), &announcedNames); err != nil {
				// Skip aliases with invalid announced_names JSON
				continue
			}
		}
		entries = append(entries, cachedRegexAlias{
			ID:              id,
			InputModelID:    inputModelID,
			DownstreamID:    downstreamID,
			OutputModelID:   outputModelID,
			IsRegex:         isRegex == 1,
			GroupOrder:      groupOrder,
			CreatedAt:       createdAt,
			CompiledPattern: re,
			AnnouncedNames:  announcedNames,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	s.regexAliasCache.Lock()
	s.regexAliasCache.entries = entries
	s.regexAliasCache.Unlock()
	return entries, nil
}

// findActiveAliasRegexCached looks for a regex-matching active alias from the cache.
// Returns nil if no match is found. Populates the cache on first use.
func (s *Store) findActiveAliasRegexCached(model string) (*Alias, error) {
	s.regexAliasCache.RLock()
	entries := s.regexAliasCache.entries
	s.regexAliasCache.RUnlock()

	// Populate cache if empty
	if entries == nil {
		var err error
		entries, err = s.populateRegexCache()
		if err != nil {
			return nil, err
		}
	}

	for _, e := range entries {
		if e.CompiledPattern.MatchString(model) {
			return &Alias{
				ID:             e.ID,
				InputModelID:   e.InputModelID,
				DownstreamID:   e.DownstreamID,
				OutputModelID:  e.OutputModelID,
				IsActive:       true,
				IsRegex:        e.IsRegex,
				GroupOrder:     e.GroupOrder,
				CreatedAt:      e.CreatedAt,
				AnnouncedNames: e.AnnouncedNames,
			}, nil
		}
	}
	return nil, nil
}

func (s *Store) migrate() error {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS downstreams (
			id         TEXT PRIMARY KEY,
			name       TEXT NOT NULL,
			base_url   TEXT NOT NULL,
			api_key    TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS rules (
			id                TEXT PRIMARY KEY,
			name              TEXT NOT NULL,
			pattern_path      TEXT NOT NULL,
			pattern_model     TEXT,
			active_downstream TEXT REFERENCES downstreams(id),
			pipeline_config   TEXT NOT NULL DEFAULT '[]',
			is_enabled        INTEGER DEFAULT 1,
			created_at        DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rules_enabled ON rules(is_enabled)`,
		`CREATE TABLE IF NOT EXISTS aliases (
			id              TEXT PRIMARY KEY,
			input_model_id  TEXT NOT NULL,
			downstream_id   TEXT NOT NULL REFERENCES downstreams(id),
			output_model_id TEXT NOT NULL,
			is_active       INTEGER DEFAULT 0,
			created_at      DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_aliases_input ON aliases(input_model_id)`,
		// downstream_profiles records how a downstream was created when it came
		// from a provider profile: which profile, at which version, and the exact
		// field values the profile last applied. The applied snapshot is what makes
		// a later update non-destructive: a field the user has since edited no
		// longer matches it and is left alone.
		// Kept in its own table rather than columns on downstreams so provider
		// provenance never leaks into the downstream JSON or its queries.
		`CREATE TABLE IF NOT EXISTS downstream_profiles (
			downstream_id TEXT PRIMARY KEY REFERENCES downstreams(id),
			profile_id    TEXT NOT NULL,
			version       INTEGER NOT NULL,
			source        TEXT NOT NULL,
			applied       TEXT NOT NULL DEFAULT '{}',
			updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		// output_model_ids table: tracks known model names per downstream
		`CREATE TABLE IF NOT EXISTS output_model_ids (
			downstream_id TEXT NOT NULL REFERENCES downstreams(id),
			model_id      TEXT NOT NULL,
			PRIMARY KEY (downstream_id, model_id)
		)`,
		// Settings table: stores persistent key-value pairs (legacy; only the
		// pre-multi-session `session_token` row may exist from older daemons)
		`CREATE TABLE IF NOT EXISTS settings (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		// Sessions table: persistent admin session tokens. One row per active
		// browser/device login, so multiple sessions can coexist across restarts.
		`CREATE TABLE IF NOT EXISTS sessions (
			token      TEXT PRIMARY KEY,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		// usage_stats table: per-request token usage aggregated by hourly bucket.
		// One row per (hour, downstream_id, model). Populated by the engine
		// only when payload capture is enabled (capture_payloads: true),
		// matching the existing behavior of the in-memory RequestLogEntry.
		`CREATE TABLE IF NOT EXISTS usage_stats (
			bucket           TEXT    NOT NULL,
			downstream_id    TEXT    NOT NULL,
			model            TEXT    NOT NULL,
			input_tokens     INTEGER NOT NULL DEFAULT 0,
			output_tokens    INTEGER NOT NULL DEFAULT 0,
			cache_creation   INTEGER NOT NULL DEFAULT 0,
			cache_read       INTEGER NOT NULL DEFAULT 0,
			request_count    INTEGER NOT NULL DEFAULT 0,
			cache_hit_count  INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (bucket, downstream_id, model)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_bucket ON usage_stats(bucket)`,
		// oauth_tokens table: one row per OAuth-connected downstream.
		// Secrets live in SQLite only — never written to the YAML config.
		`CREATE TABLE IF NOT EXISTS oauth_tokens (
			downstream_id TEXT PRIMARY KEY REFERENCES downstreams(id),
			provider      TEXT NOT NULL,
			flow          TEXT NOT NULL,
			access_token  TEXT NOT NULL,
			refresh_token TEXT,
			token_type    TEXT DEFAULT 'Bearer',
			expires_at    INTEGER DEFAULT 0,
			extra         TEXT DEFAULT '{}',
			needs_login   INTEGER DEFAULT 0,
			updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_model  ON usage_stats(model)`,
		// ip_usage_stats table: per-client-IP token usage aggregated by hourly
		// bucket. One row per (hour, client_ip). Populated by the engine only
		// when payload capture is enabled (capture_payloads: true), mirroring
		// usage_stats. Feeds the Dashboard's "Top IPs by Tokens" section.
		`CREATE TABLE IF NOT EXISTS ip_usage_stats (
			bucket           TEXT    NOT NULL,
			client_ip        TEXT    NOT NULL,
			input_tokens     INTEGER NOT NULL DEFAULT 0,
			output_tokens    INTEGER NOT NULL DEFAULT 0,
			cache_creation   INTEGER NOT NULL DEFAULT 0,
			cache_read       INTEGER NOT NULL DEFAULT 0,
			request_count    INTEGER NOT NULL DEFAULT 0,
			cache_hit_count  INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (bucket, client_ip)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ip_usage_bucket ON ip_usage_stats(bucket)`,
		`CREATE TABLE IF NOT EXISTS managed_inferences (
			execution_id TEXT NOT NULL, epoch INTEGER NOT NULL, inference_id TEXT NOT NULL,
			payload_hash BLOB NOT NULL, status TEXT NOT NULL, codec TEXT NOT NULL,
			route_json TEXT NOT NULL, snapshot_json TEXT NOT NULL DEFAULT '{}',
			response_revision INTEGER NOT NULL DEFAULT 0, response BLOB,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY(execution_id, epoch, inference_id)
		)`,
		`CREATE TABLE IF NOT EXISTS managed_segments (
			execution_id TEXT NOT NULL, epoch INTEGER NOT NULL, inference_id TEXT NOT NULL,
			segment_order INTEGER NOT NULL, anchor_hash BLOB NOT NULL, full_json BLOB NOT NULL,
			visible_json BLOB NOT NULL, provenance TEXT NOT NULL, pending_client_ids TEXT NOT NULL DEFAULT '[]',
			PRIMARY KEY(execution_id, epoch, inference_id, segment_order),
			FOREIGN KEY(execution_id, epoch, inference_id) REFERENCES managed_inferences(execution_id, epoch, inference_id)
		)`,
		`CREATE TABLE IF NOT EXISTS managed_client_results (
 execution_id TEXT NOT NULL, epoch INTEGER NOT NULL, call_id TEXT NOT NULL, result BLOB NOT NULL,
 PRIMARY KEY(execution_id,epoch,call_id)
 )`,
		`CREATE TABLE IF NOT EXISTS managed_tool_calls (
			execution_id TEXT NOT NULL, epoch INTEGER NOT NULL, inference_id TEXT NOT NULL,
			generation INTEGER NOT NULL, call_id TEXT NOT NULL, argument_hash BLOB NOT NULL,
			operation_id TEXT NOT NULL UNIQUE, status TEXT NOT NULL,
			result BLOB, error TEXT, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY(execution_id, epoch, inference_id, generation, call_id)
		)`,
	}

	for _, q := range queries {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("migrate query %q: %w", q[:40], err)
		}
	}

	// Add decode usage counters to existing databases. Legacy rows default to zero.
	for _, column := range []string{"decode_tokens", "decode_duration_ns", "decode_request_count"} {
		if !s.columnExists("usage_stats", column) {
			if _, err := s.db.Exec(`ALTER TABLE usage_stats ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return fmt.Errorf("migrate add usage_stats.%s: %w", column, err)
			}
		}
	}

	// One-time upgrade-in-place cleanup: drop the legacy single-session row.
	// The new sessions table is the source of truth from now on.
	if _, err := s.db.Exec("DELETE FROM settings WHERE key = 'session_token'"); err != nil {
		return fmt.Errorf("migrate delete legacy session_token: %w", err)
	}

	// Remove legacy user pipeline settings during every startup.
	if err := s.migrateRulePipelines(); err != nil {
		return fmt.Errorf("migrate rule pipelines: %w", err)
	}

	// Remove UNIQUE constraint from rules.name (allows duplicate rule names)
	if s.hasUniqueIndex("rules", "name") {
		if err := s.migrateRemoveRulesUnique(); err != nil {
			return fmt.Errorf("migrate remove rules UNIQUE: %w", err)
		}
	}

	// Add api_format column only if it doesn't already exist (legacy migration)
	if !s.columnExists("downstreams", "api_format") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN api_format TEXT DEFAULT ''`); err != nil {
			return fmt.Errorf("migrate add api_format: %w", err)
		}
	}

	// Add api_formats column only if it doesn't already exist
	if !s.columnExists("downstreams", "api_formats") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN api_formats TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add api_formats: %w", err)
		}
		// Migrate existing api_format values to api_formats JSON array
		rows, err := s.db.Query(`SELECT id, api_format FROM downstreams WHERE api_format != ''`)
		if err != nil {
			return fmt.Errorf("query api_format for migration: %w", err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			rows.Close()
			return fmt.Errorf("begin migration tx: %w", err)
		}
		stmt, err := tx.Prepare(`UPDATE downstreams SET api_formats = ? WHERE id = ?`)
		if err != nil {
			tx.Rollback()
			rows.Close()
			return fmt.Errorf("prepare migration stmt: %w", err)
		}
		defer stmt.Close()
		for rows.Next() {
			var id, format string
			if err := rows.Scan(&id, &format); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("scan migration row: %w", err)
			}
			jsonBytes, err := json.Marshal([]string{format})
			if err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("marshal format for migration: %w", err)
			}
			if _, err := stmt.Exec(string(jsonBytes), id); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("update api_formats for %s: %w", id, err)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration row iteration: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration: %w", err)
		}
	}

	// Drop legacy api_format column if it exists and api_formats is now present
	if s.columnExists("downstreams", "api_format") && s.columnExists("downstreams", "api_formats") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams DROP COLUMN api_format`); err != nil {
			return fmt.Errorf("migrate drop api_format: %w", err)
		}
	}

	// Drop downstream_profiles.digest. It held a hash of the provider profile a
	// downstream came from, was never read back, and gated nothing: an update
	// decides what it may overwrite from the applied snapshot, never from a digest.
	// One-way, so a database from an older daemon keeps working, while an older
	// binary opening the result fails loudly instead of reading a missing column.
	if s.columnExists("downstream_profiles", "digest") {
		if _, err := s.db.Exec(`ALTER TABLE downstream_profiles DROP COLUMN digest`); err != nil {
			return fmt.Errorf("migrate drop downstream_profiles.digest: %w", err)
		}
	}

	// Add format_urls column (per-API-format base URL overrides). Default '{}'
	// means every existing row falls back to BaseURL for all formats.
	if !s.columnExists("downstreams", "format_urls") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN format_urls TEXT DEFAULT '{}'`); err != nil {
			return fmt.Errorf("migrate add format_urls: %w", err)
		}
	}

	// Add format_paths column (per-API-format request path overrides). Default
	// '{}' means the engine appends the client's path for every format.
	if !s.columnExists("downstreams", "format_paths") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN format_paths TEXT DEFAULT '{}'`); err != nil {
			return fmt.Errorf("migrate add format_paths: %w", err)
		}
	}

	// Add is_enabled column (ON/OFF toggle). OFF makes the downstream and its
	// models unavailable "as if deleted". Default 1 so existing rows stay enabled.
	if !s.columnExists("downstreams", "is_enabled") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN is_enabled INTEGER DEFAULT 1`); err != nil {
			return fmt.Errorf("migrate add is_enabled: %w", err)
		}
	}

	// Add the icon column: the CDN slug a provider profile declared. Empty for a
	// downstream that was not installed from a profile, which falls back to
	// resolving an icon from the name.
	if !s.columnExists("downstreams", "icon") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN icon TEXT DEFAULT ''`); err != nil {
			return fmt.Errorf("migrate add icon: %w", err)
		}
	}

	// Add the console column: the provider's account-management URL from the
	// profile it was installed from. Empty for a hand-made downstream, which
	// then shows no Console link at all.
	if !s.columnExists("downstreams", "console") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN console TEXT DEFAULT ''`); err != nil {
			return fmt.Errorf("migrate add console: %w", err)
		}
	}

	// Add plugins column (downstream-scoped transformers). Default '[]' means
	// the downstream contributes no transforms of its own, so existing rows and
	// rule-based pipelines behave exactly as before this column existed.
	if !s.columnExists("downstreams", "plugins") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN plugins TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add plugins: %w", err)
		}
	}

	// Add OAuth auth-method columns. auth_method is "api_key" (default) or
	// "oauth"; oauth_provider names an entry in the YAML oauth_providers list.
	// Runtime-only: never round-tripped through the YAML config.
	if !s.columnExists("downstreams", "auth_method") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN auth_method TEXT DEFAULT 'api_key'`); err != nil {
			return fmt.Errorf("migrate add auth_method: %w", err)
		}
	}
	if !s.columnExists("downstreams", "oauth_provider") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN oauth_provider TEXT DEFAULT ''`); err != nil {
			return fmt.Errorf("migrate add oauth_provider: %w", err)
		}
	}

	// Add the unified `auth` JSON column. It supersedes api_key / auth_method /
	// oauth_provider, which are retained for back-compat backfill but no longer
	// read by the app. On first introduction, backfill every existing row from
	// its legacy columns so no auth info is lost.
	if !s.columnExists("downstreams", "auth") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN auth TEXT DEFAULT '{}'`); err != nil {
			return fmt.Errorf("migrate add auth: %w", err)
		}
		if err := s.migrateBackfillAuth(); err != nil {
			return fmt.Errorf("migrate backfill auth: %w", err)
		}
	}

	// Add the `quota` JSON column: how to read this provider's remaining
	// balance and rate-limit windows. Default '{}' means no declaration, which is
	// the correct reading for every row that predates the feature — such a
	// provider reports nothing, and Tresor shows nothing about it. No backfill is
	// possible or wanted: whether a vendor answers a balance query is knowledge
	// only its recipe carries.
	if !s.columnExists("downstreams", "quota") {
		if _, err := s.db.Exec(`ALTER TABLE downstreams ADD COLUMN quota TEXT DEFAULT '{}'`); err != nil {
			return fmt.Errorf("migrate add quota: %w", err)
		}
	}

	// --- Rules: add format/downstream filter columns ---
	// Add match_format column
	if !s.columnExists("rules", "match_format") {
		if _, err := s.db.Exec(`ALTER TABLE rules ADD COLUMN match_format TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add match_format: %w", err)
		}
	}
	// Add match_downstream_format column
	if !s.columnExists("rules", "match_downstream_format") {
		if _, err := s.db.Exec(`ALTER TABLE rules ADD COLUMN match_downstream_format TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add match_downstream_format: %w", err)
		}
	}
	// Add match_downstreams column
	if !s.columnExists("rules", "match_downstreams") {
		if _, err := s.db.Exec(`ALTER TABLE rules ADD COLUMN match_downstreams TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add match_downstreams: %w", err)
		}
	}

	// Add pattern_models column (multi-model matching: OR logic within models,
	// AND logic with other fields). Stored as JSON array of strings.
	if !s.columnExists("rules", "pattern_models") {
		if _, err := s.db.Exec(`ALTER TABLE rules ADD COLUMN pattern_models TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add pattern_models: %w", err)
		}
	}

	// Backfill: convert legacy single-value pattern_model to pattern_models JSON array
	// for rules that have a non-empty pattern_model but an empty pattern_models.
	if s.columnExists("rules", "pattern_model") && s.columnExists("rules", "pattern_models") {
		rows, err := s.db.Query(`SELECT id, pattern_model FROM rules WHERE pattern_model != '' AND (pattern_models IS NULL OR pattern_models = '[]' OR pattern_models = '')`)
		if err != nil {
			return fmt.Errorf("query pattern_model for migration: %w", err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			rows.Close()
			return fmt.Errorf("begin migration tx: %w", err)
		}
		stmt, err := tx.Prepare(`UPDATE rules SET pattern_models = ? WHERE id = ?`)
		if err != nil {
			tx.Rollback()
			rows.Close()
			return fmt.Errorf("prepare migration stmt: %w", err)
		}
		defer stmt.Close()
		for rows.Next() {
			var id, pm string
			if err := rows.Scan(&id, &pm); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("scan migration row: %w", err)
			}
			jsonBytes, err := json.Marshal([]string{pm})
			if err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("marshal pattern_models for %s: %w", id, err)
			}
			if _, err := stmt.Exec(string(jsonBytes), id); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("update pattern_models for %s: %w", id, err)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration row iteration: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration: %w", err)
		}
	}

	// Migrate legacy active_downstream -> match_downstreams
	if s.columnExists("rules", "active_downstream") {
		// Backfill: convert single-value active_downstream to JSON array
		rows, err := s.db.Query(`SELECT id, active_downstream FROM rules WHERE active_downstream != '' AND (match_downstreams IS NULL OR match_downstreams = '[]' OR match_downstreams = '')`)
		if err != nil {
			return fmt.Errorf("query active_downstream for migration: %w", err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			rows.Close()
			return fmt.Errorf("begin migration tx: %w", err)
		}
		stmt, err := tx.Prepare(`UPDATE rules SET match_downstreams = ? WHERE id = ?`)
		if err != nil {
			tx.Rollback()
			rows.Close()
			return fmt.Errorf("prepare migration stmt: %w", err)
		}
		defer stmt.Close()
		for rows.Next() {
			var id, ad string
			if err := rows.Scan(&id, &ad); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("scan migration row: %w", err)
			}
			jsonBytes, err := json.Marshal([]string{ad})
			if err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("marshal match_downstreams for %s: %w", id, err)
			}
			if _, err := stmt.Exec(string(jsonBytes), id); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("update match_downstreams for %s: %w", id, err)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration row iteration: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration: %w", err)
		}

		// Drop the old index
		if _, err := s.db.Exec(`DROP INDEX IF EXISTS idx_rules_enabled`); err != nil {
			return fmt.Errorf("migrate drop idx_rules_enabled: %w", err)
		}

		// Drop legacy active_downstream column
		if _, err := s.db.Exec(`ALTER TABLE rules DROP COLUMN active_downstream`); err != nil {
			return fmt.Errorf("migrate drop active_downstream: %w", err)
		}
	}

	// Add is_regex column to aliases table (for regex input model matching)
	if !s.columnExists("aliases", "is_regex") {
		if _, err := s.db.Exec(`ALTER TABLE aliases ADD COLUMN is_regex INTEGER DEFAULT 0`); err != nil {
			return fmt.Errorf("migrate add aliases.is_regex: %w", err)
		}
	}

	// Add group_order column to aliases table (for drag-and-drop group reordering)
	if !s.columnExists("aliases", "group_order") {
		if _, err := s.db.Exec(`ALTER TABLE aliases ADD COLUMN group_order INTEGER DEFAULT 0`); err != nil {
			return fmt.Errorf("migrate add aliases.group_order: %w", err)
		}
		// Backfill: get distinct groups in rowid order, assign sequential orders
		rows, err := s.db.Query(`SELECT DISTINCT input_model_id FROM aliases ORDER BY (SELECT MIN(rowid) FROM aliases a2 WHERE a2.input_model_id = aliases.input_model_id)`)
		if err != nil {
			return fmt.Errorf("query aliases for backfill: %w", err)
		}
		tx, err := s.db.Begin()
		if err != nil {
			rows.Close()
			return fmt.Errorf("begin backfill tx: %w", err)
		}
		order := 1
		for rows.Next() {
			var mid string
			if err := rows.Scan(&mid); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("scan backfill row: %w", err)
			}
			if _, err := tx.Exec("UPDATE aliases SET group_order = ? WHERE input_model_id = ?", order, mid); err != nil {
				tx.Rollback()
				rows.Close()
				return fmt.Errorf("backfill group_order for %s: %w", mid, err)
			}
			order++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			tx.Rollback()
			return fmt.Errorf("backfill iteration: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit backfill: %w", err)
		}
	}

	// Add announced_names column to aliases table (group-level JSON array of
	// concrete model IDs surfaced in /v1/models for regex alias groups).
	if !s.columnExists("aliases", "announced_names") {
		if _, err := s.db.Exec(`ALTER TABLE aliases ADD COLUMN announced_names TEXT DEFAULT '[]'`); err != nil {
			return fmt.Errorf("migrate add aliases.announced_names: %w", err)
		}
	}

	// Add group-level route mode and explicit option priority. The initial
	// option_order backfill follows rowid and does not touch is_active.
	needsMode := !s.columnExists("aliases", "route_mode")
	needsOrder := !s.columnExists("aliases", "option_order")
	if needsMode || needsOrder {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("begin alias routing migration: %w", err)
		}
		defer tx.Rollback()
		if needsMode {
			if _, err := tx.Exec(`ALTER TABLE aliases ADD COLUMN route_mode TEXT NOT NULL DEFAULT 'default'`); err != nil {
				return fmt.Errorf("migrate aliases.route_mode: %w", err)
			}
		}
		if needsOrder {
			if _, err := tx.Exec(`ALTER TABLE aliases ADD COLUMN option_order INTEGER NOT NULL DEFAULT 0`); err != nil {
				return fmt.Errorf("migrate aliases.option_order: %w", err)
			}
			if _, err := tx.Exec(`UPDATE aliases SET option_order = (SELECT COUNT(*) FROM aliases a2 WHERE a2.input_model_id = aliases.input_model_id AND a2.rowid < aliases.rowid)`); err != nil {
				return fmt.Errorf("backfill aliases.option_order: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit alias routing migration: %w", err)
		}
	}

	// Recreate index
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_rules_enabled ON rules(is_enabled)`); err != nil {
		return fmt.Errorf("migrate recreate idx_rules_enabled: %w", err)
	}

	return nil
}

// SeedDefaults populates the database with default downstreams and aliases if empty.
// This is called as a fallback when no YAML config data is provided.
// Rules are optional — model resolution uses aliases and downstream output_model_ids.
func (s *Store) SeedDefaults() error {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM downstreams").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	type defaultDS struct {
		ID         string
		Name       string
		BaseURL    string
		APIKey     string
		ApiFormats []string
		Models     []string
	}
	defaults := []defaultDS{
		{"openai-gpt4o", "OpenAI GPT-4o", "https://api.openai.com", "", []string{"openai"}, []string{"gpt-4o", "gpt-4o-mini", "gpt-3.5-turbo"}},
		{"anthropic-sonnet", "Anthropic Claude Sonnet", "https://api.anthropic.com", "", []string{"anthropic"}, []string{"claude-sonnet-4-20250514"}},
		{"anthropic-haiku", "Anthropic Claude Haiku", "https://api.anthropic.com", "", []string{"anthropic"}, []string{"claude-haiku-4.5"}},
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmtDS, err := tx.Prepare("INSERT INTO downstreams (id, name, base_url, api_key, api_formats, format_urls) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmtDS.Close()

	stmtModel, err := tx.Prepare("INSERT OR IGNORE INTO output_model_ids (downstream_id, model_id) VALUES (?, ?)")
	if err != nil {
		return fmt.Errorf("seed model prepare: %w", err)
	}
	defer stmtModel.Close()

	for _, d := range defaults {
		formats := d.ApiFormats
		if formats == nil {
			formats = []string{}
		}
		formatsJSON, _ := json.Marshal(formats)
		if _, err := stmtDS.Exec(d.ID, d.Name, d.BaseURL, d.APIKey, string(formatsJSON), "{}"); err != nil {
			return fmt.Errorf("seed downstream %s: %w", d.ID, err)
		}
		for _, m := range d.Models {
			if _, err := stmtModel.Exec(d.ID, m); err != nil {
				return fmt.Errorf("seed model %s for downstream %s: %w", m, d.ID, err)
			}
		}
	}

	// Seed sample alias groups
	defaultAliases := []struct {
		ID, InputModel, DownstreamID, OutputModel string
		Active                                    int
		GroupOrder                                int
	}{
		{"alias-gpt4o-openai", "gpt-4o", "openai-gpt4o", "gpt-4o", 1, 1},
		{"alias-gpt4o-anthropic", "gpt-4o", "anthropic-sonnet", "claude-sonnet-4-20250514", 0, 1},
		{"alias-sonnet-anthropic", "claude-sonnet", "anthropic-sonnet", "claude-sonnet-4-20250514", 1, 2},
	}

	stmtAlias, err := tx.Prepare("INSERT INTO aliases (id, input_model_id, downstream_id, output_model_id, is_active, is_regex, group_order, announced_names) VALUES (?, ?, ?, ?, ?, 0, ?, '[]')")
	if err != nil {
		return fmt.Errorf("seed alias prepare: %w", err)
	}
	defer stmtAlias.Close()

	for _, a := range defaultAliases {
		if _, err := stmtAlias.Exec(a.ID, a.InputModel, a.DownstreamID, a.OutputModel, a.Active, a.GroupOrder); err != nil {
			return fmt.Errorf("seed alias %s: %w", a.ID, err)
		}
	}

	return tx.Commit()
}

// LoadConfigData upserts downstreams, rules, and aliases from the YAML config
// into the SQLite database. Existing rows (matched by ID) are updated; new rows
// are inserted. If all three slices are empty, SeedDefaults is called as fallback.
func (s *Store) LoadConfigData(cfg *config.AppConfig) error {
	if len(cfg.Downstreams) == 0 && len(cfg.Rules) == 0 && len(cfg.Aliases) == 0 {
		return s.SeedDefaults()
	}

	if err := s.upsertDownstreams(cfg.Downstreams); err != nil {
		return fmt.Errorf("load downstreams: %w", err)
	}
	if err := s.upsertRules(cfg.Rules); err != nil {
		return fmt.Errorf("load rules: %w", err)
	}
	if err := s.upsertAliases(cfg.Aliases); err != nil {
		return fmt.Errorf("load aliases: %w", err)
	}

	return nil
}

// migrateBackfillAuth populates the new `auth` column on every existing row
// from the legacy api_key / auth_method / oauth_provider columns. For an
// OAuth downstream it records the referenced recipe name in the transient
// oauth_provider field; cmd/run.go resolves that name into the full recipe
// during the startup config migration. Runs only when the `auth` column is
// first introduced.
func (s *Store) migrateBackfillAuth() error {
	rows, err := s.db.Query(`SELECT id, auth, api_key, auth_method, oauth_provider FROM downstreams`)
	if err != nil {
		return fmt.Errorf("query downstreams for auth backfill: %w", err)
	}
	type row struct {
		id, auth, apiKey, authMethod, oauthProvider string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.auth, &r.apiKey, &r.authMethod, &r.oauthProvider); err != nil {
			rows.Close()
			return fmt.Errorf("scan auth backfill row: %w", err)
		}
		// Skip rows that already have a real auth blob.
		if r.auth != "" && r.auth != "{}" {
			continue
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate auth backfill rows: %w", err)
	}
	rows.Close()

	if len(pending) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin auth backfill tx: %w", err)
	}
	stmt, err := tx.Prepare(`UPDATE downstreams SET auth = ? WHERE id = ?`)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("prepare auth backfill stmt: %w", err)
	}
	defer stmt.Close()
	for _, r := range pending {
		var authCfg config.DownstreamAuthCfg
		if r.authMethod == "oauth" {
			authCfg = config.DownstreamAuthCfg{Type: "oauth", OAuthProvider: r.oauthProvider}
		} else {
			authCfg = config.DownstreamAuthCfg{Type: "api_key", APIKey: r.apiKey}
		}
		b, err := json.Marshal(authCfg)
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("marshal auth backfill for %s: %w", r.id, err)
		}
		if _, err := stmt.Exec(string(b), r.id); err != nil {
			tx.Rollback()
			return fmt.Errorf("update auth backfill for %s: %w", r.id, err)
		}
	}
	return tx.Commit()
}

// MigrateLegacyOAuthProviders resolves the old top-level oauth_providers
// recipes into the per-downstream auth column for any DB row still bound to a
// recipe by name (downstreams.oauth_provider != ”). After this runs, the
// auth column carries the full recipe and the oauth binding is self-contained.
// Rows whose name has no matching recipe are left untouched.
func (s *Store) MigrateLegacyOAuthProviders(legacy []config.OAuthProviderCfg) error {
	if len(legacy) == 0 {
		return nil
	}
	recipes := make(map[string]config.OAuthProviderCfg, len(legacy))
	for _, p := range legacy {
		recipes[p.Name] = p
	}

	rows, err := s.db.Query(`SELECT id, oauth_provider FROM downstreams WHERE oauth_provider != ''`)
	if err != nil {
		return fmt.Errorf("query downstreams for oauth migration: %w", err)
	}
	type ref struct{ id, name string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.name); err != nil {
			rows.Close()
			return fmt.Errorf("scan oauth migration row: %w", err)
		}
		refs = append(refs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate oauth migration rows: %w", err)
	}
	rows.Close()

	if len(refs) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin oauth migration tx: %w", err)
	}
	defer tx.Rollback()

	for _, r := range refs {
		recipe, ok := recipes[r.name]
		if !ok {
			continue // no recipe for this name; leave the row as-is
		}
		auth := recipe.ToAuthCfg()
		b, err := json.Marshal(auth)
		if err != nil {
			return fmt.Errorf("marshal migrated auth for %s: %w", r.id, err)
		}
		if _, err := tx.Exec(`UPDATE downstreams SET auth = ? WHERE id = ?`, string(b), r.id); err != nil {
			return fmt.Errorf("update migrated auth for %s: %w", r.id, err)
		}
	}
	return tx.Commit()
}

// columnExists checks if a column exists on a table using PRAGMA table_info.
func (s *Store) columnExists(table, column string) bool {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dk string
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &dk); err != nil {
			return false
		}
		if name == column {
			return true
		}
	}
	return false
}

// hasUniqueIndex checks if a UNIQUE auto-index exists for a column on a table.
func (s *Store) hasUniqueIndex(table, column string) bool {
	pattern := "sqlite_autoindex_" + table + "%"
	rows, err := s.db.Query("SELECT name FROM sqlite_master WHERE type = 'index' AND name LIKE ?", pattern)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var indexName string
		if err := rows.Scan(&indexName); err != nil {
			continue
		}
		var colName string
		if err := s.db.QueryRow("SELECT name FROM pragma_index_info(?) ORDER BY seqno", indexName).Scan(&colName); err != nil {
			continue
		}
		if colName == column {
			return true
		}
	}
	return false
}

// migrateRemoveRulesUnique recreates the rules table without the UNIQUE constraint on name.
func (s *Store) migrateRemoveRulesUnique() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Determine which columns exist on the current table
	cols := s.listColumns("rules")

	// Build SELECT list: use existing columns or literal defaults
	selectCols := []string{"id", "name", "pattern_path"}
	if containsStr(cols, "pattern_model") {
		selectCols = append(selectCols, "pattern_model")
	} else {
		selectCols = append(selectCols, "''")
	}
	if containsStr(cols, "active_downstream") {
		selectCols = append(selectCols, "active_downstream")
	} else {
		selectCols = append(selectCols, "''")
	}
	selectCols = append(selectCols, "pipeline_config", "is_enabled", "created_at")
	if containsStr(cols, "match_format") {
		selectCols = append(selectCols, "match_format")
	} else {
		selectCols = append(selectCols, "'[]'")
	}
	if containsStr(cols, "match_downstream_format") {
		selectCols = append(selectCols, "match_downstream_format")
	} else {
		selectCols = append(selectCols, "'[]'")
	}
	if containsStr(cols, "match_downstreams") {
		selectCols = append(selectCols, "match_downstreams")
	} else {
		selectCols = append(selectCols, "'[]'")
	}
	if containsStr(cols, "pattern_models") {
		selectCols = append(selectCols, "pattern_models")
	} else {
		selectCols = append(selectCols, "'[]'")
	}

	// Target column names for INSERT (all columns the new table has)
	insertCols := []string{"id", "name", "pattern_path", "pattern_model", "pattern_models", "active_downstream", "pipeline_config", "is_enabled", "created_at", "match_format", "match_downstream_format", "match_downstreams"}

	selectQuery := "SELECT " + strings.Join(selectCols, ", ") + " FROM rules"

	// Create new table without UNIQUE constraint (includes all columns)
	if _, err := tx.Exec(`CREATE TABLE rules_new (
		id                TEXT PRIMARY KEY,
		name              TEXT NOT NULL,
		pattern_path      TEXT NOT NULL,
		pattern_model     TEXT,
		pattern_models    TEXT DEFAULT '[]',
		active_downstream TEXT REFERENCES downstreams(id),
		pipeline_config   TEXT NOT NULL DEFAULT '[]',
		is_enabled        INTEGER DEFAULT 1,
		created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
		match_format      TEXT DEFAULT '[]',
		match_downstream_format TEXT DEFAULT '[]',
		match_downstreams TEXT DEFAULT '[]'
	)`); err != nil {
		return err
	}

	// Copy data
	if _, err := tx.Exec("INSERT INTO rules_new (" + strings.Join(insertCols, ", ") + ") " + selectQuery); err != nil {
		return err
	}

	// Drop old table and rename
	if _, err := tx.Exec("DROP TABLE rules"); err != nil {
		return err
	}
	if _, err := tx.Exec("ALTER TABLE rules_new RENAME TO rules"); err != nil {
		return err
	}

	// Recreate index
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_rules_enabled ON rules(is_enabled)`); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) listColumns(table string) []string {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var dk string
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dfltValue, &dk); err != nil {
			return nil
		}
		cols = append(cols, name)
	}
	return cols
}

// assignYAMLDownstreamIDs gives every YAML downstream a stable identifier.
//
// An entry with no id used to reach the upsert with "", so every such entry
// collided on the same row: only the last one survived, and which one that was
// depended on file order. Silence made it look like the earlier providers had
// simply not been configured.
//
// The id is derived from the name rather than generated, because a random id
// would make the upsert insert a fresh row on every restart instead of updating
// the existing one. Deriving keeps a name-keyed config stable across runs, which
// is what someone writing a config without ids expects.
//
// An explicit duplicate is refused: two entries sharing an id would overwrite
// each other on every startup, so the config could never mean what it says.
func assignYAMLDownstreamIDs(downstreams []config.DownstreamCfg) error {
	seen := make(map[string]string, len(downstreams))
	for i := range downstreams {
		d := &downstreams[i]
		where := fmt.Sprintf("downstreams[%d]", i)
		if strings.TrimSpace(d.ID) == "" {
			if strings.TrimSpace(d.Name) == "" {
				return fmt.Errorf("%s has no id and no name to derive one from", where)
			}
			d.ID = downstreamIDFromName(d.Name)
			if d.ID == "" {
				return fmt.Errorf("%s name %q has no characters usable in an id; set id explicitly",
					where, d.Name)
			}
		}
		if first, ok := seen[d.ID]; ok {
			return fmt.Errorf("downstreams %s and %s both use id %q; an id must be unique or both entries overwrite each other",
				first, where, d.ID)
		}
		seen[d.ID] = where
	}
	return nil
}

// downstreamIDFromName spells a name as an id: lowercase letters, digits and
// hyphens, which is the shape every id already in a config has.
func downstreamIDFromName(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case r == '_' || r == '-' || r == ' ' || r == '.' || r == '/':
			if b.Len() > 0 && !dash {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// upsertDownstreams creates or updates downstreams from YAML config.
func (s *Store) upsertDownstreams(downstreams []config.DownstreamCfg) error {
	if len(downstreams) == 0 {
		return nil
	}
	if err := assignYAMLDownstreamIDs(downstreams); err != nil {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, d := range downstreams {
		formats := d.ApiFormats
		if formats == nil {
			formats = []string{}
		}
		formatsJSON, err := json.Marshal(formats)
		if err != nil {
			return fmt.Errorf("marshal api_formats for %s: %w", d.ID, err)
		}

		// Marshal format_urls (per-API-format base URL overrides). An unset
		// nil map marshals to "null"; normalize to "{}" so the JSON decode
		// path always sees an object.
		formatURLs := d.FormatURLs
		if formatURLs == nil {
			formatURLs = map[string]string{}
		}
		urlsJSON, err := json.Marshal(formatURLs)
		if err != nil {
			return fmt.Errorf("marshal format_urls for %s: %w", d.ID, err)
		}

		// Marshal format_paths (per-API-format request path overrides), same
		// normalization as format_urls.
		formatPaths := d.FormatPaths
		if formatPaths == nil {
			formatPaths = map[string]string{}
		}
		pathsJSON, err := json.Marshal(formatPaths)
		if err != nil {
			return fmt.Errorf("marshal format_paths for %s: %w", d.ID, err)
		}

		// The unified auth blob + the legacy api_key column (kept in sync for
		// api_key downstreams so older readers still see the key).
		authJSON := "{}"
		legacyKey := ""
		if d.Auth != nil {
			if b, err := json.Marshal(d.Auth); err == nil {
				authJSON = string(b)
			}
			if d.Auth.Type == "api_key" {
				legacyKey = d.Auth.APIKey
			}
		}

		// Downstream-scoped plugin bindings. Marshaled with the same
		// non-nil normalization as the other JSON columns so the engine
		// always decodes an array.
		pluginsJSON := "[]"
		if len(d.Plugins) > 0 {
			if b, err := json.Marshal(d.Plugins); err == nil {
				pluginsJSON = string(b)
			} else {
				return fmt.Errorf("marshal plugins for %s: %w", d.ID, err)
			}
		}

		// The quota declaration round-trips from YAML so a hand-written config can
		// declare one. A nil or empty block marshals to "{}", which reads back as
		// "this provider reports no allowance".
		quotaJSON := quotaJSONColumn(d.Quota)

		// Check if this downstream already exists
		var exists bool
		if err := tx.QueryRow("SELECT COUNT(*) > 0 FROM downstreams WHERE id = ?", d.ID).Scan(&exists); err != nil {
			return fmt.Errorf("check downstream %s: %w", d.ID, err)
		}

		if exists {
			// Only touch is_enabled when the YAML explicitly specified it, so an
			// enabled state edited in the UI (and absent from the YAML) is
			// preserved on re-upsert.
			if d.IsEnabled != nil {
				enabled := 0
				if *d.IsEnabled {
					enabled = 1
				}
				if _, err := tx.Exec(
					"UPDATE downstreams SET name = ?, base_url = ?, api_key = ?, api_formats = ?, format_urls = ?, format_paths = ?, is_enabled = ?, auth = ?, plugins = ?, icon = ?, console = ?, quota = ? WHERE id = ?",
					d.Name, d.BaseURL, legacyKey, string(formatsJSON), string(urlsJSON), string(pathsJSON), enabled, authJSON, pluginsJSON, d.Icon, d.Console, quotaJSON, d.ID); err != nil {
					return fmt.Errorf("update downstream %s: %w", d.ID, err)
				}
			} else if _, err := tx.Exec(
				"UPDATE downstreams SET name = ?, base_url = ?, api_key = ?, api_formats = ?, format_urls = ?, format_paths = ?, auth = ?, plugins = ?, icon = ?, console = ?, quota = ? WHERE id = ?",
				d.Name, d.BaseURL, legacyKey, string(formatsJSON), string(urlsJSON), string(pathsJSON), authJSON, pluginsJSON, d.Icon, d.Console, quotaJSON, d.ID); err != nil {
				return fmt.Errorf("update downstream %s: %w", d.ID, err)
			}
			// Replace output_model_ids from YAML
			if _, err := tx.Exec("DELETE FROM output_model_ids WHERE downstream_id = ?", d.ID); err != nil {
				return fmt.Errorf("clear model ids for %s: %w", d.ID, err)
			}
			if len(d.OutputModelIDs) > 0 {
				stmt, err := tx.Prepare("INSERT INTO output_model_ids (downstream_id, model_id) VALUES (?, ?)")
				if err != nil {
					return fmt.Errorf("prepare model insert: %w", err)
				}
				for _, m := range d.OutputModelIDs {
					if _, err := stmt.Exec(d.ID, m); err != nil {
						stmt.Close()
						return fmt.Errorf("insert model %s: %w", m, err)
					}
				}
				stmt.Close()
			}
		} else {
			enabled := 1
			if d.IsEnabled != nil && !*d.IsEnabled {
				enabled = 0
			}
			if _, err := tx.Exec(
				"INSERT INTO downstreams (id, name, base_url, api_key, api_formats, format_urls, format_paths, is_enabled, auth, plugins, icon, console, quota) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
				d.ID, d.Name, d.BaseURL, legacyKey, string(formatsJSON), string(urlsJSON), string(pathsJSON), enabled, authJSON, pluginsJSON, d.Icon, d.Console, quotaJSON); err != nil {
				return fmt.Errorf("insert downstream %s: %w", d.ID, err)
			}
			if len(d.OutputModelIDs) > 0 {
				stmt, err := tx.Prepare("INSERT INTO output_model_ids (downstream_id, model_id) VALUES (?, ?)")
				if err != nil {
					return fmt.Errorf("prepare model insert: %w", err)
				}
				for _, m := range d.OutputModelIDs {
					if _, err := stmt.Exec(d.ID, m); err != nil {
						stmt.Close()
						return fmt.Errorf("insert model %s: %w", m, err)
					}
				}
				stmt.Close()
			}
		}
	}

	return tx.Commit()
}
