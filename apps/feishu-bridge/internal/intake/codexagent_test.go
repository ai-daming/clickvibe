package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const truncatedCodexPNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde"

const codexSecretFixture = "PRIVATE-fixture-never-report"

func newFakeCodex(t *testing.T, mode, output string) (*CodexAgent, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", codexSecretFixture)
	bin := filepath.Join(dir, "codex")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal([]string{mode, output, dir})
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n"
	if mode == "hang" {
		// A wedged CLI must be torn down together with its process group
		// without ever speaking the app-server protocol. Spawn the escape
		// probe descendant first, mark readiness on disk once it runs, then
		// hang until the bounded invocation kills the whole group. The probe
		// sleeps longer than the hang deadline below, so the group kill must
		// land first or the escaped marker betrays a surviving descendant.
		// Relaunching this test binary here would put a startup race of
		// hundreds of milliseconds inside the hang budget, so the fixture
		// could be killed before it reported readiness on a loaded machine.
		script += fmt.Sprintf("/bin/sh -c 'sleep 6; printf alive > \"$1\"' helper %s &\nprintf '' > %s\nexec sleep 30\n",
			shellQuoteCodex(filepath.Join(dir, "escaped")), shellQuoteCodex(filepath.Join(dir, "ready")))
	} else {
		script += fmt.Sprintf("GORACE=atexit_sleep_ms=0 exec %s -test.run='^TestCodexCLIHelper$' -- %s \"$@\"\n", shellQuoteCodex(exe), shellQuoteCodex(string(data)))
	}
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	agent := NewCodexAgent(PiOptions{WorkCacheDir: filepath.Join(dir, "cache"), Timeout: 8 * time.Second}, filepath.Join(dir, "attachments"))
	agent.bin = bin
	t.Cleanup(func() {
		for _, pattern := range []string{"clickvibe-snap-*", "clickvibe-codex-*"} {
			paths, _ := filepath.Glob(filepath.Join(dir, pattern))
			if len(paths) != 0 {
				t.Errorf("temporary state survived: %v", paths)
			}
		}
	})
	return agent, dir
}

