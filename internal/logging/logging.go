// Package logging configures the standard library logger with a size-rotated
// file sink so a 24/7 process cannot grow an unbounded log file.
package logging

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"

	"otc-predictor/pkg/types"
)

const (
	defaultMaxSize    = 10 << 20 // 10 MB per file
	defaultMaxBackups = 5
)

type rotatingWriter struct {
	path       string
	maxSize    int64
	maxBackups int

	mu   sync.Mutex
	file *os.File
	size int64
}

func (w *rotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	if w.size+int64(len(p)) > w.maxSize {
		if err := w.rotate(); err != nil {
			return 0, err
		}
	}

	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingWriter) open() error {
	if dir := filepath.Dir(w.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.file = f
	w.size = st.Size()
	return nil
}

func (w *rotatingWriter) rotate() error {
	if w.file != nil {
		w.file.Close()
		w.file = nil
	}
	for i := w.maxBackups - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", w.path, i), fmt.Sprintf("%s.%d", w.path, i+1))
	}
	_ = os.Rename(w.path, w.path+".1")
	return w.open()
}

func (w *rotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		return err
	}
	return nil
}

// Setup configures the standard logger. It returns a closer that flushes and
// closes the file sink.
func Setup(cfg types.LoggingConfig) (io.Closer, error) {
	var writers []io.Writer
	var fileCloser io.Closer

	if cfg.File != "" {
		rw := &rotatingWriter{
			path:       cfg.File,
			maxSize:    defaultMaxSize,
			maxBackups: defaultMaxBackups,
		}
		if err := rw.open(); err != nil {
			log.Printf("⚠️ logging: file sink disabled (%v)", err)
		} else {
			writers = append(writers, rw)
			fileCloser = rw
		}
	}

	if cfg.Console {
		writers = append(writers, os.Stdout)
	}

	if len(writers) > 0 {
		log.SetOutput(io.MultiWriter(writers...))
	}
	log.SetFlags(log.LstdFlags)

	return fileCloser, nil
}
