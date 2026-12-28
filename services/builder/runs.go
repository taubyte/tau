package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	"github.com/taubyte/tau/services/builder/livelog"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
	storage "github.com/taubyte/tau/services/storage/client"
)

// runs.go is a builder's runs, in the process that holds them: the builder service
// serves them over its protocol, and a development cloud running no builder calls
// them in place (instance/dream). Each run writes its log here as it goes, and the
// log stays until plm seals it.

// LogsInstance is the instance of an environment's assets bucket its builds' logs
// are kept in, one version per run. A package's artifacts are the instance named by
// its id, a CID, so the two never meet.
const LogsInstance = "logs"

// maxMessage is how long one message of a log may be; a longer line is cut into
// pieces, since one line of a stranger's plm can be the whole log.
const maxMessage = 16 << 10

// maxSaid bounds what a plan says, which opens every environment job's log.
const maxSaid = 64 << 10

// Clock is what a run's events are stamped with.
type Clock interface {
	Now() time.Time
}

// Runs is a builder's runs: one at a time, each one's log kept until it is sealed
// or, unsealed, until SealWithin has passed.
type Runs struct {
	exec      builderclient.Executor
	assets    Assets
	manifests manifests.Table
	clock     Clock
	cfg       Logs
	// criticalWithin bounds each critical zone of a run.
	criticalWithin time.Duration

	mu      sync.Mutex
	running *inHand
	logs    map[string]*runLog
	// turnedAway is each run cancelled before it arrived, forgotten after SealWithin.
	turnedAway map[string]*time.Timer

	also []io.Closer
}

var _ builderclient.Builder = (*Runs)(nil)

// inHand is the run going on.
type inHand struct {
	job     string
	attempt uint32
	cancel  context.CancelFunc
	// critical is what the run is doing in a critical zone (critical.go), empty
	// outside one.
	critical string
	// cancelled is a cancel having stopped the run.
	cancelled bool
}

// runLog is one run's log and what sealing it needs.
type runLog struct {
	work  builderclient.Work
	log   *livelog.Log
	lines lineWriter
	size  int64
	cut   bool
	ended bool
	// sealed is plm's seal of the log, which ended it; the log is still followed
	// whole until expiry.
	sealed *sealed
	expiry *time.Timer
	// written orders what is written to the log, which a build may do from more than
	// one goroutine.
	written sync.Mutex
}

// NewRuns is runs executed by exec, artifacts and logs kept in assets when there is
// one, what they made published to published, events stamped by clock.
func NewRuns(exec builderclient.Executor, assets Assets, published manifests.Table, clock Clock, logs Logs) (*Runs, error) {
	if exec == nil || clock == nil {
		return nil, errors.New("builder: runs need something to run with and a clock")
	}
	logs, err := logs.withDefaults()
	if err != nil {
		return nil, err
	}
	return newRuns(exec, assets, published, clock, logs), nil
}

func newRuns(exec builderclient.Executor, assets Assets, published manifests.Table, clock Clock, logs Logs) *Runs {
	return &Runs{exec: exec, assets: assets, manifests: published, clock: clock, cfg: logs,
		criticalWithin: builderclient.CriticalWithin, logs: map[string]*runLog{}, turnedAway: map[string]*time.Timer{}}
}

