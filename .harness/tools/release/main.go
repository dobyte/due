// Command release keeps Due modules on one version. Run it from the repository root.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/errors"
)

const (
	repo = "github.com/dobyte/due"
	root = repo + "/v2"
)

type module struct {
	Path string `json:"path"`
	Tag  string `json:"tag"`
	File string `json:"file"`
}

type manifest struct {
	Version string   `json:"version"`
	Go      string   `json:"go"`
	Modules []module `json:"modules"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || (args[0] == "tags" && len(args) != 2) || (args[0] != "tags" && len(args) != 1) {
		return errors.New("usage: go run ./.harness/tools/release check|sync|verify|tags <main-sha>")
	}
	plan, err := discover(args[0] == "sync")
	if err != nil {
		return err
	}
	switch args[0] {
	case "check", "sync":
		data, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	case "tags":
		return plan.publishTags(args[1])
	case "verify":
		return plan.verify()
	default:
		return fmt.Errorf("unknown release command %q", args[0])
	}
}

func command(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func git(args ...string) (string, error) {
	return command(".", "git", args...)
}

// Read the literal without importing the application and running its initializers.
func readVersion() (string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "due.go", nil, parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	for _, decl := range f.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			v := spec.(*ast.ValueSpec)
			if len(v.Names) != 1 || v.Names[0].Name != "Version" || len(v.Values) != 1 {
				continue
			}
			lit, ok := v.Values[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			version, err := strconv.Unquote(lit.Value)
			if err == nil && regexp.MustCompile(`^v2\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`).MatchString(version) {
				return version, nil
			}
		}
	}
	return "", errors.New("due.go must declare a stable Version such as v2.7.0")
}

type dependency struct {
	Path    string `json:"Path"`
	Version string `json:"Version"`
}

type modFile struct {
	Go      string       `json:"Go"`
	Module  dependency   `json:"Module"`
	Require []dependency `json:"Require"`
}

func readModule(file string) (modFile, error) {
	var mod modFile
	data, err := command(".", "go", "mod", "edit", "-json", file)
	if err != nil {
		return mod, fmt.Errorf("%s: %w", file, err)
	}
	err = json.UnmarshalString(data, &mod)
	return mod, err
}

// Use tracked files so a local checkout or an ignored example cannot add tags.
// Validate the whole set before modifying any dependency.
func discover(syncVersions bool) (manifest, error) {
	var (
		plan       manifest
		updates    []string
		dirPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./-]*$`)
	)
	version, err := readVersion()
	if err != nil {
		return plan, err
	}
	plan.Version = version
	files, err := git("ls-files", "-z", "--", ":(glob)**/go.mod")
	if err != nil {
		return plan, err
	}
	paths := strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")
	if !slices.Contains(paths, "go.mod") || len(paths) < 2 {
		return plan, errors.New("run from the repository root with the root and child go.mod files tracked")
	}
	for _, file := range paths {
		dir := path.Dir(file)
		if dir != "." && !dirPattern.MatchString(dir) {
			return plan, fmt.Errorf("invalid module directory %q", dir)
		}
		mod, err := readModule(file)
		if err != nil {
			return plan, err
		}
		expected := path.Join(repo, dir, "v2")
		if mod.Module.Path != expected {
			return plan, fmt.Errorf("%s: expected module %s, got %s", file, expected, mod.Module.Path)
		}
		plan.Modules = append(plan.Modules, module{Path: expected, Tag: path.Join(dir, version), File: file})
		if expected == root {
			plan.Go = mod.Go
			continue
		}
		var current string
		for _, dep := range mod.Require {
			if dep.Path == root {
				current = dep.Version
				break
			}
		}
		if current != version {
			updates = append(updates, file)
		}
	}
	if len(updates) > 0 && !syncVersions {
		return plan, fmt.Errorf("expected %s@%s in %s. Run go run ./.harness/tools/release sync", root, version, strings.Join(updates, ", "))
	}
	for _, file := range updates {
		if _, err := command(".", "go", "mod", "edit", "-require="+root+"@"+version, file); err != nil {
			return plan, fmt.Errorf("%s: %w", file, err)
		}
		fmt.Fprintln(os.Stderr, "Updated", file)
	}
	return plan, nil
}
