package report

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	queueFile = "queue.json"

	// maxQueueBytes bounds the queue file and an unpacked batch body when read back.
	maxQueueBytes = 4 << 20

	// BatchVersion is the "v" of a batch and of its body.
	BatchVersion = 1

	// MaxBatch bounds the reports of one batch.
	MaxBatch = 20

	// maxDaily bounds the reports that leave in one UTC day. What is over it waits and
	// goes on counting.
	maxDaily = 100

	// batchEvery is the least time between two batches. In a crash loop the same error
	// counts up in between instead of leaving once per crash.
	batchEvery = time.Hour

	// maxSent is how many sent reports are kept for the owner to look at.
	maxSent = 20

	// An unacknowledged batch goes out again after resendMin, then after twice as long each
	// time up to resendMax, and is given up after maxTries, so a batch nobody accepts
	// cannot block the reports behind it for ever.
	resendMin = 5 * time.Minute
	resendMax = 6 * time.Hour
	maxTries  = 20
)

// Batch is one package of reports as it leaves the server.
type Batch struct {
	ID   string
	Body string // base64 of the gzipped body
}

// SentReport is a report that left the server, as it was sent.
type SentReport struct {
	Batch  string          `json:"batch"`
	At     int64           `json:"at"` // unix ms
	Report json.RawMessage `json:"report"`
}

// Listing is every report the server holds, for its owner to read.
type Listing struct {
	Pending []Report          `json:"pending"` // not sent yet
	Sending []json.RawMessage `json:"sending"` // in the batch that waits for its acknowledgement
	Sent    []SentReport      `json:"sent"`    // newest last
}

// queue is one file, so that a report moves from pending to sending to sent in a single
// rename and can neither get lost nor be counted twice in between.
type queue struct {
	Pending []Report     `json:"pending,omitempty"`
	Sending *sending     `json:"sending,omitempty"`
	Sent    []SentReport `json:"sent,omitempty"`

	LastBatch int64  `json:"last_batch,omitempty"` // unix ms
	Day       string `json:"day,omitempty"`        // the UTC day DayCount is about
	DayCount  int    `json:"day_count,omitempty"`
}

// sending is a batch that may have reached the Cloud. The Cloud drops a repeated ID, so
// the body is kept as it left and never built again.
type sending struct {
	ID    string `json:"id"`
	Body  string `json:"body"`
	At    int64  `json:"at"` // of the last try, unix ms
	Tries int    `json:"tries"`
}

type batchBody struct {
	V       int               `json:"v"`
	Reports []json.RawMessage `json:"reports"`
}

func (c *Collector) queuePath() string {
	return filepath.Join(reportsDir(c.opts.BaseDir), queueFile)
}

// readQueue returns the queue; one that cannot be read starts over. Caller holds the lock.
func (c *Collector) readQueue() *queue {
	q := &queue{}
	raw, err := readMax(c.queuePath(), maxQueueBytes)
	if err != nil || json.Unmarshal(raw, q) != nil {
		return &queue{}
	}
	var pending []Report
	for _, r := range q.Pending {
		if r, ok := r.Clean(); ok {
			pending = append(pending, r)
		}
	}
	q.Pending = pending
	return q
}

func (c *Collector) writeQueue(q *queue) error {
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return writeFile(c.queuePath(), raw)
}

