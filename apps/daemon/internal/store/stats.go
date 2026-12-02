package store

import (
	"context"
	"time"
)

type UsageStats struct {
	Repo       string `json:"repo"`
	Role       string `json:"role"`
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
	WorkerTokenShare      *float64     `json:"worker_token_share"`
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
		rows, err := tx.Query(`SELECT t.repo, r.role, r.backend, r.model,
			SUM(r.tokens_in), SUM(r.tokens_out), SUM(r.duration_ms)
			FROM run_history r JOIN tasks t ON t.id=r.task_id
			WHERE r.finished_at>=? AND r.role IN ('lead','worker','reviewer') GROUP BY t.repo,r.role,r.backend,r.model ORDER BY t.repo,r.role,r.backend,r.model`, ns(since))
		if err != nil {
			return err
		}
		defer rows.Close()
		var totalTokens int64
		var workerTokens int64
		for rows.Next() {
			var usage UsageStats
			if err := rows.Scan(&usage.Repo, &usage.Role, &usage.Backend, &usage.Model, &usage.TokensIn,
				&usage.TokensOut, &usage.DurationMS); err != nil {
				return err
			}
			tokens := usage.TokensIn + usage.TokensOut
			totalTokens += tokens
			if usage.Role == "worker" {
				workerTokens += tokens
			}
			result.AgentDurationMS += usage.DurationMS
			result.Usage = append(result.Usage, usage)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Measured worker token share reflects actual workload allocation only;
		// no hypothetical cost calibration is applied.
		if totalTokens > 0 {
			ratio := float64(workerTokens) / float64(totalTokens)
			result.WorkerTokenShare = &ratio
		}
		if result.AgentDurationMS > 0 {
			ratio := float64(result.HumanWaitMS) / float64(result.AgentDurationMS)
			result.HumanWaitToAgentRatio = &ratio
		}
		return nil
	})
	return result, err
}