// take is w in hand: its log opened, and a context its Cancel ends, as does the
// end of the call that asked for it. letGo ends it.
func (r *Runs) take(ctx context.Context, w builderclient.Work) (context.Context, *runLog, *inHand, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running != nil {
		return nil, nil, nil, connect.NewError(connect.CodeUnavailable, builderclient.ErrBusy)
	}
	key := runKey(w.JobID, w.Attempt)
	if _, cancelled := r.turnedAway[key]; cancelled {
		return nil, nil, nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: job %s was cancelled before its run arrived", builderclient.ErrTurnedAway, w.JobID))
	}
	// THE SAME RUN AGAIN replaces the log it left, whose file has the same name.
	if old, ok := r.logs[key]; ok {
		r.drop(key, old)
	}
	l, err := r.open(w)
	if err != nil {
		return nil, nil, nil, err
	}
	var cancel context.CancelFunc
	if w.Within > 0 {
		ctx, cancel = context.WithTimeout(ctx, w.Within)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	h := &inHand{job: w.JobID, attempt: w.Attempt, cancel: cancel}
	r.running = h
	r.logs[key] = l
	l.expiry = time.AfterFunc(r.cfg.SealWithin, func() { r.expire(key, l) })
	return ctx, l, h, nil
}

// letGo ends the run h, which take put in hand, and is whether a cancel stopped it.
// From here a cancel is refused: the run has ended.
func (r *Runs) letGo(h *inHand) (cancelled bool) {
	h.cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == h {
		r.running = nil
	}
	return h.cancelled
}

func runKey(job string, attempt uint32) string {
	return job + "/" + strconv.FormatUint(uint64(attempt), 10)
}

// open creates a run's log, named for its job and attempt so a retry gets its own.
// The name is computable by anyone who knows the job, which is why livelog.OwnDir
// and Create refuse a directory or file someone else planted.
func (r *Runs) open(w builderclient.Work) (*runLog, error) {
	if err := livelog.OwnDir(r.cfg.Dir); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("builder: log directory %s: %w", r.cfg.Dir, err))
	}
	sum := sha256.Sum256([]byte(w.JobID))
	name := hex.EncodeToString(sum[:12]) + "." + strconv.FormatUint(uint64(w.Attempt), 10) + ".log"
	log, err := livelog.Create(filepath.Join(r.cfg.Dir, name))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("builder: job %s: %w", w.JobID, err))
	}
	l := &runLog{work: w, log: log}
	l.lines = lineWriter{to: messages{l: l, r: r}}
	// THE LOG OPENS WITH THE RUN'S CLAIM, so it says from its first record what it is
	// the log of.
	if err := r.status(l, plmv1.JobStatus_JobStatusClaimed); err != nil {
		log.Close()
		log.Unlink()
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("builder: job %s: %w", w.JobID, err))
	}
	return l, nil
}

// Plan reads which environments the pushed commit feeds, from a checkout of that
// commit: one the repository does not hold fails there.
func (r *Runs) Plan(ctx context.Context, w builderclient.Work) (*builderv1.Planned, error) {
	ctx, l, h, err := r.take(ctx, w)
	if err != nil {
		return nil, err
	}
	defer r.letGo(h)
	said := &capped{max: maxSaid}
	environments, err := r.plan(ctx, w, io.MultiWriter(said, writer{l: l, r: r}))
	out := &builderv1.Planned{Environments: environments, Said: said.String(), Cancelled: r.letGo(h)}
	if out.Cancelled {
		out.Environments = nil
	}
	if err != nil {
		r.say(l, "error: %v\n", err)
		out.Error = err.Error()
	}
	return out, nil
}

func (r *Runs) plan(ctx context.Context, w builderclient.Work, out io.Writer) (environments []string, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("builder panicked: %v", p)
		}
	}()
	return r.exec.Plan(ctx, w, out)
}

// Build builds one environment and, once that has succeeded, publishes what it made.
// It returns once the run has ended, what it stored kept either way.
func (r *Runs) Build(ctx context.Context, w builderclient.Work) (*builderv1.Built, error) {
	ctx, l, h, err := r.take(ctx, w)
	if err != nil {
		return nil, err
	}
	defer r.letGo(h)
	out := &output{writer: writer{l: l, r: r}, runs: r, work: w, hand: h}
	if w.Prelude != "" {
		io.WriteString(out, w.Prelude)
	}
	err = r.build(ctx, w, out)
	out.mu.Lock()
	m := made{deployment: out.deployment, stored: out.stored}
	out.mu.Unlock()
	if err == nil {
		var line string
		if line, err = r.publish(ctx, h, w, m); line != "" {
			r.say(l, "%s\n", line)
		}
	}
	built := &builderv1.Built{Stored: m.stored, Cancelled: r.letGo(h)}
	if err != nil {
		r.say(l, "error: %v\n", err)
		built.Error = err.Error()
	}
	return built, nil
}

