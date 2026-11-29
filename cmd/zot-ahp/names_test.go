package main

import (
	"context"
	"io"
	"testing"
)

func TestCommandNames(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		server, agent string
		invalid       bool
	}{
		{name: "defaults", server: "zot-ahp", agent: "zot"},
		{name: "custom", args: []string{"--server-name", "Lab bridge", "--agent-name", "Lab zot"}, server: "Lab bridge", agent: "Lab zot"},
		{name: "empty server", args: []string{"--server-name="}, invalid: true},
		{name: "blank agent", args: []string{"--agent-name", " \t"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got config
			called := false
			cmd := command(nil, func(_ context.Context, c config) error { called = true; got = c; return nil })
			cmd.Writer, cmd.ErrWriter = io.Discard, io.Discard
			err := cmd.Run(context.Background(), append([]string{"zot-ahp"}, tc.args...))
			if tc.invalid {
				if err == nil || called {
					t.Fatal("accepted invalid name")
				}
				return
			}
			if err != nil || !called || got.serverName != tc.server || got.agentName != tc.agent {
				t.Fatalf("names = %q / %q; err = %v", got.serverName, got.agentName, err)
			}
		})
	}
}
