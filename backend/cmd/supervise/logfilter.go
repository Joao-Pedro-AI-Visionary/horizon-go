package main

import (
	"bytes"
	"io"
	"sync"
)

// probeFilter drops the lines nats-server logs when the host's port probe
// sends an HTTP request to its port (about one per second on Render): they are
// harmless and bury the real errors. Everything else passes through.
type probeFilter struct {
	mu  sync.Mutex
	out io.Writer
	buf []byte
}

const maxLogLine = 64 << 10

func isPortProbe(line []byte) bool {
	return bytes.Contains(line, []byte("Client parser ERROR")) && bytes.Contains(line, []byte("HTTP/1."))
}

func (f *probeFilter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buf = append(f.buf, p...)
	for {
		n := bytes.IndexByte(f.buf, '\n') + 1
		if n == 0 {
			if len(f.buf) < maxLogLine {
				return len(p), nil
			}
			n = len(f.buf)
		}
		if line := f.buf[:n]; !isPortProbe(line) {
			if _, err := f.out.Write(line); err != nil {
				return 0, err
			}
		}
		f.buf = f.buf[n:]
	}
}
