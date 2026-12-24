package deployer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	deployLogName = "deploy.log"   // step-by-step deployment log
	opLogName     = "dockroll.log" // full operation log (commands and outputs)
)

// jobLog collects the two logs of one deployment in memory until the slot
// directory is known, then writes them into that directory.
type jobLog struct {
	mu     sync.Mutex
	dir    string
	deploy *os.File
	full   *os.File

	headerLines   []string // emitted first in both logs once bound
	pendingDeploy []string
	pendingFull   []string
}

func newJobLog() *jobLog { return &jobLog{} }

func stamp() string { return time.Now().Format("2006-01-02T15:04:05.000Z07:00") }

// header records a line that appears at the top of both logs when they are
// bound to the slot directory, regardless of when it was recorded.
func (l *jobLog) header(format string, args ...any) {
	if l == nil {
		return
	}
	line := stamp() + " " + fmt.Sprintf(format, args...) + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.deploy != nil || l.full != nil {
		l.writeLocked(&l.deploy, &l.pendingDeploy, line)
		l.writeLocked(&l.full, &l.pendingFull, line)
		return
	}
	l.headerLines = append(l.headerLines, line)
}

// step records a deployment step in both logs.
func (l *jobLog) step(format string, args ...any) {
	if l == nil {
		return
	}
	line := stamp() + " " + fmt.Sprintf(format, args...) + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writeLocked(&l.deploy, &l.pendingDeploy, line)
	l.writeLocked(&l.full, &l.pendingFull, line)
}

// op records a full-operation entry (commands, outputs, details) in dockroll.log.
func (l *jobLog) op(format string, args ...any) {
	if l == nil {
		return
	}
	line := stamp() + " " + fmt.Sprintf(format, args...) + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writeLocked(&l.full, &l.pendingFull, line)
}

// block appends raw multi-line output to dockroll.log, indented under title.
func (l *jobLog) block(title, content string) {
	if l == nil {
		return
	}
	content = strings.TrimRight(content, "\r\n")
	if content == "" {
		return
	}
	var b strings.Builder
	b.WriteString(stamp() + " --- " + title + " ---\n")
	for _, line := range strings.Split(content, "\n") {
		b.WriteString("    " + strings.TrimRight(line, "\r") + "\n")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writeLocked(&l.full, &l.pendingFull, b.String())
}

func (l *jobLog) writeLocked(f **os.File, pending *[]string, line string) {
	if *f != nil {
		_, _ = (*f).WriteString(line)
		return
	}
	*pending = append(*pending, line)
}

// bind creates dir and opens deploy.log / dockroll.log there (truncating old
// files from a previous deployment of the same slot), flushing buffered lines.
func (l *jobLog) bind(dir string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dir == dir && l.deploy != nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	df, err := os.OpenFile(filepath.Join(dir, deployLogName), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	ff, err := os.OpenFile(filepath.Join(dir, opLogName), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = df.Close()
		return err
	}
	l.dir = dir
	l.deploy = df
	l.full = ff
	for _, line := range l.headerLines {
		_, _ = df.WriteString(line)
		_, _ = ff.WriteString(line)
	}
	l.headerLines = nil
	for _, line := range l.pendingDeploy {
		_, _ = df.WriteString(line)
	}
	l.pendingDeploy = nil
	for _, line := range l.pendingFull {
		_, _ = ff.WriteString(line)
	}
	l.pendingFull = nil
	return nil
}

func (l *jobLog) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.deploy != nil {
		_ = l.deploy.Close()
		l.deploy = nil
	}
	if l.full != nil {
		_ = l.full.Close()
		l.full = nil
	}
}

type jobLogKey struct{}

func withJobLog(ctx context.Context, jl *jobLog) context.Context {
	return context.WithValue(ctx, jobLogKey{}, jl)
}

func jobLogFrom(ctx context.Context) *jobLog {
	if ctx == nil {
		return nil
	}
	jl, _ := ctx.Value(jobLogKey{}).(*jobLog)
	return jl
}

// opLog appends to the full operation log carried by ctx (no-op without one).
func opLog(ctx context.Context, format string, args ...any) {
	jobLogFrom(ctx).op(format, args...)
}