// forget drops what was not sent, once the owner no longer agrees. A batch that may
// already have left moves to the sent reports: it is what the owner would look for. Caller
// holds the lock.
func (c *Collector) forget() error {
	q := c.readQueue()
	changed := len(q.Pending) > 0 || q.Sending != nil
	q.Pending = nil
	q.retire()
	if len(q.Sent) == 0 {
		if err := os.Remove(c.queuePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if !changed {
		return nil
	}
	return c.writeQueue(q)
}

// Next returns the batch to send now, or nil: the one that waits for its acknowledgement
// when it is due again, else a new one from the pending reports. The try is on disk before
// the batch is handed out, so a second server or a restart does not send it as well.
func (c *Collector) Next() (*Batch, error) {
	unlock, err := c.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !c.opts.Enabled() {
		return nil, nil
	}
	q := c.readQueue()
	now := c.now()
	if q.Sending != nil && q.Sending.Tries >= maxTries && q.Sending.due(now) {
		q.retire()
		if err := c.writeQueue(q); err != nil {
			return nil, err
		}
	}
	if q.Sending == nil {
		if ok, err := q.fill(now); !ok {
			return nil, err
		}
	} else if !q.Sending.due(now) {
		return nil, nil
	}
	q.Sending.At = now.UnixMilli()
	q.Sending.Tries++
	if err := c.writeQueue(q); err != nil {
		return nil, err
	}
	return &Batch{ID: q.Sending.ID, Body: q.Sending.Body}, nil
}

// Refused takes back the try of a batch the link did not accept.
func (c *Collector) Refused(id string) error {
	return c.update(func(q *queue) bool {
		if q.Sending == nil || q.Sending.ID != id || q.Sending.Tries == 0 {
			return false
		}
		q.Sending.Tries--
		return true
	})
}

// Ack moves the batch to the sent reports if ids names it, and returns how many it found.
func (c *Collector) Ack(ids []string) (int, error) {
	n := 0
	err := c.update(func(q *queue) bool {
		if q.Sending == nil || !slices.Contains(ids, q.Sending.ID) {
			return false
		}
		q.retire()
		n = 1
		return true
	})
	return n, err
}

func (c *Collector) update(fn func(q *queue) bool) error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	q := c.readQueue()
	if !fn(q) {
		return nil
	}
	return c.writeQueue(q)
}

// List returns every report on this server. Those that left are the bytes that were sent.
func (c *Collector) List() (Listing, error) {
	l := Listing{Pending: []Report{}, Sending: []json.RawMessage{}, Sent: []SentReport{}}
	unlock, err := c.lock()
	if err != nil {
		return l, err
	}
	defer unlock()
	q := c.readQueue()
	l.Pending = append(l.Pending, q.Pending...)
	if q.Sending != nil {
		l.Sending = append(l.Sending, unpack(q.Sending.Body)...)
	}
	l.Sent = append(l.Sent, q.Sent...)
	return l, nil
}

// fill makes a batch of the oldest pending reports, unless a limit says to wait.
func (q *queue) fill(now time.Time) (bool, error) {
	// A clock set back must not hold reports until it catches up.
	if since := now.Sub(time.UnixMilli(q.LastBatch)); since >= 0 && since < batchEvery {
		return false, nil
	}
	if day := now.UTC().Format(time.DateOnly); q.Day != day {
		q.Day, q.DayCount = day, 0
	}
	n := min(len(q.Pending), MaxBatch, maxDaily-q.DayCount)
	if n <= 0 {
		return false, nil
	}
	body, err := pack(q.Pending[:n])
	if err != nil {
		return false, err
	}
	q.Sending = &sending{ID: rand.Text(), Body: body}
	q.Pending = q.Pending[n:]
	q.LastBatch = now.UnixMilli()
	q.DayCount += n
	return true, nil
}

// retire ends the batch in flight; its reports become sent ones unless it never left.
func (q *queue) retire() {
	s := q.Sending
	q.Sending = nil
	if s == nil || s.Tries == 0 {
		return
	}
	for _, r := range unpack(s.Body) {
		q.Sent = append(q.Sent, SentReport{Batch: s.ID, At: s.At, Report: r})
	}
	q.Sent = q.Sent[max(0, len(q.Sent)-maxSent):]
}

func (s *sending) due(now time.Time) bool {
	if s.Tries == 0 {
		return true
	}
	wait := resendMax
	if s.Tries < 8 { // past that the doubling is over resendMax
		wait = min(resendMin<<(s.Tries-1), resendMax)
	}
	since := now.Sub(time.UnixMilli(s.At))
	return since < 0 || since >= wait
}

func pack(reports []Report) (string, error) {
	b := batchBody{V: BatchVersion}
	for _, r := range reports {
		raw, err := json.Marshal(r)
		if err != nil {
			return "", err
		}
		b.Reports = append(b.Reports, raw)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(raw)
	if err := zw.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gz.Bytes()), nil
}

func unpack(body string) []json.RawMessage {
	gz, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(zr, maxQueueBytes))
	if err != nil {
		return nil
	}
	var b batchBody
	if json.Unmarshal(raw, &b) != nil {
		return nil
	}
	return b.Reports
}
