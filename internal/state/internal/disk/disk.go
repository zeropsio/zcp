// Package disk opens the files of the records under internal/state. Nothing
// else may import it, so a record is read and written by its own package only.
package disk

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrNoFolder is every answer of a Dir without a folder. A read of it is also
// fs.ErrNotExist: nothing is remembered.
var ErrNoFolder error = noFolderError{}

type noFolderError struct{}

func (noFolderError) Error() string        { return "no state directory" }
func (noFolderError) Is(target error) bool { return target == fs.ErrNotExist }

// Dir is zcp's state folder. Its path is told to nobody outside internal/state
// (Path), so os cannot open what lies in it. The zero Dir is no folder.
type Dir struct{ path string }

// At is the state folder at path, "" for none.
func At(path string) Dir { return Dir{path: path} }

// None reports whether there is no state folder.
func (d Dir) None() bool { return d.path == "" }

// Path is where name lies, for a sentence or a program told the file.
func Path(d Dir, name string) string {
	return filepath.Join(d.path, filepath.FromSlash(name))
}

// at is the path of name, refused when name leaves the folder.
func at(d Dir, name string) (string, error) {
	if d.None() {
		return "", ErrNoFolder
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", fmt.Errorf("%q names nothing in the state directory", name)
	}
	return Path(d, name), nil
}

// Form is how a record lies on disk.
type Form struct {
	// Dir is the mode of the folders made for it, 0 when none is made.
	Dir fs.FileMode
	// File is the mode of the record.
	File fs.FileMode
	// Temp is the pattern (os.CreateTemp) of the file it is written to before
	// it takes the record's place. "" is the record's name and .tmp, one for
	// all writers: only for a record written under its lock.
	Temp string
}

// Read is the content of name.
func Read(d Dir, name string) ([]byte, error) {
	path, err := at(d, name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// List is what lies in the folder name, sorted by name.
func List(d Dir, name string) ([]fs.DirEntry, error) {
	path, err := at(d, name)
	if err != nil {
		return nil, err
	}
	return os.ReadDir(path)
}

// Info tells the size, the mode and the time of name.
func Info(d Dir, name string) (fs.FileInfo, error) {
	path, err := at(d, name)
	if err != nil {
		return nil, err
	}
	return os.Stat(path)
}

// Folder makes the folder name.
func Folder(d Dir, name string, mode fs.FileMode) error {
	path, err := at(d, name)
	if err != nil {
		return err
	}
	return os.MkdirAll(path, mode)
}

// Replace writes data in name's place: a reader finds the old content or the
// new, never a part of it, also when the write is cut off.
func Replace(d Dir, name string, data []byte, form Form) error {
	return ReplaceBy(d, name, form, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}, nil)
}

// ReplaceBy is Replace of content too large to hold: write streams it, and
// check, when given, sees the whole file at the path it has before it takes
// name's place. Either one's error is returned as it is and leaves name alone.
func ReplaceBy(d Dir, name string, form Form, write func(io.Writer) error, check func(path string) error) error {
	path, err := place(d, name, form)
	if err != nil {
		return err
	}
	temp, err := openTemp(path, form)
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	err = fill(temp, write)
	if err == nil && check != nil {
		err = check(temp.Name())
	}
	if err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(temp.Name())
	}
	return err
}

// Create writes data as name, fs.ErrExist when name is already there.
func Create(d Dir, name string, data []byte, form Form) error {
	path, err := place(d, name, form)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, form.File)
	if err != nil {
		return err
	}
	if err := fill(f, func(w io.Writer) error { _, err := w.Write(data); return err }); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// Touch gives name the time now, making it empty when it is not there.
func Touch(d Dir, name string, now time.Time, form Form) error {
	path, err := place(d, name, form)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, form.File)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chtimes(path, now, now)
}

// Append opens the log name for writing at its end, for a program that is
// given the file. The caller closes it.
func Append(d Dir, name string, form Form) (*os.File, error) {
	path, err := place(d, name, form)
	if err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, form.File)
}

// Scratch makes a folder of its own in the folder name, pattern as
// os.MkdirTemp reads it. done takes it away with everything in it.
func Scratch(d Dir, name, pattern string) (path string, done func(), err error) {
	in, err := at(d, name)
	if err != nil {
		return "", nil, err
	}
	path, err = os.MkdirTemp(in, pattern)
	if err != nil {
		return "", nil, err
	}
	return path, func() { _ = os.RemoveAll(path) }, nil
}

// Rename gives from's file the name to.
func Rename(d Dir, from, to string) error { return pair(d, from, to, os.Rename) }

// Link gives from's file the second name to, fs.ErrExist when to is there.
func Link(d Dir, from, to string) error { return pair(d, from, to, os.Link) }

// Remove takes name away, fs.ErrNotExist when it is not there.
func Remove(d Dir, name string) error {
	path, err := at(d, name)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// RemoveAll takes name away with everything in it.
func RemoveAll(d Dir, name string) error {
	path, err := at(d, name)
	if err != nil {
		return err
	}
	return os.RemoveAll(path)
}

func pair(d Dir, from, to string, act func(from, to string) error) error {
	was, err := at(d, from)
	if err != nil {
		return err
	}
	is, err := at(d, to)
	if err != nil {
		return err
	}
	return act(was, is)
}

// place is the path of name with its folder made.
func place(d Dir, name string, form Form) (string, error) {
	path, err := at(d, name)
	if err != nil || form.Dir == 0 {
		return path, err
	}
	if err := os.MkdirAll(filepath.Dir(path), form.Dir); err != nil {
		return "", fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	return path, nil
}

func openTemp(path string, form Form) (f *os.File, err error) {
	if form.Temp == "" {
		f, err = os.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, form.File)
	} else {
		f, err = os.CreateTemp(filepath.Dir(path), form.Temp)
	}
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(form.File); err != nil {
		return nil, errors.Join(err, f.Close(), os.Remove(f.Name()))
	}
	return f, nil
}

func fill(f *os.File, write func(io.Writer) error) error {
	if err := write(f); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}
