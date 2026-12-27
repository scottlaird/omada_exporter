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
	"strings"
	"testing"
	"time"
)

const (
	phone  = "AA-AA-AA-AA-AA-01" // online
	laptop = "AA-AA-AA-AA-AA-02" // gone
	wired  = "AA-AA-AA-AA-AA-03"
	attic  = "BB-BB-BB-BB-BB-01"
	tvroom = "BB-BB-BB-BB-BB-02"
)

// controller is a fake Omada controller.
type controller struct {
	token     string // the only valid one
	logins    int
	timelines map[string][]timelineEvent
	broken    map[string]bool // MACs whose timeline fails
	asked     map[string]bool // MACs whose timeline was requested
	from      int64           // start of the last timeline request
}

func (c *controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(result string) { fmt.Fprintf(w, `{"errorCode":0,"result":%s}`, result) }
	list := func(items ...string) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		// One entry per page, to exercise paging.
		data := ""
		if page >= 1 && page <= len(items) {
			data = items[page-1]
		}
		reply(fmt.Sprintf(`{"totalRows":%d,"data":[%s]}`, len(items), data))
	}

	switch r.URL.Path {
	case "/api/info":
		reply(`{"omadacId":"cid"}`)
		return
	case "/openapi/authorize/token":
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		if b["omadacId"] != "cid" || b["client_id"] != "id" || b["client_secret"] != "secret" {
			fmt.Fprint(w, `{"errorCode":-44106,"msg":"bad credentials"}`)
			return
		}
		c.logins++
		reply(fmt.Sprintf(`{"accessToken":%q,"expiresIn":7200}`, c.token))
		return
	}
	if r.Header.Get("Authorization") != "AccessToken="+c.token {
		fmt.Fprint(w, `{"errorCode":-44113,"msg":"bad token"}`)
		return
	}
	const site = "/openapi/v1/cid/sites/s1"
	switch p := r.URL.Path; {
	case p == "/openapi/v1/cid/sites":
		list(`{"siteId":"s1","name":"Home"}`)
	case p == site+"/devices":
		list(`{"mac":"`+attic+`","name":"wap-attic"}`, `{"mac":"`+tvroom+`","name":"wap-tvroom"}`)
	case p == site+"/clients":
		list(`{"mac":"`+phone+`","name":"phone","wireless":true,"ssid":"home"}`, `{"mac":"`+wired+`","name":"nas","wireless":false}`)
	case p == site+"/insight/past-connection":
		list(`{"mac":"`+laptop+`","name":"laptop","ssid":"guest"}`, `{"mac":"`+wired+`","name":"nas"}`)
	case strings.HasSuffix(p, "/client-timeline"):
		mac := strings.Split(p, "/")[7]
		c.asked[mac] = true
		c.from, _ = strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
		if c.broken[mac] {
			fmt.Fprint(w, `{"errorCode":-1,"msg":"General error."}`)
			return
		}
		b, _ := json.Marshal(c.timelines[mac])
		reply(`[{"mac":"` + mac + `","events":` + string(b) + `}]`)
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

func (s *fakeSink) messages() []string {
	var m []string
	for _, e := range s.got {
		m = append(m, e.Message)
	}
	return m
}

var start = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) int64 { return start.Add(-d).UnixNano() / 1e6 }