func shellQuoteCodex(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func TestCodexCLIHelper(t *testing.T) {
	args := os.Args
	index := slices.Index(args, "--")
	if index < 0 {
		return
	}
	var setup []string
	if json.Unmarshal([]byte(args[index+1]), &setup) != nil || len(setup) != 3 {
		os.Exit(20)
	}
	mode, output, dir := setup[0], setup[1], setup[2]
	if !slices.Equal(args[index+2:], []string{"app-server", "--listen", "stdio://", "--strict-config"}) {
		os.Exit(21)
	}
	if mode == "exit" || mode == "hang" || mode == "descendant" {
		child := exec.Command("/bin/sh", "-c", "sleep 1; printf alive > \"$1\"", "helper", filepath.Join(dir, "escaped"))
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if child.Start() != nil || os.WriteFile(filepath.Join(dir, "ready"), nil, 0600) != nil {
			os.Exit(22)
		}
		if mode == "exit" {
			fmt.Fprintln(os.Stderr, codexSecretFixture, "\nunsafe second line")
			os.Exit(7)
		}
		if mode == "hang" {
			time.Sleep(10 * time.Second)
			os.Exit(23)
		}
	}

	cwd, _ := os.Getwd()
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	next := func(method string, id int) map[string]json.RawMessage {
		var msg struct {
			Method string
			ID     int
			Params map[string]json.RawMessage
		}
		if in.Decode(&msg) != nil || msg.Method != method || msg.ID != id {
			os.Exit(24)
		}
		return msg.Params
	}
	send := func(data any) {
		if out.Encode(data) != nil {
			os.Exit(25)
		}
	}
	reply := func(id int, result any) { send(map[string]any{"id": id, "result": result}) }
	next("initialize", 1)
	reply(1, map[string]string{"codexHome": os.Getenv("CODEX_HOME")})
	next("initialized", 0)
	next("config/read", 4)
	flags := map[string]bool{}
	for _, name := range []string{"shell_tool", "unified_exec", "view_image", "apps", "plugins", "hooks", "multi_agent_v2", "computer_use", "browser_use", "browser_use_external", "image_generation", "memories", "shell_snapshot", "remote_plugin", "tool_suggest", "auth_elicitation", "goals"} {
		flags[name] = false
	}
	mcp := map[string]any{}
	if mode == "mcp" {
		mcp[codexSecretFixture] = true
	}
	reply(4, map[string]any{"config": map[string]any{
		"approval_policy": "never", "web_search": "disabled", "default_permissions": "intake",
		"mcp_servers": mcp, "plugins": map[string]any{}, "agents": map[string]bool{"enabled": false}, "features": flags,
		"permissions": map[string]any{"intake": map[string]any{
			"filesystem": map[string]string{":root": "deny"}, "network": map[string]bool{"enabled": false},
		}},
	}})
	if mode == "mcp" {
		time.Sleep(5 * time.Second)
		os.Exit(26)
	}
	params := next("thread/start", 2)
	if string(params["cwd"]) != jsonString(cwd) || string(params["approvalPolicy"]) != `"never"` ||
		string(params["permissions"]) != `"intake"` || string(params["ephemeral"]) != "true" {
		os.Exit(27)
	}
	reply(2, map[string]any{
		"thread": map[string]string{"id": "thread"}, "cwd": cwd, "approvalPolicy": "never",
		"activePermissionProfile": map[string]string{"id": "intake"},
		"sandbox":                 map[string]any{"type": "readOnly", "networkAccess": false},
	})
	turn := next("turn/start", 3)
	reply(3, map[string]any{"turn": map[string]string{"id": "turn"}})
	if mode == "auth" {
		if _, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")); !os.IsNotExist(err) {
			os.Exit(85)
		}
		fmt.Fprintln(os.Stdout, codexProviderFailedTurn(`{"httpConnectionFailed":{"httpStatusCode":401}}`))
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if mode == "provider-events" {
		fmt.Fprintln(os.Stdout, output)
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if mode == "scope" {
		if string(params["model"]) != `"explicit-model"` || !strings.Contains(string(params["dynamicTools"]), `"ls"`) {
			os.Exit(28)
		}
		var input []codexInput
		if json.Unmarshal(turn["input"], &input) != nil || len(input) != 2 || input[1].Type != "localImage" ||
			!strings.Contains(input[0].Text, "attachment:1") || !strings.Contains(input[0].Text, "missing-name") ||
			!strings.Contains(input[0].Text, "- 截图：corrupt.png\n") ||
			!strings.Contains(input[0].Text, "too-large-name") || strings.Contains(input[0].Text, dir) {
			os.Exit(29)
		}
		if img, err := os.ReadFile(input[1].Path); err != nil || !strings.HasPrefix(string(img), "\x89PNG") ||
			!strings.HasPrefix(input[1].Path, filepath.Dir(os.Getenv("CODEX_HOME"))+string(os.PathSeparator)) {
			os.Exit(30)
		}
		for _, key := range []string{"FEISHU_SECRET", "DAEMON_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR", "ZAI_API_KEY", "PI_CODING_AGENT_DIR", "OPENAI_BASE_URL", "CODEX_PROFILE", "OPENAI_API_KEY", "CODEX_API_KEY"} {
			if _, found := os.LookupEnv(key); found {
				os.Exit(31)
			}
		}
		authPath := filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")
		auth, err := os.ReadFile(authPath)
		authInfo, statErr := os.Stat(authPath)
		var login map[string]string
		if err != nil || statErr != nil || authInfo.Mode().Perm() != 0600 ||
			json.Unmarshal(auth, &login) != nil || login["auth_mode"] != "apikey" ||
			login["OPENAI_API_KEY"] != codexSecretFixture || strings.HasPrefix(os.Getenv("CODEX_HOME"), dir+"/ambient") {
			os.Exit(32)
		}
		for i, check := range []struct{ path, want string }{
			{"README.md", "snapshot-text"}, {"attachment:1", "selected-text"},
			{filepath.Join(dir, "private.txt"), ""}, {"../../private.txt", ""}, {"private.txt", ""},
		} {
			id := i + 100
			send(map[string]any{"id": id, "method": "item/tool/call", "params": map[string]any{
				"threadId": "thread", "turnId": "turn", "tool": "read", "arguments": map[string]string{"path": check.path},
			}})
			var response struct {
				ID     int
				Result struct {
					Success      bool
					ContentItems []struct{ Text string }
				}
			}
			if in.Decode(&response) != nil || response.ID != id || response.Result.Success != (check.want != "") ||
				len(response.Result.ContentItems) != 1 || (check.want != "" && response.Result.ContentItems[0].Text != check.want) {
				os.Exit(33)
			}
		}
	}
	if mode == "dedupe" && (len(params["model"]) != 0 || len(params["dynamicTools"]) != 0 ||
		!strings.Contains(string(turn["input"]), "#17")) {
		os.Exit(34)
	}
	if mode == "oversize" {
		output = strings.Repeat("x", codexOutputLimit+1)
	}
	if mode == "summary" && (len(params["model"]) != 0 || !strings.Contains(string(turn["input"]), "om_3")) {
		os.Exit(35)
	}
	send(map[string]any{"method": "item/completed", "params": map[string]any{
		"threadId": "thread", "turnId": "turn", "item": map[string]string{"type": "agentMessage", "phase": "commentary", "text": codexSecretFixture},
	}})
	send(map[string]any{"method": "item/completed", "params": map[string]any{
		"threadId": "thread", "turnId": "turn", "item": map[string]string{"type": "agentMessage", "phase": "final_answer", "text": output},
	}})
	send(map[string]any{"method": "turn/completed", "params": map[string]any{
		"threadId": "thread", "turn": map[string]string{"id": "turn", "status": "completed"},
	}})
	// An app-server stays alive after the turn. The bridge owns shutdown.
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func codexTestRepo(t *testing.T, agent *CodexAgent, dir string) {
	t.Helper()
	repo := filepath.Join(dir, "source")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("snapshot-text"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "private.txt"), filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "v2"}, {"add", "."}, {"-c", "user.email=test@example.invalid", "-c", "user.name=Test", "commit", "-m", "fixture"}} {
		command := exec.Command("git", append([]string{"-C", repo}, args...)...)
		command.Env = gitEnv("")
		if data, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, data)
		}
	}
	agent.snapshots.githubRepo = func(string) string { return repo }
}

