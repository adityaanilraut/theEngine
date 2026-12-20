package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/adityaanilraut/theEngine/internal/textutil"
)

// ForegroundShell limits a delegated shell to the lifetime of its agent.
func ForegroundShell() *Tool { return bash(nil) }

func bash(jobs *Jobs) *Tool {
	description := "Run a shell command and return its combined output. Uses bash or sh on Unix and cmd.exe on Windows."
	params := map[string]any{
		"command": Param("string", "Command to run"),
		"cwd":     Param("string", "Working directory for the command (default: current directory)"),
		"timeout": Param("integer", "Timeout in seconds (default 120, max 600)"),
	}
	if jobs != nil {
		description += " Use background=true to start a job, then check it with job_output."
		params["background"] = Param("boolean", "Run as a background job and return its id immediately")
		params["timeout"] = Param("integer", "Timeout in seconds (default 120 for foreground, max 600; optional for background)")
	}
	return &Tool{
		Name:        "bash",
		Description: description,
		Params:      Object([]string{"command"}, params),
		MainArgKey:  "command",
		Run: Typed(func(ctx context.Context, in struct {
			Command    string
			Cwd        string
			Timeout    int
			Background bool
		}) (string, error) {
			if strings.TrimSpace(in.Command) == "" {
				return "", errors.New("command is required")
			}
			if in.Cwd != "" {
				fi, err := os.Stat(in.Cwd)
				if err != nil {
					return "", fmt.Errorf("invalid cwd: %w", err)
				}
				if !fi.IsDir() {
					return "", fmt.Errorf("cwd %q is not a directory", in.Cwd)
				}
			}
			if in.Background {
				if jobs == nil {
					return "", errors.New("background commands are unavailable to child agents")
				}
				var bgTimeout time.Duration
				if in.Timeout > 0 {
					bgTimeout = min(time.Duration(in.Timeout)*time.Second, 10*time.Minute)
				}
				return jobs.start(ctx, in.Command, in.Cwd, bgTimeout)
			}
			timeout := 120 * time.Second
			if in.Timeout > 0 {
				timeout = min(time.Duration(in.Timeout)*time.Second, 10*time.Minute)
			}
			out, err := runCommand(ctx, in.Command, in.Cwd, timeout, true)
			return out, err
		}),
	}
}

// RunCommand executes a shell command with a timeout and returns its combined
// output (capped with a head/tail buffer). When ctx carries an update callback
// via WithUpdate, completed lines are streamed live (first 5 lines, then
// rate-limited to one line per 150ms).
func RunCommand(ctx context.Context, command, cwd string, timeout time.Duration) (string, error) {
	return runCommand(ctx, command, cwd, timeout, false)
}

func runCommand(ctx context.Context, command, cwd string, timeout time.Duration, spill bool) (string, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := shellCommand(ctx, command)
	cmd.Dir = cwd
	out := &headTailBuffer{headMax: 512 << 10, tailMax: 512 << 10}
	if spill {
		out.spillAfter = MaxOutput - 200
	}
	cmd.Stdout, cmd.Stderr = out, out
	var stream *streamUpdateWriter
	if fn, ok := ctx.Value(updateKey{}).(func(string)); ok && fn != nil {
		stream = &streamUpdateWriter{dst: out, emit: fn}
		cmd.Stdout, cmd.Stderr = stream, stream
	}
	err := cmd.Run()
	if stream != nil {
		stream.Flush()
	}
	spillPath := out.closeSpill()
	if err != nil {
		switch ctx.Err() {
		case context.Canceled:
			err = context.Canceled
		case context.DeadlineExceeded:
			err = fmt.Errorf("timed out after %s: %w", timeout, context.DeadlineExceeded)
		}
	}
	if out.Len() == 0 && err == nil {
		return "(no output)", nil
	}
	s := out.String()
	if spillPath != "" {
		s += "\n[full output saved to " + spillPath + "]"
	}
	return s, err
}

// streamUpdateWriter wraps a headTailBuffer and emits completed non-empty
// lines to emit: the first 5 lines immediately, then at most one every 150ms.
type streamUpdateWriter struct {
	mu       sync.Mutex
	dst      *headTailBuffer
	emit     func(string)
	partial  []byte
	emitted  int
	lastEmit time.Time
}

