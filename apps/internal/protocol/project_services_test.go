package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeServicesStrict(t *testing.T) {
	var services map[string]Service
	if err := json.Unmarshal([]byte(`{"db":{"image":"postgres:16","env":{"POSTGRES_PASSWORD":"secret"},"command":["postgres","-c","max_connections=10"],"healthcheck":["pg_isready","-U","postgres"]}}`), &services); err != nil {
		t.Fatal(err)
	}
	db := services["db"]
	if db.Image != "postgres:16" || db.Env["POSTGRES_PASSWORD"] != "secret" || strings.Join(db.Command, " ") != "postgres -c max_connections=10" || strings.Join(db.Healthcheck, " ") != "pg_isready -U postgres" {
		t.Fatalf("decoded service = %+v", db)
	}
	// Host paths, privileged mode, DNS aliases and every other undeclared
	// runtime knob are refused: the schema declares exactly what a task
	// service may reach.
	for _, field := range []string{"volumes", "privileged", "dns", "aliases", "network_mode", "ports", "user", "entrypoint", "devices"} {
		raw := `{"db":{"image":"postgres:16","` + field + `":true}}`
		if err := json.Unmarshal([]byte(raw), new(map[string]Service)); err == nil {
			t.Fatalf("undeclared field %q accepted", field)
		}
	}
	if err := json.Unmarshal([]byte(`{"db":{"image":"postgres:16"}} {}`), new(map[string]Service)); err == nil {
		t.Fatal("trailing content accepted")
	}
}

func TestProjectServicesSchema(t *testing.T) {
	raw := `{"name":"x","kind":"local","base":"main","checks":[["@services","alpine:3.19","make","test"]],"services":{"build":{"image":"golang:1.22"}}}`
	var p Project
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		t.Fatal(err)
	}
	if len(p.Services) != 1 || p.Services["build"].Image != "golang:1.22" {
		t.Fatalf("services = %+v", p.Services)
	}
	// Lenient outer decoders still enforce the service schema.
	nested := `{"name":"x","kind":"local","base":"main","checks":[],"services":{"build":{"image":"golang:1.22","privileged":true}}}`
	if err := json.Unmarshal([]byte(nested), new(Project)); err == nil {
		t.Fatal("nested unknown service field accepted by the execution wire decode")
	}
	// A project without services omits the field entirely, so existing
	// configurations keep their exact JSON shape.
	b, err := json.Marshal(Project{Name: "x", Kind: "local", Base: "main", Checks: [][]string{{"make"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "services") {
		t.Fatalf("empty services marshalled: %s", b)
	}
}

func TestValidateServices(t *testing.T) {
	valid := Project{
		Checks: [][]string{
			{"@services", "alpine:3.19", "make", "test", ""},
			{"go", "vet", "./..."},
		},
		Services: map[string]Service{
			"build": {
				Image:       "golang:1.22",
				Env:         map[string]string{"GOFLAGS": "-count=1", "EMPTY": ""},
				Command:     []string{"sleep", "infinity"},
				Healthcheck: []string{"go", "version"},
			},
		},
		CheckEvidence: map[int]CheckEvidenceConfig{1: {Results: true}},
	}
	if err := valid.ValidateServices(); err != nil {
		t.Fatalf("valid project rejected: %v", err)
	}

	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name string
		p    Project
		want string
	}{
		{"marker without services", Project{Checks: [][]string{{"@services", "alpine", "make"}}}, "declares no services"},
		{"services without marker", Project{Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "no check uses the @services marker"},
		{"marker alone", Project{Checks: [][]string{{"@services"}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "requires a check image and a program"},
		{"marker without program", Project{Checks: [][]string{{"@services", "alpine"}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "requires a check image and a program"},
		{"marker image malformed", Project{Checks: [][]string{{"@services", "alpine extra", "make"}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "invalid check image"},
		{"marker image option injection", Project{Checks: [][]string{{"@services", "-v /:/host", "make"}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "invalid check image"},
		{"marker program empty", Project{Checks: [][]string{{"@services", "alpine", ""}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "program is empty"},
		{"marker program option injection", Project{Checks: [][]string{{"@services", "alpine", "--privileged"}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, `must not start with "-"`},
		{"marker program NUL", Project{Checks: [][]string{{"@services", "alpine", "make", "a\x00b"}}, Services: map[string]Service{"build": {Image: "golang:1.22"}}}, "NUL"},
		{"service image empty", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"build": {}}}, "invalid image reference"},
		{"service image malformed", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"build": {Image: "golang 1.22"}}}, "invalid image reference"},
		{"service image option injection", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"build": {Image: "-golang"}}}, "invalid image reference"},
		{"service name not a DNS label", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"Build": {Image: "golang"}}}, "DNS label"},
		{"service name with underscore", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"a_b": {Image: "golang"}}}, "DNS label"},
		{"service name leading hyphen", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"-b": {Image: "golang"}}}, "DNS label"},
		{"env key invalid", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"db": {Image: "postgres", Env: map[string]string{"1X": "v"}}}}, "invalid env key"},
		{"env key assignment", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"db": {Image: "postgres", Env: map[string]string{"A=B": "v"}}}}, "invalid env key"},
		{"env value NUL", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"db": {Image: "postgres", Env: map[string]string{"KEY": "a\x00b"}}}}, "NUL"},
		{"command NUL", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"db": {Image: "postgres", Command: []string{"go\x00", "vet"}}}}, "NUL"},
		{"command empty element", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"db": {Image: "postgres", Command: []string{""}}}}, "command"},
		{"healthcheck NUL", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"db": {Image: "postgres", Healthcheck: []string{"pg_isready", "\x00"}}}}, "NUL"},
		{"evidence combined with marker", Project{Checks: [][]string{{"@services", "alpine", "make"}}, Services: map[string]Service{"build": {Image: "golang"}}, CheckEvidence: map[int]CheckEvidenceConfig{0: {Results: true}}}, "combined with check_evidence"},
	}
	for _, tc := range tests {
		err := tc.p.ValidateServices()
		if err == nil {
			t.Fatalf("%s: accepted", tc.name)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error %q does not mention %q", tc.name, err, tc.want)
		}
	}

	// Digest image references and inner-hyphen DNS names are accepted.
	digestProject := Project{
		Checks:   [][]string{{"@services", digest, "make"}},
		Services: map[string]Service{"cache": {Image: "my.registry:5000/redis-alpine:7"}},
	}
	if err := digestProject.ValidateServices(); err != nil {
		t.Fatalf("digest image reference rejected: %v", err)
	}
	// An empty project stays valid: services are an opt-in schema part.
	if err := (Project{}).ValidateServices(); err != nil {
		t.Fatalf("empty project rejected: %v", err)
	}
	if err := (Project{Checks: [][]string{{"make", "test"}}}).ValidateServices(); err != nil {
		t.Fatalf("argv-only project rejected: %v", err)
	}
}