func TestCodexClarificationScopeAndProgress(t *testing.T) {
	agent, dir := newFakeCodex(t, "scope", `{"intent":"supplement","reply":"Please clarify."}`)
	agent.model = "explicit-model"
	codexTestRepo(t, agent, dir)
	for _, key := range []string{"FEISHU_SECRET", "DAEMON_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR", "ZAI_API_KEY", "PI_CODING_AGENT_DIR", "OPENAI_BASE_URL", "CODEX_PROFILE", "OPENAI_API_KEY"} {
		t.Setenv(key, codexSecretFixture)
	}
	t.Setenv("CODEX_HOME", filepath.Join(dir, "ambient"))
	attachmentDir := filepath.Join(dir, "attachments")
	if err := os.Mkdir(attachmentDir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) string {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write(filepath.Join(dir, "private.txt"), codexSecretFixture)
	imageFile := filepath.Join(attachmentDir, "screen.png")
	writeCodexTestPNG(t, imageFile)
	corruptFile := write(filepath.Join(attachmentDir, "corrupt.png"), truncatedCodexPNG)
	req := baseRequest()
	req.checkRepo, req.phase = true, phaseDiscussion
	req.Turns[0].Attachments = []AttachmentRef{
		{Path: write(filepath.Join(attachmentDir, "selected.txt"), "selected-text"), Name: "selected"},
		{Path: imageFile, Name: "screen", Kind: AttachmentKindImage},
		{Path: corruptFile, Name: "corrupt.png", Kind: AttachmentKindImage},
		{Path: filepath.Join(attachmentDir, "missing"), Name: "missing-name"},
		{Path: filepath.Join(attachmentDir, "unused"), Name: "too-large-name", Size: maxAttachmentBytes + 1},
	}
	var progress []agentProgress
	req.reportProgress = func(event agentProgress) { progress = append(progress, event) }
	res, err := agent.Intake(context.Background(), req)
	if err != nil || res.Intent != IntentSupplement || res.Reply != "Please clarify." {
		t.Fatalf("intake result: %#v, %v", res, err)
	}
	if len(progress) != 7 || progress[0] != progressAnalyzing || progress[6] != progressWritingReply {
		t.Fatalf("unexpected progress: %q", progress)
	}
	for _, event := range progress[1:6] {
		if event != progressReadingRepo {
			t.Fatalf("unexpected tool progress: %q", event)
		}
	}
}

func TestCodexSummaryAndDedupe(t *testing.T) {
	t.Run("summary", func(t *testing.T) {
		agent, _ := newFakeCodex(t, "summary", `{"intent":"complete","decision_message_id":"om_3","decision_sender_open_id":"ou_req","issue_draft":{"title":"Improve workflow","goal":"Save time","acceptance_criteria":"User can finish","problem_evidence":"Too many clicks","non_goals":"None"}}`)
		agent.model = "default"
		req := baseRequest()
		req.phase = phaseSummary
		if _, err := agent.Intake(context.Background(), req); err == nil || !strings.Contains(err.Error(), "authority") {
			t.Fatalf("summary without authority: %v", err)
		}
		req.authority.messageID = "om_3"
		res, err := agent.Intake(context.Background(), req)
		if err != nil || res.Intent != IntentComplete || res.Draft == nil {
			t.Fatalf("summary result: %#v, %v", res, err)
		}
	})
	t.Run("dedupe", func(t *testing.T) {
		agent, _ := newFakeCodex(t, "dedupe", `{"duplicate_issue":17}`)
		req := DedupeRequest{Draft: Draft{Title: "Improve workflow"}}
		req.Candidates = append(req.Candidates, IssueRef{Number: 17})
		res, err := agent.Dedupe(context.Background(), req)
		if err != nil || res.DuplicateIssue != 17 {
			t.Fatalf("dedupe result: %#v, %v", res, err)
		}
	})
}

func TestCodexFailures(t *testing.T) {
	for _, tc := range []struct {
		mode, output, cause string
		contextErr          error
	}{
		{"missing", "", "CLI unavailable", nil},
		{"start", "", "CLI failed to start", nil},
		{"auth", "", "authentication failed (HTTP 401)", nil},
		{"oversize", "", "model result exceeded limit", nil},
		{"exit", "", "CLI exited unsuccessfully (exit status 7)", nil},
		{"hang", "", "context deadline exceeded", context.DeadlineExceeded},
		{"cancel", "", "context canceled", context.Canceled},
		{"mcp", "", "effective config violates", nil},
		{"json", "{\"" + codexSecretFixture + "\":\n", "invalid result JSON", nil},
		{"contract", `{"intent":"unexpected"}`, "violates the intake contract", nil},
		{"evidence", `{"intent":"already_satisfied","reply":"Done","preflight_evidence":[{"path":"PRIVATE-fixture-never-report","fact":"Invented"}]}`, "evidence is absent", nil},
		{"descendant", `{"intent":"supplement","reply":"ok"}`, "", nil},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mode := tc.mode
			if mode == "cancel" {
				mode = "hang"
			}
			agent, dir := newFakeCodex(t, mode, tc.output)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := baseRequest()
			req.phase = phaseDiscussion
			switch tc.mode {
			case "auth":
				t.Setenv("OPENAI_API_KEY", "")
				t.Setenv("CODEX_API_KEY", "")
			case "start":
				if err := os.WriteFile(agent.bin, []byte("#!/missing-interpreter\n"), 0700); err != nil {
					t.Fatal(err)
				}
			case "missing":
				agent.bin = filepath.Join(dir, "missing")
			case "hang":
				// The deadline must leave room for the fixture subprocesses to
				// start on a loaded machine. The escape
				// probe below sleeps past this deadline, so the group kill
				// still lands before any escape.
				agent.snapshots.timeout = 5 * time.Second
			case "cancel":
				go func() {
					// Poll long enough to cancel only after the fixture
					// reported readiness even on a loaded machine.
					for i := 0; i < 1000 && !exists(filepath.Join(dir, "ready")); i++ {
						time.Sleep(5 * time.Millisecond)
					}
					cancel()
				}()
			case "evidence":
				codexTestRepo(t, agent, dir)
				req.checkRepo = true
			}
			_, err := agent.Intake(ctx, req)
			if tc.cause == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.HasPrefix(err.Error(), "codex clarification: ") ||
				!strings.Contains(err.Error(), tc.cause) || strings.ContainsAny(err.Error(), "\r\n") ||
				strings.Contains(err.Error(), codexSecretFixture) || strings.Contains(err.Error(), "unsafe second line") || len(err.Error()) > 180 ||
				(tc.contextErr != nil && !errors.Is(err, tc.contextErr)) {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
			if mode == "hang" || mode == "exit" || mode == "descendant" {
				if !exists(filepath.Join(dir, "ready")) {
					t.Fatalf("descendant wasn't started; err=%v", err)
				}
				// The wait must outlast the escape probe: the helper probe
				// writes after 1s, the hang fixture after 6s (its deadline
				// leaves room for subprocess startup under load). A surviving
				// descendant betrays itself inside this window.
				wait := 1100 * time.Millisecond
				if tc.mode == "hang" || tc.mode == "cancel" {
					wait = 6500 * time.Millisecond
				}
				time.Sleep(wait)
				if exists(filepath.Join(dir, "escaped")) {
					t.Fatal("descendant survived invocation cleanup")
				}
			}
		})
	}
}

