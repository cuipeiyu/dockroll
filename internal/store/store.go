// Package store persists dockroll state (services, deployments) in SQLite.
package store

import (
	"database/sql"
	"encoding/json"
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
  image TEXT NOT NULL DEFAULT '',
  container_port INTEGER NOT NULL DEFAULT 0,
  health_path TEXT NOT NULL DEFAULT '',
  env TEXT NOT NULL DEFAULT '[]',
  volumes TEXT NOT NULL DEFAULT '[]',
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
	Image            string
	ContainerPort    int
	HealthPath       string
	Env              []string
	Volumes          []string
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
	Env           []string
	Volumes       []string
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

func encodeList(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

func decodeList(s string) []string {
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	if out == nil {
		out = []string{}
	}
	return out
}

func (s *Store) CreateServiceIfMissing(name string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO services(name, updated_at) VALUES(?, ?)`, name, now())
	return err
}

// ApplyServiceConfig stores per-service overrides from config.yaml.
func (s *Store) ApplyServiceConfig(name string, c ServiceConfig) error {
	if err := s.CreateServiceIfMissing(name); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE services SET container_port=?, health_path=?, env=?, volumes=?,
		canary_seconds=?, weight_new=?, weight_old=?, stop_timeout=?, updated_at=? WHERE name=?`,
		c.ContainerPort, c.HealthPath, encodeList(c.Env), encodeList(c.Volumes),
		c.CanarySeconds, c.WeightNew, c.WeightOld, c.StopTimeout, now(), name)
	return err
}

const serviceCols = `name, image, container_port, health_path, env, volumes, canary_seconds,
	weight_new, weight_old, stop_timeout, current_container, current_image, current_port, updated_at, workdir`

func scanService(sc interface{ Scan(...any) error }) (*Service, error) {
	var s Service
	var env, vols string
	err := sc.Scan(&s.Name, &s.Image, &s.ContainerPort, &s.HealthPath, &env, &vols, &s.CanarySeconds,
		&s.WeightNew, &s.WeightOld, &s.StopTimeout, &s.CurrentContainer, &s.CurrentImage, &s.CurrentPort, &s.UpdatedAt, &s.Workdir)
	if err != nil {
		return nil, err
	}
	s.Env = decodeList(env)
	s.Volumes = decodeList(vols)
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
