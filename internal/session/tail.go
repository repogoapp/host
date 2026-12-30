package session

import (
	"bufio"
	"context"
	"io"
	"math"
	"os"
	"slices"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

const (
	// LineLimit matches the live-stream parser: tool results in every format
	// run to tens of KB and one Codex output line measured over 40KB, so
	// bufio's 64KB default would truncate real conversations.
	LineLimit = 16 << 20

	tailBuffer   = 256
	pollInterval = 250 * time.Millisecond
)

// ReadFile parses from byteOffset to the last complete line and returns the
// offset it stopped at; an agent is mid-write often enough that a half-line is
// the normal case.
func ReadFile(path string, byteOffset int64, p Provider, sessionID string, startSeq uint64) ([]agent.Event, int64, error) {
	return readUntil(path, byteOffset, math.MaxInt64, p, sessionID, startSeq)
}

// readUntil is ReadFile over the bytes before end.
func readUntil(path string, byteOffset, end int64, p Provider, sessionID string, startSeq uint64) ([]agent.Event, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, byteOffset, err
	}
	defer f.Close()

	if byteOffset > 0 {
		if _, err := f.Seek(byteOffset, io.SeekStart); err != nil {
			return nil, byteOffset, err
		}
	}

	var (
		events   []agent.Event
		consumed = byteOffset
		seq      = startSeq
	)

	r := bufio.NewReaderSize(io.LimitReader(f, end-byteOffset), 64<<10)
	var longLine []byte
	for {
		line, err := r.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			// No trailing newline means the writer is mid-line. Leave the
			// offset before it so the next pass re-reads it whole.
			break
		}
		// Parse borrows the reader buffer; only lines spanning buffers need a copy.
		if err == bufio.ErrBufferFull || len(longLine) > 0 {
			longLine = append(longLine, line...)
			if err == bufio.ErrBufferFull {
				continue
			}
			line = longLine
			longLine = longLine[:0]
		}
		consumed += int64(len(line))
		if len(line) > LineLimit {
			continue
		}
		for _, e := range Parse(p, line) {
			seq++
			e.Seq = seq
			e.SessionID = sessionID
			events = append(events, e)
		}
	}
	return events, consumed, nil
}

// ReadAll parses every segment of a session in order, carrying the sequence
// across file boundaries so the result reads as one conversation, then names
// each row's turn from the whole of it.
func ReadAll(m Meta, p Provider) ([]agent.Event, error) {
	if reader, ok := p.(SnapshotReader); ok {
		return reader.Snapshot(m)
	}
	segments := slices.Clone(m.Base)
	for _, path := range m.Files() {
		segments = append(segments, Segment{Path: path, End: math.MaxInt64})
	}
	return readSegments(m, p, segments)
}

// readAt is ReadAll as it answered when the session's files held size bytes,
// before anything appended since. The caller checks the result: files that
// were rewritten, or grew other than at the end, read as something else.
func readAt(m Meta, p Provider, size int64) ([]agent.Event, error) {
	if _, ok := p.(SnapshotReader); ok {
		return nil, ErrNotFound
	}
	segments := slices.Clone(m.Base)
	for _, path := range m.Files() {
		if size <= 0 {
			break
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		segments = append(segments, Segment{Path: path, End: min(size, info.Size())})
		size -= info.Size()
	}
	return readSegments(m, p, segments)
}

func readSegments(m Meta, p Provider, segments []Segment) ([]agent.Event, error) {
	var all []agent.Event
	var seq uint64
	for _, s := range segments {
		events, _, err := readUntil(s.Path, 0, s.End, p, m.ID, seq)
		if err != nil {
			if len(segments) == 1 {
				return nil, err
			}
			// A missing or unreadable segment loses that slice of history but
			// must not lose the rest.
			continue
		}
		if len(events) > 0 {
			seq = events[len(events)-1].Seq
		}
		all = append(all, events...)
	}
	if normalizer, ok := p.(Normalizer); ok {
		all = normalizer.Normalize(all)
	}
	return all, nil
}

// tail replays the file then polls it for appends. Polling rather than
// fsnotify: a 250ms stat is imperceptible, identical on every platform, and
// avoids editor-rename and coalesced-event cases.
func tail(ctx context.Context, path string, p Provider, sessionID string, out chan<- agent.Event) {
	defer close(out)

	var (
		offset int64
		seq    uint64
	)
	fix := streamNormalizer(p)

	emit := func(events []agent.Event) bool {
		for _, e := range events {
			select {
			case out <- e:
			case <-ctx.Done():
				return false
			}
		}
		return true
	}

	events, next, err := ReadFile(path, 0, p, sessionID, seq)
	if err != nil {
		return
	}
	offset = next
	if len(events) > 0 {
		seq = events[len(events)-1].Seq
	}
	if !emit(fix(events)) {
		return
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			st, err := os.Stat(path)
			if err != nil {
				// A session file can be compacted or archived out from under
				// us. Nothing useful to say; stop cleanly.
				return
			}
			switch {
			case st.Size() == offset:
				continue
			case st.Size() < offset:
				// Truncated or replaced. Re-read from the top rather than
				// seeking into the middle of a different file.
				offset, seq = 0, 0
				fix = streamNormalizer(p)
			}

			events, next, err := ReadFile(path, offset, p, sessionID, seq)
			if err != nil {
				return
			}
			offset = next
			if len(events) > 0 {
				seq = events[len(events)-1].Seq
			}
			if !emit(fix(events)) {
				return
			}
		}
	}
}

// streamNormalizer is p's fixer for one watch, or one that changes nothing.
func streamNormalizer(p Provider) func([]agent.Event) []agent.Event {
	if n, ok := p.(StreamNormalizer); ok {
		return n.NewStreamNormalizer()
	}
	return func(events []agent.Event) []agent.Event { return events }
}
