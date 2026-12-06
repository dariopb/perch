package main

import (
	"context"
	"io"
	"testing"
)

func TestSchedulingCLIManagedDefaultAndOptOut(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		sequential bool
	}{
		{args: []string{"zot-ahp"}},
		{args: []string{"zot-ahp", "--sequential-tools"}, sequential: true},
		{args: []string{"zot-ahp", "--sequential-tools=false"}},
	} {
		var got config
		cmd := command(nil, func(_ context.Context, c config) error { got = c; return nil })
		if err := cmd.Run(context.Background(), tc.args); err != nil {
			t.Fatal(err)
		}
		if got.sequentialTools != tc.sequential {
			t.Fatalf("%v: %+v", tc.args, got)
		}
	}
	cmd := command(nil, func(context.Context, config) error { t.Fatal("external policy flag started server"); return nil })
	cmd.Writer = io.Discard
	cmd.ErrWriter = io.Discard
	if err := cmd.Run(context.Background(), []string{"zot-ahp", "--endpoint", "/host.sock", "--sequential-tools"}); err == nil {
		t.Fatal("accepted managed policy for external host")
	}
}
