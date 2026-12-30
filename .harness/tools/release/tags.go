package main

import (
	"fmt"
	"strings"

	"github.com/dobyte/due/v2/errors"
)

type refs map[string]string

// Both show-ref -d and ls-remote expose annotated tags as an object plus
// a peeled ^{} entry. Compare commits rather than tag object IDs.
func readRefs(args ...string) (refs, error) {
	out, err := git(args...)
	if err != nil {
		return nil, err
	}
	result := make(refs)
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			result[fields[1]] = fields[0]
		}
	}
	return result, nil
}

func (r refs) commit(ref string) string {
	if id := r[ref+"^{}"]; id != "" {
		return id
	}
	return r[ref]
}

func (m manifest) missingTags(sha string, local, remote refs) ([]string, error) {
	var missing []string
	if remote["refs/heads/main"] != sha {
		return nil, errors.New("origin/main does not match the release commit")
	}
	for _, mod := range m.Modules {
		ref := "refs/tags/" + mod.Tag
		if id := local.commit(ref); id != "" && id != sha {
			return nil, fmt.Errorf("local %s points to %s", ref, id)
		}
		if id := remote.commit(ref); id != "" {
			if id != sha {
				return nil, fmt.Errorf("remote %s points to %s", ref, id)
			}
			continue
		}
		if local[ref] != "" && local[ref+"^{}"] == "" {
			return nil, fmt.Errorf("local %s is not an annotated tag", ref)
		}
		missing = append(missing, mod.Tag)
	}
	return missing, nil
}

func checkTarget(sha string) error {
	branch, err := git("symbolic-ref", "--short", "HEAD")
	if err != nil {
		return err
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if branch != "main" || head != sha {
		return errors.New("release requires main at the specified full commit SHA")
	}
	status, err := git("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("release requires a clean working tree and index")
	}
	return nil
}

func (m manifest) pending(sha string) ([]string, error) {
	if err := checkTarget(sha); err != nil {
		return nil, err
	}
	local, err := readRefs("show-ref", "-d")
	if err != nil {
		return nil, err
	}
	remote, err := readRefs("ls-remote", "origin", "refs/heads/main", "refs/tags/*")
	if err != nil {
		return nil, err
	}
	return m.missingTags(sha, local, remote)
}

func (m manifest) publishTags(sha string) error {
	missing, err := m.pending(sha)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		fmt.Println("All tags already point to", sha)
		return nil
	}
	local, err := readRefs("show-ref", "-d")
	if err != nil {
		return err
	}
	for _, tag := range missing {
		if local["refs/tags/"+tag] == "" {
			if _, err := git("tag", "-a", "-m", "Release "+tag, tag, sha); err != nil {
				return err
			}
		}
	}
	// Recheck origin/main and every target before the one atomic update.
	// Never fall back to individual pushes or move a published tag.
	missing, err = m.pending(sha)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	args := []string{"push", "--atomic", "--no-follow-tags", "origin"}
	for _, tag := range missing {
		ref := "refs/tags/" + tag
		args = append(args, ref+":"+ref)
	}
	if _, err := git(args...); err != nil {
		return err
	}
	missing, err = m.pending(sha)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing tags after push: %v", missing)
	}
	fmt.Printf("Verified %d tags at %s\n", len(m.Modules), sha)
	return nil
}
