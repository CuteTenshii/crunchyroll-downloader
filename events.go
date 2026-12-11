package main

import (
	"encoding/json"
	"fmt"
	"sync"
)

// headless replaces the in-place ANSI progress display with one plain line when
// each track starts and finishes, so redirecting stdout to a file, a log
// collector, or a container log doesn't fill it with cursor-movement escape
// codes.
var headless bool

// jsonProgress implies headless and replaces those plain lines with one JSON
// object per line, so a caller (a GUI, a scheduler) can consume progress
// without pattern-matching human-readable text.
var jsonProgress bool

// eventMu serializes event output so interleaved goroutines can't splice two
// JSON objects onto the same line.
var eventMu sync.Mutex

// anyFailure records that at least one episode or track failed. main exits
// non-zero when it's set; previously a season that lost episodes still exited 0,
// making a partial run indistinguishable from a clean one.
var anyFailure bool

// quietOutput reports whether the ANSI progress renderer should stay silent.
func quietOutput() bool {
	return headless || jsonProgress
}

// emit writes one JSON event line. It is a no-op unless -json-progress is set.
func emit(event string, fields map[string]any) {
	if !jsonProgress {
		return
	}

	payload := make(map[string]any, len(fields)+1)
	payload["event"] = event
	for key, value := range fields {
		payload[key] = value
	}

	line, err := json.Marshal(payload)
	if err != nil {
		return
	}

	eventMu.Lock()
	fmt.Printf("%s\n", line)
	eventMu.Unlock()
}

// emitPlain writes a plain line only in headless mode without JSON, where the
// progress renderer no longer provides equivalent output.
func emitPlain(format string, args ...any) {
	if !headless || jsonProgress {
		return
	}
	eventMu.Lock()
	fmt.Printf(format+"\n", args...)
	eventMu.Unlock()
}

// noteFailure flags the run as failed so main can report it in the exit code.
func noteFailure() {
	eventMu.Lock()
	anyFailure = true
	eventMu.Unlock()
}

// failed reports whether anything failed during this run.
func failed() bool {
	eventMu.Lock()
	defer eventMu.Unlock()
	return anyFailure
}

// errText renders an error for an event field, using nil for success so the
// JSON stays uniform.
func errText(err error) any {
	if err == nil {
		return nil
	}
	return err.Error()
}
