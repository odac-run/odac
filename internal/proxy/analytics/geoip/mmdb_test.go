package geoip

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"sort"
	"testing"
)

// The tests build their databases with this minimal MaxMind DB writer (spec 2.0: IPv6
// tree, 24-bit records, strings, unsigned ints, maps and arrays), so no binary fixture or
// writer dependency is needed.

type mmdbNode struct {
	child [2]int // node index, -1 when none
	data  [2]int // data offset, -1 when none
}

type mmdbWriter struct {
	nodes []mmdbNode
	data  bytes.Buffer
}

func newMMDB() *mmdbWriter {
	return &mmdbWriter{nodes: []mmdbNode{{child: [2]int{-1, -1}, data: [2]int{-1, -1}}}}
}

// insert maps prefix (IPv4 prefixes live at ::/96) to value. Prefixes must not overlap.
func (w *mmdbWriter) insert(t *testing.T, prefix string, value any) {
	t.Helper()
	p := netip.MustParsePrefix(prefix)
	bits := p.Bits()
	addr := p.Addr()
	if addr.Is4() {
		bits += 96
	}
	ip := addr.As16()
	if addr.Is4() {
		ip = [16]byte{}
		v4 := addr.As4()
		copy(ip[12:], v4[:])
	}
	off := w.data.Len()
	encode(&w.data, value)
	node := 0
	for i := 0; i < bits; i++ {
		bit := int(ip[i/8]>>(7-uint(i%8))) & 1
		if i == bits-1 {
			w.nodes[node].data[bit] = off
			return
		}
		next := w.nodes[node].child[bit]
		if next < 0 {
			w.nodes = append(w.nodes, mmdbNode{child: [2]int{-1, -1}, data: [2]int{-1, -1}})
			next = len(w.nodes) - 1
			w.nodes[node].child[bit] = next
		}
		node = next
	}
}

func (w *mmdbWriter) bytes(buildEpoch uint64) []byte {
	var out bytes.Buffer
	n := len(w.nodes)
	record := func(node, side int) uint32 {
		switch {
		case w.nodes[node].child[side] >= 0:
			return uint32(w.nodes[node].child[side])
		case w.nodes[node].data[side] >= 0:
			return uint32(n + 16 + w.nodes[node].data[side])
		}
		return uint32(n)
	}
	for i := range w.nodes {
		l, r := record(i, 0), record(i, 1)
		out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), byte(r >> 16), byte(r >> 8), byte(r)})
	}
	out.Write(make([]byte, 16))
	out.Write(w.data.Bytes())
	out.WriteString("\xAB\xCD\xEFMaxMind.com")
	encode(&out, map[string]any{
		"node_count":                  uint32(n),
		"record_size":                 uint16(24),
		"ip_version":                  uint16(6),
		"database_type":               "DBIP-City-Lite",
		"languages":                   []any{"en"},
		"binary_format_major_version": uint16(2),
		"binary_format_minor_version": uint16(0),
		"build_epoch":                 buildEpoch,
		"description":                 map[string]any{"en": "test"},
	})
	return out.Bytes()
}

func control(b *bytes.Buffer, typ, size int) {
	var first byte
	ext := typ > 7
	if !ext {
		first = byte(typ << 5)
	}
	switch {
	case size < 29:
		first |= byte(size)
	case size < 285:
		first |= 29
	default:
		first |= 30
	}
	b.WriteByte(first)
	if ext {
		b.WriteByte(byte(typ - 7))
	}
	switch {
	case size < 29:
	case size < 285:
		b.WriteByte(byte(size - 29))
	default:
		s := size - 285
		b.Write([]byte{byte(s >> 8), byte(s)})
	}
}

func uintBytes(v uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 8 && buf[i] == 0 {
		i++
	}
	return buf[i:]
}

func encode(b *bytes.Buffer, v any) {
	switch v := v.(type) {
	case string:
		control(b, 2, len(v))
		b.WriteString(v)
	case uint16:
		u := uintBytes(uint64(v))
		control(b, 5, len(u))
		b.Write(u)
	case uint32:
		u := uintBytes(uint64(v))
		control(b, 6, len(u))
		b.Write(u)
	case uint64:
		u := uintBytes(v)
		control(b, 9, len(u))
		b.Write(u)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		control(b, 7, len(v))
		for _, k := range keys {
			encode(b, k)
			encode(b, v[k])
		}
	case []any:
		control(b, 11, len(v))
		for _, e := range v {
			encode(b, e)
		}
	default:
		panic("mmdb test writer: unsupported type")
	}
}

// city is a DB-IP City Lite shaped record.
func city(country, region, name string) map[string]any {
	return map[string]any{
		"city":         map[string]any{"names": map[string]any{"en": name}},
		"country":      map[string]any{"iso_code": country, "names": map[string]any{"en": "X"}},
		"subdivisions": []any{map[string]any{"names": map[string]any{"en": region}}},
		"location":     map[string]any{"time_zone": "Europe/Istanbul"},
	}
}
