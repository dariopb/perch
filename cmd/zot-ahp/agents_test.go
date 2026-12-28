package main

import (
	"context"
	"reflect"
	"testing"
)

func TestAgentCLISelectionAndArgumentIsolation(t *testing.T) {
	var got config
	serve := func(_ context.Context, c config) error { got = c; return nil }
	args := []string{"zot-ahp", "--agents=zot,copilot", "--default-agent=copilot", "--copilot=/custom/copilot", "--copilot-arg=--available-tools=bash,view", "--copilot-arg=--effort=high"}
	if err := command(nil, serve).Run(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.agents, []string{"zot", "copilot"}) || got.defaultProvider() != "copilot" || got.copilot != "/custom/copilot" {
		t.Fatalf("agent selection: %+v", got)
	}
	if !reflect.DeepEqual(got.copilotArgs, []string{"--available-tools=bash,view", "--effort=high"}) {
		t.Fatalf("argv split unexpectedly: %q", got.copilotArgs)
	}
	if err := command(nil, serve).Run(context.Background(), []string{"zot-ahp", "--agents=copilot"}); err != nil {
		t.Fatal(err)
	}
	if got.defaultProvider() != "copilot" || got.hasAgent("zot") {
		t.Fatal("Copilot-only mode requires zot")
	}
}
func TestRejectInvalidAgentOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--agents=unknown"}, {"--agents=zot,zot"}, {"--agents=copilot", "--default-agent=zot"},
		{"--agents=copilot", "--endpoint=/tmp/zot.sock"}, {"--agents=copilot", "--sequential-tools"},
		{"--copilot-arg=--model=x"}, {"--agents=copilot", "--copilot-arg=--port=1234"},
		{"--agents=copilot", "--copilot-arg=--prompt=hello"},
	} {
		t.Run(args[0], func(t *testing.T) {
			called := false
			err := command(nil, func(context.Context, config) error { called = true; return nil }).Run(context.Background(), append([]string{"zot-ahp"}, args...))
			if err == nil || called {
				t.Fatalf("accepted invalid options %q", args)
			}
		})
	}
}