func setup(t *testing.T) (*poller, *controller, *fakeSink) {
	t.Helper()
	fake := &controller{
		token:  "t1",
		broken: map[string]bool{},
		asked:  map[string]bool{},
		timelines: map[string][]timelineEvent{
			phone: {{
				Time: ago(5 * time.Minute), Type: 2,
				Content:    "Roaming from [ap:" + attic + "] to [ap:" + tvroom + "]",
				Attributes: map[string]interface{}{"old_dev_mac": attic, "dev_mac": tvroom},
			}},
			laptop: {{
				Time: ago(8 * time.Minute), Type: 1,
				Content:    "Disconnected from [ap:" + attic + "]",
				Attributes: map[string]interface{}{"dev_mac": attic},
			}},
		},
	}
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

func check(t *testing.T, p *poller, now time.Time, want int) {
	t.Helper()
	got, err := p.poll(context.Background(), now)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if got != want {
		t.Errorf("poll sent %d events, want %d", got, want)
	}
}

func TestPoll(t *testing.T) {
	p, fake, s := setup(t)
	check(t, p, start, 2)

	want := []string{
		"laptop: Disconnected from [ap:wap-attic]",
		"phone: Roaming from [ap:wap-attic] to [ap:wap-tvroom]",
	}
	if got := s.messages(); !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
	wantAttrs := map[string]string{
		"client_mac": "aa:aa:aa:aa:aa:01", "client_name": "phone", "last_ssid": "home",
		"old_dev_mac": "bb:bb:bb:bb:bb:01", "old_ap": "wap-attic",
		"dev_mac": "bb:bb:bb:bb:bb:02", "ap": "wap-tvroom",
	}
	if got := s.got[1].Attrs; !reflect.DeepEqual(got, wantAttrs) {
		t.Errorf("attrs = %v, want %v", got, wantAttrs)
	}
	if got := s.got[1].Event; got != "roam" {
		t.Errorf("event = %q, want roam", got)
	}
	if fake.asked[wired] {
		t.Error("asked for a wired client's timeline")
	}
}

func TestPollSendsEachEventOnce(t *testing.T) {
	p, fake, _ := setup(t)
	check(t, p, start, 2)
	check(t, p, start.Add(time.Minute), 0)

	// A new process carries on from the saved state.
	st, err := loadState(p.state.path)
	if err != nil {
		t.Fatal(err)
	}
	p.state = st
	check(t, p, start.Add(2*time.Minute), 0)

	// One that turns up late is still sent.
	fake.timelines[phone] = append(fake.timelines[phone], timelineEvent{Time: ago(3 * time.Minute), Type: 1, Content: "late"})
	check(t, p, start.Add(3*time.Minute), 1)

	// The fake returns everything whatever the period, so old events mustn't
	// be sent again once they've been dropped from the state.
	for i := 1; i <= 6; i++ {
		check(t, p, start.Add(time.Duration(i)*15*time.Minute), 0)
	}
	if n := len(p.state.Sent); n != 0 {
		t.Errorf("state still holds %d old events, want 0", n)
	}
}

func TestPollRetriesAfterSinkError(t *testing.T) {
	p, _, s := setup(t)
	s.err = errors.New("down")
	if _, err := p.poll(context.Background(), start); err == nil {
		t.Fatal("poll succeeded, want an error")
	}
	s.err = nil
	check(t, p, start.Add(time.Minute), 2)
}

func TestPollRetriesFailedClient(t *testing.T) {
	p, fake, s := setup(t)
	fake.broken[laptop] = true
	n, err := p.poll(context.Background(), start)
	if err == nil {
		t.Fatal("poll succeeded, want an error")
	}
	if n != 1 {
		t.Errorf("sent %d events, want the other client's 1", n)
	}
	fake.broken[laptop] = false
	check(t, p, start.Add(30*time.Minute), 1)
	if got, want := len(s.got), 2; got != want {
		t.Errorf("sent %d events in all, want %d", got, want)
	}
}

func TestPollLogsInAgain(t *testing.T) {
	p, fake, _ := setup(t)
	check(t, p, start, 2)
	fake.token = "t2" // the old one is now invalid
	if _, err := p.poll(context.Background(), start.Add(time.Minute)); err == nil {
		t.Fatal("poll with a revoked token succeeded, want an error")
	}
	check(t, p, start.Add(2*time.Minute), 0)
	if fake.logins != 2 {
		t.Errorf("logged in %d times, want 2", fake.logins)
	}
}

func TestPollWindow(t *testing.T) {
	for _, tc := range []struct {
		name string
		done time.Time
		want time.Time
	}{
		{"first run", time.Time{}, start.Add(-time.Hour)},
		{"normal", start.Add(-time.Minute), start.Add(-11 * time.Minute)},
		{"long outage", start.Add(-30 * 24 * time.Hour), start.Add(-maxWindow)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, _ := setup(t)
			p.state.Done = tc.done
			if _, err := p.poll(context.Background(), start); err != nil {
				t.Fatal(err)
			}
			if got := time.Unix(0, fake.from*1e6).UTC(); !got.Equal(tc.want) {
				t.Errorf("asked for events from %v, want %v", got, tc.want)
			}
		})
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
