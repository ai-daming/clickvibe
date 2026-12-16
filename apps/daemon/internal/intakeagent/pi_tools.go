package intakeagent

import (
	"encoding/json"
	"errors"
	"strings"
)

func addPiTools(argv []string, workDir string, tools []toolDefinition) ([]string, [2]string, error) {
	data, err := json.Marshal(tools)
	if err != nil {
		return argv, [2]string{}, errors.New("pi: encode intake tools")
	}

	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	joined := strings.Join(names, ",")

	env := [2]string{"CLICKVIBE_INTAKE_TOOLS", string(data)}
	for i := 0; i+1 < len(argv); i++ {
		switch {
		case argv[i] == "--tools":
			argv[i+1] += "," + joined
			return argv, env, nil
		case argv[i] == "--exclude-tools" && argv[i+1] == "*":
			argv[i], argv[i+1] = "--tools", joined
			return append(argv, "--extension", guardPath(workDir)), env, nil
		}
	}
	return argv, [2]string{}, errors.New("pi: unrecognized tool argv")
}
