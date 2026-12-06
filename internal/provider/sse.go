package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

const maxEventBytes = 1 << 20 // one server-sent event larger than this is a broken stream

// decoder turns one server-sent event into zero or more chunks of the OpenAI stream. done reports that the upstream
// has said it is finished. A decoder is where a provider's own event format is translated.
type decoder func(event string, data []byte) (chunks []chat.Chunk, done bool, err error)

// eventStream reads a text/event-stream body one event at a time and hands the events to a decoder. It is the same
// machinery for every provider: framing, the idle limit and the rule that a stream which ends without saying it is
// done is truncated, never complete.
type eventStream struct {
	provider string
	body     io.ReadCloser
	reader   *bufio.Reader
	cancel   context.CancelFunc
	idle     time.Duration
	timer    *time.Timer
	idleHit  atomic.Bool
	decode   decoder
	queue    []chat.Chunk
	done     bool
}

func newEventStream(provider string, body io.ReadCloser, cancel context.CancelFunc, idle time.Duration, decode decoder) *eventStream {
	s := &eventStream{
		provider: provider,
		body:     body,
		reader:   bufio.NewReaderSize(body, 64<<10),
		cancel:   cancel,
		idle:     idle,
		decode:   decode,
	}
	s.timer = time.AfterFunc(time.Hour, func() {
		s.idleHit.Store(true)
		cancel()
	})
	s.timer.Stop()
	return s
}

func (s *eventStream) Recv() (chat.Chunk, error) {
	for {
		if len(s.queue) > 0 {
			c := s.queue[0]
			s.queue = s.queue[1:]
			return c, nil
		}
		if s.done {
			return chat.Chunk{}, io.EOF
		}
		s.timer.Reset(s.idle)
		event, data, err := s.nextEvent()
		s.timer.Stop()
		if err != nil {
			if s.idleHit.Load() {
				return chat.Chunk{}, &chat.UpstreamError{Provider: s.provider, Err: fmt.Errorf("%w (%s)", chat.ErrStreamIdle, s.idle)}
			}
			return chat.Chunk{}, &chat.UpstreamError{Provider: s.provider, Err: err}
		}
		chunks, done, err := s.decode(event, data)
		if err != nil {
			return chat.Chunk{}, err
		}
		s.queue, s.done = chunks, done
	}
}

func (s *eventStream) Close() error {
	s.timer.Stop()
	s.cancel()
	return s.body.Close()
}

// nextEvent returns the name and data of the next event. A stream that ends before the decoder said it was done is
// reported as truncated, because a clean end is the only evidence that the answer is complete.
func (s *eventStream) nextEvent() (string, []byte, error) {
	var data []byte
	var event string
	have := false
	for {
		line, err := s.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", nil, fmt.Errorf("the stream ended before it was finished: %w", io.ErrUnexpectedEOF)
			}
			return "", nil, err
		}
		if len(line) == 0 {
			if have {
				return event, data, nil
			}
			continue
		}
		if line[0] == ':' { // a comment, used as a keep-alive
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event = string(value)
		case "data":
			if have {
				data = append(data, '\n')
			}
			data = append(data, value...)
			have = true
			if len(data) > maxEventBytes {
				return "", nil, fmt.Errorf("an event is larger than %d bytes", maxEventBytes)
			}
		}
	}
}

// readLine reads one line without its terminator, however long it is, up to the event limit.
func (s *eventStream) readLine() ([]byte, error) {
	var line []byte
	for {
		part, isPrefix, err := s.reader.ReadLine()
		if err != nil {
			return nil, err
		}
		line = append(line, part...)
		if len(line) > maxEventBytes {
			return nil, fmt.Errorf("a line is larger than %d bytes", maxEventBytes)
		}
		if !isPrefix {
			return line, nil
		}
	}
}
