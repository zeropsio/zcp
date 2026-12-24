// Package adapters provides per-agent container-init adapters and the
// shared merge primitives they use to safely upsert ZCP-owned keys into
// pre-existing user config files without clobbering user content.
//
// The merge helpers are the load-bearing backward-compat surface:
// existing users may have hand-edited ~/.claude.json, added other MCP
// servers to ~/.codex/config.toml, or set custom fields the adapter
// doesn't know about — Upsert* preserves all of that.
package adapters

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"

	"github.com/BurntSushi/toml"

	"github.com/zeropsio/zcp/internal/content"
)

// EditJSONFile lets edit change the JSON object at path. The person and the
// agent save the file too, so edit runs again on what was saved meanwhile
// (content.RewriteManagedFile), and a file that says the same after it, whatever
// its layout, is not written: a write that does not happen loses no save.
// No file and an empty one are an empty object. A file that cannot be read as
// one, or that edit refuses, stays as it is.
func EditJSONFile(path string, edit func(data map[string]any) error) error {
	return editFile(path, content.RewriteManagedFile, decodeObject, encodeJSON, edit)
}

// EditSecretJSONFile is EditJSONFile for a file that can hold a key: one it
// creates is readable by its owner only.
func EditSecretJSONFile(path string, edit func(data map[string]any) error) error {
	return editFile(path, content.RewriteSecretFile, decodeObject, encodeJSON, edit)
}

// EditTOMLFile is EditJSONFile for a TOML file. A write encodes the file anew,
// which drops its comments.
func EditTOMLFile(path string, edit func(data map[string]any) error) error {
	return editFile(path, content.RewriteManagedFile, func(raw []byte) (map[string]any, error) {
		data := map[string]any{}
		err := toml.Unmarshal(raw, &data)
		return data, err
	}, func(data map[string]any) ([]byte, error) { return toml.Marshal(data) }, edit)
}

// LoadJSONFile is the JSON object at path as EditJSONFile hands it to edit.
func LoadJSONFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	data, err := decodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return data, nil
}

// editFile is EditJSONFile for any encoding. encode writes equal data alike.
func editFile[T any](path string, rewrite func(string, func([]byte) ([]byte, error)) error, decode func([]byte) (T, error), encode func(T) ([]byte, error), edit func(T) error) error {
	if err := EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return rewrite(path, func(old []byte) ([]byte, error) {
		data, err := decode(old)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		before, err := encode(data)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", path, err)
		}
		if err := edit(data); err != nil {
			return nil, err
		}
		after, err := encode(data)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", path, err)
		}
		if old != nil && bytes.Equal(before, after) {
			return old, nil
		}
		return after, nil
	})
}

// editSettings lets edit bring own, zcp's text of a settings file, into the file
// at path, which a person saves too. A file that then holds nothing else is own,
// byte for byte.
func editSettings(path, own string, edit func(data, own map[string]any)) error {
	return editFile(path, content.RewriteManagedFile, decodeObject, func(data map[string]any) ([]byte, error) {
		if start, err := decodeObject([]byte(own)); err != nil || reflect.DeepEqual(data, start) {
			return []byte(own), err
		}
		return encodeJSON(data)
	}, func(data map[string]any) error {
		start, err := decodeObject([]byte(own))
		if err != nil {
			return err
		}
		edit(data, start)
		return nil
	})
}

func decodeObject(raw []byte) (map[string]any, error) {
	data, err := decodeJSON[map[string]any](raw)
	if data == nil {
		data = map[string]any{}
	}
	return data, err
}

// decodeJSON reads the one JSON value in raw, nothing from an empty file. A
// number stays as it is written: a float64 would change a long one.
func decodeJSON[T any](raw []byte) (T, error) {
	var data T
	if len(bytes.TrimSpace(raw)) == 0 {
		return data, nil
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return data, err
	}
	var exact T
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return exact, dec.Decode(&exact)
}

// encodeJSON writes data as an agent does: indented by two spaces, with & < >
// as they are.
func encodeJSON[T any](data T) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err := enc.Encode(data)
	return out.Bytes(), err
}

