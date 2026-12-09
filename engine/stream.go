package engine

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
)

// The streams of a container's output, as the API numbers them.
const (
	streamStdout = 1
	streamStderr = 2
)

// maxLog is how much of a container's output is kept for those who ask
// for it later; the oldest goes first.
const maxLog = 16 << 20

// chunk is one piece of a program's output, of the run numbered run.
type chunk struct {
	stream byte
	data   []byte
	run    int
}

// output is what a program wrote, kept for those who read it as it
// comes (attach, logs that follow) and those who ask later (logs).
type output struct {
	mu   sync.Mutex
	more *sync.Cond
	// chunks are the pieces kept, first the one numbered dropped.
	chunks  []chunk
	dropped int
	size    int
	// run is the number of the run that writes now, or wrote last; a
	// restart's is the next. ended says that it has written all.
	run   int
	ended bool
}

func newOutput() *output {
	o := &output{}
	o.more = sync.NewCond(&o.mu)
	return o
}

// writer is where a program's stream is written into the output.
func (o *output) writer(stream byte) io.Writer { return outputWriter{o, stream} }

type outputWriter struct {
	out    *output
	stream byte
}

func (w outputWriter) Write(p []byte) (int, error) {
	o := w.out
	o.mu.Lock()
	defer o.mu.Unlock()
	o.chunks = append(o.chunks, chunk{w.stream, append([]byte(nil), p...), o.run})
	o.size += len(p)
	for o.size > maxLog && len(o.chunks) > 1 {
		o.size -= len(o.chunks[0].data)
		o.chunks = o.chunks[1:]
		o.dropped++
	}
	o.more.Broadcast()
	return len(p), nil
}

// resume has the output go on after its end, for the program of a
// restart.
func (o *output) resume() {
	o.mu.Lock()
	o.run++
	o.ended = false
	o.mu.Unlock()
}

// end says that the program has written all it will.
func (o *output) end() {
	o.mu.Lock()
	o.ended = true
	o.more.Broadcast()
	o.mu.Unlock()
}

// position is where the output is now: the number of its next piece.
func (o *output) position() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.dropped + len(o.chunks)
}

// copyTo writes the output's pieces from the one numbered from on to w,
// each framed unless raw (on a terminal there is one stream, as it is).
// With follow it goes on as pieces come, until the output's end or
// until stop is closed; without, it ends with what there is.
func (o *output) copyTo(w io.Writer, from int, follow, raw bool, stdout, stderr bool, stop <-chan struct{}) {
	// A reader that leaves wakes the wait below.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-stop:
			o.mu.Lock()
			o.more.Broadcast()
			o.mu.Unlock()
		case <-done:
		}
	}()
	flush := func() bool {
		if f, ok := w.(interface{ Flush() error }); ok {
			return f.Flush() == nil
		} else if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return true
	}
	// A follower follows the run it began in, to that run's end: not on
	// into a restart's.
	o.mu.Lock()
	run := o.run
	o.mu.Unlock()
	for {
		o.mu.Lock()
		for from >= o.dropped+len(o.chunks) && !o.ended && o.run == run && follow {
			select {
			case <-stop:
				o.mu.Unlock()
				return
			default:
			}
			o.more.Wait()
		}
		from = max(from, o.dropped)
		pending := append([]chunk(nil), o.chunks[from-o.dropped:]...)
		over := o.ended || o.run != run
		o.mu.Unlock()
		for _, c := range pending {
			if follow && c.run > run {
				flush()
				return
			}
			if (c.stream == streamStdout && !stdout) || (c.stream == streamStderr && !stderr) {
				continue
			}
			if err := writeChunk(w, c, raw); err != nil {
				return
			}
		}
		from += len(pending)
		if !flush() {
			return
		}
		if len(pending) == 0 && (over || !follow) {
			return
		}
		select {
		case <-stop:
			return
		default:
		}
	}
}

// writeChunk writes one piece of output: as it is, or behind the
// header of the API's multiplexed stream (u8 stream, three zero bytes,
// u32 length, big-endian).
func writeChunk(w io.Writer, c chunk, raw bool) error {
	if !raw {
		var header [8]byte
		header[0] = c.stream
		binary.BigEndian.PutUint32(header[4:], uint32(len(c.data)))
		if _, err := w.Write(header[:]); err != nil {
			return err
		}
	}
	_, err := w.Write(c.data)
	return err
}

// The content types of the API's streams.
const (
	rawStream         = "application/vnd.docker.raw-stream"
	multiplexedStream = "application/vnd.docker.multiplexed-stream"
)

func streamType(raw bool) string {
	if raw {
		return rawStream
	}
	return multiplexedStream
}

// hijack takes a request's connection over for a stream of both ways,
// as attach and exec have: the answer says so, and from then on the
// connection carries the program's input and output.
func hijack(w http.ResponseWriter, r *http.Request, contentType string) (net.Conn, *bufio.ReadWriter, error) {
	taker, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, badRequest("the connection cannot carry a stream")
	}
	conn, rw, err := taker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	answer := "HTTP/1.1 200 OK\r\nContent-Type: " + contentType + "\r\n\r\n"
	if r.Header.Get("Upgrade") != "" {
		answer = "HTTP/1.1 101 UPGRADED\r\nContent-Type: " + contentType + "\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"
	}
	_, err = rw.WriteString(answer)
	if err := errors.Join(err, rw.Flush()); err != nil {
		return nil, nil, errors.Join(err, conn.Close())
	}
	return conn, rw, nil
}
