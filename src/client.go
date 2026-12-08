package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"golang.zabbix.com/sdk/errs"
)

const (
	dockerAPIVersion  = "v1.47"
	defaultSocketPath = "/var/run/docker.sock"
)

// client talks to the Docker Engine API over a unix socket. The transport is
// shared; a request-scoped copy made with withContext carries the deadline of
// the item being collected, so a slow Docker daemon cannot outlive the timeout
// the agent gave us.
type client struct {
	http *http.Client
	ctx  context.Context //nolint:containedctx // request-scoped copy, see withContext
}

func newClient(socketPath string) *client {
	socketPath = strings.TrimPrefix(socketPath, "unix://")
	if socketPath == "" {
		socketPath = defaultSocketPath
	}

	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}

	return &client{
		http: &http.Client{Transport: transport},
		ctx:  context.Background(),
	}
}

// withContext returns a copy of the client bound to ctx.
func (cli *client) withContext(ctx context.Context) *client {
	return &client{http: cli.http, ctx: ctx}
}

func (cli *client) get(u *url.URL, what string) ([]byte, error) {
	req, err := http.NewRequestWithContext(cli.ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, errs.Wrap(err, "cannot create request for "+what)
	}

	resp, err := cli.http.Do(req)
	if err != nil {
		return nil, errs.Wrap(err, "cannot fetch "+what)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errs.Wrap(err, "cannot read "+what)
	}

	if resp.StatusCode != http.StatusOK {
		var apiErr ErrorMessage
		if err = json.Unmarshal(body, &apiErr); err != nil || apiErr.Message == "" {
			// If we can't parse the error, return the raw body.
			return nil, errs.New(string(body))
		}

		return nil, errs.New(apiErr.Message)
	}

	return body, nil
}

// Query performs GET /<path> with optional Docker "filters".
func (cli *client) Query(path string, filters map[string][]string) ([]byte, error) {
	return cli.QueryWithParams(path, filters, nil)
}

// QueryWithParams performs GET /<path> with optional Docker "filters" and extra query parameters.
func (cli *client) QueryWithParams(path string, filters map[string][]string, params url.Values) ([]byte, error) {
	u := url.URL{
		Scheme: "http",
		Host:   "localhost", // host is irrelevant for unix sockets
		Path:   dockerAPIVersion + "/" + path,
	}

	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}

	if filters != nil {
		filterJSON, err := json.Marshal(filters)
		if err != nil {
			return nil, errs.Wrap(err, "cannot marshal JSON")
		}

		q.Set("filters", string(filterJSON))
	}

	u.RawQuery = q.Encode()

	return cli.get(&u, "data")
}

func (cli *client) QueryContainerStats(containerID string) ([]byte, error) {
	u := url.URL{
		Scheme:   "http",
		Host:     "localhost",
		Path:     dockerAPIVersion + "/containers/" + containerID + "/stats",
		RawQuery: "stream=false",
	}

	return cli.get(&u, "container stats")
}