func (w *streamUpdateWriter) Write(p []byte) (int, error) {
	_, _ = w.dst.Write(p)
	var toEmit []string
	w.mu.Lock()
	w.partial = append(w.partial, p...)
	for {
		idx := bytes.IndexByte(w.partial, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(strings.TrimRight(string(w.partial[:idx]), "\r"))
		w.partial = w.partial[idx+1:]
		if line == "" {
			continue
		}
		now := time.Now()
		if w.emitted < 5 || now.Sub(w.lastEmit) >= 150*time.Millisecond {
			w.emitted++
			w.lastEmit = now
			toEmit = append(toEmit, textutil.OneLine(line, 120))
		}
	}
	if len(w.partial) > 4096 {
		w.partial = append([]byte(nil), w.partial[len(w.partial)-4096:]...)
	}
	w.mu.Unlock()
	for _, line := range toEmit {
		w.emit(line)
	}
	return len(p), nil
}

func (w *streamUpdateWriter) Flush() {
	w.mu.Lock()
	line := strings.TrimSpace(strings.TrimRight(string(w.partial), "\r\n"))
	w.partial = nil
	emit := false
	if line != "" {
		if w.emitted < 5 || time.Since(w.lastEmit) >= 150*time.Millisecond {
			w.emitted++
			w.lastEmit = time.Now()
			emit = true
		}
	}
	w.mu.Unlock()
	if emit {
		w.emit(textutil.OneLine(line, 120))
	}
}

// headTailBuffer is a concurrency-safe writer that caps memory by retaining
// the first headMax bytes and last tailMax bytes of output. When spillAfter > 0
// (and <= headMax), once output exceeds spillAfter bytes it saves the full
// unclipped stream to a temporary file.
type headTailBuffer struct {
	mu          sync.Mutex
	head        []byte
	tail        []byte
	omitted     int
	headMax     int
	tailMax     int
	spillAfter  int
	spillFile   *os.File
	spillFailed bool
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.spillAfter > 0 && !b.spillFailed {
		if b.spillFile == nil && b.omitted == 0 && len(b.head)+len(b.tail)+len(p) > b.spillAfter {
			f, err := os.CreateTemp("", "theengine-bash-*.log")
			if err != nil {
				b.spillFailed = true
			} else {
				_, werr1 := f.Write(b.head)
				_, werr2 := f.Write(b.tail)
				if werr1 != nil || werr2 != nil {
					_ = f.Close()
					_ = os.Remove(f.Name())
					b.spillFailed = true
				} else {
					b.spillFile = f
				}
			}
		}
		if b.spillFile != nil {
			if _, err := b.spillFile.Write(p); err != nil {
				name := b.spillFile.Name()
				_ = b.spillFile.Close()
				_ = os.Remove(name)
				b.spillFile = nil
				b.spillFailed = true
			}
		}
	}
	rem := p
	if len(b.head) < b.headMax {
		n := min(len(rem), b.headMax-len(b.head))
		b.head = append(b.head, rem[:n]...)
		rem = rem[n:]
	}
	if len(rem) > 0 {
		var dropped int
		b.tail, dropped = trimTail(append(b.tail, rem...), b.tailMax, b.tailMax)
		b.omitted += dropped
	}
	return len(p), nil
}

// trimTail shrinks buf to keep bytes once its length exceeds trigger bytes,
// returning the updated slice and the number of dropped leading bytes.
func trimTail(buf []byte, trigger, keep int) ([]byte, int) {
	if len(buf) <= trigger {
		return buf, 0
	}
	drop := len(buf) - keep
	if len(buf) > keep*2 {
		return append([]byte(nil), buf[drop:]...), drop
	}
	copy(buf, buf[drop:])
	return buf[:keep], drop
}

func (b *headTailBuffer) closeSpill() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.spillFile == nil {
		return ""
	}
	name := b.spillFile.Name()
	err := b.spillFile.Close()
	b.spillFile = nil
	if err != nil || b.spillFailed {
		_ = os.Remove(name)
		return ""
	}
	return name
}

func (b *headTailBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.head) + len(b.tail) + b.omitted
}

func (b *headTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.omitted == 0 {
		return string(b.head) + string(b.tail)
	}
	return string(b.head) + fmt.Sprintf("\n... [%d bytes omitted] ...\n", b.omitted) + string(b.tail)
}

type jobOutputInput struct {
	ID          int
	Wait        int
	WaitFor     string `json:"wait_for"`
	Offset      *int64
	Incremental bool
	Tail        int
}