// build runs the job; a panic is a failed build, not a dead builder.
func (r *Runs) build(ctx context.Context, w builderclient.Work, out builderclient.Output) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("builder panicked: %v", p)
		}
	}()
	return r.exec.Run(ctx, w, out)
}

// Cancel stops the run in hand when it is that one. A run in a critical zone refuses,
// and so does one that has ended, whose log is still held: neither can be stopped
// any more, and its job settles as the run ends. A run this builder has not seen
// is turned away if it arrives while an unsealed log would still be held.
func (r *Runs) Cancel(_ context.Context, run *builderv1.Run) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := runKey(run.GetJobId(), run.GetAttempt())
	if h := r.running; h != nil && h.job == run.GetJobId() && h.attempt == run.GetAttempt() {
		if h.critical != "" {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: job %s is %s", builderclient.ErrNotCancellable, h.job, h.critical))
		}
		h.cancelled = true
		h.cancel()
		return nil
	}
	if _, held := r.logs[key]; held {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%w: job %s's run has ended", builderclient.ErrNotCancellable, run.GetJobId()))
	}
	if _, already := r.turnedAway[key]; !already {
		var forget *time.Timer
		forget = time.AfterFunc(r.cfg.SealWithin, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.turnedAway[key] == forget {
				delete(r.turnedAway, key)
			}
		})
		r.turnedAway[key] = forget
	}
	return nil
}

// sealed is a log's seal: its answer, once the seal has given it.
type sealed struct {
	done   chan struct{}
	answer *builderv1.Sealed
	err    error
}

// Seal ends a run's log with the status its job was settled with, and keeps a
// build's in the storage service. Followers that forked the log read it to its end;
// it is no longer here to fork. A log is sealed once: a seal sent again, its answer
// lost on the way to plm, is told what the first one was.
func (r *Runs) Seal(ctx context.Context, s *builderv1.Sealing) (*builderv1.Sealed, error) {
	key := runKey(s.GetRun().GetJobId(), s.GetRun().GetAttempt())
	r.mu.Lock()
	l, ok := r.logs[key]
	busy := ok && r.running != nil && runKey(r.running.job, r.running.attempt) == key
	var first *sealed
	if ok && !busy {
		first = l.sealed
		if first == nil {
			l.sealed = &sealed{done: make(chan struct{})}
		}
	}
	r.mu.Unlock()
	switch {
	case !ok:
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("builder: no log of attempt %d of job %s is here", s.GetRun().GetAttempt(), s.GetRun().GetJobId()))
	case busy:
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("builder: attempt %d of job %s is still running", s.GetRun().GetAttempt(), s.GetRun().GetJobId()))
	case first != nil:
		select {
		case <-first.done:
			return first.answer, first.err
		case <-ctx.Done():
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("builder: attempt %d of job %s is being sealed: %w", s.GetRun().GetAttempt(), s.GetRun().GetJobId(), ctx.Err()))
		}
	}
	answer, err := r.seal(ctx, key, l, s)
	l.sealed.answer, l.sealed.err = answer, err
	close(l.sealed.done)
	return answer, err
}

func (r *Runs) seal(ctx context.Context, key string, l *runLog, s *builderv1.Sealing) (*builderv1.Sealed, error) {
	// A SEALED LOG IS STILL FOLLOWED WHOLE for KeepSealed, so a follower that comes
	// as the run ends reads all of it; a discarded one goes at once.
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.logs[key] != l {
			return
		}
		if s.GetDiscard() {
			r.drop(key, l)
			return
		}
		l.expiry.Reset(r.cfg.KeepSealed)
	}()
	for _, line := range s.GetSaid() {
		r.say(l, "%s\n", line)
	}
	if err := r.status(l, s.GetStatus()); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("builder: job %s: writing its end into its log: %w", l.work.JobID, err))
	}
	r.end(l)
	if r.assets == nil || l.work.Environment == "" || s.GetDiscard() {
		return &builderv1.Sealed{}, nil
	}
	return r.keepLog(ctx, l)
}

