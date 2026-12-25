package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type Job struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Schedule    string    `json:"schedule"`
	Timezone    string    `json:"timezone"`
	Prompt      string    `json:"prompt"`
	Workspace   string    `json:"workspace"`
	Backend     string    `json:"backend"`
	Model       string    `json:"model,omitempty"`
	Permissions string    `json:"permissions"`
	SessionID   string    `json:"session_id,omitempty"`
	Enabled     bool      `json:"enabled"`
	NextRun     time.Time `json:"next_run,omitzero"`
	Failures    int       `json:"failures"`
	CreatedAt   time.Time `json:"created_at"`
}

// Run statuses.
const (
	RunRunning     = "running"
	RunOK          = "ok"
	RunFailed      = "failed"
	RunInterrupted = "interrupted"
)

type Run struct {
	ID           int64     `json:"id"`
	JobID        string    `json:"job_id"`
	ScheduledFor time.Time `json:"scheduled_for"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at,omitzero"`
	Status       string    `json:"status"`
	SessionID    string    `json:"session_id,omitempty"`
	Detail       string    `json:"detail,omitempty"`
}

const jobCols = "id,name,schedule,timezone,prompt,workspace,backend,model,permissions,session_id,enabled,next_run,failures,created_at"

func (s *Store) CreateJob(ctx context.Context, j Job) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO jobs("+jobCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?)",
		j.ID, j.Name, j.Schedule, j.Timezone, j.Prompt, j.Workspace, j.Backend, j.Model, j.Permissions, j.SessionID,
		j.Enabled, unix(j.NextRun), time.Now().Unix())
	return err
}

func (s *Store) jobs(ctx context.Context, tail string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+jobCols+" FROM jobs "+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		var j Job
		var next, created int64
		if err := rows.Scan(&j.ID, &j.Name, &j.Schedule, &j.Timezone, &j.Prompt, &j.Workspace, &j.Backend, &j.Model,
			&j.Permissions, &j.SessionID, &j.Enabled, &next, &j.Failures, &created); err != nil {
			return nil, err
		}
		j.NextRun, j.CreatedAt = fromUnix(next), fromUnix(created)
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) Jobs(ctx context.Context) ([]Job, error) { return s.jobs(ctx, "ORDER BY name") }

// Job finds a job by name or id.
func (s *Store) Job(ctx context.Context, ref string) (Job, error) {
	found, err := s.jobs(ctx, "WHERE name=?1 OR id=?1 ORDER BY name=?1 DESC LIMIT 1", ref)
	if err != nil {
		return Job{}, err
	}
	if len(found) == 0 {
		return Job{}, fmt.Errorf("job %q: %w", ref, ErrNotFound)
	}
	return found[0], nil
}

func (s *Store) DueJobs(ctx context.Context, now time.Time) ([]Job, error) {
	return s.jobs(ctx, "WHERE enabled=1 AND next_run>0 AND next_run<=? ORDER BY next_run", now.Unix())
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	return changed(s.db.ExecContext(ctx, "DELETE FROM jobs WHERE id=?", id))
}

func (s *Store) SetJobEnabled(ctx context.Context, id string, enabled bool, next time.Time) error {
	return changed(s.db.ExecContext(ctx, "UPDATE jobs SET enabled=?, next_run=?, failures=0 WHERE id=?", enabled, unix(next), id))
}

func (s *Store) PauseAllJobs(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE jobs SET enabled=0, next_run=0 WHERE enabled=1")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ErrBusy means the job already has an active run or its slot was already taken.
var ErrBusy = errors.New("job is already running or was claimed")

// ClaimRun atomically consumes the job's current slot, moves next_run forward
// and records a running row. Because the slot is consumed before any work
// starts, a crash loses a run rather than repeating one. A manual run passes
// the job's unchanged next_run as next.
func (s *Store) ClaimRun(ctx context.Context, j Job, next, now time.Time) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var active int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM job_runs WHERE job_id=? AND status='running'", j.ID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return ErrBusy
		}
		err := changed(tx.ExecContext(ctx, "UPDATE jobs SET next_run=? WHERE id=? AND next_run=?", unix(next), j.ID, unix(j.NextRun)))
		if errors.Is(err, ErrNotFound) {
			return ErrBusy
		}
		if err != nil {
			return err
		}
		scheduled := j.NextRun
		if scheduled.IsZero() || scheduled.After(now) {
			scheduled = now
		}
		return tx.QueryRowContext(ctx,
			"INSERT INTO job_runs(job_id,scheduled_for,started_at,status) VALUES(?,?,?,'running') RETURNING id",
			j.ID, scheduled.Unix(), now.Unix()).Scan(&id)
	})
	return id, err
}

// FinishRun closes a run. If it failed, notBefore delays the next run
// (backoff); it never brings it forward.
func (s *Store) FinishRun(ctx context.Context, run Run, notBefore time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.ExecContext(ctx, "UPDATE job_runs SET finished_at=?,status=?,session_id=?,detail=? WHERE id=?",
			unix(run.FinishedAt), run.Status, run.SessionID, run.Detail, run.ID)); err != nil {
			return err
		}
		switch run.Status {
		case RunOK:
			_, err := tx.ExecContext(ctx, "UPDATE jobs SET failures=0 WHERE id=?", run.JobID)
			return err
		case RunInterrupted:
			return nil // not the job's fault
		}
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET failures=failures+1,
			next_run=CASE WHEN next_run>0 THEN MAX(next_run,?) ELSE 0 END WHERE id=?`, unix(notBefore), run.JobID)
		return err
	})
}

// RunningRuns lists runs that are recorded as active, including ones whose
// process died.
func (s *Store) RunningRuns(ctx context.Context) ([]Run, error) {
	return s.runs(ctx, "WHERE status='running'")
}

// InterruptRun closes a run whose process died. It is not retried.
func (s *Store) InterruptRun(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE job_runs SET status='interrupted', finished_at=?, detail='the process stopped during this run' WHERE id=? AND status='running'", time.Now().Unix(), id)
	return err
}

// Runs returns a job's most recent runs, newest first.
func (s *Store) Runs(ctx context.Context, jobID string, limit int) ([]Run, error) {
	return s.runs(ctx, "WHERE job_id=? ORDER BY id DESC LIMIT ?", jobID, limit)
}

func (s *Store) runs(ctx context.Context, tail string, args ...any) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,job_id,scheduled_for,started_at,finished_at,status,session_id,detail
		FROM job_runs `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		var scheduled, started, finished int64
		if err := rows.Scan(&r.ID, &r.JobID, &scheduled, &started, &finished, &r.Status, &r.SessionID, &r.Detail); err != nil {
			return nil, err
		}
		r.ScheduledFor, r.StartedAt, r.FinishedAt = fromUnix(scheduled), fromUnix(started), fromUnix(finished)
		out = append(out, r)
	}
	return out, rows.Err()
}
