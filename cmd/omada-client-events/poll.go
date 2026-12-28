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
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// overlap is how far each poll reaches back before the previous one, for
	// sessions that the controller records late.
	overlap = 10 * time.Minute
	// maxWindow limits how far back a poll goes after a long outage.
	maxWindow = 7 * 24 * time.Hour
	// startSlack is how much two reports of one session's start may differ.
	// The online list gives it to the second, so they're rarely equal.
	startSlack = 2 * time.Second
	// maxSessions is how many sessions to remember for each client.
	maxSessions = 10
)

// event is the JSON sent to the sink.
type event struct {
	Time    time.Time         `json:"time"`
	Event   string            `json:"event"` // connect, disconnect or roam
	Message string            `json:"message"`
	Attrs   map[string]string `json:"attrs"`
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
	polled bool // whether a poll has succeeded in this process
}

// poll sends what happened since the last successful poll, and returns how
// many events that was. After an error, the next poll covers the same period.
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
	if !p.state.LastPoll.IsZero() {
		from = p.state.LastPoll.Add(-overlap)
	}
	if oldest := now.Add(-maxWindow); from.Before(oldest) {
		log.Printf("skipping events from %s to %s", from.Format(time.RFC3339), oldest.Format(time.RFC3339))
		from = oldest
	}

	past, err := p.client.pastConnections(ctx, p.siteID, from, now)
	if err != nil {
		return 0, err
	}
	online, err := p.client.onlineClients(ctx, p.siteID)
	if err != nil {
		return 0, err
	}
	if !p.polled {
		log.Printf("connected to the controller: %d wireless clients online, %d sessions ended since %s",
			len(online), len(past), from.Format(time.RFC3339))
	}

	st, err := p.state.clone()
	if err != nil {
		return 0, err
	}
	events := st.update(past, online, from)
	st.LastPoll = now
	for id, t := range st.Ended {
		if t.Before(now.Add(-2 * overlap)) {
			delete(st.Ended, id)
		}
	}
	if len(events) > 0 {
		if err := p.sink.send(ctx, events); err != nil {
			return 0, err
		}
	}
	p.state = st
	p.polled = true
	return len(events), st.save()
}

// state is what has to survive a restart.
type state struct {
	LastPoll time.Time `json:"last_poll"`
	// Ended holds the IDs and end times of recently reported sessions.
	Ended map[string]time.Time `json:"ended"`
	// Clients is keyed by MAC address.
	Clients map[string]*clientState `json:"clients"`

	path string
}

type clientState struct {
	// Sessions holds the last few sessions whose connect has been dealt with.
	Sessions []session `json:"sessions"`
	// AP is where the client was when last seen online, in the session that
	// started at APStart.
	AP      string    `json:"ap"`
	APStart time.Time `json:"ap_start"`
	Radio   radio     `json:"radio"`
}

// radio is a client's connection as last reported by the controller. Unknown
// values are empty.
type radio struct {
	Band    string `json:"band,omitempty"`
	Channel string `json:"channel,omitempty"`
	RSSI    string `json:"rssi,omitempty"`
	SNR     string `json:"snr,omitempty"`
}

func newRadio(c onlineClient) radio {
	var r radio
	if c.RadioID != nil {
		switch *c.RadioID {
		case 0:
			r.Band = "2.4GHz"
		case 1, 2:
			r.Band = "5GHz"
		case 3:
			r.Band = "6GHz"
		}
	}
	if c.Channel != 0 {
		r.Channel = strconv.Itoa(c.Channel)
	}
	if c.RSSI != 0 { // 0 dBm isn't a plausible reading
		r.RSSI = strconv.Itoa(c.RSSI)
		r.SNR = strconv.Itoa(c.SNR)
	}
	return r
}

// addTo adds the values to an event's attributes, with prefix before each name.
func (r radio) addTo(attrs map[string]string, prefix string) {
	attrs[prefix+"band"] = r.Band
	attrs[prefix+"channel"] = r.Channel
	attrs[prefix+"rssi_dbm"] = r.RSSI
	attrs[prefix+"snr_db"] = r.SNR
}

type session struct {
	Start time.Time `json:"start"`
	Ended bool      `json:"ended,omitempty"`
}

func sameStart(a, b time.Time) bool {
	d := a.Sub(b)
	return d <= startSlack && d >= -startSlack
}

func (s *state) client(mac string) *clientState {
	c := s.Clients[mac]
	if c == nil {
		c = &clientState{}
		s.Clients[mac] = c
	}
	return c
}

func (c *clientState) add(x session) {
	c.Sessions = append(c.Sessions, x)
	if n := len(c.Sessions); n > maxSessions {
		c.Sessions = c.Sessions[n-maxSessions:]
	}
}

