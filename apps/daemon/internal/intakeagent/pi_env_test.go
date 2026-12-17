package intakeagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiNativeModelCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	for _, name := range []string{
		"MY_CUSTOM_KEY", "ANOTHER_KEY", "UNREFERENCED_API_KEY", "ESCAPED_KEY", "COMMAND_KEY",
		"GH_TOKEN", "GH_CONFIG_DIR", "GITHUB_TOKEN", "CLICKVIBE_DAEMON_TOKEN", "FEISHU_APP_SECRET",
	} {
		t.Setenv(name, "fixture")
	}
	dir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const models = `{"providers":{
		"mine":{"apiKey":"${MY_CUSTOM_KEY}"},
		"other":{"apiKey":"$ANOTHER_KEY"},
		"escaped":{"apiKey":"$$ESCAPED_KEY"},
		"command":{"apiKey":"!echo $COMMAND_KEY"},
		"gh":{"apiKey":"$GH_TOKEN"},
		"gh-dir":{"apiKey":"$GH_CONFIG_DIR"},
		"github":{"apiKey":"$GITHUB_TOKEN"},
		"daemon":{"apiKey":"$CLICKVIBE_DAEMON_TOKEN"},
		"feishu":{"apiKey":"$FEISHU_APP_SECRET"}
	}}`
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"default", "mine/fixture"} {
		p := NewPiAgent(PiOptions{Model: model})
		count := map[string]int{}
		for _, entry := range p.piEnv(nil) {
			name, _, _ := strings.Cut(entry, "=")
			count[name]++
		}
		if count["MY_CUSTOM_KEY"] != 1 || (count["ANOTHER_KEY"] == 1) != (model == "default") {
			t.Errorf("%s: Pi did not inherit the chosen native provider credentials", model)
		}
		for _, name := range []string{"UNREFERENCED_API_KEY", "ESCAPED_KEY", "COMMAND_KEY", "GH_TOKEN", "GH_CONFIG_DIR", "GITHUB_TOKEN", "CLICKVIBE_DAEMON_TOKEN", "FEISHU_APP_SECRET"} {
			if count[name] != 0 {
				t.Errorf("%s: unexpected environment variable %s", model, name)
			}
		}
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, entry := range NewPiAgent(PiOptions{}).piEnv(nil) {
		if strings.HasPrefix(entry, "MY_CUSTOM_KEY=") {
			t.Fatal("malformed native settings reused a previous key")
		}
	}
}
