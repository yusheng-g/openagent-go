// rawrange.go — raw-byte range reads for the upload pipeline. The
// uploader hands the server the exact bytes it wrote locally (the
// "file is the artifact" contract), so it reads lines as bytes and
// parses only the first and last line of a batch (line_id bounds and
// the partition date source).
package trace

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// RawBatch is a run of consecutive complete lines, verbatim.
type RawBatch struct {
	Raw       []byte    // concatenated lines, each '\n'-terminated
	Count     int       // number of complete lines
	FirstLine int64     // line_id parsed from the first line
	LastLine  int64     // line_id parsed from the last line
	FirstTs   time.Time // ts parsed from the first line (UTC)
}

// ReadRawRange reads up to limit complete lines starting after the first
// offset complete lines (0-based, positional like ReadLinesRange),
// stopping early once the accumulated bytes exceed maxBytes — but the
// first line is always included, so a single oversized line is returned
// alone (the caller diagnoses and skips it — reject, never
// truncate). A torn trailing line is never returned.
func ReadRawRange(path string, offset, limit, maxBytes int) (RawBatch, error) {
	f, err := os.Open(path)
	if err != nil {
		return RawBatch{}, fmt.Errorf("trace raw range: %w", err)
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	var batch RawBatch
	var lastRaw []byte
	n := 0
	for batch.Count < limit {
		raw, err := r.ReadBytes('\n')
		if err == io.EOF {
			break // torn tail (if any) is not a complete line
		}
		if err != nil {
			return RawBatch{}, fmt.Errorf("trace raw range: %w", err)
		}
		n++
		if n <= offset {
			continue
		}
		if batch.Count > 0 && len(batch.Raw)+len(raw) > maxBytes {
			// Byte cap reached after at least one line: return this
			// page, the next call resumes after it.
			break
		}
		if batch.Count == 0 {
			var probe struct {
				LineID int64     `json:"line_id"`
				Ts     time.Time `json:"ts"`
			}
			if err := json.Unmarshal(raw, &probe); err != nil {
				return RawBatch{}, fmt.Errorf("trace raw range: first line (pos %d): %w", n, err)
			}
			batch.FirstLine, batch.FirstTs = probe.LineID, probe.Ts.UTC()
		}
		batch.Raw = append(batch.Raw, raw...)
		batch.Count++
		lastRaw = append(lastRaw[:0], raw...)
	}
	if lastRaw != nil {
		var probe struct {
			LineID int64 `json:"line_id"`
		}
		if err := json.Unmarshal(lastRaw, &probe); err != nil {
			return RawBatch{}, fmt.Errorf("trace raw range: last line: %w", err)
		}
		batch.LastLine = probe.LineID
	}
	return batch, nil
}

// CountLines returns the number of complete (newline-terminated) lines.
// A torn tail does not count.
func CountLines(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("trace count: %w", err)
	}
	defer f.Close()

	r := bufio.NewReader(f)
	buf := make([]byte, 64*1024)
	n := 0
	for {
		c, err := r.Read(buf)
		for i := 0; i < c; i++ {
			if buf[i] == '\n' {
				n++
			}
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, fmt.Errorf("trace count: %w", err)
		}
	}
}
