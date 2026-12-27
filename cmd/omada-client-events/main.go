// Command omada-client-events copies wireless client events (connects,
// disconnects and roams) from an Omada controller to an HTTP endpoint, as
// newline-delimited JSON.
//
// The controller doesn't offer these events through syslog. This polls its Open
// API for finished sessions and online clients, and works the events out from
// those. The API also documents a timeline of events for each client, but
// controller 6.3 always returns an empty one.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(0) // systemd adds timestamps
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	controller := flag.String("controller", "https://localhost:8043", "base `URL` of the controller")
	insecure := flag.Bool("insecure", false, "don't verify the controller's TLS certificate")
	site := flag.String("site", "", "site `name`; needed only if the credentials can see several sites")
	creds := flag.String("credentials", "", "JSON `file` holding client_id and client_secret for an Open API app in client mode")
	sink := flag.String("sink", "", "`URL` to POST events to")
	statePath := flag.String("state", "state.json", "`file` that remembers which events were sent")
	interval := flag.Duration("interval", time.Minute, "time between polls")
	backfill := flag.Duration("backfill", 24*time.Hour, "how far back to go on the first run")
	flag.Parse()
	if *creds == "" || *sink == "" {
		return errors.New("-credentials and -sink are required")
	}

	c := &client{base: *controller, http: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: *insecure},
		},
	}}
	b, err := os.ReadFile(*creds)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &c.creds); err != nil {
		return fmt.Errorf("%s: %w", *creds, err)
	}
	if c.creds.ID == "" || c.creds.Secret == "" {
		return fmt.Errorf("%s: client_id and client_secret must both be set", *creds)
	}

	st, err := loadState(*statePath)
	if err != nil {
		return err
	}
	p := &poller{
		client:   c,
		site:     *site,
		sink:     &httpSink{url: *sink, http: &http.Client{Timeout: 30 * time.Second}},
		state:    st,
		backfill: *backfill,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	t := time.NewTicker(*interval)
	defer t.Stop()
	for {
		n, err := p.poll(ctx, time.Now())
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("poll failed, will retry: %v", err)
		}
		if n > 0 {
			log.Printf("sent %d events", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