func jobOutput(jobs *Jobs) *Tool {
	return &Tool{
		Name: "job_output", LegacyName: "task_output",
		Description: "Show status and output of a background shell command, agent or question. Without an id, list all jobs (or combine with wait to wait for any running job to finish). Read another page with next_offset or incremental=true when has_more is true. Supports tail and wait/wait_for.",
		Params: Object(nil, map[string]any{
			"id":          Param("integer", "Job id (omit to list all jobs, or with wait to wait for any running job)"),
			"wait":        Param("integer", "Seconds to wait for the job (or any job if id is omitted) to finish or match wait_for (max 300)"),
			"wait_for":    Param("string", "Regular expression to wait for in job output (returns early once matched; defaults wait to 30s if omitted)"),
			"offset":      Param("integer", "Byte offset to read from (use next_offset from a previous call)"),
			"incremental": Param("boolean", "Return the next page from the job's shared read cursor"),
			"tail":        Param("integer", "Show the last N lines without advancing the shared read cursor"),
		}),
		MainArgKey: "id",
		ReadOnly:   true,
		Run:        Typed(jobs.output),
	}
}

func (jobs *Jobs) output(ctx context.Context, in jobOutputInput) (string, error) {
	if in.ID == 0 {
		if in.Wait > 0 {
			if err := jobs.waitAny(ctx, time.Duration(min(in.Wait, 300))*time.Second); err != nil {
				return "", err
			}
		}
		return jobs.list(), nil
	}
	j := jobs.get(in.ID)
	if j == nil {
		return "", fmt.Errorf("no job %d", in.ID)
	}
	var waitRe *regexp.Regexp
	if in.WaitFor != "" {
		var err error
		if waitRe, err = regexp.Compile(in.WaitFor); err != nil {
			return "", fmt.Errorf("invalid wait_for regex: %w", err)
		}
	}
	waitSecs := in.Wait
	if waitRe != nil && waitSecs <= 0 {
		waitSecs = 30
	}
	if waitSecs > 0 {
		timer := time.NewTimer(time.Duration(min(waitSecs, 300)) * time.Second)
		defer timer.Stop()
		if waitRe != nil {
			for !j.out.matches(waitRe) {
				ch := j.out.waitCh()
				if j.out.matches(waitRe) {
					break
				}
				select {
				case <-ch:
				case <-j.done:
					goto ready
				case <-timer.C:
					goto ready
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
		} else {
			select {
			case <-j.done:
			case <-timer.C:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
ready:
	var chunk string
	var nextOffset, dropped int64
	var hasMore bool
	if in.Tail > 0 {
		chunk, nextOffset = j.out.tailLines(in.Tail)
		chunk = textutil.Truncate(chunk, jobOutputPageSize)
	} else {
		j.mu.Lock()
		var offset int64
		if in.Incremental {
			offset = j.lastOffset
		} else if in.Offset != nil {
			offset = max(*in.Offset, 0)
		}
		chunk, nextOffset, dropped, hasMore = j.out.readPage(offset)
		// An explicit offset past the shared cursor leaves a gap.
		if offset <= j.lastOffset && nextOffset > j.lastOffset {
			j.lastOffset = nextOffset
		}
		j.mu.Unlock()
	}
	var body strings.Builder
	if dropped > 0 {
		fmt.Fprintf(&body, "[%d older bytes dropped from buffer]\n", dropped)
	}
	if chunk == "" && (in.Incremental || in.Offset != nil) {
		body.WriteString("(no new output)")
	} else {
		body.WriteString(chunk)
	}
	return fmt.Sprintf("job %d [%s] (pid %d, %s, next_offset=%d, has_more=%t) %s\n%s",
		j.id, j.status(), j.pid, j.elapsed(), nextOffset, hasMore, textutil.OneLine(j.cmd, 300), body.String()), nil
}

func jobKill(jobs *Jobs) *Tool {
	return &Tool{
		Name: "job_kill", LegacyName: "task_stop",
		Description: "Stop a background job.",
		Params:      Object([]string{"id"}, map[string]any{"id": Param("integer", "Job id")}),
		MainArgKey:  "id",
		ReadOnly:    false,
		Run: Typed(func(ctx context.Context, in struct{ ID int }) (string, error) {
			return jobs.kill(ctx, in.ID)
		}),
	}
}

func (jobs *Jobs) kill(ctx context.Context, id int) (string, error) {
	j := jobs.get(id)
	if j == nil {
		return "", fmt.Errorf("no job %d", id)
	}
	j.cancel()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-j.done:
	case <-timer.C:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return fmt.Sprintf("job %d [%s]", j.id, j.status()), nil
}
