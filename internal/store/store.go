// Package store persists dockroll state (services, deployments) in SQLite.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS services (
  name TEXT PRIMARY KEY,
  container_port INTEGER NOT NULL DEFAULT 0,
  health_path TEXT NOT NULL DEFAULT '',
  canary_seconds INTEGER NOT NULL DEFAULT 0,
  weight_new INTEGER NOT NULL DEFAULT 0,
  weight_old INTEGER NOT NULL DEFAULT 0,
  stop_timeout INTEGER NOT NULL DEFAULT 0,
  current_container TEXT NOT NULL DEFAULT '',
  current_image TEXT NOT NULL DEFAULT '',
  current_port INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL DEFAULT '',
  workdir TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS deployments (
  id TEXT PRIMARY KEY,
  service TEXT NOT NULL,
  image TEXT NOT NULL,
  status TEXT NOT NULL,
  step TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_deployments_created ON deployments(created_at);
CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'queued',
  step TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  payload TEXT NOT NULL DEFAULT '',
  result TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
CREATE TABLE IF NOT EXISTS service_releases (
  id TEXT PRIMARY KEY,
  submission_id TEXT NOT NULL UNIQUE,
  bundle_id TEXT NOT NULL,
  service TEXT NOT NULL,
  image TEXT NOT NULL,
  status TEXT NOT NULL,
  step TEXT NOT NULL DEFAULT '',
  current_attempt INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_service_releases_service ON service_releases(service, created_at);
CREATE TABLE IF NOT EXISTS service_release_attempts (
  id TEXT PRIMARY KEY,
  release_id TEXT NOT NULL,
  number INTEGER NOT NULL,
  status TEXT NOT NULL,
  step TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  job_id TEXT NOT NULL DEFAULT '',
  task_id TEXT NOT NULL,
  created_at TEXT NOT NULL,
  started_at TEXT NOT NULL DEFAULT '',
  finished_at TEXT NOT NULL DEFAULT '',
  UNIQUE(release_id, number),
  FOREIGN KEY(release_id) REFERENCES service_releases(id) ON DELETE CASCADE
);
`

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("db path is empty")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := ensureColumn(db, "services", "workdir", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// ensureColumn adds a column to an existing table when upgrading older DBs.
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	_, err = db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, ddl))
	return err
}

func (s *Store) Close() error { return s.db.Close() }

type Service struct {
	Name             string
	ContainerPort    int
	HealthPath       string
	CanarySeconds    int
	WeightNew        int
	WeightOld        int
	StopTimeout      int
	CurrentContainer string
	CurrentImage     string
	CurrentPort      int
	UpdatedAt        string
	Workdir          string
}

// ServiceConfig is the per-service override set (from config.yaml).
type ServiceConfig struct {
	ContainerPort int
	HealthPath    string
	CanarySeconds int
	WeightNew     int
	WeightOld     int
	StopTimeout   int
}

type Deployment struct {
	ID         string `json:"job_id"`
	Service    string `json:"service"`
	Image      string `json:"image"`
	Status     string `json:"status"`
	Step       string `json:"step"`
	Error      string `json:"error,omitempty"`
	CreatedAt  string `json:"created_at"`
	FinishedAt string `json:"finished_at,omitempty"`
}

func (s *Store) CreateServiceIfMissing(name string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO services(name, updated_at) VALUES(?, ?)`, name, now())
	return err
}

// ApplyServiceConfig stores per-service overrides from config.yaml. It leaves
// updated_at alone (that column records deployment activity, not config
// reloads) and skips the write when every override already matches.
func (s *Store) ApplyServiceConfig(name string, c ServiceConfig) error {
	if err := s.CreateServiceIfMissing(name); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE services SET container_port=?, health_path=?, canary_seconds=?,
		weight_new=?, weight_old=?, stop_timeout=?
		WHERE name=? AND (container_port<>? OR health_path<>? OR canary_seconds<>?
			OR weight_new<>? OR weight_old<>? OR stop_timeout<>?)`,
		c.ContainerPort, c.HealthPath, c.CanarySeconds, c.WeightNew, c.WeightOld, c.StopTimeout,
		name,
		c.ContainerPort, c.HealthPath, c.CanarySeconds, c.WeightNew, c.WeightOld, c.StopTimeout)
	return err
}

const serviceCols = `name, container_port, health_path, canary_seconds,
	weight_new, weight_old, stop_timeout, current_container, current_image, current_port, updated_at, workdir`

func scanService(sc interface{ Scan(...any) error }) (*Service, error) {
	var s Service
	err := sc.Scan(&s.Name, &s.ContainerPort, &s.HealthPath, &s.CanarySeconds,
		&s.WeightNew, &s.WeightOld, &s.StopTimeout, &s.CurrentContainer, &s.CurrentImage, &s.CurrentPort, &s.UpdatedAt, &s.Workdir)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (s *Store) GetService(name string) (*Service, error) {
	row := s.db.QueryRow(`SELECT `+serviceCols+` FROM services WHERE name=?`, name)
	svc, err := scanService(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return svc, err
}

func (s *Store) ListServices() ([]Service, error) {
	rows, err := s.db.Query(`SELECT ` + serviceCols + ` FROM services ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Service
	for rows.Next() {
		svc, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *svc)
	}
	return out, rows.Err()
}

