package protocol

// Issue #1193 wave 1 tests: credential-ID derivation primitives and the
// configuration-credential report DTOs. The derivation tests pin the
// standard HMAC construction, its versioning and domain separation, and
// the service-identity rules the Issue fixes (custom same-name services
// stay separate, unresolved evidence yields no ID, tokens are never
// subjects). The report tests pin the unknown/unconfigured/identified
// vocabulary and the validation contract.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

var credentialTestKey = DeriveCredentialIDKey([]byte("server-private-material"))

func TestDeriveCredentialIDKeyIsVersionedHMAC(t *testing.T) {
	master := []byte("server-private-material")
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte("clickvibe/credential-id-key/v1"))
	want := mac.Sum(nil)
	if got := DeriveCredentialIDKey(master); !bytes.Equal(got, want) {
		t.Fatalf("key derivation is not the pinned HMAC: got %x want %x", got, want)
	}
	// The derived key must differ from the master and be stable.
	if bytes.Equal(DeriveCredentialIDKey(master), master) {
		t.Fatal("derived key equals the master material")
	}
	if !bytes.Equal(DeriveCredentialIDKey(master), DeriveCredentialIDKey([]byte("server-private-material"))) {
		t.Fatal("key derivation is not deterministic")
	}
	if bytes.Equal(DeriveCredentialIDKey(master), DeriveCredentialIDKey([]byte("other-server"))) {
		t.Fatal("different master material must derive different keys")
	}
}

func TestDeriveCredentialIDShape(t *testing.T) {
	svc := ServiceIdentity{Kind: ServiceBuiltin, Name: "anthropic"}
	id, err := DeriveCredentialID(credentialTestKey, svc, CredentialSubjectAPIKey, "sk-ant-demo")
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if !strings.HasPrefix(id, CredentialIDPrefix+"-") {
		t.Fatalf("ID %q lacks the version prefix %q", id, CredentialIDPrefix)
	}
	hexPart := strings.TrimPrefix(id, CredentialIDPrefix+"-")
	if _, err := hex.DecodeString(hexPart); err != nil {
		t.Fatalf("ID payload is not hex: %v", err)
	}
	if len(hexPart) != 2*sha256.Size {
		t.Fatalf("ID payload length %d, want %d", len(hexPart), 2*sha256.Size)
	}
	again, _ := DeriveCredentialID(credentialTestKey, svc, CredentialSubjectAPIKey, "sk-ant-demo")
	if again != id {
		t.Fatal("derivation is not deterministic")
	}
}

func TestDeriveCredentialIDDomainSeparation(t *testing.T) {
	base := ServiceIdentity{Kind: ServiceBuiltin, Name: "anthropic"}
	id, _ := DeriveCredentialID(credentialTestKey, base, CredentialSubjectAPIKey, "same-key")

	// A different service must produce a different ID for the same key.
	other := ServiceIdentity{Kind: ServiceBuiltin, Name: "openai"}
	idOther, _ := DeriveCredentialID(credentialTestKey, other, CredentialSubjectAPIKey, "same-key")
	if idOther == id {
		t.Fatal("different services must not share a credential ID")
	}

	// A different subject kind must produce a different ID.
	idOAuth, _ := DeriveCredentialID(credentialTestKey, base, CredentialSubjectOAuthAccount, "account-1")
	if idOAuth == id {
		t.Fatal("API-key and OAuth subjects must not share a credential ID")
	}

	// A different key must produce a different ID.
	idKey2, _ := DeriveCredentialID(credentialTestKey, base, CredentialSubjectAPIKey, "other-key")
	if idKey2 == id {
		t.Fatal("different keys must not share a credential ID")
	}

	// A different Server master (hence a different derived key) must not
	// produce comparable IDs.
	idOtherServer, err := DeriveCredentialID(DeriveCredentialIDKey([]byte("other-server")), base, CredentialSubjectAPIKey, "same-key")
	if err != nil {
		t.Fatalf("derive with other server key: %v", err)
	}
	if idOtherServer == id {
		t.Fatal("different derivation domains must not share a credential ID")
	}
}

