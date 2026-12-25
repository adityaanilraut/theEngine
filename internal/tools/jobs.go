package tools

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/adityaanilraut/theEngine/internal/protect"
	"github.com/adityaanilraut/theEngine/internal/textutil"
)

const jobOutputPageSize = MaxOutput - 500

// job can own a process, a child agent or an interactive question.
type job struct {
	attached bool
	id       int
	pid      int
	cmd      string
	started  time.Time
	ended    time.Time
	out      tailBuffer
	done     chan struct{}
	err      error
	cancel   context.CancelFunc

	mu         sync.Mutex
	lastOffset int64
}

// Jobs owns background work for one session.
type Jobs struct {
	workers      sync.WaitGroup
	mu           sync.Mutex
	nextID       int
	finished     chan struct{}
	notices      []string
	noticeCursor uint64
	Notify       func(string)
	m            map[int]*job
}

func NewJobs() *Jobs {
	return &Jobs{m: map[int]*job{}}
}

func (js *Jobs) start(turnCtx context.Context, command, dir string, timeout time.Duration) (string, error) {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), timeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	j := &job{cmd: command, started: time.Now(), done: make(chan struct{}), cancel: cancel}
	c := shellCommand(ctx, command)
	c.Dir = dir
	if err := protect.From(turnCtx).Wrap(c); err != nil {
		cancel()
		return "", err
	}
	c.Stdout, c.Stderr = &j.out, &j.out
	if err := turnCtx.Err(); err != nil {
		cancel()
		return "", err
	}
	if err := c.Start(); err != nil {
		cancel()
		return "", err
	}
	j.pid = c.Process.Pid
	js.launch(j, func() error {
		err := c.Wait()
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("timed out after %s", timeout)
		}
		return err
	})
	return fmt.Sprintf("started background job %d (pid %d); check it with job_output", j.id, j.pid), nil
}

// Start detaches work from the tool batch. Session shutdown still cancels it.
func (js *Jobs) Start(label string, run func(context.Context) (string, error)) int {
	return js.StartAgent(label, false, run)
}

func (js *Jobs) StartAgent(label string, attached bool, run func(context.Context) (string, error)) int {
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{attached: attached, cmd: label, started: time.Now(), done: make(chan struct{}), cancel: cancel}
	js.launch(j, func() error {
		result, err := run(ctx)
		j.out.Write([]byte(result))
		return err
	})
	return j.id
}

func (js *Jobs) launch(j *job, run func() error) {
	js.mu.Lock()
	js.nextID++
	j.id = js.nextID
	js.m[j.id] = j
	js.workers.Add(1)
	js.mu.Unlock()
	go func() {
		defer js.workers.Done()
		defer j.cancel()
		j.err = run()
		j.ended = time.Now()
		js.mu.Lock()
		close(j.done)
		if js.finished != nil {
			close(js.finished)
			js.finished = nil
		}
		line := fmt.Sprintf("Task %d [%s] %s", j.id, j.status(), j.cmd)
		js.notices = append(js.notices, line)
		js.mu.Unlock()
		if js.Notify != nil {
			js.Notify(line)
		}
	}()
}

// Pending returns a stable prefix. Only a settled model step consumes it.
func (js *Jobs) Pending() (string, func()) {
	js.mu.Lock()
	defer js.mu.Unlock()
	if len(js.notices) == 0 {
		return "", nil
	}
	cursor := js.noticeCursor
	var lines []string
	size := 0
	for _, line := range js.notices {
		line = textutil.Truncate(protect.Redact(line), 4000)
		if len(lines) > 0 && size+len(line) > 4000 {
			break
		}
		size += len(line) + 1
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), func() {
		js.mu.Lock()
		defer js.mu.Unlock()
		if js.noticeCursor == cursor {
			js.notices = js.notices[len(lines):]
			js.noticeCursor++
		}
	}
}

func (js *Jobs) Notices() string {
	js.mu.Lock()
	defer js.mu.Unlock()
	lines := js.notices
	js.noticeCursor++
	js.notices = nil
	return strings.Join(lines, "\n")
}

func (js *Jobs) Reset() {
	js.KillAll()
	js.mu.Lock()
	defer js.mu.Unlock()
	clear(js.m)
	js.noticeCursor++
	js.notices = nil
}

func (js *Jobs) get(id int) *job {
	js.mu.Lock()
	defer js.mu.Unlock()
	return js.m[id]
}

func (j *job) status() string {
	select {
	case <-j.done:
		if j.err != nil {
			return "exited: " + j.err.Error()
		}
		return "exited: 0"
	default:
		return "running"
	}
}

func (j *job) elapsed() time.Duration {
	select {
	case <-j.done:
		return j.ended.Sub(j.started).Round(100 * time.Millisecond)
	default:
		return time.Since(j.started).Round(100 * time.Millisecond)
	}
}

