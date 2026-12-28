package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

const phoneMAC = "AA-AA-AA-AA-AA-01"

var start = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

// controller is a fake Omada controller.
type controller struct {
	token  string // the only valid one
	logins int
	past   []pastConnection
	online []onlineClient
	from   int64 // start of the last request for past connections
}

func (c *controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(result interface{}) {
		b, _ := json.Marshal(result)
		fmt.Fprintf(w, `{"errorCode":0,"result":%s}`, b)
	}
	// list serves one entry per page, to exercise paging.
	list := func(n int, item func(int) interface{}) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		data := []interface{}{}
		if page >= 1 && page <= n {
			data = append(data, item(page-1))
		}
		reply(map[string]interface{}{"totalRows": n, "data": data})
	}

	switch r.URL.Path {
	case "/api/info":
		reply(map[string]string{"omadacId": "cid"})
		return
	case "/openapi/authorize/token":
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		if b["omadacId"] != "cid" || b["client_id"] != "id" || b["client_secret"] != "secret" {
			fmt.Fprint(w, `{"errorCode":-44106,"msg":"bad credentials"}`)
			return
		}
		c.logins++
		reply(map[string]interface{}{"accessToken": c.token, "expiresIn": 7200})
		return
	}
	if r.Header.Get("Authorization") != "AccessToken="+c.token {
		fmt.Fprint(w, `{"errorCode":-44113,"msg":"bad token"}`)
		return
	}
	switch r.URL.Path {
	case "/openapi/v1/cid/sites":
		list(1, func(int) interface{} { return map[string]string{"siteId": "s1", "name": "Home"} })
	case "/openapi/v1/cid/sites/s1/clients":
		list(len(c.online), func(i int) interface{} { return c.online[i] })
	case "/openapi/v1/cid/sites/s1/insight/past-connection":
		c.from, _ = strconv.ParseInt(r.URL.Query().Get("filters.timeStart"), 10, 64)
		list(len(c.past), func(i int) interface{} { return c.past[i] })
	default:
		http.NotFound(w, r)
	}
}

type fakeSink struct {
	got []event
	err error
}

func (s *fakeSink) send(_ context.Context, e []event) error {
	if s.err != nil {
		return s.err
	}
	s.got = append(s.got, e...)
	return nil
}

// take returns the messages received since the last call.
func (s *fakeSink) take() []string {
	var m []string
	for _, e := range s.got {
		m = append(m, e.Time.Sub(start).String()+" "+e.Message)
	}
	s.got = nil
	return m
}

func ms(d time.Duration) int64 { return start.Add(d).UnixNano() / 1e6 }

// onAP is the phone as listed at time now, in a session that began at since.
func onAP(ap string, since, now time.Duration) onlineClient {
	return onlineClient{
		MAC: phoneMAC, Name: "phone", Wireless: true, SSID: "home", APName: ap,
		LastSeen: ms(now), Uptime: int64((now - since) / time.Second),
	}
}

func ended(id, ap string, from, to time.Duration) pastConnection {
	return pastConnection{
		ID: id, MAC: phoneMAC, Name: "phone", SSID: "home", APName: ap,
		FirstSeen: ms(from), LastSeen: ms(to), Duration: int64((to - from) / time.Second),
	}
}

