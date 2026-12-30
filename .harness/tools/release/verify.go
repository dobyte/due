package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Verify the versions that a consumer resolves. Submodule replace directives
// are ignored outside their main modules, and command disables workspace mode.
func (m manifest) verify() error {
	dir, err := os.MkdirTemp("", "due-consumer-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	var (
		mod  strings.Builder
		args = []string{"list", "-mod=readonly", "-m", "-f", "{{.Path}}@{{.Version}}{{if .Replace}} replaced{{end}}"}
	)
	fmt.Fprintf(&mod, "module example.com/due-consumer\n\ngo %s\n\nrequire (\n", m.Go)
	for _, item := range m.Modules {
		fmt.Fprintf(&mod, "\t%s %s\n", item.Path, m.Version)
		args = append(args, item.Path)
	}
	mod.WriteString(")\n")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod.String()), 0600); err != nil {
		return err
	}
	if _, err := command(dir, "go", "mod", "download"); err != nil {
		return err
	}
	resolved, err := command(dir, "go", args...)
	if err != nil {
		return err
	}
	if err := m.checkResolved(resolved); err != nil {
		return err
	}
	fmt.Println(resolved)
	return nil
}

func (m manifest) checkResolved(resolved string) error {
	expected := make(map[string]bool, len(m.Modules))
	for _, item := range m.Modules {
		expected[item.Path+"@"+m.Version] = true
	}
	for line := range strings.Lines(resolved) {
		id := strings.TrimSpace(line)
		if !expected[id] {
			return fmt.Errorf("unexpected module resolution: %s", id)
		}
		delete(expected, id)
	}
	if len(expected) != 0 {
		return fmt.Errorf("unresolved modules: %v", expected)
	}
	return nil
}