func (s *Store) SetServiceWorkdir(name, dir string) error {
	_, err := s.db.Exec(`UPDATE services SET workdir=?, updated_at=? WHERE name=?`, dir, now(), name)
	return err
}

func (s *Store) SetServiceCurrent(name, container, image string, port int) error {
	_, err := s.db.Exec(`UPDATE services SET current_container=?, current_image=?, current_port=?, updated_at=? WHERE name=?`,
		container, image, port, now(), name)
	return err
}

func (s *Store) CreateDeployment(id, service, image string) error {
	_, err := s.db.Exec(`INSERT INTO deployments(id, service, image, status, step, created_at) VALUES(?,?,?,?,?,?)`,
		id, service, image, "queued", "queued", now())
	return err
}

func (s *Store) UpdateDeployment(id, status, step, errMsg string) error {
	_, err := s.db.Exec(`UPDATE deployments SET status=?, step=?, error=? WHERE id=?`, status, step, errMsg, id)
	return err
}

func (s *Store) FinishDeployment(id, status, step, errMsg string) error {
	_, err := s.db.Exec(`UPDATE deployments SET status=?, step=?, error=?, finished_at=? WHERE id=?`,
		status, step, errMsg, now(), id)
	return err
}

func (s *Store) GetDeployment(id string) (*Deployment, error) {
	var d Deployment
	err := s.db.QueryRow(`SELECT id, service, image, status, step, error, created_at, finished_at FROM deployments WHERE id=?`, id).
		Scan(&d.ID, &d.Service, &d.Image, &d.Status, &d.Step, &d.Error, &d.CreatedAt, &d.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *Store) MarkInterruptedDeployments() error {
	_, err := s.db.Exec(`UPDATE deployments SET status='failed', error=?, step='interrupted', finished_at=? WHERE status IN ('queued','running')`,
		"interrupted by daemon restart", now())
	return err
}

// Task is one entry in the serial background task queue shared by deploy and
// nginx config apply jobs.
type Task struct {
	ID         string `json:"task_id"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	Step       string `json:"step"`
	Error      string `json:"error,omitempty"`
	Payload    string `json:"payload,omitempty"`
	Result     string `json:"result,omitempty"`
	CreatedAt  string `json:"created_at"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// ServiceRelease is one user-requested deployment of a service.
type ServiceRelease struct {
	ID         string `json:"release_id"`
	Service    string `json:"service"`
	BundleID   string `json:"bundle_id"`
	Status     string `json:"status"`
	Image      string `json:"image"`
	Step       string `json:"step"`
	Error      string `json:"error,omitempty"`
	JobID      string `json:"job_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	Attempt    int    `json:"attempt"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// CreateServiceReleaseWithTask atomically records a deployment release and
// queues its internal worker task. Repeated submission IDs return the
// existing release when they identify the same bundle and service.
func (s *Store) CreateServiceReleaseWithTask(submissionID, bundleID, service, image, releaseID, attemptID, taskID, payload string) (*ServiceRelease, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	var existingID, existingBundle, existingService, existingImage string
	err = tx.QueryRow(`SELECT id, bundle_id, service, image FROM service_releases WHERE submission_id=?`, submissionID).
		Scan(&existingID, &existingBundle, &existingService, &existingImage)
	if err == nil {
		if existingBundle != bundleID || existingService != service || existingImage != image {
			return nil, false, errors.New("submission id was already used for a different service or bundle")
		}
		release, err := getServiceRelease(tx, existingID)
		return release, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}

	created := now()
	if _, err := tx.Exec(`INSERT INTO service_releases
		(id, submission_id, bundle_id, service, image, status, step, current_attempt, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		releaseID, submissionID, bundleID, service, image, "queued", "queued", 1, created, created); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`INSERT INTO service_release_attempts
		(id, release_id, number, status, step, task_id, created_at)
		VALUES(?,?,?,?,?,?,?)`,
		attemptID, releaseID, 1, "queued", "queued", taskID, created); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(`INSERT INTO tasks(id, kind, status, step, payload, created_at)
		VALUES(?,?,?,?,?,?)`,
		taskID, "deploy", "queued", "queued", payload, created); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	release, err := s.GetServiceRelease(releaseID)
	return release, true, err
}

// GetServiceReleaseBySubmission returns the release for an idempotent push.
func (s *Store) GetServiceReleaseBySubmission(submissionID string) (*ServiceRelease, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM service_releases WHERE submission_id=?`, submissionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetServiceRelease(id)
}

// GetServiceRelease returns one release and its current attempt.
func (s *Store) GetServiceRelease(id string) (*ServiceRelease, error) {
	release, err := getServiceRelease(s.db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return release, err
}

// RetryableReleaseBundleIDs returns bundles for active releases and the latest
// failed terminal release per service, unless a later terminal release succeeded.
func (s *Store) RetryableReleaseBundleIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT bundle_id FROM service_releases
		WHERE status IN ('queued','running')
		UNION
		SELECT bundle_id FROM (
		SELECT bundle_id, status,
			ROW_NUMBER() OVER (PARTITION BY service ORDER BY created_at DESC, rowid DESC) AS position
		FROM service_releases
		WHERE status IN ('succeeded','failed','interrupted')
	) WHERE position=1 AND status IN ('failed','interrupted')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func getServiceRelease(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, id string) (*ServiceRelease, error) {
	var release ServiceRelease
	err := q.QueryRow(`SELECT r.id, r.service, r.bundle_id, r.status, r.image, a.step, a.error,
		a.job_id, a.task_id, r.current_attempt, r.created_at, r.updated_at, r.finished_at
		FROM service_releases r JOIN service_release_attempts a
		ON a.release_id=r.id AND a.number=r.current_attempt
		WHERE r.id=?`, id).Scan(
		&release.ID, &release.Service, &release.BundleID, &release.Status, &release.Image, &release.Step,
		&release.Error, &release.JobID, &release.TaskID, &release.Attempt, &release.CreatedAt,
		&release.UpdatedAt, &release.FinishedAt)
	return &release, err
}

// UpdateServiceReleaseAttempt updates the current attempt and its release view.
func (s *Store) UpdateServiceReleaseAttempt(releaseID, attemptID, status, step, errMsg, jobID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	updated := now()
	terminal := status == "succeeded" || status == "failed" || status == "interrupted" || status == "canceled"
	finished := ""
	if terminal {
		finished = updated
	}
	res, err := tx.Exec(`UPDATE service_release_attempts SET status=?, step=?, error=?,
		job_id=CASE WHEN ?='' THEN job_id ELSE ? END,
		started_at=CASE WHEN ?='running' AND started_at='' THEN ? ELSE started_at END,
		finished_at=CASE WHEN ? THEN ? ELSE finished_at END
		WHERE id=? AND release_id=?`,
		status, step, errMsg, jobID, jobID, status, updated, terminal, finished, attemptID, releaseID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	_, err = tx.Exec(`UPDATE service_releases SET status=?, step=?, updated_at=?,
		finished_at=CASE WHEN ? THEN ? ELSE '' END
		WHERE id=? AND current_attempt=(SELECT number FROM service_release_attempts WHERE id=?)`,
		status, step, updated, terminal, finished, releaseID, attemptID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// MarkInterruptedServiceReleases marks running attempts left by a daemon
// restart without automatically replaying operations that may have side effects.
func (s *Store) MarkInterruptedServiceReleases() error {
	updated := now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE service_release_attempts SET status='interrupted',
		step='interrupted', error='interrupted by daemon restart', finished_at=?
		WHERE status='running' OR (status='queued' AND task_id IN
		(SELECT id FROM tasks WHERE status='failed'))`, updated); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE service_releases SET status='interrupted',
		step='interrupted', updated_at=?, finished_at=?
		WHERE status='running' OR (status='queued' AND id IN (
			SELECT a.release_id FROM service_release_attempts a
			JOIN tasks t ON t.id=a.task_id
			JOIN service_releases r ON r.id=a.release_id
			WHERE a.status='interrupted' AND t.status='failed'
			AND a.number=r.current_attempt
		))`, updated, updated); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateTask inserts a queued task.
func (s *Store) CreateTask(id, kind, payload string) error {
	_, err := s.db.Exec(`INSERT INTO tasks(id, kind, status, step, payload, created_at) VALUES(?,?,?,?,?,?)`,
		id, kind, "queued", "queued", payload, now())
	return err
}

// NextQueuedTask returns the oldest queued task, or nil when the queue is idle.
func (s *Store) NextQueuedTask() (*Task, error) {
	row := s.db.QueryRow(`SELECT id, kind, status, step, error, payload, result, created_at, finished_at
		FROM tasks WHERE status='queued' ORDER BY rowid LIMIT 1`)
	return scanTask(row)
}

// ClaimTask atomically moves a queued task to running.
func (s *Store) ClaimTask(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE tasks SET status='running', step='running' WHERE id=? AND status='queued'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) UpdateTaskStep(id, step, errMsg string) error {
	_, err := s.db.Exec(`UPDATE tasks SET step=?, error=? WHERE id=?`, step, errMsg, id)
	return err
}

func (s *Store) FinishTask(id, status, step, errMsg string) error {
	_, err := s.db.Exec(`UPDATE tasks SET status=?, step=?, error=?, finished_at=? WHERE id=?`,
		status, step, errMsg, now(), id)
	return err
}

func (s *Store) GetTask(id string) (*Task, error) {
	row := s.db.QueryRow(`SELECT id, kind, status, step, error, payload, result, created_at, finished_at FROM tasks WHERE id=?`, id)
	return scanTask(row)
}

// SetTaskResult records a result reference (e.g. the deployment job id) on a
// task. It is kept when FinishTask marks the task done.
func (s *Store) SetTaskResult(id, result string) error {
	_, err := s.db.Exec(`UPDATE tasks SET result=? WHERE id=?`, result, id)
	return err
}

// ActiveTaskCount returns the number of queued or running tasks.
func (s *Store) ActiveTaskCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE status IN ('queued','running')`).Scan(&n)
	return n, err
}

// ListTasks returns the newest tasks first (limited).
func (s *Store) ListTasks(limit int) ([]Task, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT id, kind, status, step, error, payload, result, created_at, finished_at
		FROM tasks ORDER BY rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Kind, &t.Status, &t.Step, &t.Error, &t.Payload, &t.Result, &t.CreatedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// FailRunningTasks marks tasks left running by a daemon crash as failed.
func (s *Store) FailRunningTasks() error {
	_, err := s.db.Exec(`UPDATE tasks SET status='failed', step='interrupted', error=?, finished_at=? WHERE status='running'`,
		"interrupted by daemon restart", now())
	return err
}

// QueuedTasks returns tasks waiting to run, oldest first.
func (s *Store) QueuedTasks() ([]Task, error) {
	return s.tasksByStatus("status='queued'")
}

// ActiveTasks returns queued or running tasks, oldest first.
func (s *Store) ActiveTasks() ([]Task, error) {
	return s.tasksByStatus("status IN ('queued','running')")
}

func (s *Store) tasksByStatus(where string) ([]Task, error) {
	rows, err := s.db.Query(`SELECT id, kind, status, step, error, payload, result, created_at, finished_at
		FROM tasks WHERE ` + where + ` ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Kind, &t.Status, &t.Step, &t.Error, &t.Payload, &t.Result, &t.CreatedAt, &t.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func scanTask(row interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Kind, &t.Status, &t.Step, &t.Error, &t.Payload, &t.Result, &t.CreatedAt, &t.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ListActiveDeployments returns jobs that are queued or running.
func (s *Store) ListActiveDeployments() ([]Deployment, error) {
	rows, err := s.db.Query(`SELECT id, service, image, status, step, error, created_at, finished_at
		FROM deployments WHERE status IN ('queued','running') ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Deployment{}
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(&d.ID, &d.Service, &d.Image, &d.Status, &d.Step, &d.Error, &d.CreatedAt, &d.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