func TestCheckFingerprintServices(t *testing.T) {
	checks := [][]string{{"@services", "alpine:3.19", "make", "test"}}
	legacy := Project{Checks: checks}
	if legacy.CheckFingerprint() != CheckSet(checks) {
		t.Fatal("argv-only project must keep the legacy fingerprint")
	}

	withServices := Project{Checks: checks, Services: map[string]Service{"build": {Image: "golang:1.22"}}}
	if withServices.CheckFingerprint() == legacy.CheckFingerprint() {
		t.Fatal("declared services must change the fingerprint")
	}
	changed := Project{Checks: checks, Services: map[string]Service{"build": {Image: "golang:1.23"}}}
	if changed.CheckFingerprint() == withServices.CheckFingerprint() {
		t.Fatal("a changed service image must change the fingerprint")
	}
	if (Project{Checks: checks, Services: map[string]Service{"build": {Image: "golang:1.22", Env: map[string]string{"K": "v"}}}}).CheckFingerprint() == withServices.CheckFingerprint() {
		t.Fatal("changed service env must change the fingerprint")
	}

	// Evidence-only fingerprints keep their exact documented formula, so
	// existing reuse records stay verifiable.
	evidenceOnly := Project{Checks: checks, CheckEvidence: map[int]CheckEvidenceConfig{0: {Results: true}}}
	data, _ := json.Marshal(evidenceOnly.CheckEvidence)
	if evidenceOnly.CheckFingerprint() != FeedbackDigest(CheckSet(checks)+"\n"+string(data)) {
		t.Fatal("evidence-only fingerprint changed")
	}
	// Declared services join the evidence fingerprint too.
	if (Project{Checks: checks, CheckEvidence: evidenceOnly.CheckEvidence, Services: withServices.Services}).CheckFingerprint() == evidenceOnly.CheckFingerprint() {
		t.Fatal("services must change the evidence fingerprint")
	}
}
