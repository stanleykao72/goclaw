package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// claude-cli starts a process per turn and reads its identity from a file
// shared by the conversation. Two people asking at once must each get their own.
func TestClaudeCLIGroupTurnsDoNotMixSenders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GOCLAW_DATA_DIR", dir)
	// Records the config as read at start and again after the other turn has had
	// time to overwrite it.
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--mcp-config" ]; then cfg="$2"; fi
  shift
done
cat "$cfg" > "` + dir + `/run.$$.start"
sleep 0.3
cat "$cfg" > "` + dir + `/run.$$.end"
echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","usage":{}}'
`
	cli := filepath.Join(dir, "claude")
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewClaudeCLIProvider(cli, WithClaudeCLIWorkDir(dir),
		WithClaudeCLIMCPConfigData(&MCPConfigData{GatewayAddr: "127.0.0.1:1", GatewayToken: "tok"}))

	var wg sync.WaitGroup
	for _, who := range []string{"lineworks:a", "lineworks:b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := p.Chat(context.Background(), ChatRequest{
				Messages: []Message{{Role: "user", Content: "hi"}},
				Options: map[string]any{OptSessionKey: "agent:x:lineworks:group:g1", OptSenderID: who,
					OptChannelType: "lineworks", OptPeerKind: "group"},
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	starts, _ := filepath.Glob(filepath.Join(dir, "run.*.start"))
	seen := map[string]bool{}
	for _, f := range starts {
		start, _ := os.ReadFile(f)
		end, _ := os.ReadFile(strings.TrimSuffix(f, "start") + "end")
		if string(start) != string(end) {
			t.Error("the config changed while its process was running")
		}
		var cfg struct {
			MCPServers map[string]struct {
				Headers map[string]string `json:"headers"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(start, &cfg); err != nil {
			t.Fatal(err)
		}
		seen[cfg.MCPServers["goclaw-bridge"].Headers["X-Sender-ID"]] = true
	}
	if len(starts) != 2 || !seen["lineworks:a"] || !seen["lineworks:b"] {
		t.Errorf("%d runs saw senders %v", len(starts), seen)
	}
}
