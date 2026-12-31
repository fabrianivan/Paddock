package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Event is one entry in a job's append-only log: a stage starting, a log line, something the agent
// did, a status change.
type Event struct {
	ID    int64          `json:"id"`
	JobID string         `json:"job_id"`
	TS    float64        `json:"ts"`
	Type  string         `json:"type"`
	Data  map[string]any `json:"data"`
}

// AddEvent appends an event to a job's log.
func (s *Store) AddEvent(ctx context.Context, jobID, typ string, data map[string]any) (*Event, error) {
	if data == nil {
		data = map[string]any{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	ts := s.Now()
	var id int64
	if err := s.queryRow(ctx, "INSERT INTO events (job_id, ts, type, data) VALUES (?, ?, ?, ?) RETURNING id", jobID, ts, typ, string(raw)).Scan(&id); err != nil {
		return nil, err
	}
	// what readers get back from the database: the data as JSON decoded it
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	return &Event{ID: id, JobID: jobID, TS: ts, Type: typ, Data: stored}, nil
}

func (s *Store) events(ctx context.Context, query string, args ...any) ([]*Event, error) {
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Event{}
	for rows.Next() {
		var e Event
		var data sql.NullString
		if err := rows.Scan(&e.ID, &e.JobID, &e.TS, &e.Type, &data); err != nil {
			return nil, err
		}
		if err := fromJSON(data, &e.Data); err != nil {
			return nil, err
		}
		if e.Data == nil {
			e.Data = map[string]any{}
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// Events returns a job's events after the one with id after, oldest first.
func (s *Store) Events(ctx context.Context, jobID string, after int64, limit int) ([]*Event, error) {
	return s.events(ctx, "SELECT id, job_id, ts, type, data FROM events WHERE job_id = ? AND id > ? ORDER BY id LIMIT ?", jobID, after, limit)
}

// EventsSince returns every job's events after the one with id after, oldest first.
func (s *Store) EventsSince(ctx context.Context, after int64, limit int) ([]*Event, error) {
	return s.events(ctx, "SELECT id, job_id, ts, type, data FROM events WHERE id > ? ORDER BY id LIMIT ?", after, limit)
}

// LastEventID is the id of the newest event (0 when there are none).
func (s *Store) LastEventID(ctx context.Context) (int64, error) {
	var id sql.NullInt64
	err := s.queryRow(ctx, "SELECT MAX(id) FROM events").Scan(&id)
	return id.Int64, err
}