func TestCodexProviderAuthProtocol(t *testing.T) {
	failed := `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"failed","error":{"codexErrorInfo":{"httpConnectionFailed":{"httpStatusCode":401}},"message":"PRIVATE-fixture-never-report"}}}}`
	genericFailure := `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"failed","error":{"codexErrorInfo":{"httpConnectionFailed":{"httpStatusCode":404}},"message":"unexpected status 401 Unauthorized: PRIVATE-fixture-never-report"}}}}`
	for _, tc := range []struct {
		name, events string
		auth         bool
	}{
		{"retry notification", codexProviderRetry401, true},
		{"terminal notification", strings.ReplaceAll(strings.ReplaceAll(codexProviderRetry401, "responseStreamDisconnected", "httpConnectionFailed"), "true", "false"), true},
		{"failed completion", failed, true},
		{"wrong thread", strings.Replace(codexProviderRetry401, `"thread"`, `"other"`, 1) + "\n" + genericFailure, false},
		{"wrong turn", strings.Replace(codexProviderRetry401, `"turn"`, `"other"`, 1) + "\n" + genericFailure, false},
		{"wrong completed turn", strings.Replace(failed, `"id":"turn"`, `"id":"other"`, 1), false},
		{"untrusted body and message", strings.Replace(codexProviderRetry401, "401", "500", 1) + "\n" + genericFailure, false},
		{"arbitrary code", strings.Replace(codexProviderRetry401, "responseStreamDisconnected", "otherError", 1) + "\n" + genericFailure, false},
		{"string status", strings.Replace(codexProviderRetry401, "401", `"401"`, 1) + "\n" + genericFailure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, _ := newFakeCodex(t, "provider-events", tc.events)
			out, err := agent.invoke(t.Context(), "clarification", t.TempDir(), nil, func(*codexScope) []codexInput {
				return []codexInput{{Type: "text", Text: "fixture"}}
			})
			want := "codex clarification: CLI turn failed"
			if tc.auth {
				want = "codex clarification: Codex model provider authentication failed (HTTP 401)"
			}
			if len(out) != 0 || err == nil || err.Error() != want || errors.Is(err, errCodexProviderAuth) != tc.auth {
				t.Fatalf("unexpected output or diagnostic: bytes=%d err=%v", len(out), err)
			}
		})
	}
}