// startWith gives an empty file zcp's starting values.
func startWith(data, own map[string]any) {
	if len(data) == 0 {
		maps.Copy(data, own)
	}
}

// fillMissing gives data the keys of defaults it does not have.
func fillMissing(data, defaults map[string]any) {
	for key, value := range defaults {
		if _, set := data[key]; !set {
			data[key] = value
		}
	}
}

// objectAt is the object at path in data, created where there is none.
func objectAt(data map[string]any, path ...string) map[string]any {
	for _, key := range path {
		next, ok := data[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			data[key] = next
		}
		data = next
	}
	return data
}

// UpsertPath sets data[path[0]][path[1]]…[path[n-1]] = value, creating
// intermediate map[string]any nodes as needed. Returns the (possibly
// mutated) root map. Keys at every level not on the path are preserved.
//
// Panics on empty path — that's a programmer error, not a runtime
// condition.
//
// Example: UpsertPath(cfg, entry, "mcpServers", "zerops") sets only the
// "zerops" key under "mcpServers"; any other "mcpServers" entries the
// user added (puppeteer, gmail, custom) survive untouched.
func UpsertPath(data map[string]any, value any, path ...string) map[string]any {
	if len(path) == 0 {
		panic("adapters.UpsertPath: empty path")
	}
	if data == nil {
		data = map[string]any{}
	}
	cursor := data
	for i, key := range path {
		if i == len(path)-1 {
			cursor[key] = value
			return data
		}
		next, ok := cursor[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			cursor[key] = next
		}
		cursor = next
	}
	return data
}

// ShallowMergeAtPath sets data[path[0]]…[path[n-1]] to a map that
// merges keys from `value` over keys already present at that path.
// Existing keys not in `value` are preserved. Useful when ZCP owns
// SOME keys of a nested object but the user (or another tool) may add
// additional keys to the same object — replacing the whole object via
// UpsertPath would drop those.
//
// Behavior:
//
//   - Target path missing or not a map → behaves like UpsertPath(value).
//   - Target path is a map → for each key in value, overwrite. Keys in
//     existing target but not in value are preserved.
//
// Shallow only — nested maps in `value` replace nested maps in target
// (no recursive merge). Sufficient for its consumers, whose entries are flat:
// zcp's server in .mcp.json, .cursor/mcp.json and Codex's config, and a
// project's trust there.
func ShallowMergeAtPath(data map[string]any, value map[string]any, path ...string) map[string]any {
	if len(path) == 0 {
		panic("adapters.ShallowMergeAtPath: empty path")
	}
	if data == nil {
		data = map[string]any{}
	}
	cursor := data
	for i, key := range path {
		if i == len(path)-1 {
			existing, ok := cursor[key].(map[string]any)
			if !ok {
				cursor[key] = value
				return data
			}
			maps.Copy(existing, value)
			return data
		}
		next, ok := cursor[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			cursor[key] = next
		}
		cursor = next
	}
	return data
}

// AppendIfMissingString returns a []any containing every existing entry
// plus `want` if not already present, preserving order (existing
// entries first, `want` appended only when new). Normalizes non-array
// existing values so hand-edited config isn't clobbered:
//
//   - nil / absent          → fresh array containing only `want`
//   - []any (canonical)     → preserved entry-for-entry
//   - scalar (string)       → wrapped to []any{scalar} so a hand-set
//     scalar value survives normalization to array form
//   - other type            → wrapped defensively so unknown future
//     schema shapes are preserved instead of dropped
func AppendIfMissingString(existing any, want string) []any {
	var out []any
	switch v := existing.(type) {
	case nil:
		out = nil
	case []any:
		out = append([]any(nil), v...)
	default:
		out = []any{v}
	}
	for _, v := range out {
		if s, ok := v.(string); ok && s == want {
			return out
		}
	}
	return append(out, want)
}

