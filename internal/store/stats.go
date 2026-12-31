package store

import (
	"fmt"
	"strings"
	"time"
)

// DecodeStats preserves duration precision until weighted rates are finalized.
type DecodeStats struct {
	DecodeTokens          int64    `json:"decode_tokens"`
	DecodeDurationNS      int64    `json:"-"`
	DecodeDurationMS      float64  `json:"decode_duration_ms"`
	DecodeRequestCount    int64    `json:"decode_request_count"`
	DecodeTokensPerSecond *float64 `json:"decode_tokens_per_second"`
}

func (d *DecodeStats) Finalize() {
	d.DecodeDurationMS = float64(d.DecodeDurationNS) / 1e6
	d.DecodeTokensPerSecond = nil
	if d.DecodeTokens > 0 && d.DecodeDurationNS > 0 && d.DecodeRequestCount > 0 {
		rate := float64(d.DecodeTokens) * 1e9 / float64(d.DecodeDurationNS)
		d.DecodeTokensPerSecond = &rate
	}
}

// UsageStatsRow is one row of the per-(downstream, model) aggregate.
type UsageStatsRow struct {
	DecodeStats

	DownstreamID  string `json:"downstream_id"`
	Model         string `json:"model"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	CacheCreation int64  `json:"cache_creation_tokens"`
	CacheRead     int64  `json:"cache_read_tokens"`
	RequestCount  int64  `json:"request_count"`
	CacheHitCount int64  `json:"cache_hit_count"`
	// CacheHitRate is cache_read / (fresh input + cache_read + cache_creation),
	// or null when the row has no cache data. Computed here rather than by the
	// client because input_tokens may already have the cached part folded in
	// (see StatsQuery.IncludeCacheInTotals), which makes the fraction
	// unrecoverable from the response alone.
	CacheHitRate *float64 `json:"cache_hit_rate"`
}

// TimeSeriesPoint is one bucket in the time-series response.
type TimeSeriesPoint struct {
	DecodeStats
	Bucket       string `json:"bucket"` // ISO8601 hour ("YYYY-MM-DDTHH:00:00Z") or date ("YYYY-MM-DD")
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	RequestCount int64  `json:"request_count"`
}

// ProviderStatsRow is one row of the per-downstream aggregate used by the
// "Top Providers" section of the Dashboard. One row per downstream (id is
// the unique key from the downstreams table), totals summed across every
// model routed through that downstream in the requested range.
//
// Name is the human-friendly display name from the downstreams table (e.g.
// "Anthropic", "OpenAI Responses"). Falls back to DownstreamID when the
// downstream has been deleted from the downstreams table — defensive only;
// under normal operation the FK-on-delete cascade keeps these in sync.
type ProviderStatsRow struct {
	DecodeStats
	DownstreamID string `json:"downstream_id"`
	Name         string `json:"name"`
	// Icon is the declared CDN slug for this downstream, empty when it was not
	// installed from a provider profile. Carried here so the dashboard draws the
	// same glyph as the provider's own page instead of inferring one from the name.
	Icon          string `json:"icon,omitempty"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	CacheCreation int64  `json:"cache_creation_tokens"`
	CacheRead     int64  `json:"cache_read_tokens"`
	RequestCount  int64  `json:"request_count"`
	CacheHitCount int64  `json:"cache_hit_count"`
	// CacheHitRate — see UsageStatsRow.CacheHitRate.
	CacheHitRate *float64 `json:"cache_hit_rate"`
}

