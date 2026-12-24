package telemetryreport

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"scenery.sh/internal/devtelemetry"
)

const topBottlenecks = 10

// Counts include only deltas in the report window. Timestamps describe the
// observed episode, which can start earlier. Without an episode ID we only
// know the range of matching historical observations, never a recovery.
type RuntimeIssue struct {
	RuntimeIdentity
	Count       int       `json:"count"`
	FirstAt     time.Time `json:"first_at"`
	LastAt      time.Time `json:"last_at"`
	RecoveredAt time.Time `json:"recovered_at,omitzero"`
}

type RuntimeIdentity struct {
	AppID      string `json:"app_id"`
	Generation uint64 `json:"generation"`
	Component  string `json:"component"`
	Target     string `json:"target,omitempty"`
	ErrorClass string `json:"error_class"`
	EpisodeID  string `json:"episode_id,omitempty"`
}

type runtimeIssues map[RuntimeIdentity]*RuntimeIssue

func (issues runtimeIssues) add(event devtelemetry.Event) {
	fault := event.RuntimeFault
	key := RuntimeIdentity{Generation: event.Generation, Component: fault.Component, Target: fault.Target, ErrorClass: fault.ErrorClass, EpisodeID: fault.EpisodeID}
	if event.App != nil {
		key.AppID = cmp.Or(event.App.ID, event.App.Name)
	}
	first, last := fault.FirstAt, fault.LastAt
	if fault.EpisodeID == "" {
		first, last = event.At, event.At
	}
	issue := issues[key]
	if issue == nil {
		issue = &RuntimeIssue{RuntimeIdentity: key, FirstAt: first, LastAt: last}
		issues[key] = issue
	}
	issue.Count += fault.Occurrences()
	if first.Before(issue.FirstAt) {
		issue.FirstAt = first
	}
	if last.After(issue.LastAt) {
		issue.LastAt = last
	}
	if event.Kind == "runtime_recovered" {
		issue.RecoveredAt = event.At
	}
}

func (issues runtimeIssues) top() []RuntimeIssue {
	out := make([]RuntimeIssue, 0, len(issues))
	for _, issue := range issues {
		out = append(out, *issue)
	}
	slices.SortFunc(out, func(a, b RuntimeIssue) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), b.LastAt.Compare(a.LastAt),
			cmp.Compare(a.AppID, b.AppID), cmp.Compare(a.Generation, b.Generation),
			cmp.Compare(a.Component, b.Component), cmp.Compare(a.Target, b.Target),
			cmp.Compare(a.ErrorClass, b.ErrorClass), cmp.Compare(a.EpisodeID, b.EpisodeID))
	})
	return out[:min(topBottlenecks, len(out))]
}

// FailedCommand sums elapsed time of failed completions. Startup, daemon
// uptime and duplicate invocations are excluded before aggregation.
type FailedCommand struct {
	CommandFailure
	Count      int   `json:"count"`
	DurationMS int64 `json:"duration_ms"`
}

type CommandFailure struct {
	AppID   string `json:"app_id"`
	Purpose string `json:"purpose"`
	Command string `json:"command"`
	Cause   string `json:"cause"`
}

type failedCommands map[CommandFailure]*FailedCommand

func (failures failedCommands) add(cohort CLICohort, record cliRecord) {
	cause := cmp.Or(record.DiagnosticCode, record.ErrorSubreason, record.ErrorCategory, fmt.Sprintf("exit %d", record.ExitCode))
	key := CommandFailure{AppID: cohort.AppID, Purpose: cohort.Purpose, Command: record.Command, Cause: cause}
	if failures[key] == nil {
		failures[key] = &FailedCommand{CommandFailure: key}
	}
	failures[key].Count++
	failures[key].DurationMS += record.DurationMS
}

func (failures failedCommands) top() []FailedCommand {
	out := make([]FailedCommand, 0, len(failures))
	for _, failure := range failures {
		out = append(out, *failure)
	}
	slices.SortFunc(out, func(a, b FailedCommand) int {
		return cmp.Or(cmp.Compare(b.DurationMS, a.DurationMS), cmp.Compare(b.Count, a.Count),
			cmp.Compare(a.AppID, b.AppID), cmp.Compare(a.Purpose, b.Purpose),
			cmp.Compare(a.Command, b.Command), cmp.Compare(a.Cause, b.Cause))
	})
	return out[:min(topBottlenecks, len(out))]
}
