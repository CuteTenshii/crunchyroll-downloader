package main

import (
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// openStreams holds every playback token this process has open, keyed by
// content ID, so they can be released when a download ends, fails, or the
// program is interrupted. Crunchyroll counts each one against the account's
// concurrent-stream limit until it is deleted or times out.
var (
	openStreamsMu sync.Mutex
	openStreams   = map[string]string{}
)

// openStream starts playback for id and remembers its token for release.
func openStream(id string) (Episode, error) {
	ep, err := getEpisode(id)
	if err != nil {
		return ep, err
	}
	openStreamsMu.Lock()
	openStreams[id] = ep.Token
	openStreamsMu.Unlock()
	return ep, nil
}

// closeStream releases one playback token opened by openStream.
func closeStream(id string) {
	openStreamsMu.Lock()
	sToken, ok := openStreams[id]
	delete(openStreams, id)
	openStreamsMu.Unlock()
	if !ok {
		return
	}
	if err := deleteStream(id, sToken); err != nil {
		fmt.Printf("Failed to remove the player stream for %s: %v\n", id, err)
	}
}

// closeAllStreams releases every playback token still open.
func closeAllStreams() {
	openStreamsMu.Lock()
	ids := make([]string, 0, len(openStreams))
	for id := range openStreams {
		ids = append(ids, id)
	}
	openStreamsMu.Unlock()
	for _, id := range ids {
		closeStream(id)
	}
}

// releaseStreamsOnInterrupt makes Ctrl+C (or SIGTERM) release open streams
// before exiting. Without it, an interrupted run leaves its streams counting
// against the account's limit until Crunchyroll times them out.
func releaseStreamsOnInterrupt() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ch
		fmt.Println("\nInterrupted, releasing player streams...")
		closeAllStreams()
		os.Exit(130)
	}()
}
