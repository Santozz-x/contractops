package watcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"contractops/internal/contracts/artifacts"
)

// Reader returns the raw bytes of the artifact file. It does no parsing.
type Reader interface {
	// Read returns the current content and a cheap change token (mtime and size).
	Read(ctx context.Context) (data []byte, token string, err error)
}

// FileReader reads a local caatinga.artifacts.json.
type FileReader struct{ Path string }

var _ Reader = FileReader{}

// Read implements Reader. Files larger than artifacts.MaxSize are refused
// without being loaded entirely.
func (r FileReader) Read(ctx context.Context) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	f, err := os.Open(r.Path)
	if err != nil {
		return nil, "", fmt.Errorf("watcher: cannot open artifacts file: %w", pathFree(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("watcher: cannot stat artifacts file: %w", pathFree(err))
	}
	if info.Size() > artifacts.MaxSize {
		return nil, "", fmt.Errorf("watcher: artifacts file larger than %d bytes: %w", artifacts.MaxSize, artifacts.ErrTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(f, artifacts.MaxSize+1))
	if err != nil {
		return nil, "", fmt.Errorf("watcher: cannot read artifacts file: %w", pathFree(err))
	}
	token := strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(info.Size(), 10)
	return data, token, nil
}

// pathFree keeps the error kind (not exist, permission) and drops the path.
func pathFree(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
