package main

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"time"

	"golang.zabbix.com/sdk/errs"
)

const (
	// defaultFailWindow is the default period (seconds) in which failed tasks are counted.
	defaultFailWindow = 3600
	minFailWindow     = 60
	maxFailWindow     = 7 * 24 * 3600

	// maxErrorLen caps the task error text put into the summary.
	maxErrorLen = 255

	standaloneStack = "standalone"
)

// getServicesSummary implements swarm.services.get[<window>].
//
// It returns the state of every service as one JSON array using two Docker API
// calls in total (services with status + all tasks), no matter how many services
// exist. It is meant to be a master item: discovery and all per-service values
// are derived from it with dependent items.
func (p *swarmPlugin) getServicesSummary(_ context.Context, params []string) (any, error) {
	window, err := parseFailWindow(params)
	if err != nil {
		return nil, err
	}

	services, err := p.getServicesWithStatus()
	if err != nil {
		return nil, err
	}

	body, err := p.client.Query("tasks", nil)
	if err != nil {
		return nil, err
	}

	var tasks []Task
	if err = json.Unmarshal(body, &tasks); err != nil {
		return nil, errs.Wrap(err, "cannot unmarshal JSON")
	}

	// Nodes are only needed for the fallback path (daemon did not return ServiceStatus).
	var nodes []Node

	for i := range services {
		if services[i].ServiceStatus == nil {
			nodes, err = p.getNodes()
			if err != nil {
				return nil, err
			}

			break
		}
	}

	summaries := summarizeServices(services, tasks, nodes, time.Now(), time.Duration(window)*time.Second)

	jsonData, err := json.Marshal(summaries)
	if err != nil {
		return nil, errs.Wrap(err, "cannot marshal JSON")
	}

	return string(jsonData), nil
}

func parseFailWindow(params []string) (int, error) {
	if len(params) > 1 {
		return 0, errs.New("too many parameters, expected: swarm.services.get[<window seconds>]")
	}

	if len(params) == 0 || params[0] == "" {
		return defaultFailWindow, nil
	}

	window, err := strconv.Atoi(params[0])
	if err != nil {
		return 0, errs.New("invalid first parameter: window must be a number of seconds")
	}

	if window < minFailWindow || window > maxFailWindow {
		return 0, errs.New("invalid first parameter: window must be between " +
			strconv.Itoa(minFailWindow) + " and " + strconv.Itoa(maxFailWindow) + " seconds")
	}

	return window, nil
}

func (p *swarmPlugin) getServicesWithStatus() ([]Service, error) {
	body, err := p.client.QueryWithParams("services", nil, url.Values{"status": {"true"}})
	if err != nil {
		return nil, err
	}

	var services []Service
	if err = json.Unmarshal(body, &services); err != nil {
		return nil, errs.Wrap(err, "cannot unmarshal JSON")
	}

	return services, nil
}

// summarizeServices is the pure part of swarm.services.get: it folds the task
// list into one summary per service. nodes may be nil when every service
// carries ServiceStatus.
func summarizeServices(
	services []Service, tasks []Task, nodes []Node, now time.Time, window time.Duration,
) []ServiceSummary {
	byService := make(map[string][]Task, len(services))
	for i := range tasks {
		byService[tasks[i].ServiceID] = append(byService[tasks[i].ServiceID], tasks[i])
	}

	windowStart := now.Add(-window)
	summaries := make([]ServiceSummary, 0, len(services))

	for i := range services {
		s := services[i]
		sum := ServiceSummary{
			Name:  s.Spec.Name,
			ID:    s.ID,
			Stack: serviceStack(s),
			Mode:  serviceMode(s),
		}

		svcTasks := byService[s.ID]
		sum.TasksTotal = len(svcTasks)

		var (
			running      uint64
			lastFailedAt time.Time
			lastStartAt  time.Time
		)

		for j := range svcTasks {
			t := svcTasks[j]
			ts, _ := time.Parse(time.RFC3339Nano, t.Status.Timestamp)

			switch t.Status.State {
			case "running":
				if t.DesiredState == "running" {
					running++
				}

				if ts.After(lastStartAt) {
					lastStartAt = ts
				}
			case "failed", "rejected":
				if !ts.Before(windowStart) {
					sum.TasksFailed++
				}

				if lastFailedAt.IsZero() || ts.After(lastFailedAt) {
					lastFailedAt = ts
					sum.LastError = taskError(t)
					sum.LastExitCode = 0

					if t.Status.ContainerStatus != nil {
						sum.LastExitCode = t.Status.ContainerStatus.ExitCode
					}
				}
			}
		}

		if !lastFailedAt.IsZero() {
			sum.LastFailure = lastFailedAt.Unix()
		}

		if !lastStartAt.IsZero() {
			sum.LastStart = lastStartAt.Unix()

			if up := now.Unix() - sum.LastStart; up > 0 {
				sum.Uptime = up
			}
		}

		if s.ServiceStatus != nil {
			sum.ReplicasDesired = s.ServiceStatus.DesiredTasks
			sum.ReplicasRunning = s.ServiceStatus.RunningTasks
		} else {
			sum.ReplicasRunning = running
			sum.ReplicasDesired = fallbackDesired(s, nodes)
		}

		summaries = append(summaries, sum)
	}

	sort.Slice(summaries, func(a, b int) bool { return summaries[a].Name < summaries[b].Name })

	return summaries
}

// fallbackDesired computes desired replicas for daemons that do not return ServiceStatus.
func fallbackDesired(s Service, nodes []Node) uint64 {
	var constraints []string

	placement := s.Spec.TaskTemplate.Placement
	if placement != nil {
		constraints = placement.Constraints
	}

	switch {
	case s.Spec.Mode.Replicated != nil && s.Spec.Mode.Replicated.Replicas != nil:
		// #nosec G115 — replica counts are small integers
		configured := int(*s.Spec.Mode.Replicated.Replicas)
		if placement == nil || placement.MaxReplicas == 0 {
			return uint64(configured) //nolint:gosec // non-negative
		}

		eligible, err := countEligibleNodes(nodes, constraints)
		if err != nil {
			return uint64(configured) //nolint:gosec // non-negative
		}

		return uint64(effectiveReplicatedDesired(configured, eligible, placement.MaxReplicas)) //nolint:gosec // non-negative
	case s.Spec.Mode.Global != nil:
		eligible, err := countEligibleNodes(nodes, constraints)
		if err != nil || eligible < 0 {
			return 0
		}

		return uint64(eligible)
	default:
		return 0
	}
}

func serviceStack(s Service) string {
	if ns, ok := s.Spec.Labels["com.docker.stack.namespace"]; ok && ns != "" {
		return ns
	}

	return standaloneStack
}

func serviceMode(s Service) string {
	switch {
	case s.Spec.Mode.Replicated != nil:
		return "replicated"
	case s.Spec.Mode.Global != nil:
		return "global"
	case s.Spec.Mode.ReplicatedJob != nil:
		return "replicated-job"
	case s.Spec.Mode.GlobalJob != nil:
		return "global-job"
	default:
		return "unknown"
	}
}

func taskError(t Task) string {
	msg := t.Status.Err
	if msg == "" {
		msg = t.Status.Message
	}

	if r := []rune(msg); len(r) > maxErrorLen {
		msg = string(r[:maxErrorLen])
	}

	return msg
}