// IPStatsRow is one row of the per-client-IP aggregate used by the
// "Top IPs by Tokens" section of the Dashboard. One row per client IP,
// totals summed across every downstream/model for that IP in the range.
type IPStatsRow struct {
	ClientIP      string `json:"client_ip"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	CacheCreation int64  `json:"cache_creation_tokens"`
	CacheRead     int64  `json:"cache_read_tokens"`
	RequestCount  int64  `json:"request_count"`
	CacheHitCount int64  `json:"cache_hit_count"`
	// CacheHitRate — see UsageStatsRow.CacheHitRate.
	CacheHitRate *float64 `json:"cache_hit_rate"`
}

// StatsQuery holds query parameters for the stats API.
type StatsQuery struct {
	From, To time.Time

	// IncludeCacheInTotals folds the cache-read (cache hit) part of the prompt
	// into the input/total token counts the Dashboard displays. Usage is
	// always stored split into fresh input and cached columns; this only
	// changes the sums returned for display, so nothing about the stored data
	// or the cache-hit-rate denominator depends on it.
	//
	// Note the zero value is false (api/stats.go always sets it from the
	// runtime config), so a caller that wants the Dashboard default — which is
	// to include the cached part — has to ask for it explicitly.
	IncludeCacheInTotals bool
}

// inputTokensForDisplay returns the prompt tokens the Dashboard should count
// for a row: the stored fresh input, plus the cache-read part when the caller
// asked for cache-inclusive totals.
func (q StatsQuery) inputTokensForDisplay(fresh, cacheRead int64) int64 {
	if q.IncludeCacheInTotals {
		return fresh + cacheRead
	}
	return fresh
}

// cacheHitRateFor computes a row's cache-hit rate from the raw stored columns.
// freshInput must be the un-folded input_tokens value: the rate is a property
// of the traffic, so it must not move when the display setting folds the
// cached part into the totals.
//
// Mirrors UsageBlock.CacheHitRate: cache writes were processed rather than
// served from cache, so they belong in the denominator. nil when there is no
// cache data at all (frontend renders "—"/"N/A" depending on capture_payloads).
func cacheHitRateFor(freshInput, cacheRead, cacheCreation int64) *float64 {
	if cacheRead <= 0 {
		return nil
	}
	denom := freshInput + cacheRead + cacheCreation
	if denom <= 0 {
		return nil
	}
	rate := float64(cacheRead) / float64(denom)
	return &rate
}

// bucketKey returns the canonical ISO8601-hour bucket key for a timestamp.
func bucketKey(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:00:00Z")
}

// RecordUsageStats upserts one request's usage into the hourly bucket.
// Only call this for the final attempt of a request (not retry attempts).
func (s *Store) RecordUsageStats(bucket, downstreamID, model string,
	input, output, cacheCreation, cacheRead int64) error {
	if bucket == "" {
		bucket = bucketKey(time.Now())
	}
	cacheHitIncrement := int64(0)
	if cacheRead > 0 {
		cacheHitIncrement = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO usage_stats
		    (bucket, downstream_id, model, input_tokens, output_tokens,
		     cache_creation, cache_read, request_count, cache_hit_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)
		ON CONFLICT(bucket, downstream_id, model) DO UPDATE SET
		    input_tokens    = input_tokens    + excluded.input_tokens,
		    output_tokens   = output_tokens   + excluded.output_tokens,
		    cache_creation  = cache_creation  + excluded.cache_creation,
		    cache_read      = cache_read      + excluded.cache_read,
		    request_count   = request_count   + 1,
		    cache_hit_count = cache_hit_count + excluded.cache_hit_count
	`, bucket, downstreamID, model, input, output, cacheCreation, cacheRead, cacheHitIncrement)
	if err != nil {
		return fmt.Errorf("record usage stats: %w", err)
	}
	return nil
}

// StatsBatchEntry is one buffered record waiting to be flushed to disk.
// The engine collects these in memory and writes them in bulk via
// BulkRecordUsageStats every flush interval (default 60s).
type StatsBatchEntry struct {
	Bucket                                             string
	DownstreamID                                       string
	Model                                              string
	ClientIP                                           string // "" means no client IP — skip the ip_usage_stats table
	InputTokens                                        int64
	OutputTokens                                       int64
	CacheCreation                                      int64
	CacheRead                                          int64
	DecodeTokens, DecodeDurationNS, DecodeRequestCount int64
}

