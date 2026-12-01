package runner

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
)

func validatePatchSize(ctx context.Context, workDir, baseSHA, headSHA string) error {
	cmd := exec.CommandContext(ctx, "git", "diff", "--numstat", "-z", "--no-renames", "--no-ext-diff", baseSHA, headSHA, "--")
	cmd.Dir = workDir
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("count patch changes: %w", err)
	}
	files, changed := 0, 0
	for _, row := range bytes.Split(out, []byte{0}) {
		if len(row) == 0 {
			continue
		}
		fields := bytes.SplitN(row, []byte{9}, 3)
		if len(fields) != 3 {
			return fmt.Errorf("invalid git diff counter")
		}
		files++
		adds, errA := strconv.Atoi(string(fields[0]))
		deletes, errD := strconv.Atoi(string(fields[1]))
		if errA != nil || errD != nil {
			return fmt.Errorf("cannot measure a binary change against the per-subtask line limit")
		}
		changed += adds + deletes
	}
	if files > maxSubtaskFiles || changed > maxSubtaskLines {
		return fmt.Errorf("patch changes %d files and %d lines; maximum is %d files and %d lines per subtask",
			files, changed, maxSubtaskFiles, maxSubtaskLines)
	}
	return nil
}
