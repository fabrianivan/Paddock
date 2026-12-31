package store

import (
	"context"
	"database/sql"
	"strings"

	"github.com/code-alchemica/alchemica/internal/pystr"
)

// RecordLocalUsage records what the agent reported spending in one run (personal mode, where no
// LLM proxy meters the calls), so spend reports and budgets work there too.
func (s *Store) RecordLocalUsage(ctx context.Context, jobID, userID, workspace, model string, costUSD float64) error {
	if costUSD <= 0 {
		return nil
	}
	_, err := s.exec(ctx, "INSERT INTO usage (job_id, key_id, user_id, workspace, model, cost_usd, at) VALUES (?, 'local', ?, ?, ?, ?, ?)",
		jobID, userID, workspace, model, costUSD, s.Now())
	return err
}

// JobSpent is what a job's model calls cost.
func (s *Store) JobSpent(ctx context.Context, jobID string) (float64, error) {
	var total sql.NullFloat64
	err := s.queryRow(ctx, "SELECT SUM(cost_usd) FROM usage WHERE job_id = ?", jobID).Scan(&total)
	return total.Float64, err
}

// UsageFilter narrows spend to a time span (Until 0: open-ended), a person, and companies (nil:
// all of them).
type UsageFilter struct {
	Since, Until float64
	UserID       string
	Workspaces   []string
}

func (f UsageFilter) where() (string, []any) {
	conds, args := []string{"at >= ?"}, []any{f.Since}
	if f.Until != 0 {
		conds, args = append(conds, "at < ?"), append(args, f.Until)
	}
	if f.UserID != "" {
		conds, args = append(conds, "user_id = ?"), append(args, f.UserID)
	}
	if f.Workspaces != nil {
		if len(f.Workspaces) == 0 {
			conds = append(conds, "1 = 0")
		} else {
			var ids []any
			for _, w := range f.Workspaces {
				ids = append(ids, w, pystr.Lower(w))
			}
			marks := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
			conds = append(conds, "(workspace IN ("+marks+") OR lower(workspace) IN ("+marks+"))")
			args = append(append(args, ids...), ids...)
		}
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// Spent is the total cost in the filter's span.
func (s *Store) Spent(ctx context.Context, f UsageFilter) (float64, error) {
	where, args := f.where()
	var total sql.NullFloat64
	err := s.queryRow(ctx, "SELECT SUM(cost_usd) FROM usage"+where, args...).Scan(&total)
	return total.Float64, err
}

// Spend is the usage totals of one group.
type Spend struct {
	Cost   float64 `json:"cost"`
	Calls  int64   `json:"calls"`
	Input  int64   `json:"input"`
	Output int64   `json:"output"`
}

// SpendBy totals usage grouped by "user_id", "workspace" or "model".
func (s *Store) SpendBy(ctx context.Context, column string, f UsageFilter) (map[string]Spend, error) {
	switch column {
	case "user_id", "workspace", "model":
	default:
		return nil, sqlColumnError(column)
	}
	where, args := f.where()
	rows, err := s.query(ctx, "SELECT "+column+", SUM(cost_usd), COUNT(*), SUM(input_tokens + cache_write_tokens + cache_read_tokens), "+
		"SUM(output_tokens) FROM usage"+where+" GROUP BY "+column, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Spend{}
	for rows.Next() {
		var key string
		var cost sql.NullFloat64
		var calls, in, outTokens sql.NullInt64
		if err := rows.Scan(&key, &cost, &calls, &in, &outTokens); err != nil {
			return nil, err
		}
		out[key] = Spend{Cost: cost.Float64, Calls: calls.Int64, Input: in.Int64, Output: outTokens.Int64}
	}
	return out, rows.Err()
}

// DailySpend totals cost per UTC day (Unix seconds / 86400).
func (s *Store) DailySpend(ctx context.Context, f UsageFilter) (map[int64]float64, error) {
	f.UserID = ""
	where, args := f.where()
	day := "CAST(at AS INTEGER) / 86400"
	if s.postgres {
		day = "FLOOR(at / 86400)::BIGINT"
	}
	rows, err := s.query(ctx, "SELECT "+day+" AS day, SUM(cost_usd) FROM usage"+where+" GROUP BY day", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]float64{}
	for rows.Next() {
		var d int64
		var cost sql.NullFloat64
		if err := rows.Scan(&d, &cost); err != nil {
			return nil, err
		}
		out[d] = cost.Float64
	}
	return out, rows.Err()
}

type sqlColumnError string

func (e sqlColumnError) Error() string { return "can't group spend by " + string(e) }
