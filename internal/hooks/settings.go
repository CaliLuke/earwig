package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/CaliLuke/earwig/internal/atomicfile"
)

// Keep the spelling, spacing and ordering of unrelated settings. Decode
// only one level at a time, using the JSON decoder's offsets to retain the
// original bytes around each value. This also avoids rounding large numbers.
type member struct {
	key           string
	prefix, value []byte
}

type collection struct {
	open  byte
	items []member
	tail  []byte
}

func split(raw []byte, open byte) (collection, error) {
	c := collection{open: open}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim(open) {
		return c, fmt.Errorf("expected %c in Claude settings", open)
	}
	start := decoder.InputOffset()
	for decoder.More() {
		var item member
		if open == '{' {
			key, keyErr := decoder.Token()
			if keyErr != nil {
				return c, keyErr
			}
			item.key, _ = key.(string)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return c, err
		}
		end := decoder.InputOffset()
		item.prefix = raw[start : end-int64(len(value))]
		item.value = value
		c.items = append(c.items, item)
		start = end
	}
	c.tail = raw[start:]
	return c, nil
}

func (c collection) bytes() []byte {
	var buf bytes.Buffer
	buf.WriteByte(c.open)
	for i, item := range c.items {
		prefix := item.prefix
		if i == 0 {
			// The old first entry may have been removed.
			if comma := bytes.IndexByte(prefix, ','); comma >= 0 && len(bytes.TrimSpace(prefix[:comma])) == 0 {
				prefix = prefix[comma+1:]
			}
		}
		buf.Write(prefix)
		buf.Write(item.value)
	}
	buf.Write(c.tail)
	return buf.Bytes()
}

func (c *collection) append(key string, value []byte) {
	prefix := ""
	if len(c.items) > 0 {
		prefix = ","
	}
	if key != "" {
		prefix += `"` + key + `":`
	}
	c.items = append(c.items, member{key, []byte(prefix), value})
}

// Invoke edit for one known key. A nil result removes that key.
func (c *collection) field(key string, edit func([]byte) ([]byte, error)) error {
	index := -1
	var raw []byte
	for i, item := range c.items {
		if item.key == key {
			if index >= 0 {
				return fmt.Errorf("duplicate settings key %q", key)
			}
			index, raw = i, item.value
		}
	}
	updated, err := edit(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	switch {
	case updated == nil && index >= 0:
		c.items = slices.Delete(c.items, index, index+1)
	case index >= 0:
		c.items[index].value = updated
	case updated != nil:
		c.append(key, updated)
	}
	return nil
}

func updateSettings(path, binary string) error {
	if !filepath.IsAbs(path) {
		return errors.New("claude settings path must be absolute")
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("refusing to replace non-regular Claude settings file")
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if binary == "" {
			return nil
		}
		data = []byte("{}\n")
	} else if err != nil {
		return err
	}
	if !json.Valid(data) {
		return errors.New("invalid Claude settings JSON")
	}
	body := bytes.TrimLeft(data, " \t\r\n")
	settings, err := split(body, '{')
	if err != nil {
		return err
	}
	if err = settings.field("hooks", func(raw []byte) ([]byte, error) { return editHooks(raw, binary) }); err != nil {
		return err
	}
	updated := bytes.Join([][]byte{data[:len(data)-len(body)], settings.bytes()}, nil)
	if bytes.Equal(updated, data) {
		return nil
	}
	if !json.Valid(updated) {
		return errors.New("invalid updated Claude settings")
	}
	return atomicfile.Write(path, updated)
}
