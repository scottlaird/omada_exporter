package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const pageSize = 1000 // the API's maximum

// client calls the controller's Open API.
type client struct {
	base  string
	http  *http.Client
	creds struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
	}

	omadacID string
	token    string
	expires  time.Time
}

type apiError struct {
	Code int
	Msg  string
}

func (e *apiError) Error() string { return fmt.Sprintf("controller error %d: %s", e.Code, e.Msg) }

// onlineClient is a client that is connected now.
type onlineClient struct {
	MAC      string `json:"mac"`
	Name     string `json:"name"`
	HostName string `json:"hostName"`
	Wireless bool   `json:"wireless"`
	SSID     string `json:"ssid"`
	APName   string `json:"apName"`
	IP       string `json:"ip"`
	LastSeen int64  `json:"lastSeen"` // Unix milliseconds
	Uptime   int64  `json:"uptime"`   // seconds, as of LastSeen
	RadioID  *int   `json:"radioId"`
	Channel  int    `json:"channel"`
	RSSI     int    `json:"rssi"` // dBm
	SNR      int    `json:"snr"`  // dB
}

// pastConnection is a finished session.
type pastConnection struct {
	ID              string `json:"id"`
	MAC             string `json:"mac"`
	Name            string `json:"name"`
	SSID            string `json:"ssid"` // empty for wired clients
	APName          string `json:"deviceName"`
	IP              string `json:"ip"`
	FirstSeen       int64  `json:"firstSeen"`       // Unix milliseconds
	LastSeen        int64  `json:"lastSeen"`        // Unix milliseconds
	Duration        int64  `json:"duration"`        // seconds
	AssociationTime int64  `json:"associationTime"` // milliseconds
	Download        int64  `json:"download"`        // bytes
	Upload          int64  `json:"upload"`          // bytes
}

// do sends a request and decodes the "result" field of the reply into out.
func (c *client) do(req *http.Request, out interface{}) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var env struct {
		ErrorCode *int            `json:"errorCode"`
		Msg       string          `json:"msg"`
		Result    json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(b, &env); err != nil || env.ErrorCode == nil {
		return fmt.Errorf("%s: unexpected reply with HTTP status %s", req.URL.Path, resp.Status)
	}
	if *env.ErrorCode != 0 {
		return fmt.Errorf("%s: %w", req.URL.Path, &apiError{*env.ErrorCode, env.Msg})
	}
	if out == nil || len(env.Result) == 0 {
		return nil
	}
	return json.Unmarshal(env.Result, out)
}

func (c *client) login(ctx context.Context) error {
	if c.omadacID == "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/info", nil)
		if err != nil {
			return err
		}
		var info struct {
			OmadacID string `json:"omadacId"`
		}
		if err := c.do(req, &info); err != nil {
			return err
		}
		c.omadacID = info.OmadacID
	}
	body, err := json.Marshal(map[string]string{
		"omadacId": c.omadacID, "client_id": c.creds.ID, "client_secret": c.creds.Secret,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+"/openapi/authorize/token?grant_type=client_credentials", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	var tok struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int    `json:"expiresIn"`
	}
	if err := c.do(req, &tok); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	c.token = tok.AccessToken
	c.expires = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return nil
}

// get fetches path, which is relative to the controller's part of the API.
func (c *client) get(ctx context.Context, path string, q url.Values, out interface{}) error {
	if c.token == "" || time.Until(c.expires) < 5*time.Minute {
		if err := c.login(ctx); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.base+"/openapi/v1/"+c.omadacID+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "AccessToken="+c.token)
	return c.do(req, out)
}

// getAll fetches every page of a list, calling add with each page's entries.
func (c *client) getAll(ctx context.Context, path string, q url.Values, add func(json.RawMessage) (int, error)) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("pageSize", strconv.Itoa(pageSize))
	seen := 0
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var r struct {
			TotalRows int             `json:"totalRows"`
			Data      json.RawMessage `json:"data"`
		}
		if err := c.get(ctx, path, q, &r); err != nil {
			return err
		}
		n := 0
		if len(r.Data) > 0 {
			var err error
			if n, err = add(r.Data); err != nil {
				return err
			}
		}
		seen += n
		if n == 0 || seen >= r.TotalRows {
			return nil
		}
	}
}

// siteID returns the ID of the named site. An empty name means the only site.
func (c *client) siteID(ctx context.Context, name string) (string, error) {
	type site struct {
		ID   string `json:"siteId"`
		Name string `json:"name"`
	}
	var sites []site
	err := c.getAll(ctx, "/sites", nil, func(b json.RawMessage) (int, error) {
		var page []site
		err := json.Unmarshal(b, &page)
		sites = append(sites, page...)
		return len(page), err
	})
	if err != nil {
		return "", err
	}
	if name == "" {
		if len(sites) != 1 {
			return "", fmt.Errorf("the credentials can see %d sites; choose one with -site", len(sites))
		}
		return sites[0].ID, nil
	}
	for _, s := range sites {
		if s.Name == name {
			return s.ID, nil
		}
	}
	return "", fmt.Errorf("no site named %q", name)
}

func (c *client) onlineClients(ctx context.Context, site string) ([]onlineClient, error) {
	var all []onlineClient
	q := url.Values{"filters.wireless": {"true"}}
	err := c.getAll(ctx, "/sites/"+site+"/clients", q, func(b json.RawMessage) (int, error) {
		var page []onlineClient
		err := json.Unmarshal(b, &page)
		all = append(all, page...)
		return len(page), err
	})
	return all, err
}

// pastConnections returns the sessions that ended in the given period.
func (c *client) pastConnections(ctx context.Context, site string, from, to time.Time) ([]pastConnection, error) {
	var all []pastConnection
	q := url.Values{"filters.timeStart": {millis(from)}, "filters.timeEnd": {millis(to)}}
	err := c.getAll(ctx, "/sites/"+site+"/insight/past-connection", q, func(b json.RawMessage) (int, error) {
		var page []pastConnection
		err := json.Unmarshal(b, &page)
		all = append(all, page...)
		return len(page), err
	})
	return all, err
}

func millis(t time.Time) string { return strconv.FormatInt(t.UnixNano()/int64(time.Millisecond), 10) }