// EnsureArrayContains upserts a string into the array at
// data[path[0]]…[path[n-1]], creating intermediate map[string]any
// nodes (and the array itself) as needed. Existing entries and their
// order are preserved — see AppendIfMissingString. UpsertPath's
// counterpart for "add to a set" rather than "replace a value".
//
// Panics on empty path — programmer error, not a runtime condition.
func EnsureArrayContains(data map[string]any, value string, path ...string) map[string]any {
	if len(path) == 0 {
		panic("adapters.EnsureArrayContains: empty path")
	}
	if data == nil {
		data = map[string]any{}
	}
	cursor := data
	for i, key := range path {
		if i == len(path)-1 {
			cursor[key] = AppendIfMissingString(cursor[key], value)
			return data
		}
		next, ok := cursor[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			cursor[key] = next
		}
		cursor = next
	}
	return data
}

// EnsureArrayAt guarantees data[path[0]]…[path[n-1]] exists as an array
// WITHOUT appending anything, creating intermediate map[string]any nodes
// as needed: absent/nil → []any{}; existing array → untouched; scalar →
// wrapped to []any{scalar} (preserved, not dropped). For schema-required
// array keys (e.g. Cursor cli.json's permissions.deny, whose absence
// fails Cursor's schema validation) where ZCP must materialize the key
// but owns none of its entries.
//
// Panics on empty path — programmer error, not a runtime condition.
func EnsureArrayAt(data map[string]any, path ...string) map[string]any {
	if len(path) == 0 {
		panic("adapters.EnsureArrayAt: empty path")
	}
	if data == nil {
		data = map[string]any{}
	}
	cursor := data
	for i, key := range path {
		if i == len(path)-1 {
			switch v := cursor[key].(type) {
			case nil:
				cursor[key] = []any{}
			case []any:
				// already an array — untouched
			default:
				cursor[key] = []any{v}
			}
			return data
		}
		next, ok := cursor[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			cursor[key] = next
		}
		cursor = next
	}
	return data
}

// HasPath reports whether data has a value at the given nested path.
// Returns false if any intermediate node is missing or not a map.
// Useful for "should we upsert?" checks where the adapter wants to skip
// when the user already has a custom entry.
func HasPath(data map[string]any, path ...string) bool {
	if len(path) == 0 {
		return false
	}
	cursor := any(data)
	for _, key := range path {
		m, ok := cursor.(map[string]any)
		if !ok {
			return false
		}
		v, present := m[key]
		if !present {
			return false
		}
		cursor = v
	}
	return true
}

// writeConfigPreservingMode writes a config that can carry a secret —
// code-server's config.yaml (its login password), OpenCode's opencode.json
// (provider API keys). Unlike content.ReplaceManagedFile, whose new file is 0644
// and which writes a link to nothing at its target:
//
//   - an existing file keeps its exact mode; a brand-new one is 0600;
//   - a symlinked path is resolved and written THROUGH to its target (temp
//     file beside the target, rename onto the target, the target's mode
//     kept), so the link survives — a symlinked config is a deliberate
//     operator choice (dotfiles, secrets mounted from elsewhere) that a
//     rename onto the link path would silently destroy;
//   - a symlink that cannot be resolved (broken, permission denied along
//     the chain) skips the write with a stderr warning and a nil error —
//     on any doubt about a file this sensitive, skip.
func writeConfigPreservingMode(path string, data []byte) error {
	target := path
	mode := os.FileMode(0o600)

	fi, err := os.Lstat(path)
	switch {
	case err == nil && fi.Mode()&os.ModeSymlink != 0:
		resolved, evalErr := filepath.EvalSymlinks(path)
		if evalErr != nil {
			fmt.Fprintf(os.Stderr, "    (warning: %s is a symlink that could not be resolved, skipping: %v)\n", path, evalErr)
			return nil
		}
		targetInfo, statErr := os.Stat(resolved)
		if statErr != nil {
			fmt.Fprintf(os.Stderr, "    (warning: symlink target %s unreadable, skipping: %v)\n", resolved, statErr)
			return nil
		}
		target = resolved
		mode = targetInfo.Mode().Perm()
	case err == nil:
		mode = fi.Mode().Perm()
	case os.IsNotExist(err):
		// brand-new file — default 0600 set above.
	default:
		return fmt.Errorf("stat %s: %w", path, err)
	}

	dir := filepath.Dir(target)
	if err := EnsureDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".adapter-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename %s: %w", target, err)
	}
	return nil
}