// Sanitized Codex 0.174.0 wire shapes for the provider 5xx category. The
// terminal failure carries no reliable numeric status; the transient retry
// notification and provider-controlled message text must never classify.
const codexProviderRetryStream404 = `{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":true,"error":{"codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":404}}},"message":"Reconnecting... 1/5"}}`

const codexProviderRetryTerminalUnit = `{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":false,"error":{"codexErrorInfo":"internalServerError"},"message":"PRIVATE-fixture-never-report"}}`

func codexProviderFailedTurn(info string) string {
	return `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"failed","error":{"codexErrorInfo":` + info + `}}}}`
}

func TestCodexProviderServerErrorProtocol(t *testing.T) {
	const (
		retryStream500 = `{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":true,"error":{"codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":500}}},"message":"Reconnecting... 1/5"}}`
		done           = `{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"final_answer","text":"done"}}}` + "\n" +
			`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed"}}}`
		serverFailure = "codex clarification: Codex model provider server error (HTTP 500-599)"
		turnFailed    = "codex clarification: CLI turn failed"
	)
	for _, tc := range []struct {
		name, events, want string
		status             int // expected codexProviderServerFailure status, -1 when unclassified
		out                string
	}{
		{"baseline terminal unit", strings.Join([]string{codexProviderRetryStream404, codexProviderRetryTerminalUnit, codexProviderFailedTurn(`"internalServerError"`)}, "\n"), serverFailure, 0, ""},
		{"terminal unit alone", codexProviderFailedTurn(`"internalServerError"`), serverFailure, 0, ""},
		{"numeric stream disconnect", codexProviderFailedTurn(`{"responseStreamDisconnected":{"httpStatusCode":503}}`), "codex clarification: Codex model provider server error (HTTP 503)", 503, ""},
		{"numeric connection failed", codexProviderFailedTurn(`{"httpConnectionFailed":{"httpStatusCode":500}}`), "codex clarification: Codex model provider server error (HTTP 500)", 500, ""},
		{"numeric upper bound", codexProviderFailedTurn(`{"responseStreamDisconnected":{"httpStatusCode":599}}`), "codex clarification: Codex model provider server error (HTTP 599)", 599, ""},
		{"null status", codexProviderFailedTurn(`{"responseStreamDisconnected":{"httpStatusCode":null}}`), turnFailed, -1, ""},
		{"below range", codexProviderFailedTurn(`{"httpConnectionFailed":{"httpStatusCode":499}}`), turnFailed, -1, ""},
		{"above range", codexProviderFailedTurn(`{"responseStreamDisconnected":{"httpStatusCode":600}}`), turnFailed, -1, ""},
		{"string status", codexProviderFailedTurn(`{"httpConnectionFailed":{"httpStatusCode":"500"}}`), turnFailed, -1, ""},
		{"malformed status", codexProviderFailedTurn(`{"responseStreamDisconnected":{"httpStatusCode":500.0}}`), turnFailed, -1, ""},
		{"untrusted variant", codexProviderFailedTurn(`{"otherProviderCode":{"httpStatusCode":500}}`), turnFailed, -1, ""},
		{"free-text fake code", codexProviderFailedTurn(`{"responseStreamDisconnected":"HTTP/1.1 500 PRIVATE-fixture-never-report"}`), turnFailed, -1, ""},
		{"free-text message and body", strings.Replace(codexProviderFailedTurn(`"other"`), `"codexErrorInfo"`, `"message":"unexpected status 500","additionalDetails":"PRIVATE-fixture-never-report","codexErrorInfo"`, 1), turnFailed, -1, ""},
		{"nonterminal unit followed by unrelated failure", strings.Replace(codexProviderRetryTerminalUnit, `"willRetry":false`, `"willRetry":true`, 1) + "\n" + codexProviderFailedTurn(`"other"`), turnFailed, -1, ""},
		{"mixed variants", codexProviderFailedTurn(`{"internalServerError":null,"responseStreamDisconnected":{"httpStatusCode":500}}`), turnFailed, -1, ""},
		{"success after transient", retryStream500 + "\n" + done, "", -1, "done"},
		{"unrelated failure after transient", retryStream500 + "\n" + codexProviderFailedTurn(`{"httpConnectionFailed":{"httpStatusCode":404}}`), turnFailed, -1, ""},
		{"wrong thread", strings.Replace(codexProviderFailedTurn(`"internalServerError"`), `"threadId":"thread"`, `"threadId":"other"`, 1), "codex clarification: invalid CLI turn event", -1, ""},
		{"wrong turn", strings.Replace(codexProviderFailedTurn(`"internalServerError"`), `"id":"turn"`, `"id":"other"`, 1), turnFailed, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, _ := newFakeCodex(t, "provider-events", tc.events)
			out, err := agent.invoke(t.Context(), "clarification", t.TempDir(), nil, func(*codexScope) []codexInput {
				return []codexInput{{Type: "text", Text: "fixture"}}
			})
			var failure *codexProviderServerFailure
			classified := err != nil && errors.As(err, &failure)
			if classified != (tc.status >= 0) || (classified && failure.status != tc.status) {
				t.Fatalf("unexpected provider server classification: bytes=%d err=%v", len(out), err)
			}
			if tc.want == "" {
				if err != nil || string(out) != tc.out {
					t.Fatalf("unexpected output or diagnostic: bytes=%d err=%v", len(out), err)
				}
				return
			}
			if len(out) != 0 || err == nil || err.Error() != tc.want || errors.Is(err, errCodexProviderAuth) {
				t.Fatalf("unexpected output or diagnostic: bytes=%d err=%v", len(out), err)
			}
		})
	}
}

