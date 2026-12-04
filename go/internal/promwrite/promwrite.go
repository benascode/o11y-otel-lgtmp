// Package promwrite queries Mimir and pushes samples to it with the
// Prometheus remote-write protocol (protobuf + snappy), without external
// dependencies.
package promwrite

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"
)

// Row is one sample to push.
type Row struct {
	Metric string
	Labels map[string]string
	Value  float64
}

// Client talks to Mimir as one tenant (X-Scope-OrgID).
type Client struct {
	QueryURL string // .../prometheus/api/v1/query
	PushURL  string // .../api/v1/push
	OrgID    string
	HTTP     *http.Client
}

// New returns a client for the Mimir gateway at base.
func New(base, orgID string) *Client {
	return &Client{
		QueryURL: base + "/prometheus/api/v1/query",
		PushURL:  base + "/api/v1/push",
		OrgID:    orgID,
		HTTP:     &http.Client{Timeout: 15 * time.Second},
	}
}

// Query runs an instant query and sums the values per value of label.
func (c *Client) Query(ctx context.Context, promql, label string) (map[string]float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.QueryURL+"?query="+url.QueryEscape(promql), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Scope-OrgID", c.OrgID)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, fmt.Errorf("query: HTTP %d: %s", resp.StatusCode, body)
	}
	var payload struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, s := range payload.Data.Result {
		key := s.Metric[label]
		if key == "" {
			continue
		}
		str, _ := s.Value[1].(string)
		v, err := strconv.ParseFloat(str, 64)
		if err != nil {
			return nil, fmt.Errorf("query: value %v: %w", s.Value[1], err)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue // no usable measurement for this series
		}
		out[key] += v
	}
	return out, nil
}

// Push sends rows, all with the current time, as one remote-write request.
func (c *Client) Push(ctx context.Context, rows []Row) error {
	now := time.Now().UnixMilli()
	var req bytes.Buffer
	for _, r := range rows {
		ts := encodeTimeseries(r, now)
		writeTag(&req, 1, 2)
		writeVarint(&req, uint64(len(ts)))
		req.Write(ts)
	}
	body := snappyLiteral(req.Bytes())
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.PushURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/x-protobuf")
	hr.Header.Set("Content-Encoding", "snappy")
	hr.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")
	hr.Header.Set("X-Scope-OrgID", c.OrgID)
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("push: HTTP %d: %s", resp.StatusCode, b)
	}
	return nil
}

func writeVarint(b *bytes.Buffer, n uint64) {
	var tmp [binary.MaxVarintLen64]byte
	b.Write(tmp[:binary.PutUvarint(tmp[:], n)])
}

func writeTag(b *bytes.Buffer, field, wire int) { writeVarint(b, uint64(field<<3|wire)) }

func writeString(b *bytes.Buffer, field int, s string) {
	writeTag(b, field, 2)
	writeVarint(b, uint64(len(s)))
	b.WriteString(s)
}

// encodeTimeseries encodes prometheus.TimeSeries: labels (sorted by
// name, __name__ first) and one sample.
func encodeTimeseries(r Row, ts int64) []byte {
	names := make([]string, 0, len(r.Labels))
	for k := range r.Labels {
		names = append(names, k)
	}
	sort.Strings(names)
	var b bytes.Buffer
	label := func(name, value string) {
		var l bytes.Buffer
		writeString(&l, 1, name)
		writeString(&l, 2, value)
		writeTag(&b, 1, 2)
		writeVarint(&b, uint64(l.Len()))
		b.Write(l.Bytes())
	}
	label("__name__", r.Metric)
	for _, n := range names {
		label(n, r.Labels[n])
	}
	var s bytes.Buffer
	writeTag(&s, 1, 1)
	var f [8]byte
	binary.LittleEndian.PutUint64(f[:], math.Float64bits(r.Value))
	s.Write(f[:])
	writeTag(&s, 2, 0)
	writeVarint(&s, uint64(ts))
	writeTag(&b, 2, 2)
	writeVarint(&b, uint64(s.Len()))
	b.Write(s.Bytes())
	return b.Bytes()
}

// snappyLiteral encodes data as a valid snappy block made of literals
// only - no compression, which is fine for a few kilobytes of samples.
func snappyLiteral(data []byte) []byte {
	var out bytes.Buffer
	writeVarint(&out, uint64(len(data)))
	for i := 0; i < len(data); i += 65536 {
		chunk := data[i:min(i+65536, len(data))]
		n := len(chunk) - 1
		switch {
		case n < 60:
			out.WriteByte(byte(n << 2))
		case n < 1<<8:
			out.WriteByte(60 << 2)
			out.WriteByte(byte(n))
		default:
			out.WriteByte(61 << 2)
			out.WriteByte(byte(n))
			out.WriteByte(byte(n >> 8))
		}
		out.Write(chunk)
	}
	return out.Bytes()
}
