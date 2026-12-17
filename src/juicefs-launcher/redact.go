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

// accessKeyChange matches the line in which juicefs config reports a changed
// access key, which it prints in the clear as "access-key: OLD -> NEW".
var accessKeyChange = regexp.MustCompile(`(?m)^(\s*access-key: ).*$`)

// redact masks the access key in one line of JuiceFS output.
func redact(line []byte) []byte {
	line = accessKeyField.ReplaceAll(line, []byte(`${1}"removed"`))
	return accessKeyChange.ReplaceAll(line, []byte(`${1}removed -> removed`))
}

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
		if _, err := w.out.Write(redact(w.line[:end+1])); err != nil {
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
	_, err := w.out.Write(redact(w.line))
	w.line = nil
	return err
}

// runnerFor returns the runner for a launcher mode and a function that flushes
// its streams once the commands are done. format logs the settings of a new
// filesystem, admin config prints them, and admin rotate-keys reports a changed
// access key, so format and admin pass their output through redactingWriter.
// A mount keeps the standard streams, because the FUSE client runs for as
// long as the mount does and must not write to a pipe that nobody reads. The
// client replaces the launcher, so that a stop signal reaches JuiceFS itself
// and a kill of the launcher's PID or group reaches every JuiceFS process.
func runnerFor(mode string, stdout, stderr io.Writer) (command.ExecRunner, func()) {
	if mode == "mount" {
		return command.ExecRunner{Exec: true}, func() {}
	}
	if mode != "format" && mode != "admin" {
		return command.ExecRunner{}, func() {}
	}
	out, errs := newRedactingWriter(stdout), newRedactingWriter(stderr)
	return command.ExecRunner{Stdout: out, Stderr: errs}, func() {
		_ = out.Close()
		_ = errs.Close()
	}
}