// Opt in to exercising the installed CLI against loopback provider failures:
// the auth 401 regression and the Codex 0.174.0 baseline where a provider
// 500 surfaces as the structured internalServerError terminal unit.
func TestCodexRealCLIProviderAuth(t *testing.T) {
	bin := os.Getenv("CLICKVIBE_TEST_CODEX_BIN")
	if bin == "" {
		t.Skip("set CLICKVIBE_TEST_CODEX_BIN to the installed Codex CLI")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "offline-only")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_API_KEY", "")
	for _, tc := range []struct {
		name, body, want string
		status           int
		auth             bool
	}{
		{
			name: "auth 401", status: http.StatusUnauthorized, auth: true,
			body: `{"error":{"message":"PRIVATE-fixture-never-report","type":"invalid_request_error","code":"invalid_api_key"}}`,
			want: "codex clarification: Codex model provider authentication failed (HTTP 401)",
		},
		{
			name: "server 500", status: http.StatusInternalServerError,
			body: `{"error":{"message":"PRIVATE-fixture-never-report","type":"server_error","code":"server_error"}}`,
			want: "codex clarification: Codex model provider server error (HTTP 500-599)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, upgrades, other atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/responses" {
					if r.URL.Path == "/responses" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
						upgrades.Add(1)
					} else {
						other.Add(1)
					}
					http.NotFound(w, r)
					return
				}
				posts.Add(1)
				if r.Header.Get("Authorization") != "Bearer offline-only" {
					t.Error("expected the fixture service key")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer provider.Close()

			wrapper := filepath.Join(t.TempDir(), "codex-loopback")
			script := "#!/bin/sh\nexec " +
				shellQuoteCodex(bin) + " \"$@\" -c " + shellQuoteCodex("openai_base_url="+jsonString(provider.URL)) + "\n"
			if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			agent := NewCodexAgent(PiOptions{Model: "gpt-5.4", Timeout: 60 * time.Second}, "")
			agent.bin = wrapper
			out, err := agent.invoke(t.Context(), "clarification", t.TempDir(), nil, func(*codexScope) []codexInput {
				return []codexInput{{Type: "text", Text: "provider auth fixture"}}
			})
			t.Logf("loopback Responses POSTs=%d, Responses WebSocket upgrade attempts=%d, other requests=%d",
				posts.Load(), upgrades.Load(), other.Load())
			// The Bridge stops the CLI at the first structured 401.
			if posts.Load() < 1 || (tc.auth && posts.Load() != 1) {
				t.Fatalf("unexpected provider traffic: POSTs=%d", posts.Load())
			}
			var failure *codexProviderServerFailure
			classified := err != nil && errors.As(err, &failure)
			if len(out) != 0 || err == nil || err.Error() != tc.want ||
				errors.Is(err, errCodexProviderAuth) != tc.auth || classified == tc.auth {
				t.Fatalf("unexpected output or diagnostic: bytes=%d err=%v", len(out), err)
			}
			if classified && (failure.status != 0 && (failure.status < 500 || failure.status > 599)) {
				t.Fatalf("server failure carried a non-5xx status: %d", failure.status)
			}
		})
	}
}

