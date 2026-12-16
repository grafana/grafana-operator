package cache

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
)

// The 16Mi limit was chosen as it is the default message size accepted by Grafana.
// 16Mi should be enough for extremely complex dashboards as well but if people
// complain, we can expose this as a config setting
const maxUncompressedSize = 16 * 1024 * 1024

func Gunzip(compressed []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	data, err := io.ReadAll(io.LimitReader(gz, maxUncompressedSize+1))
	if err != nil {
		return nil, err
	}

	if len(data) > maxUncompressedSize {
		return nil, fmt.Errorf("decompressed content exceeds %d bytes", maxUncompressedSize)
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
