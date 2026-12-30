package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, name, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
}

func mustGit(t *testing.T, args ...string) string {
	t.Helper()
	out, err := git(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Use a disposable repository and a file-only Git transport. No tags or
// settings in the caller's checkout are touched, even when a test fails.
func repository(t *testing.T) string {
	t.Helper()
	var (
		work   = t.TempDir()
		remote = filepath.ToSlash(t.TempDir())
	)
	t.Chdir(work)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	mustGit(t, "init", "-q", "-b", "main")
	mustGit(t, "config", "user.name", "Due Test")
	mustGit(t, "config", "user.email", "due@example.com")
	mustGit(t, "init", "-q", "--bare", "-b", "main", remote)
	mustGit(t, "remote", "add", "origin", remote)
	writeFile(t, "due.go", "package due\nconst Version = \"v2.7.0\"\n")
	writeFile(t, "go.mod", "module "+root+"\n\ngo 1.27.0\n")
	writeFile(t, "network/demo/go.mod", "module "+repo+"/network/demo/v2\n\ngo 1.27.0\n\nrequire "+root+" v2.6.8\n\nreplace "+root+" => ../../\n")
	writeFile(t, "network/demo/demo.go", "package demo\n")
	mustGit(t, "add", "--", "due.go", "go.mod", "network/demo")
	return remote
}

func TestSyncAndCheck(t *testing.T) {
	repository(t)
	if _, err := discover(false); err == nil {
		t.Fatal("accepted an outdated root dependency")
	}
	if _, err := discover(true); err != nil {
		t.Fatal(err)
	}
	plan, err := discover(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Modules) != 2 || plan.Modules[0].Tag != "v2.7.0" || plan.Modules[1].Tag != "network/demo/v2.7.0" {
		t.Fatalf("unexpected tags: %+v", plan)
	}
	data, err := os.ReadFile("network/demo/go.mod")
	if err != nil || !strings.Contains(string(data), "replace "+root+" => ../../") {
		t.Fatalf("lost local replacement: %s %v", data, err)
	}
	mustGit(t, "add", "network/demo/go.mod")
	if _, err := discover(true); err != nil {
		t.Fatal(err)
	}
	if diff := mustGit(t, "diff"); diff != "" {
		t.Fatalf("sync not idempotent: %s", diff)
	}
	writeFile(t, "network/demo/go.mod", "module "+repo+"/other/v2\n")
	if _, err := discover(true); err == nil {
		t.Fatal("accepted incorrect module path")
	}
}

func TestInvalidVersion(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, v := range []string{"v2.07.0", "2.7.0", "v3.0.0", "v2.7", "v2.7.0-rc.1"} {
		writeFile(t, "due.go", "package due\nconst Version = \""+v+"\"\n")
		if _, err := readVersion(); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
}

func TestTagRelease(t *testing.T) {
	remote := repository(t)
	plan, err := discover(true)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, "commit", "-qam", "fixture")
	sha := mustGit(t, "rev-parse", "HEAD")
	mustGit(t, "push", "origin", "main")
	mustGit(t, "switch", "-c", "feature")
	if err := plan.publishTags(sha); err == nil {
		t.Fatal("released a feature branch")
	}
	mustGit(t, "switch", "main")
	if err := plan.publishTags("HEAD"); err == nil {
		t.Fatal("accepted a moving ref")
	}
	mustGit(t, "tag", "unrelated")
	if err := plan.publishTags(sha); err != nil {
		t.Fatal(err)
	}
	before := mustGit(t, "ls-remote", "--tags", "origin")
	if strings.Contains(before, "unrelated") || strings.Count(before, "^{}") != 2 {
		t.Fatal(before)
	}
	if err := plan.publishTags(sha); err != nil {
		t.Fatal(err)
	}
	if after := mustGit(t, "ls-remote", "--tags", "origin"); after != before {
		t.Fatalf("repeat publication changed tags: %s", after)
	}

	// Resolve versions with the Go command against actual Git tags. Limit
	// all network settings to this fixture, including the module cache.
	cache := t.TempDir()
	t.Setenv("GOMODCACHE", cache)
	t.Cleanup(func() {
		// Downloaded modules are read-only on Unix. Allow t.TempDir to remove them.
		err := filepath.WalkDir(cache, func(name string, entry os.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			return os.Chmod(name, 0755)
		})
		if err != nil {
			t.Error(err)
		}
	})
	t.Setenv("GOPROXY", "direct")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+remote+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://"+repo)
	if err := plan.verify(); err != nil {
		t.Fatal(err)
	}

	mustGit(t, "commit", "--allow-empty", "-qm", "advance")
	next := mustGit(t, "rev-parse", "HEAD")
	if err := plan.publishTags(next); err == nil {
		t.Fatal("accepted a different remote main")
	}
	mustGit(t, "push", "origin", "main")
	mustGit(t, "tag", "-d", "v2.7.0", "network/demo/v2.7.0")
	if err := plan.publishTags(next); err == nil {
		t.Fatal("overwrote existing remote tags")
	}
	if after := mustGit(t, "ls-remote", "--tags", "origin"); after != before {
		t.Fatal("remote tags changed")
	}
}

func TestPartialRelease(t *testing.T) {
	var (
		plan   = manifest{Modules: []module{{Tag: "v2.7.0"}, {Tag: "network/demo/v2.7.0"}}}
		remote = refs{"refs/heads/main": "sha", "refs/tags/v2.7.0": "tag", "refs/tags/v2.7.0^{}": "sha"}
	)
	missing, err := plan.missingTags("sha", nil, remote)
	if err != nil || len(missing) != 1 || missing[0] != "network/demo/v2.7.0" {
		t.Fatalf("missing: %v, err: %v", missing, err)
	}
	if _, err := plan.missingTags("sha", refs{"refs/tags/v2.7.0": "other"}, remote); err == nil {
		t.Fatal("ignored conflicting local tag")
	}
}
