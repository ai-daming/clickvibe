package store

import (
	"context"
	"time"
)

type UsageStats struct {
	Repo       string `json:"repo"`
	Backend    string `json:"backend"`
	Model      string `json:"model"`
	TokensIn   int64  `json:"tokens_in"`
	TokensOut  int64  `json:"tokens_out"`
	DurationMS int64  `json:"duration_ms"`
}

type Statistics struct {
	From                  time.Time    `json:"from"`
	Throughput            int          `json:"throughput"`
	NoInterventionRate    float64      `json:"no_intervention_rate"`
	HumanWaitToAgentRatio *float64     `json:"human_wait_to_agent_ratio"`
	HumanWaitMS           int64        `json:"human_wait_ms"`
	AgentDurationMS       int64        `json:"agent_duration_ms"`
	AverageReviewRounds   float64      `json:"average_review_rounds"`
	Usage                 []UsageStats `json:"usage"`
}

func (s *Store) Statistics(ctx context.Context, since time.Time) (Statistics, error) {
	result := Statistics{From: since, Usage: []UsageStats{}}
	err := s.Change(ctx, func(tx *Tx) error {
		var noHuman int
		err := tx.QueryRow(`SELECT COUNT(*), COALESCE(AVG(review_rounds),0),
			COALESCE(SUM(NOT EXISTS(SELECT 1 FROM attentions a WHERE a.task_id=t.id)),0)
			FROM tasks t WHERE state='merged' AND updated_at>=?`, ns(since)).
			Scan(&result.Throughput, &result.AverageReviewRounds, &noHuman)
		if err != nil {
			return err
		}
		if result.Throughput > 0 {
			result.NoInterventionRate = float64(noHuman) / float64(result.Throughput)
		}
		err = tx.QueryRow(`SELECT COALESCE(SUM((resolved_at - MAX(created_at, ?)) / 1000000),0)
			FROM attentions WHERE status='resolved' AND resolved_at>=?`, ns(since), ns(since)).
			Scan(&result.HumanWaitMS)
		if err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT t.repo, r.backend, r.model, SUM(r.tokens_in),
			SUM(r.tokens_out), SUM(r.duration_ms) FROM task_runs r JOIN tasks t ON t.id=r.task_id
			WHERE r.finished_at>=? GROUP BY t.repo,r.backend,r.model ORDER BY t.repo,r.backend,r.model`, ns(since))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var usage UsageStats
			if err := rows.Scan(&usage.Repo, &usage.Backend, &usage.Model, &usage.TokensIn,
				&usage.TokensOut, &usage.DurationMS); err != nil {
				return err
			}
			result.AgentDurationMS += usage.DurationMS
			result.Usage = append(result.Usage, usage)
		}
		if result.AgentDurationMS > 0 {
			ratio := float64(result.HumanWaitMS) / float64(result.AgentDurationMS)
			result.HumanWaitToAgentRatio = &ratio
		}
		return rows.Err()
	})
	return result, err
}
