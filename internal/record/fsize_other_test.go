//go:build !unix

package record

import "testing"

func limitFileSize(t *testing.T, _ int64) func() error {
	t.Skip("no per-process file size limit here to make a write fail part way")
	return nil
}
