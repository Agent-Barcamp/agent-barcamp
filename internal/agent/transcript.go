package agent

import (
	"bytes"
	"io"
	"os"
)

// transcriptSize returns a transcript's size, 0 when it does not exist yet.
func transcriptSize(path string) int64 {
	if path == "" {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// maxTranscriptScan bounds one scan; beyond it the scan keeps the tail.
const maxTranscriptScan = 64 << 20

// transcriptHas reports whether marker occurs in path after offset from,
// and the offset the next scan may start at. A file that shrank, because
// the harness replaced it, is scanned from its start. Markers are plain
// ASCII, so they appear verbatim inside the JSON lines.
func transcriptHas(path string, from int64, marker string) (bool, int64) {
	f, err := os.Open(path)
	if err != nil {
		return false, from
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, from
	}
	size := info.Size()
	if size < from {
		from = 0
	}
	if size-from > maxTranscriptScan {
		from = size - maxTranscriptScan
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return false, from
	}
	data, err := io.ReadAll(io.LimitReader(f, size-from))
	if err != nil {
		return false, from
	}
	if bytes.Contains(data, []byte(marker)) {
		return true, size
	}
	// the next scan overlaps by the marker's length, in case it was half written
	next := from + int64(len(data)) - int64(len(marker))
	if next < from {
		next = from
	}
	return false, next
}
