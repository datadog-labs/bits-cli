package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WriteFile replaces path atomically with data, readable only by the user, so
// readers never see a partial file. It creates the folder if needed. The
// temporary file is hidden and ends in .tmp, so tools that scan the folder,
// such as launchers reading .desktop entries, ignore it.
//
// NOTE: on Windows the replace fails while another process has path open, so
// readers should hold it only briefly. A process that exits mid-write leaves
// its temporary file behind, which is harmless since it is hidden.
func WriteFile(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return pathError("replace", path, err)
	}
	defer func() {
		if err == nil {
			return
		}
		if removeErr := os.Remove(f.Name()); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return errors.Join(pathError("replace", path, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return pathError("replace", path, err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return pathError("replace", path, err)
	}
	return nil
}

// pathError reads "<op> <path>: <cause>", dropping the path the cause names,
// such as a random temporary file's, so a failure that repeats reads the same
// and callers can recognize it.
func pathError(op, path string, err error) error {
	if inner := errors.Unwrap(err); inner != nil {
		err = inner
	}
	return fmt.Errorf("%s %s: %w", op, path, err)
}
