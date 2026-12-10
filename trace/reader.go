// reader.go — the read side of the trace files: reads a trace file
// into its records. The core contract: a torn trailing line (crash
// mid-write) is tolerated and skipped.
package trace

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// ReadLines parses a trace file into its records, in file order. The
// trailing record is dropped when the file does not end with a newline:
// that is a write interrupted by a crash, not a complete event. Any other
// malformed record is a hard error — the file is the source of truth for
// the collection route and silent skips would poison reconciliation.
func ReadLines(path string) ([]Line, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("trace read: %w", err)
	}
	defer f.Close()

	r := bufio.NewReader(f)
	var lines []Line
	for {
		raw, err := r.ReadBytes('\n')
		if err == io.EOF {
			if len(raw) == 0 {
				break
			}
			// No trailing newline = torn tail from an interrupted write.
			// Drop it; the next Append resumes at this line_id.
			break
		}
		if err != nil {
			return nil, fmt.Errorf("trace read: %w", err)
		}
		var line Line
		if err := json.Unmarshal(raw, &line); err != nil {
			return nil, fmt.Errorf("trace read: line %d: %w", len(lines)+1, err)
		}
		lines = append(lines, line)
	}
	return lines, nil
}