func setup(t *testing.T) (*poller, *controller, *fakeSink) {
	t.Helper()
	fake := &controller{token: "t1"}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	st, err := loadState(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	c := &client{base: srv.URL, http: srv.Client()}
	c.creds.ID, c.creds.Secret = "id", "secret"
	s := &fakeSink{}
	return &poller{client: c, sink: s, state: st, backfill: time.Hour}, fake, s
}

// check polls and compares the messages sent with want.
func check(t *testing.T, p *poller, now time.Duration, want ...string) {
	t.Helper()
	if _, err := p.poll(context.Background(), start.Add(now)); err != nil {
		t.Fatalf("poll at %v: %v", now, err)
	}
	if got := p.sink.(*fakeSink).take(); !reflect.DeepEqual(got, want) {
		t.Errorf("poll at %v sent %q, want %q", now, got, want)
	}
}

func TestSession(t *testing.T) {
	p, fake, _ := setup(t)
	const m = time.Minute

	fake.online = []onlineClient{onAP("attic", -2*m, 0)}
	check(t, p, 0, "-2m0s phone: connected to attic (home)")

	fake.online = []onlineClient{onAP("attic", -2*m, m)}
	check(t, p, m)

	fake.online = []onlineClient{onAP("garage", -2*m, 2*m)}
	check(t, p, 2*m, "2m0s phone: roamed from attic to garage (home)")

	// The session ends, and the start is reported slightly differently.
	fake.online = nil
	fake.past = []pastConnection{ended("1", "garage", -2*m+700*time.Millisecond, 2*m+30*time.Second)}
	check(t, p, 3*m, "2m30s phone: disconnected from garage (home) after 4m29s")
	check(t, p, 4*m)

	// Reconnecting to another access point is a new session, not a roam.
	fake.online = []onlineClient{onAP("attic", 4*m+10*time.Second, 5*m)}
	check(t, p, 5*m, "4m10s phone: connected to attic (home)")
}

func TestSessionBetweenPolls(t *testing.T) {
	p, fake, s := setup(t)
	fake.past = []pastConnection{ended("1", "attic", -30*time.Second, -10*time.Second)}
	if _, err := p.poll(context.Background(), start); err != nil {
		t.Fatal(err)
	}
	if len(s.got) != 2 {
		t.Fatalf("got %d events, want 2", len(s.got))
	}
	if got, want := s.got[0].Event, "connect"; got != want {
		t.Errorf("first event = %q, want %q", got, want)
	}
	want := map[string]string{
		"client_mac": "aa:aa:aa:aa:aa:01", "client_name": "phone", "ssid": "home", "ap": "attic",
		"association_ms": "0", "connected_at": "2026-12-27T11:59:30Z", "duration_s": "20",
		"download_bytes": "0", "upload_bytes": "0",
	}
	if got := s.got[1].Attrs; !reflect.DeepEqual(got, want) {
		t.Errorf("disconnect attrs = %v, want %v", got, want)
	}
}

func TestSessionsCloseTogether(t *testing.T) {
	p, fake, _ := setup(t)
	fake.past = []pastConnection{
		ended("1", "attic", -10*time.Second, -10*time.Second),
		ended("2", "attic", -9*time.Second, -9*time.Second),
	}
	check(t, p, 0,
		"-10s phone: connected to attic (home)", "-10s phone: disconnected from attic (home) after 0s",
		"-9s phone: connected to attic (home)", "-9s phone: disconnected from attic (home) after 0s")
}

func TestSessionEndsDuringPoll(t *testing.T) {
	// The old session ends after the past connections are read, so the new one
	// is seen online first.
	p, fake, _ := setup(t)
	const m = time.Minute
	fake.online = []onlineClient{onAP("attic", -5*m, 0)}
	check(t, p, 0, "-5m0s phone: connected to attic (home)")
	fake.online = []onlineClient{onAP("attic", 50*time.Second, m)}
	check(t, p, m, "50s phone: connected to attic (home)")
	fake.past = []pastConnection{ended("1", "attic", -5*m, 45*time.Second)}
	check(t, p, 2*m, "45s phone: disconnected from attic (home) after 5m45s")
}

func TestLongSession(t *testing.T) {
	p, fake, _ := setup(t)
	const day = 24 * time.Hour
	// It began before the period covered, so only its end is news.
	fake.online = []onlineClient{onAP("attic", -9*day, 0)}
	check(t, p, 0)
	fake.online = nil
	fake.past = []pastConnection{ended("1", "attic", -9*day, 30*time.Second)}
	check(t, p, time.Minute, "30s phone: disconnected from attic (home) after 216h0m30s")
}

func TestIgnoresWiredClients(t *testing.T) {
	p, fake, _ := setup(t)
	wired := onAP("", -time.Minute, 0)
	wired.Wireless = false
	fake.online = []onlineClient{wired}
	c := ended("1", "switch", -time.Minute, 0)
	c.SSID = ""
	fake.past = []pastConnection{c}
	check(t, p, 0)
}

func TestSendsEachEventOnce(t *testing.T) {
	p, fake, _ := setup(t)
	fake.past = []pastConnection{ended("1", "attic", -8*time.Minute, -5*time.Minute)}
	check(t, p, 0, "-8m0s phone: connected to attic (home)", "-5m0s phone: disconnected from attic (home) after 3m0s")
	check(t, p, time.Minute)

	// A new process carries on from the saved state.
	st, err := loadState(p.state.path)
	if err != nil {
		t.Fatal(err)
	}
	p.state = st
	check(t, p, 2*time.Minute)

	// The fake returns everything whatever the period, so this also covers
	// sessions that have been dropped from the state.
	for i := 1; i <= 6; i++ {
		check(t, p, time.Duration(i)*8*time.Minute)
	}
	if n := len(p.state.Ended); n != 0 {
		t.Errorf("state still holds %d ended sessions, want 0", n)
	}
}

func TestRetriesAfterSinkError(t *testing.T) {
	p, fake, s := setup(t)
	fake.online = []onlineClient{onAP("attic", -time.Minute, 0)}
	s.err = errors.New("down")
	if _, err := p.poll(context.Background(), start); err == nil {
		t.Fatal("poll succeeded, want an error")
	}
	s.err = nil
	check(t, p, time.Minute, "-1m0s phone: connected to attic (home)")
}

func TestLogsInAgain(t *testing.T) {
	p, fake, _ := setup(t)
	check(t, p, 0)
	fake.token = "t2" // the old one is now invalid
	if _, err := p.poll(context.Background(), start.Add(time.Minute)); err == nil {
		t.Fatal("poll with a revoked token succeeded, want an error")
	}
	check(t, p, 2*time.Minute)
	if fake.logins != 2 {
		t.Errorf("logged in %d times, want 2", fake.logins)
	}
}

func TestWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		last time.Time
		want time.Time
	}{
		{"first run", time.Time{}, start.Add(-time.Hour)},
		{"normal", start.Add(-time.Minute), start.Add(-11 * time.Minute)},
		{"long outage", start.Add(-30 * 24 * time.Hour), start.Add(-maxWindow)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, _ := setup(t)
			p.state.LastPoll = tc.last
			check(t, p, 0)
			if got := fromMillis(fake.from); !got.Equal(tc.want) {
				t.Errorf("asked for sessions from %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClientName(t *testing.T) {
	const mac = "aa:aa:aa:aa:aa:01"
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"phone", "host"}, "phone"},
		{[]string{phoneMAC, "host"}, "host"},
		{[]string{phoneMAC, ""}, mac},
	} {
		if got := clientName(mac, tc.names...); got != tc.want {
			t.Errorf("clientName(%q) = %q, want %q", tc.names, got, tc.want)
		}
	}
}