// BulkRecordUsageStats performs all upserts in a single transaction. This is
// dramatically cheaper than per-request inserts: one fsync instead of N, and
// one round-trip to SQLite instead of N. The engine calls this on a fixed
// interval (default 60s) to amortise the disk I/O across many requests.
//
// Returns the number of rows written. On error, the transaction is rolled
// back and no rows are persisted.
func (s *Store) BulkRecordUsageStats(entries []StatsBatchEntry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("bulk stats begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// SQLite's max variable count is 32766 (SQLITE_MAX_VARIABLE_NUMBER).
	// Each row uses 9 bind vars, so we cap a single statement at ~3000 rows
	// (9 * 3000 = 27000) to stay safely under the limit.
	const maxRowsPerStmt = 32766 / 11

	written := 0
	for offset := 0; offset < len(entries); offset += maxRowsPerStmt {
		end := offset + maxRowsPerStmt
		if end > len(entries) {
			end = len(entries)
		}
		chunk := entries[offset:end]

		// Build "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?), (?, ?, ...), ..."
		var sb strings.Builder
		sb.WriteString(`INSERT INTO usage_stats
			(bucket, downstream_id, model, input_tokens, output_tokens,
			 cache_creation, cache_read, request_count, cache_hit_count,
			 decode_tokens, decode_duration_ns, decode_request_count)
			VALUES `)
		args := make([]interface{}, 0, len(chunk)*11)
		for i, e := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("(?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)")
			bucket := e.Bucket
			if bucket == "" {
				bucket = bucketKey(time.Now())
			}
			cacheHitIncrement := int64(0)
			if e.CacheRead > 0 {
				cacheHitIncrement = 1
			}
			args = append(args,
				bucket, e.DownstreamID, e.Model,
				e.InputTokens, e.OutputTokens,
				e.CacheCreation, e.CacheRead,
				cacheHitIncrement, e.DecodeTokens, e.DecodeDurationNS, e.DecodeRequestCount)
		}
		sb.WriteString(`
			ON CONFLICT(bucket, downstream_id, model) DO UPDATE SET
				input_tokens    = input_tokens    + excluded.input_tokens,
				output_tokens   = output_tokens   + excluded.output_tokens,
				cache_creation  = cache_creation  + excluded.cache_creation,
				cache_read      = cache_read      + excluded.cache_read,
				request_count   = request_count   + 1,
				cache_hit_count = cache_hit_count + excluded.cache_hit_count,
				decode_tokens = decode_tokens + excluded.decode_tokens,
				decode_duration_ns = decode_duration_ns + excluded.decode_duration_ns,
				decode_request_count = decode_request_count + excluded.decode_request_count
		`)

		if _, err := tx.Exec(sb.String(), args...); err != nil {
			return written, fmt.Errorf("bulk stats exec (chunk %d-%d): %w", offset, end, err)
		}
		written += len(chunk)
	}

	if err := tx.Commit(); err != nil {
		return written, fmt.Errorf("bulk stats commit: %w", err)
	}
	committed = true
	return written, nil
}

