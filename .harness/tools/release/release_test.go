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
		home   = t.TempDir()
		remote = filepath.ToSlash(t.TempDir())
	)
	t.Chdir(work)
	// Older Git versions read ~/.gitconfig even when GIT_CONFIG_GLOBAL is set.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	mustGit(t, "init", "-q")
	mustGit(t, "symbolic-ref", "HEAD", "refs/heads/main")
	mustGit(t, "config", "user.name", "Due Test")
	mustGit(t, "config", "user.email", "due@example.com")
	mustGit(t, "init", "-q", "--bare", remote)
	mustGit(t, "--git-dir", remote, "symbolic-ref", "HEAD", "refs/heads/main")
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
	if err := run([]string{"check"}); err == nil || !strings.Contains(err.Error(), "go run ./.harness/tools/release sync") {
		t.Fatalf("expected a sync hint for the outdated root dependency, got %v", err)
	}
	if err := run([]string{"sync"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"check"}); err != nil {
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

func TestReleaseArguments(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{nil, {"tags"}, {"tags", "sha", "extra"}, {"sync", "extra"}} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "usage: go run ./.harness/tools/release") {
			t.Errorf("run(%q) should report usage before reading the repository, got %v", args, err)
		}
	}
	repository(t)
	if _, err := discover(true); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"unknown"}); err == nil || !strings.Contains(err.Error(), "unknown release command") {
		t.Fatalf("unexpected command result: %v", err)
	}
}

func TestInvalidReleaseInputs(t *testing.T) {
	repository(t)
	const child = "network/demo/go.mod"
	writeFile(t, "due.go", "package due\nconst Version =")
	if err := run([]string{"sync"}); err == nil || !strings.Contains(err.Error(), "due.go") {
		t.Fatalf("invalid version source: %v", err)
	}
	writeFile(t, "due.go", "package due\nvar other = 1\nconst (\nOther = 1\nVersion = Other\n)\n")
	if err := run([]string{"sync"}); err == nil || !strings.Contains(err.Error(), "stable Version") {
		t.Fatalf("non-literal version: %v", err)
	}
	writeFile(t, "due.go", "package due\nconst Version = \"v2.7.0\"\n")
	writeFile(t, "invalid path/go.mod", "module example.com/invalid\n")
	mustGit(t, "add", "--", "invalid path/go.mod")
	if err := run([]string{"sync"}); err == nil || !strings.Contains(err.Error(), "invalid module directory") {
		t.Fatalf("invalid directory: %v", err)
	}
	mustGit(t, "rm", "--cached", "--", "invalid path/go.mod", child)
	if err := run([]string{"sync"}); err == nil || !strings.Contains(err.Error(), "tracked") {
		t.Fatalf("untracked child module: %v", err)
	}
	writeFile(t, child, "module\n")
	mustGit(t, "add", "--", child)
	if err := run([]string{"sync"}); err == nil || !strings.Contains(err.Error(), child) {
		t.Fatalf("malformed go.mod: %v", err)
	}
}

func TestVerifyDownloadFailure(t *testing.T) {
	repository(t)
	if _, err := discover(true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOPROXY", "off")
	t.Setenv("GONOPROXY", "none")
	if err := run([]string{"verify"}); err == nil || !strings.Contains(err.Error(), "go mod:") {
		t.Fatalf("expected an offline download error, got %v", err)
	}
}

func TestCheckResolved(t *testing.T) {
	const (
		version = "v2.7.0"
		child   = repo + "/network/demo/v2"
		first   = root + "@" + version
		second  = child + "@" + version
	)
	var (
		plan  = manifest{Version: version, Modules: []module{{Path: root}, {Path: child}}}
		tests = []struct{ name, output, want string }{
			{"missing", first, "unresolved modules"},
			{"duplicate", first + "\n" + first, "unexpected module resolution"},
			{"version", first + "\n" + child + "@v2.6.8", "unexpected module resolution"},
			{"replacement", first + "\n" + second + " replaced", "unexpected module resolution"},
		}
	)
	if err := plan.checkResolved(second + "\n" + first); err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := plan.checkResolved(tt.output); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %s", err, tt.want)
			}
		})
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

func TestTagReleaseRequiresMainAndOrigin(t *testing.T) {
	repository(t)
	plan, err := discover(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.publishTags("HEAD"); err == nil || !strings.Contains(err.Error(), "git rev-parse:") {
		t.Fatalf("unborn main: %v", err)
	}
	mustGit(t, "commit", "-qam", "fixture")
	sha := mustGit(t, "rev-parse", "HEAD")
	mustGit(t, "switch", "--detach", sha)
	if err := plan.publishTags(sha); err == nil || !strings.Contains(err.Error(), "git symbolic-ref:") {
		t.Fatalf("detached HEAD: %v", err)
	}
	mustGit(t, "switch", "main")
	mustGit(t, "remote", "remove", "origin")
	if err := plan.publishTags(sha); err == nil || !strings.Contains(err.Error(), "git ls-remote:") {
		t.Fatalf("missing origin: %v", err)
	}
	if tags := mustGit(t, "tag", "--list"); tags != "" {
		t.Fatalf("created tags before confirming origin/main: %s", tags)
	}
}

func TestTagReleaseRequiresAtomicPush(t *testing.T) {
	remote := repository(t)
	plan, err := discover(true)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, "commit", "-qam", "fixture")
	sha := mustGit(t, "rev-parse", "HEAD")
	mustGit(t, "push", "origin", "main")
	mustGit(t, "--git-dir", remote, "config", "receive.advertiseAtomic", "false")
	if err := plan.publishTags(sha); err == nil || !strings.Contains(err.Error(), "git push:") {
		t.Fatalf("expected atomic push rejection, got %v", err)
	}
	if tags := mustGit(t, "ls-remote", "--tags", "origin"); tags != "" {
		t.Fatalf("partial publication after atomic push rejection: %s", tags)
	}
	mustGit(t, "--git-dir", remote, "config", "receive.advertiseAtomic", "true")
	if err := plan.publishTags(sha); err != nil {
		t.Fatalf("retry with existing local tags: %v", err)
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
	writeFile(t, "untracked", "dirty")
	if err := run([]string{"tags", sha}); err == nil || !strings.Contains(err.Error(), "clean working tree") {
		t.Fatalf("dirty checkout: %v", err)
	}
	if err := os.Remove("untracked"); err != nil {
		t.Fatal(err)
	}
	mustGit(t, "tag", "v2.7.0")
	if err := plan.publishTags(sha); err == nil || !strings.Contains(err.Error(), "not an annotated tag") {
		t.Fatalf("lightweight tag: %v", err)
	}
	if tags := mustGit(t, "ls-remote", "--tags", "origin"); tags != "" {
		t.Fatalf("failed validation published tags: %s", tags)
	}
	mustGit(t, "tag", "-d", "v2.7.0")
	mustGit(t, "tag", "unrelated")
	if err := run([]string{"tags", sha}); err != nil {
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
	mustGit(t, "config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "url."+remote+".insteadOf", "https://"+repo)
	if err := run([]string{"verify"}); err != nil {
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
