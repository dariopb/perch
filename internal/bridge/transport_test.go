package bridge

import (
	"testing"

	"github.com/dariopb/zot-ahp/internal/zotrpc"
)

func TestAttachCommand(t *testing.T) {
	for _, tt := range []struct {
		name                              string
		opts                              Options
		cwd, endpoint, conversation, want string
	}{
		{
			name: "managed",
			cwd:  "/project", endpoint: "/tmp/host.sock", conversation: "conv-123",
			want: "'zot' --continuous '/tmp/host.sock' --continuous-conversation 'conv-123' --cwd '/project'",
		},
		{
			name: "external with credentials and shell quoting",
			opts: Options{Zot: zotrpc.Options{Binary: "/opt/my zot"}, EndpointTokenFile: "/private/token file", EndpointTLSCA: "/private/ca.pem"},
			cwd:  "/project's folder", endpoint: "host.example:1234", conversation: "conv-456",
			want: "'/opt/my zot' --continuous 'host.example:1234' --continuous-conversation 'conv-456' --cwd '/project'\"'\"'s folder' --continuous-token-file '/private/token file' --continuous-tls-ca '/private/ca.pem'",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &Bridge{opts: tt.opts}
			if got := b.attachCommand(tt.cwd, tt.endpoint, tt.conversation); got != tt.want {
				t.Fatalf("attachment command:\n got: %s\nwant: %s", got, tt.want)
			}
		})
	}
}
