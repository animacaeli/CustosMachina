package routeprobe_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/custos-machina/backend/internal/pkg/routeprobe"
)

func TestScript_UpstreamEvidence_RequiresUniqueLiveMatch(t *testing.T) {
	// Arrange
	cfg := routeprobe.Config{Prod: "demo-green", Key: "request", Generation: "current"}
	script, err := cfg.Script("https://demo.example.test/ready")
	if err != nil {
		t.Fatal(err)
	}
	// CI 无须 docker 或网络。替代两个外部命令，实际执行随 SSH 下发的完整核对逻辑。
	const fixture = `curl() { printf '%s' "$REPLY"; }
docker() { printf '%s' "$IPS"; }
sleep() { :; }
`
	const right = "X-Custos-Route: current 10.0.0.3:80\r\n"
	for _, tc := range []struct {
		name, headers, code, ips string
		want                     bool
	}{
		{"matching", right, "200", "10.0.0.2\n10.0.0.3", true},
		{"only_200", "", "200", "10.0.0.3", false},
		{"stale_reload", "X-Custos-Route: previous 10.0.0.3:80\r\n", "200", "10.0.0.3", false},
		{"wrong_peer", right, "200", "10.0.0.4", false},
		{"stopped", right, "200", "", false},
		{"redirect", right, "302", "10.0.0.3", false},
		{"duplicated", right + right, "200", "10.0.0.3", false},
		{"multiple_peers", "X-Custos-Route: current 10.0.0.4:80, 10.0.0.3:80\r\n", "200", "10.0.0.3", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-s")
			cmd.Stdin = strings.NewReader(fixture + script)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "IPS=" + tc.ips, "REPLY=" + tc.headers + "\r\n" + tc.code}
			// Act
			out, err := cmd.CombinedOutput()
			// Assert
			if (err == nil) != tc.want || (tc.want && strings.TrimSpace(string(out)) != "custos-route-verified current") {
				t.Fatalf("probe output=%q error=%v", out, err)
			}
		})
	}
}