// keepLog hands a sealed log to the storage service, compressed, reading it through
// a fork so its bytes stream rather than sit in memory. A store failure costs the
// log, not the seal; an unreadable log or a store that took less than all of it is
// an error.
func (r *Runs) keepLog(ctx context.Context, l *runLog) (*builderv1.Sealed, error) {
	whole, err := l.log.Fork(0)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("builder: job %s: reading back its log: %w", l.work.JobID, err))
	}
	defer whole.Close()
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.KeepWithin)
	defer stop()
	at, err := storage.NewAddress(l.work.ProjectID, l.work.Environment, storage.AssetsBucket, LogsInstance)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("builder: job %s: %w", l.work.JobID, err))
	}
	source := &counting{from: whole}
	stream := builderclient.Compressed(source)
	v, err := r.assets.Put(ctx, at, l.work.JobID+"/"+fmt.Sprintf("%020d", l.work.Attempt),
		storage.Object{ContentType: "text/plain", Metadata: map[string]string{"encoding": builderclient.LogEncoding}},
		stream)
	// A store that stopped reading early leaves the compressor writing into the pipe;
	// closing it ends that.
	stream.Close()
	switch {
	case source.err != nil:
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("builder: job %s: reading back its log: %w", l.work.JobID, source.err))
	case err != nil:
		return &builderv1.Sealed{}, nil
	case !stream.Ended():
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("builder: job %s: the storage service took %d bytes of its compressed log and stopped before its end", l.work.JobID, stream.Taken()))
	case source.n != l.log.Size():
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("builder: job %s: the storage service took %d of the %d bytes of its log", l.work.JobID, source.n, l.log.Size()))
	}
	return &builderv1.Sealed{Log: v.Record.RootCID, Bytes: uint64(source.n)}, nil
}

// Follow reads a run's log from req's offset: to its seal, or with snapshot to what
// it holds now. The read ends with ctx, which a read waiting at the log's end does
// not see on its own.
func (r *Runs) Follow(ctx context.Context, req *plmv1.FollowRequest) (builderclient.Events, error) {
	if req.GetAttempt() < 1 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("builder: attempt %d is not a run", req.GetAttempt()))
	}
	r.mu.Lock()
	l, ok := r.logs[runKey(req.GetJobId(), uint32(req.GetAttempt()))]
	r.mu.Unlock()
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("builder: no log of attempt %d of job %s is here", req.GetAttempt(), req.GetJobId()))
	}
	from := req.GetOffset()
	fork, err := l.log.Fork(from)
	if err != nil {
		if errors.Is(err, livelog.ErrOffset) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("builder: following job %s: %w", req.GetJobId(), err))
	}
	var read io.Reader = fork
	if req.GetSnapshot() {
		read = io.LimitReader(fork, l.log.Size()-from)
	}
	return &events{read: builderclient.ReadLog(read, from), fork: fork, stop: context.AfterFunc(ctx, func() { fork.Close() })}, nil
}

// events is a fork of a log, read as its events.
type events struct {
	read *builderclient.LogReader
	fork *livelog.Reader
	stop func() bool
}

func (e *events) Receive() (*plmv1.Job_Event, error) { return e.read.Next() }

func (e *events) Close() error {
	e.stop()
	return e.fork.Close()
}

// expire drops a log whose time is up: unsealed after SealWithin, since nobody
// will seal it now, and sealed after KeepSealed.
func (r *Runs) expire(key string, l *runLog) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.logs[key] == l && (r.running == nil || runKey(r.running.job, r.running.attempt) != key) {
		r.drop(key, l)
	}
}