func TestCustomServiceEndpointDomain(t *testing.T) {
	a := ServiceIdentity{Kind: ServiceCustom, Name: "backup-relay", BaseURL: "https://relay.example.com/v1"}
	b := ServiceIdentity{Kind: ServiceCustom, Name: "backup-relay", BaseURL: "https://relay.example.com:8443/v1"}
	idA, errA := DeriveCredentialID(credentialTestKey, a, CredentialSubjectAPIKey, "one-key")
	idB, errB := DeriveCredentialID(credentialTestKey, b, CredentialSubjectAPIKey, "one-key")
	if errA != nil || errB != nil {
		t.Fatalf("derive: %v / %v", errA, errB)
	}
	if idA == idB {
		t.Fatal("custom services on different endpoints must stay distinct")
	}
	// URL normalization: default port and trailing slash must not split
	// the same endpoint into two identities.
	c := ServiceIdentity{Kind: ServiceCustom, Name: "backup-relay", BaseURL: "https://relay.example.com/v1/"}
	idC, _ := DeriveCredentialID(credentialTestKey, c, CredentialSubjectAPIKey, "one-key")
	if idC != idA {
		t.Fatal("URL normalization must keep the same endpoint as one identity")
	}
	// The alias does not participate: the same endpoint under a different
	// configured name stays the same service and must stay linked.
	d := ServiceIdentity{Kind: ServiceCustom, Name: "other-alias", BaseURL: "https://relay.example.com/v1"}
	idD, errD := DeriveCredentialID(credentialTestKey, d, CredentialSubjectAPIKey, "one-key")
	if errD != nil {
		t.Fatalf("derive without the original alias: %v", errD)
	}
	if idD != idA {
		t.Fatal("same endpoint under a different alias must share one identity")
	}
	// An endpoint with a query carries semantics we cannot safely
	// recognize, so the identity stays unresolved.
	q := ServiceIdentity{Kind: ServiceCustom, Name: "alias", BaseURL: "https://relay.example.com/v1?key=secret"}
	if q.Canonical() != "" {
		t.Fatal("endpoint with a query must stay unresolved")
	}
	if id, err := DeriveCredentialID(credentialTestKey, q, CredentialSubjectAPIKey, "one-key"); err == nil || id != "" {
		t.Fatal("endpoint with a query must not derive an ID")
	}
}

func TestServiceIdentityUnresolvedYieldsNoID(t *testing.T) {
	cases := []ServiceIdentity{
		{Kind: ServiceCustom, Name: "no-endpoint"}, // custom without endpoint evidence
		{Kind: ServiceCustom},                      // custom without endpoint evidence and without an alias
		{Kind: ServiceBuiltin},                     // builtin without a name
		{Kind: "alias", Name: "whatever"},          // unsupported kind
		{},                                         // nothing
	}
	for i, svc := range cases {
		if svc.Canonical() != "" {
			t.Fatalf("case %d: unresolved identity has a canonical form %q", i, svc.Canonical())
		}
		if id, err := DeriveCredentialID(credentialTestKey, svc, CredentialSubjectAPIKey, "k"); err == nil || id != "" {
			t.Fatalf("case %d: unresolved identity derived an ID %q", i, id)
		}
	}
}

