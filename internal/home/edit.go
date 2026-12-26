package home

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

var (
	tableLine = regexp.MustCompile(`^\s*\[([^\[\]]+)\]\s*(?:#.*)?$`)
	keyLine   = regexp.MustCompile(`^\s*([A-Za-z0-9_-]+)\s*=`)
)

// EditConfig changes values in config.toml and leaves everything else as the
// user wrote it, comments included. Keys are written as "table.key"; a nil
// value removes one. If the file is written in a way this does not understand,
// nothing changes and the error says so.
func (h Home) EditConfig(changes map[string]any) error {
	old, err := os.ReadFile(h.ConfigFile())
	if errors.Is(err, fs.ErrNotExist) {
		old, err = []byte(configTemplate), nil
	}
	if err != nil {
		return err
	}
	text := string(old)
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		if text, err = setValue(text, key, changes[key]); err != nil {
			return err
		}
	}
	// What counts is how the result reads.
	var before, after map[string]any
	if _, err := toml.Decode(string(old), &before); err != nil {
		return fmt.Errorf("%s: %w", h.ConfigFile(), err)
	}
	if before == nil {
		before = map[string]any{}
	}
	for key, value := range changes {
		put(before, key, value)
	}
	_, err = toml.Decode(text, &after)
	if want := normal(before); err != nil || !reflect.DeepEqual(want, normal(after)) {
		return fmt.Errorf("cannot change %s automatically, edit it by hand", h.ConfigFile())
	}
	if _, err := h.parseConfig([]byte(text)); err != nil {
		return err
	}
	return WriteFile(h.ConfigFile(), []byte(text), 0o600)
}

func setValue(text, key string, value any) (string, error) {
	table, name := "", key
	if i := strings.LastIndex(key, "."); i >= 0 {
		table, name = key[:i], key[i+1:]
	}
	line := ""
	if value != nil {
		var b bytes.Buffer
		if err := toml.NewEncoder(&b).Encode(map[string]any{name: value}); err != nil {
			return "", err
		}
		line = strings.TrimSpace(b.String())
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	current, start, first := "", -1, len(lines) // of the table; of any table
	if table == "" {
		start = 0
	}
	for i, l := range lines {
		if m := tableLine.FindStringSubmatch(l); m != nil {
			current, first = strings.TrimSpace(m[1]), min(first, i)
			if current == table {
				start = i + 1
			}
			continue
		}
		if m := keyLine.FindStringSubmatch(l); m != nil && m[1] == name && current == table {
			end := i + 1
			for end < len(lines) && !complete(strings.Join(lines[i:end], "\n")) { // a list over several lines
				end++
			}
			if line == "" {
				return strings.Join(slices.Delete(lines, i, end), "\n") + "\n", nil
			}
			return strings.Join(slices.Replace(lines, i, end, line), "\n") + "\n", nil
		}
	}
	switch {
	case line == "":
	case table == "":
		lines = slices.Insert(lines, first, line)
		if first < len(lines)-1 {
			lines = slices.Insert(lines, first+1, "")
		}
	case start >= 0:
		lines = slices.Insert(lines, start, line)
	default:
		lines = append(lines, "", "["+table+"]", line)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func complete(assignment string) bool {
	var v map[string]any
	_, err := toml.Decode(assignment, &v)
	return err == nil
}

func put(m map[string]any, key string, value any) {
	parts := strings.Split(key, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			if value == nil {
				return
			}
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	if value == nil {
		delete(m, parts[len(parts)-1])
		return
	}
	m[parts[len(parts)-1]] = value
}

// normal brings decoded and given values into one form, without empty tables.
func normal(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			if n := normal(e); n != nil {
				out[k] = n
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []string:
		return normal(slices.Collect(func(yield func(any) bool) {
			for _, s := range v {
				if !yield(s) {
					return
				}
			}
		}))
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = normal(e)
		}
		return out
	}
	return v
}
