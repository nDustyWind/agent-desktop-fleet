package egress

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// FileStore keeps every desktop's rules in one JSON file. The file holds proxy passwords,
// so only its owner may read it.
type FileStore struct{ Path string }

type storeFile struct {
	Version  int              `json:"version"`
	Desktops map[string]Rules `json:"desktops"`
}

// Load reads the rules; a missing file means none.
func (s FileStore) Load() (map[string]Rules, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Rules{}, nil
	}
	if err != nil {
		return nil, err
	}
	var f storeFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	if f.Desktops == nil {
		f.Desktops = map[string]Rules{}
	}
	return f.Desktops, nil
}

// Save writes the rules atomically.
func (s FileStore) Save(all map[string]Rules) error {
	b, err := json.MarshalIndent(storeFile{Version: 1, Desktops: all}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".egress-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_ = tmp.Chmod(0o600) // Windows ignores the mode; the file is in the user's own profile there
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}
