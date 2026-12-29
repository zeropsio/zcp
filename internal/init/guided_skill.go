package init

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/runtime"
)

// generateGuidedSkill materializes the guided-skill SUBTREE (the router
// SKILL.md plus the phases/*.md progressive-disclosure files) into EVERY
// agent-discovery root, to match the local guided preference (.zcp marker,
// the source of truth):
//   - guided enabled (and not authoring): write the whole embedded subtree.
//   - guided off: remove it, so a plain `zcp init` leaves a clean tree.
//   - authoring: leave the maintainer's tree untouched (guided is user-only).
//
// Every root gets the same tree because guided is agent-neutral — an agent
// that discovers skills under .agents/skills/ must find what Claude Code
// finds under .claude/skills/ (content.GuidedSkillDirsRel owns the list).
//
// The files zcp writes are removed before each write; a file a person added
// beside them stays, and a directory of that name holding another skill is left
// alone, as is a symlink that leads somewhere (docs/spec-workflows.md §8 DR-18).
// Every file is reached through a handle on the project and then on the skill's
// own directory, so no symlink, however late it is put there, takes zcp out of
// them. The embed has dropped no file yet: the first one it drops is named to
// removeGuidedSkill too.
//
// Spec: docs/spec-guided-mode.md.
func generateGuidedSkill(baseDir string, rt runtime.Info) error {
	if rt.Authoring {
		return nil
	}
	files, err := content.ReadGuidedSkillTree()
	if err != nil {
		return fmt.Errorf("read guided skill tree: %w", err)
	}
	project, err := os.OpenRoot(baseDir)
	if err != nil {
		return fmt.Errorf("open the project: %w", err)
	}
	defer project.Close()
	on := content.GuidedEnabled(baseDir)
	var errs []error
	for _, rel := range content.GuidedSkillDirsRel {
		kept, err := placeGuidedSkill(project, rel, files, on)
		if err != nil {
			errs = append(errs, fmt.Errorf("guided skill dir %s: %w", rel, err))
		}
		if kept != "" {
			fmt.Fprintf(os.Stderr, "zcp: %s is left as it is: %s. For zcp's guided skill rename it and run zcp init again\n", filepath.Join(baseDir, filepath.FromSlash(rel)), kept)
		}
	}
	return errors.Join(errs...)
}

// guidedSkillHeading opens the body of every guided SKILL.md zcp has written.
const guidedSkillHeading = "\n# Guided — story → architecture → working software → "

const guidedSkillFile = "SKILL.md"

// errNotPlainDir is a symlink, or anything else but a directory, in the place of
// a directory zcp writes to.
var errNotPlainDir = errors.New("it is not a plain directory")

// placeGuidedSkill writes files, zcp's guided skill, to rel of the project when on
// and removes them when not. kept says why what stands there stays as it is.
func placeGuidedSkill(project *os.Root, rel string, files []content.GuidedSkillFile, on bool) (kept string, err error) {
	if on {
		if err := dropDeadLink(project, rel); err != nil {
			return "", err
		}
	}
	skill, err := openPlainDir(project, rel)
	if errors.Is(err, fs.ErrNotExist) {
		if !on {
			return "", nil
		}
		if err := project.MkdirAll(rel, 0o755); err != nil {
			return "", err
		}
		skill, err = openPlainDir(project, rel)
	}
	if errors.Is(err, errNotPlainDir) {
		return err.Error(), nil
	}
	if err != nil {
		return fmt.Sprintf("zcp does not reach it inside the project (%v)", err), nil
	}
	defer skill.Close()
	if on {
		for _, f := range files {
			if err := errors.Join(dropDeadLink(skill, path.Dir(f.RelPath)), dropDeadLink(skill, f.RelPath)); err != nil {
				return "", err
			}
		}
	}
	if kept, err := guidedSkillTheirs(skill, files, on); kept != "" || err != nil {
		return kept, err
	}
	if err := removeGuidedSkill(skill, files); err != nil {
		return "", err
	}
	if on {
		return "", writeGuidedSkill(skill, files)
	}
	_ = project.Remove(rel) // refused while it holds a file
	return "", nil
}