func (js *Jobs) list() string {
	js.mu.Lock()
	defer js.mu.Unlock()
	ids := make([]int, 0, len(js.m))
	for id := range js.m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var b strings.Builder
	for _, id := range ids {
		j := js.m[id]
		fmt.Fprintf(&b, "job %d [%s] (pid %d, %s) %s\n", id, j.status(), j.pid, j.elapsed(), j.cmd)
	}
	if b.Len() == 0 {
		return "no jobs"
	}
	return b.String()
}

// LastID marks the boundary between existing jobs and a new turn.
func (js *Jobs) LastID() int {
	js.mu.Lock()
	defer js.mu.Unlock()
	return js.nextID
}

func (js *Jobs) RunningAfter(id int) bool {
	js.mu.Lock()
	defer js.mu.Unlock()
	for _, j := range js.m {
		if j.id <= id {
			continue
		}
		select {
		case <-j.done:
		default:
			return true
		}
	}
	return false
}

// Inspect handles user commands directly. Model calls use the permission layer.
func (js *Jobs) Inspect(ctx context.Context, id int, stop bool) (string, error) {
	if stop {
		return js.kill(ctx, id)
	}
	out, err := js.output(ctx, jobOutputInput{ID: id})
	return protect.Redact(out), err
}

func (js *Jobs) waitAny(ctx context.Context, timeout time.Duration) error {
	js.mu.Lock()
	var done <-chan struct{}
	for _, j := range js.m {
		select {
		case <-j.done:
			continue
		default:
		}
		if js.finished == nil {
			js.finished = make(chan struct{})
		}
		done = js.finished
		break
	}
	js.mu.Unlock()
	if done == nil {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// KillAll stops every background job and waits for cleanup.
func (js *Jobs) KillAll() {
	js.StopAfter(0)
	js.workers.Wait()
}

// RunningWithPrefix reports the ID of an active job whose label starts with prefix, or 0.
func (js *Jobs) RunningWithPrefix(prefix string) int {
	if js == nil {
		return 0
	}
	js.mu.Lock()
	defer js.mu.Unlock()
	for _, j := range js.m {
		if j.status() == "running" && strings.HasPrefix(j.cmd, prefix) {
			return j.id
		}
	}
	return 0
}

// StopAfter cancels only jobs launched since the given boundary.
func (js *Jobs) StopAfter(id int) { js.stopAfter(id, false) }

// StopAttached leaves independent background jobs running.
func (js *Jobs) StopAttached(id int) { js.stopAfter(id, true) }

func (js *Jobs) stopAfter(id int, attachedOnly bool) {
	js.mu.Lock()
	list := make([]*job, 0, len(js.m))
	for _, j := range js.m {
		if j.id > id && (!attachedOnly || j.attached) {
			list = append(list, j)
		}
	}
	js.mu.Unlock()
	for _, j := range list {
		j.cancel()
	}
	for _, j := range list {
		<-j.done
	}
}

// tailBuffer is a concurrency-safe writer that keeps the last ~1 MB and tracks
// absolute byte offsets so callers can read incrementally.
type tailBuffer struct {
	mu     sync.Mutex
	b      []byte
	base   int64
	total  int64
	notify chan struct{}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	t.total += int64(len(p))
	var drop int
	t.b, drop = trimTail(t.b, 1<<20, 512<<10)
	t.base += int64(drop)
	if t.notify != nil {
		close(t.notify)
		t.notify = nil
	}
	return len(p), nil
}

func (t *tailBuffer) waitCh() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.notify == nil {
		t.notify = make(chan struct{})
	}
	return t.notify
}

func (t *tailBuffer) matches(re *regexp.Regexp) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return re.Match(t.b)
}

func (t *tailBuffer) readPage(offset int64) (chunk string, nextOffset, dropped int64, hasMore bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if offset >= t.total {
		return "", t.total, 0, false
	}
	if offset < t.base {
		dropped = t.base - offset
		offset = t.base
	}
	start := int(offset - t.base)
	end := min(start+jobOutputPageSize, len(t.b))
	if end < len(t.b) {
		// Keep a rune together across pages when the process emitted UTF-8.
		boundary := end
		for boundary > start && !utf8.RuneStart(t.b[boundary]) {
			boundary--
		}
		if boundary > start {
			end = boundary
		}
	}
	return string(t.b[start:end]), t.base + int64(end), dropped, end < len(t.b)
}

func (t *tailBuffer) tailLines(n int) (chunk string, nextOffset int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n <= 0 || len(t.b) == 0 {
		return "", t.total
	}
	data := t.b
	// Ignore a single trailing newline when counting lines.
	end := len(data)
	if end > 0 && data[end-1] == '\n' {
		end--
	}
	pos := end
	for count := 0; count < n && pos > 0; count++ {
		idx := bytes.LastIndexByte(data[:pos], '\n')
		if idx < 0 {
			pos = 0
			break
		}
		if count == n-1 {
			pos = idx + 1
			break
		}
		pos = idx
	}
	return string(data[pos:]), t.total
}
