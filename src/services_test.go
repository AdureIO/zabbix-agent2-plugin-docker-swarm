package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func u64(v uint64) *uint64 { return &v }

func TestSummarizeServices(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	services := []Service{
		{ // crash-looping: 3 failures inside the window, 1 outside, currently running for 2 minutes
			ID:            "svc-loop",
			Spec:          ServiceSpec{Name: "loop", Mode: ServiceMode{Replicated: &ReplicatedService{Replicas: u64(1)}}},
			ServiceStatus: &ServiceStatus{RunningTasks: 1, DesiredTasks: 1},
		},
		{ // healthy, in a stack
			ID: "svc-ok",
			Spec: ServiceSpec{
				Name:   "ok",
				Mode:   ServiceMode{Replicated: &ReplicatedService{Replicas: u64(2)}},
				Labels: map[string]string{"com.docker.stack.namespace": "web"},
			},
			ServiceStatus: &ServiceStatus{RunningTasks: 2, DesiredTasks: 2},
		},
		{ // stopped on purpose: 0/0
			ID:            "svc-off",
			Spec:          ServiceSpec{Name: "off", Mode: ServiceMode{Replicated: &ReplicatedService{Replicas: u64(0)}}},
			ServiceStatus: &ServiceStatus{},
		},
		{ // old daemon without ServiceStatus: fall back to counting tasks
			ID:   "svc-legacy",
			Spec: ServiceSpec{Name: "legacy", Mode: ServiceMode{Replicated: &ReplicatedService{Replicas: u64(3)}}},
		},
	}

	tasks := []Task{
		{ServiceID: "svc-loop", DesiredState: "running", Status: TaskStatus{State: "running", Timestamp: ts(now.Add(-2 * time.Minute))}},
		{ServiceID: "svc-loop", DesiredState: "shutdown", Status: TaskStatus{
			State: "failed", Timestamp: ts(now.Add(-3 * time.Minute)), Err: "task: non-zero exit (137)",
			ContainerStatus: &TaskContainerStatus{ExitCode: 137},
		}},
		{ServiceID: "svc-loop", DesiredState: "shutdown", Status: TaskStatus{
			State: "failed", Timestamp: ts(now.Add(-20 * time.Minute)), Err: "task: non-zero exit (1)",
			ContainerStatus: &TaskContainerStatus{ExitCode: 1},
		}},
		{ServiceID: "svc-loop", DesiredState: "shutdown", Status: TaskStatus{State: "rejected", Timestamp: ts(now.Add(-40 * time.Minute)), Err: "No such image"}},
		{ServiceID: "svc-loop", DesiredState: "shutdown", Status: TaskStatus{State: "failed", Timestamp: ts(now.Add(-3 * time.Hour)), Err: "old"}},
		// a rolling update leaves "shutdown" tasks behind: they are not failures
		{ServiceID: "svc-ok", DesiredState: "shutdown", Status: TaskStatus{State: "shutdown", Timestamp: ts(now.Add(-5 * time.Minute))}},
		{ServiceID: "svc-ok", DesiredState: "running", Status: TaskStatus{State: "running", Timestamp: ts(now.Add(-5 * time.Minute))}},
		{ServiceID: "svc-ok", DesiredState: "running", Status: TaskStatus{State: "running", Timestamp: ts(now.Add(-48 * time.Hour))}},
		{ServiceID: "svc-legacy", DesiredState: "running", Status: TaskStatus{State: "running", Timestamp: ts(now.Add(-time.Hour))}},
		{ServiceID: "svc-legacy", DesiredState: "running", Status: TaskStatus{State: "starting", Timestamp: ts(now)}},
	}

	got := summarizeServices(services, tasks, nil, now, time.Hour)
	if len(got) != 4 {
		t.Fatalf("expected 4 summaries, got %d", len(got))
	}

	byName := map[string]ServiceSummary{}
	for _, s := range got {
		byName[s.Name] = s
	}

	loop := byName["loop"]
	if loop.TasksFailed != 3 || loop.TasksTotal != 5 {
		t.Errorf("loop: failed=%d total=%d, want 3 and 5", loop.TasksFailed, loop.TasksTotal)
	}

	if loop.LastError != "task: non-zero exit (137)" || loop.LastExitCode != 137 {
		t.Errorf("loop: last error %q exit %d", loop.LastError, loop.LastExitCode)
	}

	if loop.Uptime != 120 || loop.LastFailure != now.Add(-3*time.Minute).Unix() {
		t.Errorf("loop: uptime=%d last_failure=%d", loop.Uptime, loop.LastFailure)
	}

	ok := byName["ok"]
	if ok.TasksFailed != 0 || ok.LastError != "" || ok.Stack != "web" || ok.ReplicasRunning != 2 || ok.ReplicasDesired != 2 {
		t.Errorf("ok: %+v", ok)
	}

	if ok.Uptime != 300 { // youngest running replica
		t.Errorf("ok: uptime=%d, want 300", ok.Uptime)
	}

	off := byName["off"]
	if off.ReplicasDesired != 0 || off.ReplicasRunning != 0 || off.Uptime != 0 || off.Stack != standaloneStack {
		t.Errorf("off: %+v", off)
	}

	legacy := byName["legacy"]
	if legacy.ReplicasDesired != 3 || legacy.ReplicasRunning != 1 {
		t.Errorf("legacy: desired=%d running=%d, want 3 and 1", legacy.ReplicasDesired, legacy.ReplicasRunning)
	}

	// a narrower window only sees the most recent failure
	if n := summarizeServices(services, tasks, nil, now, 10*time.Minute)[1].TasksFailed; n != 1 {
		t.Errorf("10m window: failed=%d, want 1", n)
	}
}