func TestCanonicalServiceURL(t *testing.T) {
	cases := []struct {
		raw, want string
	}{
		{"https://api.example.com/v1", "https://api.example.com/v1"},
		{"https://api.example.com/v1/", "https://api.example.com/v1"},
		{"HTTPS://API.Example.COM/v1", "https://api.example.com/v1"},
		{"http://api.example.com:80/v1", "http://api.example.com/v1"},
		{"https://api.example.com:443", "https://api.example.com"},
		{"https://api.example.com:8443/v1", "https://api.example.com:8443/v1"},
		{"https://api.example.com/v1?x=1", ""},     // query: unknown, stays unresolved
		{"https://user:pw@api.example.com/v1", ""}, // userinfo: unknown, stays unresolved
		{"ftp://api.example.com", ""},              // not an http(s) endpoint
		{"api.example.com", ""},                    // no scheme
		{"https://", ""},                           // no host
		{"", ""},                                   // nothing
		{"https://exa mple.com", ""},               // malformed
	}
	for _, c := range cases {
		if got := CanonicalServiceURL(c.raw); got != c.want {
			t.Fatalf("CanonicalServiceURL(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestDeriveCredentialIDRejectsBadInput(t *testing.T) {
	svc := ServiceIdentity{Kind: ServiceBuiltin, Name: "anthropic"}
	shortKey := make([]byte, 8)
	if id, err := DeriveCredentialID(shortKey, svc, CredentialSubjectAPIKey, "k"); err == nil || id != "" {
		t.Fatal("short key must be refused")
	}
	if id, err := DeriveCredentialID(credentialTestKey, svc, "token", "abc"); err == nil || id != "" {
		t.Fatal("unsupported subject kind must be refused")
	}
	if id, err := DeriveCredentialID(credentialTestKey, svc, CredentialSubjectOAuthAccount, "  "); err == nil || id != "" {
		t.Fatal("OAuth without stable account evidence must be refused")
	}
	if id, err := DeriveCredentialID(credentialTestKey, svc, CredentialSubjectAPIKey, ""); err == nil || id != "" {
		t.Fatal("empty subject material must be refused")
	}
	big := strings.Repeat("x", 5000)
	if id, err := DeriveCredentialID(credentialTestKey, svc, CredentialSubjectAPIKey, big); err == nil || id != "" {
		t.Fatal("oversized subject material must be refused")
	}
}

func TestCredentialRefValidate(t *testing.T) {
	validID := CredentialIDPrefix + "-" + strings.Repeat("ab", 32)
	cases := []struct {
		name string
		ref  CredentialRef
		ok   bool
	}{
		{"identified", CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey, ID: validID}, true},
		{"identified oauth", CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectOAuthAccount, ID: validID}, true},
		{"identified without ID", CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey}, false},
		{"identified with reason", CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey, ID: validID, Reason: CredentialReasonProbeFailed}, false},
		{"identified bad subject", CredentialRef{State: CredentialStateIdentified, Subject: "token", ID: validID}, false},
		{"unconfigured", CredentialRef{State: CredentialStateUnconfigured}, true},
		{"unconfigured with reason", CredentialRef{State: CredentialStateUnconfigured, Reason: CredentialReasonReadFailed}, false},
		{"unconfigured with ID", CredentialRef{State: CredentialStateUnconfigured, ID: validID}, false},
		{"unknown", CredentialRef{State: CredentialStateUnknown, Reason: CredentialReasonServiceUnresolved}, true},
		{"unknown without reason", CredentialRef{State: CredentialStateUnknown}, false},
		{"unknown free-text reason", CredentialRef{State: CredentialStateUnknown, Reason: "401 from https://..."}, false},
		{"unknown with ID", CredentialRef{State: CredentialStateUnknown, Reason: CredentialReasonReadFailed, ID: validID}, false},
		{"bad state", CredentialRef{State: "ready"}, false},
	}
	for _, c := range cases {
		err := c.ref.Validate()
		if c.ok != (err == nil) {
			t.Fatalf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestCredentialUsageValidate(t *testing.T) {
	ref := func(state string) CredentialRef {
		if state == CredentialStateIdentified {
			return CredentialRef{State: state, Subject: CredentialSubjectAPIKey, ID: CredentialIDPrefix + "-" + strings.Repeat("cd", 32)}
		}
		return CredentialRef{State: state, Reason: CredentialReasonProbeFailed}
	}
	usage := CredentialUsage{
		Scope:    CredentialScopeDevice,
		Role:     CredentialRoleWorker,
		Project:  "p-website",
		Identity: "id-alice",
		Candidates: []CredentialCandidate{
			{Position: 0, Model: "relay/large", CLI: CLIToolPi, Provider: "zai-coding-cn", Credential: ref(CredentialStateIdentified)},
			{Position: 1, Credential: ref(CredentialStateUnknown)}, // backup without a proven model ID
		},
	}
	if err := usage.Validate(); err != nil {
		t.Fatalf("valid usage rejected: %v", err)
	}
	// Project and identity may both be present in the same record.
	both := usage
	both.Scope = CredentialScopeIdentity
	if err := both.Validate(); err != nil {
		t.Fatalf("project and identity in one record rejected: %v", err)
	}
	// Scope, role, project/identity IDs and candidate metadata each in turn.
	bad := usage
	bad.Scope = "session"
	if err := bad.Validate(); err == nil {
		t.Fatal("bad scope accepted")
	}
	bad = usage
	bad.Role = "admin"
	if err := bad.Validate(); err == nil {
		t.Fatal("bad role accepted")
	}
	bad = usage
	bad.Project = "/etc/clickvibe/projects/p" // a path is never a logical ID
	if err := bad.Validate(); err == nil {
		t.Fatal("path-shaped project accepted")
	}
	bad = usage
	bad.Identity = "bad id!"
	if err := bad.Validate(); err == nil {
		t.Fatal("bad identity ID accepted")
	}
	bad = usage
	bad.Candidates[0].CLI = "gemini"
	if err := bad.Validate(); err == nil {
		t.Fatal("untrusted CLI accepted")
	}
	bad = usage
	bad.Candidates[0].Provider = "Relay Provider!"
	if err := bad.Validate(); err == nil {
		t.Fatal("unrestricted provider label accepted")
	}
	bad = usage
	bad.Candidates[0].Model = "relay/large/extra"
	if err := bad.Validate(); err == nil {
		t.Fatal("malformed model ID accepted")
	}
	// A gap in the position sequence is not a real configured order.
	bad = usage
	bad.Candidates[1].Position = 3
	if err := bad.Validate(); err == nil {
		t.Fatal("non-contiguous candidate positions accepted")
	}
	bad = usage
	bad.Candidates[0].Position = 1
	if err := bad.Validate(); err == nil {
		t.Fatal("candidate position not matching the slice index accepted")
	}
	// An unknown-state candidate carries no ID anywhere.
	bad = usage
	bad.Candidates[0].Credential = ref(CredentialStateUnknown)
	bad.Candidates[0].Credential.ID = CredentialIDPrefix + "-" + strings.Repeat("cd", 32)
	if err := bad.Validate(); err == nil {
		t.Fatal("unknown credential with an ID accepted")
	}
}

func TestCredentialReportValidate(t *testing.T) {
	var report CredentialReport
	if err := report.Validate(); err != nil {
		t.Fatalf("empty report must be valid: %v", err)
	}
	good := CredentialUsage{Scope: CredentialScopeIdentity, Role: CredentialRoleLead,
		Candidates: []CredentialCandidate{{Position: 0, Model: "claude-opus-4-5", CLI: CLIToolClaude,
			Credential: CredentialRef{State: CredentialStateUnconfigured}}}}
	report = CredentialReport{Node: "runner-1", Usages: []CredentialUsage{good}}
	if err := report.Validate(); err != nil {
		t.Fatalf("valid report rejected: %v", err)
	}
	bad := report
	bad.Usages[0].Role = "root"
	if err := bad.Validate(); err == nil {
		t.Fatal("report with an invalid entry accepted")
	}
}

func TestCredentialBootstrapValidate(t *testing.T) {
	good := CredentialBootstrap{
		Key: []byte("0123456789abcdef0123456789abcdef"),
		Projects: []CredentialProjectModels{
			{Project: "p-website", Models: []CredentialIdentityModel{
				{Identity: "id-alice", Role: CredentialRoleWorker, Model: &IdentityModel{CLI: "pi", Model: "glm-5.3"}},
				{Identity: "id-bob"}, // solved to nothing: unknown, not guessed
			}},
		},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid bootstrap rejected: %v", err)
	}
	bad := good
	bad.Projects[0].Project = "/var/lib/project"
	if err := bad.Validate(); err == nil {
		t.Fatal("path-shaped project accepted")
	}
	bad = good
	bad.Projects[0].Models[0].Identity = "bad id!"
	if err := bad.Validate(); err == nil {
		t.Fatal("bad identity ID accepted")
	}
	bad = good
	bad.Projects[0].Models[0].Role = "root"
	if err := bad.Validate(); err == nil {
		t.Fatal("bad role accepted")
	}
	bad = good
	bad.Projects[0].Models[0].Model.Model = "bad model id!"
	if err := bad.Validate(); err == nil {
		t.Fatal("bad model preference accepted")
	}
}

func TestCredentialBootstrapQuotaReportVersion(t *testing.T) {
	// The field is omitempty: an older Server's bootstrap payload carries
	// no version field, and a node's strict JSON decoding of it still
	// succeeds with the field left at its zero value.
	old := []byte(`{"key":"a2V5","projects":[]}`)
	var b CredentialBootstrap
	if err := json.Unmarshal(old, &b); err != nil {
		t.Fatalf("old-server bootstrap without quota_report_version rejected: %v", err)
	}
	if b.QuotaReportVersion != 0 {
		t.Fatalf("unexpected version %d on old-server payload", b.QuotaReportVersion)
	}
	if b.QuotaReportVersion >= CredentialQuotaReportVersion {
		t.Fatal("zero version must not advertise quota compatibility")
	}
	// A quota-capable Server sends the version, and it survives the
	// round-trip without any additional configuration.
	wire, err := json.Marshal(CredentialBootstrap{
		Key:                []byte("0123456789abcdef0123456789abcdef"),
		Projects:           []CredentialProjectModels{},
		QuotaReportVersion: CredentialQuotaReportVersion,
	})
	if err != nil {
		t.Fatalf("marshal bootstrap: %v", err)
	}
	b = CredentialBootstrap{}
	if err := json.Unmarshal(wire, &b); err != nil {
		t.Fatalf("unmarshal bootstrap: %v", err)
	}
	if b.QuotaReportVersion != CredentialQuotaReportVersion {
		t.Fatalf("got quota_report_version %d, want %d", b.QuotaReportVersion, CredentialQuotaReportVersion)
	}
	if !strings.Contains(string(wire), "quota_report_version") {
		t.Fatal("quota_report_version missing from the wire payload")
	}
}

func TestCredentialBootstrapSelectionArchiveVersion(t *testing.T) {
	// The field is omitempty: an older Server's bootstrap payload carries
	// no selection version, and a node's strict JSON decoding of it still
	// succeeds with the field left at its zero value — the #1194 selection
	// evidence then stays off the wire toward that peer.
	old := []byte(`{"key":"a2V5","projects":[]}`)
	var b CredentialBootstrap
	if err := json.Unmarshal(old, &b); err != nil {
		t.Fatalf("old-server bootstrap without selection_archive_version rejected: %v", err)
	}
	if b.SelectionArchiveVersion != 0 {
		t.Fatalf("unexpected selection version %d on old-server payload", b.SelectionArchiveVersion)
	}
	if b.SelectionArchiveVersion >= CredentialSelectionArchiveVersion {
		t.Fatal("zero version must not advertise selection compatibility")
	}
	// A selection-capable Server sends the version, and it survives the
	// round-trip without any additional configuration.
	wire, err := json.Marshal(CredentialBootstrap{
		Key:                     []byte("0123456789abcdef0123456789abcdef"),
		Projects:                []CredentialProjectModels{},
		QuotaReportVersion:      CredentialQuotaReportVersion,
		SelectionArchiveVersion: CredentialSelectionArchiveVersion,
	})
	if err != nil {
		t.Fatalf("marshal bootstrap: %v", err)
	}
	b = CredentialBootstrap{}
	if err := json.Unmarshal(wire, &b); err != nil {
		t.Fatalf("unmarshal bootstrap: %v", err)
	}
	if b.SelectionArchiveVersion != CredentialSelectionArchiveVersion {
		t.Fatalf("got selection_archive_version %d, want %d", b.SelectionArchiveVersion, CredentialSelectionArchiveVersion)
	}
	if !strings.Contains(string(wire), "selection_archive_version") {
		t.Fatal("selection_archive_version missing from the wire payload")
	}
}
