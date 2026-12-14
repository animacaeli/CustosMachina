package canary

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 显式提供本地 nginx:alpine 镜像才启动隔离演练。无宿主机端口、无生产数据、禁止拉镜像。
// 对照响应正文，不把 nginx -t 或 X-Backend 的 upstream 名称当成具体颜色的证据。
func TestComposeNginx_RealRequests_CheckRouting(t *testing.T) {
	// Arrange
	image := os.Getenv("CUSTOS_TEST_NGINX_IMAGE")
	if image == "" {
		t.Skip("需设置 CUSTOS_TEST_NGINX_IMAGE 并准备本地 Docker Compose")
	}
	dir, err := os.MkdirTemp("", "custos-nginx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	project := "custosm0" + strings.ToLower(rand.Text()[:12])
	compose := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", project, "-f", "compose.yml"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "TEST_IMAGE="+image)
		output, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(output)), err
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := compose(args...)
		if err != nil {
			t.Fatalf("compose %v: %v %s", args, err, out)
		}
		return out
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var services strings.Builder
	services.WriteString("networks:\n  default:\n    internal: true\nservices:\n")
	for _, name := range []string{"blue", "green", "gray"} {
		fmt.Fprintf(&services, "  %s:\n    image: ${TEST_IMAGE}\n    volumes:\n      - ./%s.conf:/etc/nginx/conf.d/default.conf:ro\n", name, name)
		write(name+".conf", fmt.Sprintf("server { listen 80; location / { return 200 %q; } }", name))
	}
	services.WriteString("  edge:\n    image: ${TEST_IMAGE}\n")
	write("compose.yml", services.String())
	t.Cleanup(func() {
		if out, err := compose("down", "--timeout", "2"); err != nil {
			t.Errorf("清理 %s: %v %s", project, err, out)
		}
	})
	run("up", "--detach", "--pull", "never", "--wait")
	policy := Policy{Type: TypeHeader, HeaderKey: "X-Canary", HeaderValue: "yes"}
	render := func(color string) string {
		t.Helper()
		conf, err := renderNginx("demo", []Policy{policy}, color, backendsConf{prodBackend: color + ":80", canaryBackend: "gray:80"})
		if err != nil {
			t.Fatal(err)
		}
		return conf
	}
	probe := func(header, want string) {
		t.Helper()
		var got string
		for i := 0; i < 15; i++ {
			got, err = compose("exec", "-T", "edge", "wget", "-T", "2", "-qO-", "--header=Host: canary-test.demo.local",
				"--header=X-Canary: "+header, "http://127.0.0.1:18999/")
			if err == nil && got == want {
				t.Logf("X-Canary=%s → %s", header, got)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("X-Canary=%s want=%s got=%q error=%v", header, want, got, err)
	}
	// Act
	for _, color := range []string{"blue", "green"} {
		write("edge.conf", render(color))
		run("cp", "edge.conf", "edge:/etc/nginx/conf.d/default.conf")
		run("exec", "-T", "edge", "nginx", "-t")
		run("exec", "-T", "edge", "nginx", "-s", "reload")
		// Assert
		probe("no", color)
		probe("yes", "gray")
	}
	write("edge.conf", "invalid_directive;")
	run("cp", "edge.conf", "edge:/etc/nginx/conf.d/default.conf")
	if _, err := compose("exec", "-T", "edge", "nginx", "-t"); err == nil {
		t.Fatal("错误配置未被拒绝")
	}
	probe("no", "green")
	probe("yes", "gray")

	// 业务 server 与 18999 分离。只将 curl 放入 edge 网络命名空间，
	// docker inspect 由测试主机执行，不向容器挂载 Docker socket。
	const business = `
server {
	listen 18081;
	server_name demo.example.test;
	location / {
		proxy_pass http://$demo_route;
		proxy_hide_header X-Custos-Route;
		proxy_set_header X-Custos-Probe "";
		add_header X-Custos-Route $demo_receipt always;
	}
}
`
	check := func(script, generation string) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-s")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "TEST_IMAGE="+image, "COMPOSE_PROJECT_NAME="+project)
		cmd.Stdin = strings.NewReader(`curl() { docker compose exec -T edge curl "$@" </dev/null; }
` + script)
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "custos-route-verified "+generation {
			return fmt.Errorf("probe failed: %v %s", err, out)
		}
		return nil
	}
	deploy := func(text string) {
		write("edge.conf", text)
		run("cp", "edge.conf", "edge:/etc/nginx/conf.d/default.conf")
		run("exec", "-T", "edge", "nginx", "-t")
		run("exec", "-T", "edge", "nginx", "-s", "reload")
	}
	const endpoint = "http://demo.example.test:18081/health"
	for _, percent := range []int{0, 1, 99, 100} {
		var rules []Policy
		if percent > 0 {
			rules = []Policy{policy, {Type: TypeTraffic, TrafficPercent: percent}}
		}
		cfg, err := renderConfig("demo", rules, "green", backendsConf{
			prodBackend: project + "-green-1:80", canaryBackend: project + "-gray-1:80",
		})
		if err != nil {
			t.Fatal(err)
		}
		deploy(cfg.Content + business)
		script, err := cfg.Script(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		if err = check(script, cfg.Generation); err != nil {
			t.Fatalf("traffic=%d: %v", percent, err)
		}
		t.Logf("业务入口实际容器核对通过，分流比例 %d%%", percent)
		if percent == 0 {
			// nginx 校验、reload、业务 HTTP 200 和配置代次全部正确，只有实际容器错误。
			wrong := strings.Replace(cfg.Content, project+"-green-1:80", project+"-blue-1:80", 1)
			deploy(wrong + business)
			probe("no", "blue")
			if err := check(script, cfg.Generation); err == nil {
				t.Fatal("实际仍到旧域时错误通过")
			}
			t.Log("已拒绝实际指向旧域的 HTTP 200 响应")
		}
	}
}
