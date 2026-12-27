package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// overlap is how far each poll reaches back before the previous one, for
	// events that show up in the controller late.
	overlap = 10 * time.Minute
	// maxWindow limits how far back a poll goes after a long outage.
	maxWindow = 7 * 24 * time.Hour
)

var eventNames = map[int]string{
	0: "connect", 1: "disconnect", 2: "roam", 3: "block",
	100: "wired-connect", 101: "wired-disconnect", 102: "wired-block",
	200: "auth-success", 201: "auth-failure", 202: "unblock",
}

// event is the JSON sent to the sink.
type event struct {
	Time    time.Time         `json:"time"`
	Event   string            `json:"event"`
	Message string            `json:"message"`
	Attrs   map[string]string `json:"attrs"`

	key string
}

type sink interface {
	send(context.Context, []event) error
}

type poller struct {
	client   *client
	site     string // name
	sink     sink
	state    *state
	backfill time.Duration

	siteID string
}

// person is what's known about a client besides its events.
type person struct{ name, ssid string }

// poll sends all events since the last complete poll that haven't been sent,
// and returns how many that was. If some clients can't be read, it sends the
// others' events and returns an error; the next poll covers the same period.
func (p *poller) poll(ctx context.Context, now time.Time) (sent int, err error) {
	defer func() {
		if err != nil {
			// The controller can revoke tokens early, so start afresh.
			p.client.token = ""
		}
	}()
	if p.siteID == "" {
		id, err := p.client.siteID(ctx, p.site)
		if err != nil {
			return 0, err
		}
		p.siteID = id
	}
	from := now.Add(-p.backfill)
	if !p.state.Done.IsZero() {
		from = p.state.Done.Add(-overlap)
	}
	if oldest := now.Add(-maxWindow); from.Before(oldest) {
		log.Printf("skipping events from %s to %s", from.Format(time.RFC3339), oldest.Format(time.RFC3339))
		from = oldest
	}

	aps := map[string]string{}
	devs, err := p.client.devices(ctx, p.siteID)
	if err != nil {
		return 0, err
	}
	for _, d := range devs {
		aps[normalizeMAC(d.MAC)] = d.Name
	}

	// Clients that dropped off are only in the past connections, and clients
	// that stayed on are only in the online list.
	people := map[string]person{}
	past, err := p.client.pastConnections(ctx, p.siteID, from, now)
	if err != nil {
		return 0, err
	}
	for _, c := range past {
		if c.SSID != "" {
			people[c.MAC] = person{c.Name, c.SSID}
		}
	}
	online, err := p.client.onlineClients(ctx, p.siteID)
	if err != nil {
		return 0, err
	}
	for _, c := range online {
		if c.Wireless {
			name := c.Name
			if name == "" {
				name = c.HostName
			}
			people[c.MAC] = person{name, c.SSID}
		}
	}

	var events []event
	var failed int
	var lastErr error
	for mac, who := range people {
		tl, err := p.client.timeline(ctx, p.siteID, mac, from, now)
		if err != nil {
			if ctx.Err() != nil {
				return 0, err
			}
			failed++
			lastErr = err
			continue
		}
		for _, t := range tl {
			e := newEvent(mac, who, aps, t)
			if e.Time.Before(from.Truncate(time.Millisecond)) {
				continue // sent by an earlier poll, and maybe forgotten since
			}
			if _, ok := p.state.Sent[e.key]; !ok {
				events = append(events, e)
			}
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].Time.Before(events[j].Time) })

	if len(events) > 0 {
		if err := p.sink.send(ctx, events); err != nil {
			return 0, err
		}
		for _, e := range events {
			p.state.Sent[e.key] = e.Time
		}
	}
	if failed == 0 {
		p.state.Done = now
		for k, t := range p.state.Sent {
			if t.Before(now.Add(-2 * overlap)) {
				delete(p.state.Sent, k)
			}
		}
	}
	if err := p.state.save(); err != nil {
		return len(events), err
	}
	if failed > 0 {
		return len(events), fmt.Errorf("couldn't read %d of %d clients: %w", failed, len(people), lastErr)
	}
	return len(events), nil
}

var macRE = regexp.MustCompile(`(?i)\b[0-9a-f]{2}([-:][0-9a-f]{2}){5}\b`)

// normalizeMAC returns mac in the form used by the access points' own logs.
func normalizeMAC(mac string) string {
	return strings.ToLower(strings.ReplaceAll(mac, "-", ":"))
}

func newEvent(mac string, who person, aps map[string]string, t timelineEvent) event {
	name, ok := eventNames[t.Type]
	if !ok {
		name = fmt.Sprintf("type-%d", t.Type)
	}
	client := normalizeMAC(mac)
	attrs := map[string]string{"client_mac": client}
	for k, v := range t.Attributes {
		if v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			b, err := json.Marshal(v)
			if err != nil {
				continue
			}
			s = string(b)
		}
		if macRE.MatchString(s) {
			s = normalizeMAC(s)
		}
		if s != "" {
			attrs[k] = s
		}
	}
	if who.name != "" {
		attrs["client_name"] = who.name
	}
	if attrs["ssid_name"] == "" && who.ssid != "" {
		// Where the client is now, or was last; the event itself doesn't say.
		attrs["last_ssid"] = who.ssid
	}
	for k, name := range map[string]string{"dev_mac": "ap", "old_dev_mac": "old_ap"} {
		if ap := aps[attrs[k]]; ap != "" {
			attrs[name] = ap
		}
	}

	// "Roaming from [ap:AA-...] to [ap:BB-...]" with names instead of MACs.
	label := who.name
	if label == "" {
		label = client
	}
	content := macRE.ReplaceAllStringFunc(t.Content, func(m string) string {
		m = normalizeMAC(m)
		if ap := aps[m]; ap != "" {
			return ap
		}
		return m
	})
	return event{
		Time:    time.Unix(0, t.Time*int64(time.Millisecond)).UTC(),
		Event:   name,
		Message: label + ": " + content,
		Attrs:   attrs,
		key:     fmt.Sprintf("%s %d %d %s", client, t.Time, t.Type, t.Content),
	}
}

type httpSink struct {
	url  string
	http *http.Client
}

func (s *httpSink) send(ctx context.Context, events []event) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, e := range events {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, &b)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("sending events: %s", resp.Status)
	}
	return nil
}

// state is what has to survive a restart.
type state struct {
	// Done is the end of the last poll that read every client.
	Done time.Time `json:"done"`
	// Sent holds the keys and times of recently sent events.
	Sent map[string]time.Time `json:"sent"`

	path string
}

func loadState(path string) (*state, error) {
	s := &state{path: path}
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, s)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Sent == nil {
		s.Sent = map[string]time.Time{}
	}
	return s, nil
}

func (s *state) save() error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails harmlessly after the rename
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
