package main

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func chatWakeupCreateCmd(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	wake := newChatWakeupCommand()
	var create *cobra.Command
	for _, c := range wake.Commands() {
		if c.Name() == "create" {
			create = c
		}
	}
	if create == nil {
		t.Fatal("chat wakeup create command not found")
	}
	if err := create.ParseFlags(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return create
}

func TestChatWakeupUntilIssueWakeOnBlocked(t *testing.T) {
	const issue = "a57c0511-1ebc-471d-a314-438ca16cc75d"
	cases := []struct {
		name string
		args []string
		want any // wake_on_blocked in the condition; nil means omitted
	}{
		{"single issue keeps its meaning by default", []string{"--until-issue", issue, "--state", "ready"}, nil},
		{"single issue opts in", []string{"--until-issue", issue, "--state", "ready", "--wake-on-blocked"}, true},
		{"single issue opts out explicitly", []string{"--until-issue", issue, "--wake-on-blocked=false"}, false},
		{"multiple issues wake on blocked by default", []string{"--until-issues", issue}, true},
		{"multiple issues opt out", []string{"--until-issues", issue, "--wake-on-blocked=false"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cond, err := chatWakeupConditionFromFlags(context.Background(), chatWakeupCreateCmd(t, tc.args...), nil)
			if err != nil {
				t.Fatalf("condition: %v", err)
			}
			got, ok := cond["wake_on_blocked"]
			if tc.want == nil {
				if ok {
					t.Fatalf("wake_on_blocked = %v, want it omitted: %v", got, cond)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("wake_on_blocked = %v, want %v: %v", got, tc.want, cond)
			}
		})
	}
}

func TestChatWakeupWakeOnBlockedNeedsAnIssueCondition(t *testing.T) {
	for _, args := range [][]string{
		{"--wake-on-blocked"},
		{"--after", "2h", "--wake-on-blocked"},
		{"--until-run", "a57c0511-1ebc-471d-a314-438ca16cc75d", "--wake-on-blocked=false"},
	} {
		_, err := chatWakeupConditionFromFlags(context.Background(), chatWakeupCreateCmd(t, args...), nil)
		if err == nil || !strings.Contains(err.Error(), "--wake-on-blocked requires --until-issue or --until-issues") {
			t.Fatalf("%v: err = %v, want the --wake-on-blocked usage error", args, err)
		}
	}
}
