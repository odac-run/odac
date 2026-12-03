package analytics

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
)

// BatchVersion is the "v" of a batch body (§9.6) and of a proxy drain.
const BatchVersion = 1

// MaxBatchBytes bounds a batch body before compression (§9.6). The hub refuses anything
// that inflates past it, so larger drains are split.
const MaxBatchBytes = 4 << 20

// batchHeadroom is what the fixed part of a body (keys, brackets, the dropped counters at
// their widest) can take, so a split never has to re-measure it.
const batchHeadroom = 160

// Dropped counts rows lost on the way (§9.6): pageviews, and health, 404 and bot rows
// together. Live samples are never counted: they are a sample, not a total (D24).
type Dropped struct {
	Pageviews uint64 `json:"pageviews"`
	Health    uint64 `json:"health"`
}

func (d *Dropped) add(o Dropped) {
	d.Pageviews += o.Pageviews
	d.Health += o.Health
}

func (d Dropped) zero() bool { return d.Pageviews == 0 && d.Health == 0 }

// Raw is a batch body whose rows stay the proxy's JSON. The server never rewrites a row: it
// only filters, regroups and splits them, so what the proxy sanitized reaches the hub as is.
type Raw struct {
	Pageviews []json.RawMessage `json:"pageviews"`
	Health    []json.RawMessage `json:"health"`
	NotFound  []json.RawMessage `json:"notfound"`
	Bots      []json.RawMessage `json:"bots"`
	Live      []json.RawMessage `json:"live"`
	Dropped   Dropped           `json:"dropped"`
}

var errBatchVersion = errors.New("unsupported batch version")

// parseRaw reads a drain answer or a spooled body.
func parseRaw(body []byte) (*Raw, error) {
	var in struct {
		V *int `json:"v"`
		Raw
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	if in.V == nil || *in.V != BatchVersion {
		return nil, errBatchVersion
	}
	return &in.Raw, nil
}

func (r *Raw) sections() [5]*[]json.RawMessage {
	return [5]*[]json.RawMessage{&r.Pageviews, &r.Health, &r.NotFound, &r.Bots, &r.Live}
}

var sectionKeys = [5]string{"pageviews", "health", "notfound", "bots", "live"}

// rows counts the health, 404 and bot rows, the unit of Dropped.Health.
func (r *Raw) rows() uint64 {
	return uint64(len(r.Health) + len(r.NotFound) + len(r.Bots))
}

// hasRows reports whether r carries any row or live sample. A drain of live samples
// alone (a 300 s bucket still open) is spooled like any other.
func (r *Raw) hasRows() bool {
	return len(r.Pageviews) > 0 || r.rows() > 0 || len(r.Live) > 0
}

// empty reports whether r carries nothing worth a spool entry.
func (r *Raw) empty() bool {
	return !r.hasRows() && r.Dropped.zero()
}

// merge appends o's rows and counters to r.
func (r *Raw) merge(o *Raw) {
	r.Pageviews = append(r.Pageviews, o.Pageviews...)
	r.Health = append(r.Health, o.Health...)
	r.NotFound = append(r.NotFound, o.NotFound...)
	r.Bots = append(r.Bots, o.Bots...)
	r.Live = append(r.Live, o.Live...)
	r.Dropped.add(o.Dropped)
}

// encode writes the §9.6 body, compact, with arrays never null.
func (r *Raw) encode() []byte {
	size := batchHeadroom
	for _, s := range r.sections() {
		for _, e := range *s {
			size += len(e) + 1
		}
	}
	var b bytes.Buffer
	b.Grow(size)
	b.WriteString(`{"v":1`)
	for i, s := range r.sections() {
		b.WriteString(`,"`)
		b.WriteString(sectionKeys[i])
		b.WriteString(`":[`)
		for j, e := range *s {
			if j > 0 {
				b.WriteByte(',')
			}
			b.Write(e)
		}
		b.WriteByte(']')
	}
	b.WriteString(`,"dropped":{"pageviews":`)
	b.WriteString(strconv.FormatUint(r.Dropped.Pageviews, 10))
	b.WriteString(`,"health":`)
	b.WriteString(strconv.FormatUint(r.Dropped.Health, 10))
	b.WriteString("}}")
	return b.Bytes()
}

// split cuts r into bodies of at most limit bytes each, rows in their order. The drop
// counters go with the first. A row alone never exceeds a limit: the proxy bounds every
// field.
func (r *Raw) split(limit int) []*Raw {
	room := limit - batchHeadroom
	cur := &Raw{Dropped: r.Dropped}
	out := []*Raw{cur}
	size := 0
	for i, s := range r.sections() {
		for _, e := range *s {
			if size > 0 && size+len(e)+1 > room {
				cur = &Raw{}
				out = append(out, cur)
				size = 0
			}
			dst := cur.sections()[i]
			*dst = append(*dst, e)
			size += len(e) + 1
		}
	}
	return out
}

// filter drops the rows keep refuses: every row of a site it turns off, and the pageviews
// of a site whose pageviews are paused. It runs on what the proxy drained, so rows the
// proxy recorded under the previous config (a toggle or a pause between two drains) still
// follow the hub's current setting. Rows without a readable site are dropped.
func (r *Raw) filter(keep func(site string, pageview bool) bool) {
	var probe struct {
		Site string `json:"site"`
	}
	for i, s := range r.sections() {
		kept := (*s)[:0]
		for _, e := range *s {
			probe.Site = ""
			if json.Unmarshal(e, &probe) != nil || probe.Site == "" {
				continue
			}
			if keep(probe.Site, i == 0) {
				kept = append(kept, e)
			}
		}
		clear((*s)[len(kept):])
		*s = kept
	}
}
