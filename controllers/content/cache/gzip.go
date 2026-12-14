package cache

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
)

const maxsize = 16 * 1024 * 1024

func Gunzip(compressed []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	data, err := io.ReadAll(io.LimitReader(gz, maxsize+1))
	if err != nil {
		return nil, err
	}

	if len(data) > maxsize {
		return nil, fmt.Errorf("decompressed content exceeds %d bytes", maxsize)
	}

	return data, nil
}

func Gzip(content []byte) ([]byte, error) {
	buf := bytes.NewBuffer([]byte{})
	gz := gzip.NewWriter(buf)

	_, err := gz.Write(content)
	if err != nil {
		return nil, err
	}

	if err := gz.Close(); err != nil {
		return nil, err
	}

	return io.ReadAll(buf)
}
