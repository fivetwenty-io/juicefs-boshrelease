package main

import (
	"bytes"
	"io"
	"regexp"
	"sync"

	"github.com/cloudfoundry/juicefs-release/src/juicefs-launcher/internal/command"
)

// accessKeyField matches the object store access key in the settings that
// juicefs format logs for a new filesystem and juicefs config prints. JuiceFS
// masks the secret key, session token, and encryption key there as "removed",
// but not the access key.
var accessKeyField = regexp.MustCompile(`("AccessKey":\s*)"(?:[^"\\]|\\.)*"`)

// maxRedactLine bounds the bytes held back while waiting for a newline.
const maxRedactLine = 64 << 10

// redactingWriter masks the access key in each line before it passes the line
// on. It works line by line so a key split across writes is still masked.
type redactingWriter struct {
	mu   sync.Mutex
	out  io.Writer
	line []byte
}

func newRedactingWriter(out io.Writer) *redactingWriter {
	return &redactingWriter{out: out}
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.line = append(w.line, p...)
	for {
		end := bytes.IndexByte(w.line, '\n')
		if end < 0 {
			if len(w.line) < maxRedactLine {
				return len(p), nil
			}
			end = len(w.line) - 1
		}
		if _, err := w.out.Write(accessKeyField.ReplaceAll(w.line[:end+1], []byte(`${1}"removed"`))); err != nil {
			return len(p), err
		}
		w.line = w.line[end+1:]
	}
}

// Close passes on a last line that has no newline.
func (w *redactingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.line) == 0 {
		return nil
	}
	_, err := w.out.Write(accessKeyField.ReplaceAll(w.line, []byte(`${1}"removed"`)))
	w.line = nil
	return err
}

// runnerFor returns the runner for a launcher mode and a function that flushes
// its streams once the commands are done. format logs the settings of a new
// filesystem, and admin config prints them, so both pass their output through
// redactingWriter. A mount keeps the standard streams, because the FUSE client
// can outlive the launcher and must not write to a pipe that nobody reads.
func runnerFor(mode string, stdout, stderr io.Writer) (command.ExecRunner, func()) {
	if mode != "format" && mode != "admin" {
		return command.ExecRunner{}, func() {}
	}
	out, errs := newRedactingWriter(stdout), newRedactingWriter(stderr)
	return command.ExecRunner{Stdout: out, Stderr: errs}, func() {
		_ = out.Close()
		_ = errs.Close()
	}
}