// ended records a finished session, and reports whether it was never seen
// online. Each finished session is a separate one, however close their starts.
func (c *clientState) ended(start time.Time) bool {
	for i, x := range c.Sessions {
		if !x.Ended && sameStart(x.Start, start) {
			c.Sessions[i].Ended = true
			return false
		}
	}
	c.add(session{start, true})
	return true
}

// online records a session that's in progress, and reports whether it's new.
// The online list can lag behind, and still hold a session that has ended.
func (c *clientState) online(start time.Time) bool {
	for _, x := range c.Sessions {
		if sameStart(x.Start, start) {
			return false
		}
	}
	c.add(session{start, false})
	return true
}

// update records what the controller reported and returns the events since
// from that are new, oldest first.
func (s *state) update(past []pastConnection, online []onlineClient, from time.Time) []event {
	var events []event
	add := func(t time.Time, name, client, did string, attrs map[string]string) {
		for k, v := range attrs {
			if v == "" {
				delete(attrs, k)
			}
		}
		events = append(events, event{Time: t, Event: name, Message: client + ": " + did, Attrs: attrs})
	}

	sort.SliceStable(past, func(i, j int) bool { return past[i].FirstSeen < past[j].FirstSeen })
	for _, c := range past {
		start, end := fromMillis(c.FirstSeen), fromMillis(c.LastSeen)
		if _, ok := s.Ended[c.ID]; ok || c.SSID == "" || end.Before(from) {
			continue
		}
		s.Ended[c.ID] = end
		mac := normalizeMAC(c.MAC)
		name := clientName(mac, c.Name)
		attrs := func() map[string]string {
			return map[string]string{
				"client_mac": mac, "client_name": name, "client_ip": c.IP, "ssid": c.SSID, "ap": c.APName,
				"association_ms": strconv.FormatInt(c.AssociationTime, 10),
			}
		}
		if s.client(mac).ended(start) && !start.Before(from) {
			add(start, "connect", name, "connected to "+c.APName+" ("+c.SSID+")", attrs())
		}
		a := attrs()
		a["connected_at"] = start.Format(time.RFC3339Nano)
		a["duration_s"] = strconv.FormatInt(c.Duration, 10)
		a["download_bytes"] = strconv.FormatInt(c.Download, 10)
		a["upload_bytes"] = strconv.FormatInt(c.Upload, 10)
		if cs := s.client(mac); cs.AP == c.APName && sameStart(cs.APStart, start) {
			cs.Radio.addTo(a, "")
		}
		add(end, "disconnect", name, fmt.Sprintf("disconnected from %s (%s) after %s",
			c.APName, c.SSID, time.Duration(c.Duration)*time.Second), a)
	}

	for _, c := range online {
		if !c.Wireless {
			continue
		}
		mac := normalizeMAC(c.MAC)
		name := clientName(mac, c.Name, c.HostName)
		seen := fromMillis(c.LastSeen)
		start := seen.Add(-time.Duration(c.Uptime) * time.Second)
		attrs := map[string]string{
			"client_mac": mac, "client_name": name, "client_ip": c.IP, "ssid": c.SSID, "ap": c.APName,
		}
		now := newRadio(c)
		now.addTo(attrs, "")
		cs := s.client(mac)
		isNew := cs.online(start)
		if isNew && !start.Before(from) {
			add(start, "connect", name, "connected to "+c.APName+" ("+c.SSID+")", attrs)
		} else if cs.AP != "" && cs.AP != c.APName && sameStart(cs.APStart, start) {
			attrs["old_ap"] = cs.AP
			cs.Radio.addTo(attrs, "old_")
			add(seen, "roam", name, "roamed from "+cs.AP+" to "+c.APName+" ("+c.SSID+")", attrs)
		}
		cs.AP, cs.APStart, cs.Radio = c.APName, start, now
	}

	sort.SliceStable(events, func(i, j int) bool { return events[i].Time.Before(events[j].Time) })
	return events
}

func fromMillis(ms int64) time.Time { return time.Unix(ms/1000, ms%1000*int64(time.Millisecond)).UTC() }

// normalizeMAC returns mac in the form used by the access points' own logs.
func normalizeMAC(mac string) string {
	return strings.ToLower(strings.ReplaceAll(mac, "-", ":"))
}

// clientName returns the first usable name. The controller uses the MAC
// address as the name of a client that has none.
func clientName(mac string, names ...string) string {
	for _, n := range names {
		if n != "" && normalizeMAC(n) != mac {
			return n
		}
	}
	return mac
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

func loadState(path string) (*state, error) {
	s := &state{path: path}
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, s)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s.init()
	return s, nil
}

func (s *state) init() {
	if s.Ended == nil {
		s.Ended = map[string]time.Time{}
	}
	if s.Clients == nil {
		s.Clients = map[string]*clientState{}
	}
}

// clone returns a deep copy.
func (s *state) clone() (*state, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	c := &state{path: s.path}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, err
	}
	c.init()
	return c, nil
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