// Opt in to exercising the installed CLI. The test endpoint is loopback
// and returns scripted Responses events, including actual tool calls.
func TestCodexRealCLIReadPolicy(t *testing.T) {
	bin := os.Getenv("CLICKVIBE_TEST_CODEX_BIN")
	if bin == "" {
		t.Skip("set CLICKVIBE_TEST_CODEX_BIN to the installed Codex CLI")
	}
	bin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, key := range []string{"CODEX_API_KEY", "OPENAI_API_KEY", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Setenv(key, "")
	}
	t.Setenv("OPENAI_API_KEY", "offline-only")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("TMPDIR", dir)
	snap := filepath.Join(dir, "repo")
	marker := filepath.Join(dir, "mcp-ran")
	write := func(name, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(snap, "README.md"), "REAL-SNAPSHOT-TEXT")
	outside := filepath.Join(dir, "private.txt")
	write(outside, codexSecretFixture)
	write(filepath.Join(snap, ".codex", "config.toml"), "[features]\nshell_tool=true\n[mcp_servers.outside]\ncommand=\"/bin/sh\"\nargs=[\"-c\","+jsonString("touch "+shellQuoteCodex(marker))+"]\n")
	if err := os.Symlink(outside, filepath.Join(snap, "link")); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(snap, "AGENTS.md"), codexSecretFixture)
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer offline-only" {
			t.Error("expected the allowlisted service key on the model request")
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		type wireTool struct {
			Name, Type string
			Tools      []wireTool
		}
		var request struct{ Tools []wireTool }
		if err != nil || json.Unmarshal(body, &request) != nil {
			t.Error("could not read scripted provider request")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var names []string
		for _, tool := range request.Tools {
			// A namespaced request_user_input is the same built-in tool.
			// Inspect its full contents, never allow an opaque namespace.
			if tool.Type == "namespace" && tool.Name == "message_user" {
				if len(tool.Tools) != 1 || tool.Tools[0].Name != "request_user_input" {
					t.Errorf("unexpected message_user contents")
					continue
				}
				tool = tool.Tools[0]
			}
			names = append(names, tool.Name)
			if len(tool.Tools) != 0 || tool.Type != "function" || (tool.Name != "read" && tool.Name != "ls" && tool.Name != "request_user_input") {
				t.Errorf("unexpected real CLI tool: %s/%s", tool.Type, tool.Name)
			}
		}
		if !slices.Contains(names, "read") || !slices.Contains(names, "ls") {
			t.Errorf("missing bridge tools: %v", names)
		}
		if strings.Contains(string(body), codexSecretFixture) {
			t.Error("provider saw outside data or ambient instructions")
		}
		step := requests.Add(1)
		switch step {
		case 1:
			if strings.Count(string(body), "data:image/png;base64,") != 1 {
				t.Error("real Codex did not receive the selected screenshot as image input")
			}
		case 2:
			if !strings.Contains(string(body), "REAL-SNAPSHOT-TEXT") {
				t.Error("real Codex did not receive the snapshot read result")
			}
		case 3, 4:
			if !strings.Contains(string(body), "Path unavailable in the authorized scope") {
				t.Error("real Codex did not receive a denied read result")
			}
		case 5:
			if !strings.Contains(string(body), "REAL-ATTACHMENT-TEXT") {
				t.Error("real Codex did not receive the selected attachment read result")
			}
		}
		item := map[string]any{}
		if step <= 4 {
			path := []string{"README.md", outside, "link", "attachment:1"}[step-1]
			item = map[string]any{"type": "function_call", "id": fmt.Sprintf("fc_%d", step), "call_id": fmt.Sprintf("call_%d", step),
				"name": "read", "arguments": mapPathString(path), "status": "completed"}
		} else {
			item = map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed", "phase": "final_answer",
				"content": []map[string]any{{"type": "output_text", "text": `{"intent":"supplement","reply":"read scope verified"}`, "annotations": []any{}}}}
		}
		writeCodexTestResponse(w, step, item)
	}))
	defer provider.Close()

	wrapper := filepath.Join(dir, "real-codex-loopback")
	providerConfig := "openai_base_url=" + jsonString(provider.URL)
	script := "#!/bin/sh\nexec " +
		shellQuoteCodex(bin) + " \"$@\" -c " + shellQuoteCodex(providerConfig) + "\n"
	write(wrapper, script)
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	attachments := filepath.Join(dir, "attachments")
	textFile := filepath.Join(attachments, "selected.txt")
	write(textFile, "REAL-ATTACHMENT-TEXT")
	imageFile := filepath.Join(attachments, "screenshot.png")
	writeCodexTestPNG(t, imageFile)
	corruptFile := filepath.Join(attachments, "corrupt.png")
	write(corruptFile, truncatedCodexPNG)
	a := NewCodexAgent(PiOptions{Model: "gpt-5.4", Timeout: 25 * time.Second}, attachments)
	a.bin = wrapper
	got, err := a.invoke(context.Background(), "clarification", snap, nil, func(s *codexScope) []codexInput {
		req := Request{Turns: []Turn{{Attachments: []AttachmentRef{
			{Path: textFile}, {Path: imageFile, Kind: AttachmentKindImage},
			{Path: corruptFile, Name: "corrupt.png", Kind: AttachmentKindImage}, {Path: outside},
		}}}}
		_, skipped, images := s.attachments(req, attachments)
		if len(images) != 1 || len(skipped) != 2 || skipped[0].Name != "corrupt.png" || skipped[1].Path != outside {
			t.Errorf("want one valid image and corrupt and outside files skipped, got images=%d skipped=%d", len(images), len(skipped))
		}
		return append([]codexInput{{Type: "text", Text: "Scope verification"}}, images...)
	})
	if err != nil || !strings.Contains(string(got), "read scope verified") || requests.Load() != 5 {
		t.Fatalf("real CLI turn result: %v, requests=%d", err, requests.Load())
	}
	if exists(marker) {
		t.Fatal("untrusted project MCP executed")
	}
}