// openPlainDir opens the directory name of root; a symlink there is not followed,
// also one put there while it is opened.
func openPlainDir(root *os.Root, name string) (*os.Root, error) {
	seen, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !seen.IsDir() {
		return nil, errNotPlainDir
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(seen, opened) {
		_ = dir.Close()
		return nil, errors.Join(errNotPlainDir, err)
	}
	return dir, nil
}

// dropDeadLink removes the symlink name of root when it leads nowhere: it holds
// nobody's work, and left there it would keep guided mode without its skill.
func dropDeadLink(root *os.Root, name string) error {
	if info, err := root.Lstat(name); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return nil //nolint:nilerr // nothing there, or out of reach: placeGuidedSkill says which
	}
	if _, err := os.Stat(filepath.Join(root.Name(), filepath.FromSlash(name))); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return root.Remove(name)
}

// guidedSkillTheirs says why what stands in skill is a person's, "" when files may
// be removed from it and, with write, written to it. zcp's own skill carries
// its heading in SKILL.md, which is written first and removed last, so a write
// or removal cut short still reads as zcp's; without a SKILL.md only files
// with zcp's very content do.
func guidedSkillTheirs(skill *os.Root, files []content.GuidedSkillFile, write bool) (string, error) {
	body, err := skill.ReadFile(guidedSkillFile)
	router := err == nil
	if info, statErr := skill.Lstat(guidedSkillFile); statErr == nil && !info.Mode().IsRegular() ||
		router && !strings.Contains(string(body), guidedSkillHeading) {
		return "it holds a skill zcp did not write", nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, f := range files {
		if info, err := skill.Lstat(path.Dir(f.RelPath)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		} else if !info.IsDir() {
			if write {
				return path.Dir(f.RelPath) + " in it is not a plain directory", nil
			}
			continue
		}
		info, err := skill.Lstat(f.RelPath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			if write {
				return f.RelPath + " in it is not a plain file", nil
			}
			continue
		}
		if router {
			continue
		}
		if body, err := skill.ReadFile(f.RelPath); err != nil {
			return "", err
		} else if string(body) != f.Content {
			return "it holds files zcp did not write", nil
		}
	}
	return "", nil
}

// removeGuidedSkill removes files from skill, SKILL.md last, and the directories
// in it that leaves empty. What is no plain directory or file stays.
func removeGuidedSkill(skill *os.Root, files []content.GuidedSkillFile) error {
	for _, f := range slices.Backward(files) {
		if err := removeGuidedFile(skill, f.RelPath); err != nil {
			return err
		}
	}
	return nil
}

func removeGuidedFile(skill *os.Root, rel string) error {
	sub := path.Dir(rel)
	in, err := openPlainDir(skill, sub)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotPlainDir) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Lstat(path.Base(rel))
	if err == nil && info.Mode().IsRegular() {
		err = in.Remove(path.Base(rel))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if sub != "." {
		_ = skill.Remove(sub) // refused while it holds a file
	}
	return nil
}

func writeGuidedSkill(skill *os.Root, files []content.GuidedSkillFile) error {
	for _, f := range files {
		if err := writeGuidedFile(skill, f); err != nil {
			return fmt.Errorf("write %s: %w", f.RelPath, err)
		}
	}
	return nil
}

func writeGuidedFile(skill *os.Root, f content.GuidedSkillFile) error {
	sub := path.Dir(f.RelPath)
	if err := skill.MkdirAll(sub, 0o755); err != nil {
		return err
	}
	dir, err := openPlainDir(skill, sub)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.WriteFile(path.Base(f.RelPath), []byte(f.Content), 0o644)
}
