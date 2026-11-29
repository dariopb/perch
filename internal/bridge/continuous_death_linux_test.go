//go:build linux

package bridge_test

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestManagedParentDeathHelper(t *testing.T) {
	if os.Getenv("ZOT_AHP_DEATH_HELPER") != "1" {
		return
	}
	c, err := zotcontinuous.Open(ctxT(), zotcontinuous.Options{Zot: zotrpc.Options{Binary: os.Getenv("ZOT_AHP_HELPER_BIN"), CWD: os.Getenv("ZOT_AHP_HELPER_CWD")}})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(c.Endpoint())
	select {}
}
func TestManagedHostDiesWithParent(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestManagedParentDeathHelper$")
	cmd.Env = append(os.Environ(), "ZOT_AHP_DEATH_HELPER=1", "ZOT_AHP_HELPER_BIN="+fakeZot, "ZOT_AHP_HELPER_CWD="+t.TempDir())
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	endpointCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		if sc.Scan() {
			endpointCh <- sc.Text()
		} else {
			endpointCh <- ""
		}
	}()
	var endpoint string
	select {
	case endpoint = <-endpointCh:
	case <-time.After(15 * time.Second):
		t.Fatal("helper did not start host")
	}
	if endpoint == "" {
		t.Fatal("helper exited without a socket")
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(endpoint)) })
	conn, err := net.Dial("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", endpoint, 100*time.Millisecond)
		if err != nil {
			return
		}
		conn.Close()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("managed continuous host survived abrupt parent death")
}