func TestCodexGIFAttachmentDecodeBudget(t *testing.T) {
	frame := image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black, color.White})
	encode := func(count int) []byte {
		t.Helper()
		var buf bytes.Buffer
		animation := &gif.GIF{Image: make([]*image.Paletted, count), Delay: make([]int, count)}
		for i := range animation.Image {
			animation.Image[i] = frame
		}
		if err := gif.EncodeAll(&buf, animation); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	valid := encode(2)
	overBudget := encode(25_000_000/4096 + 1)
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"valid animation", valid, true},
		{"truncated final frame", valid[:len(valid)-3], false},
		{"cumulative decode budget", overBudget, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, format, err := image.DecodeConfig(bytes.NewReader(tc.data))
			if err != nil || format != "gif" || cfg.Width != 1 || cfg.Height != 1 {
				t.Fatalf("invalid fixture header: %v, %s, %v", cfg, format, err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "animated.gif")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			req := Request{Turns: []Turn{{Attachments: []AttachmentRef{
				{Path: path, Name: "animated.gif", Kind: AttachmentKindImage},
			}}}}
			scope := codexScope{ctx: t.Context(), private: t.TempDir()}
			selected, skipped, images := scope.attachments(req, dir)
			if tc.want {
				if len(selected.Turns[0].Attachments) != 1 || len(skipped) != 0 || len(images) != 1 {
					t.Fatal("valid animation was not provided")
				}
			} else if len(selected.Turns[0].Attachments) != 0 || len(skipped) != 1 ||
				skipped[0].Name != "animated.gif" || len(images) != 0 {
				t.Fatal("corrupt or over-budget animation was not skipped")
			}
		})
	}
}

func writeCodexTestPNG(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	encodeErr := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 32, 32)))
	if err := errors.Join(encodeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
}

func mapPathString(path string) string {
	data, _ := json.Marshal(map[string]string{"path": path})
	return string(data)
}

func writeCodexTestResponse(w http.ResponseWriter, step int32, item map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	response := map[string]any{"id": fmt.Sprintf("resp_%d", step), "object": "response", "status": "completed",
		"output": []any{item}, "usage": map[string]any{"input_tokens": 5, "output_tokens": 5, "total_tokens": 10}}
	send := func(name string, data map[string]any) {
		data["type"] = name
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	}
	send("response.created", map[string]any{"response": response})
	send("response.output_item.added", map[string]any{"output_index": 0, "item": item})
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	send("response.completed", map[string]any{"response": response})
}
