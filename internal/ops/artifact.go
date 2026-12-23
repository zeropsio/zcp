package ops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// HQ's limits on an artifact (zeropsio/mate-hq:spec/artifacts.md).
const (
	ArtifactMaxBytes = 20 << 20
	ArtifactMaxFiles = 200
)

func artifactRefusal(format string, args ...any) error {
	return platform.NewPlatformError(platform.ErrInvalidParameter, fmt.Sprintf(format, args...),
		"Publish one file, or a built folder with its index.html, such as dist: static files only.")
}

// ArtifactFiles reads what path names in the project cwd: one file, or every
// file of a folder at its path within it. Anyone with the link reads an
// artifact, so a folder's hidden files and folders (.env, .git) and its links
// are left out and named.
func ArtifactFiles(cwd, path string) (files []hq.ArtifactFile, leftOut []string, err error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, artifactRefusal("Name the file or folder to publish as path")
	}
	root := path
	if !filepath.IsAbs(root) {
		root = filepath.Join(cwd, root)
	}
	reader := &projectReader{root: cwd, maxBytes: ArtifactMaxBytes, what: "artifact", refuse: artifactRefusal}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, platform.NewPlatformError(platform.ErrFileNotFound, path+" is not there", "Name a file or folder in the project.")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.IsDir() {
		data, err := reader.read(path, root)
		if err != nil {
			return nil, nil, err
		}
		return []hq.ArtifactFile{{Path: filepath.Base(root), Bytes: data}}, nil, nil
	}
	err = filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("read %s: %w", file, err)
		}
		if file == root {
			return nil
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return fmt.Errorf("read %s: %w", file, err)
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(entry.Name(), ".") {
			leftOut = append(leftOut, rel)
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			leftOut = append(leftOut, rel)
			return nil
		}
		if len(files) == ArtifactMaxFiles {
			return artifactRefusal("%s has more than %d files", path, ArtifactMaxFiles)
		}
		data, err := reader.read(rel, file)
		if err != nil {
			return err
		}
		files = append(files, hq.ArtifactFile{Path: rel, Bytes: data})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if len(files) == 0 {
		return nil, nil, artifactRefusal("%s has no file to publish", path)
	}
	return files, limitRefs(leftOut), nil
}