func TestSiteID(t *testing.T) {
	p, _, _ := setup(t)
	if got, err := p.client.siteID(context.Background(), "Home"); err != nil || got != "s1" {
		t.Errorf(`siteID("Home") = %q, %v, want s1`, got, err)
	}
	if _, err := p.client.siteID(context.Background(), "Away"); err == nil {
		t.Error(`siteID("Away") succeeded, want an error`)
	}
}

func TestHTTPSink(t *testing.T) {
	status := http.StatusOK
	var lines int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := json.NewDecoder(r.Body)
		for lines = 0; d.More(); lines++ {
			var e event
			if err := d.Decode(&e); err != nil {
				t.Error(err)
				return
			}
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	s := &httpSink{url: srv.URL, http: srv.Client()}
	events := []event{{Event: "roam"}, {Event: "connect"}}
	if err := s.send(context.Background(), events); err != nil || lines != 2 {
		t.Errorf("send = %v with %d lines, want nil with 2", err, lines)
	}
	status = http.StatusServiceUnavailable
	if err := s.send(context.Background(), events); err == nil {
		t.Error("send succeeded on a 503, want an error")
	}
}

func TestRadio(t *testing.T) {
	p, fake, sink := setup(t)
	const m = time.Minute
	with := func(c onlineClient, radioID, channel, rssi, snr int) onlineClient {
		c.RadioID, c.Channel, c.RSSI, c.SNR = &radioID, channel, rssi, snr
		return c
	}
	poll := func(now time.Duration) map[string]string {
		t.Helper()
		sink.got = nil
		if _, err := p.poll(context.Background(), start.Add(now)); err != nil {
			t.Fatalf("poll at %v: %v", now, err)
		}
		if len(sink.got) != 1 {
			t.Fatalf("poll at %v sent %d events, want 1", now, len(sink.got))
		}
		return sink.got[0].Attrs
	}
	check := func(what string, attrs, want map[string]string) {
		t.Helper()
		for _, k := range []string{"band", "channel", "rssi_dbm", "snr_db", "old_band", "old_channel", "old_rssi_dbm", "old_snr_db"} {
			got, ok := attrs[k]
			if got != want[k] || (ok && got == "") {
				t.Errorf("%s: %s = %q, want %q", what, k, got, want[k])
			}
		}
	}

	fake.online = []onlineClient{with(onAP("attic", -m, 0), 0, 6, -71, 20)}
	check("connect", poll(0), map[string]string{"band": "2.4GHz", "channel": "6", "rssi_dbm": "-71", "snr_db": "20"})

	fake.online = []onlineClient{with(onAP("den", -m, m), 3, 37, -60, 35)}
	check("roam", poll(m), map[string]string{
		"band": "6GHz", "channel": "37", "rssi_dbm": "-60", "snr_db": "35",
		"old_band": "2.4GHz", "old_channel": "6", "old_rssi_dbm": "-71", "old_snr_db": "20",
	})

	// The values have to survive a restart.
	st, err := loadState(p.state.path)
	if err != nil {
		t.Fatal(err)
	}
	p.state = st
	fake.online = nil
	fake.past = []pastConnection{ended("a", "den", -m, 90*time.Second)}
	check("disconnect", poll(2*m), map[string]string{"band": "6GHz", "channel": "37", "rssi_dbm": "-60", "snr_db": "35"})

	// A later session that was never seen online must not inherit them.
	fake.past = append(fake.past, ended("b", "den", 130*time.Second, 150*time.Second))
	sink.got = nil
	if _, err := p.poll(context.Background(), start.Add(3*m)); err != nil {
		t.Fatal(err)
	}
	if len(sink.got) != 2 {
		t.Fatalf("short session sent %d events, want 2", len(sink.got))
	}
	for _, e := range sink.got {
		check("short "+e.Event, e.Attrs, nil)
	}
}
