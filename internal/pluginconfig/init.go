package pluginconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Init creates a new settings file from the example and returns its absolute path.
func Init(path string, example []byte) (string, error) {
	if path == "" {
		path = DefaultPath()
		if _, err := os.Lstat(path); err == nil {
			return "", fmt.Errorf("create plugin config %s: %w", path, fs.ErrExist)
		}
		settings, err := Load("")
		if err != nil {
			return "", err
		}
		if settings.Path != "" {
			return "", fmt.Errorf("ClientConfig %s: %w", settings.Path, fs.ErrExist)
		}
		if path == "" {
			return "", errors.New("cannot determine the user configuration directory (use --config to select a file)")
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create plugin config directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create plugin config %s: %w", path, fs.ErrExist)
	}
	if err != nil {
		return "", fmt.Errorf("create plugin config: %w", err)
	}
	created, _ := file.Stat()
	_, writeErr := file.Write(example)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		// Only roll back the file we created if it is still at this path.
		if current, statErr := os.Lstat(path); statErr == nil && os.SameFile(created, current) {
			err = errors.Join(err, os.Remove(path))
		}
		return "", fmt.Errorf("write plugin config %s: %w", path, err)
	}
	return path, nil
}