// drop forgets a log and removes its file; readers that forked keep draining, since
// the inode outlives the name. Called holding mu.
func (r *Runs) drop(key string, l *runLog) {
	delete(r.logs, key)
	if l.expiry != nil {
		l.expiry.Stop()
	}
	r.end(l)
	l.log.Unlink()
}

// end closes a log, which releases every reader waiting at its end, the line the run
// had not ended still written.
func (r *Runs) end(l *runLog) {
	l.written.Lock()
	defer l.written.Unlock()
	if l.ended {
		return
	}
	l.ended = true
	l.lines.flush()
	l.log.Close()
}

// say is one line of the builder's own in a run's log.
func (r *Runs) say(l *runLog, format string, args ...any) {
	fmt.Fprintf(writer{l: l, r: r}, format, args...)
}

// status records a status in a run's log.
func (r *Runs) status(l *runLog, st plmv1.JobStatus) error {
	l.written.Lock()
	defer l.written.Unlock()
	if l.ended {
		return livelog.ErrClosed
	}
	if err := l.lines.flush(); err != nil {
		return err
	}
	return r.record(l, &plmv1.Job_Event{Kind: &plmv1.Job_Event_Status{Status: st}})
}

// record appends one event at this builder's instant. Called holding l.written.
func (r *Runs) record(l *runLog, ev *plmv1.Job_Event) error {
	ev.At = r.clock.Now().UnixNano()
	before := l.log.Size()
	if err := builderclient.WriteLog(l.log, ev); err != nil {
		return err
	}
	l.size += l.log.Size() - before
	return nil
}

// messages is a log's lines, each a message, dropped once the log reached its cap.
type messages struct {
	l *runLog
	r *Runs
}

func (m messages) Send(line string) error {
	if m.l.cut {
		return nil
	}
	ev := &plmv1.Job_Event{Kind: &plmv1.Job_Event_Message{Message: line}}
	if max := m.r.cfg.MaxBytes; max > 0 && m.l.size+int64(ev.SizeVT()+4) > max {
		m.l.cut = true
		ev = &plmv1.Job_Event{Kind: &plmv1.Job_Event_Message{Message: fmt.Sprintf("... the log was cut at %d bytes", m.l.size)}}
	}
	return m.r.record(m.l, ev)
}

// writer is what a run writes to its log. A full log is not a failed write: the log
// says it was cut, once, and the run carries on.
type writer struct {
	l *runLog
	r *Runs
}

func (w writer) Write(p []byte) (int, error) {
	w.l.written.Lock()
	defer w.l.written.Unlock()
	if w.l.ended {
		return 0, livelog.ErrClosed
	}
	return w.l.lines.Write(p)
}

// lineSender is where a lineWriter sends each line.
type lineSender interface {
	Send(line string) error
}

// lineWriter cuts output into lines, each a message; a line longer than maxMessage
// is sent in pieces.
type lineWriter struct {
	to      lineSender
	pending []byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		end := i
		if i < 0 {
			end = len(p)
		}
		l.pending = append(l.pending, p[:end]...)
		for len(l.pending) >= maxMessage {
			piece := string(l.pending[:maxMessage])
			l.pending = append(l.pending[:0], l.pending[maxMessage:]...)
			if err := l.to.Send(piece); err != nil {
				return n, err
			}
		}
		if i < 0 {
			return n, nil
		}
		p = p[i+1:]
		if err := l.flush(); err != nil {
			return n, err
		}
	}
	return n, nil
}

// flush sends the line held, ended or not.
func (l *lineWriter) flush() error {
	if len(l.pending) == 0 {
		return nil
	}
	line := string(l.pending)
	l.pending = l.pending[:0]
	return l.to.Send(line)
}

// capped keeps what is written up to max bytes and drops the rest, saying so once.
type capped struct {
	max  int
	buf  bytes.Buffer
	full bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	if len(p) > room && !c.full {
		c.full = true
		c.buf.WriteString("\n... the plan said more than this\n")
	}
	return len(p), nil
}

func (c *capped) String() string { return c.buf.String() }

// output is a build's builderclient.Output: its log, its artifacts kept in the
// registry by this builder, so their bytes never cross build, and the deployment it
// compiled, which the run publishes once it has succeeded.
type output struct {
	writer
	runs *Runs
	work builderclient.Work
	hand *inHand

	mu         sync.Mutex
	stored     []*builderv1.Stored
	deployment *manifests.Publication
}

func (o *output) Deploy(p manifests.Publication) error {
	if o.work.Environment == "" {
		return errors.New("builder: a plan compiles no deployment")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.deployment != nil {
		return fmt.Errorf("builder: job %s: a run compiles its environment once", o.work.JobID)
	}
	o.deployment = &p
	return nil
}

func (o *output) Asset(ctx context.Context, resourceID string, limits registry.Limits, content io.Reader) error {
	return o.keep(ctx, resourceID, false, limits, content)
}

func (o *output) Tree(ctx context.Context, resourceID string, limits registry.Limits, archive io.Reader) error {
	return o.keep(ctx, resourceID, true, limits, archive)
}

// keep keeps content in the registry as the run's artifact of resourceID, held to
// limits, as the tree of its files when tree says it is an image's archive.
func (o *output) keep(ctx context.Context, resourceID string, tree bool, limits registry.Limits, content io.Reader) error {
	switch {
	case o.work.Environment == "":
		return errors.New("builder: a plan builds nothing, so it has no artifact to keep")
	case resourceID == "":
		return errors.New("builder: an artifact needs a resource id")
	case content == nil:
		return errors.New("builder: an artifact needs content")
	case o.runs.assets == nil:
		return connect.NewError(connect.CodeUnavailable, errors.New("builder: no registry to keep an artifact in"))
	}
	id := registry.Identity{Project: o.work.ProjectID, Environment: o.work.Environment, Resource: resourceID, Commit: o.work.CommitSHA}
	keep := o.runs.assets.Keep
	if tree {
		keep = o.runs.assets.KeepTree
	}
	k, err := keep(ctx, id, limits, content)
	if err != nil {
		return fmt.Errorf("builder: job %s: keeping %s: %w", o.work.JobID, resourceID, err)
	}
	if k.CID == "" {
		return fmt.Errorf("builder: job %s: the registry named no cid for %s", o.work.JobID, resourceID)
	}
	o.mu.Lock()
	o.stored = append(o.stored, &builderv1.Stored{ResourceId: resourceID, Cid: k.CID, Bytes: k.Size})
	o.mu.Unlock()
	return nil
}

// counting counts what it hands over, and keeps the first read that failed: a log's
// size is what a seal reports, and a cid says nothing about it.
type counting struct {
	from io.Reader
	n    int64
	err  error
}

func (c *counting) Read(p []byte) (int, error) {
	n, err := c.from.Read(p)
	c.n += int64(n)
	if err != nil && !errors.Is(err, io.EOF) && c.err == nil {
		c.err = err
	}
	return n, err
}

// Close drops every log still held, and closes what Open opened.
func (r *Runs) Close() error {
	r.mu.Lock()
	if r.running != nil {
		r.running.cancel()
	}
	for key, l := range r.logs {
		r.drop(key, l)
	}
	for key, forget := range r.turnedAway {
		forget.Stop()
		delete(r.turnedAway, key)
	}
	r.mu.Unlock()
	var errs []error
	for i := len(r.also) - 1; i >= 0; i-- {
		errs = append(errs, r.also[i].Close())
	}
	r.also = nil
	return errors.Join(errs...)
}

// defaultLogDir is the scratch log directory, per uid so a shared /tmp name cannot
// be created first by another account (which livelog.OwnDir would then refuse).
func defaultLogDir() string {
	return filepath.Join(os.TempDir(), "tau-builder-logs-"+strconv.Itoa(os.Getuid()))
}
