package server

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/consolepath"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const execPath = "/api/v1/exec/"

func matches(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
func (s *Server) Handler(secret, user, password string, desk http.Handler, extraSecrets ...string) http.Handler {
	mux := http.NewServeMux()
	// Issue #1193: the node-authenticated credential operations channel.
	// The intake class rides the wiring contract that extraSecrets[0] is the
	// configured CV_INTAKE_TOKEN (empty = no Intake); the master material for
	// the derived credential-ID key is the Server's own secret, which itself
	// never leaves this derivation. Both routes answer no-store and never
	// touch the console gate, ordinary heartbeats, agent context or logs.
	intakeToken := opsIntakeToken(extraSecrets)
	mux.HandleFunc(p.CredentialBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		s.serveCredentialBootstrap(w, r, secret, intakeToken)
	})
	mux.HandleFunc(p.CredentialReportPath, func(w http.ResponseWriter, r *http.Request) {
		s.serveCredentialReport(w, r, secret, intakeToken)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		// The liveness probe stays reachable and method-bound on its own
		// route: with the console open by default a non-GET probe can never
		// fall through to the desk.
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET required", http.StatusMethodNotAllowed)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc(execPath, func(w http.ResponseWriter, r *http.Request) {
		if secret == "" || !matches(r.Header.Get("Authorization"), "Bearer "+secret) {
			http.Error(w, "execution authentication required", 401)
			return
		}
		key := r.Header.Get("X-ClickVibe-Claim")
		op := strings.TrimPrefix(r.URL.Path, execPath)
		log := w.(*requestLog)
		log.route = execPath + op
		if key != "" {
			log.secrets = append([]string{key}, log.secrets...)
			if j, err := s.current(key, false); err == nil {
				log.job(j)
			}
		}
		if op == "artifact" {
			s.execArtifact(w, r, key)
			return
		}
		// A verification lease (#828) is never an issue claim: it authorizes
		// only the read-only fetch of the exact bound candidate through the
		// Git Smart HTTP channel.
		if lease := r.Header.Get(p.PlatformVerifyLeaseHeader); lease != "" {
			switch op {
			case p.ExecGitPath + "info/refs", p.ExecGitPath + "git-upload-pack":
				log.route = execPath + op
				s.execGitVerify(w, r, lease, op)
				return
			}
		}
		switch op {
		case p.ExecGitPath + "info/refs", p.ExecGitPath + "git-upload-pack":
			s.execGitRead(w, r, key, op)
			return
		case p.ExecBundlePath:
			s.execGitBundle(w, r, key)
			return
		case p.ExecVerifyPath:
			s.execVerify(w, r)
			return
		}
		if r.Method != "POST" {
			http.Error(w, "POST required", 405)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		decode := func(dst any) error {
			if err := dec.Decode(dst); err != nil {
				return errors.New("invalid execution request")
			}
			if dec.Decode(new(any)) != io.EOF {
				return errors.New("trailing payload")
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		var response any = struct{}{}
		var e error
		switch op {
		case p.PlatformVerifyRequestPath:
			var v p.PlatformVerifyRequest
			if e = decode(&v); e == nil {
				response, e = s.platformVerifyRequest(ctx, key, v)
			}
		case p.PlatformVerifyQueryPath:
			var v p.PlatformVerifyQuery
			if e = decode(&v); e == nil {
				response, e = s.platformVerifyQuery(ctx, key, v)
			}
		case p.PlatformVerifyClaimPath:
			var v p.PlatformVerifyClaimPoll
			if e = decode(&v); e == nil {
				var c p.PlatformVerifyClaim
				c, e = s.platformVerifyClaim(ctx, v, requestRunner(r, log.secrets))
				if e == nil && c.Lease == "" {
					w.WriteHeader(204)
					return
				}
				response = c
			}
		case p.PlatformVerifyReceiptPath:
			var v p.PlatformVerifyReceipt
			if e = decode(&v); e == nil {
				response, e = s.platformVerifyReceipt(ctx, r.Header.Get(p.PlatformVerifyLeaseHeader), v)
			}
		case p.ClaimAny, p.ClaimQueue, p.ClaimWork:
			// (#1133) The claim derives its delivery-driving context from the
			// server lifecycle, never the poll request: a Runner poll
			// connection's timeout or disconnect must not cancel an in-flight
			// resolvePending/land chain mid-merge. The server's own shutdown
			// cancels it; the timeout keeps one poll's work bounded.
			claimCtx, cancelClaim := context.WithTimeout(s.lifecycleContext(), 30*time.Minute)
			defer cancelClaim()
			ctx = claimCtx
			// The optional poll body (#1025): an empty body or JSON null is a
			// poll without observations — the exact form older Runners send —
			// and any other body must be exactly one ClaimPoll value.
			var poll p.ClaimPoll
			if err := dec.Decode(&poll); err != nil && !errors.Is(err, io.EOF) {
				e = errors.New("invalid claim poll")
			} else if dec.Decode(new(any)) != io.EOF {
				e = errors.New("trailing payload")
			}
			if e == nil {
				var j p.Job
				runner := requestRunner(r, log.secrets)
				ctx = context.WithValue(ctx, claimRunnerKey{}, runner)
				ctx = claimContext(ctx, r.Header.Get(p.ClaimPlatformHeader))
				// The optional poll body's environment observation (#1025):
				// an absent body decodes as null and stays absent; an invalid
				// observation is ignored entirely — it never fails a claim,
				// degrades the machine identity or invents a fact.
				if poll.EnvObservation.Valid() {
					obs := *poll.EnvObservation
					ctx = context.WithValue(ctx, claimObservationKey{}, &obs)
				}
				// The #1027 projection and in-place re-verify judge the live
				// machine facts from these authenticated polls: recorded only,
				// never gating, and bounded by the poll liveness window.
				s.observeClaimEnv(ctx, runner.id)
				if op != p.ClaimQueue && r.Header.Get(p.ProgressCapabilityHeader) == p.ProgressFormatV2 {
					ctx = context.WithValue(ctx, claimProgressFormatKey{}, p.ProgressFormatV2)
				}
				j, e = s.claim(ctx, op)
				if e == nil && j.Claim == "" {
					w.WriteHeader(204)
					return
				}
				j.Project.Path = "" // The checkout belongs exclusively to the Server.
				response = j
				if j.Claim != "" {
					log.job(j)
				}
			}
		case "base":
			response, e = s.base(ctx, key)
		case "platforms":
			if _, e = s.current(key, false); e == nil {
				response = s.onlinePlatforms()
			}
		case "comments":
			response, e = s.comments(ctx, key)
		case "issue":
			response, e = s.issue(ctx, key)
		case "material":
			// #556: 建单后接手人解析正文获准引用的唯一入口：受 claim 与
			// 工单正文双重约束，只回获准定位的片段，不开放原会话或完整附件。
			var v materialRead
			if e = decode(&v); e == nil {
				response, e = s.evidence(ctx, key, v)
			}
		case "spec":
			var v string
			if e = decode(&v); e == nil {
				e = s.recordSpec(ctx, key, r.URL.Query().Get("digest"), v)
			}
		case "proposal":
			response, e = s.pendingProposal(ctx, key)
		case "withdraw-proposal":
			var id string
			if e = decode(&id); e == nil {
				e = s.withdrawProposal(ctx, key, id)
			}
		case "propose":
			var v p.Proposal
			if e = decode(&v); e == nil {
				e = s.proposeBody(ctx, key, v)
			}
		case "review":
			var v p.Review
			if e = decode(&v); e == nil {
				e = s.recordRound(ctx, key, v)
			}
		case "artifacts":
			var q p.ArchivedArtifactQuery
			if e = decode(&q); e == nil {
				response, e = s.listIssueArtifacts(ctx, key, q)
			}
		case "reviews":
			response, e = s.reviewRounds(ctx, key)
		case "comment":
			var v p.Comment
			if e = decode(&v); e == nil {
				v.NeedsInput = r.URL.Query().Get("needs_input") == "1"
				e = s.leadComment(ctx, key, v)
			}
		case "feedback":
			response, e = s.feedback(ctx, key)
		case "tick":
			// The renewal is the whole contract and happens first: any
			// optional snapshot body is parsed best-effort afterwards and
			// can never fail a tick the lease already answered. The Runner's
			// synchronous registration push (?bind=1) updates only the
			// claim's member identity binding, never the displayed snapshot.
			if e = s.tick(ctx, key, requestRunner(r, log.secrets)); e == nil {
				if r.URL.Query().Get("bind") == "1" {
					s.bindSnapshot(key, r.Body, secret, password)
				} else {
					s.setSnapshot(key, r.Body, secret, password)
				}
			}
		case "heartbeat":
			var v p.RunnerSnapshot
			if e = decode(&v); e == nil {
				v.Name = p.RunnerName(v.Name, log.secrets...)
				e = s.heartbeat(v, secret, password)
			}
		case "heartbeat-capabilities":
			var v p.RunnerSnapshot
			if e = decode(&v); e == nil {
				v.Name = p.RunnerName(v.Name, log.secrets...)
				e = s.heartbeatCapabilities(v, secret, password)
			}
		case "heartbeat-paths":
			// Issue #1082: the custom-path contract rides its own operation,
			// because the heartbeat-capabilities request decodes strictly and
			// the path contract needs a response body. The Runner posts its
			// snapshot (with the optional remote-path report) and the answer
			// carries the expected pushed configuration when there is an
			// update; an omitted field means "no update".
			var v p.RunnerSnapshot
			if e = decode(&v); e == nil {
				v.Name = p.RunnerName(v.Name, log.secrets...)
				response, e = s.heartbeatPaths(v, requestRunner(r, log.secrets).id, secret, password)
			}
		case "runner-capabilities":
			if _, e = s.current(key, false); e == nil {
				response = s.onlineCapabilityFacts()
			}
		case "storage":
			// #597: the Runner's asynchronous storage facts, on their own
			// route so a slow or failed report can never disturb the
			// heartbeat's cadence.
			var v p.StorageReport
			if e = decode(&v); e == nil {
				e = s.ingestStorage(v)
			}
		case "diagnostic":
			var v p.ExecutionDiagnostic
			r.Body = http.MaxBytesReader(w, r.Body, p.MaxDiagnosticBytes)
			dec = json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if e = decode(&v); e == nil {
				e = s.recordExecutionDiagnostic(key, r.Header.Get("X-ClickVibe-Runner-ID"), v, log.secrets...)
			}
		case "event":
			var v p.Event
			if e = decode(&v); e == nil {
				if v.Kind == p.TeamDiagnosticKind {
					e = errors.New("use the execution diagnostics endpoint")
				} else {
					e = s.Log(ctx, key, v)
				}
			}
		case "board":
			var v p.BoardRequest
			if e = decode(&v); e == nil {
				response, e = s.Board(ctx, key, v)
			}
		case "result":
			var v p.Result
			if e = decode(&v); e == nil {
				if v.Status == "ready" {
					e = errors.New("ready candidates must use the Git bundle endpoint")
				} else {
					e = s.Finish(ctx, key, v)
				}
			}
		default:
			log.route = execPath
			http.NotFound(w, r)
			return
		}
		if e != nil {
			log.cause = log.SafeError(e.Error())
			// A stale claim conflicts before anything else: the Runner first
			// learns its claim is gone. The three read-only operations then
			// mark typed transient failures for the Runner's bounded wait —
			// status 503 with X-ClickVibe-Transient, never conflated with
			// the restart marker. No write operation is ever marked
			// retryable: a write whose outcome is unknown must reconcile by
			// reading back, not by blind repetition.
			if errors.Is(e, ErrStale) {
				if errors.Is(e, errLeaseExpired) {
					w.Header().Set("X-ClickVibe-Lease-Expired", "1")
				}
				http.Error(w, log.cause, http.StatusConflict)
				return
			}
			if p.IsTransient(e) && (op == "issue" || op == "base" || op == "comments") {
				w.Header().Set("X-ClickVibe-Transient", "1")
				http.Error(w, log.cause, http.StatusServiceUnavailable)
				return
			}
			http.Error(w, log.cause, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			j, ok := response.(p.Job)
			if !ok {
				return
			}
			// A failed response cannot hand off ownership. Release this
			// exact claim without announcing a team that never started.
			log.cause = log.SafeError(errors.Join(err, s.discardClaim(j)).Error())
			log.status = http.StatusInternalServerError
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// The Server's own console gate is the single authority for console
		// admin rights: the desk reads the verified identity from the request
		// context, never from anything the client controls.
		if r.URL.Path != "/feishu/webhook" {
			// Feishu keeps its own verification boundary. Every other console
			// request is classified here: admin rights exist only after the
			// Server verified the configured credentials — a valid site
			// session when the login gate is enabled, or exactly the
			// configured Basic pair for existing automation. An ordinary
			// visitor — the open console's default case — keeps the browser's
			// own SID identity and the existing proposer and approval rules.
			basicOK := consoleBasicOK(r, user, password)
			// #995: session authority exists only in enabled mode. In off mode a
			// still-valid cookie minted before the switch was disabled must not
			// carry managed admin rights — only the verified Basic pair does.
			authed := basicOK || (s.consoleLogin && consoleSessionOK(r, user, secret, password, s.now()))
			if s.consoleLogin && !authed {
				// #995: the in-site login gate covers the console SPA and its
				// deep links, the data and status reads, the write endpoints
				// and the download and stream routes alike. Failures answer
				// 401 without a Basic challenge — the browser never sees a
				// credentials popup.
				if r.URL.Path == consoleLoginPath {
					s.serveConsoleLogin(w, r, user, secret, password)
					return
				}
				if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") {
					serveConsoleLoginPage(w, r)
				} else {
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":"console login required"}`))
				}
				return
			}
			// The connector trusts raw Basic/Bearer headers because it only
			// ever received them after the parent's authentication. This gate
			// is that parent: strip every Authorization header the Server did
			// not verify, in both modes, so a wrong Basic or an arbitrary
			// Bearer can never select another caller's actor at the desk —
			// not even alongside a valid site session.
			if !basicOK {
				r.Header.Del("Authorization")
			}
			if authed {
				r = r.WithContext(p.WithAdmin(r.Context(), user))
			}
		}
		if log, ok := w.(*requestLog); ok {
			q := r.URL.Query()
			if _, known := s.projects[q.Get("project")]; known {
				log.project = q.Get("project")
				if issue := q.Get("issue"); issue != "" {
					log.issue = snapshotText(issue, secret, password)
				}
			}
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/diagnostics" {
			s.serveRunnerDiagnostics(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/model-credentials" {
			// Issue #1193: the admin-restricted configuration-credential view,
			// behind the same console gate and admin stamp as the other
			// runner-facing console reads. intakeToken != "" is the Server's
			// own single fact about its configured Intake endpoint.
			s.serveModelCredentials(w, r, intakeToken != "")
			return
		}
		if r.URL.Path == modelQuotaPlansPath {
			// Issue #1196: the admin-restricted model-quota-plan contract.
			// Reads ride the console gate like /api/model-credentials; writes
			// need the verified admin stamp and, for a session caller, the
			// same-origin JSON mutation contract. The endpoint is independent
			// of the #1193 read: neither view routes through the other.
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if !consoleBasicOK(r, user, password) {
					if !sameOriginLogin(r) {
						http.Error(w, "拒绝跨站请求", http.StatusForbidden)
						return
					}
					if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
						http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
						return
					}
				}
			}
			s.serveModelQuotaPlans(w, r)
			return
		}
		if r.URL.Path == "/api/runners/paths" || strings.HasPrefix(r.URL.Path, "/api/runners/paths/") {
			// Issue #1082: the per-Runner custom-path management API, next to
			// the other runner-facing console entries. Reads and writes both
			// require the verified admin stamp the gate set above; a session
			// write additionally obeys the console mutation contract.
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if !consoleBasicOK(r, user, password) {
					if !sameOriginLogin(r) {
						http.Error(w, "拒绝跨站请求", http.StatusForbidden)
						return
					}
					if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
						http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
						return
					}
				}
			}
			s.serveRunnerPaths(w, r, secret, password)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/logs/artifact" {
			s.downloadArtifact(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/logs/review" {
			s.reviewLog(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/logs/collaboration" {
			s.collaborationLog(w, r, secret, password)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/events/stream" {
			s.serveEvents(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/approval/preview" {
			s.serveApprovalPreview(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/status" {
			s.serveStatus(w, r, desk)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/storage" {
			s.serveStorage(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/usage" {
			s.serveUsage(w, r)
			return
		}
		// Issue #1197: the admin-restricted runtime projection. Reads ride
		// the console gate like /api/model-quota-plans and the handler itself
		// re-checks the verified admin stamp — an ordinary visitor gets 401.
		if r.URL.Path == p.UsageRuntimePath {
			s.serveUsageRuntime(w, r)
			return
		}
		if r.URL.Path == "/api/tier" {
			// The direct tier write accepts JSON bytes with any content type
			// and has no same-site guard of its own, so the console entry
			// enforces the same same-origin, JSON mutation contract as the
			// connector for every caller that is not the verified Basic
			// operator (CLI automation keeps its unrestricted caller).
			if r.Method == http.MethodPost && !consoleBasicOK(r, user, password) {
				if !sameOriginLogin(r) {
					http.Error(w, "拒绝跨站请求", http.StatusForbidden)
					return
				}
				if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
					return
				}
			}
			s.serveTier(w, r)
			return
		}
		if r.URL.Path == modelsConfigPath || strings.HasPrefix(r.URL.Path, modelsConfigPath+"/") {
			// #1082: the four-tier model configuration management API. Reads
			// ride the console gate like /api/status; writes require the
			// verified admin stamp the gate set above and, for a session
			// caller, the same-origin JSON mutation contract.
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if !consoleBasicOK(r, user, password) {
					if !sameOriginLogin(r) {
						http.Error(w, "拒绝跨站请求", http.StatusForbidden)
						return
					}
					if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
						http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
						return
					}
				}
			}
			s.serveModelsConfig(w, r)
			return
		}
		if r.URL.Path == "/api/snippets" || strings.HasPrefix(r.URL.Path, "/api/snippets/") {
			// #1080: the global prompt snippet library management API. Reads
			// ride the console gate like /api/status; writes require the
			// verified admin stamp the gate set above. A browser session
			// write (not the Basic operator) additionally obeys the console
			// mutation contract: same-origin and JSON content type.
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !consoleBasicOK(r, user, password) {
				if !sameOriginLogin(r) {
					http.Error(w, "拒绝跨站请求", http.StatusForbidden)
					return
				}
				if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
					return
				}
			}
			s.serveSnippets(w, r)
			return
		}
		if r.URL.Path == identitiesPathPrefix || strings.HasPrefix(r.URL.Path, identitiesPathPrefix+"/") {
			// #1083: the unified team-identity catalog and preview API. Reads
			// ride the console gate like /api/status; writes require the
			// verified admin stamp the gate set above and, for a session
			// caller, the same-origin JSON mutation contract.
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if !consoleBasicOK(r, user, password) {
					if !sameOriginLogin(r) {
						http.Error(w, "拒绝跨站请求", http.StatusForbidden)
						return
					}
					if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
						http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
						return
					}
				}
			}
			s.serveIdentities(w, r)
			return
		}
		if strings.HasPrefix(r.URL.EscapedPath(), projectsPrefix) && isProjectIdentitiesPath(r.URL.EscapedPath()) {
			// #1083: project-scoped identity layer and overlays, same gate
			// and mutation contract as the global catalog.
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if !consoleBasicOK(r, user, password) {
					if !sameOriginLogin(r) {
						http.Error(w, "拒绝跨站请求", http.StatusForbidden)
						return
					}
					if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
						http.Error(w, "请求体必须为 application/json", http.StatusUnsupportedMediaType)
						return
					}
				}
			}
			s.serveProjectIdentities(w, r)
			return
		}
		desk.ServeHTTP(w, r)
	})
	// Illegal console paths are rejected on the first response before this
	// mux can clean and redirect them; /api, /feishu and /healthz keep their
	// own dispatch (#1134).
	return s.observe(consolepath.GuardPaths(mux), append([]string{secret, password}, extraSecrets...)...)
}

