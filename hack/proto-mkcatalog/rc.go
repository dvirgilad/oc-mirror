package main

import (
	"bytes"
	"io"
)

type io_ReadCloser = io.ReadCloser
type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }
