package report

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"odac/internal/filelock"
	"odac/internal/logx"
)

const (
	collectEvery = time.Minute

	// settle is how long a trace stays untouched, so the supervisor of the process that
	// left it still finds it and does not report the exit as well.
	settle = 10 * time.Second

	// maxPending bounds the different errors waiting; the one seen longest ago goes first.
	maxPending = 100
)

// Options configures a Collector.
type Options struct {
	BaseDir string
	// Enabled reports whether the owner agreed to error reports. Without that, crash files
	// are deleted unread and nothing is kept.
	Enabled func() bool
	// OS and OSVersion describe the host; a container cannot tell from inside.
	OS        string
	OSVersion string
}

// Collector turns crash files into pending reports and hands them out in batches (queue.go).
// It runs in odac-server; two servers
// share the directory during an update, so every pass holds a file lock.
type Collector struct {
	opts Options
	log  *logx.Logger
	now  func() time.Time

	life sync.Mutex
	stop context.CancelFunc
	done sync.WaitGroup
}

// NewCollector creates a Collector. Nothing runs until Start.
func NewCollector(opts Options) *Collector {
	return &Collector{opts: opts, log: logx.New("Report"), now: time.Now}
}

// Start collects now, which picks up what the previous server died of, and then every
// minute.
func (c *Collector) Start() {
	c.life.Lock()
	defer c.life.Unlock()
	if c.stop != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	c.done.Add(1)
	go c.loop(ctx)
}

// Stop ends the loop and waits for the pass in progress.
func (c *Collector) Stop() {
	c.life.Lock()
	cancel := c.stop
	c.stop = nil
	c.life.Unlock()
	if cancel != nil {
		cancel()
		c.done.Wait()
	}
}

func (c *Collector) loop(ctx context.Context) {
	defer c.done.Done()
	tick := time.NewTicker(collectEvery)
	defer tick.Stop()
	failed := false
	for {
		err := c.Collect()
		if err != nil && !failed {
			c.log.Error("Collecting crash files failed:", err.Error())
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (c *Collector) lock() (func(), error) {
	if err := os.MkdirAll(crashDir(c.opts.BaseDir), dirMode); err != nil {
		return nil, err
	}
	return filelock.Lock(filepath.Join(reportsDir(c.opts.BaseDir), ".lock"))
}

// Collect makes one pass over the crash directory.
func (c *Collector) Collect() error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()

	dir := crashDir(c.opts.BaseDir)
	prune(dir, c.now())
	des, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	enabled := c.opts.Enabled()
	var found []Report
	var spent []string
	for _, de := range des {
		name := de.Name()
		path := filepath.Join(dir, name)
		switch {
		case strings.HasPrefix(name, tmpPrefix):
			continue
		case strings.HasSuffix(name, crashExt):
			info, err := de.Info()
			if err != nil || !dead(path) {
				continue
			}
			if age := c.now().Sub(info.ModTime()); enabled && info.Size() > 0 && age >= 0 && age < settle {
				continue
			}
			if enabled && info.Size() > 0 {
				if r, ok := readCrash(path, name, info.ModTime()); ok {
					found = append(found, r)
				}
			}
		case enabled && strings.HasSuffix(name, noteExt):
			if r, ok := readNote(path); ok {
				found = append(found, r)
			}
		}
		spent = append(spent, path)
	}

	if !enabled {
		if err := c.forget(); err != nil {
			return err
		}
	} else if len(found) > 0 {
		// Before the files go: a crash in between counts an error twice, the other order
		// would lose it.
		if err := c.addPending(found); err != nil {
			return err
		}
	}
	for _, path := range spent {
		os.Remove(path)
	}
	return nil
}

func readCrash(path, name string, at time.Time) (Report, bool) {
	cf, ok := parseCrashName(name)
	if !ok {
		return Report{}, false
	}
	raw, err := readMax(path, maxTrace)
	if err != nil {
		return Report{}, false
	}
	typ, stack, ok := parseTrace(string(raw))
	ms := at.UnixMilli()
	return Report{
		Kind: KindCrash, Component: cf.component, Type: typ, Stack: stack,
		Count: 1, First: ms, Last: ms, Version: cf.version,
	}, ok
}

func readNote(path string) (Report, bool) {
	raw, err := readMax(path, maxTrace)
	if err != nil {
		return Report{}, false
	}
	var r Report
	return r, json.Unmarshal(raw, &r) == nil
}

func readMax(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// addPending merges reports into the queue. Caller holds the lock.
func (c *Collector) addPending(found []Report) error {
	q := c.readQueue()
	for _, r := range found {
		r.OS, r.OSVersion, r.Arch = c.opts.OS, c.opts.OSVersion, runtime.GOARCH
		if r, ok := r.Clean(); ok {
			q.Pending = add(q.Pending, r)
		}
	}
	if over := len(q.Pending) - maxPending; over > 0 {
		slices.SortStableFunc(q.Pending, func(a, b Report) int { return cmp.Compare(a.Last, b.Last) })
		q.Pending = q.Pending[over:]
	}
	return c.writeQueue(q)
}

// add counts r into the same error of the same release, or appends it: a merge across
// releases would say the wrong one still fails.
func add(pending []Report, r Report) []Report {
	key := r.Fingerprint()
	for i := range pending {
		p := &pending[i]
		if p.Version == r.Version && p.OSVersion == r.OSVersion && p.Fingerprint() == key {
			p.merge(r)
			return pending
		}
	}
	return append(pending, r)
}
