package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// The managed Pi launcher reads a version pointer and executes the JS
// entry from that release with the Node selected by its filtered PATH.
// Only the trusted model launch gets these runtime reads.
func piRuntimeReads(exe string, env []string) []string {
	root := filepath.Join(filepath.Dir(filepath.Dir(exe)), "install")
	pointer := filepath.Join(root, "current-version")
	if fi, err := os.Lstat(pointer); err != nil || !fi.Mode().IsRegular() || fi.Size() > 256 {
		return nil
	}
	data, err := os.ReadFile(pointer)
	version := strings.TrimSpace(string(data))
	if err != nil || !filepath.IsLocal(version) || filepath.Base(version) != version || version == "." {
		return nil
	}
	release := filepath.Join(root, "releases", version)
	if real, err := filepath.EvalSymlinks(release); err != nil || real != release {
		return nil
	}
	reads := []string{pointer, release}
	for _, dir := range filepath.SplitList(envEntryValue(env, "PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		path := filepath.Join(dir, "node")
		node, err := SandboxExecutable(path, env)
		if err != nil {
			continue
		}
		reads = append(reads, path)
		return append(reads, brewNodeReads(node)...)
	}
	return reads
}

// A Homebrew Node links libnode and its formula dependencies through
// opt symlinks. Grant the selected libraries without exposing the prefix.
func brewNodeReads(node string) []string {
	keg := filepath.Dir(filepath.Dir(node))
	cellar := filepath.Dir(filepath.Dir(keg))
	if filepath.Base(cellar) != "Cellar" {
		return nil
	}
	var receipt struct {
		Deps []struct {
			Name string `json:"full_name"`
		} `json:"runtime_dependencies"`
	}
	data, err := os.ReadFile(filepath.Join(keg, "INSTALL_RECEIPT.json"))
	if err != nil || json.Unmarshal(data, &receipt) != nil {
		return nil
	}
	var libs []string
	if fi, err := os.Lstat(filepath.Join(keg, "lib")); err == nil && fi.IsDir() {
		libs = append(libs, filepath.Join(keg, "lib"))
	}
	for _, dep := range receipt.Deps {
		if !filepath.IsLocal(dep.Name) || filepath.Base(dep.Name) != dep.Name || dep.Name == "." {
			continue
		}
		opt := filepath.Join(filepath.Dir(cellar), "opt", dep.Name)
		lib, err := filepath.EvalSymlinks(filepath.Join(opt, "lib"))
		if err != nil || !strings.HasPrefix(lib, filepath.Join(cellar, dep.Name)+"/") {
			continue
		}
		libs = append(libs, filepath.Join(opt, "lib"))
		if strings.HasPrefix(dep.Name, "openssl@") {
			cfg := filepath.Join(filepath.Dir(cellar), "etc", dep.Name, "openssl.cnf")
			if f, err := os.Lstat(cfg); err == nil && f.Mode().IsRegular() {
				libs = append(libs, cfg)
			}
			// Homebrew OpenSSL opens cert.pem through its versioned link.
			// Keep the link for sandbox metadata, pin the regular file target.
			pem := filepath.Join(filepath.Dir(cfg), "cert.pem")
			bundle := filepath.Join(filepath.Dir(cellar), "etc", "ca-certificates", "cert.pem")
			if real, err := filepath.EvalSymlinks(pem); err == nil && (real == pem || real == bundle) {
				if f, err := os.Lstat(real); err == nil && f.Mode().IsRegular() {
					libs = append(libs, pem)
				}
			}
		}
	}
	return libs
}