func (s *Server) artifactDir(project, issue string) string {
	return filepath.Join(s.root, "artifacts", hash(project, issue))
}

// Served through the same authenticated console as the corresponding log.
// The digest's exact state answers: online or kept serves the original
// bytes, compressed serves the verified decompressed content, expired
// answers 410 Gone, missing 404, and a damaged archive a distinct 500 —
// each state distinguishable, never a silent substitution.
func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, issue, digest := q.Get("project"), q.Get("issue"), q.Get("digest")
	_, ok := s.projects[project]
	if _, err := hex.DecodeString(digest); !ok || issue == "" || len(digest) != 64 || err != nil {
		http.NotFound(w, r)
		return
	}
	// #1194: the single read boundary — a credential-selection original's
	// exact bytes are admin-only by its write-time manifest marker. An
	// ordinary caller shares the missing-artifact answer — the denial
	// reveals neither the bytes nor the classification — and an unreadable
	// manifest fails closed. The producer marks the selection at write
	// time; nothing re-classifies from content here.
	adir := s.artifactDir(project, issue)
	if !s.originalReadable(r.Context(), adir, digest) {
		http.NotFound(w, r)
		return
	}
	s.serveArtifact(w, r, project, issue, digest)
}

// The only write path for a long-term keep is the connector's same-site,
// JSON POST /api/logs/artifact/pin behind this BasicAuth — the legacy
// console keep route and its handler are removed, so no console POST can
// bypass the connector's same-site guard.

func requestRunner(r *http.Request, secrets []string) runnerIdentity {
	id := r.Header.Get("X-ClickVibe-Runner-ID")
	if !runnerIDPattern.MatchString(id) {
		return runnerIdentity{}
	}
	for _, secret := range secrets {
		if id == secret {
			return runnerIdentity{}
		}
	}
	return runnerIdentity{id: id, name: p.RunnerName(r.Header.Get("X-ClickVibe-Runner-Name"), secrets...)}
}