// BulkRecordIPUsageStats performs the per-client-IP upserts in a single
// transaction, mirroring BulkRecordUsageStats. Entries with an empty
// ClientIP are skipped — unattributable traffic is not stored as a
// catch-all "" row. Returns the number of rows written (skipped entries
// are not counted).
func (s *Store) BulkRecordIPUsageStats(entries []StatsBatchEntry) (int, error) {
	filtered := make([]StatsBatchEntry, 0, len(entries))
	for _, e := range entries {
		if e.ClientIP == "" {
			continue
		}
		filtered = append(filtered, e)
	}
	if len(filtered) == 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("bulk ip stats begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// Each row uses 8 bind vars, so the same 3000-row cap as
	// BulkRecordUsageStats stays safely under SQLite's variable limit.
	const maxRowsPerStmt = 3000

	written := 0
	for offset := 0; offset < len(filtered); offset += maxRowsPerStmt {
		end := offset + maxRowsPerStmt
		if end > len(filtered) {
			end = len(filtered)
		}
		chunk := filtered[offset:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO ip_usage_stats
			(bucket, client_ip, input_tokens, output_tokens,
			 cache_creation, cache_read, request_count, cache_hit_count)
			VALUES `)
		args := make([]interface{}, 0, len(chunk)*8)
		for i, e := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("(?, ?, ?, ?, ?, ?, 1, ?)")
			bucket := e.Bucket
			if bucket == "" {
				bucket = bucketKey(time.Now())
			}
			cacheHitIncrement := int64(0)
			if e.CacheRead > 0 {
				cacheHitIncrement = 1
			}
			args = append(args,
				bucket, e.ClientIP,
				e.InputTokens, e.OutputTokens,
				e.CacheCreation, e.CacheRead,
				cacheHitIncrement)
		}
		sb.WriteString(`
			ON CONFLICT(bucket, client_ip) DO UPDATE SET
				input_tokens    = input_tokens    + excluded.input_tokens,
				output_tokens   = output_tokens   + excluded.output_tokens,
				cache_creation  = cache_creation  + excluded.cache_creation,
				cache_read      = cache_read      + excluded.cache_read,
				request_count   = request_count   + 1,
				cache_hit_count = cache_hit_count + excluded.cache_hit_count
		`)

		if _, err := tx.Exec(sb.String(), args...); err != nil {
			return written, fmt.Errorf("bulk ip stats exec (chunk %d-%d): %w", offset, end, err)
		}
		written += len(chunk)
	}

	if err := tx.Commit(); err != nil {
		return written, fmt.Errorf("bulk ip stats commit: %w", err)
	}
	committed = true
	return written, nil
}

// totalTokenExpr is the SQL expression for a row's displayed token total:
// input plus output, plus cache_read when the caller asked for cache-inclusive
// totals. Shared by the ORDER BY clauses so the "ordered by total tokens"
// promise still holds when the cached part is counted.
//
// prefix is the table alias the columns live under ("" when unqualified, "u."
// in the joined provider query).
func totalTokenExpr(q StatsQuery, prefix string) string {
	expr := "(" + "SUM(" + prefix + "input_tokens) + SUM(" + prefix + "output_tokens)"
	if q.IncludeCacheInTotals {
		expr += " + SUM(" + prefix + "cache_read)"
	}
	return expr + ")"
}

// AggregateStats returns per-(downstream, model) aggregates for the given time range,
// ordered by total tokens (input + output) descending.
func (s *Store) AggregateStats(q StatsQuery) ([]UsageStatsRow, error) {
	fromKey := bucketKey(q.From)
	toKey := bucketKey(q.To)
	rows, err := s.db.Query(`
		SELECT downstream_id, model,
		       COALESCE(SUM(input_tokens), 0),    COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_creation), 0),
		       COALESCE(SUM(cache_read), 0),
		       COALESCE(SUM(request_count), 0),
		       COALESCE(SUM(cache_hit_count), 0),
		       COALESCE(SUM(decode_tokens), 0), COALESCE(SUM(decode_duration_ns), 0), COALESCE(SUM(decode_request_count), 0)
		FROM usage_stats
		WHERE bucket >= ? AND bucket <= ?
		GROUP BY downstream_id, model
		ORDER BY `+totalTokenExpr(q, "")+` DESC
	`, fromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("aggregate stats: %w", err)
	}
	defer rows.Close()

	result := []UsageStatsRow{}
	for rows.Next() {
		var r UsageStatsRow
		if err := rows.Scan(&r.DownstreamID, &r.Model,
			&r.InputTokens, &r.OutputTokens,
			&r.CacheCreation, &r.CacheRead,
			&r.RequestCount, &r.CacheHitCount, &r.DecodeTokens, &r.DecodeDurationNS, &r.DecodeRequestCount); err != nil {
			return nil, err
		}
		r.CacheHitRate = cacheHitRateFor(r.InputTokens, r.CacheRead, r.CacheCreation)
		r.InputTokens = q.inputTokensForDisplay(r.InputTokens, r.CacheRead)
		r.Finalize()
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// AggregateByProvider returns per-downstream aggregates for the given time
// range, ordered by total tokens (input + output) descending. Unlike
// AggregateStats, this collapses every model in a downstream into a single
// row — it's the rollup used by the Dashboard's "Top Providers by Tokens"
// section.
//
// The query LEFT JOINs against the downstreams table so each row carries
// the human-friendly display name in addition to the unique id. Rows for
// downstreams that no longer exist (the downstreams row was deleted after
// the usage_stats row was written) fall back to DownstreamID for Name.
func (s *Store) AggregateByProvider(q StatsQuery) ([]ProviderStatsRow, error) {
	fromKey := bucketKey(q.From)
	toKey := bucketKey(q.To)
	rows, err := s.db.Query(`
		SELECT u.downstream_id,
		       COALESCE(d.name, u.downstream_id) AS display_name,
		       COALESCE(d.icon, ''),
		       COALESCE(SUM(u.input_tokens), 0),    COALESCE(SUM(u.output_tokens), 0),
		       COALESCE(SUM(u.cache_creation), 0),
		       COALESCE(SUM(u.cache_read), 0),
		       COALESCE(SUM(u.request_count), 0),
		       COALESCE(SUM(u.cache_hit_count), 0), COALESCE(SUM(u.decode_tokens), 0), COALESCE(SUM(u.decode_duration_ns), 0), COALESCE(SUM(u.decode_request_count), 0)
		FROM usage_stats u
		LEFT JOIN downstreams d ON d.id = u.downstream_id
		WHERE u.bucket >= ? AND u.bucket <= ?
		GROUP BY u.downstream_id
		ORDER BY `+totalTokenExpr(q, "u.")+` DESC
	`, fromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("aggregate by provider: %w", err)
	}
	defer rows.Close()

	result := []ProviderStatsRow{}
	for rows.Next() {
		var r ProviderStatsRow
		if err := rows.Scan(&r.DownstreamID, &r.Name, &r.Icon,
			&r.InputTokens, &r.OutputTokens,
			&r.CacheCreation, &r.CacheRead,
			&r.RequestCount, &r.CacheHitCount, &r.DecodeTokens, &r.DecodeDurationNS, &r.DecodeRequestCount); err != nil {
			return nil, err
		}
		r.CacheHitRate = cacheHitRateFor(r.InputTokens, r.CacheRead, r.CacheCreation)
		r.InputTokens = q.inputTokensForDisplay(r.InputTokens, r.CacheRead)
		r.Finalize()
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// AggregateByIP returns per-client-IP aggregates for the given time range,
// ordered by total tokens (input + output) descending. Unlike AggregateStats,
// this collapses every downstream/model for a client IP into a single row —
// it's the rollup used by the Dashboard's "Top IPs by Tokens" section.
func (s *Store) AggregateByIP(q StatsQuery) ([]IPStatsRow, error) {
	fromKey := bucketKey(q.From)
	toKey := bucketKey(q.To)
	rows, err := s.db.Query(`
		SELECT client_ip,
		       COALESCE(SUM(input_tokens), 0),    COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_creation), 0),
		       COALESCE(SUM(cache_read), 0),
		       COALESCE(SUM(request_count), 0),
		       COALESCE(SUM(cache_hit_count), 0)
		FROM ip_usage_stats
		WHERE bucket >= ? AND bucket <= ?
		GROUP BY client_ip
		ORDER BY `+totalTokenExpr(q, "")+` DESC
	`, fromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("aggregate by ip: %w", err)
	}
	defer rows.Close()

	result := []IPStatsRow{}
	for rows.Next() {
		var r IPStatsRow
		if err := rows.Scan(&r.ClientIP, &r.InputTokens, &r.OutputTokens,
			&r.CacheCreation, &r.CacheRead,
			&r.RequestCount, &r.CacheHitCount); err != nil {
			return nil, err
		}
		r.CacheHitRate = cacheHitRateFor(r.InputTokens, r.CacheRead, r.CacheCreation)
		r.InputTokens = q.inputTokensForDisplay(r.InputTokens, r.CacheRead)
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// TimeSeries returns bucketed totals for the given range.
//
// bucketSize is one of "hour", "day", "week" or "month". The label format
// matches: the canonical ISO8601 hour key, "YYYY-MM-DD" for a day, and the
// Monday and first-of-month dates for the coarser groupings. Weeks start on
// Monday, matching ISO-8601 and the calendar the heatmap draws.
func (s *Store) TimeSeries(q StatsQuery, bucketSize string) ([]TimeSeriesPoint, error) {
	fromKey := bucketKey(q.From)
	toKey := bucketKey(q.To)

	var groupExpr string
	switch bucketSize {
	case "day":
		groupExpr = `DATE(bucket)`
	case "week":
		// SQLite's %W starts the week on Monday, so subtracting the weekday
		// offset from the day gives that week's Monday.
		groupExpr = `DATE(bucket, '-' || ((CAST(STRFTIME('%w', bucket) AS INTEGER) + 6) % 7) || ' days')`
	case "month":
		groupExpr = `DATE(bucket, 'start of month')`
	default:
		groupExpr = `bucket`
	}

	query := `
		SELECT ` + groupExpr + ` AS ts,
		       COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(cache_read), 0), COALESCE(SUM(request_count), 0),
		       COALESCE(SUM(decode_tokens), 0), COALESCE(SUM(decode_duration_ns), 0), COALESCE(SUM(decode_request_count), 0)
		FROM usage_stats
		WHERE bucket >= ? AND bucket <= ?
		GROUP BY ts
		ORDER BY ts ASC
	`
	rows, err := s.db.Query(query, fromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("time series: %w", err)
	}
	defer rows.Close()

	result := []TimeSeriesPoint{}
	for rows.Next() {
		var p TimeSeriesPoint
		var cacheRead int64
		if err := rows.Scan(&p.Bucket, &p.InputTokens, &p.OutputTokens, &cacheRead, &p.RequestCount, &p.DecodeTokens, &p.DecodeDurationNS, &p.DecodeRequestCount); err != nil {
			return nil, err
		}
		p.InputTokens = q.inputTokensForDisplay(p.InputTokens, cacheRead)
		p.Finalize()
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// TotalStats returns the grand totals + computed cache hit rate for the time range.
// cacheHitRate is nil when no cache data exists in the range (frontend shows "N/A"
// or "—" depending on whether capture_payloads is enabled).
//
// The returned input total follows q.IncludeCacheInTotals, like every other
// stats query. The cache-hit-rate denominator is deliberately NOT affected: it
// always counts fresh input, cache reads and cache writes, because the rate is
// a property of the traffic rather than of how the Dashboard displays totals.
func (s *Store) TotalStats(q StatsQuery) (input, output, requests int64, cacheHitRate *float64, err error) {
	fromKey := bucketKey(q.From)
	toKey := bucketKey(q.To)
	var totalCacheRead, totalCacheCreation int64

	row := s.db.QueryRow(`
		SELECT COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(request_count), 0),
		       COALESCE(SUM(cache_read), 0),
		       COALESCE(SUM(cache_creation), 0)
		FROM usage_stats
		WHERE bucket >= ? AND bucket <= ?
	`, fromKey, toKey)
	if err := row.Scan(&input, &output, &requests, &totalCacheRead, &totalCacheCreation); err != nil {
		return 0, 0, 0, nil, fmt.Errorf("total stats: %w", err)
	}

	// Rate is computed from the fresh input BEFORE the cached part is folded
	// into the returned total, so changing the display setting cannot move the
	// percentage a user reads off the same screen.
	rate := cacheHitRateFor(input, totalCacheRead, totalCacheCreation)
	input = q.inputTokensForDisplay(input, totalCacheRead)
	return input, output, requests, rate, nil
}

// PurgeUsageStatsBefore deletes every usage_stats and ip_usage_stats row
// whose bucket key is strictly less than the given cutoff. The bucket key uses the same ISO8601
// hour format as the rest of the package, so callers should pass a value
// from bucketKey(t). Returns the number of rows deleted.
//
// The DELETE uses the idx_usage_bucket index so it does not require a
// full-table scan. Safe to run while the gateway is live — any concurrent
// INSERT ... ON CONFLICT from the flusher for newer buckets is unaffected.
func (s *Store) PurgeUsageStatsBefore(cutoff string) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM usage_stats WHERE bucket < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("purge usage stats before %q: %w", cutoff, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("purge usage stats rows affected: %w", err)
	}
	// Purge the per-IP rollup under the same retention window so
	// ip_usage_stats can never outlive usage_stats.
	res2, err := s.db.Exec(`DELETE FROM ip_usage_stats WHERE bucket < ?`, cutoff)
	if err != nil {
		return n, fmt.Errorf("purge ip usage stats before %q: %w", cutoff, err)
	}
	n2, err := res2.RowsAffected()
	if err != nil {
		return n, fmt.Errorf("purge ip usage stats rows affected: %w", err)
	}
	return n + n2, nil
}

// TotalDecodeStats returns summed decode metrics for a range.
func (s *Store) TotalDecodeStats(q StatsQuery) (DecodeStats, error) {
	var d DecodeStats
	err := s.db.QueryRow(`SELECT COALESCE(SUM(decode_tokens),0), COALESCE(SUM(decode_duration_ns),0), COALESCE(SUM(decode_request_count),0) FROM usage_stats WHERE bucket >= ? AND bucket <= ?`, bucketKey(q.From), bucketKey(q.To)).Scan(&d.DecodeTokens, &d.DecodeDurationNS, &d.DecodeRequestCount)
	if err != nil {
		return d, fmt.Errorf("total decode stats: %w", err)
	}
	d.Finalize()
	return d, nil
}
