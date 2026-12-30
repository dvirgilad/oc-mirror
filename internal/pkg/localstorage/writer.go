package localstorage

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

const writeBufferSize = 256 * 1024

var errWriterDone = errors.New("write to a closed, committed or cancelled file")

// fileWriter implements driver.FileWriter without flushing the file to the disk.
type fileWriter struct {
	file      *os.File
	buf       *bufio.Writer
	size      int64
	done      bool
	closed    bool
	committed func()
}

func newFileWriter(file *os.File, appendTo bool) (*fileWriter, error) {
	w := &fileWriter{file: file, buf: bufio.NewWriterSize(file, writeBufferSize)}
	if appendTo {
		size, err := file.Seek(0, io.SeekEnd)
		if err != nil {
			return nil, fmt.Errorf("seek to the end: %w", err)
		}
		w.size = size
	}
	return w, nil
}

func (w *fileWriter) Write(p []byte) (int, error) {
	if w.closed || w.done {
		return 0, errWriterDone
	}
	n, err := w.buf.Write(p)
	w.size += int64(n)
	return n, err //nolint:wrapcheck // io.Writer
}

func (w *fileWriter) Size() int64 { return w.size }

func (w *fileWriter) Close() error {
	if w.closed {
		return errWriterDone
	}
	w.closed = true
	var err error
	if !w.done {
		err = w.buf.Flush()
	}
	return errors.Join(err, w.file.Close())
}

func (w *fileWriter) Cancel(context.Context) error {
	if w.closed {
		return errWriterDone
	}
	w.done = true
	w.file.Close()
	return os.Remove(w.file.Name()) //nolint:wrapcheck // names the file already
}

func (w *fileWriter) Commit(context.Context) error {
	if w.closed || w.done {
		return errWriterDone
	}
	if err := w.buf.Flush(); err != nil {
		return err //nolint:wrapcheck // names the file already
	}
	w.done = true
	w.committed()
	return nil
}
