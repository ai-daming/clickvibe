package intakeagent

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

const summaryRepairTimeout = 5 * time.Minute

const summaryRepairHint = "\n\n[系统修正提示] 上一次输出不符合阶段二结果契约：要么不是恰好一个完整的 JSON 对象，要么缺少必填字段。请重新输出：可以只输出一个 JSON 对象，或在解释文字之后用一个独立成行的 ```clickvibe-result 围栏恰好包住这一个 JSON 对象，不得出现多个围栏或多个 JSON 对象；补齐缺失的必填字段（complete 需要 decision_message_id、decision_sender_open_id、完整 issue_draft，以及与已授权选择一致的 duplicate_choice 和 duplicate_issue）。已经明确的业务结论保持不变，不得新增或更改决定。"

type summaryInvoke func(ctx context.Context, hint string) ([]byte, error)

type repairableError struct{ cause error }

func (e repairableError) Error() string { return e.cause.Error() }
func (e repairableError) Unwrap() error { return e.cause }

func summaryRepairable(err error) bool {
	var mark repairableError
	return errors.As(err, &mark)
}

func runSummaryResult(ctx context.Context, invoke summaryInvoke, req Request) (Result, error) {
	out, err := invoke(ctx, "")
	if err != nil {
		return Result{}, err
	}
	res, err := parseSummaryResult(out)
	if err != nil {
		err = repairableError{err}
	} else if err = validatePhaseResult(res, req); err == nil {
		return res, nil
	}
	if !summaryRepairable(err) {
		return Result{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Result{}, ctxErr
	}
	rctx, cancel := context.WithTimeout(ctx, summaryRepairTimeout)
	defer cancel()
	out, err = invoke(rctx, summaryRepairHint)
	if err != nil {
		return Result{}, err
	}
	res, err = parseSummaryResult(out)
	if err != nil {
		return Result{}, err
	}
	if err := validatePhaseResult(res, req); err != nil {
		return Result{}, err
	}
	return res, nil
}

func runIntakeResult(ctx context.Context, run summaryInvoke, req Request) (Result, error) {
	if req.phase != phaseSummary {
		out, err := run(ctx, "")
		if err != nil {
			return Result{}, err
		}
		res, err := parseIntakePhaseResult(out, req.phase)
		if err != nil {
			return Result{}, err
		}
		if err := validatePhaseResult(res, req); err != nil {
			return Result{}, err
		}
		return res, nil
	}
	return runSummaryResult(ctx, run, req)
}

const clickvibeResultFence = "```clickvibe-result"

func parseSummaryResult(out []byte) (Result, error) {
	if !utf8.Valid(out) {
		return Result{}, errors.New("output is not valid UTF-8")
	}
	var res Result
	plainErr := parseBoundedJSON(out, &res)
	if plainErr == nil {
		return res, nil
	}
	res, fenceErr := parseClickvibeFenceResult(out)
	if fenceErr != nil {
		return Result{}, plainErr
	}
	return res, nil
}

func parseClickvibeFenceResult(out []byte) (Result, error) {
	text := strings.TrimSpace(stripANSI(string(out)))
	lines := strings.Split(text, "\n")
	var fences []int
	for idx, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fences = append(fences, idx)
		}
	}
	if len(fences) != 2 {
		return Result{}, errors.New("no result carrier")
	}
	if strings.TrimSpace(lines[fences[0]]) != clickvibeResultFence ||
		strings.TrimSpace(lines[fences[1]]) != "```" {
		return Result{}, errors.New("ambiguous result carrier")
	}
	var res Result
	if err := parseBoundedJSON([]byte(strings.Join(lines[fences[0]+1:fences[1]], "\n")), &res); err != nil {
		return Result{}, err
	}
	return res, nil
}
