package store

import (
	"context"
	"errors"
	"time"

	"github.com/launchit/launchit/internal/pg"
)

// ---- log history ----------------------------------------------------------------

// LogLine is one line of container output.
type LogLine struct {
	At          time.Time `json:"at"`
	AppID       string    `json:"app_id"`
	ContainerID string    `json:"container_id"`
	Slot        int       `json:"slot"`
	Release     int       `json:"release"`
	Node        string    `json:"node"`
	Line        string    `json:"line"`
}

// MaxLogLine caps stored line length.
const MaxLogLine = 8192

// InsertLogs bulk-inserts lines with COPY. Lines for apps that no longer
// exist are dropped.
func (s *Store) InsertLogs(ctx context.Context, lines []LogLine) (int64, error) {
	if len(lines) == 0 {
		return 0, nil
	}
	ids := map[string]bool{}
	for _, l := range lines {
		ids[l.AppID] = true
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM apps WHERE id = ANY($1)`, keys(ids))
	if err != nil {
		return 0, err
	}
	exists := map[string]bool{}
	for rows.Next() {
		var id string
		rows.Scan(&id)
		exists[id] = true
	}
	data := make([][]any, 0, len(lines))
	for _, l := range lines {
		if !exists[l.AppID] {
			continue
		}
		if len(l.Line) > MaxLogLine {
			l.Line = l.Line[:MaxLogLine]
		}
		data = append(data, []any{l.At, l.AppID, l.ContainerID, l.Slot, l.Release, l.Node, l.Line})
	}
	return s.DB.CopyFrom(ctx, "log_lines", []string{"at", "app_id", "container_id", "slot", "release", "node", "line"}, data)
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// LogCursor returns, per container, the newest stored line from a node, so
// a restarted agent resumes shipping without gaps or duplicates.
func (s *Store) LogCursor(ctx context.Context, node string) (map[string]time.Time, error) {
	rows, err := s.DB.Query(ctx, `SELECT container_id, max(at) FROM log_lines
		WHERE node=$1 AND at > now() - interval '2 days' GROUP BY container_id`, node)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, nil
}

// LogQuery selects stored lines.
type LogQuery struct {
	AppID        string
	Since, Until time.Time
	Grep         string // case-insensitive substring
	Limit        int
}

// QueryLogs returns matching lines, oldest first (the newest Limit lines).
func (s *Store) QueryLogs(ctx context.Context, q LogQuery) ([]LogLine, error) {
	if q.Limit <= 0 || q.Limit > 50000 {
		q.Limit = 1000
	}
	if q.Until.IsZero() {
		q.Until = time.Now().Add(time.Minute)
	}
	rows, err := s.DB.Query(ctx, `SELECT at, app_id, container_id, slot, release, node, line FROM (
		SELECT * FROM log_lines WHERE app_id=$1 AND at >= $2 AND at <= $3
		  AND ($4 = '' OR strpos(lower(line), lower($4)) > 0)
		ORDER BY at DESC, id DESC LIMIT $5) t ORDER BY at, id`, q.AppID, q.Since, q.Until, q.Grep, q.Limit)
	if err != nil {
		return nil, err
	}
	var out []LogLine
	for rows.Next() {
		var l LogLine
		if err := rows.Scan(&l.At, &l.AppID, &l.ContainerID, &l.Slot, &l.Release, &l.Node, &l.Line); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, nil
}

// ---- metric history ---------------------------------------------------------------

// MetricPoint is one sample of an app's aggregate resource use.
type MetricPoint struct {
	At         time.Time `json:"at"`
	Running    float64   `json:"running"`
	CPUPercent float64   `json:"cpu_percent"`
	MemBytes   float64   `json:"mem_bytes"`
}

// RecordMetrics stores one per-minute sample per app from the latest agent
// reports (idempotent within a minute).
func (s *Store) RecordMetrics(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO metric_samples (at, app_id, running, cpu_percent, mem_bytes)
		SELECT date_trunc('minute', now()), a.id,
		       count(c.id) FILTER (WHERE c.actual_state='running'),
		       coalesce(sum(c.cpu_percent) FILTER (WHERE c.actual_state='running'), 0),
		       coalesce(sum(c.mem_bytes) FILTER (WHERE c.actual_state='running'), 0)
		FROM apps a LEFT JOIN containers c ON c.app_id=a.id AND c.desired_state='running'
		WHERE a.release > 0
		GROUP BY a.id
		ON CONFLICT (app_id, at) DO UPDATE SET running=EXCLUDED.running, cpu_percent=EXCLUDED.cpu_percent, mem_bytes=EXCLUDED.mem_bytes`)
	return err
}

// AppMetrics returns averaged samples since the given time, bucketed so
// that at most ~maxPoints points come back.
func (s *Store) AppMetrics(ctx context.Context, appID string, since time.Time, maxPoints int) ([]MetricPoint, error) {
	if maxPoints <= 0 {
		maxPoints = 240
	}
	step := time.Since(since) / time.Duration(maxPoints)
	if step < time.Minute {
		step = time.Minute
	}
	rows, err := s.DB.Query(ctx, `SELECT date_bin(make_interval(secs => $3), at, $2::timestamptz) b,
		avg(running)::float8, avg(cpu_percent)::float8, avg(mem_bytes)::float8
		FROM metric_samples WHERE app_id=$1 AND at >= $2 GROUP BY b ORDER BY b`, appID, since, step.Seconds())
	if err != nil {
		return nil, err
	}
	var out []MetricPoint
	for rows.Next() {
		var p MetricPoint
		if err := rows.Scan(&p.At, &p.Running, &p.CPUPercent, &p.MemBytes); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// PruneHistory applies retention to logs and metrics.
func (s *Store) PruneHistory(ctx context.Context, logs, metrics time.Duration) (int64, int64, error) {
	r1, err := s.DB.Exec(ctx, `DELETE FROM log_lines WHERE at < now() - make_interval(secs => $1)`, logs.Seconds())
	if err != nil {
		return 0, 0, err
	}
	r2, err := s.DB.Exec(ctx, `DELETE FROM metric_samples WHERE at < now() - make_interval(secs => $1)`, metrics.Seconds())
	return r1.RowsAffected, r2.RowsAffected, err
}

// ---- ACME certificate cache --------------------------------------------------------

func (s *Store) GetCert(ctx context.Context, key string) ([]byte, error) {
	var b []byte
	err := s.DB.QueryRow(ctx, `SELECT data FROM certs WHERE key=$1`, key).Scan(&b)
	if errors.Is(err, pg.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

func (s *Store) PutCert(ctx context.Context, key string, data []byte) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO certs (key, data) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET data=EXCLUDED.data, updated_at=now()`, key, data)
	return err
}

func (s *Store) DeleteCert(ctx context.Context, key string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM certs WHERE key=$1`, key)
	return err
}

// ---- network policy ------------------------------------------------------------------

// ProjectIPs maps each project name to the container IPs it owns
// (containers that should exist and have an address).
func (s *Store) ProjectIPs(ctx context.Context) (map[string][]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.name, c.ip FROM containers c JOIN apps a ON a.id=c.app_id JOIN projects p ON p.id=a.project_id
		WHERE c.ip <> '' ORDER BY p.name, c.ip`)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for rows.Next() {
		var p, ip string
		if err := rows.Scan(&p, &ip); err != nil {
			return nil, err
		}
		out[p] = append(out[p], ip)
	}
	return out, nil
}
