package team

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBrewNodeTrustBundle(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keg := filepath.Join(root, "Cellar/node/26")
	node := filepath.Join(keg, "bin/node")
	cfg := filepath.Join(root, "etc/openssl@4")
	pem := filepath.Join(cfg, "cert.pem")
	ca := filepath.Join(root, "etc/ca-certificates/cert.pem")
	private := filepath.Join(root, "private")
	for _, p := range []string{keg, cfg, filepath.Dir(ca), filepath.Join(root, "Cellar/openssl@4/4/lib")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for p, v := range map[string]string{filepath.Join(keg, "INSTALL_RECEIPT.json"): `{"runtime_dependencies":[{"full_name":"openssl@4"}]}`, ca: "test", private: "secret"} {
		if err := os.WriteFile(p, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "opt"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "Cellar/openssl@4/4"), filepath.Join(root, "opt/openssl@4")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{ca, private, filepath.Dir(ca)} {
		if err := os.Symlink(target, pem); err != nil {
			t.Fatal(err)
		}
		reads := brewNodeReads(node)
		if slices.Contains(reads, pem) != (target == ca) || slices.Contains(reads, cfg) || slices.Contains(reads, filepath.Dir(ca)) {
			t.Errorf("target %s: %v", target, reads)
		}
		if err := os.Remove(pem); err != nil {
			t.Fatal(err)
		}
	}
}