func TestParseFailWindow(t *testing.T) {
	cases := []struct {
		in      []string
		want    int
		wantErr bool
	}{
		{nil, defaultFailWindow, false},
		{[]string{""}, defaultFailWindow, false},
		{[]string{"900"}, 900, false},
		{[]string{"5"}, 0, true},
		{[]string{"1h"}, 0, true},
		{[]string{"900", "x"}, 0, true},
	}

	for _, c := range cases {
		got, err := parseFailWindow(c.in)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("parseFailWindow(%v) = %d, %v", c.in, got, err)
		}
	}
}

// fakeDocker serves a minimal Docker API on a unix socket and records requests.
func fakeDocker(t *testing.T, delay time.Duration) (socket string, requests *[]string) {
	t.Helper()

	socket = filepath.Join(t.TempDir(), "docker.sock")

	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	var seen []string

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())

		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/services"):
			_, _ = w.Write([]byte(`[{"ID":"s1","Spec":{"Name":"app","Mode":{"Replicated":{"Replicas":1}}},` +
				`"ServiceStatus":{"RunningTasks":0,"DesiredTasks":1}}]`))
		case strings.HasSuffix(r.URL.Path, "/tasks"):
			_, _ = w.Write([]byte(`[{"ID":"t1","ServiceID":"s1","DesiredState":"shutdown","Status":{"State":"failed",` +
				`"Timestamp":"` + ts(time.Now().Add(-time.Minute)) + `","Err":"task: non-zero exit (2)",` +
				`"ContainerStatus":{"ExitCode":2}}}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"page not found"}`))
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	return socket, &seen
}

func TestServicesGetUsesTwoRequests(t *testing.T) {
	socket, requests := fakeDocker(t, 0)
	p := &swarmPlugin{client: newClient("unix://" + socket)}

	res, err := p.getServicesSummary(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	var got []ServiceSummary
	if err = json.Unmarshal([]byte(res.(string)), &got); err != nil {
		t.Fatal(err)
	}

	if len(got) != 1 || got[0].Name != "app" || got[0].TasksFailed != 1 || got[0].LastExitCode != 2 ||
		got[0].ReplicasDesired != 1 || got[0].ReplicasRunning != 0 {
		t.Errorf("unexpected summary: %+v", got)
	}

	if len(*requests) != 2 || !strings.Contains((*requests)[0], "services?status=true") {
		t.Errorf("expected exactly 2 Docker API requests (services with status, tasks), got %v", *requests)
	}
}

func TestRequestHonoursDeadline(t *testing.T) {
	socket, _ := fakeDocker(t, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	p := &swarmPlugin{client: newClient(socket).withContext(ctx)}

	start := time.Now()

	_, err := p.getServicesSummary(ctx, nil)
	if err == nil {
		t.Fatal("expected a timeout error")
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("request ignored the deadline: took %s", elapsed)
	}
}

func TestValidateOptions(t *testing.T) {
	p := &swarmPlugin{}

	if err := p.Validate(nil); err != nil {
		t.Errorf("empty configuration must be valid: %v", err)
	}
}
